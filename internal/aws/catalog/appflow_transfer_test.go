package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// appFlowHarness binds AppFlow to a stand-in for the provider's S3 copy that
// works on the core bucket tables, so the catalog behaviour is tested without
// the provider package. The real copy is tested in internal/aws.
func appFlowHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, appFlow)
	h.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		return func(action, resource string) string {
			d, _ := h.policy.authorize(ctx, principal, action, resource)
			return d
		}, nil
	}
	h.engine.cfg.AppFlowTransfer = func(ctx context.Context, tx *sql.Tx, c AppFlowCopy) (AppFlowCopied, error) {
		var out AppFlowCopied
		if err := c.Allow("s3:ListBucket", "arn:aws:s3:::"+c.SourceBucket); err != nil {
			return out, err
		}
		for _, bucket := range []string{c.SourceBucket, c.DestBucket} {
			var region string
			if err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", bucket).Scan(&region); err != nil || region != c.Region {
				return AppFlowCopied{}, Failure("ResourceNotFoundException", "bucket missing")
			}
		}
		rows, err := tx.QueryContext(ctx, "SELECT key,data FROM objects WHERE bucket=? AND substr(key,1,?)=? ORDER BY key", c.SourceBucket, len(c.SourcePrefix), c.SourcePrefix)
		if err != nil {
			return out, err
		}
		type object struct {
			key  string
			data []byte
		}
		var found []object
		for rows.Next() {
			var o object
			if err := rows.Scan(&o.key, &o.data); err != nil {
				return out, err
			}
			found = append(found, o)
		}
		rows.Close()
		if len(found) > c.MaxObjects {
			return AppFlowCopied{}, Failure("ServiceQuotaExceededException", "too many objects")
		}
		for _, o := range found {
			target := c.DestPrefix + o.key[len(c.SourcePrefix):]
			if err := c.Allow("s3:GetObject", "arn:aws:s3:::"+c.SourceBucket+"/"+o.key); err != nil {
				return AppFlowCopied{}, err
			}
			if err := c.Allow("s3:PutObject", "arn:aws:s3:::"+c.DestBucket+"/"+target); err != nil {
				return AppFlowCopied{}, err
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO objects(bucket,key,content_type,etag,modified,data) VALUES(?,?,'text/plain','e','2026-01-01T00:00:00Z',?)", c.DestBucket, target, o.data); err != nil {
				return AppFlowCopied{}, err
			}
			out.Objects++
			out.Bytes += int64(len(o.data))
		}
		return out, nil
	}
	return h
}

func appFlowBuckets(t *testing.T, h *harness, objects map[string]string) {
	t.Helper()
	inject(t, h.db, "INSERT INTO buckets VALUES('src','us-east-1','2026-01-01T00:00:00Z')", "INSERT INTO buckets VALUES('dst','us-east-1','2026-01-01T00:00:00Z')")
	for key, data := range objects {
		inject(t, h.db, fmt.Sprintf("INSERT INTO objects VALUES('src','%s','text/plain','e','2026-01-01T00:00:00Z',x'%x')", key, data))
	}
}

func runnableFlow(name string) map[string]any {
	f := s3Flow(name)
	f["sourceFlowConfig"] = map[string]any{"connectorType": "S3", "sourceConnectorProperties": map[string]any{"S3": map[string]any{
		"bucketName": "src", "bucketPrefix": "in/", "s3InputFormatConfig": map[string]any{"s3InputFileType": "JSON"}}}}
	f["destinationFlowConfigList"] = []any{map[string]any{"connectorType": "S3", "destinationConnectorProperties": map[string]any{"S3": map[string]any{
		"bucketName": "dst", "bucketPrefix": "out/", "s3OutputFormatConfig": map[string]any{"fileType": "JSON"}}}}}
	return f
}

