package cloudtasks

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// client calls the engine at a time that the test sets. The application
// answers with code.
type client struct {
	*testing.T
	e    *Engine
	now  time.Time
	code int
	sent *appengine.Target
	with map[string]string // the headers of sent
}

func newClient(t *testing.T) *client {
	db, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c := &client{T: t, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	if c.e, err = New(db.Database(), Config{Project: "demo", Owner: "owner", Locations: []string{"us-central1", "us-east1"}, Now: func() time.Time { return c.now },
		Subject: func(context.Context) (string, bool) { return "owner", true },
		Route: func(_ context.Context, r *appengine.Routing) (string, appengine.Routing, error) {
			full := appengine.Routing{Host: "demo.uc.r.appspot.com"}
			if r != nil {
				full.Service, full.Version = r.Service, r.Version
			}
			return "us-central1", full, nil
		},
		Send: func(_ context.Context, t *appengine.Target, marks [][2]string) (appengine.Outcome, error) {
			c.sent, c.with = t, maps.Clone(t.Headers)
			for _, h := range marks {
				c.with[h[0]] = h[1]
			}
			return appengine.NewOutcome(c.code, "said the application"), nil
		}}); err != nil {
		t.Fatal(err)
	}
	return c
}

const jobs = "us-central1/queues/jobs"

func (c *client) call(code int, method, path, body string) (reply map[string]any) {
	c.Helper()
	r := httptest.NewRequest(method, Prefix+"projects/demo/locations/"+path, strings.NewReader(strings.ReplaceAll(body, "@", "projects/demo/locations/us-central1/queues/")))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c.e.ServeHTTP(w, r)
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != code {
		c.Fatalf("%s %s %.300s: %d %s, want %d", method, path, body, w.Code, w.Body, code)
	}
	return reply
}

// send makes the attempt that is due, and none before the time passes.
func (c *client) send(after time.Duration, code int) map[string]string {
	c.Helper()
	c.sent, c.code = nil, code
	if after > 0 {
		c.now = c.now.Add(after - time.Millisecond)
		c.idle()
		c.now = c.now.Add(time.Millisecond)
	}
	if sent, wait, err := c.e.sendNext(c.Context()); !sent || err != nil {
		c.Fatal("nothing was sent", wait, err)
	}
	return c.with
}

func (c *client) idle() {
	c.Helper()
	if sent, _, err := c.e.sendNext(c.Context()); sent || err != nil {
		c.Fatal("a task was sent too early", c.sent, err)
	}
}

// A task goes to the application until a reply is a success, with the headers
// that a handler reads and after waits that follow the queue.
func TestTaskIsSentUntilSuccess(t *testing.T) {
	c := newClient(t)
	made := c.call(200, "POST", "us-central1/queues", `{"name":"@jobs","retryConfig":{"minBackoff":"2s","maxBackoff":"5s","maxDoublings":1},"appEngineRoutingOverride":{"service":"worker","version":"v1"}}`)
	if made["state"] != "RUNNING" || made["retryConfig"].(map[string]any)["maxAttempts"] != 100.0 || made["appEngineRoutingOverride"].(map[string]any)["host"] != "demo.uc.r.appspot.com" {
		t.Fatal(made)
	}
	// No doubling is a value of its own, not a member that was left out.
	linear := c.call(200, "POST", "us-central1/queues", `{"name":"@linear","retryConfig":{"maxDoublings":0}}`)
	if doublings := linear["retryConfig"].(map[string]any)["maxDoublings"]; doublings != 0.0 {
		t.Fatal(linear)
	}
	const task = `{"task":{"name":"@jobs/tasks/one","scheduleTime":"2026-01-02T03:04:15Z","appEngineHttpRequest":{"relativeUri":"/work?n=1","body":"aGk=","headers":{"x-note":"n"},"appEngineRouting":{"service":"other"}}}}`
	c.call(200, "POST", jobs+"/tasks", task)
	c.call(409, "POST", jobs+"/tasks", task)
	first := c.send(10*time.Second, 500)
	if c.sent.AppEngineRouting.Service != "worker" || c.sent.HTTPMethod != "POST" || c.sent.RelativeURI != "/work?n=1" || string(c.sent.Body) != "hi" || first["x-note"] != "n" || first["Content-Type"] != "application/octet-stream" ||
		first["X-AppEngine-QueueName"] != "jobs" || first["X-AppEngine-TaskName"] != "one" || first["X-AppEngine-TaskRetryCount"] != "0" || first["X-AppEngine-TaskETA"] != "1767323055.000000" || first["X-AppEngine-TaskPreviousResponse"] != "" {
		t.Fatal(c.sent)
	}
	if second := c.send(2*time.Second, 404); second["X-AppEngine-TaskRetryCount"] != "1" || second["X-AppEngine-TaskExecutionCount"] != "1" || second["X-AppEngine-TaskPreviousResponse"] != "500" {
		t.Fatal(second)
	}
	got := c.call(200, "GET", jobs+"/tasks/one?responseView=FULL", "")
	if last := got["lastAttempt"].(map[string]any)["responseStatus"].(map[string]any); got["dispatchCount"] != 2.0 || got["responseCount"] != 2.0 || last["code"] != 5.0 || got["scheduleTime"] != "2026-01-02T03:04:21Z" ||
		got["appEngineHttpRequest"].(map[string]any)["body"] != "aGk=" {
		t.Fatal(got)
	}
	if listed := c.call(200, "GET", jobs+"/tasks", "")["tasks"].([]any)[0].(map[string]any); listed["view"] != "BASIC" || listed["appEngineHttpRequest"].(map[string]any)["body"] != nil {
		t.Fatal(listed)
	}
	c.send(4*time.Second, 200)
	c.call(404, "GET", jobs+"/tasks/one", "")
	c.now = c.now.Add(59 * time.Minute)
	c.call(409, "POST", jobs+"/tasks", task)
	c.now = c.now.Add(time.Minute)
	c.call(200, "POST", jobs+"/tasks", task)
}

// A pause and the rate hold tasks back, except one that is run by hand.
func TestPauseRateAndRun(t *testing.T) {
	c := newClient(t)
	c.call(200, "PATCH", jobs, `{"rateLimits":{"maxDispatchesPerSecond":0.5},"retryConfig":{"maxAttempts":1}}`)
	add := func(id string) {
		c.call(200, "POST", jobs+"/tasks", `{"task":{"name":"@jobs/tasks/`+id+`","appEngineHttpRequest":{}}}`)
		c.now = c.now.Add(time.Millisecond)
	}
	add("a")
	add("b")
	c.call(200, "POST", jobs+":pause", `{}`)
	c.idle()
	c.call(200, "POST", jobs+"/tasks/b:run", `{}`)
	if got := c.send(0, 500); got["X-AppEngine-TaskName"] != "b" {
		t.Fatal(got)
	}
	c.call(404, "GET", jobs+"/tasks/b", "") // The only attempt failed.
	c.call(200, "POST", jobs+":resume", `{}`)
	add("c")
	c.send(0, 200)
	if got := c.send(2*time.Second, 200); got["X-AppEngine-TaskName"] != "c" {
		t.Fatal(got)
	}
	// Queues take turns: a full one does not hold back the others.
	c.call(200, "POST", "us-central1/queues", `{"name":"@full"}`)
	c.call(200, "POST", "us-central1/queues", `{"name":"@late"}`)
	for _, queue := range []string{"full", "full", "full", "late"} {
		c.call(200, "POST", "us-central1/queues/"+queue+"/tasks", `{"task":{"appEngineHttpRequest":{}}}`)
	}
	turns := ""
	for range 4 {
		turns += c.send(0, 200)["X-AppEngine-QueueName"] + " "
	}
	if turns != "full late full full " {
		t.Fatal(turns)
	}
	add("d")
	if purged := c.call(200, "POST", jobs+":purge", `{}`); purged["purgeTime"] == nil {
		t.Fatal(purged)
	}
	if left := c.call(200, "GET", jobs+"/tasks", ""); len(left) != 0 {
		t.Fatal(left)
	}
}

// An attempt that a stop interrupts is made again, and a task that is deleted
// while it is sent stays deleted.
func TestInterruptedAttempt(t *testing.T) {
	c := newClient(t)
	c.call(200, "POST", "us-central1/queues", `{"name":"@jobs"}`)
	c.call(200, "POST", jobs+"/tasks", `{"task":{"name":"@jobs/tasks/one","appEngineHttpRequest":{}}}`)
	if _, taken, _, err := c.e.take(c.Context()); err != nil || taken == nil {
		t.Fatal(taken, err)
	}
	if again := c.send(0, 500); again["X-AppEngine-TaskRetryCount"] != "1" || again["X-AppEngine-TaskExecutionCount"] != "0" {
		t.Fatal(again)
	}
	c.now = c.now.Add(time.Hour)
	q, taken, _, err := c.e.take(c.Context())
	if err != nil {
		t.Fatal(err)
	}
	c.call(200, "DELETE", jobs+"/tasks/one", "")
	if err := c.e.finish(c.Context(), q, taken, appengine.NewOutcome(500, "")); err != nil {
		t.Fatal(err)
	}
	c.call(404, "GET", jobs+"/tasks/one", "")
	c.call(200, "DELETE", jobs, "")
	c.call(404, "GET", jobs, "")
}

// A run that was asked for in a paused queue is made again after a stop, and
// once more when a caller asked again during the attempt.
func TestInterruptedRunOfAPausedQueue(t *testing.T) {
	c := newClient(t)
	c.call(200, "POST", "us-central1/queues", `{"name":"@jobs"}`)
	c.call(200, "POST", jobs+":pause", `{}`)
	c.call(200, "POST", jobs+"/tasks", `{"task":{"name":"@jobs/tasks/one","appEngineHttpRequest":{}}}`)
	c.call(200, "POST", jobs+"/tasks/one:run", `{}`)
	if _, taken, _, err := c.e.take(c.Context()); err != nil || taken == nil {
		t.Fatal(taken, err)
	}
	q, taken, _, err := c.e.take(c.Context()) // after the restart
	if err != nil || taken == nil || taken.dispatches != 2 {
		t.Fatal(taken, err)
	}
	c.call(200, "POST", jobs+"/tasks/one:run", `{}`)
	if err := c.e.finish(c.Context(), q, taken, appengine.NewOutcome(500, "")); err != nil {
		t.Fatal(err)
	}
	c.send(0, 500)
	c.now = c.now.Add(time.Hour)
	c.idle()
}

// A queue that cannot be read holds back no other, and can be deleted. The
// slowest rate is slow.
func TestDamagedAndSlowQueues(t *testing.T) {
	c := newClient(t)
	c.call(200, "POST", "us-central1/queues", `{"name":"@bad"}`)
	c.call(200, "POST", "us-central1/queues", `{"name":"@jobs","rateLimits":{"maxDispatchesPerSecond":"1e-300"}}`)
	for _, queue := range []string{"bad", "jobs", "jobs"} {
		c.call(200, "POST", "us-central1/queues/"+queue+"/tasks", `{"task":{"appEngineHttpRequest":{}}}`)
	}
	if _, err := c.e.db.Exec("UPDATE gcp_cloudtasks_queues SET spec='{}' WHERE id='bad'"); err != nil {
		t.Fatal(err)
	}
	c.send(0, 200)
	c.now = c.now.Add(time.Hour)
	c.idle()
	// A task that cannot be read is left out as well.
	if _, err := c.e.db.Exec("UPDATE gcp_cloudtasks_tasks SET spec='' WHERE queue=(SELECT seq FROM gcp_cloudtasks_queues WHERE id='jobs')"); err != nil {
		t.Fatal(err)
	}
	c.call(200, "PATCH", jobs, `{"rateLimits":{"maxDispatchesPerSecond":5}}`)
	c.call(200, "POST", jobs+"/tasks", `{"task":{"appEngineHttpRequest":{}}}`)
	c.now = c.now.Add(time.Second)
	c.idle()
	c.send(0, 200)
	c.idle()
	c.call(200, "DELETE", "us-central1/queues/bad", "")
	c.call(404, "DELETE", "us-central1/queues/bad", "")
}

func TestRefusedTasks(t *testing.T) {
	c := newClient(t)
	c.call(200, "POST", "us-central1/queues", `{"name":"@jobs"}`)
	c.call(200, "POST", "us-east1/queues", `{"name":"projects/demo/locations/us-east1/queues/jobs"}`)
	c.call(400, "POST", "us-east1/queues/jobs/tasks", `{"task":{"appEngineHttpRequest":{}}}`) // The application is elsewhere.
	for _, task := range []string{`{}`, `{"httpRequest":{"url":"https://example.com/"}}`, `{"appEngineHttpRequest":{"relativeUri":"//a b"}}`, `{"appEngineHttpRequest":{"relativeUri":"work"}}`, `{"appEngineHttpRequest":{"relativeUri":"/a#b"}}`,
		`{"appEngineHttpRequest":{"httpMethod":"GET","body":"aGk="}}`, `{"appEngineHttpRequest":{"headers":{"X-AppEngine-TaskName":"x"}}}`, `{"appEngineHttpRequest":{"headers":{"host":"x"}}}`,
		`{"appEngineHttpRequest":{"headers":{"a":"1","A":"2"}}}`, `{"appEngineHttpRequest":{},"scheduleTime":"2026-02-02T00:00:00Z"}`, `{"appEngineHttpRequest":{},"dispatchDeadline":"14s"}`,
		`{"appEngineHttpRequest":{},"name":"@other/tasks/a"}`, fmt.Sprintf(`{"appEngineHttpRequest":{"body":%q}}`, strings.Repeat("AAAA", 22000))} {
		c.call(400, "POST", jobs+"/tasks", `{"task":`+task+`}`)
	}
	c.idle()
	c.call(200, "POST", jobs+"/tasks", `{"task":{"appEngineHttpRequest":{"httpMethod":2}}}`)
	if _, err := c.e.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO gcp_cloudtasks_tasks(queue, id, named, bytes, created, due, spec, body) SELECT queue, 'more' || i, 0, bytes, created, due, spec, body FROM gcp_cloudtasks_tasks, n`, queueTasks); err != nil {
		t.Fatal(err)
	}
	c.call(429, "POST", jobs+"/tasks", `{"task":{"appEngineHttpRequest":{}}}`)
}

func TestRetryLimits(t *testing.T) {
	seconds := func(n int) *rest.Duration { d := rest.Duration(time.Duration(n) * time.Second); return &d }
	for _, c := range []struct {
		most, limit, attempts, passed int
		over                          bool
	}{{3, 0, 2, 99, false}, {3, 0, 3, 0, true}, {-1, 0, 999, 999, false}, {-1, 60, 1, 60, true}, {-1, 60, 9, 59, false}, {3, 60, 3, 59, false}, {3, 60, 2, 60, false}, {3, 60, 3, 60, true}} {
		r := retryConfig{MaxAttempts: c.most}
		if c.limit > 0 {
			r.MaxRetryDuration = seconds(c.limit)
		}
		if got := r.over(c.attempts, time.Duration(c.passed)*time.Second); got != c.over {
			t.Errorf("%+v: %t", c, got)
		}
	}
}
