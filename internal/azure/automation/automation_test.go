package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	version = "?api-version=2024-10-23"
	account = datatest.Group + "/providers/Microsoft.Automation/automationAccounts/account-1"
)

var interpreter = sync.OnceValues(func() (*pythonruntime.Runtime, error) { return pythonruntime.New(context.Background()) })

// host is a state file with an automation account, whose worker the test calls.
type host struct {
	*datatest.Host
	t *testing.T
	e *Engine
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{t: t}
	h.Host = datatest.NewIn(t, "Microsoft.Automation/automationAccounts", func(db *sql.DB, cfg dataplane.Config, catalog *arm.Engine) (_ http.Handler, err error) {
		h.e, err = New(db, Config{Catalog: catalog, Now: cfg.Now, Python: func(context.Context) (*pythonruntime.Runtime, error) { return interpreter() }})
		return http.NotFoundHandler(), err
	})
	h.Resource("2024-10-23", "account-1", map[string]any{"location": "eastus", "properties": map[string]any{"sku": map[string]any{"name": "Basic"}}})
	return h
}

// want sends a request below the account and checks its status and body.
func (h *host) want(request string, body any, status int, parts ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	method, path, _ := strings.Cut(request, " ")
	w := h.Manage(method, account+path+version, body)
	datatest.Check(h.t, request, w, status, parts...)
	return w
}

// runbook publishes a runbook.
func (h *host) runbook(name, text string) {
	h.t.Helper()
	h.want("PUT /runbooks/"+name, map[string]any{"properties": map[string]any{"runbookType": "Python3", "draft": map[string]any{}}}, 201, `"state":"New"`, `"inEdit":true`, `"location":"eastus"`)
	h.want("PUT /runbooks/"+name+"/draft/content", text, 202)
	h.want("POST /runbooks/"+name+"/publish", nil, 202)
}

func start(runbook string, parameters map[string]string) map[string]any {
	return map[string]any{"properties": map[string]any{"runbook": map[string]any{"name": runbook}, "parameters": parameters}}
}

// work runs every job that waits.
func (h *host) work() {
	h.t.Helper()
	for {
		worked, err := h.e.work(context.Background())
		if err != nil {
			h.t.Fatal(err)
		}
		if !worked {
			return
		}
	}
}

const script = `
import os, sys
print("hello", sys.argv[1:])
print("ERROR: one")
print("VERBOSE: hidden")
print("bye", "PATH" in os.environ)
if "fail" in sys.argv:
    raise ValueError("on purpose")
`

// A runbook goes from its draft to its jobs, and a job keeps the text and the
// result that it had.
func TestJobs(t *testing.T) {
	h := newHost(t)
	h.want("PUT /jobs/early", start("Hello", nil), 404, "runbook")
	h.want("PUT /runbooks/Hello", map[string]any{"properties": map[string]any{"runbookType": "Python3"}}, 201)
	h.want("PUT /jobs/early", start("Hello", nil), 400, "not published")
	h.want("POST /runbooks/Hello/publish", nil, 400, "no draft")
	h.want("DELETE /runbooks/Hello", nil, 200)
	h.runbook("Hello", script)
	h.want("GET /runbooks/hello", nil, 200, `"state":"Published"`)
	h.want("GET /runbooks/Hello/draft/content", nil, 404)

	parameters := map[string]string{"[PARAMETER 10]": "j", "[PARAMETER 2]": "b", "[PARAMETER 1]": "a"}
	h.want("PUT /jobs/first", start("hello", parameters), 201, `"status":"New"`, `"name":"Hello"`, `"provisioningState":"Processing"`)
	h.want("PUT /jobs/FIRST", start("hello", nil), 409)
	h.want("PUT /jobs/second", start("Hello", map[string]string{"a": "fail"}), 201)
	h.want("PUT /runbooks/Hello/draft/content", "print('new')", 202)
	h.want("GET /runbooks/Hello", nil, 200, `"state":"Edit"`, `"inEdit":true`)
	h.want("POST /runbooks/Hello/publish", nil, 202)
	h.work()
	h.want("GET /jobs/first", nil, 200, `"status":"Completed"`, `"startTime"`, `"endTime"`, `"[PARAMETER 2]":"b"`)
	if out := h.want("GET /jobs/first/output", nil, 200).Body.String(); out != "hello ['a', 'b', 'j']\nbye False\n" {
		t.Fatalf("%q", out)
	}
	h.want("GET /jobs/first/runbookContent", nil, 200, "sys.argv")
	h.want("GET /runbooks/Hello/content", nil, 200, "print('new')")
	list := h.want("GET /jobs/first/streams", nil, 200, `"streamType":"Error"`, `"summary":"ERROR: one"`)
	if strings.Contains(list.Body.String(), "hidden") {
		t.Fatal(list.Body)
	}
	var records struct {
		Value []struct{ Properties struct{ JobStreamID string } }
	}
	if err := json.Unmarshal(list.Body.Bytes(), &records); err != nil || len(records.Value) != 3 {
		t.Fatal(err, list.Body)
	}
	h.want("GET /jobs/first/streams/"+records.Value[1].Properties.JobStreamID, nil, 200, `"streamText":"ERROR: one"`)
	h.want("GET /jobs/second", nil, 200, `"status":"Failed"`, "ValueError: on purpose")
	h.want("POST /jobs/second/stop", nil, 409)

	// Drafts, and a job that never starts.
	h.want("POST /runbooks/Hello/draft/undoEdit", nil, 200)
	h.want("PUT /runbooks/Hello/draft/content", "\x00", 400)
	h.want("PUT /runbooks/Hello/draft/content", strings.Repeat("#", maxContent+1), 413)
	h.want("PUT /jobs/third", start("Hello", nil), 201)
	h.want("POST /jobs/third/stop", nil, 200)
	h.want("PUT /jobs/fourth", start("Hello", nil), 201)
	if _, err := h.DB().Exec("UPDATE azure_automation_jobs SET status='Running' WHERE name='fourth'"); err != nil {
		t.Fatal(err)
	}
	h.Restart()
	h.work()
	h.want("GET /jobs/third", nil, 200, `"status":"Stopped"`)
	h.want("GET /jobs/fourth", nil, 200, `"status":"Failed"`, interrupted)

	// Jobs that ended give way to new ones, and too many that wait do not.
	for i := range maxJobs + 5 {
		h.want("PUT /jobs/many-"+strings.Repeat("x", i%90)+string(rune('a'+i/90)), start("Hello", nil), 201)
		if _, err := h.DB().Exec("UPDATE azure_automation_jobs SET ended=1,status='Completed' WHERE ended=0"); err != nil {
			t.Fatal(err)
		}
	}
	h.want("GET /jobs/first", nil, 404)
	for i := range maxOpenJobs {
		h.want("PUT /jobs/open-"+string(rune('a'+i)), start("Hello", nil), 201)
	}
	h.want("PUT /jobs/open-", start("Hello", nil), 429)
	h.want("GET /jobs/many-"+strings.Repeat("x", 14)+"b", nil, 200)

	h.Subject = "other"
	h.want("GET /jobs", nil, 403)
	h.Subject = "owner"
	h.want("DELETE ", nil, 200)
	for _, table := range []string{"runbooks", "schedules", "links", "jobs"} {
		var n int
		if err := h.DB().QueryRow("SELECT count(*) FROM azure_automation_" + table).Scan(&n); err != nil || n != 0 {
			t.Error(table, n, err)
		}
	}
}

