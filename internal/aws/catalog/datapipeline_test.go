package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"path/filepath"
)

// dpBridge is a deterministic stand-in for the trusted S3 and IAM bridge.
type dpBridge struct {
	mu      sync.Mutex
	roles   map[string]string // role name -> role id
	failure string
	copies  []DataPipelineCopyRequest
}

func (b *dpBridge) role(_ context.Context, _ *sql.Tx, name string) (DataPipelineRole, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id, ok := b.roles[name]
	if !ok {
		return DataPipelineRole{}, &DataPipelineProblem{Message: "Role " + name + " does not exist."}
	}
	return DataPipelineRole{Name: name, ARN: "arn:aws:iam::000000000000:role/" + name, ID: id}, nil
}

func (b *dpBridge) copy(_ context.Context, _ *sql.Tx, r DataPipelineCopyRequest) (DataPipelineCopyResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failure != "" {
		return DataPipelineCopyResult{}, &DataPipelineProblem{Message: b.failure}
	}
	b.copies = append(b.copies, r)
	return DataPipelineCopyResult{InputVersion: "in-1", OutputVersion: "out-1", Bytes: 3}, nil
}

type dpHarness struct {
	*harness
	bridge *dpBridge
	path   string
}

func newDPHarness(t *testing.T) *dpHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	d := &dpHarness{harness: h, bridge: &dpBridge{roles: map[string]string{"PipelineRole": "role-1"}}}
	d.open()
	return d
}

func (d *dpHarness) open() {
	engine, err := New(d.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: d.policy.authorize, Now: func() time.Time { return d.now },
		DataPipelineRole: d.bridge.role, DataPipelineCopy: d.bridge.copy}, []*Service{dataPipeline})
	if err != nil {
		d.t.Fatal(err)
	}
	d.engine = engine
}

func (d *dpHarness) in(region, op string, input any) reply {
	d.t.Helper()
	b := d.binding("datapipeline")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, b.signingName(), region)
	return d.do(req)
}

func (d *dpHarness) call(op string, input any) reply { return d.in("us-east-1", op, input) }

func (d *dpHarness) create(name string) string {
	r := d.call("CreatePipeline", map[string]any{"name": name, "uniqueId": name + "-u"})
	expect(d.t, r, 200, "")
	return r.body["pipelineId"].(string)
}

func sv(key, value string) map[string]any { return map[string]any{"key": key, "stringValue": value} }
func rv(key, value string) map[string]any { return map[string]any{"key": key, "refValue": value} }

func goodObjects() []any {
	return []any{
		map[string]any{"id": "Default", "name": "Default", "fields": []any{sv("scheduleType", "ondemand"), sv("role", "PipelineRole")}},
		map[string]any{"id": "In", "name": "In", "fields": []any{sv("type", "S3DataNode"), sv("filePath", "s3://src-bucket/in/data.csv"), sv("s3EncryptionType", "NONE"), rv("parent", "Default")}},
		map[string]any{"id": "Out", "name": "Out", "fields": []any{sv("type", "S3DataNode"), sv("filePath", "s3://dst-bucket/out/data.csv"), sv("s3EncryptionType", "NONE")}},
		map[string]any{"id": "Copy", "name": "Copy", "fields": []any{sv("type", "CopyActivity"), rv("input", "In"), rv("output", "Out"), sv("workerGroup", "local-copy")}},
	}
}

func (d *dpHarness) put(id string, objects []any) reply {
	return d.call("PutPipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": objects})
}

func (d *dpHarness) active(name string) string {
	id := d.create(name)
	expect(d.t, d.put(id, goodObjects()), 200, "")
	expect(d.t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	return id
}

func (d *dpHarness) state(id string) string {
	r := d.call("DescribePipelines", map[string]any{"pipelineIds": []any{id}})
	expect(d.t, r, 200, "")
	for _, f := range r.body["pipelineDescriptionList"].([]any)[0].(map[string]any)["fields"].([]any) {
		if f.(map[string]any)["key"] == "@pipelineState" {
			return f.(map[string]any)["stringValue"].(string)
		}
	}
	d.t.Fatal("no state")
	return ""
}

func (d *dpHarness) ids(id, sphere string, extra map[string]any) []string {
	in := map[string]any{"pipelineId": id, "sphere": sphere}
	for k, v := range extra {
		in[k] = v
	}
	r := d.call("QueryObjects", in)
	expect(d.t, r, 200, "")
	var out []string
	for _, v := range r.body["ids"].([]any) {
		out = append(out, v.(string))
	}
	return out
}

func (d *dpHarness) status(id, object string) string {
	r := d.call("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": []any{object}})
	expect(d.t, r, 200, "")
	for _, f := range r.body["pipelineObjects"].([]any)[0].(map[string]any)["fields"].([]any) {
		if f.(map[string]any)["key"] == "@status" {
			return f.(map[string]any)["stringValue"].(string)
		}
	}
	return ""
}

