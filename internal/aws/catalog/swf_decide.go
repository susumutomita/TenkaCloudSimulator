package catalog

import (
	"database/sql"
	"fmt"
)

// swfDecisionSpec describes one decision type. echo lists the attributes its
// failure event repeats, and external marks the decisions that reach another
// execution, whose failure event also names the initiated event. The failure
// event of every type is its own name followed by Failed.
type swfDecisionSpec struct {
	member           string
	echo             []string
	closes, external bool
}

var swfDecisions = map[string]swfDecisionSpec{
	"ScheduleActivityTask":                   {member: "scheduleActivityTaskDecisionAttributes", echo: []string{"activityType", "activityId"}},
	"RequestCancelActivityTask":              {member: "requestCancelActivityTaskDecisionAttributes", echo: []string{"activityId"}},
	"RecordMarker":                           {member: "recordMarkerDecisionAttributes", echo: []string{"markerName"}},
	"StartTimer":                             {member: "startTimerDecisionAttributes", echo: []string{"timerId"}},
	"CancelTimer":                            {member: "cancelTimerDecisionAttributes", echo: []string{"timerId"}},
	"SignalExternalWorkflowExecution":        {member: "signalExternalWorkflowExecutionDecisionAttributes", echo: []string{"workflowId", "runId", "control"}, external: true},
	"RequestCancelExternalWorkflowExecution": {member: "requestCancelExternalWorkflowExecutionDecisionAttributes", echo: []string{"workflowId", "runId", "control"}, external: true},
	"StartChildWorkflowExecution":            {member: "startChildWorkflowExecutionDecisionAttributes", echo: []string{"workflowType", "workflowId", "control"}, external: true},
	"CompleteWorkflowExecution":              {member: "completeWorkflowExecutionDecisionAttributes", closes: true},
	"FailWorkflowExecution":                  {member: "failWorkflowExecutionDecisionAttributes", closes: true},
	"CancelWorkflowExecution":                {member: "cancelWorkflowExecutionDecisionAttributes", closes: true},
	"ContinueAsNewWorkflowExecution":         {member: "continueAsNewWorkflowExecutionDecisionAttributes", closes: true},
}

const swfLambdaMember = "scheduleLambdaFunctionDecisionAttributes"

type swfDecision struct {
	typ   string
	attrs map[string]any
}

// swfValidateDecisions refuses, before anything is recorded, every decision the
// simulator does not execute and every malformed attribute.
func swfValidateDecisions(input map[string]any) ([]swfDecision, error) {
	for _, member := range []string{"taskList", "taskListScheduleToStartTimeout"} {
		if _, ok := input[member]; ok {
			return nil, swfInvalid("%s (sticky task lists) is not supported by the simulator.", member)
		}
	}
	list, _ := input["decisions"].([]any)
	out := make([]swfDecision, 0, len(list))
	for i, raw := range list {
		d := raw.(map[string]any)
		typ, _ := d["decisionType"].(string)
		spec, ok := swfDecisions[typ]
		if !ok {
			return nil, swfInvalid("decisions[%d]: the %s decision is not supported by the simulator.", i, typ)
		}
		foreign := func(member string) error {
			return swfInvalid("decisions[%d]: %s does not belong to a %s decision.", i, member, typ)
		}
		if _, present := d[swfLambdaMember]; present {
			return nil, foreign(swfLambdaMember)
		}
		for _, other := range swfDecisions {
			if _, present := d[other.member]; present && other.member != spec.member {
				return nil, foreign(other.member)
			}
		}
		attrs, present := d[spec.member].(map[string]any)
		if !present {
			if !spec.closes {
				return nil, swfInvalid("decisions[%d]: %s is required for a %s decision.", i, spec.member, typ)
			}
			attrs = map[string]any{}
		}
		if spec.closes && i != len(list)-1 {
			return nil, swfInvalid("decisions[%d]: a %s decision must be the last decision.", i, typ)
		}
		if err := swfValidateAttributes(fmt.Sprintf("decisions[%d].", i), typ, attrs); err != nil {
			return nil, err
		}
		out = append(out, swfDecision{typ, attrs})
	}
	return out, nil
}

