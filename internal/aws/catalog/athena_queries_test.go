package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	athenaTestWG  = "arn:aws:athena:us-east-1:000000000000:workgroup/"
	athenaTestSQL = "SELECT product, quantity FROM SimulatorLocal.demo.sales WHERE region = 'tokyo' AND quantity >= 2 ORDER BY quantity DESC"
)

// newAthenaLab serves Athena with a clock that has milliseconds, so a
// timestamp that lost them on the way is noticed.
func newAthenaLab(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, athena)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h *harness) athenaIn(region, op string, input any) reply {
	h.t.Helper()
	b := h.binding("athena")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "AmazonAthena."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) athena(op string, input any) reply {
	h.t.Helper()
	return h.athenaIn("us-east-1", op, input)
}

func athenaManagedGroup(name string) map[string]any {
	return map[string]any{"Name": name, "Configuration": map[string]any{"ManagedQueryResultsConfiguration": map[string]any{"Enabled": true}}}
}

func (h *harness) athenaGroup(region, name string) {
	h.t.Helper()
	expect(h.t, h.athenaIn(region, "CreateWorkGroup", athenaManagedGroup(name)), 200, "")
}

func (h *harness) athenaStarted(group, statement string) string {
	h.t.Helper()
	r := h.athena("StartQueryExecution", map[string]any{"WorkGroup": group, "QueryString": statement})
	expect(h.t, r, 200, "")
	return str(r.body["QueryExecutionId"])
}

func (h *harness) athenaState(id string) string {
	h.t.Helper()
	r := h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": id})
	expect(h.t, r, 200, "")
	return str(r.body["QueryExecution"].(map[string]any)["Status"].(map[string]any)["State"])
}

func (h *harness) wait(d time.Duration) { h.now = h.now.Add(d) }

// athenaCells flattens the rows of a GetQueryResults reply.
func athenaCells(t *testing.T, r reply) [][]string {
	t.Helper()
	expect(t, r, 200, "")
	out := [][]string{}
	for _, row := range r.body["ResultSet"].(map[string]any)["Rows"].([]any) {
		var cells []string
		for _, datum := range row.(map[string]any)["Data"].([]any) {
			cells = append(cells, str(datum.(map[string]any)["VarCharValue"]))
		}
		out = append(out, cells)
	}
	return out
}

// athenaStored renders every execution and counts the catalog rows, to prove
// that a refused call stored nothing.
func athenaStored(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	rows, err := db.Query("SELECT seq,id,region,workgroup,workgroup_name,query,context,reuse,coalesce(token,'-'),fingerprint,submitted_ms,coalesce(cancelled_ms,-1),failure,columns,coalesce(result,'-') FROM aws_athena_executions ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var seq, submitted, cancelled int64
		text := make([]string, 12)
		if err := rows.Scan(&seq, &text[0], &text[1], &text[2], &text[3], &text[4], &text[5], &text[6], &text[7], &text[8], &submitted, &cancelled, &text[9], &text[10], &text[11]); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&out, seq, submitted, cancelled, strings.Join(text, "|"))
	}
	var resources string
	if err := db.QueryRow("SELECT count(*) || ':' || coalesce(sum(generation),0) FROM aws_catalog_resources").Scan(&resources); err != nil {
		t.Fatal(err)
	}
	return out.String() + resources
}

func TestAthenaQueryRunsAgainstTheBuiltInTableOverTheWire(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	started := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL,
		"QueryExecutionContext":    map[string]any{"Database": "ignored_by_a_qualified_name"},
		"ResultReuseConfiguration": map[string]any{"ResultReuseByAgeConfiguration": map[string]any{"Enabled": false, "MaxAgeInMinutes": 5}}})
	expect(t, started, 200, "")
	if len(started.body) != 1 {
		t.Fatalf("start reply %v", started.body)
	}
	id := str(started.body["QueryExecutionId"])
	if !compiledPattern(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("id %q is not a random UUID", id)
	}
	if !reflect.DeepEqual(h.policy.calls[len(h.policy.calls)-1:], []string{"simulator-admin athena:StartQueryExecution " + athenaTestWG + "wg"}) {
		t.Fatalf("authorization %v", h.policy.calls)
	}

	execution := func() map[string]any {
		r := h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": id})
		expect(t, r, 200, "")
		return r.body["QueryExecution"].(map[string]any)
	}
	queued := execution()
	want := map[string]any{
		"QueryExecutionId": id, "Query": athenaTestSQL, "StatementType": "DML", "WorkGroup": "wg",
		"ManagedQueryResultsConfiguration": map[string]any{"Enabled": true},
		"QueryExecutionContext":            map[string]any{"Database": "ignored_by_a_qualified_name"},
		"ResultReuseConfiguration":         map[string]any{"ResultReuseByAgeConfiguration": map[string]any{"Enabled": false, "MaxAgeInMinutes": json.Number("5")}},
		// JSON protocol timestamps are epoch seconds with milliseconds.
		"Status": map[string]any{"State": "QUEUED", "SubmissionDateTime": json.Number("1793966400.123")},
	}
	if !reflect.DeepEqual(queued, want) {
		t.Fatalf("queued execution\n got %v\nwant %v", queued, want)
	}
	expect(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id}), 400, "InvalidRequestException")
	h.wait(999 * time.Millisecond)
	if state := h.athenaState(id); state != "QUEUED" {
		t.Fatalf("state %s one millisecond before the queue second ends", state)
	}
	h.wait(time.Millisecond)
	if state := h.athenaState(id); state != "RUNNING" {
		t.Fatalf("state %s after one second", state)
	}
	running := h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id})
	expect(t, running, 400, "InvalidRequestException")
	if !strings.Contains(running.raw, "Current state: RUNNING") {
		t.Fatal(running.raw)
	}
	h.wait(999 * time.Millisecond)
	if state := h.athenaState(id); state != "RUNNING" {
		t.Fatalf("state %s one millisecond before completion", state)
	}
	h.wait(time.Millisecond)
	status := execution()["Status"].(map[string]any)
	if !reflect.DeepEqual(status, map[string]any{"State": "SUCCEEDED", "SubmissionDateTime": json.Number("1793966400.123"), "CompletionDateTime": json.Number("1793966402.123")}) {
		t.Fatalf("status %v", status)
	}

	results := h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id, "QueryResultType": "DATA_ROWS"})
	if got, want := athenaCells(t, results), [][]string{{"product", "quantity"}, {"mouse", "7"}, {"keyboard", "3"}, {"monitor", "2"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("rows %v", got)
	}
	if results.body["UpdateCount"] != json.Number("0") || len(results.body) != 2 {
		t.Fatalf("results %s", results.raw)
	}
	metadata := results.body["ResultSet"].(map[string]any)["ResultSetMetadata"]
	if !reflect.DeepEqual(metadata, map[string]any{"ColumnInfo": []any{
		map[string]any{"Name": "product", "Label": "product", "Type": "varchar", "Nullable": "UNKNOWN"},
		map[string]any{"Name": "quantity", "Label": "quantity", "Type": "integer", "Nullable": "UNKNOWN"}}}) {
		t.Fatalf("metadata %v", metadata)
	}
	listed := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"})
	expect(t, listed, 200, "")
	if !reflect.DeepEqual(listed.body, map[string]any{"QueryExecutionIds": []any{id}}) {
		t.Fatalf("list %v", listed.body)
	}
	// A second statement over the same rows gives a different answer.
	other := h.athenaStarted("wg", "SELECT order_id FROM SimulatorLocal.demo.sales WHERE region = 'osaka' ORDER BY order_id DESC LIMIT 2")
	h.wait(2 * time.Second)
	if got := athenaCells(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": other})); !reflect.DeepEqual(got, [][]string{{"order_id"}, {"12"}, {"9"}}) {
		t.Fatalf("rows %v", got)
	}
}

