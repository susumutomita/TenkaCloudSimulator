package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
)

// swfExec is one workflow execution row with its mutable bookkeeping.
type swfExec struct {
	region, domain, runID, workflowID, typeName, typeVersion string
	status, closeStatus, context                             string
	start, closed, lastActivity, deadline, nextEvent         int64
	retentionMs                                              int64
	tags                                                     []string
	cfg                                                      map[string]string
	cancelRequested, pending, gone                           bool
	changed                                                  bool
	runs                                                     *swfRuns
	agenda                                                   *swfAgenda
}

// swfAgenda keeps the open tasks and timers of an execution in memory while
// settle applies one deadline after the other, so that each deadline does not
// read them all again. The changes that settle makes to an open execution
// update it. Nothing else changes a task or a timer afterwards: settle is the
// last step of a transaction.
type swfAgenda struct {
	tasks  []*swfTask
	timers []*swfTimer
}

// swfRuns holds the executions of one domain that one transaction works on. A
// parent, its children and the target of a signal change each other, so every
// part of the transaction must see the same copy of an execution.
type swfRuns struct {
	region, domain string
	retentionMs    int64
	loaded         map[string]*swfExec
	settling       bool
}

func swfNewRuns(region string, d *swfDomain) *swfRuns {
	return &swfRuns{region: region, domain: d.name, retentionMs: d.retentionMs(), loaded: map[string]*swfExec{}}
}

func (r *swfRuns) add(x *swfExec) *swfExec {
	x.runs, x.retentionMs = r, r.retentionMs
	r.loaded[x.runID] = x
	return x
}

// find returns an execution, or nil when the domain keeps none with this ID.
func (r *swfRuns) find(tx *sql.Tx, runID string) (*swfExec, error) {
	if x := r.loaded[runID]; x != nil {
		return x, nil
	}
	x, err := swfScanExec(tx.QueryRow(`SELECT `+swfExecColumns+` FROM swf_executions WHERE region=? AND domain=? AND run_id=?`, r.region, r.domain, runID), r.region, r.domain)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.add(x), nil
}

// open returns the open execution of a workflow ID, or nil.
func (r *swfRuns) open(tx *sql.Tx, workflowID string) (*swfExec, error) {
	if err := r.save(tx); err != nil {
		return nil, err
	}
	var run string
	err := tx.QueryRow(`SELECT run_id FROM swf_executions WHERE region=? AND domain=? AND workflow_id=? AND status='OPEN'`, r.region, r.domain, workflowID).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r.find(tx, run)
}

func (r *swfRuns) save(tx *sql.Tx) error {
	for _, x := range r.loaded {
		if err := x.save(tx); err != nil {
			return err
		}
	}
	return nil
}

// settle applies every deadline of the domain that passed by now, one at a
// time and oldest first, so that the history of a parent and of its children
// stay in time order. It also saves every changed execution.
func (r *swfRuns) settle(tx *sql.Tx, now int64) error {
	r.settling = true
	for {
		if err := r.save(tx); err != nil {
			return err
		}
		var run string
		err := tx.QueryRow(swfDueExecution, r.region, r.domain, now).Scan(&run)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		x, err := r.find(tx, run)
		if err != nil {
			return err
		}
		if err := x.expire(tx, now); err != nil {
			return err
		}
	}
}

const swfExecColumns = `run_id, workflow_id, type_name, type_version, status, close_status, start_ms, close_ms, tags, config,
	cancel_requested, last_activity_ms, context, next_event, pending, deadline_ms`

func swfScanExec(row interface{ Scan(...any) error }, region, domain string) (*swfExec, error) {
	x := &swfExec{region: region, domain: domain}
	var tags, cfg string
	if err := row.Scan(&x.runID, &x.workflowID, &x.typeName, &x.typeVersion, &x.status, &x.closeStatus, &x.start, &x.closed, &tags, &cfg,
		&x.cancelRequested, &x.lastActivity, &x.context, &x.nextEvent, &x.pending, &x.deadline); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(tags), &x.tags); err != nil {
		return nil, fmt.Errorf("stored SWF execution tags are damaged: %w", err)
	}
	if err := json.Unmarshal([]byte(cfg), &x.cfg); err != nil || x.cfg == nil {
		return nil, errors.New("stored SWF execution configuration is damaged")
	}
	return x, nil
}

func swfOpenRuns(tx *sql.Tx, region, domain string) (*swfRuns, error) {
	d, err := swfLoadDomain(tx, region, domain)
	if err != nil {
		return nil, err
	}
	return swfNewRuns(region, d), nil
}

func swfLoadExec(tx *sql.Tx, region, domain, runID string) (*swfExec, error) {
	runs, err := swfOpenRuns(tx, region, domain)
	if err != nil {
		return nil, err
	}
	x, err := runs.find(tx, runID)
	if err == nil && x == nil {
		err = swfNotFound("Unknown execution: runId=%s", runID)
	}
	return x, err
}

