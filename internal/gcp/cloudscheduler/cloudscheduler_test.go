package cloudscheduler

import (
	"context"
	"encoding/json"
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

func TestSchedule(t *testing.T) {
	for _, c := range []struct{ schedule, zone, after, want string }{
		{"*/20 * * * *", "", "2026-01-02T03:20:00Z", "2026-01-02T03:40:00Z"},
		{"0 0-12/2 * * *", "utc", "2026-01-02T12:00:00Z", "2026-01-03T00:00:00Z"},
		{"30 9 * * MON-FRI", "Asia/Tokyo", "2026-01-02T00:30:00Z", "2026-01-05T00:30:00Z"},
		{"0 0 1 * SAT", "", "2026-01-31T00:00:00Z", "2026-02-01T00:00:00Z"}, // one of two restricted days is enough
		{"0 0 */10 * 1", "", "2026-01-02T00:00:00Z", "2026-01-05T00:00:00Z"},
		{"0 0 * * 7", "", "2026-01-01T00:00:00Z", "2026-01-04T00:00:00Z"},
		{"0 0 1 JAN,APR,JUL,OCT *", "", "2026-01-02T00:00:00Z", "2026-04-01T00:00:00Z"},
		{"0 0 29 2 *", "", "2096-02-29T00:00:00Z", "2104-02-29T00:00:00Z"},
		{"30 2 * * *", "America/New_York", "2026-03-07T12:00:00Z", "2026-03-09T06:30:00Z"},   // no 2:30 on the 8th
		{"30 1 * * *", "America/New_York", "2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z"},   // 1:30 comes twice
		{"0 12 4 11 *", "America/Sao_Paulo", "2018-11-01T00:00:00Z", "2018-11-04T14:00:00Z"}, // no midnight on the 4th
		{"0 0 30 2 *", "", "2026-01-01T00:00:00Z", ""},
	} {
		parsed, err := parseCron(c.schedule, c.zone)
		if err != nil {
			t.Fatal(c.schedule, err)
		}
		after, _ := time.Parse(time.RFC3339, c.after)
		if got, comes := parsed.next(after); comes != (c.want != "") || comes && got.Format(time.RFC3339) != c.want {
			t.Errorf("%s in %q after %s: %s, want %s", c.schedule, c.zone, c.after, got, c.want)
		}
	}
	for _, schedule := range []string{"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "5-5 * * * *", "9-3 * * * *", "5/10 * * * *", "*/0 * * * *", "*/60 * * * *",
		", * * * *", "- * * * *", "+5 * * * *", "* * L * *", "* * * jan *", "* * * * SAT-SUN", "every 5 minutes", "@daily", strings.Repeat("1,", 300) + "1 * * * *"} {
		if _, err := parseCron(schedule, ""); err == nil {
			t.Errorf("%.40q was taken", schedule)
		}
	}
	for _, zone := range []string{"Local", "localtime", "posixrules", "../../etc/passwd", "Asia/Nowhere", strings.Repeat("a", 65)} {
		if _, err := parseCron("* * * * *", zone); err == nil {
			t.Errorf("%q was taken", zone)
		}
	}
}

// client calls the engine at a time that the test sets. The target answers
// with code.
type client struct {
	*testing.T
	e    *Engine
	now  time.Time
	code int
	runs []string // the messages and requests that the jobs sent
}

func newClient(t *testing.T) *client {
	db, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c := &client{T: t, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), code: 200}
	if c.e, err = New(db.Database(), Config{Project: "demo", Owner: "owner", Locations: []string{"us-central1", "us-east1"}, Now: func() time.Time { return c.now },
		Subject: func(context.Context) (string, bool) { return "owner", true },
		Route: func(_ context.Context, r *appengine.Routing) (string, appengine.Routing, error) {
			return "us-central1", appengine.Routing{Host: "demo.uc.r.appspot.com"}, nil
		},
		Send: func(_ context.Context, t *appengine.Target, marks [][2]string) (appengine.Outcome, error) {
			with := maps.Clone(t.Headers)
			for _, h := range marks {
				with[h[0]] = h[1]
			}
			c.runs = append(c.runs, string(t.HTTPMethod)+" "+t.RelativeURI+" "+with["X-CloudScheduler-JobName"]+" "+with["X-CloudScheduler-ScheduleTime"])
			return appengine.NewOutcome(c.code, "said the application"), nil
		},
		CheckMessage: func(topic string, _ []byte, _ map[string]string) error {
			if topic == "" {
				return rest.Invalid("no topic")
			}
			return nil
		},
		Publish: func(_ context.Context, topic string, data []byte, attributes map[string]string) (string, error) {
			c.runs = append(c.runs, topic+" "+string(data)+" "+attributes["k"])
			if c.code != 200 {
				return "", &rest.Error{Code: c.code, Message: "no"}
			}
			return "1", nil
		}}); err != nil {
		t.Fatal(err)
	}
	return c
}

