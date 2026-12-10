package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	erTableA = "arn:aws:glue:us-east-1:000000000000:table/crm/customers"
	erTableB = "arn:aws:glue:us-east-1:000000000000:table/shop/orders"
	erRole   = "arn:aws:iam::000000000000:role/entity-resolution"
)

type erTest struct {
	*harness
}

func newER(t *testing.T) erTest { return erTest{newHarness(t, entityResolution)} }

func (h erTest) call(region, method, path string, input any) reply {
	h.t.Helper()
	b := h.binding(erModel)
	var body []byte
	if m, ok := input.(map[string]any); ok && method == "PUT" {
		// The name of an updated resource is an HTTP label, not a body member.
		copied := map[string]any{}
		for k, v := range m {
			if k != "workflowName" && k != "schemaName" {
				copied[k] = v
			}
		}
		input = copied
	}
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h erTest) rest(method, path string, input any) reply {
	return h.call("us-east-1", method, path, input)
}

func erFields(extra ...map[string]any) []any {
	fields := []any{
		map[string]any{"fieldName": "id", "type": "UNIQUE_ID"},
		map[string]any{"fieldName": "email", "type": "EMAIL_ADDRESS", "matchKey": "email"},
		map[string]any{"fieldName": "phone", "type": "PHONE_NUMBER", "matchKey": "phone"},
		map[string]any{"fieldName": "name", "type": "NAME"},
	}
	for _, f := range extra {
		fields = append(fields, f)
	}
	return fields
}

func (h erTest) schema(name string) reply {
	return h.rest("POST", "/schemas", map[string]any{"schemaName": name, "mappedInputFields": erFields()})
}

func erWorkflowInput(name string, tables ...string) map[string]any {
	sources := []any{}
	for _, table := range tables {
		sources = append(sources, map[string]any{"inputSourceARN": table, "schemaName": "customers"})
	}
	return map[string]any{
		"workflowName":       name,
		"inputSourceConfig":  sources,
		"outputSourceConfig": []any{map[string]any{"outputS3Path": "s3://results/out", "output": []any{map[string]any{"name": "email"}}}},
		"resolutionTechniques": map[string]any{
			"resolutionType": "RULE_MATCHING",
			"ruleBasedProperties": map[string]any{
				"attributeMatchingModel": "ONE_TO_ONE",
				"rules": []any{
					map[string]any{"ruleName": "by-email", "matchingKeys": []any{"email"}},
					map[string]any{"ruleName": "by-phone", "matchingKeys": []any{"phone"}},
				},
			},
		},
		"roleArn": erRole,
	}
}

func (h erTest) workflow(name string) reply {
	h.t.Helper()
	if r := h.schema("customers"); r.status != 200 && r.status != 409 {
		h.t.Fatalf("schema: %d %s", r.status, r.raw)
	}
	return h.rest("POST", "/matchingworkflows", erWorkflowInput(name, erTableA))
}

func (h erTest) match(workflow, table, id string, attrs map[string]any, extra ...map[string]any) reply {
	body := map[string]any{"records": []any{map[string]any{"inputSourceARN": table, "uniqueId": id, "recordAttributeMap": attrs}}}
	for _, e := range extra {
		for k, v := range e {
			body[k] = v
		}
	}
	return h.rest("POST", "/matchingworkflows/"+workflow+"/generateMatches", body)
}

func erMatched(t *testing.T, r reply) (string, string, []string) {
	t.Helper()
	expect(t, r, 200, "")
	groups := r.body["matchGroups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("match groups: %v", r.body)
	}
	g := groups[0].(map[string]any)
	var ids []string
	for _, rec := range g["records"].([]any) {
		ids = append(ids, str(rec.(map[string]any)["recordId"]))
	}
	if failed, ok := r.body["failedRecords"].([]any); !ok || len(failed) != 0 {
		t.Fatalf("failed records: %v", r.body["failedRecords"])
	}
	return str(g["matchId"]), str(g["matchRule"]), ids
}