func swfOpenExec(tx *sql.Tx, region, domain, workflowID string) (*swfExec, error) {
	runs, err := swfOpenRuns(tx, region, domain)
	if err != nil {
		return nil, err
	}
	x, err := runs.open(tx, workflowID)
	if err == nil && x == nil {
		err = swfNotFound("Unknown execution: workflowId=%s", workflowID)
	}
	return x, err
}

func (x *swfExec) save(tx *sql.Tx) error {
	if x.gone || !x.changed {
		return nil
	}
	x.changed, x.deadline = false, 0
	if x.status == "OPEN" {
		next, err := x.next(tx)
		if err != nil {
			return err
		}
		x.deadline = next.at
	}
	tags, _ := json.Marshal(x.tags)
	cfg, _ := json.Marshal(x.cfg)
	_, err := tx.Exec(`UPDATE swf_executions SET status=?, close_status=?, close_ms=?, tags=?, config=?, cancel_requested=?, last_activity_ms=?,
		context=?, next_event=?, pending=?, deadline_ms=? WHERE region=? AND domain=? AND run_id=?`,
		x.status, x.closeStatus, x.closed, string(tags), string(cfg), x.cancelRequested, x.lastActivity, x.context, x.nextEvent, x.pending, x.deadline,
		x.region, x.domain, x.runID)
	return err
}

// swfClosings names the event that closes an execution with each status.
var swfClosings = map[string]string{"COMPLETED": "WorkflowExecutionCompleted", "FAILED": "WorkflowExecutionFailed", "CANCELED": "WorkflowExecutionCanceled",
	"TIMED_OUT": "WorkflowExecutionTimedOut", "TERMINATED": "WorkflowExecutionTerminated", "CONTINUED_AS_NEW": "WorkflowExecutionContinuedAsNew"}

func swfAttributesKey(typ string) string { return string(typ[0]|0x20) + typ[1:] + "EventAttributes" }

// event appends one history event. The last of the swfMaxEvents slots is kept
// for the event that closes the execution: when any other event would take it,
// the execution is terminated with cause EVENT_LIMIT_EXCEEDED instead and that
// event is dropped. Nothing is recorded on an execution that is closed.
func (x *swfExec) event(tx *sql.Tx, ts int64, typ string, attrs map[string]any) (int64, error) {
	if x.status != "OPEN" {
		return 0, nil
	}
	if x.nextEvent >= swfMaxEvents {
		return 0, x.finish(tx, ts, "TERMINATED", map[string]any{"childPolicy": x.cfg["childPolicy"], "cause": "EVENT_LIMIT_EXCEEDED"})
	}
	return x.record(tx, ts, typ, attrs)
}

func (x *swfExec) record(tx *sql.Tx, ts int64, typ string, attrs map[string]any) (int64, error) {
	id := x.nextEvent
	x.nextEvent++
	x.changed = true
	raw, _ := json.Marshal(attrs)
	_, err := tx.Exec(`INSERT INTO swf_events(region,domain,run_id,event_id,ts_ms,type,attr_key,attrs) VALUES(?,?,?,?,?,?,?,?)`,
		x.region, x.domain, x.runID, id, ts, typ, swfAttributesKey(typ), string(raw))
	return id, err
}

type swfEvent struct {
	id, ts          int64
	typ, key, attrs string
}

func (e swfEvent) wire() map[string]any {
	out := map[string]any{"eventId": e.id, "eventType": e.typ, "eventTimestamp": swfTime(e.ts)}
	var attrs map[string]any
	_ = json.Unmarshal([]byte(e.attrs), &attrs)
	out[e.key] = attrs
	return out
}

