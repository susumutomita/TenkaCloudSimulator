package catalog

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// erS3 is an in-memory S3 store for matching jobs. deny names the accesses
// the role may not make ("list bucket", "read bucket/key", "write bucket/key").
type erS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	deny    map[string]bool
	reqs    []EntityResolutionObjectRequest
}

func (s *erS3) hook(_ context.Context, _ *sql.Tx, r EntityResolutionObjectRequest) (EntityResolutionObjectResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, r)
	switch {
	case r.List:
		if s.deny["list "+r.Bucket] {
			return EntityResolutionObjectResult{}, &EntityResolutionObjectError{"Access denied listing " + r.Bucket}
		}
		var keys []string
		for path := range s.objects {
			if bucket, key, _ := strings.Cut(path, "/"); bucket == r.Bucket && !strings.HasSuffix(key, "/") && (key == r.Key || strings.HasPrefix(key, r.ListPrefix())) {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		if len(keys) > r.Max+1 {
			keys = keys[:r.Max+1]
		}
		return EntityResolutionObjectResult{Keys: keys}, nil
	case r.Write:
		path := r.Bucket + "/" + r.Key
		if s.deny["write "+path] || s.deny["write "+r.Bucket] {
			return EntityResolutionObjectResult{}, &EntityResolutionObjectError{"Access denied writing " + path}
		}
		if _, exists := s.objects[path]; exists {
			return EntityResolutionObjectResult{}, &EntityResolutionObjectError{"The object " + path + " exists"}
		}
		s.objects[path] = append([]byte(nil), r.Data...)
		return EntityResolutionObjectResult{}, nil
	}
	path := r.Bucket + "/" + r.Key
	if s.deny["read "+path] {
		return EntityResolutionObjectResult{}, &EntityResolutionObjectError{"Access denied reading " + path}
	}
	data, ok := s.objects[path]
	if !ok || len(data) > r.Max {
		return EntityResolutionObjectResult{}, &EntityResolutionObjectError{"The object " + path + " does not exist"}
	}
	return EntityResolutionObjectResult{Data: append([]byte(nil), data...)}, nil
}

func (s *erS3) outputs() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for path, data := range s.objects {
		if strings.HasPrefix(path, "results/") {
			out[path] = string(data)
		}
	}
	return out
}

type erJobTest struct {
	erTest
	s3 *erS3
}

const erCustomers = "id,email,phone,name\nr1,a@example.com,555-0100,Ann\nr2, A@Example.com ,,Annie\nr3,,(555) 010-0,A.\nr4,z@example.com,9,Zed\n"

// newERJobs serves Entity Resolution and Glue with an in-memory S3 store that
// holds one CSV table, crm.customers, under s3://data/customers/.
func newERJobs(t *testing.T) erJobTest {
	t.Helper()
	h := erJobTest{erTest{newHarness(t, entityResolution, glue)}, &erS3{objects: map[string][]byte{}, deny: map[string]bool{}}}
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	h.engine.cfg.EntityResolutionObject = h.s3.hook
	h.s3.objects["data/customers/part-1.csv"] = []byte(erCustomers)
	h.s3.objects["data/customers-archive/old.csv"] = []byte("invalid")
	h.table("crm", "customers", "s3://data/customers", map[string]any{"skip.header.line.count": "1"}, nil, "id", "email", "phone", "name")
	return h
}

func (h erJobTest) table(database, name, location string, params, serde map[string]any, columns ...string) {
	h.t.Helper()
	if r := h.json1("glue", "CreateDatabase", map[string]any{"DatabaseInput": map[string]any{"Name": database}}); r.status != 200 && r.code() != "AlreadyExistsException" {
		h.t.Fatalf("database: %d %s", r.status, r.raw)
	}
	cols := []any{}
	for _, c := range columns {
		cols = append(cols, map[string]any{"Name": c, "Type": "string"})
	}
	if serde == nil {
		serde = map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe", "Parameters": map[string]any{"field.delim": ","}}
	}
	input := map[string]any{"Name": name, "StorageDescriptor": map[string]any{"Location": location, "Columns": cols, "SerdeInfo": serde}}
	if params != nil {
		input["Parameters"] = params
	}
	expect(h.t, h.json1("glue", "CreateTable", map[string]any{"DatabaseName": database, "TableInput": input}), 200, "")
}

func (h erJobTest) start(workflow string) (string, map[string]any) {
	h.t.Helper()
	r := h.rest("POST", "/matchingworkflows/"+workflow+"/jobs", nil)
	expect(h.t, r, 200, "")
	id := str(r.body["jobId"])
	job := h.rest("GET", "/matchingworkflows/"+workflow+"/jobs/"+id, nil)
	expect(h.t, job, 200, "")
	return id, job.body
}

func (h erJobTest) batchDelete(region, workflow, source string, ids ...string) reply {
	h.t.Helper()
	req := httptest.NewRequest("DELETE", "/matchingworkflows/"+workflow+"/uniqueids", nil)
	if source != "" {
		req.Header.Set("inputSource", source)
	}
	if len(ids) > 0 {
		req.Header.Set("uniqueIds", strings.Join(ids, ","))
	}
	sign(req, h.binding(erModel).signingName(), region)
	return h.do(req)
}

func (h erJobTest) matchID(record map[string]any, normalize bool) reply {
	h.t.Helper()
	return h.rest("POST", "/matchingworkflows/people/matches", map[string]any{"record": record, "applyNormalization": normalize})
}

