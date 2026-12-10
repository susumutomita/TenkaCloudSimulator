package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

func swfEventKey(id int64) string { return fmt.Sprintf("%012d", id) }

func swfWorkflowExecution(x *swfExec) map[string]any {
	return map[string]any{"workflowId": x.workflowID, "runId": x.runID}
}

func swfExecutionInfo(x *swfExec) map[string]any {
	info := map[string]any{
		"execution":       swfWorkflowExecution(x),
		"workflowType":    map[string]any{"name": x.typeName, "version": x.typeVersion},
		"startTimestamp":  swfTime(x.start),
		"executionStatus": x.status,
		"cancelRequested": x.cancelRequested,
	}
	if x.status == "CLOSED" {
		info["closeTimestamp"] = swfTime(x.closed)
		info["closeStatus"] = x.closeStatus
	}
	if len(x.tags) > 0 {
		info["tagList"] = stringsToAny(x.tags)
	}
	return info
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func swfConfigOut(x *swfExec) map[string]any {
	out := map[string]any{
		"taskStartToCloseTimeout": x.cfg["taskTimeout"], "executionStartToCloseTimeout": x.cfg["executionTimeout"],
		"taskList": map[string]any{"name": x.cfg["taskList"]}, "childPolicy": x.cfg["childPolicy"],
	}
	if x.cfg["taskPriority"] != "" {
		out["taskPriority"] = x.cfg["taskPriority"]
	}
	if x.cfg["lambdaRole"] != "" {
		out["lambdaRole"] = x.cfg["lambdaRole"]
	}
	return out
}

func (q *request) swfExecutions() (map[string]any, error) {
	switch q.op.Name {
	case "RespondDecisionTaskCompleted", "RespondActivityTaskCompleted", "RespondActivityTaskFailed", "RespondActivityTaskCanceled", "RecordActivityTaskHeartbeat":
		return q.swfRespond()
	}
	region := q.region
	domain, _ := q.input["domain"].(string)
	var page swfPage
	var scope string
	var filter swfFilter
	switch q.op.Name {
	case "ListOpenWorkflowExecutions", "ListClosedWorkflowExecutions", "CountOpenWorkflowExecutions", "CountClosedWorkflowExecutions":
		var err error
		if filter, err = swfFilters(q.op.Name, q.input); err != nil {
			return nil, err
		}
		scope = domain + "\x00" + filter.scope
		if strings.HasPrefix(q.op.Name, "List") {
			if page, err = q.swfPage(scope); err != nil {
				return nil, err
			}
		}
	case "GetWorkflowExecutionHistory":
		execution := q.input["execution"].(map[string]any)
		scope = domain + "\x00" + fmt.Sprint(execution["workflowId"], execution["runId"])
		var err error
		if page, err = q.swfPage(scope); err != nil {
			return nil, err
		}
	case "PollForDecisionTask":
		list := q.input["taskList"].(map[string]any)["name"].(string)
		scope = domain + "\x00" + list
		var err error
		if page, err = q.swfPage(scope); err != nil {
			return nil, err
		}
	}
	return q.swfRun(q.swfDomainARN(domain), domain, func(tx *sql.Tx) (map[string]any, error) {
		d, err := swfLoadDomain(tx, region, domain)
		if err != nil {
			return nil, err
		}
		now := q.swfNow()
		switch q.op.Name {
		case "StartWorkflowExecution":
			return q.swfStart(tx, d, now)
		case "DescribeWorkflowExecution", "GetWorkflowExecutionHistory":
			execution := q.input["execution"].(map[string]any)
			x, err := swfLoadExec(tx, region, domain, execution["runId"].(string))
			if err != nil {
				return nil, err
			}
			if x.workflowID != execution["workflowId"] {
				return nil, swfNotFound("Unknown execution: workflowId=%v, runId=%v", execution["workflowId"], execution["runId"])
			}
			if q.op.Name == "GetWorkflowExecutionHistory" {
				events, err := x.events(tx, page.reverse)
				if err != nil {
					return nil, err
				}
				return q.swfHistory(events, page, scope, "", page.reverse), nil
			}
			return swfDescribe(tx, x)
		case "ListOpenWorkflowExecutions", "ListClosedWorkflowExecutions", "CountOpenWorkflowExecutions", "CountClosedWorkflowExecutions":
			return q.swfVisibility(tx, d, filter, page, scope)
		case "SignalWorkflowExecution", "RequestCancelWorkflowExecution", "TerminateWorkflowExecution":
			return q.swfControl(tx, now)
		case "CountPendingDecisionTasks", "CountPendingActivityTasks":
			kind := "decision"
			if q.op.Name == "CountPendingActivityTasks" {
				kind = "activity"
			}
			var count int64
			err := tx.QueryRow(`SELECT COUNT(*) FROM swf_tasks WHERE region=? AND domain=? AND kind=? AND task_list=? AND started_event=0`,
				region, domain, kind, q.input["taskList"].(map[string]any)["name"]).Scan(&count)
			return map[string]any{"count": count, "truncated": false}, err
		case "PollForDecisionTask":
			return q.swfPollDecision(tx, page, scope, now)
		}
		return q.swfPollActivity(tx, now)
	})
}

// swfHistory cuts one page of events. keyPrefix lets a decision task page bind
// its token to the task.
func (q *request) swfHistory(events []swfEvent, page swfPage, scope, prefix string, reverse bool) map[string]any {
	if page.after != "" {
		after := strings.TrimPrefix(page.after, prefix)
		page.after = after
	}
	window, next := swfWindow(events, func(e swfEvent) string { return swfEventKey(e.id) }, page, reverse)
	list := make([]any, 0, len(window))
	for _, e := range window {
		list = append(list, e.wire())
	}
	out := map[string]any{"events": list}
	if next != "" {
		out["nextPageToken"] = q.swfToken(scope, prefix+next)
	}
	return out
}

func swfDescribe(tx *sql.Tx, x *swfExec) (map[string]any, error) {
	tasks, err := x.tasks(tx)
	if err != nil {
		return nil, err
	}
	counts := map[string]any{"openActivityTasks": int64(0), "openDecisionTasks": int64(0), "openTimers": int64(0), "openChildWorkflowExecutions": int64(0)}
	for _, t := range tasks {
		if t.kind == "decision" {
			counts["openDecisionTasks"] = int64(1)
		} else {
			counts["openActivityTasks"] = counts["openActivityTasks"].(int64) + 1
		}
	}
	out := map[string]any{"executionInfo": swfExecutionInfo(x), "executionConfiguration": swfConfigOut(x), "openCounts": counts}
	if x.lastActivity != 0 {
		out["latestActivityTaskTimestamp"] = swfTime(x.lastActivity)
	}
	if x.context != "" {
		out["latestExecutionContext"] = x.context
	}
	return out, nil
}

func (q *request) swfStart(tx *sql.Tx, d *swfDomain, now int64) (map[string]any, error) {
	region, domain := q.region, d.name
	workflowID := q.input["workflowId"].(string)
	wt := q.input["workflowType"].(map[string]any)
	name, version := wt["name"].(string), wt["version"].(string)
	t, err := swfLoadType(tx, region, domain, "workflow", name, version)
	if err != nil {
		return nil, err
	}
	if t.effective(d) == "DEPRECATED" {
		return nil, swfFault("TypeDeprecatedFault", "conflict", fmt.Sprintf("Workflow type is deprecated: name=%s, version=%s", name, version))
	}
	cfg := map[string]string{}
	pick := func(key, input, def string, none bool, required string) error {
		value := ""
		if text, ok := q.input[input].(string); ok {
			value = text
		}
		if value == "" {
			value, _ = t.config[def].(string)
		}
		if value == "" {
			if required != "" {
				return swfFault("DefaultUndefinedFault", "validation", required)
			}
			return nil
		}
		if strings.HasSuffix(input, "Timeout") {
			if err := swfDuration(input, value, none); err != nil {
				return err
			}
		}
		cfg[key] = value
		return nil
	}
	if list, ok := q.input["taskList"].(map[string]any); ok {
		cfg["taskList"], _ = list["name"].(string)
	} else if def, ok := t.config["defaultTaskList"].(map[string]any); ok {
		cfg["taskList"], _ = def["name"].(string)
	}
	if cfg["taskList"] == "" {
		return nil, swfFault("DefaultUndefinedFault", "validation", "A task list must be given or defaulted by the workflow type.")
	}
	if err := pick("executionTimeout", "executionStartToCloseTimeout", "defaultExecutionStartToCloseTimeout", false, "An executionStartToCloseTimeout must be given or defaulted by the workflow type."); err != nil {
		return nil, err
	}
	if err := pick("taskTimeout", "taskStartToCloseTimeout", "defaultTaskStartToCloseTimeout", true, "A taskStartToCloseTimeout must be given or defaulted by the workflow type."); err != nil {
		return nil, err
	}
	if err := pick("childPolicy", "childPolicy", "defaultChildPolicy", true, "A childPolicy must be given or defaulted by the workflow type."); err != nil {
		return nil, err
	}
	if err := pick("taskPriority", "taskPriority", "defaultTaskPriority", true, ""); err != nil {
		return nil, err
	}
	if err := swfPriority(cfg["taskPriority"]); err != nil {
		return nil, err
	}
	if err := pick("lambdaRole", "lambdaRole", "defaultLambdaRole", true, ""); err != nil {
		return nil, err
	}
	var open, total int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM swf_executions WHERE region=? AND domain=? AND workflow_id=? AND status='OPEN'`, region, domain, workflowID).Scan(&open); err != nil {
		return nil, err
	}
	if open > 0 {
		return nil, swfFault("WorkflowExecutionAlreadyStartedFault", "conflict", "An open execution already exists with workflowId "+workflowID)
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM swf_executions WHERE region=? AND domain=?`, region, domain).Scan(&total); err != nil {
		return nil, err
	}
	if total >= swfMaxExecutions {
		return nil, swfFault("LimitExceededFault", "limit", "The simulator keeps at most 5000 executions per domain.")
	}
	runID, err := swfRandom(32)
	if err != nil {
		return nil, err
	}
	var tags []string
	if list, ok := q.input["tagList"].([]any); ok {
		for _, tag := range list {
			tags = append(tags, tag.(string))
		}
	}
	x := &swfExec{region: region, domain: domain, runID: runID, workflowID: workflowID, typeName: name, typeVersion: version, status: "OPEN",
		start: now, tags: tags, cfg: cfg, nextEvent: 1, retentionMs: d.retentionMs()}
	rawTags, _ := json.Marshal(tags)
	rawCfg, _ := json.Marshal(cfg)
	if _, err := tx.Exec(`INSERT INTO swf_executions(region,domain,run_id,workflow_id,type_name,type_version,status,close_status,start_ms,close_ms,tags,config,
		cancel_requested,last_activity_ms,context,next_event,pending,deadline_ms) VALUES(?,?,?,?,?,?,'OPEN','',?,0,?,?,0,0,'',1,0,?)`,
		region, domain, runID, workflowID, name, version, now, string(rawTags), string(rawCfg), x.execDeadline()); err != nil {
		return nil, err
	}
	started := map[string]any{"childPolicy": cfg["childPolicy"], "taskList": map[string]any{"name": cfg["taskList"]},
		"workflowType": map[string]any{"name": name, "version": version}, "executionStartToCloseTimeout": cfg["executionTimeout"],
		"taskStartToCloseTimeout": cfg["taskTimeout"]}
	if input, ok := q.input["input"].(string); ok {
		started["input"] = input
	}
	if len(tags) > 0 {
		started["tagList"] = stringsToAny(tags)
	}
	if cfg["taskPriority"] != "" {
		started["taskPriority"] = cfg["taskPriority"]
	}
	if cfg["lambdaRole"] != "" {
		started["lambdaRole"] = cfg["lambdaRole"]
	}
	if _, err := x.event(tx, now, "WorkflowExecutionStarted", "workflowExecutionStartedEventAttributes", started); err != nil {
		return nil, err
	}
	if err := x.scheduleDecision(tx, now); err != nil {
		return nil, err
	}
	if err := x.settle(tx, now); err != nil {
		return nil, err
	}
	return map[string]any{"runId": runID}, nil
}

