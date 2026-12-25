package cloudrun

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	base = Prefix + "projects/demo-shop/locations/us-central1/"
	host = "shop-100000000001.us-central1.run.app"
)

type dict = map[string]any

// python is the interpreter of all tests; its start is the slow part.
var python = sync.OnceValues(func() (*pythonruntime.Runtime, error) { return pythonruntime.New(context.Background()) })

type fixture struct {
	*testing.T
	db      *sql.DB
	subject string
	objects http.Handler
	*Engine
}

func newFixture(t *testing.T) *fixture {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f := &fixture{T: t, db: store.Database(), subject: "owner"}
	who := func(context.Context) (string, bool) { return f.subject, f.subject != "" }
	f.objects, err = storage.NewProjectHandler(f.db, storage.FactoryConfig{Environment: "test", ExtractSubject: who,
		Projects: []storage.ProjectBinding{{Project: storage.Project{ID: "demo-shop", Number: "100000000001"}, OwnerSubject: "owner"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.send(200, f.objects, "POST", "/storage/v1/b?project=demo-shop", `{"name": "files"}`)
	f.restart()
	if _, err := python(); err != nil { // Its start does not count against the time of a request.
		t.Fatal(err)
	}
	return f
}

// restart makes the engine of a new process with the same state.
func (f *fixture) restart() {
	f.Helper()
	var err error
	f.Engine, err = New(f.db, Config{Project: "demo-shop", ProjectNumber: "100000000001", Owner: "owner", Environment: "test", Locations: []string{"us-central1", "us-east1"},
		Subject: func(context.Context) (string, bool) { return f.subject, f.subject != "" }, Python: func(context.Context) (container.Runner, error) { return python() }})
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) send(code int, to http.Handler, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	f.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	to.ServeHTTP(w, r)
	if w.Code != code {
		f.Fatalf("%s %s %.300s: %d %s, want %d", method, path, body, w.Code, w.Body, code)
	}
	return w
}

func (f *fixture) call(code int, method, path string, body any) dict {
	f.Helper()
	raw, _ := json.Marshal(body)
	if body == nil {
		raw = nil
	}
	reply := dict{}
	if err := json.Unmarshal(f.send(code, f, method, base+path, string(raw)).Body.Bytes(), &reply); err != nil {
		f.Fatal(err)
	}
	return reply
}

func (f *fixture) upload(name string, data []byte) {
	f.Helper()
	f.send(200, f.objects, "POST", "/upload/storage/v1/b/files/o?uploadType=media&name="+name, string(data), "Content-Type", "application/octet-stream")
}

func (f *fixture) says(host, path, want string) {
	f.Helper()
	if w := f.send(200, f, "GET", ServePrefix+host+path, ""); w.Body.String() != want {
		f.Fatalf("%s%s says %q, want %q", host, path, w.Body, want)
	}
}

func archive(files map[string]string) []byte {
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	t := tar.NewWriter(z)
	for name, text := range files {
		_ = t.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(text)), Typeflag: tar.TypeReg})
		_, _ = t.Write([]byte(text))
	}
	_ = t.Close()
	_ = z.Close()
	return out.Bytes()
}

const server = `import os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from words import WORD
class H(BaseHTTPRequestHandler):
    def do_GET(self):
        open("/tmp/seen", "a").write("x")
        body = f"{WORD} {os.environ.get('MOOD')} {self.path} {os.environ['K_SERVICE']} {open('data.txt').read()} {open('/tmp/seen').read()} {self.headers['X-Forwarded-Proto']} {self.headers['Authorization']}".encode()
        self.send_response(200); self.send_header("Content-Length", str(len(body))); self.send_header("Set-Cookie", "a=b"); self.end_headers(); self.wfile.write(body)
HTTPServer(("", int(os.environ["PORT"])), H).serve_forever()
`

func sourced(mood string) dict {
	return dict{"template": dict{"containers": []dict{{"image": "scratch", "baseImageUri": "python312", "command": []string{"python"}, "args": []string{"main.py"}, "env": []dict{{"name": "MOOD", "value": mood}},
		"sourceCode": dict{"cloudStorageSource": dict{"bucket": "files", "object": "app.tar.gz"}}}}}}
}

func inline(source string) dict {
	return dict{"template": dict{"containers": []dict{{"image": "python:3.12-slim", "command": []string{"python", "-u", "-c", source}}}}}
}

func at(value any, path ...any) any {
	for _, step := range path {
		switch step := step.(type) {
		case string:
			value, _ = value.(dict)[step]
		case int:
			list, _ := value.([]any)
			if step >= len(list) {
				return nil
			}
			value = list[step]
		}
	}
	return value
}

// A service answers with the source that it was deployed with, a failed
// revision takes no traffic, and the traffic decides who answers.
func TestServiceDeploysRevisionsAndSplitsTraffic(t *testing.T) {
	f := newFixture(t)
	f.upload("app.tar.gz", archive(map[string]string{"main.py": server, "./words.py": "WORD = 'hello'", "data.txt": "data"}))
	made := f.call(200, "POST", "services?serviceId=shop", sourced("one"))
	first := short(at(made, "response", "latestReadyRevision").(string))
	if made["done"] != true || at(made, "response", "uri") != "https://"+host || !strings.HasPrefix(first, "shop-00001-") || at(made, "response", "terminalCondition", "state") != succeeded {
		t.Fatal(made)
	}
	f.says(host, "/a%20b?c=d", "hello one /a%20b?c=d shop data x https None")
	if w := f.send(200, f, "GET", ServePrefix+host+"/", "", "Authorization", "Bearer secret", "X_Forwarded_Proto", "no"); strings.Contains(w.Body.String(), "secret") || w.Header().Get("Set-Cookie") != "" || w.Header().Get("X-Simulator-Cloud-Run-Revision") != first {
		t.Fatal(w.Body, w.Header())
	}
	// The source is that of the deployment, whatever became of the object.
	f.send(204, f.objects, "DELETE", "/storage/v1/b/files/o/app.tar.gz", "")
	service := f.call(200, "GET", "services/shop", nil)
	at(service, "template", "containers", 0, "env", 0).(dict)["value"] = "two"
	service["traffic"] = []dict{{"type": toRevision, "revision": first, "percent": 100}, {"type": toLatest, "tag": "next"}}
	second := short(at(f.call(200, "PATCH", "services/shop", service), "response", "latestReadyRevision").(string))
	f.call(409, "PATCH", "services/shop?updateMask=description", dict{"description": "late", "etag": service["etag"]})
	f.restart()
	f.says(host, "/", "hello one / shop data x https None")
	f.says("next---"+host, "/", "hello two / shop data x https None")
	f.call(400, "DELETE", "services/shop/revisions/"+first, nil)
	f.call(200, "PATCH", "services/shop?updateMask=traffic", dict{})
	f.says(host, "/", "hello two / shop data x https None")

	broken := inline("print('no port here'); raise SystemExit(3)")
	reply := f.call(200, "PATCH", "services/shop?updateMask=template.containers", broken)
	if at(reply, "error", "code") != 9.0 || !strings.Contains(at(reply, "error", "message").(string), "The end of its output: no port here") {
		t.Fatal(reply)
	}
	service = f.call(200, "GET", "services/shop", nil)
	failing := short(service["latestCreatedRevision"].(string))
	if short(service["latestReadyRevision"].(string)) != second || at(service, "terminalCondition", "state") != failed || at(service, "generation") != "4" {
		t.Fatal(service)
	}
	f.says(host, "/", "hello two / shop data x https None")
	f.call(400, "PATCH", "services/shop?updateMask=traffic", dict{"traffic": []dict{{"revision": failing, "percent": 100}}})
	f.call(400, "DELETE", "services/shop/revisions/"+failing, nil)
	f.call(400, "DELETE", "services/shop/revisions/"+second, nil)
	f.call(200, "DELETE", "services/shop/revisions/"+first, nil)
	if all := f.call(200, "GET", "services/shop/revisions", nil)["revisions"].([]any); len(all) != 2 || short(at(all[0], "name").(string)) != failing {
		t.Fatal(all)
	}

	f.call(200, "PATCH", "services/shop?updateMask=defaultUriDisabled", dict{"defaultUriDisabled": true})
	f.send(404, f, "GET", ServePrefix+host+"/", "")
	f.subject = "other"
	f.send(403, f, "GET", ServePrefix+host+"/", "")
	f.call(403, "GET", "services/shop", nil)
	f.subject = "owner"
	f.call(200, "DELETE", "services/shop", nil)
	f.call(404, "GET", "services/shop", nil)
	var left int
	if err := f.db.QueryRow("SELECT (SELECT COUNT(*) FROM gcp_run_revisions)+(SELECT COUNT(*) FROM gcp_run_sources)").Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
}

// What the simulator cannot do is refused before anything runs.
func TestUnsupportedSettingsAreRefused(t *testing.T) {
	f := newFixture(t)
	f.config.Python = func(context.Context) (container.Runner, error) { t.Fatal("a refused container ran"); return nil, nil }
	with := func(member string, value any) dict {
		s := inline("pass")
		s["template"].(dict)["containers"].([]dict)[0][member] = value
		return s
	}
	for why, body := range map[string]dict{
		"official image":     with("image", "gcr.io/cloudrun/hello"),
		"runs only python":   with("command", []string{"sh", "-c", "true"}),
		"only -c, -m and -u": with("command", []string{"python", "-X", "dev", "-c", "pass"}),
		"no program to run":  with("command", []string{"python", "-c"}),
		"can only be http1":  with("ports", []dict{{"name": "h2c"}}),
		"cpuIdle to true":    with("resources", dict{"limits": dict{"memory": "128Mi"}}),
		"128 MiB":            with("resources", dict{"cpuIdle": true, "limits": dict{"memory": "512Mi"}}),
		"sets PORT itself":   with("env", []dict{{"name": "PORT", "value": "1"}}),
		"valueSource":        with("env", []dict{{"name": "A", "valueSource": dict{}}}),
		"need the image":     with("baseImageUri", "python312"),
		"has A twice":        with("env", []dict{{"name": "A"}, {"name": "A"}}),
		"invokerIamDisabled": {"template": inline("pass")["template"], "invokerIamDisabled": true},
		"sum to 100":         {"template": inline("pass")["template"], "traffic": []dict{{"percent": 50}}},
		"no revision":        nil,
		"one container":      {"template": dict{}},
		"serviceAccount":     {"template": dict{"serviceAccount": "a@b"}},
		"at most 20 seconds": {"template": dict{"timeout": "300s"}},
		"must begin with":    {"template": dict{"revision": "other-1"}},
		"ingress":            {"ingress": 2},
	} {
		if why == "no revision" {
			continue
		}
		reply := f.call(400, "POST", "services?serviceId=shop", body)
		if message := at(reply, "error", "message").(string); !strings.Contains(message, why) {
			t.Errorf("%s: %s", why, message)
		}
	}
	f.call(400, "POST", "services?serviceId=Shop", inline("pass"))
	f.call(501, "GET", "workerPools", nil)
	f.call(501, "GET", "services/shop:getIamPolicy", nil)
	for why, change := range map[string]dict{
		"at most 40 attempts": {"taskCount": 11},
		"only for services":   {"template": dict{"containers": []dict{{"image": "scratch"}}}},
		"serves no requests":  {"template": dict{"containers": []dict{{"image": "python:3.12", "command": []string{"python", "-c", "0"}, "ports": []dict{{"containerPort": 1}}}}}},
		"outside /tmp": {"template": dict{"volumes": []dict{{"name": "v", "gcs": dict{"bucket": "files"}}},
			"containers": []dict{{"image": "python:3.12", "command": []string{"python", "-c", "0"}, "volumeMounts": []dict{{"name": "v", "mountPath": "/tmp/x"}}}}}},
		"does not mount": {"template": dict{"volumes": []dict{{"name": "v", "gcs": dict{"bucket": "files"}}},
			"containers": []dict{{"image": "python:3.12", "command": []string{"python", "-c", "0"}, "volumeMounts": []dict{{"name": "w", "mountPath": "/x"}}}}}},
	} {
		body := task1("0")
		for member, value := range change {
			body["template"].(dict)[member] = value
		}
		if message := at(f.call(400, "POST", "jobs?jobId=batch", body), "error", "message").(string); !strings.Contains(message, why) {
			t.Errorf("%s: %s", why, message)
		}
	}
}

func task1(source string) dict {
	return dict{"template": dict{"template": dict{"containers": []dict{{"image": "docker.io/library/python:3.12", "args": []string{"python", "-c", source}}}}}}
}

func (f *fixture) work() {
	f.Helper()
	for worked := true; worked; {
		var err error
		if worked, err = f.runNext(f.Context()); err != nil {
			f.Fatal(err)
		}
	}
}

// A job runs its tasks with their retries on the files of a bucket, and its
// operation ends with it.
func TestJobRunsTasksOnABucket(t *testing.T) {
	f := newFixture(t)
	f.upload("app/main.py", []byte(`import os, sys, pathlib
from helper import double
index, attempt = int(os.environ["CLOUD_RUN_TASK_INDEX"]), os.environ["CLOUD_RUN_TASK_ATTEMPT"]
if index == 1 and attempt == "0":
    print("not yet"); sys.exit(7)
out = pathlib.Path("/data/out"); out.mkdir(exist_ok=True)
(out / f"{index}.json").write_text(str(double(int(pathlib.Path("/data/in.txt").read_text()))) + sys.argv[1] + os.environ["CLOUD_RUN_TASK_COUNT"] + attempt)
if index == 1: os.unlink("/data/in.txt")
`))
	f.upload("app/helper.py", []byte("def double(n): return 2 * n"))
	f.upload("in.txt", []byte("21"))
	job := dict{"template": dict{"taskCount": 1, "template": dict{"maxRetries": 1, "volumes": []dict{{"name": "data", "gcs": dict{"bucket": "files"}}},
		"containers": []dict{{"image": "python:3.12", "command": []string{"python", "/data/app/main.py"}, "args": []string{"a"}, "volumeMounts": []dict{{"name": "data", "mountPath": "/data"}}}}}}}
	f.call(200, "POST", "jobs?jobId=batch", job)
	begun := f.call(200, "POST", "jobs/batch:run", dict{"overrides": dict{"taskCount": 2, "containerOverrides": []dict{{"args": []string{"-b-"}}}}})
	if begun["done"] != nil || at(begun, "metadata", "taskCount") != 2.0 {
		t.Fatal(begun)
	}
	operation := "operations/" + short(begun["name"].(string))
	waited := make(chan dict)
	go func() { waited <- f.call(200, "POST", operation+":wait", dict{"timeout": "20s"}) }()
	f.work()
	ended := <-waited
	if at(ended, "response", "succeededCount") != 2.0 || at(ended, "response", "retriedCount") != 1.0 || at(ended, "response", "completionTime") == nil {
		t.Fatal(ended)
	}
	for name, want := range map[string]string{"out%2F0.json": "42-b-20", "out%2F1.json": "42-b-21"} {
		w := f.send(200, f.objects, "GET", "/storage/v1/b/files/o/"+name+"?alt=media", "")
		if w.Body.String() != want || w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("%s: %q %s, want %q", name, w.Body, w.Header(), want)
		}
	}
	f.send(404, f.objects, "GET", "/storage/v1/b/files/o/in.txt", "")
	stored := f.call(200, "GET", "jobs/batch", nil)
	if at(stored, "executionCount") != 1.0 || at(stored, "latestCreatedExecution", "completionStatus") != "EXECUTION_SUCCEEDED" || at(stored, "template", "taskCount") != 1.0 {
		t.Fatal(stored)
	}
	name := short(at(ended, "response", "name").(string))
	if one := f.call(200, "GET", "jobs/batch/executions/"+name+"/tasks/"+name+"-task1", nil); one["retried"] != 1.0 || at(one, "conditions", 0, "state") != succeeded {
		t.Fatal(one)
	}
	f.call(404, "GET", "jobs/batch/executions/"+name+"/tasks/"+name+"-task2", nil)
	// The input is gone now, so all attempts of the next execution fail.
	begun = f.call(200, "POST", "jobs/batch:run", nil)
	f.work()
	ended = f.call(200, "GET", "operations/"+short(begun["name"].(string)), nil)
	if message, _ := at(ended, "error", "message").(string); !strings.Contains(message, "exit code 1") || !strings.Contains(message, "FileNotFoundError") {
		t.Fatal(ended)
	}
	f.call(200, "DELETE", "jobs/batch", nil)
	if all := f.call(200, "GET", "jobs", nil); all["jobs"] != nil {
		t.Fatal(all)
	}
}