func TestAthenaStartRefusesWhatItWouldIgnoreAndStoresNothing(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaStarted("wg", athenaTestSQL)
	before := athenaStored(t, h.db)
	base := func(extra map[string]any) map[string]any {
		input := map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	for name, input := range map[string]map[string]any{
		"parameters":       base(map[string]any{"ExecutionParameters": []any{"1"}}),
		"engine":           base(map[string]any{"EngineConfiguration": map[string]any{"MaxConcurrentDpus": 2}}),
		"output location":  base(map[string]any{"ResultConfiguration": map[string]any{"OutputLocation": "s3://bucket/"}}),
		"bucket owner":     base(map[string]any{"ResultConfiguration": map[string]any{"ExpectedBucketOwner": "000000000000"}}),
		"result reuse":     base(map[string]any{"ResultReuseConfiguration": map[string]any{"ResultReuseByAgeConfiguration": map[string]any{"Enabled": true}}}),
		"missing group":    {"WorkGroup": "nope", "QueryString": athenaTestSQL},
		"default group":    {"QueryString": athenaTestSQL},
		"no statement":     {"WorkGroup": "wg"},
		"empty statement":  {"WorkGroup": "wg", "QueryString": ""},
		"unknown member":   base(map[string]any{"Mystery": true}),
		"short token":      base(map[string]any{"ClientRequestToken": "short"}),
		"unsupported":      {"WorkGroup": "wg", "QueryString": "SHOW TABLES"},
		"default catalog":  {"WorkGroup": "wg", "QueryString": "SELECT * FROM sales"},
		"other catalog":    {"WorkGroup": "wg", "QueryString": "SELECT * FROM sales", "QueryExecutionContext": map[string]any{"Catalog": "AwsDataCatalog", "Database": "demo"}},
		"other database":   {"WorkGroup": "wg", "QueryString": "SELECT * FROM sales", "QueryExecutionContext": map[string]any{"Catalog": "SimulatorLocal"}},
		"bad group name":   {"WorkGroup": "has space", "QueryString": athenaTestSQL},
		"statement length": {"WorkGroup": "wg", "QueryString": "SELECT * FROM SimulatorLocal.demo.sales" + strings.Repeat(" ", athenaMaxStatement)},
	} {
		expect(t, h.athena("StartQueryExecution", input), 400, "InvalidRequestException")
		if after := athenaStored(t, h.db); after != before {
			t.Fatalf("%s: a refused start changed the store\n%s\n%s", name, before, after)
		}
	}
	// QueryExecutionContext.Catalog follows the model's CatalogNameString
	// pattern, which RE2 cannot compile; a qualified statement would run.
	for _, name := range []string{"a\u0001b", "a\nb", "x\u0000y", "\u001f", "\ufffe", "\uffff"} {
		input := base(map[string]any{"QueryExecutionContext": map[string]any{"Catalog": name}})
		r := h.athena("StartQueryExecution", input)
		expect(t, r, 400, "InvalidRequestException")
		if !strings.Contains(r.raw, "QueryExecutionContext.Catalog") {
			t.Fatalf("%q: %s", name, r.raw)
		}
		if after := athenaStored(t, h.db); after != before {
			t.Fatalf("%q: a refused catalog name changed the store", name)
		}
	}
	for _, name := range []string{"\t", " ", "\u007f", "\ud7ff", "\ue000", "\ufffd", "\U00010000", "\U0010ffff"} {
		expect(t, h.athena("StartQueryExecution", base(map[string]any{"QueryExecutionContext": map[string]any{"Catalog": name}})), 200, "")
	}
	before = athenaStored(t, h.db)
	// Members with nothing to ignore are accepted.
	expect(t, h.athena("StartQueryExecution", base(map[string]any{"ResultConfiguration": map[string]any{}, "ResultReuseConfiguration": map[string]any{}})), 200, "")
	// The longest statement the local engine takes.
	longest := "SELECT * FROM SimulatorLocal.demo.sales"
	longest += strings.Repeat(" ", athenaMaxStatement-len(longest))
	expect(t, h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": longest}), 200, "")
}

func TestAthenaWorkGroupSettingsDecideWhetherAQueryRuns(t *testing.T) {
	h := newAthenaLab(t)
	create := func(name string, configuration map[string]any) {
		t.Helper()
		input := map[string]any{"Name": name}
		if configuration != nil {
			input["Configuration"] = configuration
		}
		expect(t, h.athena("CreateWorkGroup", input), 200, "")
	}
	managed := func(extra map[string]any) map[string]any {
		out := map[string]any{"ManagedQueryResultsConfiguration": map[string]any{"Enabled": true}}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	create("bare", nil)
	create("unmanaged", map[string]any{"ManagedQueryResultsConfiguration": map[string]any{"Enabled": false}})
	create("s3", map[string]any{"ResultConfiguration": map[string]any{"OutputLocation": "s3://bucket/prefix/"}})
	create("encrypted", map[string]any{"ManagedQueryResultsConfiguration": map[string]any{"Enabled": true, "EncryptionConfiguration": map[string]any{"KmsKey": "arn:aws:kms:us-east-1:000000000000:key/11111111-2222-3333-4444-555555555555"}}})
	create("cutoff", managed(map[string]any{"BytesScannedCutoffPerQuery": 10000000}))
	create("engine", managed(map[string]any{"EngineVersion": map[string]any{"SelectedEngineVersion": "AUTO"}}))
	create("metrics", managed(map[string]any{"PublishCloudWatchMetricsEnabled": true}))
	create("requester", managed(map[string]any{"RequesterPaysEnabled": true}))
	create("owner", managed(map[string]any{"ResultConfiguration": map[string]any{"ExpectedBucketOwner": "000000000000"}}))
	create("inert", managed(map[string]any{"EnforceWorkGroupConfiguration": true, "PublishCloudWatchMetricsEnabled": false, "RequesterPaysEnabled": false, "ResultConfiguration": map[string]any{}}))
	create("disabled", managed(nil))
	expect(t, h.athena("UpdateWorkGroup", map[string]any{"WorkGroup": "disabled", "State": "DISABLED"}), 200, "")
	// The documented rule of managed results is enforced when the workgroup is created.
	expect(t, h.athena("CreateWorkGroup", map[string]any{"Name": "both", "Configuration": managed(map[string]any{"ResultConfiguration": map[string]any{"OutputLocation": "s3://bucket/"}})}), 400, "InvalidRequestException")
	expect(t, h.athena("GetWorkGroup", map[string]any{"WorkGroup": "both"}), 400, "InvalidRequestException")

	before := athenaStored(t, h.db)
	for name, message := range map[string]string{
		"bare": "No output location provided", "unmanaged": "No output location provided", "s3": "Amazon S3", "encrypted": "ManagedQueryResultsConfiguration",
		"cutoff": "BytesScannedCutoffPerQuery", "engine": "EngineVersion", "metrics": "PublishCloudWatchMetricsEnabled", "requester": "RequesterPaysEnabled",
		"owner": "ResultConfiguration", "disabled": "is disabled",
	} {
		r := h.athena("StartQueryExecution", map[string]any{"WorkGroup": name, "QueryString": athenaTestSQL})
		expect(t, r, 400, "InvalidRequestException")
		if !strings.Contains(r.raw, message) {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	if after := athenaStored(t, h.db); after != before {
		t.Fatalf("refused starts changed the store\n%s\n%s", before, after)
	}
	h.athenaStarted("inert", athenaTestSQL)
	// An enabled workgroup runs queries again.
	expect(t, h.athena("UpdateWorkGroup", map[string]any{"WorkGroup": "disabled", "State": "ENABLED"}), 200, "")
	h.athenaStarted("disabled", athenaTestSQL)
	// An omitted WorkGroup is the workgroup named primary.
	h.athenaGroup("us-east-1", "primary")
	r := h.athena("StartQueryExecution", map[string]any{"QueryString": athenaTestSQL})
	expect(t, r, 200, "")
	listed := h.athena("ListQueryExecutions", map[string]any{})
	if !reflect.DeepEqual(listed.body["QueryExecutionIds"], []any{r.body["QueryExecutionId"]}) {
		t.Fatalf("primary history %s", listed.raw)
	}
	if got := h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": r.body["QueryExecutionId"]}).body["QueryExecution"].(map[string]any)["WorkGroup"]; got != "primary" {
		t.Fatalf("workgroup %v", got)
	}
}

func TestAthenaStopCancelsOnlyAnUnfinishedExecution(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	queued := h.athenaStarted("wg", athenaTestSQL)
	h.wait(500 * time.Millisecond)
	stop := h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": queued})
	expect(t, stop, 200, "")
	if stop.raw != "{}" {
		t.Fatal(stop.raw)
	}
	h.wait(time.Hour)
	status := h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": queued}).body["QueryExecution"].(map[string]any)["Status"]
	if !reflect.DeepEqual(status, map[string]any{"State": "CANCELLED", "SubmissionDateTime": json.Number("1793966400.123"), "CompletionDateTime": json.Number("1793966400.623")}) {
		t.Fatalf("cancelled status %v", status)
	}
	refused := h.athena("GetQueryResults", map[string]any{"QueryExecutionId": queued})
	expect(t, refused, 400, "InvalidRequestException")
	if !strings.Contains(refused.raw, "Final query state: CANCELLED") {
		t.Fatal(refused.raw)
	}
	var result sql.NullString
	if err := h.db.QueryRow("SELECT result FROM aws_athena_executions WHERE id=?", queued).Scan(&result); err != nil || result.Valid {
		t.Fatalf("a cancelled execution kept its result: %v %v", result, err)
	}
	// A second stop leaves the first cancellation time.
	before := athenaStored(t, h.db)
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": queued}), 200, "")
	if after := athenaStored(t, h.db); after != before {
		t.Fatalf("stopping a cancelled execution changed it\n%s\n%s", before, after)
	}

	running := h.athenaStarted("wg", athenaTestSQL)
	h.wait(1500 * time.Millisecond)
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": running}), 200, "")
	if state := h.athenaState(running); state != "CANCELLED" {
		t.Fatalf("a RUNNING execution became %s", state)
	}

	finished := h.athenaStarted("wg", athenaTestSQL)
	failed := h.athenaStarted("wg", "SELECT a FROM SimulatorLocal.demo.missing")
	h.wait(2 * time.Second)
	before = athenaStored(t, h.db)
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": finished}), 200, "")
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": failed}), 200, "")
	if after := athenaStored(t, h.db); after != before {
		t.Fatalf("stopping finished executions changed them\n%s\n%s", before, after)
	}
	if h.athenaState(finished) != "SUCCEEDED" || h.athenaState(failed) != "FAILED" {
		t.Fatal("a finished execution changed state after a stop")
	}
	if got := athenaCells(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": finished})); len(got) != 4 {
		t.Fatalf("rows after a late stop: %v", got)
	}
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": "00000000-0000-4000-8000-000000000000"}), 400, "InvalidRequestException")
	expect(t, h.athena("StopQueryExecution", map[string]any{}), 400, "InvalidRequestException")
}

func TestAthenaMissingTableEndsFailedWithTheDocumentedErrorType(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	r := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": "SELECT anything\n  FROM \"Demo\".Orders WHERE other = 'x' ORDER BY third LIMIT 1;",
		"QueryExecutionContext": map[string]any{"Catalog": "SimulatorLocal"}})
	expect(t, r, 200, "")
	id := str(r.body["QueryExecutionId"])
	if state := h.athenaState(id); state != "QUEUED" {
		t.Fatalf("state %s", state)
	}
	h.wait(2 * time.Second)
	reason := "TABLE_NOT_FOUND: line 2:8: Table 'simulatorlocal.demo.orders' does not exist"
	status := h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": id}).body["QueryExecution"].(map[string]any)["Status"]
	want := map[string]any{"State": "FAILED", "SubmissionDateTime": json.Number("1793966400.123"), "CompletionDateTime": json.Number("1793966402.123"), "StateChangeReason": reason,
		"AthenaError": map[string]any{"ErrorCategory": json.Number("2"), "ErrorType": json.Number("1110"), "Retryable": false, "ErrorMessage": reason}}
	if !reflect.DeepEqual(status, want) {
		t.Fatalf("failed status\n got %v\nwant %v", status, want)
	}
	refused := h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id})
	expect(t, refused, 400, "InvalidRequestException")
	if !strings.Contains(refused.raw, "Final query state: FAILED") {
		t.Fatal(refused.raw)
	}
	// An unqualified name is located at its own first character.
	second := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": "SELECT a FROM  t", "QueryExecutionContext": map[string]any{"Catalog": "simulatorlocal", "Database": "DEMO"}})
	expect(t, second, 200, "")
	h.wait(2 * time.Second)
	got := h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": second.body["QueryExecutionId"]}).body["QueryExecution"].(map[string]any)["Status"].(map[string]any)["StateChangeReason"]
	if got != "TABLE_NOT_FOUND: line 1:16: Table 'simulatorlocal.demo.t' does not exist" {
		t.Fatal(got)
	}
}

