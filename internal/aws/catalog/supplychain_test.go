package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// scnLake is one instance and, unless a test needs it, no Amazon S3.
type scnLake struct {
	*harness
	id, arn string
}

func newSCNLake(t *testing.T) *scnLake {
	t.Helper()
	h := newHarness(t, supplyChain)
	r := h.rest(scnModel, "POST", "/api/instance", map[string]any{"instanceName": "plant"})
	expect(t, r, 200, "")
	instance := r.body["instance"].(map[string]any)
	if instance["state"] != "Initializing" {
		t.Fatal(r.raw)
	}
	id := instance["instanceId"].(string)
	return &scnLake{h, id, "arn:aws:scn:us-east-1:000000000000:instance/" + id}
}

// path turns lake/…, flow/… and event/… into the paths of the official model.
func (l *scnLake) call(method, path string, input any) reply {
	l.t.Helper()
	kind, rest, _ := strings.Cut(path, "/")
	base := map[string]string{
		"instance": "/api/instance/" + l.id,
		"lake":     "/api/datalake/instance/" + l.id + "/namespaces",
		"flow":     "/api/data-integration/instance/" + l.id + "/data-integration-flows",
		"run":      "/api-data/data-integration/instance/" + l.id + "/data-integration-flows",
		"event":    "/api-data/data-integration/instance/" + l.id + "/data-integration-events",
		"bom":      "/api/configuration/instances/" + l.id + "/bill-of-materials-import-jobs",
	}[kind]
	if rest != "" {
		base += "/" + rest
	}
	return l.rest(scnModel, method, base, input)
}

func (l *scnLake) ok(method, path string, input any) map[string]any {
	l.t.Helper()
	r := l.call(method, path, input)
	expect(l.t, r, 200, "")
	return r.body
}

// turn runs the flows as the next second would.
func (l *scnLake) turn() {
	l.t.Helper()
	l.engine.LoadSupplyChain(l.t.Context())
}

func scnTestSchema(keys []string, fields ...string) map[string]any {
	schema := map[string]any{"name": "Custom"}
	var list, primary []any
	for _, field := range fields {
		text, required := strings.CutSuffix(field, "!")
		name, kind, _ := strings.Cut(text, ":")
		list = append(list, map[string]any{"name": name, "type": kind, "isRequired": required})
	}
	for _, key := range keys {
		primary = append(primary, map[string]any{"name": key})
	}
	if schema["fields"] = list; primary != nil {
		schema["primaryKeys"] = primary
	}
	return schema
}

// dataset creates a dataset and returns its ARN.
func (l *scnLake) dataset(path string, input map[string]any) string {
	l.t.Helper()
	namespace, name, _ := strings.Cut(path, "/")
	return lookupPath(l.ok("PUT", "lake/"+namespace+"/datasets/"+name, input), "dataset.arn").(string)
}

// send sends a scn.data.dataset event and returns the status and message of its load.
func (l *scnLake) send(dataset, operation, data string) (string, string) {
	l.t.Helper()
	id := l.ok("POST", "event", map[string]any{"eventType": scnDatasetEvent, "eventGroupId": "g", "data": data,
		"datasetTarget": map[string]any{"datasetIdentifier": dataset, "operationType": operation}})["eventId"].(string)
	load := lookupPath(l.ok("GET", "event/"+id, nil), "event.datasetTargetDetails.datasetLoadExecution").(map[string]any)
	return dataText(load["status"]), dataText(load["message"])
}

// records returns the stored records of a dataset in order, without connection_id.
func (l *scnLake) records(dataset string) string {
	l.t.Helper()
	rows, err := l.db.Query("SELECT record FROM aws_scn_records WHERE dataset=? ORDER BY seq", dataset)
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			l.t.Fatal(err)
		}
		out = append(out, strings.Replace(text, `"connection_id":"simulator",`, "", 1))
	}
	return strings.Join(out, " ")
}

