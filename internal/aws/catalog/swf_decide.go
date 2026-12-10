package catalog

import (
	"database/sql"
	"fmt"
)

var swfDecisionAttributes = map[string]string{
	"ScheduleActivityTask":      "scheduleActivityTaskDecisionAttributes",
	"RecordMarker":              "recordMarkerDecisionAttributes",
	"CompleteWorkflowExecution": "completeWorkflowExecutionDecisionAttributes",
	"FailWorkflowExecution":     "failWorkflowExecutionDecisionAttributes",
	"CancelWorkflowExecution":   "cancelWorkflowExecutionDecisionAttributes",
}

var swfAllDecisionMembers = []string{
	"scheduleActivityTaskDecisionAttributes", "requestCancelActivityTaskDecisionAttributes", "completeWorkflowExecutionDecisionAttributes",
	"failWorkflowExecutionDecisionAttributes", "cancelWorkflowExecutionDecisionAttributes", "continueAsNewWorkflowExecutionDecisionAttributes",
	"recordMarkerDecisionAttributes", "startTimerDecisionAttributes", "cancelTimerDecisionAttributes", "signalExternalWorkflowExecutionDecisionAttributes",
	"requestCancelExternalWorkflowExecutionDecisionAttributes", "startChildWorkflowExecutionDecisionAttributes", "scheduleLambdaFunctionDecisionAttributes",
}

var swfCloseDecisions = map[string]bool{"CompleteWorkflowExecution": true, "FailWorkflowExecution": true, "CancelWorkflowExecution": true}

// swfValidateDecisions refuses, before anything is recorded, every decision the
// simulator does not execute and every malformed attribute.
func swfValidateDecisions(input map[string]any) ([]map[string]any, error) {
	for _, member := range []string{"taskList", "taskListScheduleToStartTimeout"} {
		if _, ok := input[member]; ok {
			return nil, swfInvalid("%s (sticky task lists) is not supported by the simulator.", member)
		}
	}
	list, _ := input["decisions"].([]any)
	out := make([]map[string]any, 0, len(list))
	for i, raw := range list {
		d := raw.(map[string]any)
		typ, _ := d["decisionType"].(string)
		want, ok := swfDecisionAttributes[typ]
		if !ok {
			return nil, swfInvalid("decisions[%d]: the %s decision is not supported by the simulator.", i, typ)
		}
		for _, member := range swfAllDecisionMembers {
			if _, present := d[member]; present && member != want {
				return nil, swfInvalid("decisions[%d]: %s does not belong to a %s decision.", i, member, typ)
			}
		}
		attrs, present := d[want].(map[string]any)
		if !present {
			if typ == "ScheduleActivityTask" || typ == "RecordMarker" {
				return nil, swfInvalid("decisions[%d]: %s is required for a %s decision.", i, want, typ)
			}
			attrs = map[string]any{}
		}
		if swfCloseDecisions[typ] && i != len(list)-1 {
			return nil, swfInvalid("decisions[%d]: a %s decision must be the last decision.", i, typ)
		}
		if typ == "ScheduleActivityTask" {
			if err := swfValidateSchedule(i, attrs); err != nil {
				return nil, err
			}
		}
		out = append(out, map[string]any{"type": typ, "attrs": attrs})
	}
	return out, nil
}

func swfValidateSchedule(i int, a map[string]any) error {
	if err := swfName("activityId", a["activityId"].(string)); err != nil {
		return err
	}
	for _, member := range []string{"name", "version"} {
		if err := swfName("activityType."+member, a["activityType"].(map[string]any)[member].(string)); err != nil {
			return err
		}
	}
	if list, ok := a["taskList"].(map[string]any); ok {
		if err := swfName("taskList.name", list["name"].(string)); err != nil {
			return err
		}
	}
	for _, member := range []string{"scheduleToCloseTimeout", "scheduleToStartTimeout", "startToCloseTimeout", "heartbeatTimeout"} {
		if text, ok := a[member].(string); ok && text != "" {
			if err := swfDuration(fmt.Sprintf("decisions[%d].%s", i, member), text, true); err != nil {
				return err
			}
		}
	}
	if text, ok := a["taskPriority"].(string); ok {
		return swfPriority(text)
	}
	return nil
}

