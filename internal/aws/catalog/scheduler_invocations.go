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
// its row without a due time once its target was invoked, so an update that
// leaves the time and the state as they are does not invoke it again. scheduled
// is in seconds, due and started (the first attempt) are in milliseconds since
// the epoch. aws_scheduler_events holds every event that Lambda accepted until
// the run of its function has ended; attempt is the seq of its attempt record
// and runner the RunSchedules call that runs it.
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
 CREATE INDEX IF NOT EXISTS aws_scheduler_attempts_region ON aws_scheduler_attempts(region, seq);
 CREATE TABLE IF NOT EXISTS aws_scheduler_events(
 attempt INTEGER PRIMARY KEY, function TEXT NOT NULL, event BLOB NOT NULL, accepted INTEGER NOT NULL,
 runner INTEGER NOT NULL DEFAULT 0)`

const (
	schedulerPrecision  = time.Minute // documented precision: an invocation may start 60 seconds late
	schedulerMaxBackoff = 10 * time.Minute
	schedulerBatch      = 100  // attempts of one tick
	schedulerRetryShare = 10   // attempts of one tick kept for retries
	schedulerHistory    = 1000 // kept attempt records per Region
	schedulerListMax    = 100
	schedulerEvents     = 1000          // accepted Lambda events whose run has not ended
	schedulerEventAge   = 6 * time.Hour // documented default age at which Lambda discards an event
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
	// Disabling forgets that a one-time schedule was invoked: enabling it again
	// after its time invokes the target, as the troubleshooting page says.
	enabled := r.Document["State"] == "ENABLED"
	if _, err := tx.Exec("DELETE FROM aws_scheduler_invocations WHERE schedule=? AND (due IS NOT NULL OR scheduled<>? OR NOT ?)", r.ARN, times.once.Unix(), enabled); err != nil {
		return err
	}
	if !enabled {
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
// time window. The mark of an invoked one-time schedule stays as it is.
func schedulerInsert(tx *sql.Tx, schedule row, at, now time.Time) error {
	execution := newID("alnum:16", "")
	due := at
	if window := schedulerWindow(schedule); window > 0 {
		due = at.Add(rand.N(window))
	}
	if due.Before(now) {
		due = now
	}
	_, err := tx.Exec("INSERT INTO aws_scheduler_invocations(schedule, scheduled, due, execution) VALUES(?,?,?,?) ON CONFLICT DO NOTHING",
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
// run beside the loop, so a slow one delays no schedule. A function that is
// stopped with the simulator runs again at the next start.
func (e *Engine) RunSchedules(ctx context.Context) {
	var running sync.WaitGroup
	running.Go(func() { e.runAcceptedEvents(ctx, e.schedulerLambda()) })
	worker := &scheduleWorker{e: e}
	everyTick(ctx, time.Second, func() { worker.invokeDue(ctx) })
	running.Wait()
}

// workerClock knows since when a worker loop has run without a break, which
// tells a missed time from a late one.
type workerClock struct{ since, seen time.Time }

// tick starts one pass of the loop and returns its time; end ends it. The times
// lack the monotonic clock, which stands still while a host sleeps.
func (c *workerClock) tick(clock func() time.Time) (now time.Time, end func()) {
	now = clock().Round(0)
	if now.Sub(c.seen) > schedulerPrecision || now.Before(c.since) {
		c.since = now // The process has started, or its host was suspended or its clock set back.
	}
	return now, func() { c.seen = clock().Round(0) }
}

// scheduleWorker is the one loop that invokes targets.
type scheduleWorker struct {
	e *Engine
	workerClock
}

// invokeDue makes one attempt for every due invocation, up to a batch: new
// ones before retries, so that failing targets delay no other schedule, with a
// share of the batch kept for retries, so that these always end. An attempt
// that the store cannot record is undone and made again.
func (w *scheduleWorker) invokeDue(ctx context.Context) {
	now, end := w.tick(w.e.cfg.Now)
	defer end()
	rows, err := w.e.store.db.QueryContext(ctx, `SELECT schedule, scheduled FROM
 (SELECT schedule, scheduled, due, attempts>0 AS retry, row_number() OVER (PARTITION BY attempts>0 ORDER BY due) AS place FROM aws_scheduler_invocations WHERE due<=?1)
 ORDER BY place > CASE WHEN retry THEN ?2 ELSE ?3-?2 END, retry, due LIMIT ?3`, now.UnixMilli(), schedulerRetryShare, schedulerBatch)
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
		_ = w.invoke(ctx, k.schedule, k.scheduled)
	}
}

// lambdaEvents are the tables in which a service keeps the events that Lambda
// accepted from it, each until its run has ended, and the records of its calls.
type lambdaEvents struct {
	events, records string
	run             func(ctx context.Context, functionARN string, event []byte) error
}

func (e *Engine) schedulerLambda() lambdaEvents {
	return lambdaEvents{"aws_scheduler_events", "aws_scheduler_attempts", e.cfg.Scheduler.Run}
}

func (e *Engine) runAcceptedEvents(ctx context.Context, from lambdaEvents) {
	runner := 1 + rand.Int64N(1<<62)
	everyTick(ctx, time.Second, func() {
		for e.runAcceptedEvent(ctx, from, runner) {
		}
	})
}

// runAcceptedEvent runs the function of the oldest event that Lambda accepted
// and that this runner has not taken yet, and reports whether there was one.
// The event is kept until the result is recorded, so a function can run twice
// for one event, as in Lambda.
func (e *Engine) runAcceptedEvent(ctx context.Context, from lambdaEvents, runner int64) bool {
	var attempt, accepted int64
	var function string
	var event []byte
	if err := e.store.db.QueryRowContext(ctx, `UPDATE `+from.events+` SET runner=?1
 WHERE attempt=(SELECT min(attempt) FROM `+from.events+` WHERE runner<>?1) RETURNING attempt, function, event, accepted`, runner).
		Scan(&attempt, &function, &event, &accepted); err != nil {
		return false
	}
	detail := "The function ran without an error."
	if e.cfg.Now().Sub(time.UnixMilli(accepted)) > schedulerEventAge {
		detail = "Lambda accepted the event, but discarded it: it waited for more than 6 hours."
	} else if err := recovered("the function "+function, func() error { return from.run(ctx, function, event) }); ctx.Err() != nil {
		return false // The simulator is stopping; the next start runs the event.
	} else if err != nil {
		detail = "Lambda accepted the event, but the function failed: " + err.Error()
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE "+from.records+" SET detail=? WHERE seq=?", detail, attempt); err != nil {
		return false
	}
	if _, err := tx.Exec("DELETE FROM "+from.events+" WHERE attempt=?", attempt); err != nil {
		return false
	}
	return tx.Commit() == nil
}

// scheduleInvocation is one planned invocation while an attempt is made.
type scheduleInvocation struct {
	e        *Engine
	since    time.Time // when the worker began to run without a break
	tx       *sql.Tx
	schedule row
	target   map[string]any
	times    scheduleTimes
	at, now  time.Time

	due, started int64
	attempts     int64
	execution    string
	failure      SchedulerRefusal
}

// invoke makes one attempt in its own transaction.
func (w *scheduleWorker) invoke(ctx context.Context, arn string, scheduled int64) error {
	e := w.e
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	i := &scheduleInvocation{e: e, since: w.since, tx: tx, at: time.Unix(scheduled, 0).UTC(), now: e.cfg.Now().UTC()}
	err = tx.QueryRow("SELECT due, started, attempts, execution, error_code, error_message FROM aws_scheduler_invocations WHERE schedule=? AND scheduled=? AND due<=?", arn, scheduled, i.now.UnixMilli()).
		Scan(&i.due, &i.started, &i.attempts, &i.execution, &i.failure.Code, &i.failure.Message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // The schedule was changed since the invocation was selected.
	}
	if err != nil {
		return err
	}
	if i.schedule, err = findARN(tx, "scheduler", arn); err != nil {
		return err
	}
	if i.times, err = parseSchedule(i.schedule.Document); err != nil {
		return err
	}
	i.target, _ = i.schedule.Document["Target"].(map[string]any)
	if err := i.attempt(ctx); err != nil {
		return err
	}
	return tx.Commit()
}

// attempt invokes the target once, or skips a missed time, and settles what
// follows.
func (i *scheduleInvocation) attempt(ctx context.Context) error {
	maxAge, _ := Number(lookupPath(i.target, "RetryPolicy.MaximumEventAgeInSeconds"))
	retries, _ := Number(lookupPath(i.target, "RetryPolicy.MaximumRetryAttempts"))
	age := func(at time.Time) float64 { return at.Sub(time.UnixMilli(i.started)).Seconds() }
	if i.attempts == 0 {
		missed, err := i.planNext()
		if err != nil {
			return err
		}
		if missed {
			if err := i.record("SKIPPED", "The simulator was stopped or suspended at this time; missed times are not replayed."); err != nil {
				return err
			}
			return i.finish(false)
		}
		i.started = i.now.UnixMilli()
	} else if age(i.now) > maxAge {
		return i.abandon(ctx, "MaximumEventAgeInSeconds")
	}
	i.attempts++
	detail, event, err := i.invoke(ctx)
	var refusal *SchedulerRefusal
	if err != nil && !errors.As(err, &refusal) {
		return err
	}
	if refusal == nil {
		if err := i.record("DELIVERED", detail); err != nil {
			return err
		}
		if event != nil {
			if _, err := i.tx.Exec("INSERT INTO aws_scheduler_events(attempt, function, event, accepted) VALUES((SELECT max(seq) FROM aws_scheduler_attempts),?,?,?)", dataText(i.target["Arn"]), event, i.now.UnixMilli()); err != nil {
				return err
			}
		}
		return i.finish(true)
	}
	i.failure = *refusal
	if err := i.record("FAILED", refusal.Error()); err != nil {
		return err
	}
	retry := i.now.Add(min(schedulerMaxBackoff, time.Second<<min(i.attempts-1, 20)))
	if float64(i.attempts) > retries {
		return i.abandon(ctx, "MaximumRetryAttempts")
	}
	if age(retry) > maxAge {
		return i.abandon(ctx, "MaximumEventAgeInSeconds")
	}
	return exactlyOne(i.tx.Exec("UPDATE aws_scheduler_invocations SET due=?, started=?, attempts=?, error_code=?, error_message=? WHERE schedule=? AND scheduled=?",
		retry.UnixMilli(), i.started, i.attempts, i.failure.Code, i.failure.Message, i.schedule.ARN, i.at.Unix()))
}

// planNext plans the invocation after this one and reports whether this one
// was missed: its window and the documented precision after it had passed when
// the worker began to run. All other times missed then are passed over. A time
// that is only late, because the worker had too much to do, is not missed.
func (i *scheduleInvocation) planNext() (missed bool, err error) {
	window := schedulerWindow(i.schedule) + schedulerPrecision
	latest := i.at.Add(window)
	if due := time.UnixMilli(i.due).Add(schedulerPrecision); due.After(latest) {
		latest = due
	}
	missed, after := latest.Before(i.since), i.at
	if missed {
		after = i.since.Add(-window - time.Nanosecond)
	}
	if at, found := i.times.next(after); found {
		err = schedulerInsert(i.tx, i.schedule, at, i.now)
	}
	return missed, err
}

// invoke calls the target with the authority of the execution role. What a
// refused call already wrote is undone. event is what a function accepted.
func (i *scheduleInvocation) invoke(ctx context.Context) (detail string, event []byte, err error) {
	if _, err := i.tx.Exec("SAVEPOINT scheduler_target"); err != nil {
		return "", nil, err
	}
	defer func() {
		undo := ""
		if err != nil {
			undo = "ROLLBACK TO scheduler_target; "
		}
		if _, failed := i.tx.Exec(undo + "RELEASE scheduler_target"); failed != nil {
			detail, event, err = "", nil, failed
		}
	}()
	targets, arn := i.e.cfg.Scheduler, dataText(i.target["Arn"])
	action, _, name, err := i.e.schedulerTarget(i.schedule.Region, arn)
	if err != nil {
		return "", nil, err
	}
	allowed, err := targets.Role(ctx, i.tx, dataText(i.target["RoleArn"]))
	if err != nil {
		return "", nil, err
	}
	if !allowed(action, arn) {
		return "", nil, &SchedulerRefusal{"AccessDeniedException", "The execution role is not allowed to call " + action + " on " + arn + "."}
	}
	switch action {
	case "sqs:SendMessage":
		id, err := targets.Send(ctx, i.tx, i.schedule.Region, name, i.input(), nil)
		return "SQS message " + id, nil, err
	case "sns:Publish":
		id, err := targets.Publish(ctx, i.tx, arn, i.input(), allowed)
		return "SNS message " + id, nil, err
	case "events:PutEvents":
		id, err := i.putEvent(ctx, name, allowed)
		return "Event " + id, nil, err
	}
	var waiting int
	if err := i.tx.QueryRow("SELECT count(*) FROM aws_scheduler_events").Scan(&waiting); err != nil {
		return "", nil, err
	}
	if waiting >= schedulerEvents {
		return "", nil, &SchedulerRefusal{"TooManyRequestsException", "Too many accepted events wait for the local Lambda runtime."}
	}
	if err := targets.Function(ctx, i.tx, arn); err != nil {
		return "", nil, err
	}
	return "Lambda accepted the event; its function has not ended yet.", []byte(i.input()), nil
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
	router := &eventsRouter{q: q, tx: i.tx, starts: new(int), at: i.now.Format(time.RFC3339Nano), decide: func(action, resource string) string {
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
		err = i.record("FAILED", "Dead-letter queue: "+refusal.Error())
	}
	return err
}

// record keeps one attempt and forgets the oldest ones of the Region.
func (i *scheduleInvocation) record(status, detail string) error {
	region := i.schedule.Region
	_, err := i.tx.Exec("INSERT INTO aws_scheduler_attempts(region, schedule, target, execution, scheduled, attempt, status, detail, at) VALUES(?,?,?,?,?,?,?,?,?)",
		region, i.schedule.ARN, dataText(i.target["Arn"]), i.execution, i.at.Format(time.RFC3339), i.attempts, status, detail, i.now.Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	_, err = i.tx.Exec("DELETE FROM aws_scheduler_attempts WHERE region=? AND seq <= COALESCE((SELECT seq FROM aws_scheduler_attempts WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?), 0)", region, region, schedulerHistory)
	return err
}

// finish ends this invocation; invoked is false for a missed time, which an
// update of a one-time schedule may still invoke. A schedule with nothing left
// to invoke is deleted when its ActionAfterCompletion says so and its last time
// was invoked.
func (i *scheduleInvocation) finish(invoked bool) error {
	change := "DELETE FROM aws_scheduler_invocations WHERE schedule=? AND scheduled=?"
	if invoked && !i.times.once.IsZero() {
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
