package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// glueS3 is an in-memory stand-in for the local S3 store behind the hook.
// It records every access with its role and refuses what its rules say.
type glueS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	accesses []string
	maxima   []int
	denyRead map[string]bool
	denyPut  map[string]bool
}

func newGlueS3() *glueS3 {
	return &glueS3{objects: map[string][]byte{}, denyRead: map[string]bool{}, denyPut: map[string]bool{}}
}

func (g *glueS3) hook(_ context.Context, _ *sql.Tx, r GlueObjectRequest) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	path := r.Bucket + "/" + r.Key
	g.accesses = append(g.accesses, fmt.Sprintf("%s %v %s %s", r.Region, r.Write, r.Role, path))
	if !r.Write {
		g.maxima = append(g.maxima, r.Max)
	}
	if r.Write {
		if g.denyPut[r.Bucket] {
			return nil, &GlueObjectError{"Access denied writing " + path}
		}
		g.objects[path] = append([]byte(nil), r.Data...)
		return nil, nil
	}
	if g.denyRead[r.Bucket] {
		return nil, &GlueObjectError{"Access denied reading " + path}
	}
	data, ok := g.objects[path]
	if !ok || len(data) > r.Max {
		return nil, &GlueObjectError{"The object " + path + " does not exist"}
	}
	return data, nil
}

func (g *glueS3) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.accesses)
}

func (g *glueS3) written() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for path := range g.objects {
		if strings.HasPrefix(path, "out/") {
			out = append(out, path)
		}
	}
	return out
}

type glueRunHarness struct {
	*harness
	s3 *glueS3
}

func newGlueRunHarness(t *testing.T) *glueRunHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return glueRunHarnessOn(t, store.Database())
}

func glueRunHarnessOn(t *testing.T, db *sql.DB) *glueRunHarness {
	t.Helper()
	g := &glueRunHarness{s3: newGlueS3()}
	g.harness = &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: g.policy.authorize, Now: func() time.Time { return g.now }, GlueObject: g.s3.hook}, []*Service{glue})
	if err != nil {
		t.Fatal(err)
	}
	g.engine = engine
	return g
}

const glueCSV = "id,name,qty,note\n1,apple,3,\"red, sweet\"\n2,pear,2147483647,green\n3,fig,,\n"

// glueVisualJob links its nodes as AWS does: Inputs holds the upstream node's
// key in CodeGenConfigurationNodes (the node ID), which differs from its Name.
func glueVisualJob(role string) map[string]any {
	return map[string]any{"Name": "visual", "JobMode": "VISUAL", "Role": role,
		"Command":     map[string]any{"Name": "glueetl", "ScriptLocation": "s3://assets/scripts/visual.py"},
		"GlueVersion": "4.0", "WorkerType": "G.1X", "NumberOfWorkers": 2,
		"CodeGenConfigurationNodes": map[string]any{
			"node-1": map[string]any{"S3CsvSource": map[string]any{"Name": "Source", "Paths": []any{"s3://in/fruit.csv"},
				"QuoteChar": "quote", "Separator": "comma", "WithHeader": true}},
			"node-2": map[string]any{"ApplyMapping": map[string]any{"Name": "Map", "Inputs": []any{"node-1"}, "Mapping": []any{
				map[string]any{"FromPath": []any{"id"}, "FromType": "int", "ToKey": "fruit_id", "ToType": "long"},
				map[string]any{"FromPath": []any{"name"}, "FromType": "string", "ToKey": "label", "ToType": "string"},
				map[string]any{"FromPath": []any{"qty"}, "FromType": "int", "ToKey": "quantity", "ToType": "string"},
				map[string]any{"FromPath": []any{"note"}, "FromType": "string", "Dropped": true},
			}}},
			"node-3": map[string]any{"S3DirectTarget": map[string]any{"Name": "Target", "Inputs": []any{"node-2"}, "Path": "s3://out/fruit", "Format": "csv"}},
		}}
}

// glueMutate returns a deep copy of the job after change edits it.
func glueMutate(job map[string]any, change func(map[string]any)) map[string]any {
	data, _ := json.Marshal(job)
	var copy map[string]any
	_ = json.Unmarshal(data, &copy)
	change(copy)
	return copy
}