// A stop interrupts an attempt, which is made again; a cancellation ends it.
func TestExecutionIsRecoveredAndCancelled(t *testing.T) {
	f := newFixture(t)
	f.call(200, "POST", "jobs?jobId=batch", task1("import time; time.sleep(15)"))
	begun := f.call(200, "POST", "jobs/batch:run", nil)
	name := "jobs/batch/executions/" + short(at(begun, "metadata", "name").(string))
	running := func(ctx context.Context) chan error {
		ended := make(chan error, 1)
		go func() { _, err := f.runNext(ctx); ended <- err }()
		for end := time.Now().Add(20 * time.Second); f.call(200, "GET", name, nil)["runningCount"] != 1.0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the task does not begin")
			}
		}
		return ended
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := running(ctx)
	stop()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if x := f.call(200, "GET", name, nil); x["retriedCount"] != 1.0 || x["completionTime"] != nil {
		t.Fatal(x)
	}
	// This process lost its guest without a trace.
	if _, err := f.db.Exec("UPDATE gcp_run_tasks SET state='RUNNING'"); err != nil {
		t.Fatal(err)
	}
	ended = running(context.Background())
	f.call(400, "DELETE", "operations/"+short(begun["name"].(string)), nil)
	f.call(200, "POST", name+":cancel", dict{})
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	x := f.call(200, "GET", name, nil)
	if x["retriedCount"] != 2.0 || x["cancelledCount"] != 1.0 || at(x, "conditions", 0, "executionReason") != "CANCELLED" {
		t.Fatal(x)
	}
	if o := f.call(200, "GET", "operations/"+short(begun["name"].(string)), nil); at(o, "error", "code") != 1.0 {
		t.Fatal(o)
	}
	f.call(400, "POST", name+":cancel", dict{})
}

