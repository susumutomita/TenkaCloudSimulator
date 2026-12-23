package catalog

import (
	"database/sql"
	"errors"
	"strings"
)

func (q *request) swfPickTask(tx *sql.Tx, kind, domain, list string) (*swfTask, error) {
	t, err := swfScanTask(tx.QueryRow(`SELECT `+swfTaskColumns+` FROM swf_tasks WHERE region=? AND domain=? AND kind=? AND task_list=? AND started_event=0
		ORDER BY priority DESC, seq ASC LIMIT 1`, q.region, domain, kind, list))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return t, err
}

func (q *request) swfStartTask(tx *sql.Tx, domain string, t *swfTask, now int64) (*swfExec, error) {
	var run string
	if err := tx.QueryRow(`SELECT run_id FROM swf_tasks WHERE token=?`, t.token).Scan(&run); err != nil {
		return nil, err
	}
	x, err := swfLoadExec(tx, q.region, domain, run)
	if err != nil {
		return nil, err
	}
	identity, _ := q.input["identity"].(string)
	attrs := map[string]any{"scheduledEventId": t.scheduledEvent}
	if identity != "" {
		attrs["identity"] = identity
	}
	typ := "DecisionTaskStarted"
	if t.kind == "activity" {
		typ = "ActivityTaskStarted"
	}
	id, err := x.event(tx, now, typ, attrs)
	if err != nil {
		return nil, err
	}
	t.startedEvent, t.started = id, now
	_, err = tx.Exec(`UPDATE swf_tasks SET started_event=?, started_ms=? WHERE token=?`, id, now, t.token)
	return x, err
}

func (q *request) swfPollDecision(tx *sql.Tx, page swfPage, scope string, now int64) (map[string]any, error) {
	domain := q.input["domain"].(string)
	list := q.input["taskList"].(map[string]any)["name"].(string)
	var t *swfTask
	var x *swfExec
	var prefix string
	if page.after != "" {
		token, _, ok := strings.Cut(page.after, "|")
		if !ok {
			return nil, swfInvalid("The nextPageToken is not valid.")
		}
		found, err := swfScanTask(tx.QueryRow(`SELECT `+swfTaskColumns+` FROM swf_tasks WHERE token=? AND region=? AND domain=? AND kind='decision' AND started_event>0 AND task_list=?`,
			token, q.region, domain, list))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, swfNotFound("The decision task of this page token is no longer open.")
		}
		if err != nil {
			return nil, err
		}
		var run string
		if err := tx.QueryRow(`SELECT run_id FROM swf_tasks WHERE token=?`, token).Scan(&run); err != nil {
			return nil, err
		}
		if x, err = swfLoadExec(tx, q.region, domain, run); err != nil {
			return nil, err
		}
		t = found
	} else {
		var err error
		if t, err = q.swfPickTask(tx, "decision", domain, list); err != nil {
			return nil, err
		}
		if t == nil {
			return map[string]any{"taskToken": "", "startedEventId": int64(0)}, nil
		}
		if x, err = q.swfStartTask(tx, domain, t, now); err != nil {
			return nil, err
		}
		if err := x.settle(tx, now); err != nil {
			return nil, err
		}
		if x.status != "OPEN" {
			return map[string]any{"taskToken": "", "startedEventId": int64(0)}, nil
		}
	}
	prefix = t.token + "|"
	events, err := x.events(tx, false)
	if err != nil {
		return nil, err
	}
	var previous int64
	for _, e := range events {
		if e.typ == "DecisionTaskStarted" && e.id < t.startedEvent {
			previous = e.id
		}
	}
	if start, _ := q.input["startAtPreviousStartedEvent"].(bool); start && previous > 0 {
		events = events[previous-1:]
	}
	if page.reverse {
		for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
			events[i], events[j] = events[j], events[i]
		}
	}
	out := q.swfHistory(events, page, scope, prefix, page.reverse)
	out["taskToken"], out["startedEventId"] = t.token, t.startedEvent
	out["workflowExecution"] = swfWorkflowExecution(x)
	out["workflowType"] = x.workflowType()
	// The official example answers 0 for the first decision task.
	out["previousStartedEventId"] = previous
	return out, nil
}

