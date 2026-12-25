package monitoring

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	root   = "/monitoring/v3/projects/local-project/"
	orders = "custom.googleapis.com/shop/orders"
)

type bench struct {
	*testing.T
	path    string
	store   *core.Store
	engine  *Engine
	subject string
	now     time.Time
}

func newBench(t *testing.T) *bench {
	b := &bench{T: t, path: filepath.Join(t.TempDir(), "state.db"), subject: "owner", now: time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)}
	b.open()
	t.Cleanup(func() { b.store.Close() })
	return b
}

func (b *bench) open() {
	b.Helper()
	var err error
	if b.store, err = core.New(b.path); err != nil {
		b.Fatal(err)
	}
	b.engine, err = New(b.store.Database(), Config{Project: "local-project", Number: "100000000001", Owner: "owner",
		Subject: func(context.Context) (string, bool) { return b.subject, true }, Now: func() time.Time { return b.now }})
	if err != nil {
		b.Fatal(err)
	}
}

func (b *bench) call(method, path, body string, code int, part string) string {
	b.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if !Owns(r) {
		b.Fatal(path)
	}
	b.engine.ServeHTTP(w, r)
	if reply := w.Body.String(); w.Code != code || !strings.Contains(reply, part) {
		b.Errorf("%s %s %.400s: %d %.900s, not %s", method, path, body, w.Code, reply, part)
	}
	return w.Body.String()
}

// series is a time series of a request to write, whose point has this value at
// this time of 2027-01-15.
func series(metric, labels, clock, value, more string) string {
	return `{"metric":{"type":"` + metric + `","labels":{` + labels + `}},"resource":{"type":"global"},"points":[{"interval":{"endTime":"2027-01-15T` + clock + `Z"` + more + `},"value":{` + value + `}}]}`
}

func (b *bench) write(all ...string) {
	b.Helper()
	b.call("POST", root+"timeSeries", `{"timeSeries":[`+strings.Join(all, ",")+`]}`, 200, "{}")
}

// get lists the metric in the hour from 07:00 to 08:00, with more parameters
// in the form name=value.
func (b *bench) get(filter string, code int, part string, more ...string) string {
	b.Helper()
	q := url.Values{"filter": {filter}, "interval.startTime": {"2027-01-15T07:00:00Z"}, "interval.endTime": {"2027-01-15T08:00:00Z"}}
	for _, parameter := range more {
		name, value, _ := strings.Cut(parameter, "=")
		if q.Add(name, value); strings.HasPrefix(name, "interval") {
			q.Set(name, value)
		}
	}
	return b.call("GET", root+"timeSeries?"+q.Encode(), "", code, part)
}

var member = regexp.MustCompile(`"nextPageToken":"([^"]+)"`)