// A job that runs ends when a request stops it.
func TestStop(t *testing.T) {
	h := newHost(t)
	h.runbook("Loop", "while True: pass")
	h.want("PUT /jobs/loop", start("Loop", nil), 201)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.e.work(context.Background())
	}()
	for deadline := time.Now().Add(time.Minute); !strings.Contains(h.want("GET /jobs/loop", nil, 200).Body.String(), `"status":"Running"`); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the job does not start")
		}
	}
	h.want("POST /jobs/loop/stop", nil, 200)
	<-done
	h.want("GET /jobs/loop", nil, 200, `"status":"Stopped"`)
}

// A schedule starts its runbooks once for each of its times, also when the
// simulator was off, and shows the next one.
func TestSchedules(t *testing.T) {
	h := newHost(t)
	h.runbook("Hello", "print('hello')")
	at := func(minutes int) string { return h.Now.Add(time.Duration(minutes) * time.Minute).Format(time.RFC3339) }
	first, second := at(60), at(120)
	hourly := map[string]any{"startTime": first, "frequency": "Hour", "interval": 1}
	h.want("PUT /schedules/Every%20hour", map[string]any{"name": "Every hour", "properties": hourly}, 201, `"nextRun":"`+first+`"`, `"isEnabled":true`, `"expiryTime":"9999`, `"timeZone":"UTC"`)
	h.want("PUT /schedules/late", map[string]any{"name": "late", "properties": map[string]any{"startTime": at(-1), "frequency": "OneTime"}}, 400, "future")
	const id = "11111111-2222-4333-8444-555555555555"
	link := start("hello", map[string]string{"a": "b"})
	link["properties"].(map[string]any)["schedule"] = map[string]any{"name": "every hour"}
	h.want("PUT /jobSchedules/"+id, link, 201, `"name":"Every hour"`, `"name":"Hello"`)
	h.want("PUT /jobSchedules/"+id, link, 409)
	h.want("PUT /jobSchedules/none", link, 400)

	due := func(jobs int, next string) {
		t.Helper()
		for range 2 {
			if err := h.e.due(context.Background(), map[string]time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
		if n := strings.Count(h.want("GET /jobs", nil, 200).Body.String(), `"startedBy":"Every hour"`); n != jobs {
			t.Fatalf("%d jobs, not %d", n, jobs)
		}
		h.want("GET /schedules/Every%20hour", nil, 200, next)
	}
	due(0, `"nextRun":"`+first+`"`)
	h.Now = h.Now.Add(time.Hour)
	// The same request again keeps the time that is due.
	h.want("PUT /schedules/Every%20hour", map[string]any{"name": "Every hour", "properties": hourly}, 200, `"nextRun":"`+first+`"`)
	due(1, `"nextRun":"`+second+`"`)
	h.Restart()
	h.Now = h.Now.Add(5*time.Hour + time.Minute)
	due(2, `"nextRun":"`+at(59)+`"`)
	disabled := h.want("PATCH /schedules/Every%20hour", map[string]any{"properties": map[string]any{"isEnabled": false}}, 200, `"isEnabled":false`)
	if strings.Contains(disabled.Body.String(), `"nextRun"`) {
		t.Fatal(disabled.Body)
	}
	h.want("PUT /schedules/Every%20hour", map[string]any{"name": "Every hour", "properties": hourly}, 200, `"isEnabled":false`)
	h.Now = h.Now.Add(2 * time.Hour)
	due(2, `"isEnabled":false`)
	h.want("PATCH /schedules/Every%20hour", map[string]any{"properties": map[string]any{"isEnabled": true}}, 200, `"nextRun":"`+at(59)+`"`)
	h.want("DELETE /schedules/Every%20hour", nil, 200)
	h.want("GET /jobSchedules/"+id, nil, 404)
}