// The oldest revisions and executions make room, but none that is in use.
func TestHistoryIsBounded(t *testing.T) {
	f := newFixture(t)
	f.config.Python = func(context.Context) (container.Runner, error) { return ready{}, nil }
	f.call(200, "POST", "services?serviceId=shop", inline("0"))
	first := short(f.call(200, "GET", "services/shop", nil)["latestReadyRevision"].(string))
	f.call(200, "PATCH", "services/shop?updateMask=traffic", dict{"traffic": []dict{{"percent": 100}, {"revision": first, "tag": "old"}}})
	for range maxRevisions + 1 {
		f.call(200, "PATCH", "services/shop?updateMask=template&forceNewRevision=true", inline("0"))
	}
	all := f.call(200, "GET", "services/shop/revisions?pageSize=100", nil)["revisions"].([]any)
	if len(all) != maxRevisions || short(at(all[len(all)-1], "name").(string)) != first {
		t.Fatal(len(all), at(all[len(all)-1], "name"))
	}
	f.call(200, "POST", "jobs?jobId=batch", task1("0"))
	for i := range maxExecutions + 2 {
		f.call(200, "POST", "jobs/batch:run", nil)
		if i > 0 { // The first one stays under way.
			if _, err := f.db.Exec("UPDATE gcp_run_executions SET state='SUCCEEDED' WHERE seq=?", i+1); err != nil {
				t.Fatal(err)
			}
		}
	}
	page := f.call(200, "GET", "jobs/batch/executions?pageSize=15", nil)
	rest := f.call(200, "GET", "jobs/batch/executions?pageSize=15&pageToken="+page["nextPageToken"].(string), nil)["executions"].([]any)
	if n := len(page["executions"].([]any)) + len(rest); n != maxExecutions {
		t.Fatal(n)
	}
	if _, err := f.db.Exec("UPDATE gcp_run_executions SET state='ACTIVE'"); err != nil {
		t.Fatal(err)
	}
	f.call(429, "POST", "jobs/batch:run", nil)
}

// ready is a container that listens.
type ready struct{}

func (ready) Run(_ context.Context, in pythonruntime.Invocation) (pythonruntime.Result, error) {
	return pythonruntime.Result{Payload: json.RawMessage(fmt.Sprintf(`{"healthy":true,"note":%q}`, in.Environment["K_REVISION"]))}, in.Begin()
}