// TestTimeSeries follows a metric from its first points to its end.
func TestTimeSeries(t *testing.T) {
	b := newBench(t)
	b.write(series(orders, `"shop":"a"`, "07:10:00", `"int64Value":"9007199254740993"`, ""), series(orders, `"till":"1"`, "07:10:00", `"int64Value":5`, ""))
	b.call("GET", root+"metricDescriptors/"+orders, "", 200, `{"name":"projects/local-project/metricDescriptors/custom.googleapis.com/shop/orders","type":"custom.googleapis.com/shop/orders","labels":[{"key":"shop"},{"key":"till"}],"metricKind":"GAUGE","valueType":"INT64","description":"Auto created custom metric."}`)
	b.call("POST", root+"metricDescriptors", `{"type":"`+orders+`","metricKind":"GAUGE","valueType":"INT64","unit":"1","labels":[{"key":"open","valueType":"BOOL"}]}`, 200, `"labels":[{"key":"open","valueType":"BOOL"},{"key":"shop"},{"key":"till"}]`)
	b.call("POST", root+"metricDescriptors", `{"type":"`+orders+`","metricKind":"GAUGE","valueType":"DOUBLE"}`, 400, "cannot change")
	b.call("POST", root+"metricDescriptors", `{"type":"compute.googleapis.com/x","metricKind":"GAUGE","valueType":"DOUBLE"}`, 400, "custom.googleapis.com")
	b.call("POST", root+"metricDescriptors", `{"type":"`+orders+`/2","metricKind":"DELTA","valueType":"DOUBLE"}`, 400, "CUMULATIVE")

	// One bad time series does not stop the others, and the error counts both.
	b.call("POST", root+"timeSeries", `{"timeSeries":[`+series(orders, `"shop":"a"`, "07:10:04", `"int64Value":1`, "")+","+series(orders, `"till":"1"`, "07:20:00", `"int64Value":6`, "")+`]}`, 400,
		`"details":[{"@type":"type.googleapis.com/google.monitoring.v3.CreateTimeSeriesSummary","errors":[{"pointCount":1,"status":{"code":3,"message":"The points of a time series must be at least 5 seconds apart."}}],"successPointCount":1,"totalPointCount":2}]`)
	for given, reason := range map[string]string{
		series(orders, `"shop":"a"`, "07:09:00", `"int64Value":1`, ""):                                                                              "not later",
		series(orders, `"shop":"a"`, "07:30:00", `"doubleValue":1`, ""):                                                                             "with values of the type INT64",
		series(orders, `"shop":"a"`, "07:30:00", `"int64Value":1,"doubleValue":1`, ""):                                                              "exactly one",
		series(orders, `"shop":"a"`, "07:30:00", `"int64Value":1`, `,"startTime":"2027-01-15T07:00:00Z"`):                                           "GAUGE",
		series(orders, `"shop":"a"`, "08:30:00", `"int64Value":1`, ""):                                                                              "5 minutes",
		strings.Replace(series(orders, "", "07:30:00", `"int64Value":1`, ""), "01-15", "01-13", 1):                                                  "25 hours",
		`{"valueType":"DOUBLE",` + series(orders, "", "07:30:00", `"int64Value":1`, "")[1:]:                                                         "The valueType is",
		`{"metricKind":"CUMULATIVE",` + series(orders+"/total", "", "07:30:00", `"int64Value":1`, "")[1:]:                                           "start time before its end time",
		series(orders+"/twice", "", "07:30:00", `"int64Value":1`, "") + "," + series(orders+"/twice", "", "07:40:00", `"int64Value":1`, ""):         "only one point",
		series(orders, `"city":"a"`, "07:30:00", `"int64Value":1`, ""):                                                                              "no label",
		series(orders, `"open":"maybe"`, "07:30:00", `"int64Value":1`, ""):                                                                          "BOOL",
		strings.Replace(series(orders, "", "07:30:00", `"int64Value":1`, ""), "global", "generic_node", 1):                                          "all labels",
		strings.Replace(series(orders, "", "07:30:00", `"int64Value":1`, ""), "global", "cloudsql_database", 1):                                     "monitoredResourceDescriptors.list",
		series(orders, "", "07:30:00", `"stringValue":"x"`, ""):                                                                                     "text",
		series(orders, "", "07:30:00", `"distributionValue":{"count":2,"bucketOptions":{"explicitBuckets":{"bounds":[1]}},"bucketCounts":[1]}`, ""): "sum of bucketCounts",
	} {
		b.call("POST", root+"timeSeries", `{"timeSeries":[`+given+`]}`, 400, reason)
	}

	// The points of a time series come from the latest to the first one, and a
	// page goes on after the last point of the one before.
	all := b.get(`metric.type = "`+orders+`"`, 200, `{"timeSeries":[{"metric":{"type":"custom.googleapis.com/shop/orders","labels":{"shop":"a"}},"resource":{"type":"global","labels":{"project_id":"local-project"}},"metricKind":"GAUGE","valueType":"INT64","points":[{"interval":{"startTime":"2027-01-15T07:10:00Z","endTime":"2027-01-15T07:10:00Z"},"value":{"int64Value":"9007199254740993"}}]}`)
	value := regexp.MustCompile(`int64Value":"(\d+)"`)
	want, found, next := fmt.Sprint(value.FindAllStringSubmatch(all, -1)), [][]string{}, ""
	for range 3 {
		reply := b.get(`metric.type = "`+orders+`"`, 200, "", "pageSize=1", "pageToken="+next)
		var page struct{ NextPageToken string }
		if err := json.Unmarshal([]byte(reply), &page); err != nil {
			t.Fatal(err)
		}
		found, next = append(found, value.FindAllStringSubmatch(reply, -1)...), page.NextPageToken
	}
	if fmt.Sprint(found) != want || len(found) != 3 || next != "" {
		t.Error(found, next, want)
	}
	if headers := b.get(`metric.type = "`+orders+`"`, 200, `"till":"1"`, "view=HEADERS"); strings.Contains(headers, "points") {
		t.Error(headers)
	}
	for filter, shown := range map[string]string{
		`metric.labels.shop = "a"`: "a", `metric.label.shop != "a"`: "1", `metric.labels:till`: "1", `metric.labels.till > 0 AND resource.type = "global"`: "1", `metric.labels.till:"2"`: "",
		`(metric.labels.shop = "b" OR metric.labels.till = one_of("1", "2"))`: "1", `metric.labels.shop = starts_with("a") project = 100000000001`: "a", `resource.labels.project_id = "other"`: "",
		`metric.labels.shop = monitoring.regex.full_match("[a-c]")`: "a", `metric.labels.shop != ends_with("a")`: "1", `metric.labels.shop = has_substring("b")`: "",
	} {
		reply := b.get(`metric.type = "`+orders+`" AND `+filter, 200, "")
		if a, one := strings.Contains(reply, `"shop":"a"`), strings.Contains(reply, `"till":"1"`); a != (shown == "a") || one != (shown == "1") {
			t.Error(filter, reply)
		}
	}
	for filter, reason := range map[string]string{
		"": "one type", `metric.type = starts_with("custom")`: "one type", `metric.type = "a" metric.type = "b"`: "two types", `group.id = 1`: "can name", `metric.type "a"`: "operator",
		`metric.type = lower("a")`: "functions", `metric.labels = "a"`: "label", `metric.type = "a" AND NOT resource.type = "b"`: "NOT", `metric.type > "a"`: "number",
	} {
		b.get(filter, 400, reason)
	}
	b.get(`metric.type = "custom.googleapis.com/none"`, 404, "NOT_FOUND")
	b.get(`metric.type = "`+orders+`"`, 400, "before interval.endTime", "interval.startTime=2027-01-15T08:00:00Z")
	b.get(`metric.type = "`+orders+`"`, 400, "20000 alignment periods", "interval.startTime=2027-01-01T00:00:00Z", "aggregation.alignmentPeriod=60s", "aggregation.perSeriesAligner=ALIGN_MEAN")
	other := member.FindStringSubmatch(b.get(`metric.type = "`+orders+`"`, 200, "", "pageSize=1"))[1]
	b.get(`metric.type = "`+orders+`" metric.labels.shop = "a"`, 400, "page token", "pageSize=1", "pageToken="+other)
	b.call("GET", root+"metricDescriptors?filter="+url.QueryEscape(`metric.type = starts_with("custom.googleapis.com/shop")`)+"&activeOnly=true", "", 200, orders)
	b.call("GET", root+"monitoredResourceDescriptors?filter="+url.QueryEscape(`resource.label:node_id`), "", 200, `{"resourceDescriptors":[{"name":"projects/local-project/monitoredResourceDescriptors/generic_node"`)
	b.call("GET", root+"monitoredResourceDescriptors/gce_instance", "", 200, `{"key":"project_id"},{"key":"instance_id"},{"key":"zone"}`)
	b.call("POST", root+"timeSeries:query", `{}`, 501, "MQL")

	b.store.Close()
	b.open()
	b.get(`metric.type = "`+orders+`"`, 200, "9007199254740993")
	b.call("DELETE", root+"metricDescriptors/"+orders, "", 200, "{}")
	b.call("DELETE", root+"metricDescriptors/"+orders, "", 404, "NOT_FOUND")
	b.write(series(orders, "", "07:00:01", `"boolValue":true`, ""))
	if reply := b.get(`metric.type = "`+orders+`"`, 200, `"boolValue":true`); strings.Contains(reply, "int64Value") {
		t.Error("the points of a deleted metric are back:", reply)
	}
	b.subject = "somebody"
	b.get(`metric.type = "`+orders+`"`, 403, "PERMISSION_DENIED")
	b.call("POST", root+"timeSeries", `{}`, 403, "PERMISSION_DENIED")
}

