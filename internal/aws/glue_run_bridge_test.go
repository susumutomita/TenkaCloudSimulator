package aws

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// glueStack is the Glue service over the real S3 and IAM tables: StartJobRun
// reaches S3 through LocalGlueObject, the bridge the server binds, and the
// tests read the result back through the S3 handler.
type glueStack struct {
	t      *testing.T
	engine *catalog.Engine
	db     *sql.DB
	s3     *S3Store
	wire   *Gateway
}

const glueStackCSV = "id,name\n1,apple\n2,pear\n"

// The object name the run appends to the target prefix: "run-", a run ID of
// "jr_" and 64 hexadecimal digits, and "-part-r-00000".
const glueStackObjectName = 4 + 3 + 64 + 13

func newGlueStack(t *testing.T) *glueStack {
	t.Helper()
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	st := &glueStack{t: t, db: state.Database(), s3: s3, wire: &Gateway{Store: state, S3: s3}}
	cfg := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }, GlueObject: LocalGlueObject,
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "glue" {
			services = append(services, svc)
		}
	}
	if st.engine, err = catalog.New(state.Database(), cfg, services); err != nil {
		t.Fatal(err)
	}
	role, err := iam.Create(t.Context(), "glue-role", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"glue.amazonaws.com"}}]}`, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	if err = iam.PutPolicy(t.Context(), role.RoleName, "lake", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::versions-test/*"}]}`); err != nil {
		t.Fatal(err)
	}
	if _, err = s3.Put("versions-test", "in/fruit.csv", "text/csv", []byte(glueStackCSV), "", ""); err != nil {
		t.Fatal(err)
	}
	return st
}

func (st *glueStack) call(op string, input any) (int, map[string]any) {
	st.t.Helper()
	raw, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "AWSGlue."+op)
	req.Header.Set("X-Simulator-Region", "us-east-1")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIM/20261201/us-east-1/glue/aws4_request, SignedHeaders=host, Signature=0")
	w := httptest.NewRecorder()
	st.engine.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

// job stores a runnable visual job that writes under the target path.
func (st *glueStack) job(name, target string) {
	st.t.Helper()
	code, body := st.call("CreateJob", map[string]any{"Name": name, "JobMode": "VISUAL", "Role": "arn:aws:iam::000000000000:role/glue-role",
		"Command": map[string]any{"Name": "glueetl", "ScriptLocation": "s3://versions-test/scripts/" + name + ".py"},
		"CodeGenConfigurationNodes": map[string]any{
			"node-1": map[string]any{"S3CsvSource": map[string]any{"Name": "S3 bucket", "Paths": []any{"s3://versions-test/in/fruit.csv"},
				"QuoteChar": "quote", "Separator": "comma", "WithHeader": true}},
			"node-2": map[string]any{"ApplyMapping": map[string]any{"Name": "Change Schema", "Inputs": []any{"node-1"}, "Mapping": []any{
				map[string]any{"FromPath": []any{"id"}, "FromType": "int", "ToKey": "fruit_id", "ToType": "long"},
				map[string]any{"FromPath": []any{"name"}, "FromType": "string", "ToKey": "label", "ToType": "string"}}}},
			"node-3": map[string]any{"S3DirectTarget": map[string]any{"Name": "Amazon S3", "Inputs": []any{"node-2"}, "Path": target, "Format": "csv"}},
		}})
	if code != 200 {
		st.t.Fatalf("CreateJob %s: %d %v", name, code, body)
	}
}

// start runs the job and returns the run as GetJobRun reports it.
func (st *glueStack) start(name string) map[string]any {
	st.t.Helper()
	code, body := st.call("StartJobRun", map[string]any{"JobName": name})
	if code != 200 {
		st.t.Fatalf("StartJobRun %s: %d %v", name, code, body)
	}
	code, body = st.call("GetJobRun", map[string]any{"JobName": name, "RunId": body["JobRunId"]})
	if code != 200 {
		st.t.Fatalf("GetJobRun %s: %d %v", name, code, body)
	}
	return body["JobRun"].(map[string]any)
}

// stored counts the keys of the bucket outside in/, in the version table and
// in the current view.
func (st *glueStack) stored() int {
	st.t.Helper()
	var n int
	if err := st.db.QueryRow("SELECT count(*) FROM (SELECT key FROM aws_s3_versions WHERE bucket='versions-test' AND key NOT LIKE 'in/%' UNION SELECT key FROM objects WHERE bucket='versions-test' AND key NOT LIKE 'in/%')").Scan(&n); err != nil {
		st.t.Fatal(err)
	}
	return n
}

func (st *glueStack) runs() int {
	st.t.Helper()
	var n int
	if err := st.db.QueryRow("SELECT count(*) FROM glue_job_runs").Scan(&n); err != nil {
		st.t.Fatal(err)
	}
	return n
}

func (st *glueStack) s3Wire(method, key string) (int, string) {
	st.t.Helper()
	w := httptest.NewRecorder()
	st.wire.ServeHTTP(w, httptest.NewRequest(method, "/versions-test/"+key, nil))
	return w.Code, w.Body.String()
}