func (h erTest) count(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestEntityResolutionWorkflowLifecycleAndWireShapes(t *testing.T) {
	h := newER(t)
	created := h.workflow("people")
	expect(t, created, 200, "")
	arn := "arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/people"
	if created.body["workflowArn"] != arn || created.body["roleArn"] != erRole || created.body["workflowName"] != "people" {
		t.Fatalf("create output: %v", created.body)
	}
	if _, leaked := created.body["createdAt"]; leaked {
		t.Fatal("CreateMatchingWorkflowOutput has no createdAt member")
	}
	got := h.rest("GET", "/matchingworkflows/people", nil)
	expect(t, got, 200, "")
	if got.body["workflowArn"] != arn || got.body["createdAt"] == nil || got.body["createdAt"] != got.body["updatedAt"] {
		t.Fatalf("get output: %v", got.body)
	}
	if !reflect.DeepEqual(got.body["resolutionTechniques"], created.body["resolutionTechniques"]) || !reflect.DeepEqual(got.body["inputSourceConfig"], created.body["inputSourceConfig"]) {
		t.Fatalf("get does not echo the stored configuration: %v vs %v", got.body, created.body)
	}
	// The schema now reports the workflow, and may neither change nor go.
	schema := h.rest("GET", "/schemas/customers", nil)
	if schema.body["hasWorkflows"] != true {
		t.Fatalf("hasWorkflows = %v", schema.body["hasWorkflows"])
	}
	listed := h.rest("GET", "/schemas", nil)
	if items := listed.body["schemaList"].([]any); len(items) != 1 || items[0].(map[string]any)["hasWorkflows"] != true {
		t.Fatalf("schema summary: %v", listed.body)
	}
	expect(t, h.rest("PUT", "/schemas/customers", map[string]any{"schemaName": "customers", "mappedInputFields": erFields()}), 400, "ConflictException")
	expect(t, h.rest("DELETE", "/schemas/customers", nil), 400, "ConflictException")
	// A workflow with an unknown name is refused, a duplicate conflicts.
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("people", erTableA)), 400, "ConflictException")
	expect(t, h.rest("GET", "/matchingworkflows/missing", nil), 404, "ResourceNotFoundException")
	summary := h.rest("GET", "/matchingworkflows", nil)
	items := summary.body["workflowSummaries"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["resolutionType"] != "RULE_MATCHING" || items[0].(map[string]any)["workflowArn"] != arn {
		t.Fatalf("workflow summary: %v", summary.body)
	}
	// Tags created with the shared tag operations reach the workflow.
	expect(t, h.rest("POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"team": "a"}}), 200, "")
	if tags := h.rest("GET", "/tags/"+url.PathEscape(arn), nil).body["tags"]; !reflect.DeepEqual(tags, map[string]any{"team": "a"}) {
		t.Fatalf("tags: %v", tags)
	}
	if got := h.rest("GET", "/matchingworkflows/people", nil); !reflect.DeepEqual(got.body["tags"], map[string]any{"team": "a"}) {
		t.Fatalf("workflow tags: %v", got.body["tags"])
	}
	// Deleting is idempotent and releases the schema.
	del := h.rest("DELETE", "/matchingworkflows/people", nil)
	expect(t, del, 200, "")
	if del.body["message"] == nil {
		t.Fatalf("delete message: %v", del.body)
	}
	expect(t, h.rest("DELETE", "/matchingworkflows/people", nil), 200, "")
	expect(t, h.rest("GET", "/matchingworkflows/people", nil), 404, "ResourceNotFoundException")
	if h.rest("GET", "/schemas/customers", nil).body["hasWorkflows"] != false {
		t.Fatal("schema still reports a workflow")
	}
	expect(t, h.rest("DELETE", "/schemas/customers", nil), 200, "")
	expect(t, h.rest("DELETE", "/schemas/customers", nil), 200, "")
}

func TestEntityResolutionRefusesWhatItCannotRunWithoutChangingState(t *testing.T) {
	h := newER(t)
	expect(t, h.schema("customers"), 200, "")
	other := h.rest("POST", "/schemas", map[string]any{"schemaName": "grouped", "mappedInputFields": []any{
		map[string]any{"fieldName": "a", "type": "NAME_FIRST", "groupName": "n", "matchKey": "n"},
		map[string]any{"fieldName": "b", "type": "NAME_LAST", "groupName": "n"},
	}})
	expect(t, other, 200, "")
	shared := h.rest("POST", "/schemas", map[string]any{"schemaName": "shared", "mappedInputFields": []any{
		map[string]any{"fieldName": "a", "type": "EMAIL_ADDRESS", "matchKey": "m"},
		map[string]any{"fieldName": "b", "type": "EMAIL_ADDRESS", "matchKey": "m"},
	}})
	expect(t, shared, 200, "")
	mutate := func(f func(in map[string]any)) map[string]any {
		in := erWorkflowInput("w", erTableA)
		f(in)
		return in
	}
	props := func(in map[string]any) map[string]any {
		return in["resolutionTechniques"].(map[string]any)["ruleBasedProperties"].(map[string]any)
	}
	cases := map[string]map[string]any{
		"ml":       mutate(func(in map[string]any) { in["resolutionTechniques"].(map[string]any)["resolutionType"] = "ML_MATCHING" }),
		"provider": mutate(func(in map[string]any) { in["resolutionTechniques"].(map[string]any)["resolutionType"] = "PROVIDER" }),
		"conditions": mutate(func(in map[string]any) {
			in["resolutionTechniques"].(map[string]any)["ruleConditionProperties"] = map[string]any{"rules": []any{map[string]any{"ruleName": "r", "condition": "email=email"}}}
		}),
		"providerprop": mutate(func(in map[string]any) {
			in["resolutionTechniques"].(map[string]any)["providerProperties"] = map[string]any{"providerServiceArn": "arn:aws:entityresolution:us-east-1::providerservice/a/b"}
		}),
		"norules":    mutate(func(in map[string]any) { delete(in["resolutionTechniques"].(map[string]any), "ruleBasedProperties") }),
		"manytomany": mutate(func(in map[string]any) { props(in)["attributeMatchingModel"] = "MANY_TO_MANY" }),
		"duplicaterule": mutate(func(in map[string]any) {
			props(in)["rules"] = []any{map[string]any{"ruleName": "r", "matchingKeys": []any{"email"}}, map[string]any{"ruleName": "r", "matchingKeys": []any{"phone"}}}
		}),
		"nokeys": mutate(func(in map[string]any) {
			props(in)["rules"] = []any{map[string]any{"ruleName": "r", "matchingKeys": []any{}}}
		}),
		"duplicatekey": mutate(func(in map[string]any) {
			props(in)["rules"] = []any{map[string]any{"ruleName": "r", "matchingKeys": []any{"email", "email"}}}
		}),
		"undefinedkey": mutate(func(in map[string]any) {
			props(in)["rules"] = []any{map[string]any{"ruleName": "r", "matchingKeys": []any{"passport"}}}
		}),
		"notglue": mutate(func(in map[string]any) {
			in["inputSourceConfig"].([]any)[0].(map[string]any)["inputSourceARN"] = "arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/x"
		}),
		"duplicatesrc": mutate(func(in map[string]any) {
			in["inputSourceConfig"] = append(in["inputSourceConfig"].([]any), in["inputSourceConfig"].([]any)[0])
		}),
		"noschema":      mutate(func(in map[string]any) { in["inputSourceConfig"].([]any)[0].(map[string]any)["schemaName"] = "absent" }),
		"unknownmember": mutate(func(in map[string]any) { in["clientToken"] = "x" }),
		"grouped": mutate(func(in map[string]any) {
			in["inputSourceConfig"].([]any)[0].(map[string]any)["schemaName"] = "grouped"
			props(in)["rules"] = []any{map[string]any{"ruleName": "r", "matchingKeys": []any{"n"}}}
		}),
		"sharedkey": mutate(func(in map[string]any) {
			in["inputSourceConfig"].([]any)[0].(map[string]any)["schemaName"] = "shared"
			props(in)["rules"] = []any{map[string]any{"ruleName": "r", "matchingKeys": []any{"m"}}}
		}),
	}
	before := h.count("aws_catalog_resources")
	for name, input := range cases {
		expect(t, h.rest("POST", "/matchingworkflows", input), 400, "ValidationException")
		if h.count("aws_catalog_resources") != before {
			t.Fatalf("%s: a refused create stored a row", name)
		}
	}
	// A schema with a repeated field name is refused on create and update.
	expect(t, h.rest("POST", "/schemas", map[string]any{"schemaName": "dup", "mappedInputFields": []any{
		map[string]any{"fieldName": "a", "type": "STRING"}, map[string]any{"fieldName": "a", "type": "STRING"}}}), 400, "ValidationException")
	expect(t, h.rest("PUT", "/schemas/customers", map[string]any{"schemaName": "customers", "mappedInputFields": []any{
		map[string]any{"fieldName": "a", "type": "STRING"}, map[string]any{"fieldName": "a", "type": "STRING"}}}), 400, "ValidationException")
	// An update that fails leaves the stored workflow unchanged.
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("w", erTableA)), 200, "")
	original := h.rest("GET", "/matchingworkflows/w", nil)
	bad := erWorkflowInput("w", erTableA)
	bad["description"] = "changed"
	bad["resolutionTechniques"].(map[string]any)["resolutionType"] = "ML_MATCHING"
	expect(t, h.rest("PUT", "/matchingworkflows/w", bad), 400, "ValidationException")
	expect(t, h.rest("PUT", "/matchingworkflows/missing", erWorkflowInput("missing", erTableA)), 404, "ResourceNotFoundException")
	if after := h.rest("GET", "/matchingworkflows/w", nil); !reflect.DeepEqual(after.body, original.body) {
		t.Fatalf("a refused update changed the workflow: %v vs %v", after.body, original.body)
	}
}