func (q *request) swfPollActivity(tx *sql.Tx, now int64) (map[string]any, error) {
	domain := q.input["domain"].(string)
	list := q.input["taskList"].(map[string]any)["name"].(string)
	t, err := q.swfPickTask(tx, "activity", domain, list)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return map[string]any{"taskToken": "", "startedEventId": int64(0)}, nil
	}
	x, err := q.swfStartTask(tx, domain, t, now)
	if err != nil {
		return nil, err
	}
	if err := x.settle(tx, now); err != nil {
		return nil, err
	}
	if x.status != "OPEN" {
		return map[string]any{"taskToken": "", "startedEventId": int64(0)}, nil
	}
	out := map[string]any{"taskToken": t.token, "activityId": t.activityID, "startedEventId": t.startedEvent,
		"workflowExecution": swfWorkflowExecution(x), "activityType": map[string]any{"name": t.activityName, "version": t.activityVersion}}
	if t.input != "" {
		out["input"] = t.input
	}
	return out, nil
}

// swfRespond serves the task-token operations. The token alone names the
// domain, so the caller is authorized on the domain that issued it; an
// unknown token is authorized on every domain and reported only to a caller
// who may act on all of them.
func (q *request) swfRespond() (map[string]any, error) {
	token := q.input["taskToken"].(string)
	resource := "arn:aws:swf::" + q.e.cfg.Account + ":/domain/*"
	var issued string
	err := q.e.store.db.QueryRowContext(q.ctx, `SELECT domain FROM swf_tasks WHERE token=? AND region=?`, token, q.region).Scan(&issued)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		resource = q.swfDomainARN(issued)
	}
	view, err := q.swfPolicyView()
	if err != nil {
		return nil, err
	}
	if err := q.swfAuthorizeWith(view, resource); err != nil {
		return nil, err
	}
	// Each decision is authorized as its own swf action before the transaction
	// starts, so no policy lookup runs while the database is held.
	var allowed []bool
	if q.op.Name == "RespondDecisionTaskCompleted" && issued != "" {
		decisions, err := swfValidateDecisions(q.input)
		if err != nil {
			return nil, err
		}
		for _, decision := range decisions {
			verdict, err := q.swfEvaluate(view, "swf:"+decision.typ, resource)
			if err != nil {
				return nil, err
			}
			allowed = append(allowed, verdict == "allowed")
		}
	}
	return q.swfTransact(issued, func(tx *sql.Tx) (map[string]any, error) {
		if issued == "" {
			return nil, swfNotFound("Unknown task token.")
		}
		d, err := swfLoadDomain(tx, q.region, issued)
		if err != nil {
			return nil, err
		}
		now := q.swfNow()
		kind := "activity"
		if q.op.Name == "RespondDecisionTaskCompleted" {
			kind = "decision"
		}
		t, err := swfScanTask(tx.QueryRow(`SELECT `+swfTaskColumns+` FROM swf_tasks WHERE token=? AND region=? AND domain=? AND kind=? AND started_event>0`, token, q.region, issued, kind))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, swfNotFound("The task is no longer open: it completed, timed out or its execution closed.")
		}
		if err != nil {
			return nil, err
		}
		var run string
		if err := tx.QueryRow(`SELECT run_id FROM swf_tasks WHERE token=?`, token).Scan(&run); err != nil {
			return nil, err
		}
		x, err := swfLoadExec(tx, q.region, issued, run)
		if err != nil {
			return nil, err
		}
		if kind == "decision" {
			return nil, q.swfDecide(tx, d, x, t, now, allowed)
		}
		if q.op.Name == "RecordActivityTaskHeartbeat" {
			details, _ := q.input["details"].(string)
			if _, err := tx.Exec(`UPDATE swf_tasks SET heartbeat_ms=?, heartbeat_details=? WHERE token=?`, now, details, token); err != nil {
				return nil, err
			}
			requested, err := swfCancelRequested(tx, token)
			if err != nil {
				return nil, err
			}
			x.changed = true
			return map[string]any{"cancelRequested": requested > 0}, x.settle(tx, now)
		}
		attrs := map[string]any{"scheduledEventId": t.scheduledEvent, "startedEventId": t.startedEvent}
		typ, members := "ActivityTaskCompleted", []string{"result"}
		switch q.op.Name {
		case "RespondActivityTaskFailed":
			typ, members = "ActivityTaskFailed", []string{"reason", "details"}
		case "RespondActivityTaskCanceled":
			typ, members = "ActivityTaskCanceled", []string{"details"}
			requested, err := swfCancelRequested(tx, token)
			if err != nil {
				return nil, err
			}
			if requested > 0 {
				attrs["latestCancelRequestedEventId"] = requested
			}
		}
		for _, m := range members {
			if text, ok := q.input[m].(string); ok {
				attrs[m] = text
			}
		}
		if _, err := x.event(tx, now, typ, attrs); err != nil {
			return nil, err
		}
		if err := swfDeleteTask(tx, token); err != nil {
			return nil, err
		}
		if err := x.scheduleDecision(tx, now); err != nil {
			return nil, err
		}
		return nil, x.settle(tx, now)
	})
}
