package cloudfunctions

import (
	"archive/tar"
	"archive/zip"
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
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/eventarc"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	base  = Prefix + "projects/demo-shop/locations/us-central1/"
	host  = ServePrefix + "us-central1-demo-shop.cloudfunctions.net/"
	hello = `import os
import functions_framework
from markupsafe import escape

@functions_framework.http
def hello(request):
    body = request.get_json(silent=True) or {}
    return f"{os.environ['GREETING']} {escape(body.get('name', 'World'))} {request.path} {request.args.get('q')} {os.environ['K_SERVICE']}", 201, {"X-Other": "1", "Vary": "Cookie", "Set-Cookie": "a=b"}
`
)

type dict = map[string]any

// python is the interpreter of all tests; its start is the slow part.
var python = sync.OnceValues(func() (*pythonruntime.Runtime, error) { return pythonruntime.New(context.Background()) })

type fixture struct {
	*testing.T
	db      *sql.DB
	subject string
	objects http.Handler
	events  *eventarc.Engine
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
	f.send(200, f.objects, "POST", "/storage/v1/b?project=demo-shop", `{"name": "sources"}`)
	f.restart()
	if _, err := python(); err != nil { // Its start does not count against the time of a request.
		t.Fatal(err)
	}
	return f
}

// restart makes the engine of a new process with the same state.
func (f *fixture) restart() {
	f.Helper()
	config := rest.Config{Project: "demo-shop", Owner: "owner", Locations: []string{"us-central1", "us-east1"}, Subject: func(context.Context) (string, bool) { return f.subject, f.subject != "" }}
	var err error
	regions := config
	regions.Locations = []string{"us", "us-east1"}
	f.events, err = eventarc.New(f.db, eventarc.Config{Config: regions, Environment: "test", Started: func() {},
		Exists: func(*sql.Tx, string, string) (bool, error) { return false, nil }, Start: func(*sql.Tx, string, string, string) error { return nil },
		Call: func(ctx context.Context, location, id string, event eventarc.Event) eventarc.Outcome {
			return f.Receive(ctx, location, id, event)
		}})
	if err == nil {
		err = f.events.Watch()
	}
	if err != nil {
		f.Fatal(err)
	}
	f.Engine, err = New(f.db, Config{Config: config, Environment: "test", Events: f.events, Python: func(context.Context) (*pythonruntime.Runtime, error) { return python() }})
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
		f.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, code)
	}
	return w
}

func (f *fixture) call(code int, method, path string, body dict) dict {
	f.Helper()
	text := ""
	if body != nil {
		raw, _ := json.Marshal(body)
		text = string(raw)
	}
	var reply dict
	if err := json.Unmarshal(f.send(code, f.Handler(path), method, path, text).Body.Bytes(), &reply); err != nil {
		f.Fatal(err)
	}
	return reply
}

func (f *fixture) upload(object string, data []byte) {
	f.Helper()
	f.send(200, f.objects, "POST", "/upload/storage/v1/b/sources/o?uploadType=media&name="+object, string(data), "Content-Type", "application/zip")
}

func zipped(files ...string) []byte {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for i := 0; i < len(files); i += 2 {
		w, _ := z.Create(files[i])
		_, _ = w.Write([]byte(files[i+1]))
	}
	_ = z.Close()
	return b.Bytes()
}

func spec(object string, service dict) dict {
	return dict{"buildConfig": dict{"runtime": "python312", "source": dict{"storageSource": dict{"bucket": "sources", "object": object}}}, "serviceConfig": service}
}

func trigger(eventType, bucket, region string) dict {
	return dict{"eventType": eventType, "triggerRegion": region, "eventFilters": []dict{{"attribute": "bucket", "value": bucket}}}
}