func TestEntityResolutionUpdateReplacesTheConfiguration(t *testing.T) {
	h := newER(t)
	in := erWorkflowInput("w", erTableA)
	in["description"] = "first"
	in["incrementalRunConfig"] = map[string]any{"incrementalRunType": "IMMEDIATE"}
	expect(t, h.schema("customers"), 200, "")
	expect(t, h.rest("POST", "/matchingworkflows", in), 200, "")
	created := h.rest("GET", "/matchingworkflows/w", nil)
	if created.body["description"] != "first" || !reflect.DeepEqual(created.body["incrementalRunConfig"], map[string]any{"incrementalRunType": "IMMEDIATE"}) {
		t.Fatalf("stored configuration: %v", created.body)
	}
	h.now = h.now.Add(time.Hour)
	next := erWorkflowInput("w", erTableA, erTableB)
	next["resolutionTechniques"].(map[string]any)["ruleBasedProperties"].(map[string]any)["rules"] = []any{map[string]any{"ruleName": "only-email", "matchingKeys": []any{"email"}}}
	updated := h.rest("PUT", "/matchingworkflows/w", next)
	expect(t, updated, 200, "")
	if _, ok := updated.body["description"]; ok {
		t.Fatalf("an omitted description must be removed: %v", updated.body)
	}
	got := h.rest("GET", "/matchingworkflows/w", nil)
	if _, ok := got.body["incrementalRunConfig"]; ok || len(got.body["inputSourceConfig"].([]any)) != 2 {
		t.Fatalf("update was not a replacement: %v", got.body)
	}
	if got.body["createdAt"] != created.body["createdAt"] || got.body["updatedAt"] == created.body["updatedAt"] {
		t.Fatalf("timestamps after update: %v then %v", created.body, got.body)
	}
	// What Describe returns goes back through Update unchanged.
	again := map[string]any{}
	for _, member := range []string{"workflowName", "description", "inputSourceConfig", "outputSourceConfig", "resolutionTechniques", "incrementalRunConfig", "roleArn"} {
		if v, ok := got.body[member]; ok {
			again[member] = v
		}
	}
	expect(t, h.rest("PUT", "/matchingworkflows/w", again), 200, "")
}