// swfControl serves Signal, RequestCancel and Terminate on one open execution.
func (q *request) swfControl(tx *sql.Tx, now int64) (map[string]any, error) {
	workflowID := q.input["workflowId"].(string)
	x, err := swfOpenExec(tx, q.region, q.input["domain"].(string), workflowID)
	if err != nil {
		return nil, err
	}
	if run, ok := q.input["runId"].(string); ok && run != "" && run != x.runID {
		return nil, swfNotFound("Unknown execution: workflowId=%s, runId=%s", workflowID, run)
	}
	switch q.op.Name {
	case "SignalWorkflowExecution":
		attrs := map[string]any{"signalName": q.input["signalName"]}
		if input, ok := q.input["input"].(string); ok {
			attrs["input"] = input
		}
		if _, err := x.event(tx, now, "WorkflowExecutionSignaled", "workflowExecutionSignaledEventAttributes", attrs); err != nil {
			return nil, err
		}
		err = x.scheduleDecision(tx, now)
	case "RequestCancelWorkflowExecution":
		if !x.cancelRequested {
			x.cancelRequested = true
			if _, err := x.event(tx, now, "WorkflowExecutionCancelRequested", "workflowExecutionCancelRequestedEventAttributes", map[string]any{}); err != nil {
				return nil, err
			}
			err = x.scheduleDecision(tx, now)
		}
	default:
		policy, _ := q.input["childPolicy"].(string)
		if policy == "" {
			policy = x.cfg["childPolicy"]
		}
		attrs := map[string]any{"childPolicy": policy}
		for _, member := range []string{"reason", "details"} {
			if text, ok := q.input[member].(string); ok {
				attrs[member] = text
			}
		}
		if _, err := x.event(tx, now, "WorkflowExecutionTerminated", "workflowExecutionTerminatedEventAttributes", attrs); err != nil {
			return nil, err
		}
		err = x.closeExec(tx, now, "TERMINATED")
	}
	if err != nil {
		return nil, err
	}
	return nil, x.settle(tx, now)
}