func TestDataPipelineValidationNamesEachProblemOnItsObject(t *testing.T) {
	d := newDPHarness(t)
	id := d.create("named")
	fields := func(o []any, i int) []any { return o[i].(map[string]any)["fields"].([]any) }
	set := func(o []any, i int, f []any) { o[i].(map[string]any)["fields"] = f }
	cases := map[string]struct {
		edit    func(o []any)
		object  string
		message string
	}{
		"field set twice": {func(o []any) { set(o, 1, append(fields(o, 1), sv("s3EncryptionType", "NONE"))) },
			"In", `Field "s3EncryptionType" is set more than once; this simulator accepts one value per field.`},
		"reference for a string": {func(o []any) { fields(o, 0)[0] = rv("scheduleType", "Default") },
			"Default", `Field "scheduleType" must be a string value, not a reference.`},
		"default renamed": {func(o []any) { o[0].(map[string]any)["name"] = "Settings" },
			"Default", `The Default object must be named "Default".`},
		"no role": {func(o []any) { set(o, 0, fields(o, 0)[:1]) },
			"Default", `Field "role" must name a local IAM role.`},
		"no type": {func(o []any) { set(o, 2, fields(o, 2)[1:]) },
			"Out", `Field "type" is required: only S3DataNode and CopyActivity objects are supported.`},
		"compression": {func(o []any) { set(o, 1, append(fields(o, 1), sv("compression", "gzip"))) },
			"In", `Field "compression" can only be "none" or omitted.`},
		"no file path": {func(o []any) { set(o, 2, []any{fields(o, 2)[0], fields(o, 2)[2]}) },
			"Out", `Field "filePath" is required.`},
		"no output": {func(o []any) { set(o, 3, []any{fields(o, 3)[0], fields(o, 3)[1], fields(o, 3)[3]}) },
			"Copy", `Field "output" is required.`},
		"input as a string": {func(o []any) { fields(o, 3)[1] = sv("input", "In") },
			"Copy", `Field "input" must be a reference to an S3DataNode.`},
		"input not a data node": {func(o []any) { fields(o, 3)[1] = rv("input", "Default") },
			"Copy", `Field "input" must refer to an S3DataNode; "Default" is not one.`},
	}
	for name, c := range cases {
		objects := goodObjects()
		c.edit(objects)
		r := d.call("ValidatePipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": objects})
		expect(t, r, 200, "")
		found := false
		for _, raw := range r.body["validationErrors"].([]any) {
			issue := raw.(map[string]any)
			for _, m := range issue["errors"].([]any) {
				found = found || issue["id"] == c.object && m == c.message
			}
		}
		if r.body["errored"] != true || !found {
			t.Errorf("%s: want %q on %s, got %s", name, c.message, c.object, r.raw)
		}
	}
	// "none" is the one compression the local copy accepts.
	plain := goodObjects()
	set(plain, 1, append(fields(plain, 1), sv("compression", "none")))
	if r := d.call("ValidatePipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": plain}); r.body["errored"] != false {
		t.Fatalf("compression none: %s", r.raw)
	}
	if got := d.call("GetPipelineDefinition", map[string]any{"pipelineId": id}); len(got.body["pipelineObjects"].([]any)) != 0 {
		t.Fatalf("validation stored a definition: %s", got.raw)
	}
}

func TestDataPipelineCreateIsIdempotentAndBounded(t *testing.T) {
	d := newDPHarness(t)
	a := d.create("one")
	again := d.call("CreatePipeline", map[string]any{"name": "one", "uniqueId": "one-u", "description": "ignored on replay"})
	expect(t, again, 200, "")
	if again.body["pipelineId"] != a || !strings.HasPrefix(a, "df-") {
		t.Fatalf("replay returned %v, first %s", again.body, a)
	}
	if b := d.call("CreatePipeline", map[string]any{"name": "one", "uniqueId": "other"}); b.body["pipelineId"] == a {
		t.Fatal("a different uniqueId must create a new pipeline")
	}
	var rows int
	d.db.QueryRow("SELECT count(*) FROM aws_dp_pipelines").Scan(&rows)
	if rows != 2 {
		t.Fatalf("rows = %d", rows)
	}
	tagged := d.call("CreatePipeline", map[string]any{"name": "t", "uniqueId": "t", "tags": []any{map[string]any{"key": "k", "value": "v"}}})
	expect(t, tagged, 400, "InvalidRequestException")
	expect(t, d.call("CreatePipeline", map[string]any{"name": "t"}), 400, "InvalidRequestException")
	for i := rows; i < dpMaxPipelines; i++ {
		d.create(fmt.Sprintf("fill-%d", i))
	}
	expect(t, d.call("CreatePipeline", map[string]any{"name": "over", "uniqueId": "over"}), 400, "InvalidRequestException")
	expect(t, d.in("ap-northeast-1", "CreatePipeline", map[string]any{"name": "other-region", "uniqueId": "x"}), 200, "")
	// A replay still succeeds at the limit.
	expect(t, d.call("CreatePipeline", map[string]any{"name": "one", "uniqueId": "one-u"}), 200, "")
}

