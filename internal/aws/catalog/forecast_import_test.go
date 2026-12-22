package catalog

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const fcRole = "arn:aws:iam::000000000000:role/forecast-import"

// fcFake is an in-memory stand-in for the server's local S3 and IAM bridge.
type fcFake struct {
	mu      sync.Mutex
	objects map[string][]byte
	roles   map[string]func(string, string) bool
	fail    error
}

func (f *fcFake) bridge() *ForecastObjects {
	return &ForecastObjects{
		Role: func(_ context.Context, _ *sql.Tx, arn string) (func(string, string) bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.fail != nil {
				return nil, f.fail
			}
			allowed, ok := f.roles[arn]
			if !ok {
				return nil, ErrForecastRoleUnusable
			}
			return allowed, nil
		},
		Read: func(_ context.Context, _ *sql.Tx, bucket, key string, maxBytes int) ([]byte, bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			data, ok := f.objects[bucket+"/"+key]
			if !ok || len(data) > maxBytes {
				return nil, false, nil
			}
			return data, true, nil
		},
	}
}

func newForecastHarness(t *testing.T) (*harness, *fcFake) {
	t.Helper()
	h := newHarness(t, forecast)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	fake := &fcFake{objects: map[string][]byte{}, roles: map[string]func(string, string) bool{
		fcRole: func(action, resource string) bool {
			return action == "s3:GetObject" && strings.HasPrefix(resource, "arn:aws:s3:::data/")
		}}}
	h.engine.cfg.ForecastS3 = fake.bridge()
	return h, fake
}

func (h *harness) fc(op string, input map[string]any) reply {
	h.t.Helper()
	return h.json1("forecast", op, input)
}

// fcDataset creates a CUSTOM target time series with a daily frequency.
func (h *harness) fcDataset(name, kind string) string {
	h.t.Helper()
	input := map[string]any{"DatasetName": name, "Domain": "CUSTOM", "DatasetType": kind, "DataFrequency": "D",
		"Schema": map[string]any{"Attributes": []any{
			map[string]any{"AttributeName": "item_id", "AttributeType": "string"},
			map[string]any{"AttributeName": "timestamp", "AttributeType": "timestamp"},
			map[string]any{"AttributeName": "target_value", "AttributeType": "float"},
			map[string]any{"AttributeName": "units", "AttributeType": "integer"}}}}
	r := h.fc("CreateDataset", input)
	expect(h.t, r, 200, "")
	return str(r.body["DatasetArn"])
}