// swfFilter is the validated visibility filter of a list or count request.
type swfFilter struct {
	open                     bool
	scope                    string
	byStart                  bool
	oldest, latest           int64
	hasLatest                bool
	workflowID, typeName     string
	typeVersion, tag, status string
}

func swfFilters(op string, input map[string]any) (swfFilter, error) {
	f := swfFilter{open: strings.Contains(op, "Open"), byStart: true}
	exclusive := 0
	if m, ok := input["executionFilter"].(map[string]any); ok {
		exclusive++
		f.workflowID = m["workflowId"].(string)
	}
	if m, ok := input["typeFilter"].(map[string]any); ok {
		exclusive++
		f.typeName = m["name"].(string)
		f.typeVersion, _ = m["version"].(string)
	}
	if m, ok := input["tagFilter"].(map[string]any); ok {
		exclusive++
		f.tag = m["tag"].(string)
	}
	if m, ok := input["closeStatusFilter"].(map[string]any); ok {
		exclusive++
		f.status = m["status"].(string)
	}
	if exclusive > 1 {
		return f, swfInvalid("executionFilter, typeFilter, tagFilter and closeStatusFilter are mutually exclusive.")
	}
	start, hasStart := input["startTimeFilter"].(map[string]any)
	closeFilter, hasClose := input["closeTimeFilter"].(map[string]any)
	if hasStart && hasClose {
		return f, swfInvalid("startTimeFilter and closeTimeFilter are mutually exclusive.")
	}
	if !f.open && !hasStart && !hasClose {
		return f, swfInvalid("Either startTimeFilter or closeTimeFilter must be specified.")
	}
	window := start
	if hasClose {
		window, f.byStart = closeFilter, false
	}
	f.oldest = timeMillis(window["oldestDate"])
	if _, ok := window["latestDate"]; ok {
		f.latest, f.hasLatest = timeMillis(window["latestDate"]), true
	}
	f.scope = fmt.Sprintf("%v", f)
	return f, nil
}