func glueNode(job map[string]any, id, kind string) map[string]any {
	return job["CodeGenConfigurationNodes"].(map[string]any)[id].(map[string]any)[kind].(map[string]any)
}

func (g *glueRunHarness) job(job map[string]any) {
	g.t.Helper()
	expect(g.t, g.json1("glue", "CreateJob", job), 200, "")
}

func (g *glueRunHarness) start(input map[string]any) reply {
	g.t.Helper()
	return g.json1("glue", "StartJobRun", input)
}

func (g *glueRunHarness) runCount() int {
	var n int
	if err := g.db.QueryRow("SELECT count(*) FROM glue_job_runs").Scan(&n); err != nil {
		g.t.Fatal(err)
	}
	return n
}

var glueRunID = regexp.MustCompile(`^jr_[0-9a-f]{64}$`)

func (g *glueRunHarness) startOK(name string) string {
	g.t.Helper()
	r := g.start(map[string]any{"JobName": name})
	expect(g.t, r, 200, "")
	id := str(r.body["JobRunId"])
	if !glueRunID.MatchString(id) {
		g.t.Fatalf("run id %q", id)
	}
	return id
}

func (g *glueRunHarness) run(job, id string) map[string]any {
	g.t.Helper()
	r := g.json1("glue", "GetJobRun", map[string]any{"JobName": job, "RunId": id})
	expect(g.t, r, 200, "")
	return r.body["JobRun"].(map[string]any)
}

func TestGlueJobRunTransformsOneCSVObject(t *testing.T) {
	g := newGlueRunHarness(t)
	g.s3.objects["in/fruit.csv"] = []byte(glueCSV)
	g.job(glueVisualJob("arn:aws:iam::000000000000:role/glue-role"))
	id := g.startOK("visual")
	run := g.run("visual", id)
	if run["JobRunState"] != "SUCCEEDED" || run["Id"] != id || run["JobName"] != "visual" || run["JobMode"] != "VISUAL" || run["ErrorMessage"] != nil {
		t.Fatalf("run %v", run)
	}
	if _, ok := run["StartedOn"].(json.Number); !ok {
		t.Fatalf("StartedOn must be epoch seconds, got %T %v", run["StartedOn"], run["StartedOn"])
	}
	if run["StartedOn"] != json.Number("1793966400.123") || run["CompletedOn"] != run["StartedOn"] || run["LastModifiedOn"] != run["StartedOn"] || run["ExecutionTime"] != json.Number("0") {
		t.Fatalf("times %v", run)
	}
	want := "fruit_id,label,quantity\n1,apple,3\n2,pear,2147483647\n3,fig,\n"
	key := "out/fruit/run-" + id + "-part-r-00000"
	if got := string(g.s3.objects[key]); got != want || len(g.s3.written()) != 1 {
		t.Fatalf("output %q written %v", got, g.s3.written())
	}
	if last := g.s3.accesses[len(g.s3.accesses)-1]; !strings.Contains(last, "us-east-1 true arn:aws:iam::000000000000:role/glue-role "+key) {
		t.Fatalf("access %v", g.s3.accesses)
	}
	if len(g.s3.maxima) != 1 || g.s3.maxima[0] != 1<<20 {
		t.Fatalf("source read limit %v", g.s3.maxima)
	}
	if g.s3.accesses[0] != "us-east-1 false arn:aws:iam::000000000000:role/glue-role in/fruit.csv" {
		t.Fatalf("read access %v", g.s3.accesses)
	}
}

// jsonIn sends one JSON-protocol operation signed for a Region.
func (h *harness) jsonIn(region, model, op string, input any) reply {
	h.t.Helper()
	b := h.binding(model)
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	return h.do(req)
}

// policyHarness replaces the harness authorizer with real policy documents
// evaluated by core.Evaluate, so Allow, implicit deny and explicit Deny all
// come from policy text.
func (g *glueRunHarness) usePolicy(t *testing.T, document string) {
	t.Helper()
	parsed, err := core.ParsePolicy([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	g.engine.cfg.Authorize = func(_ context.Context, _ string, action, resource string) (string, error) {
		return core.Evaluate(parsed, action, resource), nil
	}
}