func (h erJobTest) people(normalize bool) {
	h.t.Helper()
	expect(h.t, h.schema("customers"), 200, "")
	input := erWorkflowInput("people", erTableA)
	input["inputSourceConfig"].([]any)[0].(map[string]any)["applyNormalization"] = normalize
	input["outputSourceConfig"] = []any{map[string]any{"outputS3Path": "s3://results/out/", "output": []any{map[string]any{"name": "email"}, map[string]any{"name": "phone"}}, "applyNormalization": normalize}}
	expect(h.t, h.rest("POST", "/matchingworkflows", input), 200, "")
}

func erRows(t *testing.T, text string) [][]string {
	t.Helper()
	rows, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	if err != nil {
		t.Fatalf("output is not CSV: %v\n%s", err, text)
	}
	return rows
}

func TestEntityResolutionMatchingJobReadsTheTableAndWritesResults(t *testing.T) {
	h := newERJobs(t)
	h.faults = nil // The test counts what its doubles are asked.
	h.people(true)
	id, job := h.start("people")
	if len(id) != 32 || job["jobId"] != id || job["status"] != "SUCCEEDED" {
		t.Fatalf("job %v", job)
	}
	// Timestamps leave as epoch seconds with the engine clock's milliseconds.
	if job["startTime"] != json.Number("1793966400.123") || job["endTime"] != json.Number("1793966400.123") {
		t.Fatalf("job times %v %v", job["startTime"], job["endTime"])
	}
	want := map[string]any{"inputRecords": json.Number("4"), "totalRecordsProcessed": json.Number("4"), "recordsNotProcessed": json.Number("0"), "deleteRecordsProcessed": json.Number("0"), "matchIDs": json.Number("2")}
	if fmt.Sprint(job["metrics"]) != fmt.Sprint(want) {
		t.Fatalf("metrics %v", job["metrics"])
	}
	config := job["outputSourceConfig"].([]any)[0].(map[string]any)
	if config["outputS3Path"] != "s3://results/out/" || config["roleArn"] != erRole || len(config) != 2 {
		t.Fatalf("output config %v", config)
	}
	outputs := h.s3.outputs()
	text, ok := outputs["results/out/"+id+"/success/part-00000.csv"]
	if !ok || len(outputs) != 1 {
		t.Fatalf("outputs %v", outputs)
	}
	rows := erRows(t, text)
	if !slices.Equal(rows[0], []string{"email", "phone", "InputSourceARN", "RecordId", "MatchID", "MatchRule"}) || len(rows) != 5 {
		t.Fatalf("rows %v", rows)
	}
	group := rows[1][4]
	// Normalized output: r2 shares r1's email, r3 shares r1's phone digits.
	for i, w := range [][]string{
		{"a@example.com", "5550100", erTableA, "r1", group, ""},
		{"a@example.com", "", erTableA, "r2", group, "by-email"},
		{"", "5550100", erTableA, "r3", group, "by-phone"},
		{"z@example.com", "9", erTableA, "r4", erMatchID(h.arn("people"), erTableA, "r4"), ""},
	} {
		if !slices.Equal(rows[i+1], w) {
			t.Fatalf("row %d: %v, want %v", i+1, rows[i+1], w)
		}
	}
	if group != erMatchID(h.arn("people"), erTableA, "r1") {
		t.Fatalf("group %s", group)
	}
	// The records joined the workflow's record store: GenerateMatchId and
	// GetMatchId see them.
	matchID, rule, ids := erMatched(t, h.match("people", erTableA, "r9", map[string]any{"phone": "555 0100"}))
	if matchID != group || rule != "by-phone" || !slices.Equal(ids, []string{"r1", "r2", "r3", "r9"}) {
		t.Fatalf("generated %s %s %v", matchID, rule, ids)
	}
	got := h.matchID(map[string]any{"email": " A@EXAMPLE.com"}, true)
	expect(t, got, 200, "")
	if got.body["matchId"] != group || got.body["matchRule"] != "by-email" {
		t.Fatalf("GetMatchId %v", got.body)
	}
	// A second run reads the table again: the same records keep their groups.
	second, job2 := h.start("people")
	if job2["status"] != "SUCCEEDED" || second == id {
		t.Fatalf("second job %v", job2)
	}
	again := erRows(t, h.s3.outputs()["results/out/"+second+"/success/part-00000.csv"])
	if len(again) != 5 || again[1][4] != group || again[4][4] != rows[4][4] {
		t.Fatalf("second run %v", again)
	}
	if n := h.count("aws_er_records"); n != 5 {
		t.Fatalf("records %d", n)
	}
	// An output path without a prefix writes under the job ID.
	expect(t, h.schema("customers"), 400, "ConflictException")
	plain := erWorkflowInput("plain", erTableA)
	plain["outputSourceConfig"] = []any{map[string]any{"outputS3Path": "s3://results", "output": []any{map[string]any{"name": "name"}}}}
	expect(t, h.rest("POST", "/matchingworkflows", plain), 200, "")
	third, _ := h.start("plain")
	if rows := erRows(t, h.s3.outputs()["results/"+third+"/success/part-00000.csv"]); len(rows) != 5 || rows[2][0] != "Annie" {
		t.Fatalf("plain output %v", rows)
	}
}

func (h erTest) arn(workflow string) string {
	return "arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/" + workflow
}

