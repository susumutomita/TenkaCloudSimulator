package catalog

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// aws_scheduler_invocations holds the next planned invocation of every enabled
// schedule and the failed ones that wait for a retry. A one-time schedule keeps
// its row without a due time once it is finished, so an update can never
// invoke it twice for the same time. scheduled is in seconds, due and started
// (the first attempt) are in milliseconds since the epoch.
const schedulerSchema = `CREATE TABLE IF NOT EXISTS aws_scheduler_invocations(
 schedule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 scheduled INTEGER NOT NULL, due INTEGER, execution TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
 started INTEGER NOT NULL DEFAULT 0, error_code TEXT NOT NULL DEFAULT '', error_message TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(schedule, scheduled));
 CREATE INDEX IF NOT EXISTS aws_scheduler_invocations_due ON aws_scheduler_invocations(due);
 CREATE TABLE IF NOT EXISTS aws_scheduler_attempts(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, schedule TEXT NOT NULL, target TEXT NOT NULL,
 execution TEXT NOT NULL, scheduled TEXT NOT NULL, attempt INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('DELIVERED','FAILED','SKIPPED')), detail TEXT NOT NULL, at TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS aws_scheduler_attempts_region ON aws_scheduler_attempts(region, seq)`

const (
	schedulerPrecision     = time.Minute // documented precision: an invocation may start 60 seconds late
	schedulerMaxBackoff    = 10 * time.Minute
	schedulerBatch         = 100  // invocations of one tick
	schedulerHistory       = 1000 // kept attempt records per Region
	schedulerListMax       = 100
	schedulerFunctionQueue = 1000 // accepted Lambda events waiting to run
	schedulerFunctionRuns  = 2    // the concurrency of the local Lambda runtime
)

// SchedulerTargets lets EventBridge Scheduler use the native IAM, SQS, SNS and
// Lambda stores in the transaction of an invocation. A role or target that
// refuses answers with a *SchedulerRefusal; any other error undoes the attempt.
type SchedulerTargets struct {
	// Role returns what the execution role allows.
	Role func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// Send stores a message in a Standard queue and returns its ID.
	Send func(ctx context.Context, tx *sql.Tx, region, queue, body string, attributes map[string]string) (string, error)
	// Publish publishes a message on a Standard topic and returns its ID.
	Publish func(ctx context.Context, tx *sql.Tx, topicARN, message string, allowed func(action, resource string) bool) (string, error)
	// Function reports whether the function exists and its own role is usable.
	Function func(ctx context.Context, tx *sql.Tx, functionARN string) error
	// Run runs the function, outside any transaction.
	Run func(ctx context.Context, functionARN string, event []byte) error
}

// SchedulerRefusal is the error of a target API.
type SchedulerRefusal struct{ Code, Message string }

func (f *SchedulerRefusal) Error() string { return f.Code + ": " + f.Message }

// ScheduleAttempt is one recorded attempt to invoke the target of a schedule.
type ScheduleAttempt struct {
	Sequence      int64  `json:"sequence"`
	ScheduleARN   string `json:"scheduleArn"`
	TargetARN     string `json:"targetArn"`
	ExecutionID   string `json:"executionId"`
	ScheduledTime string `json:"scheduledTime"`
	Attempt       int64  `json:"attempt"`
	Status        string `json:"status"`
	Detail        string `json:"detail"`
	At            string `json:"at"`
}

// ScheduleAttemptsQuery selects the Region whose attempts are read.
type ScheduleAttemptsQuery struct {
	Region string `json:"region"`
}