// swfValidateAttributes checks the names, durations and priorities the decision
// gives. A name that only has to match something that exists is not checked: an
// unknown one is reported by the failure event.
func swfValidateAttributes(prefix, typ string, a map[string]any) error {
	var names []string
	switch typ {
	case "ScheduleActivityTask":
		names = []string{"activityId"}
	case "StartTimer":
		names = []string{"timerId"}
	case "StartChildWorkflowExecution":
		names = []string{"workflowId"}
	case "ContinueAsNewWorkflowExecution":
		names = []string{"workflowTypeVersion"}
	default:
		return nil
	}
	for _, member := range names {
		if text, ok := a[member].(string); ok {
			if err := swfName(prefix+member, text); err != nil {
				return err
			}
		}
	}
	for _, object := range []string{"activityType", "workflowType", "taskList"} {
		value, _ := a[object].(map[string]any)
		for _, member := range []string{"name", "version"} {
			if text, ok := value[member].(string); ok {
				if err := swfName(prefix+object+"."+member, text); err != nil {
					return err
				}
			}
		}
	}
	switch typ {
	case "StartTimer":
		return swfDuration(prefix+"startToFireTimeout", a["startToFireTimeout"].(string), false)
	case "StartChildWorkflowExecution", "ContinueAsNewWorkflowExecution":
		return swfValidateStart(prefix, a, true)
	}
	for _, member := range []string{"scheduleToCloseTimeout", "scheduleToStartTimeout", "startToCloseTimeout", "heartbeatTimeout"} {
		if text, ok := a[member].(string); ok && text != "" {
			if err := swfDuration(prefix+member, text, true); err != nil {
				return err
			}
		}
	}
	priority, _ := a["taskPriority"].(string)
	return swfPriority(priority)
}

// swfTurn is the processing of the decisions of one completed decision task.
type swfTurn struct {
	tx             *sql.Tx
	d              *swfDomain
	x              *swfExec
	completed, now int64
	// wake asks for a new decision task once the turn ends.
	wake bool
	// starting counts the child executions the turn has initiated.
	starting int
	// later holds what reaches other executions. It runs after every decision
	// is recorded, so an execution may signal another one and then close.
	later []func() error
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
	completedID, err := x.event(tx, now, "DecisionTaskCompleted", completed)
	if err != nil {
		return err
	}
	if err := swfDeleteTask(tx, t.token); err != nil {
		return err
	}
	unhandled := x.pending
	x.pending = false
	s := &swfTurn{tx: tx, d: d, x: x, completed: completedID, now: now, wake: unhandled}
	for i, decision := range decisions {
		// The event limit can close the execution before the list ends.
		if x.status != "OPEN" {
			break
		}
		if i >= len(allowed) || !allowed[i] {
			err = s.fail(decision, "OPERATION_NOT_PERMITTED", 0)
		} else {
			err = s.apply(decision, unhandled)
		}
		if err != nil {
			return err
		}
	}
	for _, deliver := range s.later {
		// An execution the event limit terminated reaches nothing more.
		if x.closeStatus == "TERMINATED" {
			break
		}
		if err := deliver(); err != nil {
			return err
		}
	}
	if s.wake {
		if err := x.scheduleDecision(tx, now); err != nil {
			return err
		}
	}
	return x.settle(tx, now)
}

// fail records the failure event of a decision and wakes the decider.
func (s *swfTurn) fail(d swfDecision, cause string, initiated int64) error {
	spec := swfDecisions[d.typ]
	attrs := swfCopy(d.attrs, spec.echo...)
	attrs["cause"], attrs["decisionTaskCompletedEventId"] = cause, s.completed
	if spec.external {
		attrs["initiatedEventId"] = initiated
	}
	s.wake = true
	_, err := s.x.event(s.tx, s.now, d.typ+"Failed", attrs)
	return err
}

// record appends an event that names the completed decision task.
func (s *swfTurn) record(typ string, attrs map[string]any) (int64, error) {
	attrs["decisionTaskCompletedEventId"] = s.completed
	return s.x.event(s.tx, s.now, typ, attrs)
}

func (s *swfTurn) apply(d swfDecision, unhandled bool) error {
	switch d.typ {
	case "RecordMarker":
		_, err := s.record("MarkerRecorded", swfCopy(d.attrs, "markerName", "details"))
		return err
	case "ScheduleActivityTask":
		return s.scheduleActivity(d)
	case "RequestCancelActivityTask":
		return s.cancelActivity(d)
	case "StartTimer":
		return s.startTimer(d)
	case "CancelTimer":
		return s.cancelTimer(d)
	case "SignalExternalWorkflowExecution", "RequestCancelExternalWorkflowExecution":
		return s.reach(d)
	case "StartChildWorkflowExecution":
		return s.startChild(d)
	}
	if unhandled {
		return s.fail(d, "UNHANDLED_DECISION", 0)
	}
	attrs := swfCopy(d.attrs, "result", "reason", "details")
	attrs["decisionTaskCompletedEventId"] = s.completed
	switch d.typ {
	case "CompleteWorkflowExecution":
		return s.x.finish(s.tx, s.now, "COMPLETED", attrs)
	case "FailWorkflowExecution":
		return s.x.finish(s.tx, s.now, "FAILED", attrs)
	case "CancelWorkflowExecution":
		return s.x.finish(s.tx, s.now, "CANCELED", attrs)
	}
	return s.continueAsNew(d)
}