func TestEntityResolutionMatchesDeterministically(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	first, rule, ids := erMatched(t, h.match("people", erTableA, "r1", map[string]any{"id": "1", "email": "a@example.com", "phone": "555-0100"}))
	if rule != "" || !reflect.DeepEqual(ids, []string{"r1"}) || len(first) != 32 {
		t.Fatalf("first record: %s %q %v", first, rule, ids)
	}
	second, rule, ids := erMatched(t, h.match("people", erTableA, "r2", map[string]any{"id": "2", "email": "b@example.com", "phone": "555-0200"}))
	if second == first || rule != "" || !reflect.DeepEqual(ids, []string{"r2"}) {
		t.Fatalf("a non-matching record joined a group: %s %q %v", second, rule, ids)
	}
	// Equal email: one group, the first rule that matched is reported.
	joined, rule, ids := erMatched(t, h.match("people", erTableA, "r3", map[string]any{"id": "3", "email": "a@example.com"}))
	if joined != first || rule != "by-email" || !reflect.DeepEqual(ids, []string{"r1", "r3"}) {
		t.Fatalf("email match: %s %q %v", joined, rule, ids)
	}
	// Without normalization the comparison is exact.
	other, _, ids := erMatched(t, h.match("people", erTableA, "r4", map[string]any{"id": "4", "email": " A@Example.com "}))
	if other == first || !reflect.DeepEqual(ids, []string{"r4"}) {
		t.Fatalf("unnormalized values matched: %s %v", other, ids)
	}
	// One record matching two groups through two rules merges them under the
	// earliest founder.
	merged, rule, ids := erMatched(t, h.match("people", erTableA, "r5", map[string]any{"id": "5", "email": "a@example.com", "phone": "555-0200"}))
	if merged != first || rule != "by-email" || !reflect.DeepEqual(ids, []string{"r1", "r2", "r3", "r5"}) {
		t.Fatalf("merge: %s %q %v", merged, rule, ids)
	}
	var stale int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_er_records WHERE match_id=?", second).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("the merged group keeps %d records: %v", stale, err)
	}
	// Submitting a record again returns its group and keeps the old attributes.
	again, rule, ids := erMatched(t, h.match("people", erTableA, "r2", map[string]any{"id": "2", "email": "zzz@example.com"}))
	if again != first || rule != "" || len(ids) != 4 {
		t.Fatalf("resubmission: %s %q %v", again, rule, ids)
	}
	var attrs string
	if err := h.db.QueryRow("SELECT attrs FROM aws_er_records WHERE unique_id='r2'").Scan(&attrs); err != nil || strings.Contains(attrs, "zzz") {
		t.Fatalf("resubmission changed stored attributes: %s %v", attrs, err)
	}
	// Records with the same match are found after a restart.
	reopened, err := New(h.db, h.engine.cfg, []*Service{entityResolution})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	restored, rule, ids := erMatched(t, h.match("people", erTableA, "r6", map[string]any{"id": "6", "email": "A@example.com"}))
	if restored == first {
		t.Fatalf("exact comparison treated a differently cased email as equal")
	}
	_ = rule
	_ = ids
	again, _, ids = erMatched(t, h.match("people", erTableA, "r7", map[string]any{"id": "7", "phone": "555-0100"}))
	if again != first || len(ids) != 5 {
		t.Fatalf("group after restart: %s %v", again, ids)
	}
}

func TestEntityResolutionNormalizationAndSources(t *testing.T) {
	h := newER(t)
	expect(t, h.schema("customers"), 200, "")
	in := erWorkflowInput("people", erTableA, erTableB)
	for _, source := range in["inputSourceConfig"].([]any) {
		source.(map[string]any)["applyNormalization"] = true
	}
	expect(t, h.rest("POST", "/matchingworkflows", in), 200, "")
	one, _, _ := erMatched(t, h.match("people", erTableA, "a1", map[string]any{"email": " A@Example.com ", "phone": "(555) 010-0"}))
	two, rule, ids := erMatched(t, h.match("people", erTableB, "b1", map[string]any{"email": "a@example.com"}))
	if two != one || rule != "by-email" || !reflect.DeepEqual(ids, []string{"a1", "b1"}) {
		t.Fatalf("normalized email across sources: %s %q %v", two, rule, ids)
	}
	three, rule, _ := erMatched(t, h.match("people", erTableB, "b2", map[string]any{"phone": "5550100"}))
	if three != one || rule != "by-phone" {
		t.Fatalf("normalized phone: %s %q", three, rule)
	}
	// The same unique id under another input source is another record.
	if id, _, ids := erMatched(t, h.match("people", erTableB, "a1", map[string]any{"email": "nobody@example.com"})); id == one || len(ids) != 1 {
		t.Fatalf("source-scoped unique id: %s %v", id, ids)
	}
	// An update that drops an input source holding records is refused.
	drop := erWorkflowInput("people", erTableA)
	expect(t, h.rest("PUT", "/matchingworkflows/people", drop), 400, "ValidationException")
	if got := h.rest("GET", "/matchingworkflows/people", nil); len(got.body["inputSourceConfig"].([]any)) != 2 {
		t.Fatalf("a refused update changed the sources: %v", got.body)
	}
	// Deleting the workflow removes its records.
	expect(t, h.rest("DELETE", "/matchingworkflows/people", nil), 200, "")
	if n := h.count("aws_er_records"); n != 0 {
		t.Fatalf("%d records outlive their workflow", n)
	}
}