func TestDataPipelineDefinitionValidation(t *testing.T) {
	d := newDPHarness(t)
	id := d.create("p")
	// Validation does not store.
	v := d.call("ValidatePipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": goodObjects()})
	expect(t, v, 200, "")
	if v.body["errored"] != false {
		t.Fatalf("good definition errored: %v", v.body)
	}
	if got := d.call("GetPipelineDefinition", map[string]any{"pipelineId": id}); len(got.body["pipelineObjects"].([]any)) != 0 {
		t.Fatalf("validate stored a definition: %v", got.body)
	}
	expect(t, d.put(id, goodObjects()), 200, "")
	got := d.call("GetPipelineDefinition", map[string]any{"pipelineId": id})
	if len(got.body["pipelineObjects"].([]any)) != 4 {
		t.Fatalf("definition: %v", got.body)
	}
	expect(t, d.call("GetPipelineDefinition", map[string]any{"pipelineId": id, "version": "active"}), 400, "InvalidRequestException")
	expect(t, d.call("GetPipelineDefinition", map[string]any{"pipelineId": id, "version": "newest"}), 400, "InvalidRequestException")

	mutate := func(edit func(o []any)) reply {
		o := goodObjects()
		edit(o)
		return d.put(id, o)
	}
	fields := func(o []any, i int) *[]any {
		f := o[i].(map[string]any)["fields"].([]any)
		o[i].(map[string]any)["fields"] = f
		return &f
	}
	_ = fields
	cases := map[string]func(o []any){
		"bad scheme":   func(o []any) { o[1].(map[string]any)["fields"].([]any)[1] = sv("filePath", "http://x/y") },
		"encryption":   func(o []any) { o[1].(map[string]any)["fields"].([]any)[2] = sv("s3EncryptionType", "SSE") },
		"role missing": func(o []any) { o[0].(map[string]any)["fields"].([]any)[1] = sv("role", "Gone") },
		"worker group": func(o []any) { o[3].(map[string]any)["fields"].([]any)[3] = sv("workerGroup", "other") },
		"unknown type": func(o []any) { o[3].(map[string]any)["fields"].([]any)[0] = sv("type", "ShellCommandActivity") },
		"dangling ref": func(o []any) { o[3].(map[string]any)["fields"].([]any)[1] = rv("input", "Nowhere") },
		"same node":    func(o []any) { o[3].(map[string]any)["fields"].([]any)[2] = rv("output", "In") },
		"extra field": func(o []any) {
			o[3].(map[string]any)["fields"] = append(o[3].(map[string]any)["fields"].([]any), sv("command", "rm"))
		},
		"schedule":     func(o []any) { o[0].(map[string]any)["fields"].([]any)[0] = sv("scheduleType", "cron") },
		"duplicate id": func(o []any) { o[2].(map[string]any)["id"] = "In" },
		"bad parent":   func(o []any) { o[1].(map[string]any)["fields"].([]any)[3] = rv("parent", "Out") },
		"same path": func(o []any) {
			o[2].(map[string]any)["fields"].([]any)[1] = sv("filePath", "s3://src-bucket/in/data.csv")
		},
		"folder path":    func(o []any) { o[2].(map[string]any)["fields"].([]any)[1] = sv("filePath", "s3://dst-bucket/out/") },
		"too many nodes": func(o []any) { o[0] = o[1] },
	}
	for name, edit := range cases {
		r := mutate(edit)
		expect(t, r, 200, "")
		if r.body["errored"] != true || len(r.body["validationErrors"].([]any)) == 0 {
			t.Errorf("%s: not reported: %v", name, r.body)
		}
	}
	// An errored definition is stored as latest and cannot be activated.
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 400, "InvalidRequestException")
	if d.state(id) != "PENDING" {
		t.Fatal("refused activation changed the state")
	}
	// Syntactic refusals store nothing.
	before := d.call("GetPipelineDefinition", map[string]any{"pipelineId": id}).raw
	both := goodObjects()
	both[1].(map[string]any)["fields"].([]any)[0] = map[string]any{"key": "type", "stringValue": "S3DataNode", "refValue": "Default"}
	expect(t, d.put(id, both), 400, "InvalidRequestException")
	neither := goodObjects()
	neither[1].(map[string]any)["fields"].([]any)[0] = map[string]any{"key": "type"}
	expect(t, d.put(id, neither), 400, "InvalidRequestException")
	empty := goodObjects()
	empty[1].(map[string]any)["fields"].([]any)[0] = sv("type", "")
	if r := d.put(id, empty); r.status != 200 || r.body["errored"] != true || !strings.Contains(r.raw, "empty string value") {
		t.Fatalf("empty value: %s", r.raw)
	}
	many := make([]any, 101)
	for i := range many {
		many[i] = map[string]any{"id": fmt.Sprint("o", i), "name": "n", "fields": []any{}}
	}
	if r := d.put(id, many); r.status != 200 || r.body["errored"] != true || !strings.Contains(r.raw, "at most 100 objects") || strings.Contains(r.raw, `"id"`) {
		t.Fatalf("over quota: %s", r.raw)
	}
	expect(t, d.call("PutPipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": goodObjects(), "parameterValues": []any{map[string]any{"id": "a", "stringValue": "b"}}}), 400, "InvalidRequestException")
	expect(t, d.call("PutPipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": goodObjects(), "parameterObjects": []any{map[string]any{"id": "a", "attributes": []any{}}}}), 400, "InvalidRequestException")
	expect(t, d.call("PutPipelineDefinition", map[string]any{"pipelineId": id}), 400, "InvalidRequestException")
	if after := d.call("GetPipelineDefinition", map[string]any{"pipelineId": id}).raw; after != before {
		t.Fatal("a refused PutPipelineDefinition changed the latest definition")
	}
	expect(t, d.call("PutPipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": []any{}}), 200, "")
	expect(t, d.put("df-UNKNOWN", goodObjects()), 400, "PipelineNotFoundException")
	// Oversized object and field count are validation errors.
	big := goodObjects()
	f := big[1].(map[string]any)["fields"].([]any)
	for i := 0; i < 50; i++ {
		f = append(f, sv(fmt.Sprint("k", i), "v"))
	}
	big[1].(map[string]any)["fields"] = f
	if r := d.put(id, big); r.body["errored"] != true {
		t.Fatalf("51+ fields accepted: %v", r.body)
	}
	huge := goodObjects()
	huge[1].(map[string]any)["fields"] = append(huge[1].(map[string]any)["fields"].([]any), sv("a", strings.Repeat("x", 10000)), sv("b", strings.Repeat("y", 6000)))
	if r := d.put(id, huge); r.body["errored"] != true {
		t.Fatalf("oversized object accepted: %v", r.body)
	}
}