// ScheduleAttempts lists the newest attempts of a Region, newest first.
func (e *Engine) ScheduleAttempts(ctx context.Context, query ScheduleAttemptsQuery) (map[string][]ScheduleAttempt, error) {
	if !slices.Contains(e.cfg.Regions, query.Region) {
		return nil, controlRefusal(400, "region must be a Region that the simulator serves.")
	}
	rows, err := e.store.db.QueryContext(ctx, `SELECT seq, schedule, target, execution, scheduled, attempt, status, detail, at
 FROM aws_scheduler_attempts WHERE region=? ORDER BY seq DESC LIMIT ?`, query.Region, schedulerListMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	attempts := []ScheduleAttempt{}
	for rows.Next() {
		var a ScheduleAttempt
		if err := rows.Scan(&a.Sequence, &a.ScheduleARN, &a.TargetARN, &a.ExecutionID, &a.ScheduledTime, &a.Attempt, &a.Status, &a.Detail, &a.At); err != nil {
			return nil, err
		}
		attempts = append(attempts, a)
	}
	return map[string][]ScheduleAttempt{"attempts": attempts}, rows.Err()
}

// schedulerPlan runs in the transaction that creates or updates a schedule:
// it replaces everything planned for the schedule by its next invocation.
func schedulerPlan(q *request, tx *sql.Tx, r *row) error {
	target, _ := r.Document["Target"].(map[string]any)
	if _, _, _, err := q.e.schedulerTarget(q.region, dataText(target["Arn"])); err != nil {
		return err
	}
	if queue := dataText(lookupPath(target, "DeadLetterConfig.Arn")); queue != "" {
		if action, _, _, err := q.e.schedulerTarget(q.region, queue); err != nil || action != "sqs:SendMessage" {
			return schedulerRefuse("DeadLetterConfig.Arn must name a Standard SQS queue of this Region and account.")
		}
	}
	if q.e.cfg.Scheduler == nil {
		return schedulerRefuse("This simulator process cannot invoke targets.")
	}
	var refusal *SchedulerRefusal
	if _, err := q.e.cfg.Scheduler.Role(q.ctx, tx, dataText(target["RoleArn"])); errors.As(err, &refusal) {
		return invalid("%s", refusal.Message)
	} else if err != nil {
		return err
	}
	times, err := parseSchedule(r.Document)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM aws_scheduler_invocations WHERE schedule=? AND (due IS NOT NULL OR scheduled<>?)", r.ARN, times.once.Unix()); err != nil {
		return err
	}
	if r.Document["State"] != "ENABLED" {
		return nil
	}
	now := q.now()
	after := now
	if q.op.Kind == Create {
		// The second of the creation counts: a rate schedule starts with it.
		after = times.created.Add(-time.Nanosecond)
	}
	at, found := times.next(after)
	if !times.once.IsZero() {
		at, found = times.once, true
	}
	if !found {
		return nil
	}
	return schedulerInsert(tx, *r, at, now)
}

// schedulerInsert plans one invocation, at a random moment of the flexible
// time window. The mark of a finished one-time schedule stays as it is.
func schedulerInsert(tx *sql.Tx, schedule row, at, now time.Time) error {
	execution, err := newID("alnum:16", "")
	if err != nil {
		return err
	}
	due := at
	if window := schedulerWindow(schedule); window > 0 {
		due = at.Add(rand.N(window))
	}
	if due.Before(now) {
		due = now
	}
	_, err = tx.Exec("INSERT INTO aws_scheduler_invocations(schedule, scheduled, due, execution) VALUES(?,?,?,?) ON CONFLICT DO NOTHING",
		schedule.ARN, at.Unix(), due.UnixMilli(), execution)
	return err
}

func schedulerWindow(schedule row) time.Duration {
	minutes, _ := Number(lookupPath(schedule.Document, "FlexibleTimeWindow.MaximumWindowInMinutes"))
	return time.Duration(minutes) * time.Minute
}

// everyTick calls work once per interval until ctx ends.
func everyTick(ctx context.Context, interval time.Duration, work func()) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			work()
		}
	}
}

// RunSchedules invokes the targets of due schedules until ctx ends. Functions
// run beside the loop, so a slow one delays no other schedule; RunSchedules
// returns after the last of them has stopped and its result is recorded.
func (e *Engine) RunSchedules(ctx context.Context) {
	functions := make(chan func(context.Context), schedulerFunctionQueue)
	var running sync.WaitGroup
	for range schedulerFunctionRuns {
		running.Go(func() {
			for run := range functions {
				run(ctx)
			}
		})
	}
	everyTick(ctx, time.Second, func() { e.invokeDue(ctx, functions) })
	close(functions)
	running.Wait()
}