func TestEntityResolutionGenerateMatchIDRefusalsStoreNothing(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	ok := map[string]any{"email": "a@example.com"}
	cases := []struct {
		name  string
		reply reply
		code  string
		http  int
	}{
		{"missing workflow", h.match("absent", erTableA, "x", ok), "ResourceNotFoundException", 404},
		{"unknown source", h.match("people", erTableB, "x", ok), "ValidationException", 400},
		{"unknown attribute", h.match("people", erTableA, "x", map[string]any{"passport": "1"}), "ValidationException", 400},
		{"eventual", h.match("people", erTableA, "x", ok, map[string]any{"processingType": "EVENTUAL"}), "ValidationException", 400},
		{"no lookup", h.match("people", erTableA, "x", ok, map[string]any{"processingType": "EVENTUAL_NO_LOOKUP"}), "ValidationException", 400},
		{"bad type", h.match("people", erTableA, "x", ok, map[string]any{"processingType": "SOON"}), "ValidationException", 400},
		{"two records", h.rest("POST", "/matchingworkflows/people/generateMatches", map[string]any{"records": []any{
			map[string]any{"inputSourceARN": erTableA, "uniqueId": "1", "recordAttributeMap": ok},
			map[string]any{"inputSourceARN": erTableA, "uniqueId": "2", "recordAttributeMap": ok}}}), "ValidationException", 400},
		{"long value", h.match("people", erTableA, "x", map[string]any{"email": strings.Repeat("a", 256)}), "ValidationException", 400},
		{"bad unique id", h.match("people", erTableA, "bad id!", ok), "ValidationException", 400},
		{"no records", h.rest("POST", "/matchingworkflows/people/generateMatches", map[string]any{"records": []any{}}), "ValidationException", 400},
	}
	for _, c := range cases {
		expect(t, c.reply, c.http, c.code)
	}
	if n := h.count("aws_er_records"); n != 0 {
		t.Fatalf("refused requests stored %d records", n)
	}
	// A workflow that only indexes generates no IDs.
	in := erWorkflowInput("index", erTableA)
	in["resolutionTechniques"].(map[string]any)["ruleBasedProperties"].(map[string]any)["matchPurpose"] = "INDEXING"
	expect(t, h.rest("POST", "/matchingworkflows", in), 200, "")
	expect(t, h.match("index", erTableA, "x", ok), 400, "ValidationException")
	// A record cap stops storage with a refusal, not an error.
	for i := 0; i < erMaxRecords; i++ {
		if _, err := h.db.Exec("INSERT INTO aws_er_records VALUES(?,?,?,?,?,?,?)", "arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/people", erTableA, fmt.Sprint("seed", i), i+1, "{}", fmt.Sprint("m", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, h.match("people", erTableA, "over", ok), 400, "ValidationException")
	if n := h.count("aws_er_records"); n != erMaxRecords {
		t.Fatalf("records after the cap: %d", n)
	}
	// An existing record is still readable at the cap.
	expect(t, h.match("people", erTableA, "seed7", ok), 200, "")
}

func TestEntityResolutionAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	arn := "arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/people"
	h.policy.deny["entityresolution:GenerateMatchId "+arn] = true
	h.policy.deny["entityresolution:GenerateMatchId arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/absent"] = true
	expect(t, h.match("people", erTableA, "x", map[string]any{"email": "a@example.com"}), 403, "AccessDeniedException")
	// A denied caller learns nothing about workflows that do not exist.
	expect(t, h.match("absent", erTableA, "x", map[string]any{"email": "a@example.com"}), 403, "AccessDeniedException")
	if n := h.count("aws_er_records"); n != 0 {
		t.Fatalf("denied requests stored %d records", n)
	}
	h.policy.deny = map[string]bool{"entityresolution:UpdateMatchingWorkflow": true, "entityresolution:DeleteMatchingWorkflow": true, "entityresolution:DeleteSchemaMapping": true, "entityresolution:UpdateSchemaMapping": true, "entityresolution:CreateMatchingWorkflow": true, "entityresolution:CreateSchemaMapping": true}
	before := h.rest("GET", "/matchingworkflows/people", nil)
	expect(t, h.rest("PUT", "/matchingworkflows/people", erWorkflowInput("people", erTableA)), 403, "AccessDeniedException")
	expect(t, h.rest("DELETE", "/matchingworkflows/people", nil), 403, "AccessDeniedException")
	expect(t, h.rest("DELETE", "/matchingworkflows/absent", nil), 403, "AccessDeniedException")
	expect(t, h.rest("DELETE", "/schemas/customers", nil), 403, "AccessDeniedException")
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("other", erTableA)), 403, "AccessDeniedException")
	expect(t, h.rest("POST", "/schemas", map[string]any{"schemaName": "s2", "mappedInputFields": erFields()}), 403, "AccessDeniedException")
	if after := h.rest("GET", "/matchingworkflows/people", nil); !reflect.DeepEqual(after.body, before.body) {
		t.Fatal("a denied write changed the workflow")
	}
	// The creates are authorized on "*", the other operations on their ARN.
	h.policy.calls = nil
	h.policy.deny = map[string]bool{}
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("again", erTableA)), 200, "")
	expect(t, h.match("again", erTableA, "x", map[string]any{"email": "a@example.com"}), 200, "")
	want := []string{
		"simulator-admin entityresolution:CreateMatchingWorkflow *",
		"simulator-admin entityresolution:GenerateMatchId arn:aws:entityresolution:us-east-1:000000000000:matchingworkflow/again",
	}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorization calls: %v", h.policy.calls)
	}
}

