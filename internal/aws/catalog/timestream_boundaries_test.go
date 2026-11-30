package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

func TestTimestreamProjectionAndCommonAttributeAgreement(t *testing.T) {
	h, tbl := timeTestTable(t)
	ns := h.now.Add(-3 * time.Minute).UnixNano()
	units := []struct {
		kind, value, unit string
		scale             int64
	}{{"DOUBLE", "20.5", "SECONDS", 1e9}, {"BOOLEAN", "TRUE", "MILLISECONDS", 1e6}, {"VARCHAR", "measured", "MICROSECONDS", 1e3}, {"BIGINT", "00042", "NANOSECONDS", 1}}
	for i, u := range units {
		stamp := ns + int64(i)*int64(time.Second)
		r := h.json1("timestream-write", "WriteRecords", map[string]any{"DatabaseName": tbl["DatabaseName"], "TableName": tbl["TableName"], "CommonAttributes": map[string]any{"Dimensions": []any{map[string]any{"Name": "rack", "Value": "west"}}, "TimeUnit": u.unit}, "Records": []any{map[string]any{"Dimensions": []any{map[string]any{"Name": "location", "Value": "lab"}}, "MeasureName": u.kind, "MeasureValueType": u.kind, "MeasureValue": u.value, "Time": strconv.FormatInt(stamp/u.scale, 10)}}})
		if r.status != 200 || !strings.Contains(r.raw, `"MemoryStore":1`) {
			t.Fatal(i, r.status, r.raw)
		}
	}
	r := h.json1("timestream-query", "Query", map[string]any{"QueryString": `SELECT time,measure_name,measure_value::boolean,measure_value::varchar,rack,"location",absent FROM science.measurements ORDER BY time DESC LIMIT 4`})
	if r.status != 200 {
		t.Fatal(r.raw)
	}
	got := r.body["Rows"].([]any)
	if len(got) != 4 {
		t.Fatal(r.raw)
	}
	for i, rr := range got {
		d := rr.(map[string]any)["Data"].([]any)
		expect := units[3-i]
		if d[0].(map[string]any)["ScalarValue"] != time.Unix(0, ns+int64(3-i)*int64(time.Second)).UTC().Format("2006-01-02 15:04:05.000000000") || d[1].(map[string]any)["ScalarValue"] != expect.kind || d[4].(map[string]any)["ScalarValue"] != "west" || d[5].(map[string]any)["ScalarValue"] != "lab" || d[6].(map[string]any)["NullValue"] != true {
			t.Fatal(i, r.raw)
		}
	}
	if !strings.Contains(r.raw, `"ScalarValue":"true"`) || !strings.Contains(r.raw, `"ScalarValue":"measured"`) {
		t.Fatal(r.raw)
	}
	empty := h.json1("timestream-query", "Query", map[string]any{"QueryString": `SELECT time FROM science.measurements WHERE measure_name='couldn''t match'`})
	if empty.status != 200 || len(empty.body["Rows"].([]any)) != 0 {
		t.Fatal(empty.raw)
	}
}
func TestTimestreamRecordRejectionsPreserveAcceptedSibling(t *testing.T) {
	h, tbl := timeTestTable(t)
	seed := timeFixtureRecord(h, 0, "12", 1)
	if r := timeFixtureWrite(h, tbl, seed); r.status != 200 {
		t.Fatal(r.raw)
	}
	type bad struct {
		name, key string
		value     any
	}
	cases := []bad{
		{"missing measure", "MeasureName", ""}, {"bigint parsing", "MeasureValue", "abc"}, {"multi value", "MeasureValues", []any{map[string]any{"Name": "aux", "Type": "BIGINT", "Value": "1"}}},
		{"nonfinite double", "MeasureValue", "NaN"}, {"boolean parsing", "MeasureValue", "weird"}, {"unsupported scalar", "MeasureValueType", "TIMESTAMP"},
		{"negative timestamp", "Time", "-1"}, {"non numeric timestamp", "Time", "today"}, {"overflowed timestamp", "Time", "9223372036854775807"},
		{"late memory ingress", "Time", strconv.FormatInt(h.now.Add(-7*time.Hour).UnixMilli(), 10)}, {"future memory ingress", "Time", strconv.FormatInt(h.now.Add(time.Hour).UnixMilli(), 10)},
		{"record bytes", "MeasureValue", strings.Repeat("v", 2048)}, {"dimension too long", "Dimensions", []any{map[string]any{"Name": strings.Repeat("n", 61), "Value": "v"}}},
		{"duplicate dimension", "Dimensions", []any{map[string]any{"Name": "rack", "Value": "one"}, map[string]any{"Name": "rack", "Value": "two"}}},
		{"reserved dimension", "Dimensions", []any{map[string]any{"Name": "TiMe", "Value": "bad"}}},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			record := timeFixtureRecord(h, 100+i, "10", 1)
			switch c.name {
			case "nonfinite double":
				record["MeasureValueType"] = "DOUBLE"
			case "boolean parsing":
				record["MeasureValueType"] = "BOOLEAN"
			case "record bytes":
				record["MeasureValueType"] = "VARCHAR"
			}
			record[c.key] = c.value
			accepted := timeFixtureRecord(h, 300+i, strconv.Itoa(i), 1)
			r := timeFixtureWrite(h, tbl, record, accepted)
			if r.status != 400 {
				t.Fatal(c.name, r.raw)
			}
			if r.code() == "RejectedRecordsException" {
				got := r.body["RejectedRecords"].([]any)
				if len(got) != 1 || fmt.Sprint(got[0].(map[string]any)["RecordIndex"]) != "0" {
					t.Fatal(r.raw)
				}
				if rr := timeFixtureWrite(h, tbl, accepted); rr.code() != "RejectedRecordsException" {
					t.Fatal("accepted sibling was absent", rr.raw)
				}
			} else if r.code() != "ValidationException" {
				t.Fatal(r.raw)
			}
		})
	}
	dup := timeFixtureRecord(h, 0, "12", 1)
	dup["MeasureValueType"] = "DOUBLE"
	dup2 := timeFixtureRecord(h, 999, "12", 1)
	dup2["MeasureValueType"] = "DOUBLE"
	if r := timeFixtureWrite(h, tbl, dup, dup2); r.code() != "RejectedRecordsException" || len(r.body["RejectedRecords"].([]any)) != 2 {
		t.Fatal(r.raw)
	}
}
func TestTimestreamDiscoveryAndUnknownTable(t *testing.T) {
	h, tbl := timeTestTable(t)
	server := httptest.NewServer(h.engine)
	defer server.Close()
	for _, model := range []string{"timestream-write", "timestream-query"} {
		req, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		req.Header.Set("X-Amz-Target", "Timestream_20181101.DescribeEndpoints")
		sign(req, "timestream", "us-east-1")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || !strings.Contains(string(raw), strings.TrimPrefix(server.URL, "http://")) {
			t.Fatal(resp.StatusCode, string(raw), err)
		}
		if rr := h.json1(model, "DescribeEndpoints", map[string]any{}); rr.status != 400 || rr.code() != "ValidationException" {
			t.Fatal(rr.status, rr.raw)
		}
	}
	h.policy.deny["timestream:DescribeEndpoints *"] = true
	if r := h.json1("timestream-write", "DescribeEndpoints", map[string]any{}); r.status != 400 || r.code() != "AccessDeniedException" {
		t.Fatal(r.raw)
	}
	missing := map[string]any{"DatabaseName": "absent", "TableName": tbl["TableName"]}
	if r := timeFixtureWrite(h, missing, timeFixtureRecord(h, 1, "21", 2)); r.code() != "ResourceNotFoundException" || r.status != 400 {
		t.Fatal(r.raw)
	}
	for _, q := range []map[string]any{
		{"QueryString": "SELECT time FROM missing.table"}, {"QueryString": "SELECT time FROM science.measurements LIMIT 98765432109876543210"},
		{"QueryString": "SELECT measure_value::blob FROM science.measurements"}, {"QueryString": "SELECT time  time FROM science.measurements"},
		{"QueryString": "SELECT " + strings.Repeat("rack,", 16) + "time FROM science.measurements"},
		{"QueryString": "SELECT " + strings.Repeat("column", 700) + " FROM science.measurements"}, {"QueryString": timeFixtureQuery, "QueryInsights": map[string]any{"Mode": "ENABLED_WITH_RATE_CONTROL"}},
	} {
		r := h.json1("timestream-query", "Query", q)
		if r.status != 400 {
			t.Fatal(r.raw)
		}
	}
}
func TestTimestreamSnapshotCapacityAndRepair(t *testing.T) {
	h, tbl := timeTestTable(t)
	for i := range 3 {
		if r := timeFixtureWrite(h, tbl, timeFixtureRecord(h, i, strconv.Itoa(30+i), 1)); r.status != 200 {
			t.Fatal(r.raw)
		}
	}
	q := func(params map[string]any) reply { return h.json1("timestream-query", "Query", params) }
	key := strings.Repeat("k", 33)
	params := map[string]any{"QueryString": timeFixtureQuery, "ClientToken": key, "MaxRows": 1}
	first := q(params)
	if first.status != 200 {
		t.Fatal(first.raw)
	}
	p1 := first.body["NextToken"]
	page := q(map[string]any{"QueryString": timeFixtureQuery, "NextToken": p1, "MaxRows": 2})
	if page.status != 400 {
		t.Fatal(page.raw)
	}
	page = q(map[string]any{"QueryString": timeFixtureQuery, "NextToken": p1})
	p2 := page.body["NextToken"]
	if p2 == nil {
		t.Fatal(page.raw)
	}
	last := q(map[string]any{"QueryString": timeFixtureQuery, "NextToken": p2})
	if last.status != 200 || !strings.Contains(last.raw, `"ScalarValue":"32"`) {
		t.Fatal(last.raw)
	}
	if old := q(map[string]any{"QueryString": timeFixtureQuery, "NextToken": p1}); old.status != 400 {
		t.Fatal(old.raw)
	}
	retry := q(params)
	if retry.body["QueryId"] != first.body["QueryId"] || retry.body["NextToken"] != p1 {
		t.Fatal(retry.raw)
	}
	for i := 1; i < 64; i++ {
		params["ClientToken"] = fmt.Sprintf("%032d", i)
		if r := q(params); r.status != 200 {
			t.Fatal(i, r.raw)
		}
	}
	params["ClientToken"] = strings.Repeat("z", 32)
	if r := q(params); r.code() != "ThrottlingException" {
		t.Fatal(r.raw)
	}
	h.now = h.now.Add(4*time.Hour + time.Second)
	if r := q(params); r.status != 200 {
		t.Fatal(r.raw)
	}
	raw := strings.Repeat("x", 1800)
	batch := []map[string]any{}
	for i := 0; i < 13; i++ {
		d := timeFixtureRecord(h, i, "1", 1)
		d["MeasureValue"] = raw
		d["MeasureValueType"] = "VARCHAR"
		d["MeasureName"] = "description"
		batch = append(batch, d)
	}
	if r := timeFixtureWrite(h, tbl, batch...); r.status != 200 {
		t.Fatal(r.raw)
	}
	statement := "SELECT " + strings.TrimSuffix(strings.Repeat("measure_value::varchar,", 16), ",") + " FROM science.measurements WHERE measure_name='description'"
	if r := q(map[string]any{"QueryString": statement}); r.code() != "QueryExecutionException" {
		t.Fatal(r.raw)
	}
}

