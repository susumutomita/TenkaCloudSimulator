package catalog

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func timeTestTable(t *testing.T) (*harness, map[string]any) {
	t.Helper()
	h := newHarness(t, timestreamWrite, timestreamQuery)
	args := map[string]any{"DatabaseName": "science", "TableName": "measurements"}
	if r := h.json1("timestream-write", "CreateDatabase", map[string]any{"DatabaseName": "science"}); r.status != 200 {
		t.Fatal(r.raw)
	}
	if r := h.json1("timestream-write", "CreateTable", args); r.status != 200 {
		t.Fatal(r.raw)
	}
	return h, args
}
func timeFixtureWrite(h *harness, tbl map[string]any, records ...map[string]any) reply {
	return h.json1("timestream-write", "WriteRecords", map[string]any{"DatabaseName": tbl["DatabaseName"], "TableName": tbl["TableName"], "Records": records})
}
func timeFixtureRecord(h *harness, seq int, value string, version int) map[string]any {
	return map[string]any{"Time": strconv.FormatInt(h.now.Add(-time.Minute+time.Duration(seq)*time.Millisecond).UnixMilli(), 10), "MeasureName": "temp", "MeasureValueType": "BIGINT", "MeasureValue": value, "Version": version, "Dimensions": []any{map[string]any{"Name": "rack", "Value": "blue"}}}
}

const timeFixtureQuery = `SELECT time,measure_name,measure_value::bigint,rack FROM "science"."measurements" WHERE measure_name='temp' ORDER BY time ASC`