// typeOf loads a registered type. cause names the failure when the type is
// unknown or deprecated.
func (s *swfTurn) typeOf(kind, prefix, name, version string) (t *swfType, cause string, err error) {
	t, err = swfLoadType(s.tx, s.x.region, s.x.domain, kind, name, version)
	var missing *fault
	if asFault(err, &missing) && missing.code == "UnknownResourceFault" {
		return nil, prefix + "_TYPE_DOES_NOT_EXIST", nil
	}
	if err != nil {
		return nil, "", err
	}
	if t.effective(s.d) == "DEPRECATED" {
		return nil, prefix + "_TYPE_DEPRECATED", nil
	}
	return t, "", nil
}

func (s *swfTurn) scheduleActivity(d swfDecision) error {
	a := d.attrs
	at := a["activityType"].(map[string]any)
	name, version, id := at["name"].(string), at["version"].(string), a["activityId"].(string)
	t, cause, err := s.typeOf("activity", "ACTIVITY", name, version)
	if err != nil {
		return err
	}
	if cause != "" {
		return s.fail(d, cause, 0)
	}
	tasks, err := s.x.tasks(s.tx)
	if err != nil {
		return err
	}
	open := 0
	for _, task := range tasks {
		if task.kind == "activity" {
			open++
			if task.activityID == id {
				return s.fail(d, "ACTIVITY_ID_ALREADY_IN_USE", 0)
			}
		}
	}
	if open >= swfMaxOpenActivities {
		return s.fail(d, "OPEN_ACTIVITIES_LIMIT_EXCEEDED", 0)
	}
	list := ""
	if l, ok := a["taskList"].(map[string]any); ok {
		list = l["name"].(string)
	} else if def, ok := t.config["defaultTaskList"].(map[string]any); ok {
		list, _ = def["name"].(string)
	}
	if list == "" {
		return s.fail(d, "DEFAULT_TASK_LIST_UNDEFINED", 0)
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
		return s.fail(d, "DEFAULT_SCHEDULE_TO_CLOSE_TIMEOUT_UNDEFINED", 0)
	case toStart:
		return s.fail(d, "DEFAULT_SCHEDULE_TO_START_TIMEOUT_UNDEFINED", 0)
	case startToClose:
		return s.fail(d, "DEFAULT_START_TO_CLOSE_TIMEOUT_UNDEFINED", 0)
	}
	priority := resolve("taskPriority", "defaultTaskPriority")
	attrs := swfCopy(a, "input", "control")
	attrs["activityType"], attrs["activityId"], attrs["taskList"] = at, id, map[string]any{"name": list}
	attrs["scheduleToCloseTimeout"], attrs["scheduleToStartTimeout"], attrs["startToCloseTimeout"] = toClose, toStart, startToClose
	if heartbeat != "" {
		attrs["heartbeatTimeout"] = heartbeat
	}
	if priority != "" {
		attrs["taskPriority"] = priority
	}
	scheduledID, err := s.record("ActivityTaskScheduled", attrs)
	if err != nil || scheduledID == 0 {
		return err
	}
	s.x.lastActivity = s.now
	input, _ := a["input"].(string)
	return s.x.insertTask(s.tx, &swfTask{kind: "activity", taskList: list, priority: swfSeconds2(priority), activityID: id, activityName: name, activityVersion: version,
		input: input, scheduledEvent: scheduledID, scheduled: s.now, toStart: toStart, toClose: toClose, startToClose: startToClose, heartbeatTimeout: heartbeat})
}