const job1 = "us-central1/jobs/one"

func (c *client) call(code int, method, path, body string) (reply map[string]any) {
	c.Helper()
	r := httptest.NewRequest(method, Prefix+"projects/demo/locations/"+path, strings.NewReader(strings.ReplaceAll(body, "@", "projects/demo/locations/us-central1/jobs/")))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c.e.ServeHTTP(w, r)
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != code {
		c.Fatalf("%s %s %.300s: %d %s, want %d", method, path, body, w.Code, w.Body, code)
	}
	return reply
}

// at runs all that is due at a time of the day and checks what was sent.
func (c *client) at(clock string, code int, want ...string) {
	c.Helper()
	day, err := time.Parse(time.TimeOnly, clock)
	if err != nil {
		c.Fatal(err)
	}
	c.runs, c.code = nil, code
	c.now = time.Date(2026, 1, 2, day.Hour(), day.Minute(), day.Second(), 0, time.UTC)
	for kind := range kinds {
		for ran := true; ran; {
			if ran, _, err = c.e.runNext(c.Context(), kind); err != nil {
				c.Fatal(err)
			}
		}
	}
	if strings.Join(c.runs, "|") != strings.Join(want, "|") {
		c.Fatalf("at %s: %q, want %q", clock, c.runs, want)
	}
}

func (c *client) shows(member, want string) {
	c.Helper()
	got, _ := json.Marshal(c.call(200, "GET", job1, "")[member])
	if string(got) != want {
		c.Fatalf("%s is %s, want %s", member, got, want)
	}
}

// A job sends at the times of its schedule and retries a failure until the
// next one, and the time in the header stays that of the schedule.
func TestJobRunsOnScheduleAndRetries(t *testing.T) {
	c := newClient(t)
	made := c.call(200, "POST", "us-central1/jobs", `{"name":"@one","schedule":"*/10 * * * *","appEngineHttpTarget":{"httpMethod":"GET","relativeUri":"/tick#x"},"retryConfig":{"retryCount":2,"minBackoffDuration":"60s"}}`)
	if made["scheduleTime"] != "2026-01-02T03:10:00Z" || made["state"] != "ENABLED" || made["timeZone"] != "UTC" || made["retryConfig"].(map[string]any)["maxDoublings"] != 5.0 {
		t.Fatal(made)
	}
	c.at("03:09:59", 200)
	c.at("03:10:02", 500, "GET /tick#x one 2026-01-02T03:10:00Z")
	c.shows("status", `{"code":13,"message":"HTTP status code 500: said the application"}`)
	c.shows("scheduleTime", `"2026-01-02T03:11:02Z"`)
	c.at("03:11:01", 200)
	c.at("03:11:02", 503, "GET /tick#x one 2026-01-02T03:10:00Z")
	c.at("03:13:02", 500, "GET /tick#x one 2026-01-02T03:10:00Z") // Error 503 is not counted.
	c.at("03:17:02", 500, "GET /tick#x one 2026-01-02T03:10:00Z")
	c.shows("scheduleTime", `"2026-01-02T03:20:00Z"`)
	c.at("03:20:00", 503, "GET /tick#x one 2026-01-02T03:20:00Z")
	c.at("03:21:00", 503, "GET /tick#x one 2026-01-02T03:20:00Z")
	c.at("03:23:00", 503, "GET /tick#x one 2026-01-02T03:20:00Z")
	c.at("03:27:00", 503, "GET /tick#x one 2026-01-02T03:20:00Z")
	c.shows("scheduleTime", `"2026-01-02T03:30:00Z"`) // The next retry would come after it.
	c.at("03:30:00", 200, "GET /tick#x one 2026-01-02T03:30:00Z")
	c.shows("status", `{}`)
	c.shows("lastAttemptTime", `"2026-01-02T03:30:00Z"`)
	// A stop skips the times that pass, but not an execution that it interrupted.
	c.now = c.now.Add(time.Hour)
	if err := c.e.resume(c.Context()); err != nil {
		t.Fatal(err)
	}
	c.shows("scheduleTime", `"2026-01-02T04:40:00Z"`)
	c.now = c.now.Add(10 * time.Minute)
	if taken, _, err := c.e.take(c.Context(), toAppEngine); err != nil || taken == nil {
		t.Fatal(taken, err)
	}
	c.now = c.now.Add(time.Hour)
	if err := c.e.resume(c.Context()); err != nil {
		t.Fatal(err)
	}
	c.at("05:45:00", 500, "GET /tick#x one 2026-01-02T04:40:00Z")
	c.at("05:47:00", 200, "GET /tick#x one 2026-01-02T04:40:00Z") // The retries go on as well.
	c.shows("scheduleTime", `"2026-01-02T05:50:00Z"`)
}