func TestEntityResolutionLimitsAndPagination(t *testing.T) {
	h := newER(t)
	expect(t, h.schema("customers"), 200, "")
	for i := 0; i < 10; i++ {
		expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput(fmt.Sprintf("w%02d", i), erTableA)), 200, "")
	}
	over := h.rest("POST", "/matchingworkflows", erWorkflowInput("w10", erTableA))
	expect(t, over, 402, "ExceedsLimitException")
	if over.body["quotaName"] != "Matching workflows" || over.body["quotaValue"] == nil {
		t.Fatalf("quota members: %v", over.body)
	}
	// Another Region has its own quota.
	if r := h.call("ap-northeast-1", "POST", "/schemas", map[string]any{"schemaName": "customers", "mappedInputFields": erFields()}); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.raw)
	}
	expect(t, h.call("ap-northeast-1", "POST", "/matchingworkflows", erWorkflowInput("w10", erTableA)), 200, "")
	var seen []string
	token := ""
	for pages := 0; pages < 20; pages++ {
		path := "/matchingworkflows?maxResults=4"
		if token != "" {
			path += "&nextToken=" + token
		}
		page := h.rest("GET", path, nil)
		expect(t, page, 200, "")
		for _, item := range page.body["workflowSummaries"].([]any) {
			seen = append(seen, str(item.(map[string]any)["workflowName"]))
		}
		token, _ = page.body["nextToken"].(string)
		if token == "" {
			break
		}
	}
	if len(seen) != 10 || seen[0] != "w00" || seen[9] != "w09" {
		t.Fatalf("paged workflows: %v", seen)
	}
	expect(t, h.rest("GET", "/matchingworkflows?maxResults=26", nil), 400, "ValidationException")
	expect(t, h.rest("GET", "/matchingworkflows?maxResults=4&nextToken=forged", nil), 400, "ValidationException")
	// A token from one Region is not valid in another.
	first := h.rest("GET", "/matchingworkflows?maxResults=4", nil)
	expect(t, h.call("ap-northeast-1", "GET", "/matchingworkflows?maxResults=1&nextToken="+str(first.body["nextToken"]), nil), 400, "ValidationException")
	// Schema mappings reach their documented quota of 50.
	for i := 1; i < 50; i++ {
		expect(t, h.schema(fmt.Sprintf("s%02d", i)), 200, "")
	}
	schemaOver := h.schema("one-too-many")
	expect(t, schemaOver, 402, "ExceedsLimitException")
	if schemaOver.body["quotaName"] != "Schema mappings" || schemaOver.body["quotaValue"] == nil {
		t.Fatalf("schema quota members: %v", schemaOver.body)
	}
}

func TestEntityResolutionRegionsAreIsolated(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	expect(t, h.match("people", erTableA, "r1", map[string]any{"email": "a@example.com"}), 200, "")
	expect(t, h.call("ap-northeast-1", "GET", "/matchingworkflows/people", nil), 404, "ResourceNotFoundException")
	if items := h.call("ap-northeast-1", "GET", "/matchingworkflows", nil).body["workflowSummaries"].([]any); len(items) != 0 {
		t.Fatalf("workflows leaked across Regions: %v", items)
	}
	// A workflow needs a schema mapping of its own Region.
	expect(t, h.call("ap-northeast-1", "POST", "/matchingworkflows", erWorkflowInput("people", erTableA)), 400, "ValidationException")
	expect(t, h.call("ap-northeast-1", "POST", "/schemas", map[string]any{"schemaName": "customers", "mappedInputFields": erFields()}), 200, "")
	expect(t, h.call("ap-northeast-1", "POST", "/matchingworkflows", erWorkflowInput("people", erTableA)), 200, "")
	// Records of the same unique id in two Regions never meet.
	first, _, _ := erMatched(t, h.match("people", erTableA, "r1", map[string]any{"email": "a@example.com"}))
	body := map[string]any{"records": []any{map[string]any{"inputSourceARN": erTableA, "uniqueId": "r9", "recordAttributeMap": map[string]any{"email": "a@example.com"}}}}
	remote := h.call("ap-northeast-1", "POST", "/matchingworkflows/people/generateMatches", body)
	id, _, ids := erMatched(t, remote)
	if id == first || !reflect.DeepEqual(ids, []string{"r9"}) {
		t.Fatalf("records crossed Regions: %s %v", id, ids)
	}
	// hasWorkflows is Region-scoped too.
	expect(t, h.call("ap-northeast-1", "DELETE", "/matchingworkflows/people", nil), 200, "")
	if h.call("ap-northeast-1", "GET", "/schemas/customers", nil).body["hasWorkflows"] != false || h.rest("GET", "/schemas/customers", nil).body["hasWorkflows"] != true {
		t.Fatal("hasWorkflows ignored the Region")
	}
}

