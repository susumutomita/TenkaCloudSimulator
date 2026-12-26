package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"
)

// schedulerFixture binds Scheduler to one queue that records its messages and
// refuses them while broken is set.
type schedulerFixture struct {
	*harness
	worker *scheduleWorker
	broken bool
	sent   []string
}

func newSchedulerFixture(t *testing.T) *schedulerFixture {
	f := &schedulerFixture{harness: newHarness(t, eventBridgeScheduler)}
	f.worker = &scheduleWorker{e: f.engine}
	f.engine.cfg.Scheduler = &SchedulerTargets{
		Role: func(context.Context, *sql.Tx, string) (func(string, string) bool, error) {
			return func(string, string) bool { return true }, nil
		},
		Send: func(_ context.Context, _ *sql.Tx, _, queue, body string, attributes map[string]string) (string, error) {
			if f.broken && queue == "work" {
				return "", &SchedulerRefusal{"AWS.SimpleQueueService.NonExistentQueue", "The specified queue does not exist."}
			}
			f.sent = append(f.sent, fmt.Sprint(queue, " ", body, " ", attributes["EXHAUSTED_RETRY_CONDITION"], attributes["RETRY_ATTEMPTS"]))
			return "id", nil
		},
		Function: func(context.Context, *sql.Tx, string) error { return nil },
	}
	return f
}

func (f *schedulerFixture) schedule(method, name, expression string, more map[string]any) reply {
	body := map[string]any{"ScheduleExpression": expression, "FlexibleTimeWindow": map[string]any{"Mode": "OFF"}, "Target": map[string]any{
		"Arn": "arn:aws:sqs:us-east-1:000000000000:work", "RoleArn": "arn:aws:iam::000000000000:role/clock", "Input": "<aws.scheduler.scheduled-time>",
		"RetryPolicy":      map[string]any{"MaximumRetryAttempts": 1},
		"DeadLetterConfig": map[string]any{"Arn": "arn:aws:sqs:us-east-1:000000000000:dead"}}}
	for member, value := range more {
		body[member] = value
	}
	return f.rest("scheduler", method, "/schedules/"+name, body)
}

// at moves the clock, runs the worker once and checks what the queues got.
func (f *schedulerFixture) at(clock string, want ...string) {
	f.t.Helper()
	now, err := time.Parse(time.RFC3339, clock)
	if err != nil {
		f.t.Fatal(err)
	}
	f.now, f.sent = now, nil
	f.worker.invokeDue(context.Background())
	if fmt.Sprint(f.sent) != fmt.Sprint(want) {
		f.t.Fatalf("at %s the queues got %q, want %q", clock, f.sent, want)
	}
}

func TestSchedulesInvokeTheirTargetAtTheirTimes(t *testing.T) {
	f := newSchedulerFixture(t) // The clock starts at 2026-11-06T12:00:00Z.
	expect(t, f.schedule("POST", "rate", "rate(5 minutes)", nil), 200, "")
	f.at("2026-11-06T12:00:00Z", "work 2026-11-06T12:00:00Z ")
	f.at("2026-11-06T12:04:59Z")
	f.at("2026-11-06T12:05:01Z", "work 2026-11-06T12:05:00Z ")
	// Times that passed while the process was stopped are not replayed.
	f.at("2026-11-06T13:02:00Z")
	f.at("2026-11-06T13:05:00Z", "work 2026-11-06T13:05:00Z ")
	expect(t, f.schedule("PUT", "rate", "rate(5 minutes)", map[string]any{"State": "DISABLED"}), 200, "")
	f.at("2026-11-06T13:10:00Z")

	// A failed one-time schedule is retried, then dead-lettered, then deleted.
	expect(t, f.schedule("POST", "once", "at(2026-11-06T22:11:00)", map[string]any{"ScheduleExpressionTimezone": "Asia/Tokyo", "ActionAfterCompletion": "DELETE"}), 200, "")
	f.broken = true
	f.at("2026-11-06T13:11:00Z")
	expect(t, f.rest("scheduler", "GET", "/schedules/once", nil), 200, "")
	f.at("2026-11-06T13:11:01Z", "dead 2026-11-06T13:11:00Z MaximumRetryAttempts1")
	expect(t, f.rest("scheduler", "GET", "/schedules/once", nil), 404, "ResourceNotFoundException")
	attempts, err := f.engine.ScheduleAttempts(context.Background(), ScheduleAttemptsQuery{"us-east-1"})
	if err != nil || len(attempts["attempts"]) != 6 || attempts["attempts"][0].Status != "FAILED" || attempts["attempts"][3].Status != "SKIPPED" {
		t.Fatal(attempts, err)
	}

	universal := map[string]any{"Target": map[string]any{"Arn": "arn:aws:scheduler:::aws-sdk:sqs:sendMessage", "RoleArn": "arn:aws:iam::000000000000:role/clock"}}
	expect(t, f.schedule("POST", "universal", "rate(1 hour)", universal), 400, "ValidationException")
	f.policy.deny["iam:PassRole"] = true
	expect(t, f.schedule("POST", "denied", "rate(1 hour)", nil), 403, "AccessDeniedException")
}