// cancelActivity asks to cancel an open activity task. A task no worker holds
// is canceled here; a worker that holds one learns of it from its heartbeat.
func (s *swfTurn) cancelActivity(d swfDecision) error {
	tasks, err := s.x.tasks(s.tx)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.kind != "activity" || task.activityID != d.attrs["activityId"] {
			continue
		}
		requested, err := s.record("ActivityTaskCancelRequested", swfCopy(d.attrs, "activityId"))
		if err != nil || requested == 0 {
			return err
		}
		if task.startedEvent != 0 {
			_, err = s.tx.Exec(`INSERT INTO swf_activity_cancels(token,requested_event) VALUES(?,?) ON CONFLICT(token) DO UPDATE SET requested_event=excluded.requested_event`, task.token, requested)
			return err
		}
		if err := swfDeleteTask(s.tx, task.token); err != nil {
			return err
		}
		s.wake = true
		_, err = s.x.event(s.tx, s.now, "ActivityTaskCanceled", map[string]any{"scheduledEventId": task.scheduledEvent, "startedEventId": int64(0), "latestCancelRequestedEventId": requested})
		return err
	}
	return s.fail(d, "ACTIVITY_ID_UNKNOWN", 0)
}

func (s *swfTurn) startTimer(d swfDecision) error {
	timers, err := s.x.timers(s.tx)
	if err != nil {
		return err
	}
	for _, t := range timers {
		if t.id == d.attrs["timerId"] {
			return s.fail(d, "TIMER_ID_ALREADY_IN_USE", 0)
		}
	}
	if len(timers) >= swfMaxOpenTimers {
		return s.fail(d, "OPEN_TIMERS_LIMIT_EXCEEDED", 0)
	}
	started, err := s.record("TimerStarted", swfCopy(d.attrs, "timerId", "control", "startToFireTimeout"))
	if err != nil || started == 0 {
		return err
	}
	_, err = s.tx.Exec(`INSERT INTO swf_timers(region,domain,run_id,timer_id,started_event,fire_ms) VALUES(?,?,?,?,?,?)`,
		s.x.region, s.x.domain, s.x.runID, d.attrs["timerId"], started, s.now+swfSeconds(d.attrs["startToFireTimeout"].(string))*1000)
	return err
}

func (s *swfTurn) cancelTimer(d swfDecision) error {
	timers, err := s.x.timers(s.tx)
	if err != nil {
		return err
	}
	for _, t := range timers {
		if t.id == d.attrs["timerId"] {
			if err := s.x.deleteTimer(s.tx, t.id); err != nil {
				return err
			}
			_, err := s.record("TimerCanceled", map[string]any{"timerId": t.id, "startedEventId": t.started})
			return err
		}
	}
	return s.fail(d, "TIMER_ID_UNKNOWN", 0)
}

// reach signals another execution of the domain, or asks to cancel it.
func (s *swfTurn) reach(d swfDecision) error {
	initiated, err := s.record(d.typ+"Initiated", swfCopy(d.attrs, "workflowId", "runId", "signalName", "input", "control"))
	if err != nil || initiated == 0 {
		return err
	}
	s.later = append(s.later, func() error {
		target, err := s.x.runs.open(s.tx, d.attrs["workflowId"].(string))
		if err != nil {
			return err
		}
		taken := false
		if run, _ := d.attrs["runId"].(string); target != nil && (run == "" || run == target.runID) {
			attrs := swfCopy(d.attrs, "signalName", "input")
			attrs["externalWorkflowExecution"], attrs["externalInitiatedEventId"] = swfWorkflowExecution(s.x), initiated
			if d.typ == "SignalExternalWorkflowExecution" {
				taken, err = target.signal(s.tx, s.now, attrs)
			} else {
				taken, err = target.requestCancel(s.tx, s.now, attrs)
			}
			if err != nil {
				return err
			}
		}
		if !taken {
			return s.fail(d, "UNKNOWN_EXTERNAL_WORKFLOW_EXECUTION", initiated)
		}
		s.wake = true
		done := map[string]string{"SignalExternalWorkflowExecution": "ExternalWorkflowExecutionSignaled", "RequestCancelExternalWorkflowExecution": "ExternalWorkflowExecutionCancelRequested"}[d.typ]
		_, err = s.x.event(s.tx, s.now, done, map[string]any{"workflowExecution": swfWorkflowExecution(target), "initiatedEventId": initiated})
		return err
	})
	return nil
}