func TestDataPipelineRunLifecycle(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("life")
	if d.state(id) != "SCHEDULED" {
		t.Fatalf("state %s", d.state(id))
	}
	if len(d.bridge.copies) != 0 {
		t.Fatal("copy ran before the run was due")
	}
	run := d.ids(id, "INSTANCE", nil)
	if len(run) != 1 || d.status(id, run[0]) != "SCHEDULED" || len(d.ids(id, "ATTEMPT", nil)) != 0 {
		t.Fatalf("instances %v", run)
	}
	if comps := d.ids(id, "COMPONENT", nil); len(comps) != 4 {
		t.Fatalf("components %v", comps)
	}
	if got := d.call("GetPipelineDefinition", map[string]any{"pipelineId": id, "version": "active"}); len(got.body["pipelineObjects"].([]any)) != 4 {
		t.Fatal("active definition missing")
	}
	d.now = d.now.Add(dpRunDelay)
	if st := d.status(id, run[0]); st != "FINISHED" {
		t.Fatalf("status %s", st)
	}
	if len(d.bridge.copies) != 1 || d.bridge.copies[0].InputKey != "in/data.csv" || d.bridge.copies[0].OutputBucket != "dst-bucket" || d.bridge.copies[0].RoleID != "role-1" {
		t.Fatalf("copies %+v", d.bridge.copies)
	}
	// Reading again does not copy again.
	d.status(id, run[0])
	attempts := d.ids(id, "ATTEMPT", nil)
	if len(d.bridge.copies) != 1 || len(attempts) != 1 || d.status(id, attempts[0]) != "FINISHED" {
		t.Fatalf("attempts %v", attempts)
	}
	if got := d.ids(id, "INSTANCE", map[string]any{"query": map[string]any{"selectors": []any{
		map[string]any{"fieldName": "@status", "operator": map[string]any{"type": "EQ", "values": []any{"FINISHED"}}},
		map[string]any{"fieldName": "@componentParent", "operator": map[string]any{"type": "REF_EQ", "values": []any{"Copy"}}}}}}); len(got) != 1 {
		t.Fatalf("query %v", got)
	}
	if got := d.ids(id, "INSTANCE", map[string]any{"query": map[string]any{"selectors": []any{map[string]any{"fieldName": "@status", "operator": map[string]any{"type": "EQ", "values": []any{"FAILED"}}}}}}); len(got) != 0 {
		t.Fatalf("query %v", got)
	}
	// A second period: activation after a long idle time runs again.
	d.now = d.now.Add(48 * time.Hour)
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	d.now = d.now.Add(48*time.Hour + dpRunDelay)
	if len(d.ids(id, "INSTANCE", nil)) != 2 || len(d.bridge.copies) != 2 || d.state(id) != "SCHEDULED" {
		t.Fatalf("second run: %d copies", len(d.bridge.copies))
	}

	// Cancel: a deactivate before the run is due cancels it and nothing is copied.
	c := d.active("cancel")
	d.call("DeactivatePipeline", map[string]any{"pipelineId": c})
	if d.state(c) != "INACTIVE" {
		t.Fatalf("state %s", d.state(c))
	}
	d.now = d.now.Add(time.Minute)
	if len(d.bridge.copies) != 2 || d.status(c, d.ids(c, "INSTANCE", nil)[0]) != "CANCELED" || len(d.ids(c, "ATTEMPT", nil)) != 0 {
		t.Fatal("canceled run executed")
	}
	// Reactivating a pending run cancels it and starts a new one.
	r := d.active("redo")
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": r, "startTimestamp": 1}), 200, "")
	runs := d.ids(r, "INSTANCE", nil)
	if len(runs) != 2 || d.status(r, runs[0]) != "CANCELED" || d.status(r, runs[1]) != "SCHEDULED" {
		t.Fatalf("runs %v", runs)
	}
	// cancelActive=false lets the pending run finish; the state is DEACTIVATING first.
	g := d.active("graceful")
	expect(t, d.call("DeactivatePipeline", map[string]any{"pipelineId": g, "cancelActive": false}), 200, "")
	d.now = d.now.Add(time.Hour)
	if d.state(g) != "INACTIVE" || len(d.ids(g, "ATTEMPT", nil)) != 1 {
		t.Fatalf("graceful state %s", d.state(g))
	}
	g2 := d.active("graceful2")
	expect(t, d.call("DeactivatePipeline", map[string]any{"pipelineId": g2, "cancelActive": false}), 200, "")
	if d.state(g2) != "DEACTIVATING" {
		t.Fatalf("state %s", d.state(g2))
	}
	expect(t, d.call("DeactivatePipeline", map[string]any{"pipelineId": g2}), 200, "")
	if d.state(g2) != "INACTIVE" {
		t.Fatalf("state %s", d.state(g2))
	}
	expect(t, d.call("DeactivatePipeline", map[string]any{"pipelineId": g2}), 200, "")
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": g2}), 200, "")
	if d.state(g2) != "SCHEDULED" {
		t.Fatal("not reactivated")
	}
	never := d.create("never")
	expect(t, d.call("DeactivatePipeline", map[string]any{"pipelineId": never}), 400, "InvalidRequestException")
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": never}), 400, "InvalidRequestException")

	// Delete removes everything, including runs, and the pair is reusable.
	expect(t, d.call("DeletePipeline", map[string]any{"pipelineId": id}), 200, "")
	expect(t, d.call("DeletePipeline", map[string]any{"pipelineId": id}), 400, "PipelineNotFoundException")
	expect(t, d.call("DescribePipelines", map[string]any{"pipelineIds": []any{id}}), 400, "PipelineNotFoundException")
	var left int
	d.db.QueryRow("SELECT count(*) FROM aws_dp_runs WHERE pipeline NOT IN (SELECT seq FROM aws_dp_pipelines)").Scan(&left)
	if left != 0 {
		t.Fatal("runs outlived the pipeline")
	}
}

func TestDataPipelineFailedRunKeepsReason(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("fail")
	d.bridge.failure = "The input object does not exist."
	d.now = d.now.Add(time.Minute)
	attempt := d.ids(id, "ATTEMPT", nil)
	if len(attempt) != 1 {
		t.Fatalf("attempts %v", attempt)
	}
	r := d.call("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": []any{attempt[0]}})
	text := r.raw
	if !strings.Contains(text, "The input object does not exist.") || !strings.Contains(text, `"FAILED"`) {
		t.Fatalf("attempt %s", text)
	}
	if d.state(id) != "SCHEDULED" {
		t.Fatal("a failed run must leave an on-demand pipeline activatable")
	}
	d.bridge.failure = ""
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	d.now = d.now.Add(time.Minute)
	if len(d.ids(id, "INSTANCE", map[string]any{"query": map[string]any{"selectors": []any{map[string]any{"fieldName": "@status", "operator": map[string]any{"type": "EQ", "values": []any{"FINISHED"}}}}}})) != 1 {
		t.Fatal("retry did not finish")
	}
	// A role removed after activation fails the activation up front.
	delete(d.bridge.roles, "PipelineRole")
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 400, "InvalidRequestException")
}