func TestEntityResolutionUnboundOperationsAreNotImplemented(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	calls := []struct{ method, path string }{
		{"POST", "/matchingworkflows/people/jobs"},
		{"GET", "/matchingworkflows/people/jobs"},
		{"GET", "/matchingworkflows/people/jobs/0123456789abcdef0123456789abcdef"},
		{"POST", "/matchingworkflows/people/matches"},
		{"DELETE", "/matchingworkflows/people/uniqueids"},
		{"GET", "/idmappingworkflows"},
		{"GET", "/idnamespaces"},
		{"GET", "/providerservices"},
	}
	before := h.count("aws_catalog_resources")
	for _, c := range calls {
		if r := h.rest(c.method, c.path, map[string]any{}); r.status != http.StatusNotImplemented || r.code() != "UnknownOperationException" {
			t.Fatalf("%s %s: %d %s", c.method, c.path, r.status, r.raw)
		}
	}
	if h.count("aws_catalog_resources") != before {
		t.Fatal("an unbound operation changed state")
	}
}

// Rows written by the previous release stored hasWorkflows on the schema
// mapping and had no workflow or record. They still load, and the member now
// follows the stored workflows.
func TestEntityResolutionReadsRowsOfThePreviousRelease(t *testing.T) {
	h := newER(t)
	expect(t, h.schema("customers"), 200, "")
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.hasWorkflows',json('false')) WHERE service='entityresolution'`); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(h.db, h.engine.cfg, []*Service{entityResolution})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if h.rest("GET", "/schemas/customers", nil).body["hasWorkflows"] != false {
		t.Fatal("a previous row was not readable")
	}
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("people", erTableA)), 200, "")
	if h.rest("GET", "/schemas/customers", nil).body["hasWorkflows"] != true {
		t.Fatal("a stored false hides a workflow")
	}
	// Start-up stores nothing of its own.
	fresh := newER(t)
	if n := fresh.count("aws_catalog_resources"); n != 0 {
		t.Fatalf("start-up stored %d rows", n)
	}
}

func TestEntityResolutionConcurrentSubmissionsKeepOneGroup(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.match("people", erTableA, fmt.Sprintf("c%02d", i), map[string]any{"email": "same@example.com"})
			statuses <- r.status
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 200 {
			t.Fatalf("concurrent submission answered %d", s)
		}
	}
	var groups int
	if err := h.db.QueryRow("SELECT count(DISTINCT match_id) FROM aws_er_records").Scan(&groups); err != nil || groups != 1 {
		t.Fatalf("%d groups for one email: %v", groups, err)
	}
	var records, seqs int
	if err := h.db.QueryRow("SELECT count(*), count(DISTINCT seq) FROM aws_er_records").Scan(&records, &seqs); err != nil || records != 40 || seqs != 40 {
		t.Fatalf("records %d, distinct sequence numbers %d: %v", records, seqs, err)
	}
	// Concurrent updates and deletes of one workflow never answer 500.
	var changes sync.WaitGroup
	results := make(chan int, 30)
	for i := 0; i < 30; i++ {
		changes.Add(1)
		go func() {
			defer changes.Done()
			switch i % 3 {
			case 0:
				results <- h.rest("PUT", "/matchingworkflows/people", erWorkflowInput("people", erTableA)).status
			case 1:
				results <- h.rest("GET", "/schemas/customers", nil).status
			default:
				results <- h.rest("DELETE", "/schemas/customers", nil).status
			}
		}()
	}
	changes.Wait()
	close(results)
	for s := range results {
		if s >= 500 {
			t.Fatalf("a concurrent change answered %d", s)
		}
	}
}