func (l *scnLake) count(table string) (n int) {
	l.t.Helper()
	if err := l.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

func TestSupplyChainLakeKeepsPredefinedNamespacesAndDeletesWhole(t *testing.T) {
	l := newSCNLake(t)
	if state := lookupPath(l.ok("GET", "instance", nil), "instance.state"); state != "Active" {
		t.Fatal(state)
	}
	// A name in the form of an ID answers no request that means an ID.
	const alias = "00000000-0000-4000-8000-000000000001"
	other := lookupPath(l.rest(scnModel, "POST", "/api/instance", map[string]any{"instanceName": alias}).body, "instance.instanceId").(string)
	expect(t, l.rest(scnModel, "GET", "/api/instance/"+alias, nil), 404, "ResourceNotFoundException")
	expect(t, l.rest(scnModel, "GET", "/api/datalake/instance/"+alias+"/namespaces", nil), 404, "ResourceNotFoundException")
	expect(t, l.rest(scnModel, "DELETE", "/api/instance/"+other, nil), 200, "")
	l.ok("GET", "lake/asc", nil)
	for _, name := range []string{"asc", "default"} {
		expect(t, l.call("DELETE", "lake/"+name, nil), 400, "ValidationException")
		expect(t, l.call("PATCH", "lake/"+name, map[string]any{"description": "x"}), 400, "ValidationException")
	}
	expect(t, l.call("PUT", "lake/aws_data", map[string]any{}), 400, "ValidationException")
	l.ok("PUT", "lake/plant", map[string]any{"tags": map[string]any{"team": "a"}})
	expect(t, l.call("PUT", "lake/plant", map[string]any{}), 409, "ConflictException")
	if listed := l.ok("GET", "lake", nil)["namespaces"].([]any); len(listed) != 1 || listed[0].(map[string]any)["name"] != "plant" {
		t.Fatal(listed)
	}

	// A dataset of asc has the official schema, one elsewhere needs its own.
	asc := l.ok("PUT", "lake/asc/datasets/product", map[string]any{})["dataset"].(map[string]any)
	if keys := scnList(lookupPath(asc, "schema.primaryKeys")); len(keys) != 1 || keys[0]["name"] != "id" || asc["instanceId"] != l.id {
		t.Fatal(asc)
	}
	custom := scnTestSchema([]string{"id"}, "id:STRING!", "at:TIMESTAMP")
	for path, input := range map[string]map[string]any{
		"asc/datasets/no_entity":   {},
		"asc/datasets/site":        {"schema": custom},
		"default/datasets/none":    {},
		"default/datasets/twice":   {"schema": scnTestSchema(nil, "id:STRING!", "id:INT")},
		"default/datasets/no_key":  {"schema": scnTestSchema([]string{"other"}, "id:STRING!")},
		"default/datasets/no_part": {"schema": custom, "partitionSpec": map[string]any{"fields": []any{map[string]any{"name": "id", "transform": map[string]any{"type": "DAY"}}}}},
		"default/datasets/same_part": {"schema": custom, "partitionSpec": map[string]any{"fields": []any{
			map[string]any{"name": "id", "transform": map[string]any{"type": "IDENTITY"}}, map[string]any{"name": "id", "transform": map[string]any{"type": "IDENTITY"}}}}},
	} {
		expect(t, l.call("PUT", "lake/"+path, input), 400, "ValidationException")
	}
	dataset := l.dataset("plant/parts", map[string]any{"schema": custom})
	if dataset != l.arn+"/namespaces/plant/datasets/parts" {
		t.Fatal(dataset)
	}
	if status, message := l.send(dataset, "APPEND", `{"id":"a"}`); status != "SUCCEEDED" {
		t.Fatal(message)
	}

	// Every request is authorized on the ARN of the reference, whether or not
	// the resource exists.
	l.policy.deny["scn:GetDataLakeDataset "+l.arn+"/namespaces/plant/datasets/missing"] = true
	expect(t, l.call("GET", "lake/plant/datasets/missing", nil), 403, "AccessDeniedException")
	expect(t, l.call("GET", "lake/plant/datasets/other", nil), 404, "ResourceNotFoundException")

	l.ok("PATCH", "lake/plant/datasets/parts", map[string]any{"description": "changed"})
	if got := l.records(dataset); got != `{"id":"a"}` {
		t.Fatal(got)
	}
	// The records go with the namespace, everything with the instance.
	l.ok("DELETE", "lake/plant", nil)
	if n := l.count("aws_scn_records"); n != 0 {
		t.Fatal(n)
	}
	if status, _ := l.send(lookupPath(asc, "arn").(string), "UPSERT", `{"id":"p","description":"Part"}`); status != "SUCCEEDED" {
		t.Fatal(status)
	}
	if state := lookupPath(l.ok("DELETE", "instance", nil), "instance.state"); state != "Deleting" {
		t.Fatal(state)
	}
	expect(t, l.call("GET", "instance", nil), 404, "ResourceNotFoundException")
	if n := l.count("aws_catalog_resources") + l.count("aws_scn_records"); n != 0 {
		t.Fatal(n)
	}
}

func TestSupplyChainEventsStoreAllRecordsOrNone(t *testing.T) {
	l := newSCNLake(t)
	stock := l.dataset("default/stock", map[string]any{
		"schema":        scnTestSchema([]string{"id"}, "id:INT!", "site:STRING!", "qty:DOUBLE", "at:TIMESTAMP"),
		"partitionSpec": map[string]any{"fields": []any{map[string]any{"name": "site", "transform": map[string]any{"type": "IDENTITY"}}}}})
	steps := []struct{ operation, data, status, want string }{
		{"APPEND", `[{"id":1,"site":"a","qty":"2.50"},{"id":"1","site":"a"}]`, "SUCCEEDED", `{"id":1,"qty":2.5,"site":"a"} {"id":1,"site":"a"}`},
		// The same key in the same partition is one record, in another partition another.
		{"UPSERT", `[{"id":"01","site":"a","qty":1},{"id":1,"site":"a","qty":3},{"id":1,"site":"b","at":"2026-11-06T09:00:00+09:00"}]`, "SUCCEEDED",
			`{"id":1,"qty":3,"site":"a"} {"at":"2026-11-06T00:00:00.000Z","id":1,"site":"b"}`},
		// One wrong record keeps the good ones out.
		{"UPSERT", `[{"id":9,"site":"a"},{"id":1.5,"site":"a"}]`, "FAILED", ""},
		{"UPSERT", `[{"id":9,"site":"a"},{"id":8}]`, "FAILED", ""},
		{"APPEND", `[{"id":9,"site":"a"},{"id":8,"site":"a","color":"red"}]`, "FAILED", ""},
		{"APPEND", `{"id":9,"site":"a"} {"id":10,"site":"a"}`, "FAILED", ""},
		{"DELETE", `{"id":1,"site":"a"}`, "SUCCEEDED", `{"at":"2026-11-06T00:00:00.000Z","id":1,"site":"b"}`},
	}
	want := ""
	for _, step := range steps {
		if step.want != "" {
			want = step.want
		}
		status, message := l.send(stock, step.operation, step.data)
		if got := l.records(stock); status != step.status || got != want || status == "FAILED" && message == "" {
			t.Fatalf("%s %s: %s %q\n%s\n%s", step.operation, step.data, status, message, got, want)
		}
	}

	// Only what stays counts against the room for all records.
	inject(t, l.db, fmt.Sprintf("INSERT INTO aws_scn_records(dataset,key,source,size,record) VALUES('%s','filler','s',%d-(SELECT sum(size) FROM aws_scn_records)-150,'{}')", stock, scnTotalBytes))
	if status, message := l.send(stock, "UPSERT", "["+strings.Repeat(`{"id":7,"site":"a"},`, 9)+`{"id":7,"site":"a"}]`); status != "SUCCEEDED" {
		t.Fatal(message)
	}
	inject(t, l.db, "DELETE FROM aws_scn_records WHERE key='filler'")

	// UPSERT needs keys, the target must be a dataset of this instance.
	plain := l.dataset("default/plain", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	event := func(dataset, operation string) map[string]any {
		return map[string]any{"eventType": scnDatasetEvent, "eventGroupId": "g", "data": `{"id":"x"}`, "clientToken": strings.Repeat("t", 40),
			"datasetTarget": map[string]any{"datasetIdentifier": dataset, "operationType": operation}}
	}
	expect(t, l.call("POST", "event", event(plain, "UPSERT")), 400, "ValidationException")
	expect(t, l.call("POST", "event", event(plain+"_gone", "APPEND")), 404, "ResourceNotFoundException")
	expect(t, l.call("POST", "event", event(strings.Replace(plain, l.id, "00000000-0000-4000-8000-000000000000", 1), "APPEND")), 400, "ValidationException")

	// A repeated token answers the same event and stores nothing again.
	first, again := l.ok("POST", "event", event(plain, "APPEND")), l.ok("POST", "event", event(plain, "APPEND"))
	if first["eventId"] != again["eventId"] || l.records(plain) != `{"id":"x"}` {
		t.Fatal(first, again, l.records(plain))
	}

	// A typed event replaces records of its asc dataset, and reports no status.
	typed := map[string]any{"eventType": "scn.data.inventorylevel", "eventGroupId": "g",
		"data": `{"snapshot_date":"1672531200000","product_id":"p","site_id":"s","on_hand_inventory":4,"lot_number":"l","company_id":"c","inv_condition":"new"}`}
	expect(t, l.call("POST", "event", typed), 404, "ResourceNotFoundException")
	level := l.dataset("asc/inv_level", map[string]any{})
	for range 2 {
		id := l.ok("POST", "event", typed)["eventId"].(string)
		if details := lookupPath(l.ok("GET", "event/"+id, nil), "event.datasetTargetDetails"); details != nil {
			t.Fatal(details)
		}
	}
	if got := l.records(level); strings.Count(got, "on_hand_inventory") != 1 || !strings.Contains(got, "2023-01-01T00:00:00.000Z") {
		t.Fatal(got)
	}
	typed["data"] = `{"product_id":"p"}`
	expect(t, l.call("POST", "event", typed), 400, "ValidationException")
	typed["data"] = `{"snapshot_date":"2023-01-02","product_id":"p","site_id":"s","on_hand_inventory":4,"lot_number":"l","inv_condition":"new"}`
	typed["datasetTarget"] = map[string]any{"datasetIdentifier": level, "operationType": "UPSERT"}
	expect(t, l.call("POST", "event", typed), 400, "ValidationException")

	// The guide calls these key fields not required, and says that they need a value.
	lot := l.dataset("asc/shipment_lot", map[string]any{})
	if status, message := l.send(lot, "UPSERT", `{"id":"lot"}`); status != "FAILED" || !strings.Contains(message, "needs a value") {
		t.Fatal(status, message)
	}
	if status, message := l.send(lot, "UPSERT", `{"connection_id":"mine"}`); status != "FAILED" || !strings.Contains(message, "connection_id") {
		t.Fatal(status, message)
	}
}

func TestSupplyChainFieldValues(t *testing.T) {
	for _, c := range []struct {
		kind, raw string
		want      any
	}{
		{"STRING", `"a"`, "a"}, {"STRING", `1`, nil}, {"STRING", `true`, nil},
		{"INT", `2147483647`, int64(2147483647)}, {"INT", `2147483648`, nil}, {"INT", `1.0`, nil}, {"LONG", `"2147483648"`, int64(2147483648)}, {"LONG", `9223372036854775808`, nil},
		{"DOUBLE", `"1e3"`, 1000.0}, {"DOUBLE", `"NaN"`, nil}, {"DOUBLE", `1e999`, nil}, {"DOUBLE", `""`, nil},
		{"TIMESTAMP", `"2020-07-10 15:00:00.000"`, "2020-07-10T15:00:00.000Z"}, {"TIMESTAMP", `"2020-07-10"`, "2020-07-10T00:00:00.000Z"},
		{"TIMESTAMP", `"2020-07-10T15:00:00+09:00"`, "2020-07-10T06:00:00.000Z"}, {"TIMESTAMP", `1672531200000`, "2023-01-01T00:00:00.000Z"},
		{"TIMESTAMP", `"9223372036854775807"`, nil}, {"TIMESTAMP", `20200710`, nil}, {"TIMESTAMP", `"1672531200"`, nil}, {"TIMESTAMP", `"20200710150000"`, nil}, {"TIMESTAMP", `"yesterday"`, nil}, {"TIMESTAMP", `[1]`, nil},
	} {
		raw, err := scnSupplied([]string{`{"v":` + c.raw + `}`}, false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := scnField{kind: c.kind}.value(raw[0]["v"])
		if (err != nil) != (c.want == nil) || err == nil && got != c.want {
			t.Errorf("%s %s: %v, %v", c.kind, c.raw, got, err)
		}
	}
	// A key field of asc needs a value even where the guide does not require it.
	asc := scnDataset{asc: true, fields: map[string]scnField{"lot": {kind: "STRING"}}, order: []string{"lot"}, keys: []string{"lot"}}
	if _, err := asc.record(nil, false); err == nil {
		t.Error("a record of asc has no key")
	}
}

// scnBucket is an Amazon S3 store in memory: every put has a position, as in
// the native store, and only the principals in allowed may use it, in the role
// they have now.
type scnBucket struct {
	puts    []string
	files   map[string]string
	allowed map[string]bool
	role    string
	seen    int // objects that Next has looked at
}

func (l *scnLake) bucket() *scnBucket {
	b := &scnBucket{files: map[string]string{}, allowed: map[string]bool{"simulator-admin": true}, role: "first"}
	l.engine.cfg.SupplyChainS3 = b.access()
	return b
}

func (b *scnBucket) put(key, data string) {
	b.puts, b.files[key] = append(b.puts, key), data
}

func (b *scnBucket) access() *SupplyChainObjects {
	check := func(author SupplyChainAuthor) error {
		if !b.allowed[author.Principal] || author.Role != b.role {
			return &ObjectRefusal{Message: "Access denied: " + author.Principal}
		}
		return nil
	}
	return &SupplyChainObjects{
		Author: func(_ context.Context, _ *sql.Tx, principal string) (SupplyChainAuthor, error) {
			return SupplyChainAuthor{principal, b.role}, nil
		},
		Bucket: func(_ context.Context, _ *sql.Tx, _, bucket string) error {
			if bucket == "missing" {
				return &ObjectRefusal{Message: "No such bucket"}
			}
			return nil
		},
		Latest: func(context.Context, *sql.Tx) (int64, error) { return int64(len(b.puts)), nil },
		Next: func(_ context.Context, _ *sql.Tx, author SupplyChainAuthor, _, bucket, prefix string, after int64) (string, int64, error) {
			if err := check(author); err != nil {
				return "", after, err
			}
			for i := after; i < int64(len(b.puts)); i++ {
				b.seen++
				if key := b.puts[i]; strings.HasPrefix(key, bucket+"/"+prefix) {
					return strings.TrimPrefix(key, bucket+"/"), i + 1, nil
				}
			}
			return "", int64(len(b.puts)), nil
		},
		Keys: func(_ context.Context, _ *sql.Tx, author SupplyChainAuthor, _, bucket, prefix string, _ int) ([]string, error) {
			var keys []string
			for _, key := range slices.Sorted(maps.Keys(b.files)) {
				if strings.HasPrefix(key, bucket+"/"+prefix) {
					keys = append(keys, strings.TrimPrefix(key, bucket+"/"))
				}
			}
			return keys, check(author)
		},
		Read: func(_ context.Context, _ *sql.Tx, author SupplyChainAuthor, _, bucket string, keys []string, _ int) ([]SupplyChainFile, error) {
			var files []SupplyChainFile
			for _, key := range keys {
				data, found := b.files[bucket+"/"+key]
				if !found {
					return nil, &ObjectRefusal{Message: "No such object: " + key}
				}
				files = append(files, SupplyChainFile{key, []byte(data)})
			}
			return files, check(author)
		},
		Write: func(_ context.Context, _ *sql.Tx, author SupplyChainAuthor, _, bucket, key, _ string, data []byte) error {
			if err := check(author); err != nil {
				return err
			}
			b.put(bucket+"/"+key, string(data))
			return nil
		},
	}
}

func scnTestEnd(role, at string, options map[string]any) map[string]any {
	end := map[string]any{role + "Type": "DATASET", "dataset" + strings.ToUpper(role[:1]) + role[1:]: map[string]any{"datasetIdentifier": at}}
	if bucket, prefix, s3 := strings.Cut(strings.TrimPrefix(at, "s3://"), "/"); s3 && strings.HasPrefix(at, "s3://") {
		end = map[string]any{role + "Type": "S3", "s3" + strings.ToUpper(role[:1]) + role[1:]: map[string]any{"bucketName": bucket, "prefix": prefix}}
	}
	if options != nil {
		for name, value := range end {
			if config, ok := value.(map[string]any); ok && name != role+"Type" {
				config["options"] = options
			}
		}
	}
	return end
}

func scnTestFlow(source, target string, options map[string]any) map[string]any {
	from := scnTestEnd("source", source, nil)
	from["sourceName"] = "in"
	return map[string]any{"sources": []any{from}, "transformation": map[string]any{"transformationType": "NONE"}, "target": scnTestEnd("target", target, options)}
}

// runs returns the statuses and sources of the executions of a flow, oldest first.
func (l *scnLake) runs(flow string) string {
	l.t.Helper()
	var out []string
	for _, run := range scnList(l.ok("GET", "run/"+flow+"/executions", nil)["flowExecutions"]) {
		out = append(out, strings.TrimSpace(dataText(run["status"])+" "+dataText(lookupPath(run, "sourceInfo.s3Source.key"))))
	}
	return strings.Join(out, ", ")
}

func TestSupplyChainFlowsFollowTheirSources(t *testing.T) {
	l := newSCNLake(t)
	bucket := l.bucket()
	schema := map[string]any{"schema": scnTestSchema([]string{"id"}, "id:STRING!", "qty:INT")}
	raw, clean := l.dataset("default/raw", schema), l.dataset("default/clean", schema)

	// What was there before the flow starts nothing, but counts as a file of the prefix.
	bucket.put("files/raw/0.csv", "id,qty\nold,1\n")
	l.ok("PUT", "flow/load", scnTestFlow("s3://files/raw", raw, nil))
	keepLarger := map[string]any{"dedupeRecords": true, "dedupeStrategy": map[string]any{"type": "FIELD_PRIORITY",
		"fieldPriority": map[string]any{"fields": []any{map[string]any{"name": "qty", "sortOrder": "DESC"}}}}}
	l.ok("PUT", "flow/dedupe", scnTestFlow(raw, clean, keepLarger))
	l.ok("PUT", "flow/export", scnTestFlow(clean, "s3://exports/clean/", nil))
	l.turn()
	if runs := l.runs("load"); runs != "" {
		t.Fatal(runs)
	}

	// One put runs the whole chain once.
	bucket.put("files/raw/1.csv", "\ufeffqty,id\n5,a\n7,a\n,b\n")
	bucket.put("files/rawest/1.csv", "id\nother\n")
	l.turn()
	const loaded = `{"id":"old","qty":1} {"id":"a","qty":5} {"id":"a","qty":7} {"id":"b"}`
	if got := l.records(raw); got != loaded || l.runs("load") != "SUCCEEDED raw/1.csv" || l.runs("dedupe") != "SUCCEEDED" {
		t.Fatal(got, l.runs("load"), l.runs("dedupe"))
	}
	if got := bucket.files["exports/clean/export.csv"]; got != "id,qty\nold,1\na,7\nb,\n" {
		t.Fatalf("%q", got)
	}

	// What was looked at once is not looked at again.
	l.turn()
	seen := bucket.seen
	l.turn()
	if l.runs("load") != "SUCCEEDED raw/1.csv" || l.runs("dedupe") != "SUCCEEDED" || bucket.seen != seen {
		t.Fatal(l.runs("load"), l.runs("dedupe"), bucket.seen-seen)
	}

	// A failed run changes nothing, and the next file is still read.
	bucket.put("files/raw/2.csv", "id,qty\nc,many\n")
	l.turn()
	if l.records(raw) != loaded || l.runs("load") != "SUCCEEDED raw/1.csv, FAILED raw/2.csv" {
		t.Fatal(l.records(raw), l.runs("load"))
	}
	delete(bucket.files, "files/raw/2.csv")
	delete(bucket.files, "files/raw/0.csv")

	// Files that are gone leave the dataset with the next run, other records stay.
	if status, message := l.send(raw, "APPEND", `{"id":"event"}`); status != "SUCCEEDED" {
		t.Fatal(message)
	}
	bucket.put("files/raw/1.csv", "id\nz\n")
	l.turn()
	if got := l.records(raw); got != `{"id":"event"} {"id":"z"}` {
		t.Fatal(got)
	}
	// REPLACE keeps the new file alone.
	l.ok("PATCH", "flow/load", map[string]any{"target": scnTestEnd("target", raw, map[string]any{"loadType": "REPLACE"})})
	bucket.put("files/raw/3.csv", "id\nonly\n")
	l.turn()
	if got := l.records(raw); got != `{"id":"only"}` {
		t.Fatal(got)
	}

	// The current rights of the author count at every run.
	bucket.allowed["simulator-admin"] = false
	runs := l.runs("load")
	bucket.put("files/raw/4.csv", "id\nhidden\n")
	l.turn()
	if l.runs("load") != runs || l.records(raw) != `{"id":"only"}` {
		t.Fatal(l.runs("load"), l.records(raw))
	}
	l.send(clean, "APPEND", `{"id":"more"}`)
	l.turn()
	if got := l.runs("export"); !strings.HasSuffix(got, "FAILED") {
		t.Fatal(got)
	}
	bucket.allowed["simulator-admin"] = true
	l.turn()
	if got := l.records(raw); got != `{"id":"hidden"}` {
		t.Fatal(got)
	}
	// A role that was created again under the name of the author is somebody else.
	bucket.role = "second"
	bucket.put("files/raw/4.csv", "id\nstolen\n")
	l.turn()
	if got := l.records(raw); got != `{"id":"hidden"}` {
		t.Fatal(got)
	}

	// Deleting a flow stops it and takes its executions along.
	l.ok("DELETE", "flow/load", nil)
	bucket.put("files/raw/5.csv", "id\nlate\n")
	l.turn()
	var left int
	if err := l.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='execution' AND arn LIKE '%/load/%'").Scan(&left); err != nil || left != 0 || l.records(raw) != `{"id":"hidden"}` {
		t.Fatal(left, err, l.records(raw))
	}
}

// Every way from the changed dataset ends in one run of each flow, although
// their names are in the wrong order.
func TestSupplyChainOneChangeRunsAFlowOnce(t *testing.T) {
	l := newSCNLake(t)
	schema := map[string]any{"schema": scnTestSchema([]string{"id"}, "id:STRING!")}
	var stages []string
	for i := range 4 {
		stages = append(stages, l.dataset(fmt.Sprint("default/stage", i), schema))
	}
	dedupe := map[string]any{"dedupeRecords": true}
	for i := range 3 {
		for _, twin := range []string{"a", "b"} {
			l.ok("PUT", fmt.Sprint("flow/", twin, 3-i), scnTestFlow(stages[i], stages[i+1], dedupe))
		}
	}
	l.ok("PUT", "flow/short", scnTestFlow(stages[0], stages[3], dedupe))
	l.send(stages[0], "UPSERT", `{"id":"x"}`)
	if got := l.records(stages[3]); got != "" {
		t.Fatal(got)
	}
	l.turn()
	l.turn()
	for _, flow := range []string{"a1", "a2", "a3", "b1", "b2", "b3", "short"} {
		if got := l.runs(flow); got != "SUCCEEDED" {
			t.Fatal(flow, got)
		}
	}
	if got := l.records(stages[3]); got != `{"id":"x"}` {
		t.Fatal(got)
	}
}

// A run holds no transaction between reading and storing, so it must notice
// what changed in between.
func TestSupplyChainRunsDropWhatChangedMeanwhile(t *testing.T) {
	l := newSCNLake(t)
	from := l.dataset("default/from", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	to := l.dataset("default/to", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	l.ok("PUT", "flow/copy", scnTestFlow(from, to, nil))
	l.send(from, "APPEND", `{"id":"1"}`)
	for name, change := range map[string]func(){
		"flow": func() { l.ok("PATCH", "flow/copy", map[string]any{"sources": scnTestFlow(from, to, nil)["sources"]}) },
		"dataset": func() {
			l.ok("DELETE", "lake/default/datasets/to", nil)
			l.dataset("default/to", map[string]any{"schema": scnTestSchema(nil, "id:INT!")})
		},
		"new flow": func() {
			l.ok("DELETE", "flow/copy", nil)
			l.ok("PUT", "flow/copy", scnTestFlow(from, to, nil))
			l.send(from, "APPEND", `{"id":"2"}`)
		},
	} {
		run, err := l.engine.scnRead(t.Context(), l.arn+"/data-integration-flows/copy")
		if err != nil || run == nil || run.convert() != nil {
			t.Fatal(name, run, err)
		}
		change()
		if err := l.engine.scnFinish(t.Context(), run); !errors.Is(err, errSCNOutdated) || l.records(to) != "" || l.runs("copy") != "" {
			t.Fatal(name, err, l.records(to), l.runs("copy"))
		}
	}
	// What the dataset refused says nothing about the one that took its place.
	l.send(from, "APPEND", `{"id":"text"}`)
	run, err := l.engine.scnRead(t.Context(), l.arn+"/data-integration-flows/copy")
	if err != nil {
		t.Fatal(err)
	}
	if run.problem = scnRefused(run.convert()); run.problem == "" {
		t.Fatal("the INT field took a text")
	}
	l.ok("DELETE", "lake/default/datasets/to", nil)
	l.dataset("default/to", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	if err := l.engine.scnFinish(t.Context(), run); !errors.Is(err, errSCNOutdated) || l.runs("copy") != "" {
		t.Fatal(err, l.runs("copy"))
	}
	l.turn()
	if got := l.runs("copy"); got != "SUCCEEDED" {
		t.Fatal(got)
	}
	// A change of the source meanwhile is one more run, not a lost one.
	l.send(from, "APPEND", `{"id":"4"}`)
	run, err = l.engine.scnRead(t.Context(), l.arn+"/data-integration-flows/copy")
	if err != nil || run.convert() != nil {
		t.Fatal(err)
	}
	l.send(from, "APPEND", `{"id":"3"}`)
	if err := l.engine.scnFinish(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	l.turn()
	if got := l.runs("copy"); got != "SUCCEEDED, SUCCEEDED, SUCCEEDED" || !strings.HasSuffix(l.records(to), `{"id":"3"}`) {
		t.Fatal(got, l.records(to))
	}
}

func TestSupplyChainFlowRefusals(t *testing.T) {
	l := newSCNLake(t)
	l.bucket()
	keyed := l.dataset("default/keyed", map[string]any{"schema": scnTestSchema([]string{"id"}, "id:STRING!", "qty:INT")})
	plain := l.dataset("default/plain", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	site := l.dataset("asc/site", map[string]any{})
	flow := func(change func(map[string]any)) map[string]any {
		f := scnTestFlow(keyed, plain, nil)
		change(f)
		return f
	}
	strategy := func(field string) map[string]any {
		return map[string]any{"dedupeRecords": true, "dedupeStrategy": map[string]any{"type": "FIELD_PRIORITY",
			"fieldPriority": map[string]any{"fields": []any{map[string]any{"name": field, "sortOrder": "ASC"}}}}}
	}
	for name, input := range map[string]map[string]any{
		"sql": flow(func(f map[string]any) {
			f["transformation"] = map[string]any{"transformationType": "SQL", "sqlTransformation": map[string]any{"query": "SELECT 1"}}
		}),
		"two-sources":  flow(func(f map[string]any) { f["sources"] = append(f["sources"].([]any), f["sources"].([]any)[0]) }),
		"wrong-config": flow(func(f map[string]any) { f["target"].(map[string]any)["targetType"] = "S3" }),
		"source-options": flow(func(f map[string]any) {
			maps.Copy(f["sources"].([]any)[0].(map[string]any), scnTestEnd("source", keyed, strategy("qty")))
		}),
		"parquet": flow(func(f map[string]any) {
			f["target"] = scnTestEnd("target", "s3://exports/x", map[string]any{"fileType": "PARQUET"})
		}),
		"s3-to-s3":      scnTestFlow("s3://files/a", "s3://exports/b", nil),
		"no-bucket":     scnTestFlow("s3://missing/a", keyed, nil),
		"no-target":     scnTestFlow(keyed, "s3://missing/a", nil),
		"no-keys":       scnTestFlow(keyed, plain, map[string]any{"dedupeRecords": true}),
		"key-as-order":  scnTestFlow(plain, keyed, strategy("id")),
		"no-such-order": scnTestFlow(plain, keyed, strategy("other")),
		"no-order":      scnTestFlow(plain, keyed, map[string]any{"dedupeRecords": true, "dedupeStrategy": map[string]any{"type": "FIELD_PRIORITY"}}),
		"not-an-arn":    scnTestFlow("keyed", plain, nil),
		"itself":        scnTestFlow(keyed, keyed, nil),
	} {
		expect(t, l.call("PUT", "flow/"+name, input), 400, "ValidationException")
	}
	expect(t, l.call("PUT", "flow/missing", scnTestFlow(keyed, plain+"_gone", nil)), 404, "ResourceNotFoundException")

	// A strategy without dedupeRecords is stored and has no effect.
	idle := strategy("other")
	idle["dedupeRecords"] = false
	l.ok("PUT", "flow/idle", scnTestFlow(site, plain, idle))
	l.ok("DELETE", "flow/idle", nil)
	idle["dedupeStrategy"] = map[string]any{"type": "FIELD_PRIORITY"}
	l.ok("PUT", "flow/idle", scnTestFlow(site, plain, idle))
	l.ok("DELETE", "flow/idle", nil)

	// keyed -> plain -> s3://loop/a/back.csv -> keyed would never end.
	l.ok("PUT", "flow/there", scnTestFlow(keyed, plain, nil))
	l.ok("PUT", "flow/back", scnTestFlow(plain, "s3://loop/a", nil))
	expect(t, l.call("PUT", "flow/close", scnTestFlow("s3://loop/a/", keyed, nil)), 400, "ValidationException")
	l.ok("PUT", "flow/open", scnTestFlow("s3://loop/b", keyed, nil))
	expect(t, l.call("PATCH", "flow/open", map[string]any{"sources": scnTestFlow("s3://loop/a", keyed, nil)["sources"]}), 400, "ValidationException")

	// Whoever writes a flow needs the rights on Amazon S3, also for what an
	// update leaves alone; the operation itself is refused first.
	l.policy.deny["s3:ListBucket arn:aws:s3:::loop"] = true
	l.policy.deny["s3:PutObject arn:aws:s3:::loop/a/back.csv"] = true
	expect(t, l.call("PUT", "flow/reader", scnTestFlow("s3://loop/c", keyed, nil)), 403, "AccessDeniedException")
	expect(t, l.call("PATCH", "flow/open", map[string]any{"target": scnTestEnd("target", keyed, nil)}), 403, "AccessDeniedException")
	expect(t, l.call("PATCH", "flow/back", map[string]any{"sources": scnTestFlow(site, plain, nil)["sources"]}), 403, "AccessDeniedException")
	l.policy.deny["scn:CreateDataIntegrationFlow"] = true
	l.policy.calls = nil
	expect(t, l.call("PUT", "flow/writer", scnTestFlow(site, "s3://free/x", nil)), 403, "AccessDeniedException")
	if slices.ContainsFunc(l.policy.calls, func(call string) bool { return strings.Contains(call, " s3:") }) {
		t.Fatal(l.policy.calls)
	}

	// An asc dataset takes no two records with one key unless the flow deduplicates.
	l.policy.deny = map[string]bool{}
	copyInto := func(name string, options map[string]any) string {
		f := l.dataset("default/"+name, map[string]any{"schema": scnTestSchema(nil, "id:STRING!", "description:STRING!")})
		l.ok("PUT", "flow/"+name, scnTestFlow(f, site, options))
		l.send(f, "APPEND", `[{"id":"s","description":"first"},{"id":"s","description":"last"}]`)
		l.turn()
		return l.runs(name)
	}
	if got := copyInto("strict", nil); got != "FAILED" || l.records(site) != "" {
		t.Fatal(got, l.records(site))
	}
	// What the flow loads replaces a record with the same key from elsewhere.
	l.send(site, "UPSERT", `{"id":"s","description":"event"}`)
	if got := copyInto("dedupe", map[string]any{"dedupeRecords": true}); got != "SUCCEEDED" || strings.Contains(l.records(site), "event") || !strings.Contains(l.records(site), "last") {
		t.Fatal(got, l.records(site))
	}
}

func TestSupplyChainBillOfMaterialsImport(t *testing.T) {
	l := newSCNLake(t)
	bucket := l.bucket()
	start := func(key string) (string, string) {
		t.Helper()
		id := l.ok("POST", "bom", map[string]any{"s3uri": "s3://files/" + key})["jobId"].(string)
		job := l.ok("GET", "bom/"+id, nil)["job"].(map[string]any)
		return dataText(job["status"]), dataText(job["message"])
	}
	row := func(quantity string) string {
		return "id,product_id,component_product_id,component_quantity_per\nb,desk,leg," + quantity + "\n"
	}
	bucket.put("files/bom.csv", row("2"))
	if status, message := start("bom.csv"); status != "FAILED" || !strings.Contains(message, "product_bom") {
		t.Fatal(status, message)
	}
	dataset := l.dataset("asc/product_bom", map[string]any{})
	l.ok("PUT", "flow/follow", scnTestFlow(dataset, "s3://files/out", nil))
	for _, quantity := range []string{"2", "3"} {
		bucket.put("files/bom.csv", row(quantity))
		if status, message := start("bom.csv"); status != "SUCCESS" {
			t.Fatal(message)
		}
	}
	if got := l.records(dataset); strings.Count(got, "component_quantity_per") != 1 || !strings.Contains(got, `"component_quantity_per":3`) {
		t.Fatal(got)
	}
	if l.turn(); l.runs("follow") != "SUCCEEDED" {
		t.Fatal(l.runs("follow"))
	}
	if status, _ := start("missing.csv"); status != "FAILED" {
		t.Fatal(status)
	}
	// While another import has its file in memory, this one waits.
	l.engine.scnReading <- struct{}{}
	waiting, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := (&request{e: l.engine, b: l.engine.bindings[0], ctx: waiting, region: "us-east-1", input: map[string]any{}}).scnReadBOM("files", "bom.csv"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	<-l.engine.scnReading
	l.policy.deny["s3:GetObject arn:aws:s3:::files/bom.csv"] = true
	expect(t, l.call("POST", "bom", map[string]any{"s3uri": "s3://files/bom.csv"}), 403, "AccessDeniedException")
}

func TestSupplyChainKeepsTheNewestWithinItsLimits(t *testing.T) {
	l := newSCNLake(t)
	from := l.dataset("default/from", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	to := l.dataset("default/to", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	l.ok("PUT", "flow/copy", scnTestFlow(from, to, nil))
	// Stored directly: the limits are about rows, and a thousand requests are slow.
	fill := func(kind, parent string, n int) {
		t.Helper()
		tx, err := l.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		for i := range n {
			id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
			document, _ := json.Marshal(map[string]any{"executionId": id, "eventId": id})
			if _, err := tx.Exec("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES(?,?,?,?,?,?,?,?,'{}',?,1)", scnModel, "us-east-1", kind, parent, id, id, kind+id, string(document), -n+i); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var flow string
	if err := l.db.QueryRow("SELECT id FROM aws_catalog_resources WHERE kind='flow'").Scan(&flow); err != nil {
		t.Fatal(err)
	}
	fill("execution", flow, scnMaxExecutions)
	fill("event", l.id, scnMaxEvents)
	l.send(from, "APPEND", `{"id":"new"}`)
	l.turn()
	for kind, want := range map[string]int{"execution": scnMaxExecutions, "event": scnMaxEvents} {
		var n, oldest int
		if err := l.db.QueryRow("SELECT count(*), coalesce(sum(id='00000000-0000-4000-8000-000000000000'),0) FROM aws_catalog_resources WHERE kind=?", kind).Scan(&n, &oldest); err != nil || n != want || oldest != 0 {
			t.Fatal(kind, n, oldest, err)
		}
	}
	// An event whose token could still be replayed makes no room.
	if _, err := l.db.Exec("INSERT INTO aws_catalog_idempotency(service,region,operation,token,fingerprint,arn,created) SELECT service,region,'SendDataIntegrationEvent',id,'',arn,? FROM aws_catalog_resources WHERE kind='event'", l.now.Unix()); err != nil {
		t.Fatal(err)
	}
	expect(t, l.call("POST", "event", map[string]any{"eventType": scnDatasetEvent, "eventGroupId": "g", "data": `{"id":"x"}`,
		"datasetTarget": map[string]any{"datasetIdentifier": from, "operationType": "APPEND"}}), 402, "ServiceQuotaExceededException")
	if got := l.records(from); got != `{"id":"new"}` {
		t.Fatal(got)
	}

	// More records than a dataset may hold are refused as a whole.
	many := strings.Repeat(`{"id":"r"},`, 6000)
	l.now = l.now.Add(9 * 3600e9)
	for i, want := range []int{200, 402} {
		r := l.call("POST", "event", map[string]any{"eventType": scnDatasetEvent, "eventGroupId": "g", "data": "[" + strings.TrimSuffix(many, ",") + "]",
			"datasetTarget": map[string]any{"datasetIdentifier": to, "operationType": "APPEND"}})
		if r.status != want {
			t.Fatal(i, r.status, r.raw)
		}
	}
	if n := l.count("aws_scn_records"); n != 6002 {
		t.Fatal(n)
	}
	// A flow that would exceed them fails and leaves its target as it was.
	l.send(from, "APPEND", "["+strings.TrimSuffix(many, ",")+"]")
	l.turn()
	var last string
	if err := l.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='execution' ORDER BY seq DESC LIMIT 1").Scan(&last); err != nil || !strings.Contains(last, "FAILED") {
		t.Fatal(last, err)
	}
	if n := l.count("aws_scn_records"); n != 6002+6000 {
		t.Fatal(n)
	}
	// So does one whose source holds more than a run reads.
	if _, err := l.db.Exec("UPDATE aws_scn_records SET size=? WHERE seq=(SELECT min(seq) FROM aws_scn_records WHERE dataset=?)", scnRunBytes+1, from); err != nil {
		t.Fatal(err)
	}
	l.send(from, "APPEND", `{"id":"y"}`)
	l.turn()
	if got := l.ok("GET", "run/copy/executions", nil)["flowExecutions"].([]any); !strings.Contains(fmt.Sprint(got[len(got)-1]), "source dataset holds more") {
		t.Fatal(got[len(got)-1])
	}
}

// Files are read only as far as a run may store them.
func TestSupplyChainFilesStopAtTheirLimits(t *testing.T) {
	long := strings.Repeat("n", 100)
	dataset := scnDataset{fields: map[string]scnField{"id": {kind: "STRING"}, long: {kind: "STRING"}}, order: []string{"id", long}}
	for _, c := range []struct{ kind, data, want string }{
		{"CSV", "id,x\na,\n", "has no field"},
		{"CSV", strings.Repeat(",", scnRunBytes), "500 values"},
		{"CSV", "id\n" + strings.Repeat(",", scnRunBytes), "500 values"},
		{"CSV", "id\n" + strings.Repeat("\""+strings.Repeat(",", 600)+"\"\n", 3), ""},
		{"CSV", "id,id\na,b\n", "twice"},
		{"CSV", "id\n\xff\n", "UTF-8"},
		{"CSV", "id," + long + "\n" + strings.Repeat("a,b\n", scnDatasetRecords+1), "10000 records"},
		{"JSON", "[" + strings.Repeat("{},", 2_000_000) + "{}]", "10000 records"},
		{"JSON", strings.Repeat("{}", scnDatasetRecords+1), "10000 records"},
		{"JSON", strings.Repeat(`{"`+long+`":"`+strings.Repeat("v", 1000)+`"}`, 8000), "8 MiB"},
		{"JSON", "{\"id\":\"\xff\"}", "UTF-8"},
		{"JSON", `[{"id":"a"} {"id":"b"}]`, "JSON object"},
		{"JSON", `[{"id":"a"}`, "JSON object"},
		{"JSON", `[null]`, "JSON object"},
		{"JSON", "", "JSON object"},
		{"JSON", "[{\"id\":\"a\"}, {}]\n{\"id\":\"b\"}\n", ""},
	} {
		batch := scnBatch{dataset: dataset}
		err := batch.addFile(c.kind, []byte(c.data))
		if got := scnRefused(err); (c.want == "") != (err == nil) || !strings.Contains(got, c.want) {
			t.Errorf("%s %.40q: %v", c.kind, c.data, err)
		}
		if c.want == "" && len(batch.records) != 3 {
			t.Error(len(batch.records))
		}
	}
	for _, kind := range []string{"CSV", "JSON"} { // What a flow writes, another one reads, also without records.
		data, _, _ := scnEncode(kind, dataset.order, nil)
		batch := scnBatch{dataset: dataset}
		if err := batch.addFile(kind, data); err != nil || len(batch.records) != 0 {
			t.Errorf("%s %q: %v", kind, data, err)
		}
	}
	for _, record := range []map[string]any{{"id": "", long: "x"}, {}} { // The second one is a blank line in a dataset of one field.
		order := dataset.order[:1+len(record)/2]
		if _, _, err := scnEncode("CSV", order, []map[string]any{record}); !strings.Contains(scnRefused(err), "Use JSON") {
			t.Errorf("%v as CSV: %v", record, err)
		}
	}
}

// A full catalog neither hides a run nor repeats it every second.
func TestSupplyChainRunsInAFullCatalog(t *testing.T) {
	l := newSCNLake(t)
	bucket := l.bucket()
	to := l.dataset("default/to", map[string]any{"schema": scnTestSchema(nil, "id:STRING!")})
	l.ok("PUT", "flow/load", scnTestFlow("s3://files/in", to, nil))
	inject(t, l.db, fmt.Sprintf("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('other','us-east-1','filler','','f','f','arn:filler',json_object('pad', printf('%%.*c', %d, 'x')),'{}',5000,1)", maxStoredBytes))
	for _, name := range []string{"1", "2"} {
		bucket.put("files/in/"+name+".csv", "id\n"+name+"\n")
		l.turn()
		l.turn()
		if got := l.runs("load"); got != "SUCCEEDED in/"+name+".csv" {
			t.Fatal(got)
		}
	}
	if got := l.records(to); got != `{"id":"1"} {"id":"2"}` {
		t.Fatal(got)
	}
}