func TestAthenaResultPagesCarryTokensBoundToTheExecution(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaGroup("ap-northeast-1", "wg")
	id := h.athenaStarted("wg", "SELECT order_id FROM SimulatorLocal.demo.sales")
	other := h.athenaStarted("wg", "SELECT order_id FROM SimulatorLocal.demo.sales")
	h.wait(2 * time.Second)
	var seen []string
	input := map[string]any{"QueryExecutionId": id, "MaxResults": 5}
	pages := 0
	var first string
	for {
		r := h.athena("GetQueryResults", input)
		cells := athenaCells(t, r)
		pages++
		for _, row := range cells {
			seen = append(seen, row[0])
		}
		token, more := r.body["NextToken"].(string)
		if !more {
			break
		}
		if len(cells) != 5 {
			t.Fatalf("page %d has %d rows", pages, len(cells))
		}
		if first == "" {
			first = token
		}
		input["NextToken"] = token
	}
	// The header row counts as a row of the first page: 13 rows in pages of 5, 5 and 3.
	if want := "order_id 1 2 3 4 5 6 7 8 9 10 11 12"; strings.Join(seen, " ") != want || pages != 3 {
		t.Fatalf("pages %d rows %v", pages, seen)
	}
	// A page that ends exactly at the last row carries no token.
	exact := h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id, "MaxResults": 13})
	if _, more := exact.body["NextToken"]; more || len(athenaCells(t, exact)) != 13 {
		t.Fatalf("exact page %s", exact.raw)
	}
	one := h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id, "MaxResults": 1})
	if got := athenaCells(t, one); !reflect.DeepEqual(got, [][]string{{"order_id"}}) || one.body["NextToken"] == nil {
		t.Fatalf("single row page %s", one.raw)
	}
	// The same token may be used again, with another page size.
	again := h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id, "MaxResults": 2, "NextToken": first})
	if got := athenaCells(t, again); !reflect.DeepEqual(got, [][]string{{"5"}, {"6"}}) {
		t.Fatalf("replayed page %v", got)
	}
	listToken := pageToken("ListQueryExecutions", "us-east-1", athenaTestWG+"wg", 5)
	for name, input := range map[string]map[string]any{
		"another execution": {"QueryExecutionId": other, "NextToken": first},
		"a list token":      {"QueryExecutionId": id, "NextToken": listToken},
		"garbage":           {"QueryExecutionId": id, "NextToken": "not-a-token"},
		"start of result":   {"QueryExecutionId": id, "NextToken": pageToken("GetQueryResults", "us-east-1", id, 0)},
		"past the end":      {"QueryExecutionId": id, "NextToken": pageToken("GetQueryResults", "us-east-1", id, 13)},
		"zero rows":         {"QueryExecutionId": id, "MaxResults": 0},
		"too many rows":     {"QueryExecutionId": id, "MaxResults": 1001},
		"manifest":          {"QueryExecutionId": id, "QueryResultType": "DATA_MANIFEST"},
		"unknown type":      {"QueryExecutionId": id, "QueryResultType": "OTHER"},
		"unknown execution": {"QueryExecutionId": "00000000-0000-4000-8000-000000000000"},
		"no execution":      {},
	} {
		if r := h.athena("GetQueryResults", input); r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// A token of another Region does not continue here.
	expect(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id, "NextToken": pageToken("GetQueryResults", "ap-northeast-1", id, 5)}), 400, "InvalidRequestException")
	expect(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id, "MaxResults": 1000}), 200, "")
}