// An object of the bucket reaches the function, which keeps its trigger until
// it is deleted.
func TestAFunctionReceivesEvents(t *testing.T) {
	f := newFixture(t)
	f.upload("seen.zip", zipped("main.py", `def function(event):
    if event["subject"] != "objects/new %file.txt" or event.data["size"] != "4" or event["bucket"] != "sources":
        raise ValueError(f"{event['subject']} {event.data}")
`))
	body := spec("seen.zip", nil)
	body["eventTrigger"] = trigger("google.cloud.storage.object.v1.finalized", "sources", "us")
	made := f.call(200, "POST", base+"functions?functionId=seen", body)["response"].(dict)["eventTrigger"].(dict)
	name := made["trigger"].(string)
	if !strings.HasPrefix(name, "projects/demo-shop/locations/us/triggers/seen-") || made["retryPolicy"] != "RETRY_POLICY_DO_NOT_RETRY" {
		t.Fatal(made)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.events.Run(ctx) }()
	defer func() { cancel(); <-done }()
	// after waits until no delivery is left and returns what the trigger says.
	after := func() any {
		for range 600 {
			var left int
			if err := f.db.QueryRow("SELECT COUNT(*) FROM gcp_eventarc_deliveries").Scan(&left); err != nil {
				t.Fatal(err)
			}
			if left == 0 {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		var reply dict
		if err := json.Unmarshal(f.send(200, f.events.Handler(eventarc.Prefix), "GET", eventarc.Prefix+name, "").Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply["conditions"]
	}
	f.upload("new%20%25file.txt", []byte("text"))
	if got := after(); got != nil {
		t.Error(got)
	}
	f.upload("other.txt", []byte("text"))
	if got := fmt.Sprint(after()); !strings.Contains(got, "was not delivered: the function answered with 500. ValueError: objects/other.txt") {
		t.Error(got)
	}

	// Another deployment with the same eventTrigger keeps the trigger.
	delete(body["eventTrigger"].(dict), "trigger")
	if same := f.call(200, "PATCH", base+"functions/seen", body)["response"].(dict)["eventTrigger"].(dict); fmt.Sprint(same) != fmt.Sprint(made) {
		t.Error(same, made)
	}
	// The trigger belongs to the function.
	f.send(400, f.events.Handler(eventarc.Prefix), "DELETE", eventarc.Prefix+name, "")
	changed := f.call(200, "PATCH", base+"functions/seen?updateMask=eventTrigger.retryPolicy", dict{"eventTrigger": dict{"retryPolicy": "RETRY_POLICY_RETRY"}})["response"].(dict)["eventTrigger"].(dict)
	if changed["retryPolicy"] != "RETRY_POLICY_RETRY" || changed["eventType"] != "google.cloud.storage.object.v1.finalized" || changed["trigger"] == name {
		t.Error(changed)
	}
	f.send(404, f.events.Handler(eventarc.Prefix), "GET", eventarc.Prefix+name, "")
	f.call(200, "DELETE", base+"functions/seen", nil)
	f.send(404, f.events.Handler(eventarc.Prefix), "GET", eventarc.Prefix+changed["trigger"].(string), "")
}

func TestAFunctionRunsAndIsRevised(t *testing.T) {
	f := newFixture(t)
	f.upload("hello.zip", zipped("main.py", hello, "requirements.txt", "functions-framework==3.*\nmarkupsafe>=2 # escapes\n"))
	created := f.call(200, "POST", base+"functions?functionId=hello", spec("hello.zip", dict{"environmentVariables": dict{"GREETING": "Hello"}}))
	made := created["response"].(dict)
	service := made["serviceConfig"].(dict)
	if created["done"] != true || made["state"] != "ACTIVE" || made["environment"] != "GEN_2" || made["url"] != "https://us-central1-demo-shop.cloudfunctions.net/hello" || service["uri"] != made["url"] ||
		service["availableMemory"] != "128Mi" || service["timeoutSeconds"] != 20.0 || !strings.HasPrefix(service["revision"].(string), "hello-00001-") {
		t.Fatal(created)
	}
	if from := made["buildConfig"].(dict)["sourceProvenance"].(dict)["resolvedStorageSource"].(dict); from["generation"] == nil {
		t.Error(from)
	}
	if got := f.call(200, "GET", Prefix+created["name"].(string), nil); got["metadata"].(dict)["operationType"] != "CREATE_FUNCTION" {
		t.Error(got)
	}

	// The source of a function is a copy. The state survives a restart.
	f.send(204, f.objects, "DELETE", "/storage/v1/b/sources/o/hello.zip", "")
	f.restart()
	reply := f.send(201, f.Handler(host), "POST", host+"hello/a%20b?q=1", `{"name": "<Ada>"}`, "Authorization", "Bearer secret")
	if got := reply.Body.String(); got != "Hello &lt;Ada&gt; /a b 1 hello" {
		t.Error(got)
	}
	if h := reply.Header(); h.Get("Vary") != "Cookie" || h.Get("X-Other") != "" || h.Get("Set-Cookie") != "" || h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("Cache-Control") != "no-store" || h.Get("Content-Security-Policy") == "" {
		t.Error(h)
	}

	// Settings change without the source; the source changes with the object.
	name := made["name"].(string)
	f.call(400, "PATCH", Prefix+name+"?updateMask=buildConfig", spec("hello.zip", nil))
	changed := f.call(200, "PATCH", Prefix+name+"?updateMask=serviceConfig.environmentVariables,labels", dict{"labels": dict{"a": "b"}, "serviceConfig": dict{"environmentVariables": dict{"GREETING": "Bye"}}})
	if got := changed["response"].(dict); !strings.HasPrefix(got["serviceConfig"].(dict)["revision"].(string), "hello-00002-") || got["labels"].(dict)["a"] != "b" {
		t.Error(got)
	}
	if got := f.send(201, f.Handler(host), "GET", host+"hello", "").Body.String(); got != "Bye World / None hello" {
		t.Error(got)
	}
	f.upload("next.zip", zipped("main.py", "import helper\ndef function(request):\n    return {'v': helper.V}\n", "helper.py", "V = 2\n"))
	f.call(200, "PATCH", Prefix+name+"?updateMask=buildConfig", spec("next.zip", nil))
	if reply := f.send(200, f.Handler(host), "GET", host+"hello", ""); reply.Body.String() != "{\"v\":2}\n" || reply.Header().Get("Content-Type") != "application/json" {
		t.Error(reply)
	}

	if all := f.call(200, "GET", base+"functions", nil)["functions"].([]any); len(all) != 1 {
		t.Error(all)
	}
	f.call(200, "DELETE", Prefix+name, nil)
	f.call(404, "GET", Prefix+name, nil)
	f.send(404, f.Handler(host), "GET", host+"hello", "")
}

// What a function does stays in its answer.
func TestAnswers(t *testing.T) {
	f := newFixture(t)
	f.upload("all.zip", zipped("main.py", `import functions_framework, flask, os, socket, sys, time
@functions_framework.http
def all(request):
    match request.path:
        case "/raise": raise ValueError("no <luck>")
        case "/none": return None
        case "/secret": return request.headers.get("Authorization", "none")
        case "/abort": flask.abort(418, "tea")
        case "/slow": time.sleep(30)
        case "/exit": os._exit(3)
        case "/status": return "x", 99
        case "/large": return "x" * 300000
        case "/reach":
            tried = []
            for name, act in {"host": lambda: open("/etc/passwd").read(), "write": lambda: open("/var/task/x", "w"), "net": lambda: socket.create_connection(("127.0.0.1", 80), 1), "run": lambda: os.system("id")}.items():
                try:
                    act(); tried.append(name)
                except Exception: pass
            return {"reached": tried, "names": sorted(k for k in os.environ if not k.startswith(("K_", "FUNCTION_", "PORT")))}
        case "/fake":
            print("\x1eTCSIM_RESULT " + '{"payload": {"status": "200", "headers": 7, "body": []}, "error": false}', flush=True)
            os._exit(0)
    return flask.Response(request.get_data(), mimetype="application/x-own")
`))
	service := dict{"timeoutSeconds": 4}
	f.call(200, "POST", base+"functions?functionId=all-of", dict{"buildConfig": dict{"runtime": "python312", "entryPoint": "all", "source": dict{"storageSource": dict{"bucket": "sources", "object": "all.zip"}}}, "serviceConfig": service})
	for path, want := range map[string]string{
		"raise": "500 ValueError: no <luck>", "none": "500 TypeError: the function returned None", "abort": "418 <!doctype html>", "slow": "504 The function did not answer within 4s.",
		"exit": "500 The function ended without an answer", "status": "500 The function returned an invalid status.", "large": "500 The function ended without an answer: Function output exceeded",
		"reach": `200 {"names":[],"reached":[]}`, "fake": "500 The function", "echo": "200 body",
	} {
		w, began := httptest.NewRecorder(), time.Now()
		f.Handler(host).ServeHTTP(w, httptest.NewRequest("POST", host+"all-of/"+path, strings.NewReader("body")))
		if took := time.Since(began); took > maxRun-5*time.Second {
			t.Errorf("%s took %s", path, took)
		}
		if got := fmt.Sprint(w.Code, " ", w.Body); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %.300s, want %s", path, got, want)
		}
	}
	if got := f.send(200, f.Handler(host), "GET", host+"all-of/secret", "", "Authorization", "Bearer secret").Body.String(); got != "none" {
		t.Error("the function got the token of its caller")
	}
	f.send(413, f.Handler(host), "POST", host+"all-of/echo", strings.Repeat("x", maxBody+1))
	f.send(431, f.Handler(host), "POST", host+"all-of/echo", "", "X-Long", strings.Repeat("x", maxHeaders))
	f.send(414, f.Handler(host), "POST", host+"all-of/echo?"+strings.Repeat("x", maxURL+1), "")
	f.send(404, f.Handler(host), "GET", host+"other", "")
	f.send(404, f.Handler(host), "GET", ServePrefix+"us-central1-other.cloudfunctions.net/all-of", "")
	f.subject = "someone"
	f.send(403, f.Handler(host), "GET", host+"all-of", "")
	f.call(403, "GET", base+"functions", nil)
	f.subject = ""
	f.send(401, f.Handler(host), "GET", host+"all-of", "")
}

func TestRefusals(t *testing.T) {
	f := newFixture(t)
	good := "def function(request):\n    return 'ok'\n"
	var tarred bytes.Buffer
	g := gzip.NewWriter(&tarred)
	w := tar.NewWriter(g)
	_ = w.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = w.WriteHeader(&tar.Header{Name: "./main.py", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(good))})
	_, _ = w.Write([]byte(good))
	_ = w.Close()
	_ = g.Close()
	many := []string{"main.py", good}
	for i := range maxFiles {
		many = append(many, fmt.Sprintf("m%d.py", i), "")
	}
	for object, source := range map[string][]byte{
		"good.tar.gz": tarred.Bytes(), "text.zip": []byte("text"), "none.zip": zipped("other.py", good), "path.zip": zipped("main.py", good, "../x.py", ""), "twice.zip": zipped("main.py", good, "./main.py", good),
		"data.zip": zipped("main.py", good, "data.bin", ""), "flask.zip": zipped("main.py", good, "flask/x.py", ""), "own.zip": zipped("main.py", good, "_tcsim_functions.py", ""), "many.zip": zipped(many...),
		"wide.zip": zipped("main.py", good, "big.py", strings.Repeat("#", maxExpanded)), "needs.zip": zipped("main.py", good, "requirements.txt", "flask\nrequests==2.32.0\n"), "index.zip": zipped("main.py", good, "requirements.txt", "--index-url https://example.com\n"),
		"syntax.zip": zipped("main.py", "def ("), "import.zip": zipped("main.py", "import requests"), "empty.zip": zipped("main.py", "function = 3"), "loop.zip": zipped("main.py", "raise SystemExit(0)"),
	} {
		f.upload(object, source)
	}
	path := base + "functions?functionId=made"
	for object, want := range map[string]string{
		"missing.zip": "not an object in a bucket", "text.zip": "not a readable", "none.zip": "no main.py", "path.zip": "safe path", "twice.zip": "safe path", "data.zip": "only Python files", "flask.zip": `module "flask" of its own`,
		"own.zip": `module "_tcsim_functions"`, "many.zip": "more than 63 files", "wide.zip": "larger than the limit", "needs.zip": `cannot serve "requests==2.32.0"`, "index.zip": "installs no packages",
		"syntax.zip": "could not be loaded: SyntaxError", "import.zip": "could not be loaded: ModuleNotFoundError", "empty.zip": "has no function made or function", "loop.zip": "could not be loaded: ",
	} {
		reply := f.call(400, "POST", path, spec(object, nil))["error"].(dict)
		if reply["status"] != "INVALID_ARGUMENT" || !strings.Contains(reply["message"].(string), want) {
			t.Errorf("%s: %v, want %s", object, reply, want)
		}
	}
	with := func(change func(function, build, service dict)) dict {
		body := spec("good.tar.gz", dict{})
		change(body, body["buildConfig"].(dict), body["serviceConfig"].(dict))
		return body
	}
	variables := dict{}
	for i := range maxEnvironment + 1 {
		variables[fmt.Sprintf("V%d", i)] = "x"
	}
	for want, body := range map[string]dict{
		"at most 50 environment variables":  with(func(_, _, s dict) { s["environmentVariables"] = variables }),
		"buildConfig.runtime is required":   with(func(_, b, _ dict) { delete(b, "runtime") }),
		`no runtime "nodejs22"`:             with(func(_, b, _ dict) { b["runtime"] = "nodejs22" }),
		"entryPoint must be":                with(func(_, b, _ dict) { b["entryPoint"] = "a.b" }),
		"keeps no older ones":               with(func(_, b, _ dict) { b["source"].(dict)["storageSource"].(dict)["generation"] = "999" }),
		"at most 20 seconds":                with(func(_, _, s dict) { s["timeoutSeconds"] = 60 }),
		"128 MiB of memory":                 with(func(_, _, s dict) { s["availableMemory"] = "1Gi" }),
		"PORT is reserved":                  with(func(_, _, s dict) { s["environmentVariables"] = dict{"PORT": "1"} }),
		"does not begin with X_GOOGLE_":     with(func(_, _, s dict) { s["environmentVariables"] = dict{"X_GOOGLE_A": "1"} }),
		"limit of the simulator, 7168":      with(func(_, _, s dict) { s["environmentVariables"] = dict{"A": strings.Repeat("x", maxVariables)} }),
		"can only be ALLOW_ALL":             with(func(_, _, s dict) { s["ingressSettings"] = "ALLOW_INTERNAL_ONLY" }),
		"serviceConfig.serviceAccountEmail": with(func(_, _, s dict) { s["serviceAccountEmail"] = "a@example.com" }),
		"one filter, for the attribute":     with(func(f, _, _ dict) { f["eventTrigger"] = dict{"eventType": "google.cloud.storage.object.v1.finalized"} }),
		"does not deliver events": with(func(f, _, _ dict) {
			f["eventTrigger"] = trigger("google.cloud.pubsub.topic.v1.messagePublished", "sources", "us")
		}),
		"does not exist in the project": with(func(f, _, _ dict) {
			f["eventTrigger"] = trigger("google.cloud.storage.object.v1.finalized", "others", "us")
		}),
		"is in us and the trigger": with(func(f, _, _ dict) {
			f["eventTrigger"] = trigger("google.cloud.storage.object.v1.finalized", "sources", "us-east1")
		}),
		"no trigger region": with(func(f, _, _ dict) {
			f["eventTrigger"] = trigger("google.cloud.storage.object.v1.finalized", "sources", "global")
		}),
		"eventTrigger.serviceAccountEmail": with(func(f, _, _ dict) { f["eventTrigger"] = dict{"serviceAccountEmail": "a@example.com"} }),
		"environment can only be GEN_2":    with(func(f, _, _ dict) { f["environment"] = 1 }),
	} {
		reply := f.call(400, "POST", path, body)["error"].(dict)
		if !strings.Contains(reply["message"].(string), want) {
			t.Errorf("%v, want %s", reply, want)
		}
	}
	for _, id := range []string{"abc", "Upper", "1abc", "abcd-", strings.Repeat("a", 64)} {
		f.call(400, "POST", base+"functions?functionId="+id, spec("good.tar.gz", nil))
	}
	if all := f.call(200, "GET", base+"functions", nil); len(all) != 0 {
		t.Error(all)
	}
	f.call(200, "POST", path, spec("good.tar.gz", nil))
	f.call(409, "POST", path, spec("good.tar.gz", nil))
	f.call(501, "POST", base+"functions:generateUploadUrl", dict{})
	f.call(501, "GET", base[:len(base)-1], nil)
	if got := f.call(200, "GET", base+"runtimes", nil)["runtimes"].([]any); got[0].(dict)["name"] != "python312" {
		t.Error(got)
	}

	// Two changes at a time: the one that read an older state loses.
	before, err := f.one(t.Context(), "us-central1", "made")
	if err != nil {
		t.Fatal(err)
	}
	f.call(200, "PATCH", base+"functions/made?updateMask=serviceConfig", dict{"serviceConfig": dict{"timeoutSeconds": 3}})
	after := before
	err = f.region.Transact(t.Context(), func(tx *sql.Tx) error { return f.save(tx, &after, &before) })
	if err == nil || !strings.Contains(err.Error(), "at the same time") {
		t.Error(err)
	}
}

// The server cuts a request after 30 seconds, so the wait for the interpreter
// and the run must end before.
func TestARequestThatWaitsGetsAnAnswer(t *testing.T) {
	f := newFixture(t)
	f.upload("main.zip", zipped("main.py", "import time\ndef function(request):\n    time.sleep(3 if request.path == '/slow' else 0)\n    return 'ok'\n"))
	f.call(200, "POST", base+"functions?functionId=made", spec("main.zip", nil))
	if f.answer != maxAnswer || f.wait != maxWait || maxAnswer > 25*time.Second || maxWait >= maxAnswer {
		t.Fatal(f.wait, f.answer)
	}
	first := make(chan string)
	go func() {
		w := httptest.NewRecorder()
		f.Handler(host).ServeHTTP(w, httptest.NewRequest("GET", host+"made/slow", nil))
		first <- fmt.Sprint(w.Code, " ", w.Body)
	}()
	for f.waiting.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // The first one has the interpreter.
	other, err := New(f.db, f.config)
	if err != nil {
		t.Fatal(err)
	}
	other.answer = 50 * time.Millisecond
	other.config.Python = func(ctx context.Context) (*pythonruntime.Runtime, error) { <-ctx.Done(); return nil, ctx.Err() }
	if got := f.send(429, other.Handler(host), "GET", host+"made", "").Body.String(); !strings.Contains(got, "still starting") {
		t.Error(got)
	}
	other.config.Python = f.config.Python
	for _, limits := range [][2]time.Duration{{100 * time.Millisecond, maxAnswer}, {maxWait, 100 * time.Millisecond}} {
		other.wait, other.answer = limits[0], limits[1]
		if got := f.send(429, other.Handler(host), "GET", host+"made", "").Body.String(); !strings.Contains(got, "was busy") {
			t.Error(got)
		}
	}
	if got := <-first; got != "200 ok" {
		t.Error(got)
	}
	f.answer = 2 * time.Second
	if got := f.send(504, f.Handler(host), "GET", host+"made/slow", "").Body.String(); !strings.Contains(got, "within 2s, the limit") {
		t.Error(got)
	}
	f.upload("slow.zip", zipped("main.py", "import time\ntime.sleep(3)\ndef function(request):\n    return 'ok'\n"))
	if got := f.call(400, "POST", base+"functions?functionId=more", spec("slow.zip", nil)); !strings.Contains(fmt.Sprint(got), "within 2s, the limit") {
		t.Error(got)
	}
}

// Requests that wait for the interpreter are bounded.
func TestTooManyRequestsWait(t *testing.T) {
	f := newFixture(t)
	f.upload("main.zip", zipped("main.py", "def function(request):\n    return 'ok'\n"))
	f.call(200, "POST", base+"functions?functionId=made", spec("main.zip", nil))
	f.waiting.Store(maxWaiting)
	f.send(429, f.Handler(host), "GET", host+"made", "")
	if got := f.Receive(t.Context(), "us-central1", "made", eventarc.Event{Data: []byte("{}")}); !got.Busy {
		t.Error(got)
	}
	f.waiting.Store(0)
	f.send(200, f.Handler(host), "GET", host+"made", "")
	if got := f.waiting.Load(); got != 0 {
		t.Error(got)
	}
	if _, err := f.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO gcp_cloudfunctions_functions(project,location,id,spec,code,kind,entry,revision)
		SELECT project,location,'copy-'||i,spec,code,kind,entry,revision FROM gcp_cloudfunctions_functions, n`, maxFunctions-1); err != nil {
		t.Fatal(err)
	}
	f.call(429, "POST", base+"functions?functionId=more", spec("main.zip", nil))
}
