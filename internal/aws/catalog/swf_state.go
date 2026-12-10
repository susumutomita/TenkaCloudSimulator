package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

func swfRetention(tx *sql.Tx, region, domain string) (int64, error) {
	d, err := swfLoadDomain(tx, region, domain)
	if err != nil {
		return 0, err
	}
	return d.retentionMs(), nil
}

func swfLoadExec(tx *sql.Tx, region, domain, runID string) (*swfExec, error) {
	x, err := swfScanExec(tx.QueryRow(`SELECT `+swfExecColumns+` FROM swf_executions WHERE region=? AND domain=? AND run_id=?`, region, domain, runID), region, domain)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, swfNotFound("Unknown execution: runId=%s", runID)
	}
	if err != nil {
		return nil, err
	}
	x.retentionMs, err = swfRetention(tx, region, domain)
	return x, err
}

func swfOpenExec(tx *sql.Tx, region, domain, workflowID string) (*swfExec, error) {
	x, err := swfScanExec(tx.QueryRow(`SELECT `+swfExecColumns+` FROM swf_executions WHERE region=? AND domain=? AND workflow_id=? AND status='OPEN'`, region, domain, workflowID), region, domain)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, swfNotFound("Unknown execution: workflowId=%s", workflowID)
	}
	if err != nil {
		return nil, err
	}
	x.retentionMs, err = swfRetention(tx, region, domain)
	return x, err
}

func (x *swfExec) save(tx *sql.Tx) error {
	if x.gone {
		return nil
	}
	tags, _ := json.Marshal(x.tags)
	cfg, _ := json.Marshal(x.cfg)
	_, err := tx.Exec(`UPDATE swf_executions SET status=?, close_status=?, close_ms=?, tags=?, config=?, cancel_requested=?, last_activity_ms=?,
		context=?, next_event=?, pending=?, deadline_ms=? WHERE region=? AND domain=? AND run_id=?`,
		x.status, x.closeStatus, x.closed, string(tags), string(cfg), x.cancelRequested, x.lastActivity, x.context, x.nextEvent, x.pending, x.deadline,
		x.region, x.domain, x.runID)
	return err
}

var swfClosingEvents = map[string]bool{"WorkflowExecutionCompleted": true, "WorkflowExecutionFailed": true, "WorkflowExecutionCanceled": true,
	"WorkflowExecutionTimedOut": true, "WorkflowExecutionTerminated": true}

// event appends one history event. The last of the swfMaxEvents slots is kept
// for the event that closes the execution: when any other event would take it,
// the execution is terminated with cause EVENT_LIMIT_EXCEEDED instead and that
// event is dropped. Nothing is recorded on an execution that is closed.
func (x *swfExec) event(tx *sql.Tx, ts int64, typ, key string, attrs map[string]any) (int64, error) {
	if x.status != "OPEN" {
		return 0, nil
	}
	if x.nextEvent >= swfMaxEvents && !swfClosingEvents[typ] {
		if _, err := x.event(tx, ts, "WorkflowExecutionTerminated", "workflowExecutionTerminatedEventAttributes",
			map[string]any{"childPolicy": x.cfg["childPolicy"], "cause": "EVENT_LIMIT_EXCEEDED"}); err != nil {
			return 0, err
		}
		return 0, x.closeExec(tx, ts, "TERMINATED")
	}
	id := x.nextEvent
	x.nextEvent++
	raw, _ := json.Marshal(attrs)
	_, err := tx.Exec(`INSERT INTO swf_events(region,domain,run_id,event_id,ts_ms,type,attr_key,attrs) VALUES(?,?,?,?,?,?,?,?)`,
		x.region, x.domain, x.runID, id, ts, typ, key, string(raw))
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
}

const swfTaskColumns = `token, kind, task_list, priority, seq, activity_id, activity_name, activity_version, input, scheduled_event, started_event,
	scheduled_ms, started_ms, heartbeat_ms, heartbeat_details, to_start, to_close, start_to_close, heartbeat`