func TestAthenaListQueryExecutionsPagesNewestFirstPerWorkGroup(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaGroup("us-east-1", "other")
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, h.athenaStarted("wg", athenaTestSQL))
	}
	foreign := h.athenaStarted("other", athenaTestSQL)
	collect := func(group string, size any) ([]string, int) {
		t.Helper()
		var out []string
		input := map[string]any{"WorkGroup": group}
		if size != nil {
			input["MaxResults"] = size
		}
		pages := 0
		for {
			r := h.athena("ListQueryExecutions", input)
			expect(t, r, 200, "")
			pages++
			for _, id := range r.body["QueryExecutionIds"].([]any) {
				out = append(out, str(id))
			}
			token, more := r.body["NextToken"].(string)
			if !more {
				return out, pages
			}
			input["NextToken"] = token
		}
	}
	newest := []string{ids[4], ids[3], ids[2], ids[1], ids[0]}
	if got, pages := collect("wg", 2); !reflect.DeepEqual(got, newest) || pages != 3 {
		t.Fatalf("pages of two: %d %v", pages, got)
	}
	if got, pages := collect("wg", 5); !reflect.DeepEqual(got, newest) || pages != 1 {
		t.Fatalf("an exact page must not carry a token: %d %v", pages, got)
	}
	if got, pages := collect("wg", nil); !reflect.DeepEqual(got, newest) || pages != 1 {
		t.Fatalf("default page: %d %v", pages, got)
	}
	if got, pages := collect("wg", 0); !reflect.DeepEqual(got, newest) || pages != 1 {
		t.Fatalf("MaxResults 0: %d %v", pages, got)
	}
	if got, _ := collect("other", nil); !reflect.DeepEqual(got, []string{foreign}) {
		t.Fatalf("the other workgroup lists %v", got)
	}
	first := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg", "MaxResults": 2})
	token := first.body["NextToken"]
	for name, input := range map[string]map[string]any{
		"another workgroup": {"WorkGroup": "other", "NextToken": token},
		"garbage":           {"WorkGroup": "wg", "NextToken": "zzz"},
		"a results token":   {"WorkGroup": "wg", "NextToken": pageToken("GetQueryResults", "us-east-1", athenaTestWG+"wg", 3)},
		"page too large":    {"WorkGroup": "wg", "MaxResults": 51},
		"negative page":     {"WorkGroup": "wg", "MaxResults": -1},
		"missing workgroup": {"WorkGroup": "nope"},
		"missing primary":   {},
	} {
		if r := h.athena("ListQueryExecutions", input); r.status != 400 || r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// More executions than the default page: 50, then the rest.
	for i := 0; i < 47; i++ {
		h.athenaStarted("wg", athenaTestSQL)
		h.wait(20 * time.Millisecond)
	}
	if got, pages := collect("wg", nil); len(got) != 52 || pages != 2 {
		t.Fatalf("default paging: %d ids in %d pages", len(got), pages)
	}
	empty := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg", "NextToken": pageToken("ListQueryExecutions", "us-east-1", athenaTestWG+"wg", 1)})
	if !reflect.DeepEqual(empty.body, map[string]any{"QueryExecutionIds": []any{}}) {
		t.Fatalf("a page after the oldest execution: %s", empty.raw)
	}
}