func TestTimestreamWriteQueryAndTableLifetime(t *testing.T) {
	h, tbl := timeTestTable(t)
	first, second := timeFixtureRecord(h, 0, "19", 1), timeFixtureRecord(h, 1, "21", 1)
	if r := timeFixtureWrite(h, tbl, first); r.status != 200 || !strings.Contains(r.raw, `"MemoryStore":1`) {
		t.Fatal(r.raw)
	}
	if r := timeFixtureWrite(h, tbl, first, second); r.status != 400 || r.code() != "RejectedRecordsException" || !strings.Contains(r.raw, `"ExistingVersion":1`) {
		t.Fatal(r.raw)
	}
	if r := timeFixtureWrite(h, tbl, timeFixtureRecord(h, 0, "20", 2)); r.status != 200 {
		t.Fatal(r.raw)
	}
	const token = "012345678901234567890123456789012345"
	q := map[string]any{"QueryString": timeFixtureQuery, "MaxRows": 1, "ClientToken": token}
	r := h.json1("timestream-query", "Query", q)
	if r.status != 200 || !strings.Contains(r.raw, `"ScalarValue":"20"`) || !strings.Contains(r.raw, `"ScalarValue":"blue"`) || !strings.Contains(r.raw, `"ScalarType":"TIMESTAMP"`) {
		t.Fatal(r.raw)
	}
	id := r.body["QueryId"]
	continuation := r.body["NextToken"]
	if id == nil || continuation == nil {
		t.Fatal(r.raw)
	}
	if r = h.json1("timestream-query", "Query", q); r.body["QueryId"] != id || r.body["NextToken"] != continuation {
		t.Fatal(r.raw)
	}
	q2 := map[string]any{"QueryString": timeFixtureQuery, "NextToken": continuation}
	h.policy.deny["timestream:Select arn:aws:timestream:us-east-1:000000000000:database/science/table/measurements"] = true
	if r = h.json1("timestream-query", "Query", q2); r.status != 400 || r.code() != "AccessDeniedException" {
		t.Fatal(r.status, r.raw)
	}
	clear(h.policy.deny)
	for range 5 {
		if r = h.json1("timestream-query", "Query", q2); r.status != 200 || !strings.Contains(r.raw, `"ScalarValue":"21"`) || r.body["NextToken"] != nil {
			t.Fatal(r.raw)
		}
	}
	if r = h.json1("timestream-query", "Query", q2); r.status != 400 {
		t.Fatal(r.raw)
	}
	if r = h.json1("timestream-query", "Query", map[string]any{"QueryString": "SELECT count(*) FROM science.measurements"}); r.status != 400 {
		t.Fatal(r.raw)
	}
	if r = h.json1("timestream-write", "DeleteTable", tbl); r.status != 200 {
		t.Fatal(r.raw)
	}
	if r = h.json1("timestream-write", "CreateTable", tbl); r.status != 200 {
		t.Fatal(r.raw)
	}
	if r = h.json1("timestream-query", "Query", q); r.status != 200 || r.body["QueryId"] == id || len(r.body["Rows"].([]any)) != 0 {
		t.Fatal(r.raw)
	}
	if r = h.json1("timestream-query", "Query", q2); r.status != 400 {
		t.Fatal(r.raw)
	}
}
func TestTimestreamWindowFailuresAndRetry(t *testing.T) {
	h, tbl := timeTestTable(t)
	before := timeFixtureRecord(h, 0, "100", 1)
	before["Time"] = strconv.FormatInt(h.now.Add(-3*time.Hour).UnixMilli(), 10)
	if r := timeFixtureWrite(h, tbl, before); r.status != 200 {
		t.Fatal(r.raw)
	}
	props := map[string]any{"DatabaseName": tbl["DatabaseName"], "TableName": tbl["TableName"], "RetentionProperties": map[string]any{"MemoryStoreRetentionPeriodInHours": 1, "MagneticStoreRetentionPeriodInDays": 3}}
	if r := h.json1("timestream-write", "UpdateTable", props); r.status != 200 {
		t.Fatal(r.raw)
	}
	props["RetentionProperties"].(map[string]any)["MemoryStoreRetentionPeriodInHours"] = 6
	if r := h.json1("timestream-write", "UpdateTable", props); r.status != 200 {
		t.Fatal(r.raw)
	}
	if r := h.json1("timestream-query", "Query", map[string]any{"QueryString": timeFixtureQuery}); r.status != 200 || len(r.body["Rows"].([]any)) != 0 {
		t.Fatal(r.raw)
	}
	r1, r2 := timeFixtureRecord(h, 1, "1", 1), timeFixtureRecord(h, 2, "2", 1)
	if _, err := h.db.Exec(`CREATE TABLE ts_fk(id INTEGER PRIMARY KEY); CREATE TABLE ts_broken(id INTEGER REFERENCES ts_fk DEFERRABLE INITIALLY DEFERRED); CREATE TRIGGER ts_commit_error AFTER INSERT ON aws_timestream_records WHEN NEW.value='2' BEGIN INSERT INTO ts_broken VALUES(123); END;`); err != nil {
		t.Fatal(err)
	}
	if r := timeFixtureWrite(h, tbl, r1, r2); r.status != 500 || !strings.Contains(r.raw, "Internal") {
		t.Fatal(r.status, r.raw)
	}
	if r := h.json1("timestream-query", "Query", map[string]any{"QueryString": timeFixtureQuery}); r.status != 200 || len(r.body["Rows"].([]any)) != 0 {
		t.Fatal(r.raw)
	}
	if _, err := h.db.Exec("DROP TRIGGER ts_commit_error"); err != nil {
		t.Fatal(err)
	}
	if r := timeFixtureWrite(h, tbl, r1, r2); r.status != 200 || !strings.Contains(r.raw, `"Total":2`) {
		t.Fatal(r.raw)
	}
	h.policy.deny["timestream:WriteRecords"] = true
	if r := timeFixtureWrite(h, tbl, r1); r.status != 400 || r.code() != "AccessDeniedException" {
		t.Fatal(r.status, r.raw)
	}
}
func TestTimestreamStorageAndPagingBounds(t *testing.T) {
	h, tbl := timeTestTable(t)
	req := func(s string) reply { return h.json1("timestream-query", "Query", map[string]any{"QueryString": s}) }
	for round, limit := range []int{100, 28} {
		var batch []map[string]any
		for i := 0; i < limit; i++ {
			batch = append(batch, timeFixtureRecord(h, round*100+i, strconv.Itoa(i), 1))
		}
		if r := timeFixtureWrite(h, tbl, batch...); r.status != 200 {
			t.Fatal(r.raw)
		}
	}
	if r := timeFixtureWrite(h, tbl, timeFixtureRecord(h, 129, "8", 1)); r.code() != "RejectedRecordsException" || !strings.Contains(r.raw, "limit") {
		t.Fatal(r.raw)
	}
	if r := req(`SELECT time FROM science.measurements WHERE measure_name='' LIMIT 1`); r.status != 200 || len(r.body["Rows"].([]any)) != 0 {
		t.Fatal(r.raw)
	}
	for _, s := range []string{"SELECT 1", "SELECT * FROM science.measurements", "SELECT time FROM science.measurements; DELETE FROM science.measurements", "SELECT time FROM science.measurements LIMIT oops"} {
		if r := req(s); r.status != 400 {
			t.Fatal(s, r.raw)
		}
	}
	q := map[string]any{"QueryString": timeFixtureQuery, "ClientToken": "012345678901234567890123456789012345", "MaxRows": 1}
	r := h.json1("timestream-query", "Query", q)
	if r.status != 200 {
		t.Fatal(r.raw)
	}
	page := r.body["NextToken"]
	h.now = h.now.Add(6 * time.Minute)
	if r = h.json1("timestream-query", "Query", q); r.status != 400 {
		t.Fatal(r.raw)
	}
	h.now = h.now.Add(time.Hour)
	if r = h.json1("timestream-query", "Query", map[string]any{"QueryString": timeFixtureQuery, "NextToken": page}); r.status != 400 {
		t.Fatal(r.raw)
	}
	h.now = h.now.Add(5 * time.Hour)
	if r = h.json1("timestream-query", "Query", q); r.status != 200 || len(r.body["Rows"].([]any)) != 0 {
		t.Fatal(r.raw)
	}
}
func TestTimestreamCanceledWriteIsEmpty(t *testing.T) {
	h, tbl := timeTestTable(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := h.binding("timestream-write")
	q := request{e: h.engine, b: b, op: b.ops["WriteRecords"], official: b.model.Operations["WriteRecords"], region: "us-east-1", principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), input: map[string]any{"DatabaseName": tbl["DatabaseName"], "TableName": tbl["TableName"], "Records": []any{timeFixtureRecord(h, 1, "7", 1)}}}
	if _, err := q.writeTimeRecords(); err == nil {
		t.Fatal("canceled write reported success")
	}
	var count int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM aws_timestream_records").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}