func TestEntityResolutionMatchingJobSkipsRowsWithoutAValidUniqueID(t *testing.T) {
	h := newERJobs(t)
	long := strings.Repeat("x", 39)
	h.s3.objects["data/customers/part-1.csv"] = []byte("id,email,phone,name\nr1,a@example.com,,\n,b@example.com,,\n" + long + ",c@example.com,,\nr 2,d@example.com,,\nr1,e@example.com,,\n" + long[:38] + ",a@example.com,,\n")
	h.people(false)
	_, job := h.start("people")
	metrics := job["metrics"].(map[string]any)
	if metrics["inputRecords"] != json.Number("6") || metrics["totalRecordsProcessed"] != json.Number("2") || metrics["recordsNotProcessed"] != json.Number("4") || metrics["matchIDs"] != json.Number("1") {
		t.Fatalf("metrics %v", metrics)
	}
	var attrs string
	if err := h.db.QueryRow("SELECT attrs FROM aws_er_records WHERE unique_id='r1'").Scan(&attrs); err != nil || !strings.Contains(attrs, "a@example.com") {
		t.Fatalf("the first row of a repeated unique ID is kept: %s %v", attrs, err)
	}
}

func TestEntityResolutionFailedJobsChangeNothing(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(h erJobTest)
		message string
	}{
		{"denied read", func(h erJobTest) { h.s3.deny["read data/customers/part-1.csv"] = true }, "Access denied reading"},
		{"denied list", func(h erJobTest) { h.s3.deny["list data"] = true }, "Access denied listing"},
		{"denied write", func(h erJobTest) { h.s3.deny["write results"] = true }, "Access denied writing"},
		{"not CSV", func(h erJobTest) { h.s3.objects["data/customers/part-1.csv"] = []byte("id,email\nr1\n") }, "is not CSV"},
		{"bad text", func(h erJobTest) {
			h.s3.objects["data/customers/part-1.csv"] = []byte("id,email,phone,name\nr1,\x00,,\n")
		}, "not valid text"},
		{"ambiguous location", func(h erJobTest) { h.s3.objects["data/customers"] = []byte(erCustomers) }, "both an object and a folder"},
		{"too many objects", func(h erJobTest) {
			for i := range erJobObjects + 1 {
				h.s3.objects[fmt.Sprintf("data/customers/x%03d.csv", i)] = []byte("")
			}
		}, "more than 100 objects"},
		{"record cap", func(h erJobTest) {
			var b strings.Builder
			b.WriteString("id,email,phone,name\n")
			for i := range erMaxRecords + 1 {
				fmt.Fprintf(&b, "r%d,,,\n", i)
			}
			h.s3.objects["data/customers/part-1.csv"] = []byte(b.String())
		}, "more than 1000 records"},
		{"no hook", func(h erJobTest) { h.engine.cfg.EntityResolutionObject = nil }, "no local S3 store"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newERJobs(t)
			h.people(false)
			expect(t, h.match("people", erTableA, "g1", map[string]any{"email": "a@example.com"}), 200, "")
			c.prepare(h)
			before := h.dump()
			objects := len(h.s3.objects)
			_, job := h.start("people")
			details, _ := job["errorDetails"].(map[string]any)
			if job["status"] != "FAILED" || !strings.Contains(str(details["errorMessage"]), c.message) {
				t.Fatalf("job %v", job)
			}
			if metrics := job["metrics"].(map[string]any); metrics["totalRecordsProcessed"] != json.Number("0") {
				t.Fatalf("metrics %v", metrics)
			}
			if after := h.dump(); after != before {
				t.Fatalf("a failed job changed records:\n%s\n%s", before, after)
			}
			if len(h.s3.objects) != objects {
				t.Fatal("a failed job left an object")
			}
		})
	}
}

// dump renders the records of every workflow.
func (h erTest) dump() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT workflow, source, unique_id, seq, attrs, match_id, match_rule FROM aws_er_records ORDER BY workflow, seq")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var a, b2, c, e, f, g string
		var d int64
		if err := rows.Scan(&a, &b2, &c, &d, &e, &f, &g); err != nil {
			h.t.Fatal(err)
		}
		fmt.Fprintln(&b, a, b2, c, d, e, f, g)
	}
	return b.String()
}

