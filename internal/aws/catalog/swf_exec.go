package catalog

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

func swfEventKey(id int64) string { return fmt.Sprintf("%012d", id) }

func swfWorkflowExecution(x *swfExec) map[string]any {
	return map[string]any{"workflowId": x.workflowID, "runId": x.runID}
}

func swfExecutionInfo(tx *sql.Tx, x *swfExec) (map[string]any, error) {
	info := map[string]any{
		"execution":       swfWorkflowExecution(x),
		"workflowType":    x.workflowType(),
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
	parent, err := x.parent(tx)
	if parent != nil {
		info["parent"] = parent.execution()
	}
	return info, err
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func swfConfigOut(cfg map[string]string) map[string]any {
	out := map[string]any{
		"taskStartToCloseTimeout": cfg["taskTimeout"], "executionStartToCloseTimeout": cfg["executionTimeout"],
		"taskList": map[string]any{"name": cfg["taskList"]}, "childPolicy": cfg["childPolicy"],
	}
	for _, member := range []string{"taskPriority", "lambdaRole"} {
		if cfg[member] != "" {
			out[member] = cfg[member]
		}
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
	timers, err := x.timers(tx)
	if err != nil {
		return nil, err
	}
	children, err := x.children(tx)
	if err != nil {
		return nil, err
	}
	info, err := swfExecutionInfo(tx, x)
	if err != nil {
		return nil, err
	}
	counts := map[string]any{"openActivityTasks": int64(0), "openDecisionTasks": int64(0), "openTimers": int64(len(timers)), "openChildWorkflowExecutions": int64(len(children))}
	for _, t := range tasks {
		if t.kind == "decision" {
			counts["openDecisionTasks"] = int64(1)
		} else {
			counts["openActivityTasks"] = counts["openActivityTasks"].(int64) + 1
		}
	}
	out := map[string]any{"executionInfo": info, "executionConfiguration": swfConfigOut(x.cfg), "openCounts": counts}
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
	if err := swfValidateStart("", q.input, false); err != nil {
		return nil, err
	}
	cfg, missing := swfStartConfig(t, q.input)
	if missing != "" {
		return nil, swfFault("DefaultUndefinedFault", "validation", swfUndefined[missing])
	}
	runs := swfNewRuns(region, d)
	open, err := runs.open(tx, workflowID)
	if err != nil {
		return nil, err
	}
	if open != nil {
		return nil, swfFault("WorkflowExecutionAlreadyStartedFault", "conflict", "An open execution already exists with workflowId "+workflowID)
	}
	full, err := runs.full(tx, 1)
	if err != nil {
		return nil, err
	}
	if full {
		return nil, swfFault("LimitExceededFault", "limit", "The simulator keeps at most 5000 executions per domain.")
	}
	runID, err := swfRandom(32)
	if err != nil {
		return nil, err
	}
	if _, err := runs.start(tx, now, runID, workflowID, t, cfg, q.input, nil); err != nil {
		return nil, err
	}
	return map[string]any{"runId": runID}, runs.settle(tx, now)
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
		_, err = x.signal(tx, now, swfCopy(q.input, "signalName", "input"))
	case "RequestCancelWorkflowExecution":
		_, err = x.requestCancel(tx, now, map[string]any{})
	default:
		attrs := swfCopy(q.input, "reason", "details", "childPolicy")
		if policy, _ := attrs["childPolicy"].(string); policy == "" {
			attrs["childPolicy"] = x.cfg["childPolicy"]
		}
		err = x.finish(tx, now, "TERMINATED", attrs)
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
		info, err := swfExecutionInfo(tx, x)
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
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