// The loops follow the clock without a request, and end with their context.
func TestRunFollowsTheClock(t *testing.T) {
	c := newClient(t)
	begin, sent := time.Now(), make(chan string)
	c.e.config.Now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 59, 800e6, time.UTC).Add(time.Since(begin)) }
	c.e.api.Config.Now = c.e.config.Now
	c.e.config.Publish = func(context.Context, string, []byte, map[string]string) (string, error) {
		sent <- "topic"
		return "1", nil
	}
	// A request that waits for a sandbox does not hold back the messages.
	c.e.config.Send = func(ctx context.Context, _ *appengine.Target, _ [][2]string) (appengine.Outcome, error) {
		sent <- "app"
		<-ctx.Done()
		return appengine.Outcome{}, ctx.Err()
	}
	c.call(200, "POST", "us-central1/jobs", `{"name":"@one","schedule":"5 * * * *","appEngineHttpTarget":{}}`)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.e.Run(ctx) }()
	if got := <-sent; got != "app" {
		t.Fatal(got)
	}
	c.call(200, "POST", "us-central1/jobs", `{"name":"@two","schedule":"0 0 1 1 *","pubsubTarget":{"topicName":"topic"}}`)
	c.call(200, "POST", "us-central1/jobs/two:run", "")
	if got := <-sent; got != "topic" {
		t.Fatal(got)
	}
	stop()
	<-done
	c.shows("status", "null")
}

func TestPauseRunAndPatch(t *testing.T) {
	c := newClient(t)
	c.call(200, "POST", "us-east1/jobs", `{"schedule":"0 0 1 1 *","pubsubTarget":{"topicName":"other","data":"aGk="}}`) // Pub/Sub has no region.
	c.call(200, "POST", "us-central1/jobs", `{"name":"@one","schedule":"*/10 * * * *","pubsubTarget":{"topicName":"topic","data":"aGk=","attributes":{"k":"v"}}}`)
	c.call(409, "POST", "us-central1/jobs", `{"name":"@one","schedule":"* * * * *","pubsubTarget":{"topicName":"topic","data":"aGk="}}`)
	c.call(400, "POST", job1+":resume", `{}`)
	c.call(200, "POST", job1+":pause", `{}`)
	c.call(400, "POST", job1+":pause", `{}`)
	c.at("03:10:00", 200)
	c.call(200, "POST", job1+":run", `{}`)
	c.at("03:10:01", 404, "topic hi v")
	c.shows("status", `{"code":5,"message":"HTTP status code 404: no"}`)
	c.shows("state", `"PAUSED"`)
	c.at("03:20:00", 200)
	c.call(200, "POST", job1+":resume", `{}`)
	c.at("03:30:00", 200, "topic hi v")
	c.call(200, "POST", job1+":run", `{}`)
	c.at("03:31:00", 200, "topic hi v")
	c.shows("scheduleTime", `"2026-01-02T03:40:00Z"`)
	// A change before the worker comes does not take the run away.
	c.call(200, "POST", job1+":run", `{}`)
	c.call(200, "POST", job1+":pause", `{}`)
	c.at("03:32:00", 200, "topic hi v")
	c.at("03:40:00", 200)
	c.call(200, "POST", job1+":run", `{}`)
	c.call(200, "PATCH", job1+"?updateMask=description", `{"description":"d"}`)
	c.at("03:41:00", 200, "topic hi v")
	c.call(200, "POST", job1+":resume", `{}`)
	c.call(400, "PATCH", job1+"?updateMask=state", `{"state":"PAUSED"}`)
	changed := c.call(200, "PATCH", job1+"?updateMask=appEngineHttpTarget,schedule,retryConfig.retryCount", `{"schedule":"5 4 * * *","appEngineHttpTarget":{"body":"aGk="},"retryConfig":{"retryCount":1}}`)
	if changed["pubsubTarget"] != nil || changed["scheduleTime"] != "2026-01-02T04:05:00Z" || changed["appEngineHttpTarget"].(map[string]any)["relativeUri"] != "/" || changed["retryConfig"].(map[string]any)["retryCount"] != 1.0 {
		t.Fatal(changed)
	}
	// The end of an attempt does not undo a change that came meanwhile.
	c.now = time.Date(2026, 1, 2, 4, 5, 0, 0, time.UTC)
	taken, _, err := c.e.take(c.Context(), toAppEngine)
	if err != nil || taken == nil {
		t.Fatal(taken, err)
	}
	c.call(200, "PATCH", job1+"?updateMask=schedule", `{"schedule":"0 5 * * *"}`)
	if err := c.e.finish(c.Context(), taken, appengine.NewOutcome(500, "")); err != nil {
		t.Fatal(err)
	}
	c.shows("scheduleTime", `"2026-01-02T05:00:00Z"`)
	// Nor does it undo a run that was asked for meanwhile.
	c.now = time.Date(2026, 1, 2, 5, 0, 0, 0, time.UTC)
	if taken, _, err = c.e.take(c.Context(), toAppEngine); err != nil || taken == nil {
		t.Fatal(taken, err)
	}
	c.call(200, "POST", job1+":run", `{}`)
	if err := c.e.finish(c.Context(), taken, appengine.NewOutcome(200, "")); err != nil {
		t.Fatal(err)
	}
	c.shows("scheduleTime", `"2026-01-02T05:00:00Z"`)
	c.call(200, "DELETE", job1, "")
	c.call(404, "GET", job1, "")
}

