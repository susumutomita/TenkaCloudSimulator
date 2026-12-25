package functions

import (
	"context"
	"database/sql"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/queue"
)

const background = `
import logging
import azure.functions as func

app = func.FunctionApp()

@app.timer_trigger(arg_name="timer", schedule="%EVERY%", run_on_startup=False)
@app.queue_output(arg_name="out", queue_name="work", connection="AzureWebJobsStorage")
def tick(timer: func.TimerRequest, out: func.Out[str]) -> None:
    logging.info("past due %s", timer.past_due)
    out.set(["good", "bad"])

@app.queue_trigger(arg_name="message", queue_name="work", connection="")
@app.queue_output(arg_name="$return", queue_name="done", connection="")
def work(message: func.QueueMessage) -> str:
    text = message.get_body().decode()
    if text == "bad":
        raise ValueError("try %d" % message.dequeue_count)
    return text.upper()
`

// The simulator itself starts timers and reads queues, also after a restart,
// and a message that always fails ends in the poison queue.
func TestTimersAndQueues(t *testing.T) {
	var e *Engine
	h := datatest.NewIn(t, ResourceType, func(db *sql.DB, cfg dataplane.Config, catalog *arm.Engine) (http.Handler, error) {
		_, err := queue.NewOwnedHandler(db, queue.Config{Account: "account1", Owner: "owner", Environment: "local"}, func(context.Context) (queue.AuthenticatedActor, bool) { return queue.AuthenticatedActor{}, false })
		if err == nil {
			e, err = New(db, Config{Config: cfg, Catalog: catalog, Python: python, Account: "account1"})
		}
		return e, err
	})
	h.Resource(management, "app-1", functionApp(map[string]any{"siteConfig": map[string]any{"linuxFxVersion": arm.FunctionRuntime,
		"appSettings": []any{map[string]any{"name": "EVERY", "value": "0 */5 * * * *"}}}}))
	host := `{"version": "2.0", "extensions": {"queues": {"maxDequeueCount": 2, "visibilityTimeout": "00:00:30"}}}`
	h.Want("POST "+scm+"zipdeploy", archive(t, "host.json", host, "function_app.py", strings.Replace(background, "%EVERY%", "%NONE%", 1)), 400, "%NONE%")
	h.Want("POST "+scm+"zipdeploy", archive(t, "host.json", host, "function_app.py", background), 200)

	ctx := context.Background()
	settle := func() (rounds int) {
		for e.round(ctx, map[string]time.Time{}) {
			if rounds++; rounds > 10 {
				t.Fatal("the worker does not come to rest")
			}
		}
		return rounds
	}
	stored := func(name string) (texts []string) {
		rows, err := h.DB().Query("SELECT text FROM azure_queue_messages WHERE queue=? ORDER BY seq", name)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var text string
			if err := rows.Scan(&text); err != nil {
				t.Fatal(err)
			}
			plain, err := base64.StdEncoding.DecodeString(text)
			if err != nil {
				t.Fatal(err)
			}
			texts = append(texts, string(plain))
		}
		return texts
	}
	if settle() != 0 {
		t.Fatal("something ran before its time")
	}
	h.Now = h.Now.Add(5 * time.Minute)
	settle()
	if done, left := stored("done"), stored("work"); strings.Join(done, " ") != "GOOD" || strings.Join(left, " ") != "bad" {
		t.Fatal(done, left)
	}
	h.Restart()
	h.Now = h.Now.Add(30 * time.Second)
	settle()
	if left, moved := stored("work"), stored("work-poison"); len(left) != 0 || strings.Join(moved, " ") != "bad" {
		t.Fatal(left, moved)
	}
	log := func(function string) string {
		var text string
		if err := h.DB().QueryRow("SELECT log FROM azure_function_runs WHERE name=? ORDER BY seq DESC LIMIT 1", function).Scan(&text); err != nil {
			t.Fatal(err)
		}
		return text
	}
	if text := log("work"); !strings.Contains(text, "ValueError: try 2") {
		t.Fatal(text)
	}

	// A stopped app starts nothing. Afterwards a missed time runs once.
	h.Manage("POST", resource+"/stop"+version, nil)
	h.Now = h.Now.Add(time.Hour)
	if settle() != 0 {
		t.Fatal("a stopped app ran")
	}
	h.Manage("POST", resource+"/start"+version, nil)
	settle()
	if text := log("tick"); !strings.Contains(text, "past due True") || len(stored("done")) != 2 {
		t.Fatal(text, stored("done"))
	}
	// A setting switches a function off.
	h.Manage("PUT", resource+"/config/appsettings"+version, map[string]any{"properties": map[string]any{"EVERY": "* * * * *", "AzureWebJobs.tick.Disabled": "true"}})
	h.Now = h.Now.Add(time.Hour)
	settle()
	if len(stored("done")) != 2 {
		t.Fatal("a disabled function ran")
	}
}

func TestSchedules(t *testing.T) {
	from := time.Date(2026, 12, 25, 10, 7, 30, 0, time.UTC) // a Friday
	for text, want := range map[string]string{
		"0 */5 * * * *": "2026-12-25 10:10:00", "*/20 * * * * *": "2026-12-25 10:07:40", "0 0 9-17/4 * * 1-5": "2026-12-25 13:00:00", "30 7 10 * * *": "2026-12-26 10:07:30",
		"0 0 0 1 Feb,Mar *": "2027-02-01 00:00:00", "0 0 0 13 * FRI": "2027-08-13 00:00:00", "15 3 * * sun": "2026-12-27 03:15:00", "0 0 0 29 2 *": "2028-02-29 00:00:00", "0 0 0 30 2 *": "",
	} {
		s, ok := parseSchedule(text)
		got := ""
		if next := s.next(from); ok && !next.IsZero() {
			got = next.Format(time.DateTime)
		}
		if !ok || got != want {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}
	for _, text := range []string{"", "* * * *", "60 * * * * *", "0 0 0 0 * *", "0 0 5-1 * * *", "*/0 * * * * *", "0 0 * * * 7", "00:05:00", "x * * * * *", "0 0 0 * ebm *"} {
		if _, ok := parseSchedule(text); ok {
			t.Errorf("%q was accepted", text)
		}
	}
}