func TestAthenaClientRequestTokenReplaysAndRefusesChangedParameters(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaGroup("us-east-1", "second")
	h.athenaGroup("ap-northeast-1", "wg")
	token := strings.Repeat("t", 32)
	input := func() map[string]any {
		return map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL, "ClientRequestToken": token, "QueryExecutionContext": map[string]any{"Catalog": "SimulatorLocal"}}
	}
	first := h.athena("StartQueryExecution", input())
	expect(t, first, 200, "")
	h.wait(time.Hour)
	before := athenaStored(t, h.db)
	replay := h.athena("StartQueryExecution", input())
	expect(t, replay, 200, "")
	if replay.body["QueryExecutionId"] != first.body["QueryExecutionId"] {
		t.Fatalf("replay %v, first %v", replay.body, first.body)
	}
	changes := map[string]func(map[string]any){
		"statement": func(m map[string]any) { m["QueryString"] = athenaTestSQL + " LIMIT 1" },
		"workgroup": func(m map[string]any) { m["WorkGroup"] = "second" },
		"context":   func(m map[string]any) { m["QueryExecutionContext"] = map[string]any{"Catalog": "simulatorlocal"} },
		"reuse":     func(m map[string]any) { m["ResultReuseConfiguration"] = map[string]any{} },
	}
	for name, change := range changes {
		changed := input()
		change(changed)
		refused := h.athena("StartQueryExecution", changed)
		expect(t, refused, 400, "InvalidRequestException")
		// The workgroup of the first execution may be one the caller cannot read.
		if strings.Contains(refused.raw, first.body["QueryExecutionId"].(string)) {
			t.Fatalf("%s: the refusal names the first execution: %s", name, refused.raw)
		}
		if after := athenaStored(t, h.db); after != before {
			t.Fatalf("%s: a refused replay changed the store", name)
		}
	}
	// The token is scoped to its Region, and a request without one always starts a new execution.
	elsewhere := h.athenaIn("ap-northeast-1", "StartQueryExecution", input())
	expect(t, elsewhere, 200, "")
	if elsewhere.body["QueryExecutionId"] == first.body["QueryExecutionId"] {
		t.Fatal("a token replayed across Regions")
	}
	plain := map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL}
	if a, b := h.athena("StartQueryExecution", plain), h.athena("StartQueryExecution", plain); a.body["QueryExecutionId"] == b.body["QueryExecutionId"] {
		t.Fatal("two starts without a token share an execution")
	}
	// An omitted WorkGroup and primary are the same request.
	h.athenaGroup("us-east-1", "primary")
	other := strings.Repeat("p", 32)
	implicit := h.athena("StartQueryExecution", map[string]any{"QueryString": athenaTestSQL, "ClientRequestToken": other})
	explicit := h.athena("StartQueryExecution", map[string]any{"QueryString": athenaTestSQL, "ClientRequestToken": other, "WorkGroup": "primary"})
	expect(t, implicit, 200, "")
	if explicit.body["QueryExecutionId"] != implicit.body["QueryExecutionId"] {
		t.Fatalf("primary replay %s", explicit.raw)
	}
	// The token lives as long as its execution: after the history it starts a new one.
	h.wait(45 * 24 * time.Hour)
	renewed := h.athena("StartQueryExecution", input())
	expect(t, renewed, 200, "")
	if renewed.body["QueryExecutionId"] == first.body["QueryExecutionId"] {
		t.Fatal("a token outlived its execution")
	}
}

func TestAthenaResultsExpireAfterADayAndHistoryAfterFortyFiveDays(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaGroup("us-east-1", "quiet")
	h.athenaGroup("ap-northeast-1", "wg")
	id := h.athenaStarted("wg", athenaTestSQL)
	far := h.athenaIn("ap-northeast-1", "StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL})
	expect(t, far, 200, "")
	results := func() reply { return h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id}) }
	// Results are readable up to one millisecond before 24 hours after completion.
	h.wait(2*time.Second + 24*time.Hour - time.Millisecond)
	expect(t, results(), 200, "")
	h.wait(time.Millisecond)
	gone := results()
	expect(t, gone, 400, "InvalidRequestException")
	if !strings.Contains(gone.raw, "no longer available") {
		t.Fatal(gone.raw)
	}
	if state := h.athenaState(id); state != "SUCCEEDED" {
		t.Fatalf("an execution without results is %s", state)
	}
	stored := func(id string) (found bool, result sql.NullString) {
		err := h.db.QueryRow("SELECT result FROM aws_athena_executions WHERE id=?", id).Scan(&result)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return err == nil, result
	}
	if _, result := stored(id); !result.Valid {
		t.Fatal("reads must not write")
	}
	// The next start of the Region drops the expired result, and only that.
	fresh := h.athenaStarted("quiet", athenaTestSQL)
	if _, result := stored(id); result.Valid {
		t.Fatal("an expired result stayed in the store")
	}
	if _, result := stored(fresh); !result.Valid {
		t.Fatal("a new result was dropped")
	}
	if _, result := stored(str(far.body["QueryExecutionId"])); !result.Valid {
		t.Fatal("a start dropped a result of another Region")
	}
	expect(t, results(), 400, "InvalidRequestException")

	// One millisecond before 45 days the execution is still in the history.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC).Add(45*24*time.Hour - time.Millisecond)
	if state := h.athenaState(id); state != "SUCCEEDED" {
		t.Fatal(state)
	}
	if listed := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}); len(listed.body["QueryExecutionIds"].([]any)) != 1 {
		t.Fatal(listed.raw)
	}
	expect(t, h.athena("DeleteWorkGroup", map[string]any{"WorkGroup": "wg"}), 400, "InvalidRequestException")
	h.wait(time.Millisecond)
	for _, op := range []string{"GetQueryExecution", "GetQueryResults", "StopQueryExecution"} {
		expect(t, h.athena(op, map[string]any{"QueryExecutionId": id}), 400, "InvalidRequestException")
	}
	if listed := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}); len(listed.body["QueryExecutionIds"].([]any)) != 0 {
		t.Fatal(listed.raw)
	}
	if found, _ := stored(id); !found {
		t.Fatal("reads must not delete")
	}
	h.athenaStarted("quiet", athenaTestSQL)
	if found, _ := stored(id); found {
		t.Fatal("an execution past the history stayed in the store")
	}
	if found, _ := stored(fresh); !found {
		t.Fatal("an execution inside the history was deleted")
	}
	if found, _ := stored(str(far.body["QueryExecutionId"])); !found {
		t.Fatal("a start deleted history of another Region")
	}
	// A workgroup whose executions all left the history is empty again.
	expect(t, h.athena("DeleteWorkGroup", map[string]any{"WorkGroup": "wg"}), 200, "")
}