func swfScanTask(row interface{ Scan(...any) error }) (*swfTask, error) {
	t := &swfTask{}
	err := row.Scan(&t.token, &t.kind, &t.taskList, &t.priority, &t.seq, &t.activityID, &t.activityName, &t.activityVersion, &t.input,
		&t.scheduledEvent, &t.startedEvent, &t.scheduled, &t.started, &t.heartbeat, &t.details, &t.toStart, &t.toClose, &t.startToClose, &t.heartbeatTimeout)
	return t, err
}

func (x *swfExec) tasks(tx *sql.Tx) ([]*swfTask, error) {
	rows, err := tx.Query(`SELECT `+swfTaskColumns+` FROM swf_tasks WHERE region=? AND domain=? AND run_id=? ORDER BY seq`, x.region, x.domain, x.runID)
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
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM swf_tasks`).Scan(&t.seq); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO swf_tasks(token,region,domain,run_id,kind,task_list,priority,seq,activity_id,activity_name,activity_version,input,
		scheduled_event,started_event,scheduled_ms,started_ms,heartbeat_ms,heartbeat_details,to_start,to_close,start_to_close,heartbeat)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.token, x.region, x.domain, x.runID, t.kind, t.taskList, t.priority, t.seq, t.activityID, t.activityName, t.activityVersion, t.input,
		t.scheduledEvent, t.startedEvent, t.scheduled, t.started, t.heartbeat, t.details, t.toStart, t.toClose, t.startToClose, t.heartbeatTimeout)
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
				x.pending = true
			}
			return nil
		}
	}
	attrs := map[string]any{"taskList": map[string]any{"name": x.cfg["taskList"]}}
	if x.cfg["taskPriority"] != "" {
		attrs["taskPriority"] = x.cfg["taskPriority"]
	}
	attrs["startToCloseTimeout"] = x.cfg["taskTimeout"]
	id, err := x.event(tx, ts, "DecisionTaskScheduled", "decisionTaskScheduledEventAttributes", attrs)
	if err != nil || x.status != "OPEN" {
		return err
	}
	return x.insertTask(tx, &swfTask{kind: "decision", taskList: x.cfg["taskList"], priority: x.priorityValue(), scheduledEvent: id, scheduled: ts,
		startToClose: x.cfg["taskTimeout"]})
}

// closeExec records the final status. Open tasks are dropped. A domain whose
// retention is zero keeps no record of the closed execution.
func (x *swfExec) closeExec(tx *sql.Tx, ts int64, status string) error {
	if x.status != "OPEN" {
		return nil
	}
	x.status, x.closeStatus, x.closed, x.pending, x.deadline = "CLOSED", status, ts, false, 0
	if _, err := tx.Exec(`DELETE FROM swf_tasks WHERE region=? AND domain=? AND run_id=?`, x.region, x.domain, x.runID); err != nil {
		return err
	}
	if x.retentionMs == 0 {
		x.gone = true
		_, err := tx.Exec(`DELETE FROM swf_executions WHERE region=? AND domain=? AND run_id=?`, x.region, x.domain, x.runID)
		return err
	}
	return nil
}

type swfExpiry struct {
	at          int64
	task        *swfTask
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
	if seconds > swfYearSeconds {
		seconds = swfYearSeconds
	}
	return x.start + seconds*1000
}

// next returns the earliest deadline among the execution and its tasks.
func (x *swfExec) next(tasks []*swfTask) swfExpiry {
	best := swfExpiry{at: x.execDeadline(), timeoutType: "EXECUTION"}
	offer := func(at int64, t *swfTask, kind string) {
		if at < best.at {
			best = swfExpiry{at: at, task: t, timeoutType: kind}
		}
	}
	for _, t := range tasks {
		switch {
		case t.kind == "decision":
			if t.startedEvent != 0 {
				if d, ok := swfLimit(t.startToClose); ok {
					offer(t.started+d, t, "START_TO_CLOSE")
				}
			}
		case t.startedEvent == 0:
			if d, ok := swfLimit(t.toStart); ok {
				offer(t.scheduled+d, t, "SCHEDULE_TO_START")
			}
			if d, ok := swfLimit(t.toClose); ok {
				offer(t.scheduled+d, t, "SCHEDULE_TO_CLOSE")
			}
		default:
			if d, ok := swfLimit(t.startToClose); ok {
				offer(t.started+d, t, "START_TO_CLOSE")
			}
			if d, ok := swfLimit(t.heartbeatTimeout); ok {
				base := t.started
				if t.heartbeat > base {
					base = t.heartbeat
				}
				offer(base+d, t, "HEARTBEAT")
			}
			if d, ok := swfLimit(t.toClose); ok {
				offer(t.scheduled+d, t, "SCHEDULE_TO_CLOSE")
			}
		}
	}
	return best
}

// settle applies every deadline that passed by now, oldest first, then
// records the next one.
func (x *swfExec) settle(tx *sql.Tx, now int64) error {
	for x.status == "OPEN" {
		tasks, err := x.tasks(tx)
		if err != nil {
			return err
		}
		expiry := x.next(tasks)
		if expiry.at > now {
			x.deadline = expiry.at
			break
		}
		if expiry.task == nil {
			if _, err := x.event(tx, expiry.at, "WorkflowExecutionTimedOut", "workflowExecutionTimedOutEventAttributes",
				map[string]any{"timeoutType": "START_TO_CLOSE", "childPolicy": x.cfg["childPolicy"]}); err != nil {
				return err
			}
			if err := x.closeExec(tx, expiry.at, "TIMED_OUT"); err != nil {
				return err
			}
			break
		}
		t := expiry.task
		if err := swfDeleteTask(tx, t.token); err != nil {
			return err
		}
		if t.kind == "decision" {
			if _, err := x.event(tx, expiry.at, "DecisionTaskTimedOut", "decisionTaskTimedOutEventAttributes",
				map[string]any{"timeoutType": "START_TO_CLOSE", "scheduledEventId": t.scheduledEvent, "startedEventId": t.startedEvent}); err != nil {
				return err
			}
			x.pending = false
		} else {
			attrs := map[string]any{"timeoutType": expiry.timeoutType, "scheduledEventId": t.scheduledEvent, "startedEventId": t.startedEvent}
			if expiry.timeoutType == "HEARTBEAT" && t.details != "" {
				attrs["details"] = t.details
			}
			if _, err := x.event(tx, expiry.at, "ActivityTaskTimedOut", "activityTaskTimedOutEventAttributes", attrs); err != nil {
				return err
			}
		}
		if err := x.scheduleDecision(tx, expiry.at); err != nil {
			return err
		}
	}
	return x.save(tx)
}

// settleDomain removes closed executions whose retention ended and settles
// every open execution whose deadline passed.
func swfSettleDomain(tx *sql.Tx, d *swfDomain, region string, now int64) error {
	if _, err := tx.Exec(`DELETE FROM swf_executions WHERE region=? AND domain=? AND status='CLOSED' AND close_ms+?<=?`, region, d.name, d.retentionMs(), now); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT run_id FROM swf_executions WHERE region=? AND domain=? AND status='OPEN' AND deadline_ms<=? ORDER BY deadline_ms, run_id`, region, d.name, now)
	if err != nil {
		return err
	}
	var runs []string
	for rows.Next() {
		var run string
		if err := rows.Scan(&run); err != nil {
			rows.Close()
			return err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, run := range runs {
		x, err := swfLoadExec(tx, region, d.name, run)
		if err != nil {
			return err
		}
		if err := x.settle(tx, now); err != nil {
			return err
		}
	}
	return nil
}