func TestEntityResolutionMatchingJobRefusesTablesItCannotRead(t *testing.T) {
	cases := []struct {
		name    string
		table   func(h erJobTest)
		message string
	}{
		{"missing table", func(h erJobTest) {}, "does not exist"},
		{"Parquet", func(h erJobTest) {
			h.table("shop", "orders", "s3://data/orders/", nil, map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.ql.io.parquet.serde.ParquetHiveSerDe"}, "id", "email", "phone", "name")
		}, "reads CSV tables"},
		{"two header lines", func(h erJobTest) {
			h.table("shop", "orders", "s3://data/orders/", map[string]any{"skip.header.line.count": "2"}, nil, "id", "email", "phone", "name")
		}, "header lines"},
		{"long separator", func(h erJobTest) {
			h.table("shop", "orders", "s3://data/orders/", nil, map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.serde2.OpenCSVSerde", "Parameters": map[string]any{"separatorChar": ";;"}}, "id", "email", "phone", "name")
		}, "separator"},
		{"quote separator", func(h erJobTest) {
			h.table("shop", "orders", "s3://data/orders/", nil, map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.serde2.OpenCSVSerde", "Parameters": map[string]any{"separatorChar": "\""}}, "id", "email", "phone", "name")
		}, "separator"},
		{"line break separator", func(h erJobTest) {
			h.table("shop", "orders", "s3://data/orders/", nil, map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe", "Parameters": map[string]any{"field.delim": "\n"}}, "id", "email", "phone", "name")
		}, "separator"},
		{"missing column", func(h erJobTest) {
			h.table("shop", "orders", "s3://data/orders/", nil, nil, "id", "email", "phone")
		}, "is not a column"},
		{"no location", func(h erJobTest) {
			h.table("shop", "orders", "/local/orders", nil, nil, "id", "email", "phone", "name")
		}, "no s3:// location"},
		{"partitioned", func(h erJobTest) {
			expect(h.t, h.json1("glue", "CreateDatabase", map[string]any{"DatabaseInput": map[string]any{"Name": "shop"}}), 200, "")
			expect(h.t, h.json1("glue", "CreateTable", map[string]any{"DatabaseName": "shop", "TableInput": map[string]any{"Name": "orders",
				"PartitionKeys": []any{map[string]any{"Name": "day", "Type": "string"}},
				"StorageDescriptor": map[string]any{"Location": "s3://data/orders/", "Columns": []any{map[string]any{"Name": "id", "Type": "string"}},
					"SerdeInfo": map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe"}}}}), 200, "")
		}, "partitioned"},
		{"no columns", func(h erJobTest) {
			h.table("shop", "orders", "s3://data/orders/", nil, nil)
		}, "no columns"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newERJobs(t)
			c.table(h)
			h.s3.objects["data/orders/1.csv"] = []byte("r1,a@example.com,1,Ann\n")
			expect(t, h.schema("customers"), 200, "")
			expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("people", erTableB)), 200, "")
			_, job := h.start("people")
			details, _ := job["errorDetails"].(map[string]any)
			if job["status"] != "FAILED" || !strings.Contains(str(details["errorMessage"]), c.message) {
				t.Fatalf("job %v", job)
			}
		})
	}
	// A schema mapping without one UNIQUE_ID field, a hashed output attribute
	// and a missing schema mapping fail the job as well.
	h := newERJobs(t)
	expect(t, h.rest("POST", "/schemas", map[string]any{"schemaName": "customers", "mappedInputFields": []any{
		map[string]any{"fieldName": "email", "type": "EMAIL_ADDRESS", "matchKey": "email"}, map[string]any{"fieldName": "phone", "type": "PHONE_NUMBER", "matchKey": "phone"}}}), 200, "")
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("people", erTableA)), 200, "")
	if _, job := h.start("people"); job["status"] != "FAILED" || !strings.Contains(fmt.Sprint(job["errorDetails"]), "no UNIQUE_ID") {
		t.Fatalf("job %v", job)
	}
	h = newERJobs(t)
	expect(t, h.rest("POST", "/schemas", map[string]any{"schemaName": "customers", "mappedInputFields": erFields(map[string]any{"fieldName": "name2", "type": "UNIQUE_ID"})}), 200, "")
	h.table("crm", "wide", "s3://data/customers/", nil, nil, "id", "email", "phone", "name", "name2")
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("people", "arn:aws:glue:us-east-1:000000000000:table/crm/wide")), 200, "")
	if _, job := h.start("people"); job["status"] != "FAILED" || !strings.Contains(fmt.Sprint(job["errorDetails"]), "more than one UNIQUE_ID") {
		t.Fatalf("job %v", job)
	}
	h = newERJobs(t)
	expect(t, h.schema("customers"), 200, "")
	hashed := erWorkflowInput("people", erTableA)
	hashed["outputSourceConfig"] = []any{map[string]any{"outputS3Path": "s3://results/out", "output": []any{map[string]any{"name": "email", "hashed": true}}}}
	expect(t, h.rest("POST", "/matchingworkflows", hashed), 200, "")
	if _, job := h.start("people"); job["status"] != "FAILED" || !strings.Contains(fmt.Sprint(job["errorDetails"]), "hashed") {
		t.Fatalf("job %v", job)
	}
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.outputSourceConfig[0].outputS3Path','results') WHERE kind='matchingWorkflow'`); err != nil {
		t.Fatal(err)
	}
	if _, job := h.start("people"); job["status"] != "FAILED" || !strings.Contains(fmt.Sprint(job["errorDetails"]), "not an s3:// path") {
		t.Fatalf("job %v", job)
	}
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.inputSourceConfig[0].schemaName','gone') WHERE kind='matchingWorkflow'`); err != nil {
		t.Fatal(err)
	}
	if _, job := h.start("people"); job["status"] != "FAILED" || !strings.Contains(fmt.Sprint(job["errorDetails"]), "gone does not exist") {
		t.Fatalf("job %v", job)
	}
}