func TestAthenaDeleteWorkGroupRemovesItsExecutionsOnlyWhenRecursive(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaGroup("us-east-1", "keep")
	id := h.athenaStarted("wg", athenaTestSQL)
	kept := h.athenaStarted("keep", athenaTestSQL)
	before := athenaStored(t, h.db)
	for _, input := range []map[string]any{{"WorkGroup": "wg"}, {"WorkGroup": "wg", "RecursiveDeleteOption": false}} {
		refused := h.athena("DeleteWorkGroup", input)
		expect(t, refused, 400, "InvalidRequestException")
		if !strings.Contains(refused.raw, "not empty") {
			t.Fatal(refused.raw)
		}
	}
	if after := athenaStored(t, h.db); after != before {
		t.Fatal("a refused delete changed the store")
	}
	expect(t, h.athena("DeleteWorkGroup", map[string]any{"WorkGroup": "wg", "RecursiveDeleteOption": true}), 200, "")
	for _, op := range []string{"GetQueryExecution", "GetQueryResults", "StopQueryExecution"} {
		expect(t, h.athena(op, map[string]any{"QueryExecutionId": id}), 400, "InvalidRequestException")
	}
	expect(t, h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}), 400, "InvalidRequestException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_athena_executions").Scan(&n); err != nil || n != 1 {
		t.Fatalf("executions left: %d %v", n, err)
	}
	if h.athenaState(kept) != "QUEUED" {
		t.Fatal("another workgroup lost its execution")
	}
	// A workgroup created again under the name starts with an empty history.
	h.athenaGroup("us-east-1", "wg")
	if listed := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}); len(listed.body["QueryExecutionIds"].([]any)) != 0 {
		t.Fatal(listed.raw)
	}
	expect(t, h.athena("DeleteWorkGroup", map[string]any{"WorkGroup": "wg"}), 200, "")
}

func TestAthenaRegionsAreIsolated(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	id := h.athenaStarted("wg", athenaTestSQL)
	h.wait(2 * time.Second)
	// The workgroup and its execution do not exist in the other Region.
	expect(t, h.athenaIn("ap-northeast-1", "StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL}), 400, "InvalidRequestException")
	expect(t, h.athenaIn("ap-northeast-1", "ListQueryExecutions", map[string]any{"WorkGroup": "wg"}), 400, "InvalidRequestException")
	for _, op := range []string{"GetQueryExecution", "GetQueryResults", "StopQueryExecution"} {
		expect(t, h.athenaIn("ap-northeast-1", op, map[string]any{"QueryExecutionId": id}), 400, "InvalidRequestException")
	}
	h.athenaGroup("ap-northeast-1", "wg")
	far := h.athenaIn("ap-northeast-1", "StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL})
	expect(t, far, 200, "")
	listed := h.athenaIn("ap-northeast-1", "ListQueryExecutions", map[string]any{"WorkGroup": "wg"})
	if !reflect.DeepEqual(listed.body["QueryExecutionIds"], []any{far.body["QueryExecutionId"]}) {
		t.Fatalf("the other Region lists %s", listed.raw)
	}
	if here := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}); !reflect.DeepEqual(here.body["QueryExecutionIds"], []any{id}) {
		t.Fatalf("this Region lists %s", here.raw)
	}
	expect(t, h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": far.body["QueryExecutionId"]}), 400, "InvalidRequestException")
	// Deleting the workgroup of one Region leaves the other Region's history.
	expect(t, h.athenaIn("ap-northeast-1", "DeleteWorkGroup", map[string]any{"WorkGroup": "wg", "RecursiveDeleteOption": true}), 200, "")
	if got := athenaCells(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id})); len(got) != 4 {
		t.Fatalf("rows %v", got)
	}
	expect(t, h.athenaIn("eu-west-3", "ListQueryExecutions", map[string]any{"WorkGroup": "wg"}), 400, "")
}

func TestAthenaStateSurvivesARestart(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	done := h.athenaStarted("wg", athenaTestSQL)
	h.wait(2 * time.Second)
	pending := h.athenaStarted("wg", athenaTestSQL)
	stopped := h.athenaStarted("wg", athenaTestSQL)
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": stopped}), 200, "")
	before := athenaStored(t, h.db)

	restarted, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{athena})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	if after := athenaStored(t, h.db); after != before {
		t.Fatalf("a restart changed the store\n%s\n%s", before, after)
	}
	if h.athenaState(done) != "SUCCEEDED" || h.athenaState(pending) != "QUEUED" || h.athenaState(stopped) != "CANCELLED" {
		t.Fatal("states changed across the restart")
	}
	if got := athenaCells(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": done})); !reflect.DeepEqual(got[1], []string{"mouse", "7"}) {
		t.Fatalf("rows %v", got)
	}
	// The execution that was queued before the restart finishes once, by the clock.
	h.wait(2 * time.Second)
	if h.athenaState(pending) != "SUCCEEDED" || h.athenaState(stopped) != "CANCELLED" {
		t.Fatal("states after the restart")
	}
	expect(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": stopped}), 400, "InvalidRequestException")
	if listed := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}); !reflect.DeepEqual(listed.body["QueryExecutionIds"], []any{stopped, pending, done}) {
		t.Fatal(listed.raw)
	}
}