// swfDecide completes one started decision task.
func (q *request) swfDecide(tx *sql.Tx, d *swfDomain, x *swfExec, t *swfTask, now int64, allowed []bool) error {
	decisions, err := swfValidateDecisions(q.input)
	if err != nil {
		return err
	}
	completed := map[string]any{"scheduledEventId": t.scheduledEvent, "startedEventId": t.startedEvent}
	if context, ok := q.input["executionContext"].(string); ok {
		completed["executionContext"] = context
		x.context = context
	}
	completedID, err := x.event(tx, now, "DecisionTaskCompleted", "decisionTaskCompletedEventAttributes", completed)
	if err != nil {
		return err
	}
	if err := swfDeleteTask(tx, t.token); err != nil {
		return err
	}
	unhandled, wake := x.pending, false
	x.pending = false
	for i, decision := range decisions {
		typ, attrs := decision["type"].(string), decision["attrs"].(map[string]any)
		if i >= len(allowed) || !allowed[i] {
			if err = q.swfRefuseDecision(tx, x, typ, attrs, completedID, now); err != nil {
				return err
			}
			wake = true
			continue
		}
		switch typ {
		case "RecordMarker":
			marker := map[string]any{"markerName": attrs["markerName"], "decisionTaskCompletedEventId": completedID}
			if details, ok := attrs["details"].(string); ok {
				marker["details"] = details
			}
			_, err = x.event(tx, now, "MarkerRecorded", "markerRecordedEventAttributes", marker)
		case "ScheduleActivityTask":
			var failed bool
			failed, err = q.swfScheduleActivity(tx, d, x, attrs, completedID, now)
			wake = wake || failed
		default:
			err = q.swfCloseDecision(tx, x, typ, attrs, completedID, now, unhandled)
			wake = wake || unhandled
		}
		if err != nil {
			return err
		}
	}
	if x.status == "OPEN" && (unhandled || wake) {
		if err := x.scheduleDecision(tx, now); err != nil {
			return err
		}
	}
	return x.settle(tx, now)
}

func (q *request) swfCloseDecision(tx *sql.Tx, x *swfExec, typ string, attrs map[string]any, completedID, now int64, unhandled bool) error {
	failedType := map[string]string{"CompleteWorkflowExecution": "CompleteWorkflowExecutionFailed", "FailWorkflowExecution": "FailWorkflowExecutionFailed", "CancelWorkflowExecution": "CancelWorkflowExecutionFailed"}[typ]
	if unhandled {
		key := string(failedType[0]|0x20) + failedType[1:] + "EventAttributes"
		_, err := x.event(tx, now, failedType, key, map[string]any{"cause": "UNHANDLED_DECISION", "decisionTaskCompletedEventId": completedID})
		return err
	}
	closed := map[string]any{"decisionTaskCompletedEventId": completedID}
	var status, eventType, key string
	switch typ {
	case "CompleteWorkflowExecution":
		status, eventType, key = "COMPLETED", "WorkflowExecutionCompleted", "workflowExecutionCompletedEventAttributes"
		if result, ok := attrs["result"].(string); ok {
			closed["result"] = result
		}
	case "FailWorkflowExecution":
		status, eventType, key = "FAILED", "WorkflowExecutionFailed", "workflowExecutionFailedEventAttributes"
		for _, member := range []string{"reason", "details"} {
			if text, ok := attrs[member].(string); ok {
				closed[member] = text
			}
		}
	default:
		status, eventType, key = "CANCELED", "WorkflowExecutionCanceled", "workflowExecutionCanceledEventAttributes"
		if details, ok := attrs["details"].(string); ok {
			closed["details"] = details
		}
	}
	if _, err := x.event(tx, now, eventType, key, closed); err != nil {
		return err
	}
	return x.closeExec(tx, now, status)
}