// Every real file-backed SQL stage is interruptible. A failed later write,
// page consumption or retention change must leave even the query cursor and
// untouched peer rows at precisely their prior committed values.
func TestTimestreamSQLiteFailureFrames(t *testing.T) {
	for _, scenario := range []string{"ingest and replace", "materialize query", "consume a page", "change retention"} {
		t.Run(scenario, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)}
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return h.now }, Authorize: h.policy.authorize}
				engine, err := New(db, cfg, []*Service{timestreamWrite, timestreamQuery})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				tbl := map[string]any{"DatabaseName": "science", "TableName": "measurements"}
				if r := h.json1("timestream-write", "CreateDatabase", map[string]any{"DatabaseName": "science"}); r.status != 200 {
					t.Fatal(r.raw)
				}
				if r := h.json1("timestream-write", "CreateTable", tbl); r.status != 200 {
					t.Fatal(r.raw)
				}
				if r := timeFixtureWrite(h, tbl, timeFixtureRecord(h, 0, "11", 1), timeFixtureRecord(h, 1, "22", 1), timeFixtureRecord(h, 2, "33", 1)); r.status != 200 {
					t.Fatal(r.raw)
				}
				q := map[string]any{"QueryString": timeFixtureQuery, "MaxRows": 1, "ClientToken": strings.Repeat("p", 32)}
				if scenario == "consume a page" {
					r := h.json1("timestream-query", "Query", q)
					if r.status != 200 || r.body["NextToken"] == nil {
						t.Fatal(r.raw)
					}
					q = map[string]any{"QueryString": timeFixtureQuery, "NextToken": r.body["NextToken"]}
				}
				return func(context.Context) error {
					var result reply
					switch scenario {
					case "ingest and replace":
						result = timeFixtureWrite(h, tbl, timeFixtureRecord(h, 0, "99", 2), timeFixtureRecord(h, 4, "44", 1))
					case "materialize query", "consume a page":
						result = h.json1("timestream-query", "Query", q)
					case "change retention":
						result = h.json1("timestream-write", "UpdateTable", map[string]any{"DatabaseName": "science", "TableName": "measurements", "RetentionProperties": map[string]any{"MemoryStoreRetentionPeriodInHours": 3, "MagneticStoreRetentionPeriodInDays": 30}})
					}
					if result.status != 200 {
						for _, success := range []string{"QueryId", "Rows", "NextToken", "Table", "RecordsIngested", "RejectedRecords"} {
							if result.body[success] != nil {
								t.Fatalf("failure exposed provisional %s: %s", success, result.raw)
							}
						}
						return fmt.Errorf("native failure %d %s", result.status, result.code())
					}
					switch scenario {
					case "ingest and replace":
						if !strings.Contains(result.raw, `"Total":2`) {
							t.Fatal(result.raw)
						}
					case "materialize query":
						if result.body["NextToken"] == nil || !strings.Contains(result.raw, `"ScalarValue":"11"`) {
							t.Fatal(result.raw)
						}
					case "consume a page":
						if result.body["NextToken"] == nil || !strings.Contains(result.raw, `"ScalarValue":"22"`) {
							t.Fatal(result.raw)
						}
					case "change retention":
						if !strings.Contains(result.raw, `"MemoryStoreRetentionPeriodInHours":3`) {
							t.Fatal(result.raw)
						}
					}
					return nil
				}
			}
			t.Run("all rows survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
			t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
		})
	}
}