func TestDataPipelineQueriesAreBoundedAndPaged(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("q")
	for i := 0; i < 3; i++ {
		expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
		d.now = d.now.Add(time.Minute)
	}
	first := d.call("QueryObjects", map[string]any{"pipelineId": id, "sphere": "INSTANCE", "limit": 2})
	expect(t, first, 200, "")
	if first.body["hasMoreResults"] != true || len(first.body["ids"].([]any)) != 2 {
		t.Fatalf("first page %v", first.body)
	}
	second := d.call("QueryObjects", map[string]any{"pipelineId": id, "sphere": "INSTANCE", "limit": 2, "marker": first.body["marker"]})
	expect(t, second, 200, "")
	if len(second.body["ids"].([]any)) != 2 || second.body["hasMoreResults"] != false || second.body["marker"] != nil {
		t.Fatalf("second page %v", second.body)
	}
	// A marker is bound to its pipeline, sphere and query.
	other := d.active("other")
	expect(t, d.call("QueryObjects", map[string]any{"pipelineId": other, "sphere": "INSTANCE", "limit": 2, "marker": first.body["marker"]}), 400, "InvalidRequestException")
	expect(t, d.call("QueryObjects", map[string]any{"pipelineId": id, "sphere": "ATTEMPT", "limit": 2, "marker": first.body["marker"]}), 400, "InvalidRequestException")
	expect(t, d.call("QueryObjects", map[string]any{"pipelineId": id, "sphere": "INSTANCE", "limit": 2, "marker": "x"}), 400, "InvalidRequestException")
	expect(t, d.in("ap-northeast-1", "QueryObjects", map[string]any{"pipelineId": id, "sphere": "INSTANCE", "limit": 2, "marker": first.body["marker"]}), 400, "InvalidRequestException")
	bad := []map[string]any{
		{"sphere": "PIPELINE"},
		{"sphere": "INSTANCE", "limit": 0},
		{"sphere": "INSTANCE", "query": map[string]any{"selectors": []any{map[string]any{"fieldName": "@status", "operator": map[string]any{"type": "LE", "values": []any{"x"}}}}}},
		{"sphere": "INSTANCE", "query": map[string]any{"selectors": []any{map[string]any{"fieldName": "@scheduledStartTime", "operator": map[string]any{"type": "EQ", "values": []any{"x"}}}}}},
		{"sphere": "INSTANCE", "query": map[string]any{"selectors": []any{map[string]any{"fieldName": "name", "operator": map[string]any{"type": "EQ", "values": []any{"a", "b"}}}}}},
	}
	for i, in := range bad {
		in["pipelineId"] = id
		expect(t, d.call("QueryObjects", in), 400, "InvalidRequestException")
		_ = i
	}
	many := make([]any, 11)
	for i := range many {
		many[i] = map[string]any{"fieldName": "name", "operator": map[string]any{"type": "EQ", "values": []any{"x"}}}
	}
	expect(t, d.call("QueryObjects", map[string]any{"pipelineId": id, "sphere": "COMPONENT", "query": map[string]any{"selectors": many}}), 400, "InvalidRequestException")
	// DescribeObjects limits.
	ids := make([]any, 26)
	for i := range ids {
		ids[i] = "Copy"
	}
	expect(t, d.call("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": ids}), 400, "InvalidRequestException")
	expect(t, d.call("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": []any{"nope"}}), 400, "InvalidRequestException")
	expect(t, d.call("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": []any{"Copy"}, "marker": "x"}), 400, "InvalidRequestException")
	r := d.call("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": []any{"Copy"}, "evaluateExpressions": true})
	expect(t, r, 200, "")
	if !strings.Contains(r.raw, `"COMPONENT"`) {
		t.Fatalf("component %s", r.raw)
	}
	ids = make([]any, 26)
	for i := range ids {
		ids[i] = id
	}
	expect(t, d.call("DescribePipelines", map[string]any{"pipelineIds": ids}), 400, "InvalidRequestException")
}

func TestDataPipelineListPagesAndRegions(t *testing.T) {
	d := newDPHarness(t)
	for i := 0; i < 30; i++ {
		d.create(fmt.Sprintf("p%02d", i))
	}
	d.in("ap-northeast-1", "CreatePipeline", map[string]any{"name": "tokyo", "uniqueId": "t"})
	first := d.call("ListPipelines", map[string]any{})
	expect(t, first, 200, "")
	if len(first.body["pipelineIdList"].([]any)) != 25 || first.body["hasMoreResults"] != true {
		t.Fatalf("first page %v", first.body)
	}
	second := d.call("ListPipelines", map[string]any{"marker": first.body["marker"]})
	if len(second.body["pipelineIdList"].([]any)) != 5 || second.body["hasMoreResults"] != false {
		t.Fatalf("second page %v", second.body)
	}
	expect(t, d.call("ListPipelines", map[string]any{"marker": "bogus"}), 400, "InvalidRequestException")
	expect(t, d.in("ap-northeast-1", "ListPipelines", map[string]any{"marker": first.body["marker"]}), 400, "InvalidRequestException")
	tokyo := d.in("ap-northeast-1", "ListPipelines", map[string]any{})
	if len(tokyo.body["pipelineIdList"].([]any)) != 1 {
		t.Fatalf("regions are not isolated: %v", tokyo.body)
	}
	id := first.body["pipelineIdList"].([]any)[0].(map[string]any)["id"].(string)
	expect(t, d.in("ap-northeast-1", "DescribePipelines", map[string]any{"pipelineIds": []any{id}}), 400, "PipelineNotFoundException")
	expect(t, d.in("ap-northeast-1", "DeletePipeline", map[string]any{"pipelineId": id}), 400, "PipelineNotFoundException")
}

func TestDataPipelineAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("auth")
	arn := "arn:aws:datapipeline:us-east-1:000000000000:pipeline/" + id
	ops := map[string]map[string]any{
		"PutPipelineDefinition":      {"pipelineId": id, "pipelineObjects": []any{}},
		"ValidatePipelineDefinition": {"pipelineId": id, "pipelineObjects": goodObjects()},
		"GetPipelineDefinition":      {"pipelineId": id},
		"DescribePipelines":          {"pipelineIds": []any{id}},
		"ActivatePipeline":           {"pipelineId": id},
		"DeactivatePipeline":         {"pipelineId": id},
		"QueryObjects":               {"pipelineId": id, "sphere": "INSTANCE"},
		"DescribeObjects":            {"pipelineId": id, "objectIds": []any{"Copy"}},
		"DeletePipeline":             {"pipelineId": id},
	}
	before := d.dump()
	for op, in := range ops {
		d.policy.deny["datapipeline:"+op+" "+arn] = true
		r := d.call(op, in)
		expect(t, r, 403, "AccessDeniedException")
		// The same refusal for a pipeline that does not exist: no disclosure.
		d.policy.deny["datapipeline:"+op+" arn:aws:datapipeline:us-east-1:000000000000:pipeline/df-NOPE"] = true
		in2 := map[string]any{}
		for k, v := range in {
			in2[k] = v
		}
		if _, ok := in2["pipelineIds"]; ok {
			in2["pipelineIds"] = []any{"df-NOPE"}
		} else {
			in2["pipelineId"] = "df-NOPE"
		}
		expect(t, d.call(op, in2), 403, "AccessDeniedException")
	}
	if d.dump() != before {
		t.Fatal("a refused call changed state")
	}
	for _, op := range []string{"CreatePipeline", "ListPipelines"} {
		d.policy.deny["datapipeline:"+op+" *"] = true
	}
	expect(t, d.call("CreatePipeline", map[string]any{"name": "n", "uniqueId": "n"}), 403, "AccessDeniedException")
	expect(t, d.call("ListPipelines", map[string]any{}), 403, "AccessDeniedException")
	if d.dump() != before {
		t.Fatal("a refused call changed state")
	}
}

func (d *dpHarness) dump() string {
	var out []string
	for _, q := range []string{"SELECT group_concat(id||name||coalesce(latest,'')||coalesce(active,'')||activated||deactivated) FROM aws_dp_pipelines", "SELECT group_concat(no||state||due_ms) FROM aws_dp_runs"} {
		var s sql.NullString
		if err := d.db.QueryRow(q).Scan(&s); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, s.String)
	}
	return strings.Join(out, "|")
}

func TestDataPipelineSurvivesRestartAndRefusesUnboundOperations(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("restart")
	d.open() // a new engine over the same database
	if d.state(id) != "SCHEDULED" {
		t.Fatal("state lost over restart")
	}
	d.now = d.now.Add(time.Minute)
	if len(d.ids(id, "ATTEMPT", nil)) != 1 || len(d.bridge.copies) != 1 {
		t.Fatal("run lost over restart")
	}
	for _, op := range []string{"AddTags", "RemoveTags", "PollForTask", "SetStatus", "EvaluateExpression", "ReportTaskProgress"} {
		r := d.call(op, map[string]any{})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Errorf("%s: %d %s", op, r.status, r.code())
		}
	}
}

func TestDataPipelineConcurrentReadsRunOnce(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("race")
	d.now = d.now.Add(time.Minute)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r reply
			switch i % 3 {
			case 0:
				r = d.call("DescribePipelines", map[string]any{"pipelineIds": []any{id}})
			case 1:
				r = d.call("QueryObjects", map[string]any{"pipelineId": id, "sphere": "INSTANCE"})
			default:
				r = d.call("ActivatePipeline", map[string]any{"pipelineId": id})
			}
			if r.status >= 500 {
				t.Errorf("status %d: %s", r.status, r.raw)
			}
		}(i)
	}
	wg.Wait()
	var running int
	d.db.QueryRow("SELECT count(*) FROM aws_dp_runs WHERE state='FINISHED'").Scan(&running)
	if running < 1 || len(d.bridge.copies) != running {
		t.Fatalf("finished %d copies %d", running, len(d.bridge.copies))
	}
}

func TestDataPipelineRunHistoryIsBounded(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("history")
	for i := 1; i < dpMaxRuns; i++ {
		expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	}
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 400, "InvalidRequestException")
	if got := len(d.ids(id, "INSTANCE", map[string]any{"limit": 1000})); got != dpMaxRuns {
		t.Fatalf("history %d", got)
	}
}

func TestDataPipelineWithoutBridgeCannotActivate(t *testing.T) {
	d := newDPHarness(t)
	d.bridge.roles = map[string]string{}
	id := d.create("nobridge")
	r := d.put(id, goodObjects())
	if r.body["errored"] != true {
		t.Fatalf("missing role accepted: %v", r.body)
	}
	engine, err := New(d.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: d.policy.authorize, Now: func() time.Time { return d.now }}, []*Service{dataPipeline})
	if err != nil {
		t.Fatal(err)
	}
	d.engine = engine
	r = d.put(id, goodObjects())
	if r.body["errored"] != true || !strings.Contains(r.raw, "no local IAM role store") {
		t.Fatalf("bridge-less validation: %s", r.raw)
	}
	// With roles back and no copy bridge, a run fails instead of succeeding.
	d.bridge.roles = map[string]string{"PipelineRole": "role-1"}
	engine, _ = New(d.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: d.policy.authorize, Now: func() time.Time { return d.now }, DataPipelineRole: d.bridge.role}, []*Service{dataPipeline})
	d.engine = engine
	expect(t, d.put(id, goodObjects()), 200, "")
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	d.now = d.now.Add(time.Minute)
	if len(d.ids(id, "ATTEMPT", nil)) != 1 {
		t.Fatal("run did not fail visibly")
	}
	var state string
	d.db.QueryRow("SELECT state FROM aws_dp_runs").Scan(&state)
	if state != "FAILED" {
		t.Fatalf("state %s", state)
	}
}