func TestEntityResolutionStorageFailuresChangeNothing(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	expect(t, h.match("people", erTableA, "r1", map[string]any{"email": "a@example.com"}), 200, "")
	if _, err := h.db.Exec("CREATE TRIGGER reject_record BEFORE INSERT ON aws_er_records BEGIN SELECT RAISE(ABORT, 'injected local failure'); END"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.match("people", erTableA, "r2", map[string]any{"email": "a@example.com"}), 500, "")
	if n := h.count("aws_er_records"); n != 1 {
		t.Fatalf("a failed insert left %d records", n)
	}
	if _, err := h.db.Exec("DROP TRIGGER reject_record"); err != nil {
		t.Fatal(err)
	}
	// A damaged stored record is reported and left alone.
	if _, err := h.db.Exec("UPDATE aws_er_records SET attrs='not json'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.match("people", erTableA, "r3", map[string]any{"email": "a@example.com"}), 500, "")
	var attrs string
	if err := h.db.QueryRow("SELECT attrs FROM aws_er_records").Scan(&attrs); err != nil || attrs != "not json" {
		t.Fatalf("damaged record changed: %q %v", attrs, err)
	}
}

func TestEntityResolutionHelpersHandleEdgeValues(t *testing.T) {
	if got := erNormalize(erField{kind: "NAME"}, "  Ada   LOVELACE "); got != "ada lovelace" {
		t.Fatalf("name: %q", got)
	}
	if got := erNormalize(erField{kind: "PHONE_NUMBER"}, "+1 (555) 010-0"); got != "15550100" {
		t.Fatalf("phone: %q", got)
	}
	if got := erNormalize(erField{kind: "EMAIL_ADDRESS", hashed: true}, " A "); got != " A " {
		t.Fatalf("hashed values are compared as given: %q", got)
	}
	if got := erNormalize(erField{kind: "STRING"}, " A "); got != " A " {
		t.Fatalf("other types are compared as given: %q", got)
	}
	if erMatchID("w", "s", "a") == erMatchID("w", "s", "b") || erMatchID("w", "s", "a") != erMatchID("w", "s", "a") {
		t.Fatal("match IDs must be deterministic and distinct")
	}
	if _, ok := erKeyValue(erSource{fields: map[string]erField{}}, map[string]string{"x": "1"}, "email"); ok {
		t.Fatal("a key the schema does not define has no value")
	}
	if _, _, err := erKeyField(map[string]erField{"a": {name: "a", matchKey: "k"}, "b": {name: "b", matchKey: "k"}}, "k"); err == nil {
		t.Fatal("ambiguous keys must be refused")
	}
	if _, ok := erKeyValue(erSource{fields: map[string]erField{"a": {name: "a", matchKey: "k"}}}, map[string]string{"a": ""}, "k"); ok {
		t.Fatal("an empty value never matches")
	}
}

// A record that bridges two groups gives the merged group the match ID of the
// group holding the earliest submitted record of all of them, not of the group
// whose matched record came first.
func TestEntityResolutionBridgeKeepsTheEarliestFounder(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	first, _, _ := erMatched(t, h.match("people", erTableA, "r1", map[string]any{"email": "a@example.com", "phone": "1"}))
	second, _, _ := erMatched(t, h.match("people", erTableA, "r2", map[string]any{"email": "b@example.com", "phone": "2"}))
	joined, _, _ := erMatched(t, h.match("people", erTableA, "r3", map[string]any{"email": "c@example.com", "phone": "1"}))
	if joined != first || second == first {
		t.Fatalf("setup: %s %s %s", first, second, joined)
	}
	// The latest record of the second group must not decide the merge either.
	if again, _, _ := erMatched(t, h.match("people", erTableA, "r4", map[string]any{"email": "d@example.com", "phone": "2"})); again != second {
		t.Fatalf("second group: %s", again)
	}
	bridged, rule, ids := erMatched(t, h.match("people", erTableA, "r5", map[string]any{"email": "c@example.com", "phone": "2"}))
	if bridged != first || rule != "by-email" || !reflect.DeepEqual(ids, []string{"r1", "r2", "r3", "r4", "r5"}) {
		t.Fatalf("bridge: %s (first founder %s, second %s) %q %v", bridged, first, second, rule, ids)
	}
	if n := h.count("aws_er_records"); n != 5 {
		t.Fatalf("records: %d", n)
	}
	// A record that matches a later group by the first rule and an earlier
	// one by the second rule still joins the earliest record's group.
	expect(t, h.rest("POST", "/matchingworkflows", erWorkflowInput("people2", erTableA)), 200, "")
	one, _, _ := erMatched(t, h.match("people2", erTableA, "r1", map[string]any{"email": "a@example.com", "phone": "1"}))
	two, _, _ := erMatched(t, h.match("people2", erTableA, "r2", map[string]any{"email": "b@example.com", "phone": "2"}))
	three, rule, ids := erMatched(t, h.match("people2", erTableA, "r3", map[string]any{"email": "b@example.com", "phone": "1"}))
	if three != one || two == one || rule != "by-email" || !reflect.DeepEqual(ids, []string{"r1", "r2", "r3"}) {
		t.Fatalf("first rule decided the merge: %s (r1 %s, r2 %s) %q %v", three, one, two, rule, ids)
	}
}

func TestEntityResolutionRoleArnIsNotRestrictedBeyondTheModel(t *testing.T) {
	h := newER(t)
	expect(t, h.schema("customers"), 200, "")
	in := erWorkflowInput("china", erTableA)
	in["roleArn"] = "arn:aws-cn:iam::123456789012:role/er"
	expect(t, h.rest("POST", "/matchingworkflows", in), 200, "")
	if got := h.rest("GET", "/matchingworkflows/china", nil); got.body["roleArn"] != in["roleArn"] {
		t.Fatalf("role: %v", got.body)
	}
}

func TestEntityResolutionReportsDamagedWorkflowRowsInsteadOfHidingThem(t *testing.T) {
	h := newER(t)
	expect(t, h.workflow("people"), 200, "")
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document='not json' WHERE kind='matchingWorkflow'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.rest("GET", "/schemas/customers", nil), 500, "")
	expect(t, h.rest("GET", "/schemas", nil), 500, "")
	// A write whose output has no hasWorkflows member never fails after commit.
	expect(t, h.schema("another"), 200, "")
	expect(t, h.rest("GET", "/schemas/another", nil), 500, "")
	var doc string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE kind='matchingWorkflow'").Scan(&doc); err != nil || doc != "not json" {
		t.Fatalf("damaged row changed: %q %v", doc, err)
	}
}