func TestEntityResolutionMatchingJobsListNewestFirstAndKeepTheNewest(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	var ids []string
	for range 3 {
		h.now = h.now.Add(time.Second)
		id, _ := h.start("people")
		ids = append(ids, id)
	}
	page := h.rest("GET", "/matchingworkflows/people/jobs?maxResults=2", nil)
	expect(t, page, 200, "")
	jobs := page.body["jobs"].([]any)
	if len(jobs) != 2 || jobs[0].(map[string]any)["jobId"] != ids[2] || jobs[1].(map[string]any)["jobId"] != ids[1] || page.body["nextToken"] == nil {
		t.Fatalf("first page %v", page.body)
	}
	if summary := jobs[0].(map[string]any); len(summary) != 4 || summary["status"] != "SUCCEEDED" || summary["startTime"] != json.Number("1793966403.123") {
		t.Fatalf("summary %v", summary)
	}
	next := h.rest("GET", "/matchingworkflows/people/jobs?maxResults=2&nextToken="+str(page.body["nextToken"]), nil)
	expect(t, next, 200, "")
	if jobs := next.body["jobs"].([]any); len(jobs) != 1 || jobs[0].(map[string]any)["jobId"] != ids[0] || next.body["nextToken"] != nil {
		t.Fatalf("second page %v", next.body)
	}
	if all := h.rest("GET", "/matchingworkflows/people/jobs", nil); len(all.body["jobs"].([]any)) != 3 {
		t.Fatalf("default page %v", all.body)
	}
	// A token is bound to its workflow and Region.
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("other", erTableA)), 200, "")
	expect(t, h.rest("GET", "/matchingworkflows/other/jobs?nextToken="+str(page.body["nextToken"]), nil), 400, "ValidationException")
	expect(t, h.rest("GET", "/matchingworkflows/people/jobs?maxResults=26", nil), 400, "ValidationException")
	// Only the newest jobs are kept.
	for range erJobsKept {
		h.start("people")
	}
	var kept int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_er_jobs").Scan(&kept); err != nil || kept != erJobsKept {
		t.Fatalf("kept %d %v", kept, err)
	}
	expect(t, h.rest("GET", "/matchingworkflows/people/jobs/"+ids[0], nil), 404, "ResourceNotFoundException")
	// Deleting the workflow removes its jobs and records.
	expect(t, h.rest("DELETE", "/matchingworkflows/people", nil), 200, "")
	if h.count("aws_er_jobs") != 0 || h.count("aws_er_records") != 0 {
		t.Fatal("a deleted workflow left jobs or records")
	}
	expect(t, h.rest("GET", "/matchingworkflows/people/jobs", nil), 404, "ResourceNotFoundException")
}