// TestAggregation aligns and reduces the points of a gauge, a counter that
// starts again, a flag and a distribution. Every period has 30 minutes.
func TestAggregation(t *testing.T) {
	b := newBench(t)
	const gauge, counter, flag, spread = "custom.googleapis.com/gauge", "custom.googleapis.com/counter", "custom.googleapis.com/flag", "custom.googleapis.com/spread"
	const fallen = "custom.googleapis.com/fallen"
	kind := func(kind, series string) string { return `{"metricKind":"` + kind + `",` + series[1:] }
	since := func(clock string) string { return `,"startTime":"2027-01-15T` + clock + `Z"` }
	buckets := func(counts, count string) string {
		return `"distributionValue":{"count":` + count + `,"mean":2,"bucketOptions":{"linearBuckets":{"numFiniteBuckets":2,"width":10,"offset":0}},"bucketCounts":[` + counts + `]}`
	}
	b.write(series(gauge, `"zone":"a","n":"1"`, "07:10:00", `"int64Value":4`, ""), series(gauge, `"zone":"a","n":"2"`, "07:20:00", `"int64Value":10`, ""), series(gauge, `"zone":"b","n":"1"`, "07:30:00", `"int64Value":1`, ""))
	b.write(series(gauge, `"zone":"a","n":"1"`, "07:30:00", `"int64Value":8`, ""))
	b.write(series(gauge, `"zone":"a","n":"1"`, "07:50:00", `"int64Value":2`, ""))
	b.write(kind("CUMULATIVE", series(counter, "", "06:40:00", `"int64Value":10`, since("06:00:00"))))
	b.write(kind("CUMULATIVE", series(counter, "", "07:20:00", `"int64Value":50`, since("06:00:00"))))
	b.write(kind("CUMULATIVE", series(counter, "", "07:40:00", `"int64Value":30`, since("07:30:00"))))
	b.call("POST", root+"timeSeries", `{"timeSeries":[`+kind("CUMULATIVE", series(counter, "", "07:50:00", `"int64Value":1`, since("07:35:00")))+`]}`, 400, "start time of a cumulative point")
	b.write(kind("CUMULATIVE", series(fallen, "", "07:10:00", `"int64Value":10`, since("07:00:00"))))
	b.write(kind("CUMULATIVE", series(fallen, "", "07:20:00", `"int64Value":4`, since("07:00:00"))))
	b.write(series(flag, "", "07:10:00", `"boolValue":true`, ""))
	b.write(series(flag, "", "07:20:00", `"boolValue":false`, ""))
	b.write(series(spread, `"n":"1"`, "07:10:00", buckets("0,2,2", "4"), ""), series(spread, `"n":"2"`, "07:20:00", buckets("0,0,4", "4"), ""))

	value := regexp.MustCompile(`"endTime":"2027-01-15T(\d\d:\d\d):00Z"},"value":\{"(\w+)Value":(?:"([^"]+)"|([\w.+-]+))`)
	for _, test := range []struct{ metric, more, want string }{
		{gauge, "ALIGN_MEAN", "07:30 double 6, 08:00 double 2, 07:30 double 1, 07:30 double 10"},
		{gauge, "ALIGN_SUM", "07:30 int64 12, 08:00 int64 2, 07:30 int64 1, 07:30 int64 10"},
		{gauge, "ALIGN_MAX REDUCE_SUM", "07:30 int64 19, 08:00 int64 2"},
		{gauge, "ALIGN_MIN REDUCE_MEAN metric.label.zone", "07:30 double 7, 08:00 double 2, 07:30 double 1"},
		{gauge, "ALIGN_COUNT REDUCE_MAX resource.type", "07:30 int64 2, 08:00 int64 1"},
		{gauge, "ALIGN_NEXT_OLDER REDUCE_COUNT", "07:30 int64 3, 08:00 int64 1"},
		{gauge, "ALIGN_NEXT_OLDER REDUCE_PERCENTILE_50", "07:30 double 8, 08:00 double 2"},
		{gauge, "ALIGN_STDDEV REDUCE_MIN", "07:30 double 0, 08:00 double 0"},
		{gauge, "ALIGN_INTERPOLATE", "07:30 int64 8, 07:30 int64 1"},
		// 30 of 40 are after 07:00, all before 07:30, and 30 since it started again.
		{counter, "ALIGN_DELTA", "07:30 int64 20, 08:00 int64 30"},
		{counter, "ALIGN_RATE", "07:30 double 0.016666666666666666, 08:00 double 0.05"},
		{fallen, "ALIGN_DELTA", "07:30 int64 14"}, // less than before: it started again
		{flag, "ALIGN_FRACTION_TRUE", "07:30 double 0.5"},
		{flag, "ALIGN_COUNT_FALSE", "07:30 int64 1"},
		{flag, "ALIGN_NEXT_OLDER REDUCE_COUNT_TRUE", "07:30 int64 0"},
		{spread, "ALIGN_PERCENTILE_50", "07:30 double 10, 07:30 double 15"},
		{spread, "ALIGN_SUM REDUCE_PERCENTILE_50", "07:30 double 13.333333333333334"},
		{spread, "ALIGN_SUM REDUCE_MEAN", "07:30 double 2"},
	} {
		parameters := []string{"aggregation.alignmentPeriod=1800s"}
		for i, text := range strings.Fields(test.more) {
			parameters = append(parameters, []string{"aggregation.perSeriesAligner=", "aggregation.crossSeriesReducer=", "aggregation.groupByFields="}[i]+text)
		}
		found := []string{}
		reply := b.get(`metric.type="`+test.metric+`"`, 200, "", parameters...)
		for _, one := range strings.Split(reply, `"metric":`)[1:] {
			points := value.FindAllStringSubmatch(one, -1)
			for i := range points { // they come from the latest to the first
				at := points[len(points)-1-i]
				found = append(found, at[1]+" "+at[2]+" "+at[3]+at[4])
			}
		}
		if got := strings.Join(found, ", "); got != test.want {
			t.Errorf("%s %s: %s, not %s in %s", test.metric, test.more, got, test.want, reply)
		}
	}

	// A second aggregation takes the result of the first one.
	b.get(`metric.type="`+gauge+`"`, 200, `"labels":{"project_id":"local-project"}},"metricKind":"GAUGE","valueType":"DOUBLE","points":[{"interval":{"startTime":"2027-01-15T08:00:00Z","endTime":"2027-01-15T08:00:00Z"},"value":{"doubleValue":9.5}}]}]`,
		"aggregation.alignmentPeriod=1800s", "aggregation.perSeriesAligner=ALIGN_MAX", "aggregation.crossSeriesReducer=REDUCE_SUM", "aggregation.groupByFields=metric.label.zone", "aggregation.groupByFields=resource.label.project_id",
		"secondaryAggregation.alignmentPeriod=3600s", "secondaryAggregation.perSeriesAligner=ALIGN_MAX", "secondaryAggregation.crossSeriesReducer=REDUCE_PERCENTILE_50", "interval.startTime=2027-01-15T07:30:00Z", "pageSize=9")
	b.get(`metric.type="`+counter+`"`, 200, `"metricKind":"DELTA","valueType":"INT64","points":[{"interval":{"startTime":"2027-01-15T07:30:00Z","endTime":"2027-01-15T08:00:00Z"}`, "aggregation.alignmentPeriod=1800s", "aggregation.perSeriesAligner=ALIGN_DELTA")
	for _, test := range [][]string{
		{gauge, "ALIGN_RATE", "60s", "cannot be used"}, {counter, "ALIGN_MEAN", "60s", "cannot be used"}, {gauge, "ALIGN_PERCENT_CHANGE", "60s", "does not compute"}, {gauge, "ALIGN_MEAN", "59s", "60 seconds"},
		{flag, "ALIGN_NEXT_OLDER", "60s", "which the aligner gives"}, {gauge, "ALIGN_MEAN", "", "alignmentPeriod"}, {gauge, "ALIGN_NONE", "60s", "perSeriesAligner"}, {gauge, "ALIGN_BEST", "60s", "one of"},
	} {
		b.get(`metric.type="`+test[0]+`"`, 400, test[3], "aggregation.perSeriesAligner="+test[1], "aggregation.alignmentPeriod="+test[2], "aggregation.crossSeriesReducer=REDUCE_SUM")
	}
}