// invokeDue makes one attempt for every due invocation. An attempt that the
// store cannot record is undone and made again at the next tick.
func (e *Engine) invokeDue(ctx context.Context, functions chan<- func(context.Context)) {
	rows, err := e.store.db.QueryContext(ctx, "SELECT schedule, scheduled FROM aws_scheduler_invocations WHERE due<=? ORDER BY due LIMIT ?", e.cfg.Now().UnixMilli(), schedulerBatch)
	if err != nil {
		return
	}
	type key struct {
		schedule  string
		scheduled int64
	}
	var due []key
	for rows.Next() {
		var k key
		if rows.Scan(&k.schedule, &k.scheduled) == nil {
			due = append(due, k)
		}
	}
	rows.Close()
	for _, k := range due {
		// This loop is the only sender, so the room it sees cannot shrink.
		run, err := e.invokeSchedule(ctx, k.schedule, k.scheduled, len(functions) < cap(functions))
		if err == nil && run != nil {
			functions <- run
		}
	}
}

// scheduleInvocation is one planned invocation while an attempt is made.
type scheduleInvocation struct {
	e        *Engine
	tx       *sql.Tx
	schedule row
	target   map[string]any
	times    scheduleTimes
	at, now  time.Time

	due, started int64
	attempts     int64
	execution    string
	failure      SchedulerRefusal
	// event is the event a Lambda function accepted.
	event []byte
}

// invokeSchedule makes one attempt in its own transaction. For a Lambda target
// it returns the run of the accepted event; room tells whether one can wait.
func (e *Engine) invokeSchedule(ctx context.Context, arn string, scheduled int64, room bool) (func(context.Context), error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	i := &scheduleInvocation{e: e, tx: tx, at: time.Unix(scheduled, 0).UTC(), now: e.cfg.Now().UTC()}
	err = tx.QueryRow("SELECT due, started, attempts, execution, error_code, error_message FROM aws_scheduler_invocations WHERE schedule=? AND scheduled=? AND due<=?", arn, scheduled, i.now.UnixMilli()).
		Scan(&i.due, &i.started, &i.attempts, &i.execution, &i.failure.Code, &i.failure.Message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // The schedule was changed since the invocation was selected.
	}
	if err != nil {
		return nil, err
	}
	if i.schedule, err = findARN(tx, "scheduler", arn); err != nil {
		return nil, err
	}
	if i.times, err = parseSchedule(i.schedule.Document); err != nil {
		return nil, err
	}
	i.target, _ = i.schedule.Document["Target"].(map[string]any)
	sequence, err := i.attempt(ctx, room)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil || i.event == nil {
		return nil, err
	}
	return func(ctx context.Context) {
		detail := "The function ran without an error."
		if err := e.cfg.Scheduler.Run(ctx, dataText(i.target["Arn"]), i.event); err != nil {
			detail = "Lambda accepted the event, but the function failed: " + err.Error()
		}
		// The result is recorded even when the simulator is stopping.
		_, _ = e.store.db.Exec("UPDATE aws_scheduler_attempts SET detail=? WHERE seq=?", detail, sequence)
	}, nil
}

// attempt invokes the target once, or skips a missed time, and settles what
// follows. It returns the sequence number of the attempt record.
func (i *scheduleInvocation) attempt(ctx context.Context, room bool) (int64, error) {
	maxAge, _ := Number(lookupPath(i.target, "RetryPolicy.MaximumEventAgeInSeconds"))
	retries, _ := Number(lookupPath(i.target, "RetryPolicy.MaximumRetryAttempts"))
	age := func(at time.Time) float64 { return at.Sub(time.UnixMilli(i.started)).Seconds() }
	if i.attempts == 0 {
		missed, err := i.planNext()
		if err != nil {
			return 0, err
		}
		if missed {
			sequence, err := i.record("SKIPPED", "The simulator was not running at this time; missed times are not replayed.")
			if err != nil {
				return 0, err
			}
			return sequence, i.finish(false)
		}
		i.started = i.now.UnixMilli()
	} else if age(i.now) > maxAge {
		return 0, i.abandon(ctx, "MaximumEventAgeInSeconds")
	}
	i.attempts++
	detail, err := i.invoke(ctx, room)
	var refusal *SchedulerRefusal
	if err != nil && !errors.As(err, &refusal) {
		return 0, err
	}
	if refusal == nil {
		sequence, err := i.record("DELIVERED", detail)
		if err != nil {
			return 0, err
		}
		return sequence, i.finish(true)
	}
	i.failure = *refusal
	sequence, err := i.record("FAILED", refusal.Error())
	if err != nil {
		return 0, err
	}
	retry := i.now.Add(min(schedulerMaxBackoff, time.Second<<min(i.attempts-1, 20)))
	if float64(i.attempts) > retries {
		return sequence, i.abandon(ctx, "MaximumRetryAttempts")
	}
	if age(retry) > maxAge {
		return sequence, i.abandon(ctx, "MaximumEventAgeInSeconds")
	}
	return sequence, exactlyOne(i.tx.Exec("UPDATE aws_scheduler_invocations SET due=?, started=?, attempts=?, error_code=?, error_message=? WHERE schedule=? AND scheduled=?",
		retry.UnixMilli(), i.started, i.attempts, i.failure.Code, i.failure.Message, i.schedule.ARN, i.at.Unix()))
}