func TestDataPipelineStructureHelpers(t *testing.T) {
	if _, ok := dpPlanOf(nil); ok {
		t.Fatal("empty definition planned")
	}
	objects, _, err := parseDPObjects(goodObjects())
	if err != nil {
		t.Fatal(err)
	}
	plan, ok := dpPlanOf(objects)
	if !ok || plan.InputBucket != "src-bucket" || plan.OutputKey != "out/data.csv" || plan.Activity != "Copy" {
		t.Fatalf("plan %+v", plan)
	}
	// Unreferenced node.
	extra := append(objects, dpObject{ID: "Third", Name: "Third", Fields: []dpField{dpStr("type", "S3DataNode"), dpStr("filePath", "s3://a-bucket/k"), dpStr("s3EncryptionType", "NONE")}})
	if issues, _ := dpCheckStructure(extra); len(issues) == 0 {
		t.Fatal("three nodes accepted")
	}
	noDefault := objects[1:]
	if issues, _ := dpCheckStructure(noDefault); len(issues) == 0 {
		t.Fatal("missing Default accepted")
	}
	if _, _, err := parseDPObjects([]any{map[string]any{"id": "a", "name": "a", "fields": []any{map[string]any{"key": "k"}}}}); err == nil {
		t.Fatal("empty field accepted")
	}
}

// dpOn serves the Data Pipeline engine over a given database and clock and
// reports a storage failure (HTTP 500) as an error, as the fault sweeps need.
func dpOn(t *testing.T, db *sql.DB, now *time.Time) func(op string, input any) (reply, error) {
	t.Helper()
	bridge := &dpBridge{roles: map[string]string{"PipelineRole": "role-1"}}
	pol := &policy{deny: map[string]bool{}}
	engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: pol.authorize, Now: func() time.Time { return *now }, DataPipelineRole: bridge.role, DataPipelineCopy: bridge.copy}, []*Service{dataPipeline})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, db: db, engine: engine, policy: pol}
	d := &dpHarness{harness: h, bridge: bridge}
	return func(op string, input any) (reply, error) {
		r := d.call(op, input)
		if r.status >= 500 {
			return r, fmt.Errorf("%s: %d %s", op, r.status, r.raw)
		}
		if r.status != 200 {
			t.Fatalf("%s: unexpected %d %s", op, r.status, r.raw)
		}
		return r, nil
	}
}

func TestDataPipelineStorageFailuresAreReportedAndAtomic(t *testing.T) {
	prepare := func(activate bool) func(t *testing.T, db *sql.DB) (func(string, any) (reply, error), string, *time.Time) {
		return func(t *testing.T, db *sql.DB) (func(string, any) (reply, error), string, *time.Time) {
			now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			call := dpOn(t, db, &now)
			r, err := call("CreatePipeline", map[string]any{"name": "p", "uniqueId": "u"})
			if err != nil {
				t.Fatal(err)
			}
			id := r.body["pipelineId"].(string)
			if _, err = call("PutPipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": goodObjects()}); err != nil {
				t.Fatal(err)
			}
			if activate {
				if _, err = call("ActivatePipeline", map[string]any{"pipelineId": id}); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute)
			}
			return call, id, &now
		}
	}
	cases := map[string]struct {
		activate bool
		run      func(call func(string, any) (reply, error), id string) error
	}{
		"create": {false, func(c func(string, any) (reply, error), id string) error {
			_, err := c("CreatePipeline", map[string]any{"name": "q", "uniqueId": "v"})
			return err
		}},
		"put": {false, func(c func(string, any) (reply, error), id string) error {
			_, err := c("PutPipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": goodObjects()})
			return err
		}},
		"validate": {false, func(c func(string, any) (reply, error), id string) error {
			_, err := c("ValidatePipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": goodObjects()})
			return err
		}},
		"get": {false, func(c func(string, any) (reply, error), id string) error {
			_, err := c("GetPipelineDefinition", map[string]any{"pipelineId": id})
			return err
		}},
		"list": {false, func(c func(string, any) (reply, error), id string) error {
			_, err := c("ListPipelines", map[string]any{})
			return err
		}},
		"activate": {false, func(c func(string, any) (reply, error), id string) error {
			_, err := c("ActivatePipeline", map[string]any{"pipelineId": id})
			return err
		}},
		"deactivate": {true, func(c func(string, any) (reply, error), id string) error {
			_, err := c("DeactivatePipeline", map[string]any{"pipelineId": id})
			return err
		}},
		"delete": {true, func(c func(string, any) (reply, error), id string) error {
			_, err := c("DeletePipeline", map[string]any{"pipelineId": id})
			return err
		}},
		"describe pipelines settles the due run": {true, func(c func(string, any) (reply, error), id string) error {
			_, err := c("DescribePipelines", map[string]any{"pipelineIds": []any{id}})
			return err
		}},
		"query settles the due run": {true, func(c func(string, any) (reply, error), id string) error {
			_, err := c("QueryObjects", map[string]any{"pipelineId": id, "sphere": "ATTEMPT"})
			return err
		}},
		"describe objects settles the due run": {true, func(c func(string, any) (reply, error), id string) error {
			_, err := c("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": []any{"Copy", "@Copy_run1"}})
			return err
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				call, id, _ := prepare(tc.activate)(t, db)
				return func(context.Context) error { return tc.run(call, id) }
			})
		})
	}
}

func TestDataPipelineDamagedStoredRowsAreReportedNotGuessed(t *testing.T) {
	for name, statement := range map[string]string{
		"latest definition": "UPDATE aws_dp_pipelines SET latest='not json'",
		"active definition": "UPDATE aws_dp_pipelines SET active='not json'",
		"run definition":    "UPDATE aws_dp_runs SET definition='not json'",
		"invalid run":       "UPDATE aws_dp_runs SET definition='[]'",
	} {
		t.Run(name, func(t *testing.T) {
			d := newDPHarness(t)
			id := d.active("damaged")
			inject(t, d.db, statement)
			before := d.dump()
			d.now = d.now.Add(time.Minute)
			r := d.call("DescribeObjects", map[string]any{"pipelineId": id, "objectIds": []any{"Copy"}})
			if r.status != 500 {
				t.Fatalf("status %d: %s", r.status, r.raw)
			}
			if d.dump() != before {
				t.Fatal("a damaged row was changed")
			}
		})
	}
}

func TestDataPipelineProblemReadsAsItsMessage(t *testing.T) {
	var err error = &DataPipelineProblem{Message: "reason"}
	if err.Error() != "reason" {
		t.Fatal(err)
	}
}