func dstKeys(t *testing.T, h *harness) []string {
	t.Helper()
	rows, err := h.db.Query("SELECT key FROM objects WHERE bucket='dst' ORDER BY key")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

func appFlowRows(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_appflow_executions").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAppFlowStartFlowCopiesObjectsAndRecordsTheRun(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": `{"a":1}`, "in/sub/b.json": `{"b":22}`, "other/c.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	expect(t, call("/create-flow", runnableFlow("run")), 200, "")
	h.now = h.now.Add(time.Hour)
	started := call("/start-flow", map[string]any{"flowName": "run"})
	expect(t, started, 200, "")
	id := str(started.body["executionId"])
	if id == "" || started.body["flowStatus"] != "Active" || started.body["flowArn"] != "arn:aws:appflow:us-east-1:000000000000:flow/run" {
		t.Fatalf("start-flow %v", started.body)
	}
	if keys := strings.Join(dstKeys(t, h), ","); keys != "out/a.json,out/sub/b.json" {
		t.Fatalf("copied %s", keys)
	}
	records := call("/describe-flow-execution-records", map[string]any{"flowName": "run"})
	expect(t, records, 200, "")
	list := records.body["flowExecutions"].([]any)
	run := list[0].(map[string]any)
	result := run["executionResult"].(map[string]any)
	if len(list) != 1 || run["executionId"] != id || run["executionStatus"] != "Successful" || result["bytesProcessed"].(json.Number).String() != "15" || result["bytesWritten"].(json.Number).String() != "15" || result["recordsProcessed"] != nil {
		t.Fatalf("records %v", records.body)
	}
	described := call("/describe-flow", map[string]any{"flowName": "run"})
	if details := described.body["lastRunExecutionDetails"].(map[string]any); details["mostRecentExecutionStatus"] != "Successful" || details["mostRecentExecutionTime"] == nil {
		t.Fatalf("last run %v", described.body)
	}
	// A second run overwrites the same destination keys and is listed first.
	h.now = h.now.Add(time.Hour)
	second := call("/start-flow", map[string]any{"flowName": "run"})
	expect(t, second, 200, "")
	list = call("/describe-flow-execution-records", map[string]any{"flowName": "run"}).body["flowExecutions"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["executionId"] != second.body["executionId"] || list[1].(map[string]any)["executionId"] != id {
		t.Fatalf("order %v", list)
	}
}

func TestAppFlowStartFlowReplaysAClientTokenWithoutRunningAgain(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	expect(t, call("/create-flow", runnableFlow("tok")), 200, "")
	expect(t, call("/create-flow", runnableFlow("other")), 200, "")
	first := call("/start-flow", map[string]any{"flowName": "tok", "clientToken": "one"})
	expect(t, first, 200, "")
	h.now = h.now.Add(time.Hour)
	inject(t, h.db, "DELETE FROM objects WHERE bucket='dst'")
	again := call("/start-flow", map[string]any{"flowName": "tok", "clientToken": "one"})
	expect(t, again, 200, "")
	if again.body["executionId"] != first.body["executionId"] || appFlowRows(t, h) != 1 || len(dstKeys(t, h)) != 0 {
		t.Fatalf("the replay ran the flow again: %v rows=%d", again.body, appFlowRows(t, h))
	}
	// The token holds for 8 hours, then the same value starts a new run.
	h.now = h.now.Add(5 * time.Hour)
	if replay := call("/start-flow", map[string]any{"flowName": "tok", "clientToken": "one"}); replay.body["executionId"] != first.body["executionId"] {
		t.Fatalf("a token inside its window must replay: %v", replay.body)
	}
	h.now = h.now.Add(4 * time.Hour)
	if fresh := call("/start-flow", map[string]any{"flowName": "tok", "clientToken": "one"}); fresh.status != 200 || fresh.body["executionId"] == first.body["executionId"] || appFlowRows(t, h) != 2 {
		t.Fatalf("an expired token must run again: %v", fresh.body)
	}
	if other := call("/start-flow", map[string]any{"flowName": "tok", "clientToken": "two"}); other.status != 200 || other.body["executionId"] == first.body["executionId"] {
		t.Fatalf("a new token must run: %v", other.body)
	}
	if other := call("/start-flow", map[string]any{"flowName": "other", "clientToken": "one"}); other.status != 200 || other.body["executionId"] == first.body["executionId"] {
		t.Fatalf("tokens are scoped to a flow: %v", other.body)
	}
}

func TestAppFlowStartFlowRefusalsChangeNothing(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	mutate := func(edit func(f map[string]any)) map[string]any {
		f := runnableFlow("x")
		edit(f)
		return f
	}
	s3in := func(f map[string]any) map[string]any {
		return f["sourceFlowConfig"].(map[string]any)["sourceConnectorProperties"].(map[string]any)["S3"].(map[string]any)
	}
	s3out := func(f map[string]any) map[string]any {
		return f["destinationFlowConfigList"].([]any)[0].(map[string]any)["destinationConnectorProperties"].(map[string]any)["S3"].(map[string]any)
	}
	cases := map[string]map[string]any{
		"scheduled": mutate(func(f map[string]any) {
			f["triggerConfig"] = map[string]any{"triggerType": "Scheduled", "triggerProperties": map[string]any{"Scheduled": map[string]any{"scheduleExpression": "rate(1days)"}}}
		}),
		"parquet":         mutate(func(f map[string]any) { s3out(f)["s3OutputFormatConfig"] = map[string]any{"fileType": "PARQUET"} }),
		"format-mismatch": mutate(func(f map[string]any) { s3out(f)["s3OutputFormatConfig"] = map[string]any{"fileType": "CSV"} }),
		"no-input-format": mutate(func(f map[string]any) { delete(s3in(f), "s3InputFormatConfig") }),
		"aggregation": mutate(func(f map[string]any) {
			s3out(f)["s3OutputFormatConfig"] = map[string]any{"fileType": "JSON", "aggregationConfig": map[string]any{"aggregationType": "None"}}
		}),
		"filter-task": mutate(func(f map[string]any) {
			f["tasks"] = []any{map[string]any{"taskType": "Filter", "sourceFields": []any{"a"}, "connectorOperator": map[string]any{"S3": "EQUAL_TO"}}}
		}),
		"two-tasks": mutate(func(f map[string]any) {
			task := map[string]any{"taskType": "Map_all", "sourceFields": []any{}}
			f["tasks"] = []any{task, task}
		}),
		"exclusion": mutate(func(f map[string]any) {
			f["tasks"] = []any{map[string]any{"taskType": "Map_all", "sourceFields": []any{}, "taskProperties": map[string]any{"EXCLUDE_SOURCE_FIELDS_LIST": `["a"]`}}}
		}),
		"kms": mutate(func(f map[string]any) {
			f["kmsArn"] = "arn:aws:kms:us-east-1:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab"
		}),
		"same-bucket-loop": mutate(func(f map[string]any) { s3out(f)["bucketName"], s3out(f)["bucketPrefix"] = "src", "in/copy/" }),
		"incremental-pull": mutate(func(f map[string]any) {
			f["sourceFlowConfig"].(map[string]any)["incrementalPullConfig"] = map[string]any{"datetimeTypeFieldName": "ts"}
		}),
		"metadata-catalog": mutate(func(f map[string]any) {
			f["metadataCatalogConfig"] = map[string]any{"glueDataCatalog": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/r", "databaseName": "d", "tablePrefix": "p"}}
		}),
	}
	for name, flow := range cases {
		flow["flowName"] = "flow-" + name
		expect(t, call("/create-flow", flow), 200, "")
		before := call("/describe-flow", map[string]any{"flowName": "flow-" + name}).raw
		expect(t, call("/start-flow", map[string]any{"flowName": "flow-" + name}), 409, "ConflictException")
		if after := call("/describe-flow", map[string]any{"flowName": "flow-" + name}).raw; after != before || appFlowRows(t, h) != 0 || len(dstKeys(t, h)) != 0 {
			t.Fatalf("%s: a refused run changed state", name)
		}
	}
	// An old definition that names no formats is refused, not run.
	expect(t, call("/create-flow", s3Flow("legacy")), 200, "")
	expect(t, call("/start-flow", map[string]any{"flowName": "legacy"}), 409, "ConflictException")
	expect(t, call("/start-flow", map[string]any{"flowName": "missing"}), 404, "ResourceNotFoundException")
	expect(t, call("/start-flow", map[string]any{}), 400, "ValidationException")
	expect(t, call("/start-flow", map[string]any{"flowName": "legacy", "extra": 1}), 400, "ValidationException")

	// Missing destination bucket and over-limit sources are refused whole.
	expect(t, call("/create-flow", runnableFlow("run")), 200, "")
	inject(t, h.db, "DELETE FROM buckets WHERE name='dst'")
	expect(t, call("/start-flow", map[string]any{"flowName": "run"}), 404, "ResourceNotFoundException")
	inject(t, h.db, "INSERT INTO buckets VALUES('dst','us-east-1','2026-01-01T00:00:00Z')")
	for i := 0; i < 100; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO objects VALUES('src','in/n%03d','text/plain','e','2026-01-01T00:00:00Z',x'00')", i))
	}
	expect(t, call("/start-flow", map[string]any{"flowName": "run"}), 402, "ServiceQuotaExceededException")
	if appFlowRows(t, h) != 0 || len(dstKeys(t, h)) != 0 {
		t.Fatal("a refused run left rows")
	}
}

func TestAppFlowAuthorizationPrecedesDisclosureAndEveryObject(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}", "in/b.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	expect(t, call("/create-flow", runnableFlow("auth")), 200, "")
	start := map[string]any{"flowName": "auth"}
	for _, deny := range []string{
		"appflow:StartFlow", "s3:ListBucket",
		"s3:GetObject arn:aws:s3:::src/in/b.json", "s3:PutObject arn:aws:s3:::dst/out/b.json",
	} {
		h.policy.deny = map[string]bool{deny: true}
		r := call("/start-flow", start)
		expect(t, r, 403, "AccessDeniedException")
		if appFlowRows(t, h) != 0 || len(dstKeys(t, h)) != 0 {
			t.Fatalf("%s: a denied run copied or recorded something", deny)
		}
	}
	// Denial precedes existence: a missing flow and an existing one answer alike.
	h.policy.deny = map[string]bool{"appflow:StartFlow": true, "appflow:DescribeFlowExecutionRecords": true}
	expect(t, call("/start-flow", map[string]any{"flowName": "nope"}), 403, "AccessDeniedException")
	expect(t, call("/describe-flow-execution-records", map[string]any{"flowName": "nope"}), 403, "AccessDeniedException")
	expect(t, call("/describe-flow-execution-records", map[string]any{"flowName": "auth"}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	expect(t, call("/start-flow", start), 200, "")
	if len(dstKeys(t, h)) != 2 {
		t.Fatal("allowed run did not copy")
	}
}

func TestAppFlowRecordsPageNewestFirstAndKeepAHundred(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	expect(t, call("/create-flow", runnableFlow("page")), 200, "")
	var ids []string
	for i := 0; i < 105; i++ {
		r := call("/start-flow", map[string]any{"flowName": "page"})
		expect(t, r, 200, "")
		ids = append(ids, str(r.body["executionId"]))
	}
	var seen []string
	token := ""
	for pages := 0; ; pages++ {
		in := map[string]any{"flowName": "page", "maxResults": 40}
		if token != "" {
			in["nextToken"] = token
		}
		r := call("/describe-flow-execution-records", in)
		expect(t, r, 200, "")
		for _, item := range r.body["flowExecutions"].([]any) {
			seen = append(seen, str(item.(map[string]any)["executionId"]))
		}
		token = str(r.body["nextToken"])
		if token == "" {
			break
		}
		if pages > 5 {
			t.Fatal("pagination did not end")
		}
	}
	if len(seen) != 100 || seen[0] != ids[104] || seen[99] != ids[5] {
		t.Fatalf("kept %d, first %s last %s", len(seen), seen[0], seen[len(seen)-1])
	}
	if d := call("/describe-flow-execution-records", map[string]any{"flowName": "page"}); len(d.body["flowExecutions"].([]any)) != 20 || d.body["nextToken"] == nil {
		t.Fatalf("default page size: %v", d.raw)
	}
	good := call("/describe-flow-execution-records", map[string]any{"flowName": "page", "maxResults": 1}).body["nextToken"]
	expect(t, call("/create-flow", runnableFlow("page2")), 200, "")
	for _, in := range []map[string]any{
		{"flowName": "page", "nextToken": "bogus"}, {"flowName": "page2", "nextToken": good}, {"flowName": "page", "maxResults": 0}, {"flowName": "page", "maxResults": 101},
	} {
		expect(t, call("/describe-flow-execution-records", in), 400, "ValidationException")
	}
	expect(t, call("/describe-flow-execution-records", map[string]any{"flowName": "ghost"}), 404, "ResourceNotFoundException")
}

func TestAppFlowRunsSurviveRestartAndDeleteWithTheirFlow(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	expect(t, call("/create-flow", runnableFlow("keep")), 200, "")
	run := call("/start-flow", map[string]any{"flowName": "keep", "clientToken": "t"})
	expect(t, run, 200, "")
	engine, err := New(h.db, h.engine.cfg, []*Service{appFlow})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	records := call("/describe-flow-execution-records", map[string]any{"flowName": "keep"})
	if list := records.body["flowExecutions"].([]any); len(list) != 1 || list[0].(map[string]any)["executionId"] != run.body["executionId"] {
		t.Fatalf("after restart %v", records.body)
	}
	if again := call("/start-flow", map[string]any{"flowName": "keep", "clientToken": "t"}); again.body["executionId"] != run.body["executionId"] {
		t.Fatal("the token did not survive a restart")
	}
	expect(t, call("/delete-flow", map[string]any{"flowName": "keep"}), 200, "")
	if appFlowRows(t, h) != 0 {
		t.Fatal("deleting a flow kept its execution records")
	}
	expect(t, call("/create-flow", runnableFlow("keep")), 200, "")
	if list := call("/describe-flow-execution-records", map[string]any{"flowName": "keep"}).body["flowExecutions"].([]any); len(list) != 0 {
		t.Fatalf("a recreated flow inherited runs: %v", list)
	}
	if rest := call("/describe-flow", map[string]any{"flowName": "keep"}); rest.body["lastRunExecutionDetails"] != nil {
		t.Fatal("a recreated flow inherited a last run")
	}
}

func TestAppFlowRegionsAreIsolated(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	expect(t, h.rest("appflow", "POST", "/create-flow", runnableFlow("east")), 200, "")
	tokyo := func(path string, body any) reply {
		data, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", path, bytes.NewReader(data))
		sign(req, "appflow", "ap-northeast-1")
		return h.do(req)
	}
	expect(t, tokyo("/start-flow", map[string]any{"flowName": "east"}), 404, "ResourceNotFoundException")
	expect(t, tokyo("/describe-flow-execution-records", map[string]any{"flowName": "east"}), 404, "ResourceNotFoundException")
	expect(t, h.rest("appflow", "POST", "/start-flow", map[string]any{"flowName": "east"}), 200, "")
	// A flow of the same name in another Region keeps its own history and buckets.
	expect(t, tokyo("/create-flow", runnableFlow("east")), 200, "")
	expect(t, tokyo("/start-flow", map[string]any{"flowName": "east"}), 404, "ResourceNotFoundException")
	if list := tokyo("/describe-flow-execution-records", map[string]any{"flowName": "east"}).body["flowExecutions"].([]any); len(list) != 0 {
		t.Fatalf("regions share history: %v", list)
	}
}

func TestAppFlowConcurrentRunsNeverFailWithAServerError(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	expect(t, h.rest("appflow", "POST", "/create-flow", runnableFlow("many")), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 24)
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, _ := json.Marshal(map[string]any{"flowName": "many"})
			req := httptest.NewRequest("POST", "/start-flow", bytes.NewReader(data))
			sign(req, "appflow", "us-east-1")
			statuses <- h.do(req).status
		}()
	}
	wg.Wait()
	close(statuses)
	ok := 0
	for s := range statuses {
		if s >= 500 {
			t.Fatalf("a concurrent run answered %d", s)
		}
		if s == 200 {
			ok++
		}
	}
	if ok == 0 || appFlowRows(t, h) != ok {
		t.Fatalf("%d succeeded but %d records exist", ok, appFlowRows(t, h))
	}
}

func TestAppFlowUpdateFlowClientTokenAppliesOnce(t *testing.T) {
	h := appFlowHarness(t)
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	update := func(token, description string) reply {
		f := runnableFlow("up")
		delete(f, "tags")
		f["description"], f["clientToken"] = description, token
		return call("/update-flow", f)
	}
	expect(t, call("/create-flow", runnableFlow("up")), 200, "")
	stamp := func() string {
		return fmt.Sprint(call("/describe-flow", map[string]any{"flowName": "up"}).body["lastUpdatedAt"])
	}
	h.now = h.now.Add(time.Hour)
	expect(t, update("tok-1", "first"), 200, "")
	applied := stamp()
	h.now = h.now.Add(time.Hour)
	expect(t, update("tok-1", "first"), 200, "")
	if stamp() != applied {
		t.Fatal("a replayed update changed lastUpdatedAt")
	}
	expect(t, update("tok-1", "different"), 409, "ConflictException")
	if d := call("/describe-flow", map[string]any{"flowName": "up"}).body["description"]; d != "first" {
		t.Fatalf("a refused retry changed the flow: %v", d)
	}
	expect(t, update("tok-2", "second"), 200, "")
	if call("/describe-flow", map[string]any{"flowName": "up"}).body["description"] != "second" || stamp() == applied {
		t.Fatal("a new token must apply a new update")
	}
	// A token is forgotten after the 8 hours the AWS API reference states.
	h.now = h.now.Add(7 * time.Hour)
	expect(t, update("tok-2", "second"), 200, "")
	if call("/describe-flow", map[string]any{"flowName": "up"}).body["description"] != "second" {
		t.Fatal("a token inside its window must replay")
	}
	h.now = h.now.Add(2 * time.Hour)
	expect(t, update("tok-1", "third"), 200, "")
	if call("/describe-flow", map[string]any{"flowName": "up"}).body["description"] != "third" {
		t.Fatal("an expired token must apply again")
	}
}

func TestAppFlowUpdateFlowClientTokenBudgetIsBounded(t *testing.T) {
	h := appFlowHarness(t)
	expect(t, h.rest("appflow", "POST", "/create-flow", runnableFlow("budget")), 200, "")
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_catalog_idempotency SELECT 'filler','us-east-1','Filler',printf('t%d',i),'f','a',? FROM n`, maxIdempotencyRows, h.now.Unix()); err != nil {
		t.Fatal(err)
	}
	before := h.rest("appflow", "POST", "/describe-flow", map[string]any{"flowName": "budget"}).raw
	f := runnableFlow("budget")
	delete(f, "tags")
	f["description"], f["clientToken"] = "changed", "new-token"
	expect(t, h.rest("appflow", "POST", "/update-flow", f), 402, "ServiceQuotaExceededException")
	if after := h.rest("appflow", "POST", "/describe-flow", map[string]any{"flowName": "budget"}).raw; after != before {
		t.Fatalf("an exhausted token budget changed the flow:\n%s\n%s", before, after)
	}
}

func TestAppFlowCreateFlowClientTokenLastsEightHours(t *testing.T) {
	h := appFlowHarness(t)
	create := func() reply {
		f := runnableFlow("ct")
		f["clientToken"] = "c-1"
		return h.rest("appflow", "POST", "/create-flow", f)
	}
	expect(t, create(), 200, "")
	h.now = h.now.Add(7 * time.Hour)
	expect(t, create(), 200, "")
	// After the 8 hours the AWS API reference states the token is forgotten,
	// so the same request creates a flow whose name is taken.
	h.now = h.now.Add(2 * time.Hour)
	expect(t, create(), 409, "ConflictException")
}

func TestAppFlowCreateFlowForgottenClientTokenCreatesAnotherFlow(t *testing.T) {
	h := appFlowHarness(t)
	create := func(name string) reply {
		f := runnableFlow(name)
		f["clientToken"] = "c-1"
		return h.rest("appflow", "POST", "/create-flow", f)
	}
	expect(t, create("ct"), 200, "")
	// Between 8 and 24 hours the token is forgotten while its row is still
	// younger than the 24 hours other services keep theirs, so the create has
	// to drop the row before it stores the token again.
	h.now = h.now.Add(9 * time.Hour)
	expect(t, create("ct2"), 200, "")
	expect(t, h.rest("appflow", "POST", "/describe-flow", map[string]any{"flowName": "ct2"}), 200, "")
	// The token now stands for the second request.
	expect(t, create("ct2"), 200, "")
	expect(t, create("ct3"), 409, "ConflictException")
	expect(t, h.rest("appflow", "POST", "/describe-flow", map[string]any{"flowName": "ct3"}), 404, "ResourceNotFoundException")
}

// A tokened create drops token rows at two ages: AppFlow rows at the 8 hours
// AppFlow keeps a clientToken, every other service's rows at 24 hours. Neither
// rule reaches the other's rows, and neither drops a row inside its window.
func TestAppFlowTokenPurgeDropsOnlyAppFlowRowsAtEightHours(t *testing.T) {
	h := newHarness(t, appFlow, appFabric)
	flow := func(name, token string) reply {
		f := runnableFlow(name)
		f["clientToken"] = token
		return h.rest("appflow", "POST", "/create-flow", f)
	}
	// AppFabric keeps one app bundle per Region, so a replayed token answers
	// the stored bundle and a forgotten one would be refused as a second bundle.
	bundle := func(region, token string) string {
		t.Helper()
		r := afCall(h, region, "POST", "/appbundles", map[string]any{"clientToken": token})
		expect(t, r, 201, "")
		return str(afMap(r.body["appBundle"])["arn"])
	}
	const first, second, third = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	stored := bundle("us-east-1", first)
	expect(t, flow("early", "c-1"), 200, "")

	// One hour later, inside both windows: a tokened create of either service
	// drops no row, so both tokens still replay.
	h.now = h.now.Add(time.Hour)
	expect(t, flow("later", "c-2"), 200, "")
	expect(t, flow("early", "c-1"), 200, "")
	bundle("ap-northeast-1", second)
	expect(t, flow("early", "c-1"), 200, "")
	if again := bundle("us-east-1", first); again != stored {
		t.Fatalf("an AppFabric token 1 hour old answered %s, stored %s", again, stored)
	}

	// Nine hours after the first requests the AppFlow token c-1 is forgotten,
	// while the AppFabric token of the same age replays after a tokened create
	// of AppFlow and after one of AppFabric.
	h.now = h.now.Add(8 * time.Hour)
	expect(t, flow("third", "c-3"), 200, "")
	if again := bundle("us-east-1", first); again != stored {
		t.Fatalf("an AppFabric token 9 hours old answered %s after an AppFlow create, stored %s", again, stored)
	}
	expect(t, afRest(h, "POST", "/appbundles/"+afID(stored)+"/appauthorizations", map[string]any{"clientToken": third, "app": "OKTA", "authType": "apiKey",
		"credential": afAPIKey, "tenant": map[string]any{"tenantIdentifier": "o", "tenantDisplayName": "o"}}), 201, "")
	if again := bundle("us-east-1", first); again != stored {
		t.Fatalf("an AppFabric token 9 hours old answered %s after an AppFabric create, stored %s", again, stored)
	}
	// c-1 no longer stands for its request, whose flow name is taken; c-3 replays.
	expect(t, flow("early", "c-1"), 409, "ConflictException")
	expect(t, flow("third", "c-3"), 200, "")
}

func TestAppFlowUnboundOperationsStayUnavailable(t *testing.T) {
	h := appFlowHarness(t)
	for path, body := range map[string]map[string]any{
		"/stop-flow": {"flowName": "x"}, "/cancel-flow-executions": {"flowName": "x"}, "/create-connector-profile": {},
		"/describe-connector-profiles": {}, "/describe-connectors": {}, "/list-connector-entities": {},
	} {
		expect(t, h.rest("appflow", "POST", path, body), 501, "UnknownOperationException")
	}
}

func TestAppFlowStartFlowWithoutAnS3StoreIsRefused(t *testing.T) {
	h := newHarness(t, appFlow)
	expect(t, h.rest("appflow", "POST", "/create-flow", runnableFlow("none")), 200, "")
	expect(t, h.rest("appflow", "POST", "/start-flow", map[string]any{"flowName": "none"}), 409, "ConflictException")
}

func TestAppFlowStartsOnADatabaseFromBeforeExecutionRecords(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	expect(t, call("/create-flow", runnableFlow("old")), 200, "")
	inject(t, h.db, "DROP TABLE aws_appflow_executions")
	engine, err := New(h.db, h.engine.cfg, []*Service{appFlow})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if list := call("/describe-flow-execution-records", map[string]any{"flowName": "old"}).body["flowExecutions"].([]any); len(list) != 0 {
		t.Fatal("an upgraded flow has no runs")
	}
	expect(t, call("/start-flow", map[string]any{"flowName": "old"}), 200, "")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='appflow'").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("start-up or a run must not add catalog rows: %d %v", rows, err)
	}
}

// Every timestamp and number leaves in the wire type of the model: epoch
// seconds for rest-json dates, never a formatted string.
func TestAppFlowTimestampsAreEpochSeconds(t *testing.T) {
	h := appFlowHarness(t)
	appFlowBuckets(t, h, map[string]string{"in/a.json": "{}"})
	call := func(path string, body any) reply { return h.rest("appflow", "POST", path, body) }
	expect(t, call("/create-flow", runnableFlow("wire")), 200, "")
	expect(t, call("/start-flow", map[string]any{"flowName": "wire"}), 200, "")
	list := call("/describe-flow-execution-records", map[string]any{"flowName": "wire"}).body["flowExecutions"].([]any)
	run := list[0].(map[string]any)
	want := strconv.FormatFloat(float64(h.now.UnixMilli())/1000, 'f', -1, 64)
	for _, member := range []string{"startedAt", "lastUpdatedAt"} {
		n, ok := run[member].(json.Number)
		if !ok || n.String() != want {
			t.Fatalf("%s is %#v, want epoch seconds %s", member, run[member], want)
		}
	}
	for _, member := range []string{"bytesProcessed", "bytesWritten"} {
		if _, ok := run["executionResult"].(map[string]any)[member].(json.Number); !ok {
			t.Fatalf("%s is not a number", member)
		}
	}
	details := call("/describe-flow", map[string]any{"flowName": "wire"}).body["lastRunExecutionDetails"].(map[string]any)
	if n, ok := details["mostRecentExecutionTime"].(json.Number); !ok || n.String() != want {
		t.Fatalf("mostRecentExecutionTime %#v", details["mostRecentExecutionTime"])
	}
}