func TestEntityResolutionJobLookupsAreScopedToTheWorkflowAndRegion(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	id, _ := h.start("people")
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("other", erTableA)), 200, "")
	expect(t, h.rest("GET", "/matchingworkflows/other/jobs/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("GET", "/matchingworkflows/missing/jobs/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("GET", "/matchingworkflows/people/jobs/0123456789abcdef0123456789abcdef", nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("GET", "/matchingworkflows/people/jobs/NOT-HEX", nil), 400, "ValidationException")
	expect(t, h.rest("POST", "/matchingworkflows/missing/jobs", nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("POST", "/matchingworkflows/missing/matches", map[string]any{"record": map[string]any{"email": "a"}}), 404, "ResourceNotFoundException")
	expect(t, h.batchDelete("us-east-1", "missing", "", "r1"), 404, "ResourceNotFoundException")
	// The peer Region has no such workflow, job or record.
	for _, r := range []reply{
		h.call("ap-northeast-1", "GET", "/matchingworkflows/people/jobs/"+id, nil),
		h.call("ap-northeast-1", "GET", "/matchingworkflows/people/jobs", nil),
		h.call("ap-northeast-1", "POST", "/matchingworkflows/people/jobs", nil),
		h.call("ap-northeast-1", "POST", "/matchingworkflows/people/matches", map[string]any{"record": map[string]any{"email": "a@example.com"}}),
		h.batchDelete("ap-northeast-1", "people", "", "r1"),
	} {
		expect(t, r, 404, "ResourceNotFoundException")
	}
	if h.count("aws_er_records") != 4 || h.count("aws_er_jobs") != 1 {
		t.Fatal("a peer Region request changed state")
	}
	// An indexing workflow generates no IDs, so it runs no job.
	expect(t, h.rest("POST", "/matchingworkflows", func() map[string]any {
		in := erWorkflowInput("index", erTableA)
		in["resolutionTechniques"].(map[string]any)["ruleBasedProperties"].(map[string]any)["matchPurpose"] = "INDEXING"
		return in
	}()), 200, "")
	expect(t, h.rest("POST", "/matchingworkflows/index/jobs", nil), 400, "ValidationException")
	if h.count("aws_er_jobs") != 1 {
		t.Fatal("a refused job was stored")
	}
}

func TestEntityResolutionGetMatchIDLooksUpWithoutStoring(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	expect(t, h.match("people", erTableA, "a1", map[string]any{"email": "a@example.com"}), 200, "")
	expect(t, h.match("people", erTableA, "b1", map[string]any{"phone": "555"}), 200, "")
	before := h.dump()
	none := h.matchID(map[string]any{"email": "nobody@example.com"}, false)
	expect(t, none, 200, "")
	if len(none.body) != 0 {
		t.Fatalf("no match %v", none.body)
	}
	// Exact comparison without normalization; normalized with it.
	if r := h.matchID(map[string]any{"email": " A@example.com"}, false); len(r.body) != 0 {
		t.Fatalf("unnormalized %v", r.body)
	}
	if r := h.matchID(map[string]any{"email": " A@example.com"}, true); r.body["matchId"] != erMatchID(h.arn("people"), erTableA, "a1") || r.body["matchRule"] != "by-email" {
		t.Fatalf("normalized %v", r.body)
	}
	// A record that would bridge two groups gets the group of the earliest record.
	bridge := h.matchID(map[string]any{"email": "a@example.com", "phone": "555"}, false)
	if bridge.body["matchId"] != erMatchID(h.arn("people"), erTableA, "a1") || bridge.body["matchRule"] != "by-email" {
		t.Fatalf("bridge %v", bridge.body)
	}
	byPhone := h.matchID(map[string]any{"phone": "555"}, false)
	if byPhone.body["matchId"] != erMatchID(h.arn("people"), erTableA, "b1") || byPhone.body["matchRule"] != "by-phone" {
		t.Fatalf("by phone %v", byPhone.body)
	}
	expect(t, h.matchID(map[string]any{"unknown": "x"}, false), 400, "ValidationException")
	expect(t, h.rest("POST", "/matchingworkflows/people/matches", map[string]any{}), 400, "ValidationException")
	if h.dump() != before {
		t.Fatal("GetMatchId changed records")
	}
	// Two input schemas naming one key with different fields: equal values are
	// fine, different values are ambiguous.
	expect(t, h.rest("POST", "/schemas", map[string]any{"schemaName": "orders", "mappedInputFields": []any{
		map[string]any{"fieldName": "oid", "type": "UNIQUE_ID"}, map[string]any{"fieldName": "mail", "type": "EMAIL_ADDRESS", "matchKey": "email"}}}), 200, "")
	two := erWorkflowInput("two", erTableA)
	two["inputSourceConfig"] = append(two["inputSourceConfig"].([]any), map[string]any{"inputSourceARN": erTableB, "schemaName": "orders"})
	expect(t, h.rest("POST", "/matchingworkflows", two), 200, "")
	expect(t, h.match("two", erTableB, "o1", map[string]any{"mail": "m@example.com"}), 200, "")
	same := h.rest("POST", "/matchingworkflows/two/matches", map[string]any{"record": map[string]any{"email": "m@example.com", "mail": "m@example.com"}})
	if same.body["matchId"] != erMatchID(h.arn("two"), erTableB, "o1") {
		t.Fatalf("same values %v", same.body)
	}
	expect(t, h.rest("POST", "/matchingworkflows/two/matches", map[string]any{"record": map[string]any{"email": "m@example.com", "mail": "x@example.com"}}), 400, "ValidationException")
}

func TestEntityResolutionBatchDeleteUniqueIDRegroupsTheRest(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	// r1 founds the group; r2 joins by email, r3 joins r2 by phone.
	expect(t, h.match("people", erTableA, "r1", map[string]any{"email": "a@example.com"}), 200, "")
	expect(t, h.match("people", erTableA, "r2", map[string]any{"email": "a@example.com", "phone": "1"}), 200, "")
	expect(t, h.match("people", erTableA, "r3", map[string]any{"phone": "1"}), 200, "")
	expect(t, h.match("people", erTableA, "r4", map[string]any{"email": "a@example.com"}), 200, "")
	group := erMatchID(h.arn("people"), erTableA, "r1")
	r := h.batchDelete("us-east-1", "people", "", "r2", "nope", "r2")
	expect(t, r, 200, "")
	if r.body["status"] != "COMPLETED" || fmt.Sprint(r.body["deleted"]) != "[map[uniqueId:r2]]" ||
		fmt.Sprint(r.body["errors"]) != "[map[errorType:VALIDATION_ERROR uniqueId:nope]]" || fmt.Sprint(r.body["disconnectedUniqueIds"]) != "[r3]" {
		t.Fatalf("delete %v", r.body)
	}
	_, _, ids := erMatched(t, h.match("people", erTableA, "r1", map[string]any{}))
	if !slices.Equal(ids, []string{"r1", "r4"}) {
		t.Fatalf("r1's group %v", ids)
	}
	matchID, rule, ids := erMatched(t, h.match("people", erTableA, "r3", map[string]any{}))
	if matchID != erMatchID(h.arn("people"), erTableA, "r3") || rule != "" || !slices.Equal(ids, []string{"r3"}) {
		t.Fatalf("r3 %s %s %v", matchID, rule, ids)
	}
	// Deleting the founder keeps the group's ID for the rest of the group.
	r = h.batchDelete("us-east-1", "people", erTableA, "r1")
	if fmt.Sprint(r.body["disconnectedUniqueIds"]) != "[]" {
		t.Fatalf("founder delete %v", r.body)
	}
	if matchID, rule, _ := erMatched(t, h.match("people", erTableA, "r4", map[string]any{})); matchID != group || rule != "" {
		t.Fatalf("r4 %s %q", matchID, rule)
	}
	// An input source restricts the deletion; a source of no input fails.
	before := h.dump()
	expect(t, h.batchDelete("us-east-1", "people", erTableB, "r4"), 400, "ValidationException")
	expect(t, h.batchDelete("us-east-1", "people", "not-an-arn", "r4"), 400, "ValidationException")
	expect(t, h.batchDelete("us-east-1", "people", ""), 400, "ValidationException")
	expect(t, h.batchDelete("us-east-1", "people", "", "r\x01"), 400, "ValidationException")
	expect(t, h.batchDelete("us-east-1", "people", "", strings.Repeat("x", 781)), 400, "ValidationException")
	if h.dump() != before {
		t.Fatal("a refused delete changed records")
	}
	expect(t, h.rest("POST", "/schemas", map[string]any{"schemaName": "orders", "mappedInputFields": erFields()}), 200, "")
	two := erWorkflowInput("two", erTableA)
	two["inputSourceConfig"] = append(two["inputSourceConfig"].([]any), map[string]any{"inputSourceARN": erTableB, "schemaName": "orders"})
	expect(t, h.rest("POST", "/matchingworkflows", two), 200, "")
	expect(t, h.match("two", erTableA, "x", map[string]any{"email": "e"}), 200, "")
	expect(t, h.match("two", erTableB, "x", map[string]any{"email": "f"}), 200, "")
	if r := h.batchDelete("us-east-1", "two", erTableB, "x"); fmt.Sprint(r.body["deleted"]) != "[map[uniqueId:x]]" {
		t.Fatalf("scoped delete %v", r.body)
	}
	var left string
	if err := h.db.QueryRow("SELECT source FROM aws_er_records WHERE workflow=?", h.arn("two")).Scan(&left); err != nil || left != erTableA {
		t.Fatalf("the other source's record: %s %v", left, err)
	}
	if r := h.batchDelete("us-east-1", "two", "", "x"); fmt.Sprint(r.body["deleted"]) != "[map[uniqueId:x]]" || h.count("aws_er_records") != 2 {
		t.Fatalf("unscoped delete %v", r.body)
	}
}

func TestEntityResolutionRequiresPassRole(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	h.policy.deny["iam:PassRole "+erRole] = true
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("another", erTableA)), 403, "AccessDeniedException")
	expect(t, h.rest("PUT", "/matchingworkflows/people", erWorkflowInput("people", erTableA)), 403, "AccessDeniedException")
	expect(t, h.rest("POST", "/matchingworkflows/people/jobs", nil), 403, "AccessDeniedException")
	if h.count("aws_er_jobs") != 0 {
		t.Fatal("denied job persisted")
	}
}