// TestDistributions takes apart what it has put together.
func TestDistributions(t *testing.T) {
	read := func(text string) *distribution {
		d := &distribution{}
		if err := json.Unmarshal([]byte(text), d); err != nil {
			t.Fatal(err)
		}
		if err := d.check(); err != nil {
			t.Fatal(err)
		}
		return d
	}
	const options = `"bucketOptions":{"exponentialBuckets":{"numFiniteBuckets":2,"growthFactor":2,"scale":1}}`
	one := read(`{"count":2,"mean":2,"sumOfSquaredDeviation":2,"bucketCounts":[0,1,1],` + options + `}`) // 1 and 3
	two := read(`{"count":1,"mean":8,"bucketCounts":[0,0,0,1],` + options + `}`)
	both, err := one.plus(two, 1)
	if err != nil || both.Count != 3 || both.Mean != 4 || math.Abs(float64(both.Squares)-26) > 1e-9 { // of 1, 3 and 8
		t.Fatal(both, err)
	}
	if back, err := both.plus(two, -1); err != nil || back.Count != 2 || back.Mean != 2 || math.Abs(float64(back.Squares)-2) > 1e-9 || back.less(one) || !back.less(two) {
		t.Error(back, err)
	}
}

// TestRoom fills the store: the oldest points and idle time series make room.
func TestRoom(t *testing.T) {
	b := newBench(t)
	b.write(series(orders, `"n":"0"`, "07:00:00", `"int64Value":1`, ""))
	db := b.store.Database()
	if _, err := db.Exec(`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<?1)
		INSERT INTO gcp_metric_series(project, type, identity, began, ended) SELECT 'local-project', ?2, '{"m":{"n":"'||i||'"}}', 0, CASE i WHEN 1 THEN 0 ELSE ?3 END FROM s`, maxSeries-1, orders, b.now.UnixMicro()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM s WHERE i<?1)
		INSERT INTO gcp_metric_points(series, ended, began, size, value) SELECT (SELECT max(id) FROM gcp_metric_series), ?2+i, ?2+i, 80, CAST('{"int64Value":"1"}' AS BLOB) FROM s`, maxPoints, b.now.Add(-time.Hour).UnixMicro()); err != nil {
		t.Fatal(err)
	}
	b.call("POST", root+"timeSeries", `{"timeSeries":[`+series(orders, `"n":"x"`, "07:59:00", `"int64Value":1`, "")+","+series(orders, `"n":"y"`, "07:59:00", `"int64Value":1`, "")+`]}`, 429, `"successPointCount":1`)
	var points, left int
	if err := db.QueryRow("SELECT (SELECT count(*) FROM gcp_metric_points), (SELECT count(*) FROM gcp_metric_series)").Scan(&points, &left); err != nil {
		t.Fatal(err)
	}
	// The time series that had no points here are gone as well.
	if points > maxPoints*9/10+1 || points < maxPoints*8/10 || left != 2 {
		t.Error(points, left)
	}
}