func TestTimestreamDamagedSnapshotNotReturnedOrConsumed(t *testing.T) {
	h, tbl := timeTestTable(t)
	for i := range 3 {
		if r := timeFixtureWrite(h, tbl, timeFixtureRecord(h, i, strconv.Itoa(7+i), 1)); r.status != 200 {
			t.Fatal(r.raw)
		}
	}
	params := map[string]any{"QueryString": timeFixtureQuery, "MaxRows": 1, "ClientToken": strings.Repeat("a", 32)}
	r := h.json1("timestream-query", "Query", params)
	if r.status != 200 {
		t.Fatal(r.raw)
	}
	id, page := r.body["QueryId"], r.body["NextToken"]
	var reply string
	if err := h.db.QueryRow("SELECT reply FROM aws_timestream_queries WHERE id=?", id).Scan(&reply); err != nil {
		t.Fatal(err)
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := h.db.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	next := map[string]any{"QueryString": timeFixtureQuery, "NextToken": page}
	assertNoPage := func() {
		t.Helper()
		r := h.json1("timestream-query", "Query", next)
		if r.code() != "InternalServerException" || r.body["Rows"] != nil || r.body["QueryId"] != nil {
			t.Fatal(r.status, r.raw)
		}
		var uses int
		if err := h.db.QueryRow("SELECT uses FROM aws_timestream_pages WHERE token=?", page).Scan(&uses); err != nil || uses != 0 {
			t.Fatal(uses, err)
		}
	}
	exec("UPDATE aws_timestream_queries SET reply='{' WHERE id=?", id)
	assertNoPage()
	exec("UPDATE aws_timestream_queries SET reply=? WHERE id=?", reply, id)
	exec("UPDATE aws_timestream_pages SET offset_rows=10000 WHERE token=?", page)
	assertNoPage()
	exec("UPDATE aws_timestream_pages SET offset_rows=1 WHERE token=?", page)
	if r = h.json1("timestream-query", "Query", next); r.status != 200 || !strings.Contains(r.raw, `"ScalarValue":"8"`) {
		t.Fatal(r.raw)
	}
	var dims string
	if err := h.db.QueryRow("SELECT dims FROM aws_timestream_records WHERE value='7'").Scan(&dims); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE aws_timestream_records SET dims='[' WHERE value='7'")
	if r = h.json1("timestream-query", "Query", map[string]any{"QueryString": timeFixtureQuery}); r.code() != "InternalServerException" || r.body["QueryId"] != nil {
		t.Fatal(r.raw)
	}
	exec("UPDATE aws_timestream_records SET dims=? WHERE value='7'", dims)
	if r = h.json1("timestream-query", "Query", map[string]any{"QueryString": timeFixtureQuery}); r.status != 200 || len(r.body["Rows"].([]any)) != 3 {
		t.Fatal(r.raw)
	}
}

func TestTimestreamDefaultMeasureAndDamagedRetention(t *testing.T) {
	h, tbl := timeTestTable(t)
	record := map[string]any{"Time": strconv.FormatInt(h.now.UnixMilli(), 10), "MeasureName": "temperature", "MeasureValue": "9.5"}
	if r := timeFixtureWrite(h, tbl, record); r.status != 200 {
		t.Fatal(r.raw)
	}
	query := func() reply {
		return h.json1("timestream-query", "Query", map[string]any{"QueryString": "SELECT measure_value::double FROM science.measurements"})
	}
	if r := query(); r.status != 200 || !strings.Contains(r.raw, `"ScalarValue":"9.5"`) {
		t.Fatal(r.raw)
	}
	for _, incomplete := range []map[string]any{
		{"Time": record["Time"], "MeasureValue": "11.2"},
		{"Time": record["Time"], "MeasureName": "missing_value"},
		{"MeasureName": "missing_time", "MeasureValue": "7.2"},
	} {
		if r := timeFixtureWrite(h, tbl, incomplete); r.code() != "RejectedRecordsException" || len(r.body["RejectedRecords"].([]any)) != 1 {
			t.Fatal(r.raw)
		}
	}
	var original string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE service='timestream-write' AND kind='table'").Scan(&original); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.RetentionProperties.MemoryStoreRetentionPeriodInHours','broken') WHERE service='timestream-write' AND kind='table'`); err != nil {
		t.Fatal(err)
	}
	record["Version"] = 2
	record["MeasureValue"] = "99.1"
	if r := timeFixtureWrite(h, tbl, record); r.code() != "InternalServerException" || r.body["RecordsIngested"] != nil {
		t.Fatal(r.raw)
	}
	if r := query(); r.code() != "InternalServerException" || r.body["Rows"] != nil {
		t.Fatal(r.raw)
	}
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE service='timestream-write' AND kind='table'", original); err != nil {
		t.Fatal(err)
	}
	if r := query(); r.status != 200 || !strings.Contains(r.raw, `"ScalarValue":"9.5"`) {
		t.Fatal(r.raw)
	}
	if r := timeFixtureWrite(h, tbl, record); r.status != 200 {
		t.Fatal(r.raw)
	}
	if r := query(); r.status != 200 || !strings.Contains(r.raw, `"ScalarValue":"99.1"`) {
		t.Fatal(r.raw)
	}
}