func TestEntityResolutionJobOperationsAuthorizeTheWorkflowFirst(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	id, _ := h.start("people")
	calls := map[string]func(workflow string) reply{
		"StartMatchingJob": func(w string) reply { return h.rest("POST", "/matchingworkflows/"+w+"/jobs", nil) },
		"GetMatchingJob":   func(w string) reply { return h.rest("GET", "/matchingworkflows/"+w+"/jobs/"+id, nil) },
		"ListMatchingJobs": func(w string) reply { return h.rest("GET", "/matchingworkflows/"+w+"/jobs", nil) },
		"GetMatchId": func(w string) reply {
			return h.rest("POST", "/matchingworkflows/"+w+"/matches", map[string]any{"record": map[string]any{"email": "a@example.com"}})
		},
		"BatchDeleteUniqueId": func(w string) reply { return h.batchDelete("us-east-1", w, "", "r1") },
	}
	for op, call := range calls {
		h.policy.calls = nil
		if r := call("people"); r.status != 200 {
			t.Fatalf("%s allowed: %d %s", op, r.status, r.raw)
		}
		if !slices.Contains(h.policy.calls, "simulator-admin entityresolution:"+op+" "+h.arn("people")) {
			t.Fatalf("%s authorized %v", op, h.policy.calls)
		}
		before, jobs := h.dump(), h.count("aws_er_jobs")
		for _, deny := range []string{"entityresolution:" + op, "entityresolution:" + op + " " + h.arn("people")} {
			h.policy.deny = map[string]bool{deny: true}
			workflows := []string{"people", "missing"}
			if strings.Contains(deny, " ") {
				workflows = workflows[:1]
			}
			for _, workflow := range workflows {
				if r := call(workflow); r.status != 403 || r.code() != "AccessDeniedException" {
					t.Fatalf("%s denied on %s: %d %s", op, workflow, r.status, r.raw)
				}
			}
		}
		h.policy.deny = map[string]bool{}
		if h.dump() != before || h.count("aws_er_jobs") != jobs {
			t.Fatalf("a denied %s changed state", op)
		}
	}
}

func TestEntityResolutionJobsReadRowsOfThePreviousRelease(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	// Records as GenerateMatchId of the previous release stored them.
	expect(t, h.match("people", erTableA, "r1", map[string]any{"email": "a@example.com"}), 200, "")
	expect(t, h.match("people", erTableA, "old", map[string]any{"email": "a@example.com"}), 200, "")
	// A database of the previous release has no job table; start-up creates it.
	if _, err := h.db.Exec("DROP TABLE aws_er_jobs"); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(h.db, h.engine.cfg, []*Service{entityResolution, glue})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	id, job := h.start("people")
	if job["status"] != "SUCCEEDED" {
		t.Fatalf("job %v", job)
	}
	rows := erRows(t, h.s3.outputs()["results/out/"+id+"/success/part-00000.csv"])
	group := erMatchID(h.arn("people"), erTableA, "r1")
	// The table's r1 takes the stored record's place and keeps its group.
	if len(rows) != 5 || rows[1][3] != "r1" || rows[1][4] != group || rows[2][4] == group {
		t.Fatalf("rows %v", rows)
	}
	if matchID, _, ids := erMatched(t, h.match("people", erTableA, "old", map[string]any{})); matchID != group || !slices.Equal(ids, []string{"r1", "old"}) {
		t.Fatalf("old record %s %v", matchID, ids)
	}
}

func TestEntityResolutionConcurrentJobsAndDeletesNeverFailInternally(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	var wg sync.WaitGroup
	statuses := make(chan int, 60)
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 4 {
			case 0:
				statuses <- h.rest("POST", "/matchingworkflows/people/jobs", nil).status
			case 1:
				statuses <- h.batchDelete("us-east-1", "people", "", "r1", "r2").status
			case 2:
				statuses <- h.matchID(map[string]any{"email": "a@example.com"}, false).status
			default:
				statuses <- h.rest("GET", "/matchingworkflows/people/jobs", nil).status
			}
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 200 {
			t.Fatalf("a concurrent request answered %d", s)
		}
	}
	var groups, founders int
	if err := h.db.QueryRow("SELECT count(DISTINCT match_id), count(*) FILTER (WHERE match_rule='') FROM aws_er_records").Scan(&groups, &founders); err != nil || groups != founders {
		t.Fatalf("%d groups, %d founders: %v", groups, founders, err)
	}
}