func (q *request) swfVisibility(tx *sql.Tx, d *swfDomain, f swfFilter, page swfPage, scope string) (map[string]any, error) {
	status := "CLOSED"
	if f.open {
		status = "OPEN"
	}
	rows, err := tx.Query(`SELECT `+swfExecColumns+` FROM swf_executions WHERE region=? AND domain=? AND status=?`, q.region, d.name, status)
	if err != nil {
		return nil, err
	}
	var matched []*swfExec
	for rows.Next() {
		x, err := swfScanExec(rows, q.region, d.name)
		if err != nil {
			rows.Close()
			return nil, err
		}
		at := x.start
		if !f.byStart {
			at = x.closed
		}
		if at < f.oldest || f.hasLatest && at > f.latest {
			continue
		}
		if f.workflowID != "" && x.workflowID != f.workflowID || f.typeName != "" && (x.typeName != f.typeName || f.typeVersion != "" && x.typeVersion != f.typeVersion) ||
			f.status != "" && x.closeStatus != f.status {
			continue
		}
		if f.tag != "" {
			found := false
			for _, tag := range x.tags {
				found = found || tag == f.tag
			}
			if !found {
				continue
			}
		}
		matched = append(matched, x)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if strings.HasPrefix(q.op.Name, "Count") {
		return map[string]any{"count": int64(len(matched)), "truncated": false}, nil
	}
	sortAt := func(x *swfExec) string {
		at := x.start
		if !f.byStart {
			at = x.closed
		}
		return fmt.Sprintf("%020d|%s", at, x.runID)
	}
	// Default order is newest first; reverseOrder gives oldest first.
	sort.Slice(matched, func(i, j int) bool {
		if page.reverse {
			return sortAt(matched[i]) < sortAt(matched[j])
		}
		return sortAt(matched[i]) > sortAt(matched[j])
	})
	window, next := swfWindow(matched, sortAt, page, !page.reverse)
	infos := make([]any, 0, len(window))
	for _, x := range window {
		infos = append(infos, swfExecutionInfo(x))
	}
	out := map[string]any{"executionInfos": infos}
	if next != "" {
		out["nextPageToken"] = q.swfToken(scope, next)
	}
	return out, nil
}

func timeMillis(value any) int64 {
	if t, ok := value.(time.Time); ok {
		return t.UnixMilli()
	}
	return 0
}