// A run of a paused job that a stop interrupts goes on, and so do its retries.
// A job that cannot be read holds back no other, and can be deleted.
func TestInterruptedRunOfAPausedJob(t *testing.T) {
	c := newClient(t)
	c.call(200, "POST", "us-central1/jobs", `{"name":"@bad","schedule":"* * * * *","pubsubTarget":{"topicName":"topic"}}`)
	c.call(200, "POST", "us-central1/jobs", `{"name":"@one","schedule":"0 * * * *","pubsubTarget":{"topicName":"topic","data":"aGk="},"retryConfig":{"retryCount":1}}`)
	if _, err := c.e.db.Exec("UPDATE gcp_cloudscheduler_jobs SET spec='{}' WHERE id='bad'"); err != nil {
		t.Fatal(err)
	}
	c.call(200, "POST", job1+":pause", `{}`)
	c.now = c.now.Add(time.Hour)
	c.call(200, "POST", job1+":run", `{}`)
	if taken, _, err := c.e.take(c.Context(), toPubSub); err != nil || taken == nil {
		t.Fatal(taken, err)
	}
	if err := c.e.resume(c.Context()); err != nil {
		t.Fatal(err)
	}
	c.at("04:05:00", 500, "topic hi ")
	c.shows("scheduleTime", `"2026-01-02T04:05:10Z"`)
	c.at("04:05:10", 500, "topic hi ")
	c.shows("scheduleTime", "null")
	c.at("06:00:00", 200)
	c.call(200, "DELETE", "us-central1/jobs/bad", "")
	c.call(404, "DELETE", "us-central1/jobs/bad", "")
}

func TestRefusedJobs(t *testing.T) {
	c := newClient(t)
	const good = `"schedule":"* * * * *","pubsubTarget":{"topicName":"topic"}`
	for _, job := range []string{`{}`, `{"schedule":"* * * * *"}`, `{` + good + `,"appEngineHttpTarget":{}}`, `{"schedule":"* * * * *","httpTarget":{"uri":"https://example.com/"}}`, `{"schedule":"0 0 30 2 *","pubsubTarget":{"topicName":"topic"}}`,
		`{"schedule":"* * * * *","pubsubTarget":{}}`, `{"schedule":"* * * * *","appEngineHttpTarget":{"httpMethod":"PATCH"}}`, `{"schedule":"* * * * *","appEngineHttpTarget":{"httpMethod":"GET","body":"aGk="}}`,
		`{` + good + `,"retryConfig":{"retryCount":6}}`, `{` + good + `,"retryConfig":{"minBackoffDuration":"2s","maxBackoffDuration":"1s"}}`, `{` + good + `,"description":"` + strings.Repeat("é", 501) + `"}`,
		`{"schedule":"* * * * *","appEngineHttpTarget":{},"attemptDeadline":"14s"}`, `{` + good + `,"name":"one"}`} {
		c.call(400, "POST", "us-central1/jobs", job)
	}
	c.call(400, "POST", "us-east1/jobs", `{"schedule":"* * * * *","appEngineHttpTarget":{}}`) // The application is elsewhere.
	for range maxJobs {
		c.call(200, "POST", "us-central1/jobs", `{`+good+`}`)
	}
	c.call(429, "POST", "us-central1/jobs", `{`+good+`}`)
}