func TestTimestreamTeamBudgetIsSharedByActualTables(t *testing.T) {
	h, first := timeTestTable(t)
	for k := range 9 {
		name := "measurements"
		if k > 0 {
			name = fmt.Sprintf("measurements_%d", k)
			if r := h.json1("timestream-write", "CreateTable", map[string]any{"DatabaseName": "science", "TableName": name}); r.status != 200 {
				t.Fatal(r.raw)
			}
		}
		target := map[string]any{"DatabaseName": "science", "TableName": name}
		if k == 8 {
			if r := timeFixtureWrite(h, target, timeFixtureRecord(h, 0, "22", 1)); r.code() != "RejectedRecordsException" || !strings.Contains(r.raw, "limit") {
				t.Fatal(r.raw)
			}
			if r := h.json1("timestream-write", "DeleteTable", first); r.status != 200 {
				t.Fatal(r.raw)
			}
			if r := timeFixtureWrite(h, target, timeFixtureRecord(h, 0, "22", 1)); r.status != 200 {
				t.Fatal(r.raw)
			}
			break
		}
		for start := 0; start < 128; start += 64 {
			batch := make([]map[string]any, 0, 64)
			for j := range 64 {
				batch = append(batch, timeFixtureRecord(h, start+j, "12", 1))
			}
			if r := timeFixtureWrite(h, target, batch...); r.status != 200 || !strings.Contains(r.raw, `"Total":64`) {
				t.Fatal(k, start, r.raw)
			}
		}
	}
}