func TestEntityResolutionJobStorageFaultsLeaveNothingBehind(t *testing.T) {
	setup := func(op func(h erJobTest) reply) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := erJobTest{erTest{newHarnessOn(t, db)}, &erS3{objects: map[string][]byte{"data/customers/part-1.csv": []byte(erCustomers)}, deny: map[string]bool{}}}
			engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, EntityResolutionObject: h.s3.hook}, []*Service{entityResolution, glue})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			h.table("crm", "customers", "s3://data/customers/", map[string]any{"skip.header.line.count": "1"}, nil, "id", "email", "phone", "name")
			h.people(false)
			expect(t, h.match("people", erTableA, "g1", map[string]any{"email": "a@example.com"}), 200, "")
			return func(context.Context) error {
				if r := op(h); r.status != 200 {
					return fmt.Errorf("HTTP %d %s", r.status, r.raw)
				}
				return nil
			}
		}
	}
	sweepFaultsMode(t, faultAtomic, setup(func(h erJobTest) reply { return h.rest("POST", "/matchingworkflows/people/jobs", nil) }))
	sweepFaultsMode(t, faultAtomic, setup(func(h erJobTest) reply { return h.batchDelete("us-east-1", "people", "", "g1") }))
	sweepFaultsMode(t, faultReported, setup(func(h erJobTest) reply { return h.rest("GET", "/matchingworkflows/people/jobs", nil) }))
	sweepFaultsMode(t, faultReported, setup(func(h erJobTest) reply {
		return h.matchID(map[string]any{"email": "a@example.com"}, false)
	}))
}

func TestEntityResolutionDamagedJobRowsAreReported(t *testing.T) {
	h := newERJobs(t)
	h.people(false)
	id, _ := h.start("people")
	if _, err := h.db.Exec("UPDATE aws_er_jobs SET document='not json'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.rest("GET", "/matchingworkflows/people/jobs/"+id, nil), 500, "")
	expect(t, h.rest("GET", "/matchingworkflows/people/jobs", nil), 500, "")
	var raw string
	if err := h.db.QueryRow("SELECT document FROM aws_er_jobs").Scan(&raw); err != nil || raw != "not json" {
		t.Fatalf("damaged job changed: %q %v", raw, err)
	}
}

func TestEntityResolutionRegroupHelpers(t *testing.T) {
	sources := []erSource{{arn: erTableA, fields: erSchemaFields(map[string]any{"mappedInputFields": erFields()})}}
	rules := []map[string]any{{"ruleName": "both", "matchingKeys": []any{"email", "phone"}}}
	// Joined values cannot collide across a separator inside a value.
	records := []erRecord{
		{source: erTableA, id: "a", seq: 1, attrs: map[string]string{"email": "x|1:", "phone": "y"}},
		{source: erTableA, id: "b", seq: 2, attrs: map[string]string{"email": "x", "phone": "1:|y"}},
		{source: "arn:aws:glue:us-east-1:000000000000:table/gone/gone", id: "c", seq: 3, attrs: map[string]string{"email": "x|1:", "phone": "y"}},
	}
	out := erRegroup("wf", sources, rules, records)
	if out[0].matchID == out[1].matchID || out[2].matchID == out[0].matchID {
		t.Fatalf("regroup %v", out)
	}
	records[0].matchID = erMatchID("wf", erTableA, "b")
	out = erRegroup("wf", sources, rules, records)
	if out[0].matchID != records[0].matchID || out[0].matchID == out[1].matchID {
		t.Fatal("reused a surviving group ID")
	}
	if _, _, ok := erS3Path("results"); ok {
		t.Fatal("a path without s3:// was accepted")
	}
	if _, _, ok := erS3Path("s3:///key"); ok {
		t.Fatal("a path without a bucket was accepted")
	}
	if _, err := erJobDocument("null"); err == nil {
		t.Fatal("a null job document was accepted")
	}
}

// The table's separator and header setting decide how its objects are read.
func TestEntityResolutionMatchingJobFollowsTheTableFormat(t *testing.T) {
	h := newERJobs(t)
	h.s3.objects["data/semi/1.csv"] = []byte("s1;a@example.com;;\ns2;a@example.com;;\n")
	h.table("shop", "orders", "s3://data/semi/", nil, map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.serde2.OpenCSVSerde", "Parameters": map[string]any{"separatorChar": ";"}}, "ID", "Email", "Phone", "Name")
	expect(t, h.schema("customers"), 200, "")
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("people", erTableB)), 200, "")
	id, job := h.start("people")
	if job["status"] != "SUCCEEDED" || job["metrics"].(map[string]any)["inputRecords"] != json.Number("2") {
		t.Fatalf("job %v", job)
	}
	rows := erRows(t, h.s3.outputs()["results/out/"+id+"/success/part-00000.csv"])
	if len(rows) != 3 || rows[1][0] != "a@example.com" || rows[2][2] != "s2" || rows[2][3] != rows[1][3] || rows[2][4] != "by-email" {
		t.Fatalf("rows %v", rows)
	}
}