func fcImport(name, dataset, path string, extra map[string]any) map[string]any {
	input := map[string]any{"DatasetImportJobName": name, "DatasetArn": dataset,
		"DataSource": map[string]any{"S3Config": map[string]any{"Path": path, "RoleArn": fcRole}}}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

// fcSize reports whether a wire DataSize is n bytes in decimal gigabytes.
func fcSize(value any, n int) bool {
	number, ok := value.(json.Number)
	f, err := number.Float64()
	return ok && err == nil && f == float64(n)/1e9
}

const fcCSV = "a,2026-01-01 00:00:00,1.5,3\na,2026-01-02 00:00:00,2.5,\nb,2026-01-01 00:00:00,NaN,5\nb,2026-01-02 00:00:00,4,7\n"

func (h *harness) fcJob(arn string) map[string]any {
	h.t.Helper()
	r := h.fc("DescribeDatasetImportJob", map[string]any{"DatasetImportJobArn": arn})
	expect(h.t, r, 200, "")
	return r.body
}

func (h *harness) fcRows(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// fcState is a digest of every Forecast row, for no-side-effect checks.
func (h *harness) fcState() string {
	h.t.Helper()
	var a, b any
	_ = h.db.QueryRow("SELECT group_concat(arn||generation||document||tags, ';') FROM (SELECT * FROM aws_catalog_resources WHERE service='forecast' ORDER BY arn)").Scan(&a)
	_ = h.db.QueryRow("SELECT group_concat(dataset||bytes||'/'||rows, ';') FROM aws_forecast_data").Scan(&b)
	return fmt.Sprint(a, "|", b)
}

func TestForecastImportJobComputesFieldStatisticsOverHTTP(t *testing.T) {
	h, fake := newForecastHarness(t)
	dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
	fake.objects["data/sales.csv"] = []byte(fcCSV)
	created := h.fc("CreateDatasetImportJob", fcImport("first", dataset, "s3://data/sales.csv", nil))
	expect(t, created, 200, "")
	arn := str(created.body["DatasetImportJobArn"])
	if arn != "arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/first" {
		t.Fatalf("arn %s", arn)
	}
	job := h.fcJob(arn)
	if job["Status"] != "ACTIVE" || job["Format"] != "CSV" || job["ImportMode"] != "FULL" || job["Message"] != nil ||
		job["CreationTime"] != json.Number("1793966400.123") || job["LastModificationTime"] != json.Number("1793966400.123") ||
		!fcSize(job["DataSize"], len(fcCSV)) || job["DatasetArn"] != dataset {
		t.Fatalf("job %v", job)
	}
	stats := job["FieldStatistics"].(map[string]any)
	want := map[string]string{
		"item_id":      `{"Count":4,"CountDistinct":2,"CountNan":0,"CountNull":0}`,
		"timestamp":    `{"Count":4,"CountDistinct":2,"CountNan":0,"CountNull":0}`,
		"target_value": `{"Avg":2.6666666666666665,"Count":4,"CountDistinct":4,"CountNan":1,"CountNull":0,"Max":"4","Min":"1.5","Stddev":1.0274023338281628}`,
		"units":        `{"Avg":5,"Count":3,"CountDistinct":3,"CountNan":0,"CountNull":1,"Max":"7","Min":"3","Stddev":1.632993161855452}`,
	}
	for field, expected := range want {
		got, _ := json.Marshal(stats[field])
		if string(got) != expected {
			t.Fatalf("%s statistics %s, want %s", field, got, expected)
		}
	}
	if n := h.fcRows("SELECT rows FROM aws_forecast_data WHERE dataset=?", dataset); n != 4 {
		t.Fatalf("rows %d", n)
	}
	// INCREMENTAL adds to the dataset's imported size; FULL replaces it.
	fake.objects["data/more.csv"] = []byte("c,2026-01-03 00:00:00,1,1\n")
	expect(t, h.fc("CreateDatasetImportJob", fcImport("second", dataset, "s3://data/more.csv", map[string]any{"ImportMode": "INCREMENTAL"})), 200, "")
	second := h.fcJob(strings.Replace(arn, "first", "second", 1))
	if !fcSize(second["DataSize"], len(fcCSV)+26) || h.fcRows("SELECT rows FROM aws_forecast_data") != 5 {
		t.Fatalf("incremental %v", second)
	}
	expect(t, h.fc("CreateDatasetImportJob", fcImport("third", dataset, "s3://data/more.csv", nil)), 200, "")
	if third := h.fcJob(strings.Replace(arn, "first", "third", 1)); !fcSize(third["DataSize"], 26) || h.fcRows("SELECT rows FROM aws_forecast_data") != 1 {
		t.Fatalf("full %v", third)
	}
	// A daily dataset also takes the date-only format; a byte-order mark is skipped.
	fake.objects["data/dates.csv"] = []byte("\xef\xbb\xbfa,2026-01-01,1,1\n")
	expect(t, h.fc("CreateDatasetImportJob", fcImport("dates", dataset, "s3://data/dates.csv", map[string]any{"TimestampFormat": "yyyy-MM-dd"})), 200, "")
	if job := h.fcJob(strings.Replace(arn, "first", "dates", 1)); job["Status"] != "ACTIVE" || job["TimestampFormat"] != "yyyy-MM-dd" {
		t.Fatalf("dates %v", job)
	}
}

// The expected values come from rational arithmetic, rounded once.
func TestForecastImportStatisticsAreExact(t *testing.T) {
	h, fake := newForecastHarness(t)
	dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
	const largest = "1.7976931348623157e308"
	for name, c := range map[string]struct {
		field, values, min, max string
		avg, stddev             float64
	}{
		"single":       {"target_value", largest, "1.7976931348623157e+308", "1.7976931348623157e+308", 1.7976931348623157e308, 0},
		"same":         {"target_value", "0.1 0.1 0.1", "0.1", "0.1", 0.1, 0},
		"close":        {"target_value", "100000000 100000002", "1e+08", "1.00000002e+08", 100000001, 1},
		"fused":        {"target_value", "0.1 1.1 1.7", "0.1", "1.7", 0.9666666666666667, 0.6599663291074443},
		"neighbours":   {"target_value", "4503599627370496 4503599627370497", "4.503599627370496e+15", "4.503599627370497e+15", 4503599627370496, 0.5},
		"large":        {"target_value", "5.2e152 1.3397720458579197e154", "5.2e+152", "1.3397720458579197e+154", 6.958860229289599e153, 6.4388602292895984e153},
		"largeclose":   {"target_value", "1.2076679759428935e170 1.2076679759428932e170", "1.2076679759428932e+170", "1.2076679759428935e+170", 1.2076679759428932e170, 1.3407807929942597e154},
		"largesum":     {"target_value", "1.7e308 1.7e308", "1.7e+308", "1.7e+308", 1.7e308, 0},
		"opposite":     {"target_value", largest + " -" + largest + " 0", "-1.7976931348623157e+308", "1.7976931348623157e+308", 0, 1.4678102981723262e308},
		"farapart":     {"target_value", largest + " 5e-324", "5e-324", "1.7976931348623157e+308", 8.988465674311579e307, 8.988465674311579e307},
		"tiny":         {"target_value", "2.2227587494850775e-162 -2.2227587494850775e-162 0 0", "-2.2227587494850775e-162", "2.2227587494850775e-162", 0, 1.5717277847026288e-162},
		"tinypair":     {"target_value", "0 2e-200", "0", "2e-200", 1e-200, 1e-200},
		"zeros":        {"target_value", "-0 0", "0", "0", 0, 0},
		"halfway":      {"target_value", "9007199254740992 1 1e-100 0", "0", "9.007199254740992e+15", 2251799813685248.5, 3900231685776981},
		"halfwaylarge": {"target_value", "1.1975041857208325e308 -1.1975041857208325e308 1.5966722476277766e308 -1.5966722476277766e308 5e-324 -5e-324 0 0", "-1.5966722476277766e+308", "1.5966722476277766e+308", 0, 9.979201547673605e307},
		"halfwayunits": {"units", "6144000000000003072 -6144000000000003072 8192000000000004096 -8192000000000004096 1 0 0 0", "-8192000000000004096", "8192000000000004096", 0.125, 5120000000000003072},
		"cancel":       {"target_value", "9007199254740992 1 -9007199254740992", "-9.007199254740992e+15", "9.007199254740992e+15", 0.3333333333333333, 7354347395230782},
		"integers":     {"units", "9007199254740992 9007199254740993", "9007199254740992", "9007199254740993", 9007199254740992, 0.5},
		"allintegers":  {"units", "9223372036854775807 -9223372036854775808", "-9223372036854775808", "9223372036854775807", -0.5, 9223372036854775808},
		"integercarry": {"units", "9007199254740992 1 -9007199254740992", "-9007199254740992", "9007199254740992", 0.3333333333333333, 7354347395230782},
	} {
		values := strings.Fields(c.values)
		for _, order := range []string{"given", "reversed"} {
			var data strings.Builder
			for _, value := range values {
				if c.field == "units" {
					value = "1," + value
				} else {
					value += ",1"
				}
				data.WriteString("a,2026-01-01 00:00:00," + value + "\n")
			}
			job := name + order
			fake.objects["data/"+job+".csv"] = []byte(data.String())
			expect(t, h.fc("CreateDatasetImportJob", fcImport(job, dataset, "s3://data/"+job+".csv", nil)), 200, "")
			got := h.fcJob("arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/" + job)
			statistics, _ := got["FieldStatistics"].(map[string]any)
			field, _ := statistics[c.field].(map[string]any)
			avg, _ := field["Avg"].(json.Number)
			stddev, _ := field["Stddev"].(json.Number)
			gotAvg, avgErr := avg.Float64()
			gotStddev, stddevErr := stddev.Float64()
			if got["Status"] != "ACTIVE" || field["Min"] != c.min || field["Max"] != c.max || avgErr != nil || gotAvg != c.avg || stddevErr != nil || gotStddev != c.stddev {
				t.Errorf("%s: %v %v, want %+v", job, got["Status"], field, c)
			}
			slices.Reverse(values)
		}
	}
}

func TestForecastImportColumnWithoutNumbersHasOnlyCounts(t *testing.T) {
	h, fake := newForecastHarness(t)
	dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
	fake.objects["data/blank.csv"] = []byte("a,2026-01-01 00:00:00,NaN,\na,2026-01-02 00:00:00,NaN,\n")
	expect(t, h.fc("CreateDatasetImportJob", fcImport("blank", dataset, "s3://data/blank.csv", nil)), 200, "")
	job := h.fcJob("arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/blank")
	statistics, _ := job["FieldStatistics"].(map[string]any)
	for field, want := range map[string]string{
		"target_value": `{"Count":2,"CountDistinct":1,"CountNan":2,"CountNull":0}`,
		"units":        `{"Count":0,"CountDistinct":0,"CountNan":0,"CountNull":2}`,
	} {
		if got, _ := json.Marshal(statistics[field]); job["Status"] != "ACTIVE" || string(got) != want {
			t.Errorf("%s: %v %s, want %s", field, job["Status"], got, want)
		}
	}
}

// Data the import cannot use fails the job with a message and leaves the
// dataset's imported data as it was.
func TestForecastImportFailuresRecordCreateFailed(t *testing.T) {
	h, fake := newForecastHarness(t)
	dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
	fake.objects["data/good.csv"] = []byte(fcCSV)
	expect(t, h.fc("CreateDatasetImportJob", fcImport("good", dataset, "s3://data/good.csv", nil)), 200, "")
	fake.roles["arn:aws:iam::000000000000:role/narrow"] = func(string, string) bool { return false }
	cases := []struct {
		name, object, data, role, format, message string
	}{
		{"columns", "data/c.csv", "a,2026-01-01 00:00:00,1\n", fcRole, "", "has 3 fields"},
		{"float", "data/f.csv", "a,2026-01-01 00:00:00,x,1\n", fcRole, "", "not a finite float"},
		{"infinite", "data/i.csv", "a,2026-01-01 00:00:00,Inf,1\n", fcRole, "", "not a finite float"},
		{"integer", "data/n.csv", "a,2026-01-01 00:00:00,1,1.5\n", fcRole, "", "not an integer"},
		{"timestamp", "data/t.csv", "a,2026-01-01T00:00:00Z,1,1\n", fcRole, "", "does not have the timestamp format yyyy-MM-dd HH:mm:ss"},
		{"dateonly", "data/d.csv", "a,2026-01-01 00:00:00,1,1\n", fcRole, "yyyy-MM-dd", "does not have the timestamp format yyyy-MM-dd"},
		{"emptystring", "data/e.csv", ",2026-01-01 00:00:00,1,1\n", fcRole, "", "is empty"},
		{"control", "data/x.csv", "a\x00b,2026-01-01 00:00:00,1,1\n", fcRole, "", "control character"},
		{"quote", "data/q.csv", "\"a,2026-01-01 00:00:00,1,1\n", fcRole, "", "not valid CSV"},
		{"norows", "data/z.csv", "", fcRole, "", "no rows"},
		{"missing", "data/none.csv", "", fcRole, "", "does not exist"},
		{"untrusted", "data/u.csv", fcCSV, "arn:aws:iam::000000000000:role/other", "", "cannot assume"},
		{"denied", "data/v.csv", fcCSV, "arn:aws:iam::000000000000:role/narrow", "", "not allowed s3:GetObject"},
		{"outside", "other/w.csv", fcCSV, fcRole, "", "not allowed s3:GetObject"},
		{"large", "data/l.csv", strings.Repeat("a,2026-01-01 00:00:00,1,1\n", 50000), fcRole, "", "1 MiB"},
	}
	for _, c := range cases {
		if c.name != "missing" {
			fake.objects[c.object] = []byte(c.data)
		}
		stored := func() [2]int {
			return [2]int{h.fcRows("SELECT bytes FROM aws_forecast_data WHERE dataset=?", dataset), h.fcRows("SELECT rows FROM aws_forecast_data WHERE dataset=?", dataset)}
		}
		before := stored()
		input := fcImport(c.name, dataset, "s3://"+c.object, nil)
		input["DataSource"].(map[string]any)["S3Config"].(map[string]any)["RoleArn"] = c.role
		if c.format != "" {
			input["TimestampFormat"] = c.format
		}
		expect(t, h.fc("CreateDatasetImportJob", input), 200, "")
		job := h.fcJob("arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/" + c.name)
		if job["Status"] != "CREATE_FAILED" || !strings.Contains(str(job["Message"]), c.message) || job["FieldStatistics"] != nil || job["DataSize"] != nil {
			t.Fatalf("%s: %v", c.name, job)
		}
		if after := stored(); after != before {
			t.Fatalf("%s changed the dataset's data: %d -> %d", c.name, before, after)
		}
	}
	// A geolocation attribute cannot be imported.
	geo := h.fc("CreateDataset", map[string]any{"DatasetName": "geo", "Domain": "CUSTOM", "DatasetType": "ITEM_METADATA",
		"Schema": map[string]any{"Attributes": []any{map[string]any{"AttributeName": "item_id", "AttributeType": "string"}, map[string]any{"AttributeName": "location", "AttributeType": "geolocation"}}}})
	expect(t, geo, 200, "")
	fake.objects["data/geo.csv"] = []byte("a,47.61_-122.33\n")
	expect(t, h.fc("CreateDatasetImportJob", fcImport("geo", str(geo.body["DatasetArn"]), "s3://data/geo.csv", nil)), 200, "")
	if job := h.fcJob("arn:aws:forecast:us-east-1:000000000000:dataset-import-job/geo/geo"); !strings.Contains(str(job["Message"]), "geolocation") {
		t.Fatalf("geolocation %v", job)
	}
	// A storage failure of the bridge fails the request and records nothing.
	fake.fail = fmt.Errorf("disk gone")
	before := h.fcState()
	expect(t, h.fc("CreateDatasetImportJob", fcImport("broken", dataset, "s3://data/good.csv", nil)), 500, "")
	if h.fcState() != before {
		t.Fatal("a failed request recorded a job")
	}
}

// Inputs the simulator does not implement, or that the documentation
// refuses, answer InvalidInputException and store nothing.
func TestForecastImportRefusesUnsupportedInputWithoutSideEffects(t *testing.T) {
	h, fake := newForecastHarness(t)
	dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
	hourly := h.fc("CreateDataset", map[string]any{"DatasetName": "hourly", "Domain": "CUSTOM", "DatasetType": "TARGET_TIME_SERIES", "DataFrequency": "1H",
		"Schema": map[string]any{"Attributes": []any{map[string]any{"AttributeName": "timestamp", "AttributeType": "timestamp"}}}})
	expect(t, hourly, 200, "")
	fake.objects["data/sales.csv"] = []byte(fcCSV)
	expect(t, h.fc("CreateDatasetImportJob", fcImport("taken", dataset, "s3://data/sales.csv", nil)), 200, "")
	before := h.fcState()
	s3 := func(extra map[string]any) map[string]any {
		input := fcImport("job", dataset, "s3://data/sales.csv", nil)
		for k, v := range extra {
			input["DataSource"].(map[string]any)["S3Config"].(map[string]any)[k] = v
		}
		return input
	}
	cases := []struct {
		name  string
		input map[string]any
		code  string
	}{
		{"kms", s3(map[string]any{"KMSKeyArn": "arn:aws:kms:us-east-1:000000000000:key/k"}), "InvalidInputException"},
		{"folder", s3(map[string]any{"Path": "s3://data/"}), "InvalidInputException"},
		{"bucket", s3(map[string]any{"Path": "s3://data"}), "InvalidInputException"},
		{"prefix", s3(map[string]any{"Path": "s3://data/sales/"}), "InvalidInputException"},
		{"foreign role", s3(map[string]any{"RoleArn": "arn:aws:iam::111111111111:role/forecast-import"}), "InvalidInputException"},
		{"not a role", s3(map[string]any{"RoleArn": "arn:aws:iam::000000000000:user/forecast"}), "InvalidInputException"},
		{"role name", s3(map[string]any{"RoleArn": "arn:aws:iam::000000000000:role/has space"}), "InvalidInputException"},
		{"timezone", fcImport("job", dataset, "s3://data/sales.csv", map[string]any{"TimeZone": "Asia/Tokyo"}), "InvalidInputException"},
		{"geolocation", fcImport("job", dataset, "s3://data/sales.csv", map[string]any{"GeolocationFormat": "LAT_LONG"}), "InvalidInputException"},
		{"usegeo", fcImport("job", dataset, "s3://data/sales.csv", map[string]any{"UseGeolocationForTimeZone": true}), "InvalidInputException"},
		{"parquet", fcImport("job", dataset, "s3://data/sales.csv", map[string]any{"Format": "PARQUET"}), "InvalidInputException"},
		{"format", fcImport("job", dataset, "s3://data/sales.csv", map[string]any{"TimestampFormat": "dd/MM/yyyy"}), "InvalidInputException"},
		{"date for hourly", fcImport("job", str(hourly.body["DatasetArn"]), "s3://data/sales.csv", map[string]any{"TimestampFormat": "yyyy-MM-dd"}), "InvalidInputException"},
		{"reserved tag", fcImport("job", dataset, "s3://data/sales.csv", map[string]any{"Tags": []any{map[string]any{"Key": "AWS:x", "Value": "v"}}}), "InvalidInputException"},
		{"duplicate", fcImport("taken", dataset, "s3://data/sales.csv", nil), "ResourceAlreadyExistsException"},
		{"missing dataset", fcImport("job", "arn:aws:forecast:us-east-1:000000000000:dataset/none", "s3://data/sales.csv", nil), "ResourceNotFoundException"},
		{"other region dataset", fcImport("job", "arn:aws:forecast:ap-northeast-1:000000000000:dataset/sales", "s3://data/sales.csv", nil), "ResourceNotFoundException"},
		{"group arn", fcImport("job", "arn:aws:forecast:us-east-1:000000000000:dataset-group/sales", "s3://data/sales.csv", nil), "ResourceNotFoundException"},
	}
	for _, c := range cases {
		if r := h.fc("CreateDatasetImportJob", c.input); r.status != 400 || r.code() != c.code {
			t.Fatalf("%s: %d %s", c.name, r.status, r.raw)
		}
		if h.fcState() != before {
			t.Fatalf("%s changed state", c.name)
		}
	}
	// The documented limit of 1,000 import jobs per Region.
	for i := 1; i < forecastImportJobLimit; i++ {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('forecast','us-east-1','datasetImportJob','sales','j%d','j%d','arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/j%d','{}','{}',%d,1)`, i, i, i, 1000+i))
	}
	expect(t, h.fc("CreateDatasetImportJob", fcImport("over", dataset, "s3://data/sales.csv", nil)), 400, "LimitExceededException")
	// Without a bridge the provider has no S3 store.
	h.engine.cfg.ForecastS3 = nil
	expect(t, h.fc("CreateDatasetImportJob", fcImport("nobridge", dataset, "s3://data/sales.csv", nil)), 400, "InvalidInputException")
}

func TestForecastImportJobsListFilterPageTagAndDelete(t *testing.T) {
	h, fake := newForecastHarness(t)
	sales := h.fcDataset("sales", "TARGET_TIME_SERIES")
	other := h.fcDataset("other", "TARGET_TIME_SERIES")
	fake.objects["data/sales.csv"] = []byte(fcCSV)
	for i, dataset := range []string{sales, sales, other, other} {
		path := "s3://data/sales.csv"
		if i == 3 {
			path = "s3://data/none.csv"
		}
		expect(t, h.fc("CreateDatasetImportJob", fcImport(fmt.Sprintf("job%d", i), dataset, path, map[string]any{"Tags": []any{map[string]any{"Key": "n", "Value": fmt.Sprint(i)}}})), 200, "")
	}
	names := func(input map[string]any) ([]string, string) {
		r := h.fc("ListDatasetImportJobs", input)
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["DatasetImportJobs"].([]any) {
			job := item.(map[string]any)
			if _, has := job["FieldStatistics"]; has {
				t.Fatalf("summary carries statistics %v", job)
			}
			out = append(out, str(job["DatasetImportJobName"]))
		}
		token, _ := r.body["NextToken"].(string)
		return out, token
	}
	all := []string{}
	token := ""
	for range 4 {
		input := map[string]any{"MaxResults": 1}
		if token != "" {
			input["NextToken"] = token
		}
		page, next := names(input)
		all = append(all, page...)
		if token = next; token == "" {
			break
		}
	}
	if strings.Join(all, ",") != "job0,job1,job2,job3" {
		t.Fatalf("paged %v", all)
	}
	filter := func(key, value, condition string) []any {
		return []any{map[string]any{"Key": key, "Value": value, "Condition": condition}}
	}
	if got, _ := names(map[string]any{"Filters": filter("DatasetArn", other, "IS")}); strings.Join(got, ",") != "job2,job3" {
		t.Fatalf("dataset filter %v", got)
	}
	if got, _ := names(map[string]any{"Filters": filter("DatasetArn", other, "IS_NOT")}); strings.Join(got, ",") != "job0,job1" {
		t.Fatalf("dataset IS_NOT %v", got)
	}
	if got, _ := names(map[string]any{"Filters": filter("Status", "CREATE_FAILED", "IS")}); strings.Join(got, ",") != "job3" {
		t.Fatalf("status filter %v", got)
	}
	if got, _ := names(map[string]any{"Filters": append(filter("Status", "ACTIVE", "IS"), filter("DatasetArn", sales, "IS_NOT")...)}); strings.Join(got, ",") != "job2" {
		t.Fatalf("combined filters %v", got)
	}
	expect(t, h.fc("ListDatasetImportJobs", map[string]any{"Filters": filter("Status", "DONE", "IS")}), 400, "InvalidInputException")
	expect(t, h.fc("ListDatasetImportJobs", map[string]any{"Filters": filter("Name", "x", "IS")}), 400, "InvalidInputException")
	expect(t, h.fc("ListDatasetImportJobs", map[string]any{"NextToken": "bogus"}), 400, "InvalidNextTokenException")
	// A token in the issued format but with sequence 0 was never issued.
	zero := base64.RawURLEncoding.EncodeToString([]byte("forecast-import:" + fmt.Sprint(0)))
	expect(t, h.fc("ListDatasetImportJobs", map[string]any{"NextToken": zero}), 400, "InvalidNextTokenException")
	// Tags of an import job travel with it and the generic tag operations reach it.
	job0 := "arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/job0"
	if tags := tagsOf(t, h.fc("ListTagsForResource", map[string]any{"ResourceArn": job0}), "Tags", "Key"); tags["n"] != "0" {
		t.Fatalf("tags %v", tags)
	}
	expect(t, h.fc("TagResource", map[string]any{"ResourceArn": job0, "Tags": []any{map[string]any{"Key": "env", "Value": "dev"}}}), 200, "")
	// A dataset with import jobs is in use.
	expect(t, h.fc("DeleteDataset", map[string]any{"DatasetArn": sales}), 400, "ResourceInUseException")
	for _, job := range []string{"job0", "job1"} {
		expect(t, h.fc("DeleteDatasetImportJob", map[string]any{"DatasetImportJobArn": "arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/" + job}), 200, "")
	}
	expect(t, h.fc("DeleteDatasetImportJob", map[string]any{"DatasetImportJobArn": job0}), 400, "ResourceNotFoundException")
	expect(t, h.fc("DescribeDatasetImportJob", map[string]any{"DatasetImportJobArn": job0}), 400, "ResourceNotFoundException")
	expect(t, h.fc("DescribeDatasetImportJob", map[string]any{"DatasetImportJobArn": sales}), 400, "ResourceNotFoundException")
	expect(t, h.fc("DeleteDataset", map[string]any{"DatasetArn": sales}), 200, "")
	if n := h.fcRows("SELECT count(*) FROM aws_forecast_data WHERE dataset=?", sales); n != 0 {
		t.Fatalf("dataset delete left its data summary: %d", n)
	}
}

func TestForecastDatasetGroupsHoldOneDatasetOfEachType(t *testing.T) {
	h, _ := newForecastHarness(t)
	target := h.fcDataset("target", "TARGET_TIME_SERIES")
	related := h.fcDataset("related", "RELATED_TIME_SERIES")
	second := h.fcDataset("second", "TARGET_TIME_SERIES")
	metadata := h.fc("CreateDataset", map[string]any{"DatasetName": "items", "Domain": "CUSTOM", "DatasetType": "ITEM_METADATA",
		"Schema": map[string]any{"Attributes": []any{map[string]any{"AttributeName": "item_id", "AttributeType": "string"}}}})
	retail := h.fc("CreateDataset", map[string]any{"DatasetName": "retail", "Domain": "RETAIL", "DatasetType": "ITEM_METADATA",
		"Schema": map[string]any{"Attributes": []any{map[string]any{"AttributeName": "item_id", "AttributeType": "string"}}}})
	items, retailItems := str(metadata.body["DatasetArn"]), str(retail.body["DatasetArn"])
	group := h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "g", "Domain": "CUSTOM", "DatasetArns": []any{target, related}})
	expect(t, group, 200, "")
	groupARN := str(group.body["DatasetGroupArn"])
	described := h.fc("DescribeDatasetGroup", map[string]any{"DatasetGroupArn": groupARN})
	if arns := anyList(described.body["DatasetArns"]); len(arns) != 2 || arns[0] != target || arns[1] != related {
		t.Fatalf("group %v", described.body)
	}
	before := h.fcState()
	for name, arns := range map[string][]any{
		"two targets":   {target, second},
		"other domain":  {retailItems},
		"missing":       {"arn:aws:forecast:us-east-1:000000000000:dataset/none"},
		"not a dataset": {groupARN},
		"four":          {target, related, items, second},
	} {
		r := h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": groupARN, "DatasetArns": arns})
		want := "InvalidInputException"
		if name == "missing" || name == "not a dataset" {
			want = "ResourceNotFoundException"
		}
		if r.status != 400 || r.code() != want {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		if h.fcState() != before {
			t.Fatalf("%s changed state", name)
		}
	}
	expect(t, h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "bad", "Domain": "CUSTOM", "DatasetArns": []any{target, second}}), 400, "InvalidInputException")
	expect(t, h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "bad", "Domain": "CUSTOM", "DatasetArns": []any{"arn:aws:forecast:us-east-1:000000000000:dataset/none"}}), 400, "ResourceNotFoundException")
	h.now = h.now.Add(time.Minute)
	expect(t, h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": groupARN, "DatasetArns": []any{second, related, items}}), 200, "")
	updated := h.fc("DescribeDatasetGroup", map[string]any{"DatasetGroupArn": groupARN})
	if arns := anyList(updated.body["DatasetArns"]); len(arns) != 3 || arns[0] != second || updated.body["LastModificationTime"] != json.Number("1793966460.123") {
		t.Fatalf("updated %v", updated.body)
	}
	// Deleting a dataset leaves the group as it is, as documented.
	expect(t, h.fc("DeleteDataset", map[string]any{"DatasetArn": items}), 200, "")
	if arns := anyList(h.fc("DescribeDatasetGroup", map[string]any{"DatasetGroupArn": groupARN}).body["DatasetArns"]); len(arns) != 3 {
		t.Fatalf("group after dataset delete %v", arns)
	}
	expect(t, h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": groupARN, "DatasetArns": []any{}}), 200, "")
	expect(t, h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": "arn:aws:forecast:us-east-1:000000000000:dataset-group/none", "DatasetArns": []any{}}), 400, "ResourceNotFoundException")
	expect(t, h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": target, "DatasetArns": []any{}}), 400, "ResourceNotFoundException")
}

func TestForecastOperationsCheckTheirDocumentedActions(t *testing.T) {
	h, fake := newForecastHarness(t)
	dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
	fake.objects["data/sales.csv"] = []byte(fcCSV)
	group := str(h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "g", "Domain": "CUSTOM"}).body["DatasetGroupArn"])
	job := "arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/job"
	expect(t, h.fc("CreateDatasetImportJob", fcImport("job", dataset, "s3://data/sales.csv", nil)), 200, "")
	calls := []struct {
		op      string
		input   map[string]any
		checked []string
	}{
		{"CreateDatasetImportJob", fcImport("new", dataset, "s3://data/sales.csv", nil),
			[]string{"forecast:CreateDatasetImportJob " + strings.Replace(job, "/job", "/new", 1), "iam:PassRole " + fcRole}},
		{"CreateDatasetImportJob", fcImport("tagged", dataset, "s3://data/sales.csv", map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}),
			[]string{"forecast:CreateDatasetImportJob " + strings.Replace(job, "/job", "/tagged", 1), "iam:PassRole " + fcRole, "forecast:TagResource " + strings.Replace(job, "/job", "/tagged", 1)}},
		{"DescribeDatasetImportJob", map[string]any{"DatasetImportJobArn": job}, []string{"forecast:DescribeDatasetImportJob " + job}},
		{"ListDatasetImportJobs", map[string]any{}, []string{"forecast:ListDatasetImportJobs *"}},
		{"UpdateDatasetGroup", map[string]any{"DatasetGroupArn": group, "DatasetArns": []any{dataset}}, []string{"forecast:UpdateDatasetGroup " + group, "forecast:UpdateDatasetGroup " + dataset}},
		{"DeleteDatasetImportJob", map[string]any{"DatasetImportJobArn": job}, []string{"forecast:DeleteDatasetImportJob " + job}},
	}
	for _, c := range calls {
		// Every checked action, denied explicitly and implicitly, refuses the
		// call before anything changes.
		for _, checked := range c.checked {
			action, resource, _ := strings.Cut(checked, " ")
			for _, decision := range []string{"explicit", "implicit"} {
				before := h.fcState()
				if decision == "explicit" {
					h.policy.deny[action+" "+resource] = true
				} else {
					h.engine.cfg.Authorize = func(ctx context.Context, principal, a, r string) (string, error) {
						if a == action && r == resource {
							return "implicit-deny", nil
						}
						return h.policy.authorize(ctx, principal, a, r)
					}
				}
				r := h.fc(c.op, c.input)
				delete(h.policy.deny, action+" "+resource)
				h.engine.cfg.Authorize = h.policy.authorize
				if r.status != 403 || r.code() != "AccessDeniedException" || h.fcState() != before {
					t.Fatalf("%s denied %s %s: %d %s", c.op, decision, checked, r.status, r.raw)
				}
			}
		}
		h.policy.calls = nil
		expect(t, h.fc(c.op, c.input), 200, "")
		var got []string
		for _, call := range h.policy.calls {
			got = append(got, strings.TrimPrefix(call, "simulator-admin "))
		}
		if strings.Join(got, "|") != strings.Join(c.checked, "|") {
			t.Fatalf("%s checked %v, want %v", c.op, got, c.checked)
		}
	}
	// A denied call on a missing job answers alike: nothing is disclosed.
	h.policy.deny["forecast:DescribeDatasetImportJob"] = true
	expect(t, h.fc("DescribeDatasetImportJob", map[string]any{"DatasetImportJobArn": job + "x"}), 403, "AccessDeniedException")
}

// Creating a dataset or dataset group with tags also needs forecast:TagResource.
func TestForecastCreateWithTagsRequiresTagResource(t *testing.T) {
	h, _ := newForecastHarness(t)
	tags := []any{map[string]any{"Key": "team", "Value": "a"}}
	for _, c := range []struct {
		op, member, arn string
		input           map[string]any
	}{
		{"CreateDataset", "DatasetName", "dataset/", forecastDatasetInput(nil)},
		{"CreateDatasetGroup", "DatasetGroupName", "dataset-group/", map[string]any{"Domain": "RETAIL"}},
	} {
		with := func(name string, tagged bool) map[string]any {
			input := map[string]any{}
			for k, v := range c.input {
				input[k] = v
			}
			input[c.member] = name
			if tagged {
				input["Tags"] = tags
			}
			return input
		}
		h.policy.deny["forecast:TagResource"] = true
		expect(t, h.fc(c.op, with("denied", true)), 403, "AccessDeniedException")
		h.policy.calls = nil
		expect(t, h.fc(c.op, with("untagged", false)), 200, "")
		if len(h.policy.calls) != 1 {
			t.Fatalf("%s without tags checked %v", c.op, h.policy.calls)
		}
		delete(h.policy.deny, "forecast:TagResource")
		h.policy.calls = nil
		expect(t, h.fc(c.op, with("tagged", true)), 200, "")
		if len(h.policy.calls) != 2 || h.policy.calls[1] != "simulator-admin forecast:TagResource arn:aws:forecast:us-east-1:000000000000:"+c.arn+"tagged" {
			t.Fatalf("%s with tags checked %v", c.op, h.policy.calls)
		}
	}
	if n := h.fcRows("SELECT count(*) FROM aws_catalog_resources WHERE name='denied'"); n != 0 {
		t.Fatalf("denied creates stored %d rows", n)
	}
	expect(t, h.fc("CreateDataset", forecastDatasetInput(map[string]any{"DatasetName": "encrypted",
		"EncryptionConfig": map[string]any{"RoleArn": fcRole, "KMSKeyArn": "arn:aws:kms:us-east-1:000000000000:key/k"}})), 400, "InvalidInputException")
}

func TestForecastStateIsRegionalSurvivesRestartAndLoadsPreviousRows(t *testing.T) {
	h, fake := newForecastHarness(t)
	// Rows exactly as the previous release stored them.
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('forecast','us-east-1','dataset','','old','old','arn:aws:forecast:us-east-1:000000000000:dataset/old',
 '{"CreationTime":"2026-10-01T00:00:00Z","DataFrequency":"1min","DatasetArn":"arn:aws:forecast:us-east-1:000000000000:dataset/old","DatasetName":"old","DatasetType":"TARGET_TIME_SERIES","Domain":"CUSTOM","LastModificationTime":"2026-10-01T00:00:00Z","Schema":{"Attributes":[{"AttributeName":"timestamp","AttributeType":"timestamp"},{"AttributeName":"target_value","AttributeType":"float"}]},"Status":"ACTIVE"}','{}',5,1)`,
		`INSERT INTO aws_catalog_resources VALUES('forecast','us-east-1','datasetGroup','','oldgroup','oldgroup','arn:aws:forecast:us-east-1:000000000000:dataset-group/oldgroup',
 '{"CreationTime":"2026-10-01T00:00:00Z","DatasetGroupArn":"arn:aws:forecast:us-east-1:000000000000:dataset-group/oldgroup","DatasetGroupName":"oldgroup","Domain":"CUSTOM","LastModificationTime":"2026-10-01T00:00:00Z","Status":"ACTIVE"}','{}',6,1)`)
	engine, err := New(h.db, h.engine.cfg, []*Service{forecast})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	old := "arn:aws:forecast:us-east-1:000000000000:dataset/old"
	oldGroup := "arn:aws:forecast:us-east-1:000000000000:dataset-group/oldgroup"
	if g := h.fc("DescribeDatasetGroup", map[string]any{"DatasetGroupArn": oldGroup}); g.status != 200 || g.body["DatasetArns"] != nil {
		t.Fatalf("old group %v", g.raw)
	}
	expect(t, h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": oldGroup, "DatasetArns": []any{old}}), 200, "")
	fake.objects["data/old.csv"] = []byte("2026-01-01 00:00:00,1\n")
	expect(t, h.fc("CreateDatasetImportJob", fcImport("first", old, "s3://data/old.csv", nil)), 200, "")
	// Another Region sees nothing.
	for _, op := range []string{"ListDatasetImportJobs"} {
		r := h.jsonIn("ap-northeast-1", "forecast", op, map[string]any{})
		if len(anyList(r.body["DatasetImportJobs"])) != 0 {
			t.Fatalf("other Region lists %v", r.raw)
		}
	}
	expect(t, h.jsonIn("ap-northeast-1", "forecast", "DescribeDatasetImportJob", map[string]any{"DatasetImportJobArn": "arn:aws:forecast:us-east-1:000000000000:dataset-import-job/old/first"}), 400, "ResourceNotFoundException")
	// A new engine over the same database serves the same state.
	engine, err = New(h.db, h.engine.cfg, []*Service{forecast})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if job := h.fcJob("arn:aws:forecast:us-east-1:000000000000:dataset-import-job/old/first"); job["Status"] != "ACTIVE" {
		t.Fatalf("after restart %v", job)
	}
	if arns := anyList(h.fc("DescribeDatasetGroup", map[string]any{"DatasetGroupArn": oldGroup}).body["DatasetArns"]); len(arns) != 1 {
		t.Fatalf("group after restart %v", arns)
	}
}

func TestForecastTrainingAndForecastOperationsStayUnbound(t *testing.T) {
	h, _ := newForecastHarness(t)
	for _, op := range []string{"CreatePredictor", "CreateAutoPredictor", "DescribePredictor", "ListPredictors", "CreateForecast", "DescribeForecast", "ListForecasts",
		"CreateForecastExportJob", "CreateExplainability", "CreateMonitor", "CreateWhatIfAnalysis", "GetAccuracyMetrics", "StopResource", "ResumeResource", "DeleteResourceTree"} {
		expect(t, h.fc(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestForecastConcurrentImportsNeverFail(t *testing.T) {
	h, fake := newForecastHarness(t)
	dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
	group := str(h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "g", "Domain": "CUSTOM"}).body["DatasetGroupArn"])
	fake.objects["data/sales.csv"] = []byte(fcCSV)
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := range 16 {
		wg.Go(func() {
			var r reply
			if i%2 == 0 {
				r = h.fc("CreateDatasetImportJob", fcImport(fmt.Sprintf("job%d", i%4), dataset, "s3://data/sales.csv", map[string]any{"ImportMode": "INCREMENTAL"}))
			} else {
				r = h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": group, "DatasetArns": []any{dataset}})
			}
			if r.status >= 500 {
				failures <- r.raw
			}
		})
	}
	wg.Wait()
	close(failures)
	for f := range failures {
		t.Fatal(f)
	}
	if n := h.fcRows("SELECT count(*) FROM aws_catalog_resources WHERE kind='datasetImportJob'"); n != 2 {
		t.Fatalf("jobs %d", n)
	}
}

// Every Forecast native write completes or leaves all tables as they were
// when a storage operation fails, and a retry then succeeds.
func TestForecastStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	setup := func(call func(h *harness, dataset, group string) reply) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
			engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{forecast})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			fake := &fcFake{objects: map[string][]byte{"data/sales.csv": []byte(fcCSV)}, roles: map[string]func(string, string) bool{fcRole: func(string, string) bool { return true }}}
			h.engine.cfg.ForecastS3 = fake.bridge()
			dataset := h.fcDataset("sales", "TARGET_TIME_SERIES")
			expect(t, h.fc("CreateDatasetImportJob", fcImport("first", dataset, "s3://data/sales.csv", nil)), 200, "")
			group := str(h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "g", "Domain": "CUSTOM"}).body["DatasetGroupArn"])
			return func(context.Context) error {
				if r := call(h, dataset, group); r.status != 200 {
					return fmt.Errorf("status %d %s", r.status, r.raw)
				}
				return nil
			}
		}
	}
	job := "arn:aws:forecast:us-east-1:000000000000:dataset-import-job/sales/first"
	for name, call := range map[string]func(h *harness, dataset, group string) reply{
		"CreateDatasetImportJob": func(h *harness, dataset, _ string) reply {
			return h.fc("CreateDatasetImportJob", fcImport("second", dataset, "s3://data/sales.csv", map[string]any{"ImportMode": "INCREMENTAL", "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}))
		},
		"UpdateDatasetGroup": func(h *harness, dataset, group string) reply {
			return h.fc("UpdateDatasetGroup", map[string]any{"DatasetGroupArn": group, "DatasetArns": []any{dataset}})
		},
		"DeleteDatasetImportJob": func(h *harness, _, _ string) reply {
			return h.fc("DeleteDatasetImportJob", map[string]any{"DatasetImportJobArn": job})
		},
		"CreateDatasetGroup": func(h *harness, dataset, _ string) reply {
			return h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "h", "Domain": "CUSTOM", "DatasetArns": []any{dataset}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup(call))
			sweepFaultsMode(t, faultRecover, setup(call))
		})
	}
	for name, call := range map[string]func(h *harness, dataset, group string) reply{
		"DescribeDatasetImportJob": func(h *harness, _, _ string) reply {
			return h.fc("DescribeDatasetImportJob", map[string]any{"DatasetImportJobArn": job})
		},
		"ListDatasetImportJobs": func(h *harness, _, _ string) reply { return h.fc("ListDatasetImportJobs", map[string]any{}) },
	} {
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultReported, setup(call)) })
	}
}
