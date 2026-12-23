package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// schedulerFixture binds Scheduler to one queue that records its messages and
// refuses them while broken is set.
type schedulerFixture struct {
	*harness
	broken bool
	sent   []string
}

func newSchedulerFixture(t *testing.T) *schedulerFixture {
	f := &schedulerFixture{harness: newHarness(t, eventBridgeScheduler)}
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
	f.engine.invokeDue(context.Background(), make(chan func(context.Context), 1))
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

func TestCronFollowsTheOfficialExamplesAndClockChanges(t *testing.T) {
	for _, c := range []struct{ expression, zone, after, want string }{
		{"cron(15 10 ? * 6L 2026-2027)", "UTC", "2026-11-06T12:00:00Z", "2026-11-27T10:15:00Z"},    // the last Friday
		{"cron(0 8 3W * ? *)", "UTC", "2026-10-01T00:00:00Z", "2026-10-02T08:00:00Z"},              // the 3rd is a Saturday
		{"cron(0 8 L * ? *)", "UTC", "2028-02-01T00:00:00Z", "2028-02-29T08:00:00Z"},               // the last day
		{"cron(0 8 ? * TUE#2 *)", "UTC", "2026-11-01T00:00:00Z", "2026-11-10T08:00:00Z"},           // the second Tuesday
		{"cron(30 2 * * ? *)", "America/New_York", "2026-03-07T12:00:00Z", "2026-03-09T06:30:00Z"}, // 02:30 is skipped on the 8th
		{"cron(30 1 * * ? *)", "America/New_York", "2026-10-31T12:00:00Z", "2026-11-01T06:30:00Z"}, // 01:30 comes twice
	} {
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