// planNext plans the invocation after this one and reports whether this one
// was missed: the simulator did not run in its window and the documented
// precision after it. Every other time that was missed meanwhile is passed over.
func (i *scheduleInvocation) planNext() (missed bool, err error) {
	window := schedulerWindow(i.schedule) + schedulerPrecision
	latest := i.at.Add(window)
	if due := time.UnixMilli(i.due).Add(schedulerPrecision); due.After(latest) {
		latest = due
	}
	missed, after := i.now.After(latest), i.at
	if missed {
		after = i.now.Add(-window)
	}
	if at, found := i.times.next(after); found {
		err = schedulerInsert(i.tx, i.schedule, at, i.now)
	}
	return missed, err
}

// invoke calls the target with the authority of the execution role. What a
// refused call already wrote is undone.
func (i *scheduleInvocation) invoke(ctx context.Context, room bool) (detail string, err error) {
	if _, err := i.tx.Exec("SAVEPOINT scheduler_target"); err != nil {
		return "", err
	}
	defer func() {
		undo := ""
		if err != nil {
			undo = "ROLLBACK TO scheduler_target; "
		}
		if _, failed := i.tx.Exec(undo + "RELEASE scheduler_target"); failed != nil {
			detail, err = "", failed
		}
	}()
	targets, arn := i.e.cfg.Scheduler, dataText(i.target["Arn"])
	action, _, name, err := i.e.schedulerTarget(i.schedule.Region, arn)
	if err != nil {
		return "", err
	}
	allowed, err := targets.Role(ctx, i.tx, dataText(i.target["RoleArn"]))
	if err != nil {
		return "", err
	}
	if !allowed(action, arn) {
		return "", &SchedulerRefusal{"AccessDeniedException", "The execution role is not allowed to call " + action + " on " + arn + "."}
	}
	switch action {
	case "sqs:SendMessage":
		id, err := targets.Send(ctx, i.tx, i.schedule.Region, name, i.input(), nil)
		return "SQS message " + id, err
	case "sns:Publish":
		id, err := targets.Publish(ctx, i.tx, arn, i.input(), allowed)
		return "SNS message " + id, err
	case "events:PutEvents":
		id, err := i.putEvent(ctx, name, allowed)
		return "Event " + id, err
	}
	if !room {
		return "", &SchedulerRefusal{"TooManyRequestsException", "Too many accepted events wait for the local Lambda runtime."}
	}
	if err := targets.Function(ctx, i.tx, arn); err != nil {
		return "", err
	}
	i.event = []byte(i.input())
	return "Lambda accepted the event; no result is recorded yet.", nil
}

// input is the text the target receives in this attempt.
func (i *scheduleInvocation) input() string {
	return strings.NewReplacer(
		"<aws.scheduler.schedule-arn>", i.schedule.ARN,
		"<aws.scheduler.scheduled-time>", i.at.Format(time.RFC3339),
		"<aws.scheduler.execution-id>", i.execution,
		"<aws.scheduler.attempt-number>", strconv.FormatInt(i.attempts, 10),
	).Replace(schedulerInput(i.target))
}

// putEvent publishes the input as the detail of one event, which the rules of
// the custom event bus route like any other.
func (i *scheduleInvocation) putEvent(ctx context.Context, bus string, allowed func(action, resource string) bool) (string, error) {
	q := &request{e: i.e, region: i.schedule.Region, ctx: ctx}
	router := &eventsRouter{q: q, tx: i.tx, at: i.now.Format(time.RFC3339Nano), decide: func(action, resource string) string {
		if allowed(action, resource) {
			return "allowed"
		}
		return "implicit-deny"
	}}
	parameters, _ := i.target["EventBridgeParameters"].(map[string]any)
	id, refused, err := router.publish(bus, map[string]any{"Source": parameters["Source"], "DetailType": parameters["DetailType"], "Detail": i.input()}, i.now)
	var failure *fault
	if errors.As(err, &failure) {
		return "", &SchedulerRefusal{failure.code, failure.message}
	}
	if refused != nil {
		return "", &SchedulerRefusal{dataText(refused["ErrorCode"]), dataText(refused["ErrorMessage"])}
	}
	return id, err
}