// swfScheduleActivity records ActivityTaskScheduled, or the documented
// ScheduleActivityTaskFailed event naming the cause. It reports failure.
func (q *request) swfScheduleActivity(tx *sql.Tx, d *swfDomain, x *swfExec, a map[string]any, completedID, now int64) (bool, error) {
	at := a["activityType"].(map[string]any)
	name, version, id := at["name"].(string), at["version"].(string), a["activityId"].(string)
	fail := func(cause string) (bool, error) {
		_, err := x.event(tx, now, "ScheduleActivityTaskFailed", "scheduleActivityTaskFailedEventAttributes",
			map[string]any{"activityType": at, "activityId": id, "cause": cause, "decisionTaskCompletedEventId": completedID})
		return true, err
	}
	t, err := swfLoadType(tx, x.region, x.domain, "activity", name, version)
	var missing *fault
	if err != nil && (!asFault(err, &missing) || missing.code != "UnknownResourceFault") {
		return false, err
	}
	if err != nil {
		return fail("ACTIVITY_TYPE_DOES_NOT_EXIST")
	}
	if t.effective(d) == "DEPRECATED" {
		return fail("ACTIVITY_TYPE_DEPRECATED")
	}
	tasks, err := x.tasks(tx)
	if err != nil {
		return false, err
	}
	open := 0
	for _, task := range tasks {
		if task.kind == "activity" {
			open++
			if task.activityID == id {
				return fail("ACTIVITY_ID_ALREADY_IN_USE")
			}
		}
	}
	if open >= swfMaxOpenActivities {
		return fail("OPEN_ACTIVITIES_LIMIT_EXCEEDED")
	}
	list := ""
	if l, ok := a["taskList"].(map[string]any); ok {
		list = l["name"].(string)
	} else if def, ok := t.config["defaultTaskList"].(map[string]any); ok {
		list, _ = def["name"].(string)
	}
	if list == "" {
		return fail("DEFAULT_TASK_LIST_UNDEFINED")
	}
	resolve := func(member, def string) string {
		if text, ok := a[member].(string); ok && text != "" {
			return text
		}
		text, _ := t.config[def].(string)
		return text
	}
	toClose, toStart := resolve("scheduleToCloseTimeout", "defaultTaskScheduleToCloseTimeout"), resolve("scheduleToStartTimeout", "defaultTaskScheduleToStartTimeout")
	startToClose, heartbeat := resolve("startToCloseTimeout", "defaultTaskStartToCloseTimeout"), resolve("heartbeatTimeout", "defaultTaskHeartbeatTimeout")
	switch "" {
	case toClose:
		return fail("DEFAULT_SCHEDULE_TO_CLOSE_TIMEOUT_UNDEFINED")
	case toStart:
		return fail("DEFAULT_SCHEDULE_TO_START_TIMEOUT_UNDEFINED")
	case startToClose:
		return fail("DEFAULT_START_TO_CLOSE_TIMEOUT_UNDEFINED")
	}
	priority := resolve("taskPriority", "defaultTaskPriority")
	if err := swfPriority(priority); err != nil {
		return false, err
	}
	attrs := map[string]any{"activityType": at, "activityId": id, "taskList": map[string]any{"name": list}, "decisionTaskCompletedEventId": completedID,
		"scheduleToCloseTimeout": toClose, "scheduleToStartTimeout": toStart, "startToCloseTimeout": startToClose}
	if heartbeat != "" {
		attrs["heartbeatTimeout"] = heartbeat
	}
	if priority != "" {
		attrs["taskPriority"] = priority
	}
	input, _ := a["input"].(string)
	for _, member := range []string{"input", "control"} {
		if text, ok := a[member].(string); ok {
			attrs[member] = text
		}
	}
	scheduledID, err := x.event(tx, now, "ActivityTaskScheduled", "activityTaskScheduledEventAttributes", attrs)
	if err != nil || x.status != "OPEN" {
		return false, err
	}
	x.lastActivity = now
	return false, x.insertTask(tx, &swfTask{kind: "activity", taskList: list, priority: swfSeconds2(priority), activityID: id, activityName: name, activityVersion: version,
		input: input, scheduledEvent: scheduledID, scheduled: now, toStart: toStart, toClose: toClose, startToClose: startToClose, heartbeatTimeout: heartbeat})
}

func asFault(err error, target **fault) bool {
	f, ok := err.(*fault)
	if ok {
		*target = f
	}
	return ok
}

// swfRefuseDecision records the failed event the model names for a decision
// the caller's policy does not allow, with cause OPERATION_NOT_PERMITTED.
func (q *request) swfRefuseDecision(tx *sql.Tx, x *swfExec, typ string, attrs map[string]any, completedID, now int64) error {
	const cause = "OPERATION_NOT_PERMITTED"
	switch typ {
	case "ScheduleActivityTask":
		_, err := x.event(tx, now, "ScheduleActivityTaskFailed", "scheduleActivityTaskFailedEventAttributes",
			map[string]any{"activityType": attrs["activityType"], "activityId": attrs["activityId"], "cause": cause, "decisionTaskCompletedEventId": completedID})
		return err
	case "RecordMarker":
		_, err := x.event(tx, now, "RecordMarkerFailed", "recordMarkerFailedEventAttributes",
			map[string]any{"markerName": attrs["markerName"], "cause": cause, "decisionTaskCompletedEventId": completedID})
		return err
	}
	failed := map[string]string{"CompleteWorkflowExecution": "CompleteWorkflowExecutionFailed", "FailWorkflowExecution": "FailWorkflowExecutionFailed", "CancelWorkflowExecution": "CancelWorkflowExecutionFailed"}[typ]
	_, err := x.event(tx, now, failed, string(failed[0]|0x20)+failed[1:]+"EventAttributes", map[string]any{"cause": cause, "decisionTaskCompletedEventId": completedID})
	return err
}