func TestDataPipelinePassRoleIsCheckedBeforeAnyWrite(t *testing.T) {
	d := newDPHarness(t)
	id := d.create("pass")
	arn := "arn:aws:iam::000000000000:role/PipelineRole"
	d.policy.deny["iam:PassRole "+arn] = true
	before := d.dump()
	expect(t, d.put(id, goodObjects()), 403, "AccessDeniedException")
	if d.dump() != before {
		t.Fatal("a refused PutPipelineDefinition stored something")
	}
	// A definition that is not saved needs no PassRole: validation stores nothing.
	r := d.call("ValidatePipelineDefinition", map[string]any{"pipelineId": id, "pipelineObjects": goodObjects()})
	expect(t, r, 200, "")
	delete(d.policy.deny, "iam:PassRole "+arn)
	expect(t, d.put(id, goodObjects()), 200, "")
	d.policy.deny["iam:PassRole "+arn] = true
	before = d.dump()
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 403, "AccessDeniedException")
	if d.dump() != before {
		t.Fatal("a refused ActivatePipeline recorded a run")
	}
	delete(d.policy.deny, "iam:PassRole "+arn)
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	// An unrelated denial does not matter, a denial on the named role does.
	d.policy.deny["iam:PassRole arn:aws:iam::000000000000:role/Other"] = true
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	checked := false
	for _, call := range d.policy.calls {
		checked = checked || strings.HasSuffix(call, "iam:PassRole "+arn)
	}
	if !checked {
		t.Fatal("iam:PassRole was never evaluated on the role ARN")
	}
}

func TestDataPipelineActivateRefusesADefinitionReplacedAfterItsPassRoleCheck(t *testing.T) {
	// ActivatePipeline checks iam:PassRole on the role of the definition it
	// reads before its transaction. A definition stored between that check and
	// the transaction names a role this request never checked, so activation
	// is refused with nothing activated instead of running the new definition.
	d := newDPHarness(t)
	d.bridge.roles["OtherRole"] = "role-2"
	id := d.create("replaced")
	expect(t, d.put(id, goodObjects()), 200, "")
	other := goodObjects()
	other[0] = map[string]any{"id": "Default", "name": "Default", "fields": []any{sv("scheduleType", "ondemand"), sv("role", "OtherRole")}}
	before := d.state(id)
	replaced := false
	d.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if !replaced && action == "iam:PassRole" && resource == "arn:aws:iam::000000000000:role/PipelineRole" {
			replaced = true
			expect(t, d.put(id, other), 200, "")
		}
		return d.policy.authorize(ctx, principal, action, resource)
	}
	r := d.call("ActivatePipeline", map[string]any{"pipelineId": id})
	expect(t, r, 400, "InvalidRequestException")
	if !replaced || !strings.Contains(r.raw, "changed while it was being activated") {
		t.Fatalf("replaced %v: %s", replaced, r.raw)
	}
	var latest, active string
	var activated, runs int
	if err := d.db.QueryRow("SELECT latest, coalesce(active,''), activated FROM aws_dp_pipelines WHERE id=?", id).Scan(&latest, &active, &activated); err != nil {
		t.Fatal(err)
	}
	if err := d.db.QueryRow("SELECT count(*) FROM aws_dp_runs").Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(latest, "OtherRole") || active != "" || activated != 0 || runs != 0 || d.state(id) != before {
		t.Fatalf("latest %q active %q activated %d runs %d state %s", latest, active, activated, runs, d.state(id))
	}
	d.now = d.now.Add(dpRunDelay)
	if d.state(id) != before || len(d.bridge.copies) != 0 {
		t.Fatalf("state %s copies %+v", d.state(id), d.bridge.copies)
	}
	// A retry checks the role of the definition it activates.
	d.policy.calls = nil
	expect(t, d.call("ActivatePipeline", map[string]any{"pipelineId": id}), 200, "")
	if !slices.Contains(d.policy.calls, "simulator-admin iam:PassRole arn:aws:iam::000000000000:role/OtherRole") {
		t.Fatalf("calls %v", d.policy.calls)
	}
}

func TestDataPipelineDeleteSettlesADueRunAndReadsDoNotClaimTo(t *testing.T) {
	d := newDPHarness(t)
	id := d.active("settle")
	d.now = d.now.Add(time.Minute)
	expect(t, d.call("GetPipelineDefinition", map[string]any{"pipelineId": id}), 200, "")
	expect(t, d.call("ListPipelines", map[string]any{}), 200, "")
	if len(d.bridge.copies) != 0 {
		t.Fatal("GetPipelineDefinition or ListPipelines ran the copy")
	}
	expect(t, d.call("DeletePipeline", map[string]any{"pipelineId": id}), 200, "")
	if len(d.bridge.copies) != 1 {
		t.Fatalf("a due run was dropped by DeletePipeline: %d copies", len(d.bridge.copies))
	}
}

func TestDataPipelineDescribeWithoutIdsIsAuthorizedThenRefused(t *testing.T) {
	d := newDPHarness(t)
	expect(t, d.call("DescribePipelines", map[string]any{"pipelineIds": []any{}}), 400, "InvalidRequestException")
	d.policy.deny["datapipeline:DescribePipelines"] = true
	expect(t, d.call("DescribePipelines", map[string]any{"pipelineIds": []any{}}), 403, "AccessDeniedException")
}

func TestDataPipelineIdentifiersAreBoundedAtTheReferenceLimit(t *testing.T) {
	d := newDPHarness(t)
	id := d.create("long")
	o := goodObjects()
	o[1].(map[string]any)["id"] = strings.Repeat("x", 257)
	if r := d.put(id, o); r.body["errored"] != true || !strings.Contains(r.raw, "at most 256 bytes") {
		t.Fatalf("long identifier: %s", r.raw)
	}
	o = goodObjects()
	o[1].(map[string]any)["id"] = strings.Repeat("x", 256)
	o[3].(map[string]any)["fields"].([]any)[1] = rv("input", strings.Repeat("x", 256))
	if r := d.put(id, o); r.body["errored"] != false {
		t.Fatalf("256-byte identifier refused: %s", r.raw)
	}
}