// abandon ends an invocation whose retries are exhausted and hands its input
// to the dead-letter queue of the schedule.
func (i *scheduleInvocation) abandon(ctx context.Context, condition string) error {
	if queue := dataText(lookupPath(i.target, "DeadLetterConfig.Arn")); queue != "" {
		if err := i.deadLetter(ctx, queue, condition); err != nil {
			return err
		}
	}
	return i.finish(true)
}

func (i *scheduleInvocation) deadLetter(ctx context.Context, queue, condition string) error {
	allowed, err := i.e.cfg.Scheduler.Role(ctx, i.tx, dataText(i.target["RoleArn"]))
	if err == nil && !allowed("sqs:SendMessage", queue) {
		err = &SchedulerRefusal{"AccessDeniedException", "The execution role is not allowed to call sqs:SendMessage on " + queue + "."}
	}
	if err == nil {
		_, call, _, _ := i.e.schedulerTarget(i.schedule.Region, dataText(i.target["Arn"]))
		_, _, name, _ := i.e.schedulerTarget(i.schedule.Region, queue)
		_, err = i.e.cfg.Scheduler.Send(ctx, i.tx, i.schedule.Region, name, i.input(), map[string]string{
			"ERROR_CODE": i.failure.Code, "ERROR_MESSAGE": i.failure.Message, "EXECUTION_ID": i.execution,
			"EXHAUSTED_RETRY_CONDITION": condition, "IS_PAYLOAD_TRUNCATED": "false", "RETRY_ATTEMPTS": strconv.FormatInt(i.attempts-1, 10),
			"SCHEDULED_TIME": i.at.Format(time.RFC3339), "SCHEDULE_ARN": i.schedule.ARN, "TARGET_ARN": "arn:aws:scheduler:::aws-sdk:" + call,
		})
	}
	var refusal *SchedulerRefusal
	if errors.As(err, &refusal) {
		// The input is lost, as it is without a dead-letter queue.
		_, err = i.record("FAILED", "Dead-letter queue: "+refusal.Error())
	}
	return err
}

// record keeps one attempt and forgets the oldest ones of the Region.
func (i *scheduleInvocation) record(status, detail string) (int64, error) {
	region := i.schedule.Region
	result, err := i.tx.Exec("INSERT INTO aws_scheduler_attempts(region, schedule, target, execution, scheduled, attempt, status, detail, at) VALUES(?,?,?,?,?,?,?,?,?)",
		region, i.schedule.ARN, dataText(i.target["Arn"]), i.execution, i.at.Format(time.RFC3339), i.attempts, status, detail, i.now.Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	sequence, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	_, err = i.tx.Exec("DELETE FROM aws_scheduler_attempts WHERE region=? AND seq <= COALESCE((SELECT seq FROM aws_scheduler_attempts WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?), 0)", region, region, schedulerHistory)
	return sequence, err
}

// finish ends this invocation. A schedule with nothing left to invoke is
// deleted when its ActionAfterCompletion says so and its last time was invoked.
func (i *scheduleInvocation) finish(invoked bool) error {
	change := "DELETE FROM aws_scheduler_invocations WHERE schedule=? AND scheduled=?"
	if !i.times.once.IsZero() {
		change = "UPDATE aws_scheduler_invocations SET due=NULL WHERE schedule=? AND scheduled=?"
	}
	if err := exactlyOne(i.tx.Exec(change, i.schedule.ARN, i.at.Unix())); err != nil {
		return err
	}
	if !invoked || i.schedule.Document["ActionAfterCompletion"] != "DELETE" {
		return nil
	}
	var left int
	if err := i.tx.QueryRow("SELECT count(*) FROM aws_scheduler_invocations WHERE schedule=? AND due IS NOT NULL", i.schedule.ARN).Scan(&left); err != nil || left > 0 {
		return err
	}
	return deleteRow(i.tx, i.schedule)
}