func (x *swfExec) events(tx *sql.Tx, descending bool) ([]swfEvent, error) {
	order := "ASC"
	if descending {
		order = "DESC"
	}
	rows, err := tx.Query(`SELECT event_id, ts_ms, type, attr_key, attrs FROM swf_events WHERE region=? AND domain=? AND run_id=? ORDER BY event_id `+order, x.region, x.domain, x.runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []swfEvent
	for rows.Next() {
		var e swfEvent
		if err := rows.Scan(&e.id, &e.ts, &e.typ, &e.key, &e.attrs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// swfTask is one open decision or activity task.
type swfTask struct {
	token, kind, taskList, activityID, activityName, activityVersion, input    string
	priority, seq, scheduledEvent, startedEvent, scheduled, started, heartbeat int64
	details, toStart, toClose, startToClose, heartbeatTimeout                  string
	due                                                                        int64
	dueType                                                                    string
}

// plan sets the first time limit of the task that ends, and its type. A task
// without a running limit is never due.
func (t *swfTask) plan() {
	t.due, t.dueType = math.MaxInt64, ""
	offer := func(from int64, text, name string) {
		if d, ok := swfLimit(text); ok && from+d < t.due {
			t.due, t.dueType = from+d, name
		}
	}
	switch {
	case t.kind == "decision":
		if t.startedEvent != 0 {
			offer(t.started, t.startToClose, "START_TO_CLOSE")
		}
	case t.startedEvent == 0:
		offer(t.scheduled, t.toStart, "SCHEDULE_TO_START")
		offer(t.scheduled, t.toClose, "SCHEDULE_TO_CLOSE")
	default:
		offer(t.started, t.startToClose, "START_TO_CLOSE")
		offer(max(t.started, t.heartbeat), t.heartbeatTimeout, "HEARTBEAT")
		offer(t.scheduled, t.toClose, "SCHEDULE_TO_CLOSE")
	}
}

const swfTaskColumns = `token, kind, task_list, priority, seq, activity_id, activity_name, activity_version, input, scheduled_event, started_event,
	scheduled_ms, started_ms, heartbeat_ms, heartbeat_details, to_start, to_close, start_to_close, heartbeat`

// The queries that settle repeats. Each one finds its rows through an index.
const (
	swfDueExecution = `SELECT run_id FROM swf_executions WHERE region=? AND domain=? AND status='OPEN' AND deadline_ms<=? ORDER BY deadline_ms, run_id LIMIT 1`
	swfRunTasks     = `SELECT ` + swfTaskColumns + ` FROM swf_tasks WHERE region=? AND domain=? AND run_id=? ORDER BY seq`
	swfNextTaskSeq  = `SELECT COALESCE(MAX(seq),0)+1 FROM swf_tasks`
)

func swfScanTask(row interface{ Scan(...any) error }) (*swfTask, error) {
	t := &swfTask{}
	err := row.Scan(&t.token, &t.kind, &t.taskList, &t.priority, &t.seq, &t.activityID, &t.activityName, &t.activityVersion, &t.input,
		&t.scheduledEvent, &t.startedEvent, &t.scheduled, &t.started, &t.heartbeat, &t.details, &t.toStart, &t.toClose, &t.startToClose, &t.heartbeatTimeout)
	t.plan()
	return t, err
}

// upcoming returns the agenda of the execution, or nil outside settle.
func (x *swfExec) upcoming(tx *sql.Tx) (*swfAgenda, error) {
	if x.agenda != nil || x.runs == nil || !x.runs.settling {
		return x.agenda, nil
	}
	tasks, err := x.readTasks(tx)
	if err != nil {
		return nil, err
	}
	timers, err := x.readTimers(tx)
	if err != nil {
		return nil, err
	}
	x.agenda = &swfAgenda{tasks: tasks, timers: timers}
	return x.agenda, nil
}

func (x *swfExec) tasks(tx *sql.Tx) ([]*swfTask, error) {
	a, err := x.upcoming(tx)
	if err != nil {
		return nil, err
	}
	if a != nil {
		return a.tasks, nil
	}
	return x.readTasks(tx)
}

func (x *swfExec) readTasks(tx *sql.Tx) ([]*swfTask, error) {
	rows, err := tx.Query(swfRunTasks, x.region, x.domain, x.runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*swfTask
	for rows.Next() {
		t, err := swfScanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (x *swfExec) insertTask(tx *sql.Tx, t *swfTask) error {
	token, err := swfRandom(48)
	if err != nil {
		return err
	}
	t.token = token
	if err := tx.QueryRow(swfNextTaskSeq).Scan(&t.seq); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO swf_tasks(token,region,domain,run_id,kind,task_list,priority,seq,activity_id,activity_name,activity_version,input,
		scheduled_event,started_event,scheduled_ms,started_ms,heartbeat_ms,heartbeat_details,to_start,to_close,start_to_close,heartbeat)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.token, x.region, x.domain, x.runID, t.kind, t.taskList, t.priority, t.seq, t.activityID, t.activityName, t.activityVersion, t.input,
		t.scheduledEvent, t.startedEvent, t.scheduled, t.started, t.heartbeat, t.details, t.toStart, t.toClose, t.startToClose, t.heartbeatTimeout)
	if err == nil && x.agenda != nil {
		t.plan()
		x.agenda.tasks = append(x.agenda.tasks, t)
	}
	return err
}

func swfDeleteTask(tx *sql.Tx, token string) error {
	_, err := tx.Exec(`DELETE FROM swf_tasks WHERE token=?`, token)
	return err
}

func (x *swfExec) priorityValue() int64 { return swfSeconds2(x.cfg["taskPriority"]) }

func swfSeconds2(value string) int64 {
	n, _ := swfParseInt(value)
	return n
}

// scheduleDecision records a DecisionTaskScheduled event and queues a decision
// task, unless one is already queued. While one is being worked on, the
// request for another is held in pending until that task completes.
func (x *swfExec) scheduleDecision(tx *sql.Tx, ts int64) error {
	if x.status != "OPEN" {
		return nil
	}
	tasks, err := x.tasks(tx)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.kind == "decision" {
			if t.startedEvent != 0 {
				x.pending, x.changed = true, true
			}
			return nil
		}
	}
	attrs := map[string]any{"taskList": map[string]any{"name": x.cfg["taskList"]}}
	if x.cfg["taskPriority"] != "" {
		attrs["taskPriority"] = x.cfg["taskPriority"]
	}
	attrs["startToCloseTimeout"] = x.cfg["taskTimeout"]
	id, err := x.event(tx, ts, "DecisionTaskScheduled", attrs)
	if err != nil || x.status != "OPEN" {
		return err
	}
	return x.insertTask(tx, &swfTask{kind: "decision", taskList: x.cfg["taskList"], priority: x.priorityValue(), scheduledEvent: id, scheduled: ts,
		startToClose: x.cfg["taskTimeout"]})
}

type swfExpiry struct {
	at          int64
	task        *swfTask
	timer       *swfTimer
	timeoutType string
}

// swfLimit converts a duration text to milliseconds; false means unlimited.
func swfLimit(text string) (int64, bool) {
	if text == "" || text == "NONE" {
		return 0, false
	}
	return swfSeconds(text) * 1000, true
}

func (x *swfExec) execDeadline() int64 {
	seconds := swfSeconds(x.cfg["executionTimeout"])
	if x.cfg["executionTimeout"] == "NONE" || seconds > swfYearSeconds {
		seconds = swfYearSeconds
	}
	return x.start + seconds*1000
}

// next returns the earliest deadline among the execution, its tasks and its
// timers.
func (x *swfExec) next(tx *sql.Tx) (swfExpiry, error) {
	best := swfExpiry{at: x.execDeadline(), timeoutType: "EXECUTION"}
	tasks, err := x.tasks(tx)
	if err != nil {
		return best, err
	}
	timers, err := x.timers(tx)
	if err != nil {
		return best, err
	}
	for _, t := range tasks {
		if t.due < best.at {
			best = swfExpiry{at: t.due, task: t, timeoutType: t.dueType}
		}
	}
	for _, t := range timers {
		if t.fire < best.at {
			best = swfExpiry{at: t.fire, timer: t}
		}
	}
	return best, nil
}

// expire applies the oldest deadline of this execution if it passed by now.
func (x *swfExec) expire(tx *sql.Tx, now int64) error {
	x.changed = true
	expiry, err := x.next(tx)
	if err != nil || expiry.at > now {
		return err
	}
	switch t := expiry.task; {
	case expiry.timer != nil:
		if err := x.deleteTimer(tx, expiry.timer.id); err != nil {
			return err
		}
		x.agenda.timers = slices.DeleteFunc(x.agenda.timers, func(t *swfTimer) bool { return t == expiry.timer })
		_, err = x.event(tx, expiry.at, "TimerFired", map[string]any{"timerId": expiry.timer.id, "startedEventId": expiry.timer.started})
	case t == nil:
		return x.finish(tx, expiry.at, "TIMED_OUT", map[string]any{"timeoutType": "START_TO_CLOSE", "childPolicy": x.cfg["childPolicy"]})
	default:
		if err := swfDeleteTask(tx, t.token); err != nil {
			return err
		}
		x.agenda.tasks = slices.DeleteFunc(x.agenda.tasks, func(other *swfTask) bool { return other == t })
		attrs := map[string]any{"timeoutType": expiry.timeoutType, "scheduledEventId": t.scheduledEvent, "startedEventId": t.startedEvent}
		if t.kind == "decision" {
			_, err = x.event(tx, expiry.at, "DecisionTaskTimedOut", attrs)
			x.pending = false
			break
		}
		if expiry.timeoutType == "HEARTBEAT" && t.details != "" {
			attrs["details"] = t.details
		}
		_, err = x.event(tx, expiry.at, "ActivityTaskTimedOut", attrs)
	}
	if err != nil {
		return err
	}
	return x.scheduleDecision(tx, expiry.at)
}

// settle saves this execution and every other one the transaction changed, and
// applies the deadlines of the domain that passed by now.
func (x *swfExec) settle(tx *sql.Tx, now int64) error { return x.runs.settle(tx, now) }

// swfSettleDomain applies every deadline that passed, then removes the closed
// executions whose retention ended.
func swfSettleDomain(tx *sql.Tx, d *swfDomain, region string, now int64) error {
	if err := swfNewRuns(region, d).settle(tx, now); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM swf_executions WHERE region=? AND domain=? AND status='CLOSED' AND close_ms+?<=?`, region, d.name, d.retentionMs(), now)
	return err
}