func (s *swfTurn) startChild(d swfDecision) error {
	wt := d.attrs["workflowType"].(map[string]any)
	t, cause, err := s.typeOf("workflow", "WORKFLOW", wt["name"].(string), wt["version"].(string))
	if err != nil {
		return err
	}
	var cfg map[string]string
	if cause == "" {
		cfg, cause = swfStartConfig(t, d.attrs)
	}
	if cause == "" {
		open, err := s.x.children(s.tx)
		if err != nil {
			return err
		}
		full, err := s.x.runs.full(s.tx, s.starting+1)
		if err != nil {
			return err
		}
		switch {
		case len(open)+s.starting >= swfMaxOpenChildren:
			cause = "OPEN_CHILDREN_LIMIT_EXCEEDED"
		case full:
			cause = "OPEN_WORKFLOWS_LIMIT_EXCEEDED"
		}
	}
	if cause != "" {
		return s.fail(d, cause, 0)
	}
	attrs := swfConfigOut(cfg)
	for _, from := range []map[string]any{swfOrigin(d.attrs), swfCopy(d.attrs, "workflowId", "workflowType", "control")} {
		for member, value := range from {
			attrs[member] = value
		}
	}
	initiated, err := s.record("StartChildWorkflowExecutionInitiated", attrs)
	if err != nil || initiated == 0 {
		return err
	}
	s.starting++
	s.later = append(s.later, func() error {
		workflowID := d.attrs["workflowId"].(string)
		running, err := s.x.runs.open(s.tx, workflowID)
		if err != nil {
			return err
		}
		if running != nil {
			return s.fail(d, "WORKFLOW_ALREADY_RUNNING", initiated)
		}
		runID, err := swfRandom(32)
		if err != nil {
			return err
		}
		link := &swfLink{workflowID: s.x.workflowID, runID: s.x.runID, initiated: initiated}
		child, err := s.x.runs.start(s.tx, s.now, runID, workflowID, t, cfg, d.attrs,
			map[string]any{"parentWorkflowExecution": link.execution(), "parentInitiatedEventId": initiated})
		if err != nil {
			return err
		}
		// The link comes first: recording the started event can terminate the
		// parent at the event limit, and its child policy must find the child.
		if err := child.setParent(s.tx, link); err != nil {
			return err
		}
		s.wake = true
		link.started, err = s.x.event(s.tx, s.now, "ChildWorkflowExecutionStarted",
			map[string]any{"workflowExecution": swfWorkflowExecution(child), "workflowType": child.workflowType(), "initiatedEventId": initiated})
		if err != nil || child.gone {
			return err
		}
		return child.setParent(s.tx, link)
	})
	return nil
}

// continueAsNew closes the execution and opens a new run of the same workflow
// ID. What the decision leaves out comes from the workflow type, not from the
// closed run. The new run of a child keeps its parent.
func (s *swfTurn) continueAsNew(d swfDecision) error {
	version, _ := d.attrs["workflowTypeVersion"].(string)
	if version == "" {
		version = s.x.typeVersion
	}
	t, cause, err := s.typeOf("workflow", "WORKFLOW", s.x.typeName, version)
	if err != nil {
		return err
	}
	var cfg map[string]string
	if cause == "" {
		cfg, cause = swfStartConfig(t, d.attrs)
	}
	// A retained run and its continuation both count in the domain.
	if cause == "" && s.x.retentionMs > 0 {
		full, err := s.x.runs.full(s.tx, s.starting+1)
		if err != nil {
			return err
		}
		if full {
			cause = "CONTINUE_AS_NEW_WORKFLOW_EXECUTION_RATE_EXCEEDED"
		}
	}
	if cause != "" {
		return s.fail(d, cause, 0)
	}
	parent, err := s.x.parent(s.tx)
	if err != nil {
		return err
	}
	runID, err := swfRandom(32)
	if err != nil {
		return err
	}
	attrs := swfConfigOut(cfg)
	for member, value := range swfOrigin(d.attrs) {
		attrs[member] = value
	}
	attrs["decisionTaskCompletedEventId"], attrs["newExecutionRunId"] = s.completed, runID
	attrs["workflowType"] = map[string]any{"name": t.name, "version": t.version}
	if err := s.x.finish(s.tx, s.now, "CONTINUED_AS_NEW", attrs); err != nil {
		return err
	}
	extra := map[string]any{"continuedExecutionRunId": s.x.runID}
	if parent != nil {
		extra["parentWorkflowExecution"], extra["parentInitiatedEventId"] = parent.execution(), parent.initiated
	}
	next, err := s.x.runs.start(s.tx, s.now, runID, s.x.workflowID, t, cfg, d.attrs, extra)
	if err != nil || parent == nil {
		return err
	}
	return next.setParent(s.tx, parent)
}

func asFault(err error, target **fault) bool {
	f, ok := err.(*fault)
	if ok {
		*target = f
	}
	return ok
}