func TestAthenaWorkGroupsStoredByThePreviousReleaseStillLoad(t *testing.T) {
	h := newAthenaLab(t)
	// Rows exactly as the release before query executions wrote them.
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('athena','us-east-1','workGroup','','legacy','legacy','arn:aws:athena:us-east-1:000000000000:workgroup/legacy','{"Configuration":{"EnforceWorkGroupConfiguration":true,"ResultConfiguration":{"OutputLocation":"s3://bucket/prefix/"}},"CreationTime":"2026-11-06T12:00:00Z","Description":"old","Name":"legacy","State":"ENABLED"}','{"a":"b"}',901,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('athena','us-east-1','workGroup','','plain','plain','arn:aws:athena:us-east-1:000000000000:workgroup/plain','{"CreationTime":"2026-11-06T12:00:00Z","Name":"plain","State":"ENABLED"}','{}',902,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('athena','us-east-1','workGroup','','managed','managed','arn:aws:athena:us-east-1:000000000000:workgroup/managed','{"Configuration":{"ManagedQueryResultsConfiguration":{"Enabled":true}},"CreationTime":"2026-11-06T12:00:00Z","Name":"managed","State":"ENABLED"}','{}',903,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('athena','us-east-1','workGroup','','odd','odd','arn:aws:athena:us-east-1:000000000000:workgroup/odd','{"Configuration":{"ManagedQueryResultsConfiguration":{"Enabled":true}},"Name":"odd","State":"PAUSED"}','{}',904,1)`)
	restarted, err := New(h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{athena})
	if err != nil {
		t.Fatal("start-up failed on stored rows:", err)
	}
	h.engine = restarted
	got := h.athena("GetWorkGroup", map[string]any{"WorkGroup": "legacy"})
	expect(t, got, 200, "")
	if location := lookupPath(got.body, "WorkGroup.Configuration.ResultConfiguration.OutputLocation"); location != "s3://bucket/prefix/" {
		t.Fatalf("legacy workgroup %s", got.raw)
	}
	before := athenaStored(t, h.db)
	// An old workgroup is not promoted to managed results: its own settings decide.
	s3 := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "legacy", "QueryString": athenaTestSQL})
	expect(t, s3, 400, "InvalidRequestException")
	bare := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "plain", "QueryString": athenaTestSQL})
	expect(t, bare, 400, "InvalidRequestException")
	if !strings.Contains(s3.raw, "Amazon S3") || !strings.Contains(bare.raw, "No output location provided") {
		t.Fatalf("%s\n%s", s3.raw, bare.raw)
	}
	// A State the service never wrote is reported, not guessed.
	expect(t, h.athena("StartQueryExecution", map[string]any{"WorkGroup": "odd", "QueryString": athenaTestSQL}), 500, "InternalServerException")
	if after := athenaStored(t, h.db); after != before {
		t.Fatal("refused starts changed the store")
	}
	h.athenaStarted("managed", athenaTestSQL)
	for _, name := range []string{"legacy", "plain"} {
		expect(t, h.athena("ListQueryExecutions", map[string]any{"WorkGroup": name}), 200, "")
		expect(t, h.athena("DeleteWorkGroup", map[string]any{"WorkGroup": name}), 200, "")
	}
}

func TestAthenaUnboundOperationsAnswer501AndUnknownOnes400(t *testing.T) {
	h := newAthenaLab(t)
	for _, op := range []string{"BatchGetQueryExecution", "GetQueryRuntimeStatistics", "StartCalculationExecution", "CreateNamedQuery", "GetTableMetadata", "ListDatabases", "StartSession", "CreatePreparedStatement", "ListEngineVersions"} {
		r := h.athena(op, map[string]any{})
		expect(t, r, 501, "UnknownOperationException")
	}
	// A name the pinned model does not have is not an Athena operation at all.
	expect(t, h.athena("CancelQueryExecution", map[string]any{}), 400, "UnknownOperationException")
	if len(h.policy.calls) != 0 {
		t.Fatalf("unbound operations reached authorization: %v", h.policy.calls)
	}
}

func TestAthenaDamagedExecutionRowsAreReportedAndLeftAlone(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	id := h.athenaStarted("wg", athenaTestSQL)
	healthy := h.athenaStarted("wg", athenaTestSQL)
	h.wait(2 * time.Second)
	for column, value := range map[string]string{"columns": "'{'", "context": "'['", "reuse": "'x'", "result": "'nope'", "result ": "NULL", " result": "'null'", "result  ": `'[["only one cell"]]'`} {
		var original sql.NullString
		name := strings.TrimSpace(column)
		if err := h.db.QueryRow("SELECT "+name+" FROM aws_athena_executions WHERE id=?", id).Scan(&original); err != nil {
			t.Fatal(err)
		}
		inject(t, h.db, "UPDATE aws_athena_executions SET "+name+"="+value+" WHERE id='"+id+"'")
		before := athenaStored(t, h.db)
		expect(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id}), 500, "InternalServerException")
		if name != "result" {
			expect(t, h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": id}), 500, "InternalServerException")
			expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": id}), 500, "InternalServerException")
		}
		if after := athenaStored(t, h.db); after != before {
			t.Fatalf("%s: a damaged row was rewritten", column)
		}
		// Other executions and new starts are not affected.
		if got := athenaCells(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": healthy})); len(got) != 4 {
			t.Fatal(got)
		}
		expect(t, h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"}), 200, "")
		if _, err := h.db.Exec("UPDATE aws_athena_executions SET "+name+"=? WHERE id=?", original, id); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, h.athena("GetQueryResults", map[string]any{"QueryExecutionId": id}), 200, "")
	// A damaged row is not disclosed to a caller without access to every workgroup.
	inject(t, h.db, "UPDATE aws_athena_executions SET columns='{' WHERE id='"+id+"'")
	h.policy.deny["athena:GetQueryExecution "+athenaTestWG+"*"] = true
	expect(t, h.athena("GetQueryExecution", map[string]any{"QueryExecutionId": id}), 403, "AccessDeniedException")
}

func TestAthenaConcurrentRequestsNeverFail(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	token := strings.Repeat("c", 32)
	target := h.athenaStarted("wg", athenaTestSQL)
	const workers = 16
	ids := make([]string, workers)
	failures := make(chan string, workers*4)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			same := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL, "ClientRequestToken": token})
			own := h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL})
			stop := h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": target})
			list := h.athena("ListQueryExecutions", map[string]any{"WorkGroup": "wg"})
			for _, r := range []reply{same, own, stop, list} {
				if r.status != 200 {
					failures <- r.raw
				}
			}
			ids[i] = str(same.body["QueryExecutionId"])
		}(i)
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal("a concurrent request failed: ", failure)
	}
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("one token produced several executions: %v", ids)
		}
	}
	var n, cancelled int
	if err := h.db.QueryRow("SELECT count(*), count(cancelled_ms) FROM aws_athena_executions").Scan(&n, &cancelled); err != nil || n != workers+2 || cancelled != 1 {
		t.Fatalf("%d executions, %d cancelled, %v", n, cancelled, err)
	}
}

func TestAthenaStartEnforcesTheActiveQueryQuotaAndTheHistoryLimit(t *testing.T) {
	if len(athenaActiveDML) != 4 || athenaActiveLimit("us-east-1") != 200 || athenaActiveLimit("us-west-2") != 150 || athenaActiveLimit("ap-northeast-1") != 150 || athenaActiveLimit("eu-west-1") != 150 {
		t.Fatal("the Active DML queries quota does not match the published table")
	}
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	h.athenaGroup("us-east-1", "spare")
	h.athenaGroup("ap-northeast-1", "wg")
	start := func(region string) reply {
		return h.athenaIn(region, "StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL})
	}
	for i := 0; i < 150; i++ {
		expect(t, start("ap-northeast-1"), 200, "")
	}
	// The quota of one Region does not count another Region's queries.
	var last string
	for i := 0; i < 200; i++ {
		r := start("us-east-1")
		expect(t, r, 200, "")
		last = str(r.body["QueryExecutionId"])
	}
	before := athenaStored(t, h.db)
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		throttled := start(region)
		expect(t, throttled, 400, "TooManyRequestsException")
		if !strings.Contains(throttled.raw, "active DML queries") {
			t.Fatal(throttled.raw)
		}
	}
	if after := athenaStored(t, h.db); after != before {
		t.Fatal("a throttled start changed the store")
	}
	// A stopped query is no longer active, and neither is a finished one.
	expect(t, h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": last}), 200, "")
	expect(t, start("us-east-1"), 200, "")
	expect(t, start("us-east-1"), 400, "TooManyRequestsException")
	h.wait(2*time.Second - time.Millisecond)
	expect(t, start("us-east-1"), 400, "TooManyRequestsException")
	h.wait(time.Millisecond)
	// 201 executions are kept so far; fill the Region's history of 1,000.
	for kept := 201; kept < athenaMaxExecutions; kept++ {
		if (kept-201)%200 == 0 {
			h.wait(2 * time.Second)
		}
		expect(t, start("us-east-1"), 200, "")
	}
	h.wait(2 * time.Second)
	before = athenaStored(t, h.db)
	full := start("us-east-1")
	expect(t, full, 400, "TooManyRequestsException")
	if !strings.Contains(full.raw, "at most 1000 query executions") {
		t.Fatal(full.raw)
	}
	if after := athenaStored(t, h.db); after != before {
		t.Fatal("a start beyond the history limit changed the store")
	}
	// The other Region is not full, and deleting a workgroup frees this one.
	expect(t, start("ap-northeast-1"), 200, "")
	expect(t, h.athena("DeleteWorkGroup", map[string]any{"WorkGroup": "wg", "RecursiveDeleteOption": true}), 200, "")
	expect(t, h.athena("StartQueryExecution", map[string]any{"WorkGroup": "spare", "QueryString": athenaTestSQL}), 200, "")
}

func TestAthenaStorageFaultsLeaveNoPartialWrite(t *testing.T) {
	serve := func(t *testing.T, db *sql.DB) *harness {
		h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
		engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{athena})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		h.athenaGroup("us-east-1", "wg")
		return h
	}
	failure := func(r reply) error {
		if r.status != 200 {
			return errors.New(r.raw)
		}
		return nil
	}
	operations := map[string]func(*testing.T, *sql.DB) func(context.Context) error{
		"start": func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := serve(t, db)
			// An expired execution and an expired result give the start its clean-up work.
			old := h.athenaStarted("wg", athenaTestSQL)
			h.wait(46 * 24 * time.Hour)
			h.athenaStarted("wg", athenaTestSQL)
			h.wait(25 * time.Hour)
			_ = old
			return func(context.Context) error {
				return failure(h.athena("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL, "ClientRequestToken": strings.Repeat("f", 32)}))
			}
		},
		"stop": func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := serve(t, db)
			id := h.athenaStarted("wg", athenaTestSQL)
			return func(context.Context) error {
				return failure(h.athena("StopQueryExecution", map[string]any{"QueryExecutionId": id}))
			}
		},
		"recursive delete": func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := serve(t, db)
			h.athenaStarted("wg", athenaTestSQL)
			return func(context.Context) error {
				return failure(h.athena("DeleteWorkGroup", map[string]any{"WorkGroup": "wg", "RecursiveDeleteOption": true}))
			}
		},
	}
	for name, setup := range operations {
		t.Run(name+" is atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		t.Run(name+" recovers", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
	}
	reads := func(t *testing.T, db *sql.DB) func(context.Context) error {
		h := serve(t, db)
		id := h.athenaStarted("wg", athenaTestSQL)
		h.wait(2 * time.Second)
		return func(context.Context) error {
			for op, input := range map[string]map[string]any{"GetQueryExecution": {"QueryExecutionId": id}, "GetQueryResults": {"QueryExecutionId": id}, "ListQueryExecutions": {"WorkGroup": "wg"}} {
				if err := failure(h.athena(op, input)); err != nil {
					return err
				}
			}
			return nil
		}
	}
	t.Run("reads report a failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, reads) })
}

func TestAthenaACancelledRequestStoresNothing(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	id := h.athenaStarted("wg", athenaTestSQL)
	before := athenaStored(t, h.db)
	send := func(op string, input any) reply {
		data, _ := json.Marshal(input)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
		req.Header.Set("X-Amz-Target", "AmazonAthena."+op)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		sign(req, "athena", "us-east-1")
		return h.do(req)
	}
	expect(t, send("StartQueryExecution", map[string]any{"WorkGroup": "wg", "QueryString": athenaTestSQL}), 500, "InternalServerException")
	expect(t, send("StopQueryExecution", map[string]any{"QueryExecutionId": id}), 500, "InternalServerException")
	if after := athenaStored(t, h.db); after != before {
		t.Fatalf("a cancelled request changed the store\n%s\n%s", before, after)
	}
	if h.athenaState(id) != "QUEUED" {
		t.Fatal("a cancelled stop cancelled the execution")
	}
}

func TestAthenaWorkGroupsAreLimitedToTheDocumentedQuotaPerRegion(t *testing.T) {
	h := newAthenaLab(t)
	for i := 0; i < 1000; i++ {
		if r := h.athena("CreateWorkGroup", map[string]any{"Name": fmt.Sprintf("wg-%04d", i)}); r.status != 200 {
			t.Fatalf("workgroup %d: %s", i, r.raw)
		}
	}
	expect(t, h.athena("CreateWorkGroup", map[string]any{"Name": "one-too-many"}), 400, "InvalidRequestException")
	expect(t, h.athenaIn("ap-northeast-1", "CreateWorkGroup", map[string]any{"Name": "one-too-many"}), 200, "")
}

func TestAthenaReplayAfterWorkGroupDisabled(t *testing.T) {
	h := newAthenaLab(t)
	h.athenaGroup("us-east-1", "wg")
	start := func() reply {
		return h.athena("StartQueryExecution", map[string]any{
			"WorkGroup": "wg", "QueryString": athenaTestSQL, "ClientRequestToken": strings.Repeat("t", 32),
		})
	}
	first := start()
	expect(t, first, 200, "")
	expect(t, h.athena("UpdateWorkGroup", map[string]any{"WorkGroup": "wg", "State": "DISABLED"}), 200, "")
	before := athenaStored(t, h.db)
	replay := start()
	expect(t, replay, 200, "")
	if replay.body["QueryExecutionId"] != first.body["QueryExecutionId"] || athenaStored(t, h.db) != before {
		t.Fatal("replay must return the original ID without changing the store")
	}
}