func TestSchedulesSurviveStopsAndLoad(t *testing.T) {
	f := newSchedulerFixture(t)
	target := func(arn string, more map[string]any) map[string]any {
		out := map[string]any{"Arn": arn, "RoleArn": "arn:aws:iam::000000000000:role/clock"}
		maps.Copy(out, more)
		return map[string]any{"Target": out, "ActionAfterCompletion": "DELETE"}
	}
	update := func(members map[string]any) {
		t.Helper()
		expect(t, f.schedule("PUT", "once", "at(2026-11-06T12:10:00)", members), 200, "")
	}
	// A one-time schedule that a stop skipped is invoked by an update, once,
	// and again only when it is enabled again.
	expect(t, f.schedule("POST", "once", "at(2026-11-06T12:10:00)", nil), 200, "")
	f.at("2026-11-06T12:00:01Z")
	f.at("2026-11-06T13:00:00Z")
	update(nil)
	f.at("2026-11-06T13:00:01Z", "work 2026-11-06T12:10:00Z ")
	update(map[string]any{"Description": "done"})
	f.at("2026-11-06T13:00:02Z")
	update(map[string]any{"State": "DISABLED"})
	update(nil)
	f.at("2026-11-06T13:00:03Z", "work 2026-11-06T12:10:00Z ")

	// New times go before retries, which keep a share of each batch, and are late but not skipped.
	f.broken = true
	for n := range schedulerBatch {
		expect(t, f.schedule("POST", fmt.Sprint("failing-", n), "at(2026-11-06T13:00:00)", nil), 200, "")
	}
	f.at("2026-11-06T13:00:04Z")
	for n := range schedulerBatch {
		expect(t, f.schedule("POST", fmt.Sprint("well-", n), "at(2026-11-06T13:00:06)", target("arn:aws:sqs:us-east-1:000000000000:well", nil)), 200, "")
	}
	f.now, f.sent = f.now.Add(time.Hour), nil
	f.worker.seen = f.now // The loop was busy all the time.
	f.worker.invokeDue(context.Background())
	if n := schedulerBatch - schedulerRetryShare; len(f.sent) != schedulerBatch || f.sent[n-1] != "well {} " || f.sent[n] == "well {} " {
		t.Fatal(len(f.sent), f.sent)
	}
	f.worker.invokeDue(context.Background()) // The other new times and retries.
	// The monotonic clock stands still while a host sleeps, so it must not be compared.
	awake := &scheduleWorker{e: &Engine{store: f.engine.store, cfg: Config{Now: time.Now}}}
	if awake.invokeDue(context.Background()); strings.Contains(awake.seen.String(), "m=") {
		t.Fatal(awake.seen)
	}

	// An accepted event outlives a stop during the run of its function.
	expect(t, f.schedule("POST", "function", "at(2026-11-06T13:00:00)", target("arn:aws:lambda:us-east-1:000000000000:function:tick", nil)), 200, "")
	f.worker.invokeDue(context.Background())
	expect(t, f.rest("scheduler", "GET", "/schedules/function", nil), 404, "ResourceNotFoundException")
	for run, want := range []string{"Lambda accepted the event; its function has not ended yet.", "The function ran without an error."} {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		f.engine.cfg.Scheduler.Run = func(context.Context, string, []byte) error {
			if run == 0 {
				stop()
			}
			return ctx.Err()
		}
		ended := f.engine.runAcceptedEvent(ctx, f.engine.schedulerLambda(), int64(run+1))
		attempts, err := f.engine.ScheduleAttempts(context.Background(), ScheduleAttemptsQuery{"us-east-1"})
		if err != nil || ended != (run == 1) || attempts["attempts"][0].Detail != want {
			t.Fatal(ended, attempts["attempts"][0], err)
		}
	}

	f.policy.deny["scheduler:TagResource"] = true
	expect(t, f.rest("scheduler", "POST", "/schedule-groups/tagged", map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}), 403, "AccessDeniedException")
	expect(t, f.rest("scheduler", "POST", "/schedule-groups/plain", nil), 200, "")

	reserved := map[string]any{"EventBridgeParameters": map[string]any{"Source": "aws.ec2", "DetailType": "tick"}}
	expect(t, f.schedule("POST", "reserved", "rate(1 hour)", target("arn:aws:events:us-east-1:000000000000:event-bus/orders", reserved)), 400, "ValidationException")
}

func TestCronFollowsTheOfficialExamplesAndClockChanges(t *testing.T) {
	for _, c := range []struct{ expression, zone, after, want string }{
		{"cron(15 10 ? * 6L 2026-2027)", "UTC", "2026-11-06T12:00:00Z", "2026-11-27T10:15:00Z"},    // the last Friday
		{"cron(0 8 3W * ? *)", "UTC", "2026-10-01T00:00:00Z", "2026-10-02T08:00:00Z"},              // the 3rd is a Saturday
		{"cron(0 8 L * ? *)", "UTC", "2028-02-01T00:00:00Z", "2028-02-29T08:00:00Z"},               // the last day
		{"cron(0 8 ? * TUE#2 *)", "UTC", "2026-11-01T00:00:00Z", "2026-11-10T08:00:00Z"},           // the second Tuesday
		{"cron(30 2 * * ? *)", "America/New_York", "2026-03-07T12:00:00Z", "2026-03-09T06:30:00Z"}, // 02:30 is skipped on the 8th
		{"cron(30 1 * * ? *)", "America/New_York", "2026-10-31T12:00:00Z", "2026-11-01T06:30:00Z"}, // 01:30 comes twice
	} {
		for _, host := range []string{"Local", "localtime", "posixrules"} {
			if _, err := parseSchedule(map[string]any{"ScheduleExpression": c.expression, "ScheduleExpressionTimezone": host}); err == nil {
				t.Error("the zone of the host was taken:", host)
			}
		}
		times, err := parseSchedule(map[string]any{"ScheduleExpression": c.expression, "ScheduleExpressionTimezone": c.zone})
		if err != nil {
			t.Fatal(c.expression, err)
		}
		after, _ := time.Parse(time.RFC3339, c.after)
		if at, found := times.next(after); !found || at.Format(time.RFC3339) != c.want {
			t.Errorf("%s after %s = %s, want %s", c.expression, c.after, at, c.want)
		}
	}
}