// The output key is the job's prefix plus the run's object name. S3 serves
// keys of at most 1024 bytes of printable UTF-8, so a run whose key would be
// longer fails and stores nothing, and the longest key that fits is an object
// the S3 API can read and delete.
func TestGlueRunWritesOnlyOutputKeysTheS3APICanServe(t *testing.T) {
	st := newGlueStack(t)
	longest := strings.Repeat("p", 1024-glueStackObjectName-1)
	st.job("fits", "s3://versions-test/"+longest)
	run := st.start("fits")
	if run["JobRunState"] != "SUCCEEDED" {
		t.Fatalf("a 1024-byte key: %v", run)
	}
	key := longest + "/run-" + run["Id"].(string) + "-part-r-00000"
	if len(key) != 1024 {
		t.Fatalf("the key has %d bytes, the test wants 1024", len(key))
	}
	if code, body := st.s3Wire("GET", key); code != 200 || body != "fruit_id,label\n1,apple\n2,pear\n" {
		t.Fatalf("GET of the output: %d %q", code, body)
	}
	if code, body := st.s3Wire("DELETE", key); code != 204 {
		t.Fatalf("DELETE of the output: %d %s", code, body)
	}
	if code, _ := st.s3Wire("GET", key); code != 404 {
		t.Fatalf("GET after DELETE: %d", code)
	}
	if st.stored() != 0 {
		t.Fatalf("%d objects left after the delete", st.stored())
	}

	st.job("too-long", "s3://versions-test/"+longest+"p")
	run = st.start("too-long")
	if run["JobRunState"] != "FAILED" || !strings.Contains(run["ErrorMessage"].(string), "1024 bytes") {
		t.Fatalf("a 1025-byte key: %v", run)
	}
	if st.stored() != 0 {
		t.Fatalf("a run with a 1025-byte key stored %d objects", st.stored())
	}

	// A tab is a character the Glue model's Path pattern allows and an S3 key may not hold.
	st.job("control", "s3://versions-test/out/a\tb")
	run = st.start("control")
	if run["JobRunState"] != "FAILED" || !strings.Contains(run["ErrorMessage"].(string), "printable") {
		t.Fatalf("a key with a control character: %v", run)
	}
	if st.stored() != 0 || st.runs() != 3 {
		t.Fatalf("objects %d runs %d", st.stored(), st.runs())
	}
}

// A refusal of the store (here its retained-storage limit) is the run's
// failure. A storage fault is not: the start fails and records no run.
func TestGlueRunTellsAStoreRefusalFromAStorageFault(t *testing.T) {
	st := newGlueStack(t)
	st.job("visual", "s3://versions-test/out/fruit")
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := st.db.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER glue_write_fault BEFORE INSERT ON aws_s3_versions WHEN NEW.key LIKE 'out/%' BEGIN SELECT RAISE(ABORT,'disk fault'); END")
	code, body := st.call("StartJobRun", map[string]any{"JobName": "visual"})
	if code != 500 || strings.Contains(toJSON(body), "disk fault") {
		t.Fatalf("a storage fault on the output write: %d %v", code, body)
	}
	if st.runs() != 0 || st.stored() != 0 {
		t.Fatalf("a failed start left runs %d objects %d", st.runs(), st.stored())
	}
	exec("DROP TRIGGER glue_write_fault")
	// The store reports damaged state of its own as InternalError; that is a fault too.
	var class string
	if err := st.db.QueryRow("SELECT default_storage_class FROM aws_s3_config WHERE bucket='versions-test'").Scan(&class); err != nil {
		t.Fatal(err)
	}
	exec("PRAGMA ignore_check_constraints=ON")
	exec("UPDATE aws_s3_config SET default_storage_class='BROKEN' WHERE bucket='versions-test'")
	if code, body = st.call("StartJobRun", map[string]any{"JobName": "visual"}); code != 500 || st.runs() != 0 || st.stored() != 0 {
		t.Fatalf("damaged store state on the output write: %d %v, runs %d objects %d", code, body, st.runs(), st.stored())
	}
	exec("UPDATE aws_s3_config SET default_storage_class=? WHERE bucket='versions-test'", class)
	exec("PRAGMA ignore_check_constraints=OFF")

	// Leave less room than the output needs.
	var used int
	if err := st.db.QueryRow(`SELECT
 (SELECT coalesce(sum(length(data)),0) FROM aws_s3_parts)+(SELECT coalesce(sum(length(data)),0) FROM aws_s3_versions)+(SELECT coalesce(sum(length(data)),0) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('versions-test','in/filler','x','"e"','2026-12-01T00:00:00Z',zeroblob(?))`, core.MaxStoredBytes-used-5)
	run := st.start("visual")
	if run["JobRunState"] != "FAILED" || !strings.Contains(run["ErrorMessage"].(string), "storage limit") {
		t.Fatalf("a full store: %v", run)
	}
	if st.runs() != 1 {
		t.Fatalf("runs %d", st.runs())
	}
	exec("DELETE FROM objects WHERE key='in/filler'")
	if st.stored() != 0 {
		t.Fatalf("a refused write stored %d objects", st.stored())
	}
	if run = st.start("visual"); run["JobRunState"] != "SUCCEEDED" || st.stored() != 1 {
		t.Fatalf("after the refusal: %v, objects %d", run, st.stored())
	}
}