// Database/sql derives its own context. A completed request can precede
// notification of that transaction. Hold the notification until the handler returns.
type timeRequestWithDelayedNotification struct {
	context.Context
	source  context.Context
	deliver <-chan struct{}
}

func (c timeRequestWithDelayedNotification) Done() <-chan struct{} { return c.source.Done() }
func (c timeRequestWithDelayedNotification) Err() error            { return c.source.Err() }
func (c timeRequestWithDelayedNotification) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.source, func() { <-c.deliver; f() })
}

func TestTimestreamCanceledBeforePublication(t *testing.T) {
	for _, operation := range []string{"WriteRecords", "Query", "CreateTable", "UpdateTable", "DeleteTable"} {
		t.Run(operation, func(t *testing.T) {
			h, tbl := timeTestTable(t)
			if first := timeFixtureWrite(h, tbl, timeFixtureRecord(h, 0, "17", 1)); first.status != 200 {
				t.Fatal(first.raw)
			}
			service, trigger := "timestream-write", "AFTER INSERT ON aws_timestream_records"
			input := map[string]any{"DatabaseName": tbl["DatabaseName"], "TableName": tbl["TableName"]}
			switch operation {
			case "WriteRecords":
				input["Records"] = []any{timeFixtureRecord(h, 1, "23", 1)}
			case "Query":
				service = "timestream-query"
				trigger = "AFTER INSERT ON aws_timestream_queries"
				input = map[string]any{"QueryString": timeFixtureQuery, "ClientToken": "01234567890123456789012345678901"}
			case "CreateTable":
				input["TableName"] = "nexttable"
				trigger = "AFTER INSERT ON aws_catalog_resources WHEN NEW.name='nexttable'"
			case "UpdateTable":
				input["RetentionProperties"] = map[string]any{"MemoryStoreRetentionPeriodInHours": 12, "MagneticStoreRetentionPeriodInDays": 2}
				trigger = "AFTER UPDATE ON aws_catalog_resources WHEN NEW.name='measurements'"
			case "DeleteTable":
				trigger = "AFTER DELETE ON aws_catalog_resources WHEN OLD.name='measurements'"
			}
			source, cancel := context.WithCancel(t.Context())
			defer cancel()
			notify := make(chan struct{})
			defer close(notify)
			ctx := timeRequestWithDelayedNotification{context.Background(), source, notify}
			conn, err := h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			seen := 0
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().CreateFunction("cancel_ts_write", 0, 0, func(result sqlite3.Context, _ ...sqlite3.Value) {
					seen++
					cancel()
					result.ResultNull()
				})
			})
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "CREATE TEMP TRIGGER ts_cancel "+trigger+" BEGIN SELECT cancel_ts_write(); END")
			}
			closeErr := conn.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			state := func() string {
				var measurements string
				var queries, pages int
				err := h.db.QueryRow(`SELECT json_group_array(json_array(table_seq, stamp, dims, measure, kind, value, version, expires) ORDER BY table_seq, stamp, dims, measure),
					(SELECT count(*) FROM aws_timestream_queries), (SELECT count(*) FROM aws_timestream_pages) FROM aws_timestream_records`).Scan(&measurements, &queries, &pages)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("%q %s %d %d", groupCatalogFrame(t, h.db), measurements, queries, pages)
			}
			before := state()
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/x-amz-json-1.0")
			req.Header.Set("X-Amz-Target", "Timestream_20181101."+operation)
			sign(req, "timestream", "us-east-1")
			got := h.do(req)
			if seen != 1 || ctx.Err() != context.Canceled {
				t.Fatal("last SQLite mutation did not cancel its request", seen, ctx.Err(), got.raw)
			}
			if got.status < 400 || got.body["RecordsIngested"] != nil || got.body["QueryId"] != nil || got.body["Table"] != nil || state() != before {
				t.Fatalf("%s published canceled state or an uncommitted result (HTTP %d)", operation, got.status)
			}
			if _, err := h.db.Exec("DROP TRIGGER ts_cancel"); err != nil {
				t.Fatal(err)
			}
			if retry := h.json1(service, operation, input); retry.status != 200 || state() == before {
				t.Fatalf("explicit %s retry did not change state (HTTP %d): %s", operation, retry.status, retry.raw)
			}
		})
	}
}
