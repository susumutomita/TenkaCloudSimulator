package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
)

// This file holds what an execution owns besides its tasks, and what links it
// to other executions: timers, the parent and the children, and the ways one
// execution closes, signals, cancels or starts another.

// swfTimer is one timer that has not fired yet.
type swfTimer struct {
	id            string
	started, fire int64
}

func (x *swfExec) timers(tx *sql.Tx) ([]*swfTimer, error) {
	a, err := x.upcoming(tx)
	if err != nil {
		return nil, err
	}
	if a != nil {
		return a.timers, nil
	}
	return x.readTimers(tx)
}

func (x *swfExec) readTimers(tx *sql.Tx) ([]*swfTimer, error) {
	rows, err := tx.Query(`SELECT timer_id, started_event, fire_ms FROM swf_timers WHERE region=? AND domain=? AND run_id=? ORDER BY fire_ms, started_event`, x.region, x.domain, x.runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*swfTimer
	for rows.Next() {
		t := &swfTimer{}
		if err := rows.Scan(&t.id, &t.started, &t.fire); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (x *swfExec) deleteTimer(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`DELETE FROM swf_timers WHERE region=? AND domain=? AND run_id=? AND timer_id=?`, x.region, x.domain, x.runID, id)
	return err
}

// swfCancelRequested returns the ID of the last ActivityTaskCancelRequested
// event of an activity task, or 0.
func swfCancelRequested(tx *sql.Tx, token string) (int64, error) {
	var event int64
	err := tx.QueryRow(`SELECT requested_event FROM swf_activity_cancels WHERE token=?`, token).Scan(&event)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return event, err
}

// swfLink names the parent of a child execution and the events of the parent's
// history that started it.
type swfLink struct {
	workflowID, runID  string
	initiated, started int64
}

func (l *swfLink) execution() map[string]any {
	return map[string]any{"workflowId": l.workflowID, "runId": l.runID}
}

// parent returns the link of a child execution, or nil.
func (x *swfExec) parent(tx *sql.Tx) (*swfLink, error) {
	l := &swfLink{}
	err := tx.QueryRow(`SELECT parent_workflow_id, parent_run_id, initiated_event, started_event FROM swf_children WHERE region=? AND domain=? AND run_id=?`, x.region, x.domain, x.runID).
		Scan(&l.workflowID, &l.runID, &l.initiated, &l.started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return l, err
}

func (x *swfExec) setParent(tx *sql.Tx, l *swfLink) error {
	_, err := tx.Exec(`INSERT INTO swf_children(region,domain,run_id,parent_workflow_id,parent_run_id,initiated_event,started_event) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(region,domain,run_id) DO UPDATE SET started_event=excluded.started_event`,
		x.region, x.domain, x.runID, l.workflowID, l.runID, l.initiated, l.started)
	return err
}

// children returns the run IDs of the open child executions, oldest first.
func (x *swfExec) children(tx *sql.Tx) ([]string, error) {
	if err := x.runs.save(tx); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT c.run_id FROM swf_children c JOIN swf_executions e ON e.region=c.region AND e.domain=c.domain AND e.run_id=c.run_id
		WHERE c.region=? AND c.domain=? AND c.parent_run_id=? AND e.status='OPEN' ORDER BY c.initiated_event, c.run_id`, x.region, x.domain, x.runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var run string
		if err := rows.Scan(&run); err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// swfClosingDetails lists what the parent's history repeats from the event that
// closed its child.
var swfClosingDetails = map[string][]string{"COMPLETED": {"result"}, "FAILED": {"reason", "details"}, "CANCELED": {"details"}, "TIMED_OUT": {"timeoutType"}}

// finish closes an open execution. It records the closing event, drops the open
// tasks and timers, tells the parent, and applies the child policy when the
// execution was terminated or timed out. A domain whose retention is zero keeps
// no record of the closed execution.
func (x *swfExec) finish(tx *sql.Tx, ts int64, status string, attrs map[string]any) error {
	if x.status != "OPEN" {
		return nil
	}
	if _, err := x.record(tx, ts, swfClosings[status], attrs); err != nil {
		return err
	}
	parent, err := x.parent(tx)
	if err != nil {
		return err
	}
	x.status, x.closeStatus, x.closed, x.pending = "CLOSED", status, ts, false
	for _, table := range []string{"swf_tasks", "swf_timers"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE region=? AND domain=? AND run_id=?`, x.region, x.domain, x.runID); err != nil {
			return err
		}
	}
	if x.agenda != nil {
		x.agenda = &swfAgenda{}
	}
	if x.retentionMs == 0 {
		x.gone = true
		if _, err := tx.Exec(`DELETE FROM swf_executions WHERE region=? AND domain=? AND run_id=?`, x.region, x.domain, x.runID); err != nil {
			return err
		}
	} else if err := x.save(tx); err != nil {
		return err
	}
	// The run that continues a child reports to the parent when it closes.
	if parent != nil && status != "CONTINUED_AS_NEW" {
		if err := x.tellParent(tx, ts, parent, status, attrs); err != nil {
			return err
		}
	}
	if status != "TERMINATED" && status != "TIMED_OUT" {
		return nil
	}
	return x.applyChildPolicy(tx, ts, attrs["childPolicy"])
}

func (x *swfExec) tellParent(tx *sql.Tx, ts int64, link *swfLink, status string, attrs map[string]any) error {
	parent, err := x.runs.find(tx, link.runID)
	if err != nil || parent == nil || parent.status != "OPEN" {
		return err
	}
	told := swfCopy(attrs, swfClosingDetails[status]...)
	told["workflowExecution"], told["workflowType"] = swfWorkflowExecution(x), x.workflowType()
	told["initiatedEventId"], told["startedEventId"] = link.initiated, link.started
	if _, err := parent.event(tx, ts, "Child"+swfClosings[status], told); err != nil {
		return err
	}
	return parent.scheduleDecision(tx, ts)
}

func (x *swfExec) applyChildPolicy(tx *sql.Tx, ts int64, policy any) error {
	if policy != "TERMINATE" && policy != "REQUEST_CANCEL" {
		return nil
	}
	runs, err := x.children(tx)
	if err != nil {
		return err
	}
	const cause = "CHILD_POLICY_APPLIED"
	for _, run := range runs {
		child, err := x.runs.find(tx, run)
		if err != nil {
			return err
		}
		if policy == "TERMINATE" {
			err = child.finish(tx, ts, "TERMINATED", map[string]any{"childPolicy": child.cfg["childPolicy"], "cause": cause})
		} else {
			_, err = child.requestCancel(tx, ts, map[string]any{"cause": cause})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// signal records a signal and reports whether the execution took it.
func (x *swfExec) signal(tx *sql.Tx, ts int64, attrs map[string]any) (bool, error) {
	id, err := x.event(tx, ts, "WorkflowExecutionSignaled", attrs)
	if err != nil || id == 0 {
		return false, err
	}
	return true, x.scheduleDecision(tx, ts)
}

// requestCancel records the first cancellation request and reports whether the
// execution took it. A later request changes nothing.
func (x *swfExec) requestCancel(tx *sql.Tx, ts int64, attrs map[string]any) (bool, error) {
	if x.cancelRequested {
		return x.status == "OPEN", nil
	}
	id, err := x.event(tx, ts, "WorkflowExecutionCancelRequested", attrs)
	if err != nil || id == 0 {
		return false, err
	}
	x.cancelRequested = true
	return true, x.scheduleDecision(tx, ts)
}

func (x *swfExec) workflowType() map[string]any {
	return map[string]any{"name": x.typeName, "version": x.typeVersion}
}

// swfCopy returns a new map with the named members that are present. An empty
// runId means that no run was named, so it is left out.
func swfCopy(from map[string]any, members ...string) map[string]any {
	out := map[string]any{}
	for _, m := range members {
		if value, ok := from[m]; ok && (m != "runId" || value != "") {
			out[m] = value
		}
	}
	return out
}

// swfUndefined maps the failure cause of a missing value to the message of the
// fault StartWorkflowExecution answers for it.
var swfUndefined = map[string]string{
	"DEFAULT_TASK_LIST_UNDEFINED":                        "A task list must be given or defaulted by the workflow type.",
	"DEFAULT_EXECUTION_START_TO_CLOSE_TIMEOUT_UNDEFINED": "An executionStartToCloseTimeout must be given or defaulted by the workflow type.",
	"DEFAULT_TASK_START_TO_CLOSE_TIMEOUT_UNDEFINED":      "A taskStartToCloseTimeout must be given or defaulted by the workflow type.",
	"DEFAULT_CHILD_POLICY_UNDEFINED":                     "A childPolicy must be given or defaulted by the workflow type.",
}

// swfStartConfig resolves the configuration of a new execution from the given
// members and the defaults of its type. cause names the first required value
// that neither has.
func swfStartConfig(t *swfType, given map[string]any) (cfg map[string]string, cause string) {
	cfg = map[string]string{}
	if list, ok := given["taskList"].(map[string]any); ok {
		cfg["taskList"], _ = list["name"].(string)
	} else if list, ok := t.config["defaultTaskList"].(map[string]any); ok {
		cfg["taskList"], _ = list["name"].(string)
	}
	if cfg["taskList"] == "" {
		return nil, "DEFAULT_TASK_LIST_UNDEFINED"
	}
	for _, v := range []struct{ key, member, def, cause string }{
		{"executionTimeout", "executionStartToCloseTimeout", "defaultExecutionStartToCloseTimeout", "DEFAULT_EXECUTION_START_TO_CLOSE_TIMEOUT_UNDEFINED"},
		{"taskTimeout", "taskStartToCloseTimeout", "defaultTaskStartToCloseTimeout", "DEFAULT_TASK_START_TO_CLOSE_TIMEOUT_UNDEFINED"},
		{"childPolicy", "childPolicy", "defaultChildPolicy", "DEFAULT_CHILD_POLICY_UNDEFINED"},
		{"taskPriority", "taskPriority", "defaultTaskPriority", ""},
		{"lambdaRole", "lambdaRole", "defaultLambdaRole", ""},
	} {
		value, _ := given[v.member].(string)
		if value == "" {
			value, _ = t.config[v.def].(string)
		}
		if value == "" && v.cause != "" {
			return nil, v.cause
		}
		if value != "" {
			cfg[v.key] = value
		}
	}
	return cfg, ""
}

// swfValidateStart checks the timeouts and the priority a new execution is
// given. Only the decisions accept an execution timeout of NONE.
func swfValidateStart(prefix string, given map[string]any, none bool) error {
	for _, member := range []string{"executionStartToCloseTimeout", "taskStartToCloseTimeout"} {
		if text, ok := given[member].(string); ok && text != "" {
			if err := swfDuration(prefix+member, text, none || member == "taskStartToCloseTimeout"); err != nil {
				return err
			}
		}
	}
	priority, _ := given["taskPriority"].(string)
	return swfPriority(priority)
}

// full reports whether the domain has no room for count more executions.
func (r *swfRuns) full(tx *sql.Tx, count int) (bool, error) {
	var total int
	err := tx.QueryRow(`SELECT COUNT(*) FROM swf_executions WHERE region=? AND domain=?`, r.region, r.domain).Scan(&total)
	return total+count > swfMaxExecutions, err
}

// start opens an execution with its first decision task. given holds the input
// and the tags; extra holds what the started event says about its origin.
func (r *swfRuns) start(tx *sql.Tx, now int64, runID, workflowID string, t *swfType, cfg map[string]string, given, extra map[string]any) (*swfExec, error) {
	x := &swfExec{region: r.region, domain: r.domain, runID: runID, workflowID: workflowID, typeName: t.name, typeVersion: t.version, status: "OPEN",
		start: now, cfg: cfg, nextEvent: 1}
	list, _ := given["tagList"].([]any)
	for _, tag := range list {
		x.tags = append(x.tags, tag.(string))
	}
	rawTags, _ := json.Marshal(x.tags)
	rawCfg, _ := json.Marshal(cfg)
	if _, err := tx.Exec(`INSERT INTO swf_executions(region,domain,run_id,workflow_id,type_name,type_version,status,close_status,start_ms,close_ms,tags,config,
		cancel_requested,last_activity_ms,context,next_event,pending,deadline_ms) VALUES(?,?,?,?,?,?,'OPEN','',?,0,?,?,0,0,'',1,0,?)`,
		x.region, x.domain, runID, workflowID, t.name, t.version, now, string(rawTags), string(rawCfg), x.execDeadline()); err != nil {
		return nil, err
	}
	r.add(x)
	started := swfConfigOut(cfg)
	started["workflowType"] = x.workflowType()
	for _, from := range []map[string]any{swfOrigin(given), extra} {
		for member, value := range from {
			started[member] = value
		}
	}
	if _, err := x.event(tx, now, "WorkflowExecutionStarted", started); err != nil {
		return nil, err
	}
	return x, x.scheduleDecision(tx, now)
}

// swfOrigin returns the input and the tags of a new execution as its events
// report them.
func swfOrigin(given map[string]any) map[string]any {
	out := swfCopy(given, "input", "tagList")
	if list, _ := out["tagList"].([]any); len(list) == 0 {
		delete(out, "tagList")
	}
	return out
}
