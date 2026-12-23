package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// swfTurnOn answers the next decision task of a task list with the decisions.
func (h *harness) swfTurnOn(list string, decisions ...any) {
	h.t.Helper()
	token := str(h.swfDecision(list).body["taskToken"])
	if token == "" {
		h.t.Fatalf("no decision task on %s", list)
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": append([]any{}, decisions...)})
}

func swfDo(typ string, attrs m) m {
	return m{"decisionType": typ, strings.ToLower(typ[:1]) + typ[1:] + "DecisionAttributes": attrs}
}

// swfTail returns "Type key=value ..." for the last n events, with the
// attributes a test names, so that one comparison covers order and content.
func (h *harness) swfTail(id, run string, n int, keys ...string) []string {
	h.t.Helper()
	events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": id, "runId": run}}).body["events"].([]any)
	if n > len(events) || n == 0 {
		n = len(events)
	}
	var out []string
	for _, raw := range events[len(events)-n:] {
		e := raw.(m)
		typ := str(e["eventType"])
		attrs := e[strings.ToLower(typ[:1])+typ[1:]+"EventAttributes"].(m)
		line := typ
		for _, key := range keys {
			if value, ok := attrs[key]; ok {
				text, _ := json.Marshal(value)
				line += " " + key + "=" + strings.ReplaceAll(string(text), `"`, "")
			}
		}
		out = append(out, line)
	}
	return out
}

func swfSame(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func (h *harness) swfInfo(id, run string) (info, counts m) {
	h.t.Helper()
	b := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": id, "runId": run}}).body
	return b["executionInfo"].(m), b["openCounts"].(m)
}

// swfKinds registers a workflow type of its own name and task list for each
// name, so that a test can answer each execution separately.
func swfKinds(h *harness, policy string, names ...string) {
	for _, name := range names {
		h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": name, "version": "1", "defaultTaskList": m{"name": name}, "defaultExecutionStartToCloseTimeout": "1000",
			"defaultTaskStartToCloseTimeout": "NONE", "defaultChildPolicy": policy})
	}
}

func (h *harness) swfStartKind(kind string) string {
	h.t.Helper()
	return str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": kind, "workflowType": m{"name": kind, "version": "1"}}).body["runId"])
}

func swfChild(kind string, extra m) m {
	attrs := m{"workflowId": kind, "workflowType": m{"name": kind, "version": "1"}}
	for k, v := range extra {
		attrs[k] = v
	}
	return swfDo("StartChildWorkflowExecution", attrs)
}

func TestSWFTimerFiresAtItsDeadlineAndWakesTheDecider(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p")
	run := h.swfStartKind("p")
	h.swfTurnOn("p", swfDo("StartTimer", m{"timerId": "late", "startToFireTimeout": "60", "control": "c"}), swfDo("StartTimer", m{"timerId": "soon", "startToFireTimeout": "10"}))
	swfSame(t, h.swfTail("p", run, 2, "timerId", "startToFireTimeout", "control", "decisionTaskCompletedEventId"),
		"TimerStarted timerId=late startToFireTimeout=60 control=c decisionTaskCompletedEventId=4", "TimerStarted timerId=soon startToFireTimeout=10 decisionTaskCompletedEventId=4")
	if _, counts := h.swfInfo("p", run); fmt.Sprint(counts["openTimers"]) != "2" {
		t.Fatalf("open counts %v", counts)
	}
	started := h.now
	h.now = started.Add(9 * time.Second)
	if h.swfDecision("p").body["taskToken"] != "" {
		t.Fatal("a timer that has not fired woke the decider")
	}
	// Both timers fired before anyone looked: each is recorded at its own time.
	h.now = started.Add(90 * time.Second)
	swfSame(t, h.swfTail("p", run, 3, "timerId", "startedEventId"), "TimerFired timerId=soon startedEventId=6", "DecisionTaskScheduled", "TimerFired timerId=late startedEventId=5")
	events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "p", "runId": run}}).body["events"].([]any)
	for i, after := range map[int]time.Duration{6: 10 * time.Second, 7: 10 * time.Second, 8: 60 * time.Second} {
		at, _ := events[i].(m)["eventTimestamp"].(json.Number).Float64()
		if want := float64(started.Add(after).UnixMilli()) / 1000; at != want {
			t.Fatalf("event %v is at %v, want %v", events[i], at, want)
		}
	}
	if _, counts := h.swfInfo("p", run); fmt.Sprint(counts["openTimers"]) != "0" {
		t.Fatalf("open counts %v", counts)
	}
	// A fired timer frees its ID, and a timer of 0 seconds fires at once.
	h.swfTurnOn("p", swfDo("StartTimer", m{"timerId": "soon", "startToFireTimeout": "0"}))
	swfSame(t, h.swfTail("p", run, 3, "timerId"), "TimerStarted timerId=soon", "TimerFired timerId=soon", "DecisionTaskScheduled")
}

func TestSWFTimerFiringDuringADecisionTaskIsHeld(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p")
	run := h.swfStartKind("p")
	h.swfTurnOn("p", swfDo("StartTimer", m{"timerId": "t", "startToFireTimeout": "10"}))
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "p", "signalName": "s"})
	token := h.swfDecision("p").body["taskToken"]
	h.now = h.now.Add(11 * time.Second)
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{swfDo("CompleteWorkflowExecution", m{})}})
	swfSame(t, h.swfTail("p", run, 4, "cause"), "TimerFired", "DecisionTaskCompleted", "CompleteWorkflowExecutionFailed cause=UNHANDLED_DECISION", "DecisionTaskScheduled")
	h.swfTurnOn("p", swfDo("CompleteWorkflowExecution", m{}))
	if info, _ := h.swfInfo("p", run); info["closeStatus"] != "COMPLETED" {
		t.Fatalf("not closed %v", info)
	}
}

func TestSWFCancelTimerAndTimerFailures(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p")
	run := h.swfStartKind("p")
	timer := func(id string) m { return swfDo("StartTimer", m{"timerId": id, "startToFireTimeout": "10"}) }
	// Canceling a timer is the decider's own doing, so it does not wake it.
	h.swfTurnOn("p", timer("t"), swfDo("CancelTimer", m{"timerId": "t"}))
	swfSame(t, h.swfTail("p", run, 2, "timerId", "startedEventId", "decisionTaskCompletedEventId"),
		"TimerStarted timerId=t decisionTaskCompletedEventId=4", "TimerCanceled timerId=t startedEventId=5 decisionTaskCompletedEventId=4")
	h.now = h.now.Add(time.Minute)
	if h.swfDecision("p").body["taskToken"] != "" {
		t.Fatal("a canceled timer fired")
	}
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "p", "signalName": "s"})
	h.swfTurnOn("p", timer("t"), timer("t"), swfDo("CancelTimer", m{"timerId": "other"}))
	swfSame(t, h.swfTail("p", run, 4, "timerId", "cause"), "TimerStarted timerId=t", "StartTimerFailed timerId=t cause=TIMER_ID_ALREADY_IN_USE",
		"CancelTimerFailed timerId=other cause=TIMER_ID_UNKNOWN", "DecisionTaskScheduled")
	// The limit is 1000 open timers for each execution.
	inject(t, h.db, `WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<1000) INSERT INTO swf_timers SELECT region,domain,run_id,'x'||i,i,fire_ms FROM swf_timers, n`)
	h.swfTurnOn("p", timer("more"))
	swfSame(t, h.swfTail("p", run, 2, "timerId", "cause"), "StartTimerFailed timerId=more cause=OPEN_TIMERS_LIMIT_EXCEEDED", "DecisionTaskScheduled")
	inject(t, h.db, `DELETE FROM swf_timers WHERE timer_id='x2'`)
	h.swfTurnOn("p", timer("more"))
	swfSame(t, h.swfTail("p", run, 1, "timerId"), "TimerStarted timerId=more")
	// Closing the execution drops its timers.
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "p"})
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_timers`); n != 0 {
		t.Fatalf("%d timers remain", n)
	}
}

func TestSWFRequestCancelActivityTask(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p")
	run := h.swfStartKind("p")
	schedule := func(id string) m {
		return swfDo("ScheduleActivityTask", m{"activityId": id, "activityType": m{"name": "act", "version": "1"}, "heartbeatTimeout": "NONE"})
	}
	ask := func(id string) m { return swfDo("RequestCancelActivityTask", m{"activityId": id}) }
	poll := func() m {
		return h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}}).body
	}
	// No worker holds the task: it is canceled at once and the decider is told.
	h.swfTurnOn("p", schedule("a"), ask("a"))
	swfSame(t, h.swfTail("p", run, 4, "activityId", "scheduledEventId", "startedEventId", "latestCancelRequestedEventId", "decisionTaskCompletedEventId"),
		"ActivityTaskScheduled activityId=a decisionTaskCompletedEventId=4", "ActivityTaskCancelRequested activityId=a decisionTaskCompletedEventId=4",
		"ActivityTaskCanceled scheduledEventId=5 startedEventId=0 latestCancelRequestedEventId=6", "DecisionTaskScheduled")
	if poll()["taskToken"] != "" {
		t.Fatal("a canceled activity task was served")
	}
	h.swfTurnOn("p", ask("a"), schedule("b"), schedule("other"))
	swfSame(t, h.swfTail("p", run, 4, "activityId", "cause")[:1], "RequestCancelActivityTaskFailed activityId=a cause=ACTIVITY_ID_UNKNOWN")
	b, other := poll(), poll()
	beat := func(task m) any {
		return h.swfOK("RecordActivityTaskHeartbeat", m{"taskToken": task["taskToken"]}).body["cancelRequested"]
	}
	if beat(b) != false {
		t.Fatal("cancellation reported before it was requested")
	}
	// A worker holds the task: it learns of the request from its heartbeat, and
	// a second request moves the event the cancellation refers to.
	h.swfTurnOn("p", ask("b"))
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "p", "signalName": "s"})
	h.swfTurnOn("p", ask("b"))
	if beat(b) != true || beat(other) != false {
		t.Fatal("the heartbeat did not report the request of its own task")
	}
	if h.swfDecision("p").body["taskToken"] != "" {
		t.Fatal("a request to a worker woke the decider")
	}
	requested := ""
	for i, line := range h.swfTail("p", run, 0) {
		if line == "ActivityTaskCancelRequested" {
			requested = fmt.Sprint(i + 1)
		}
	}
	h.swfOK("RespondActivityTaskCanceled", m{"taskToken": b["taskToken"], "details": "bye"})
	swfSame(t, h.swfTail("p", run, 2, "details", "latestCancelRequestedEventId"), "ActivityTaskCanceled details=bye latestCancelRequestedEventId="+requested, "DecisionTaskScheduled")
	// The request does not stop a worker from completing, or from canceling unasked.
	h.swfTurnOn("p", ask("other"))
	h.swfOK("RespondActivityTaskCompleted", m{"taskToken": other["taskToken"]})
	h.swfTurnOn("p", schedule("c"))
	h.swfOK("RespondActivityTaskCanceled", m{"taskToken": poll()["taskToken"]})
	swfSame(t, h.swfTail("p", run, 2, "latestCancelRequestedEventId"), "ActivityTaskCanceled", "DecisionTaskScheduled")
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_activity_cancels`); n != 0 {
		t.Fatalf("%d requests remain", n)
	}
}

func TestSWFSignalAndCancelAnotherExecution(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "q")
	p, q := h.swfStartKind("p"), h.swfStartKind("q")
	keys := []string{"signalName", "input", "workflowId", "runId", "control", "cause", "workflowExecution", "externalWorkflowExecution", "initiatedEventId", "externalInitiatedEventId", "decisionTaskCompletedEventId"}
	h.swfTurnOn("q")
	h.swfTurnOn("p", swfDo("SignalExternalWorkflowExecution", m{"workflowId": "q", "signalName": "go", "input": "i", "control": "c"}))
	swfSame(t, h.swfTail("p", p, 3, keys...), "SignalExternalWorkflowExecutionInitiated signalName=go input=i workflowId=q control=c decisionTaskCompletedEventId=4",
		"ExternalWorkflowExecutionSignaled workflowExecution={runId:"+q+",workflowId:q} initiatedEventId=5", "DecisionTaskScheduled")
	swfSame(t, h.swfTail("q", q, 2, keys...), "WorkflowExecutionSignaled signalName=go input=i externalWorkflowExecution={runId:"+p+",workflowId:p} externalInitiatedEventId=5", "DecisionTaskScheduled")
	// A run ID must name the open run, and an empty one names none.
	h.swfTurnOn("p", swfDo("SignalExternalWorkflowExecution", m{"workflowId": "q", "runId": p, "signalName": "go", "control": "c"}),
		swfDo("RequestCancelExternalWorkflowExecution", m{"workflowId": "nobody", "runId": "", "control": "c"}))
	swfSame(t, h.swfTail("p", p, 5, keys...),
		"SignalExternalWorkflowExecutionInitiated signalName=go workflowId=q runId="+p+" control=c decisionTaskCompletedEventId=9",
		"RequestCancelExternalWorkflowExecutionInitiated workflowId=nobody control=c decisionTaskCompletedEventId=9",
		"SignalExternalWorkflowExecutionFailed workflowId=q runId="+p+" control=c cause=UNKNOWN_EXTERNAL_WORKFLOW_EXECUTION initiatedEventId=10 decisionTaskCompletedEventId=9",
		"RequestCancelExternalWorkflowExecutionFailed workflowId=nobody control=c cause=UNKNOWN_EXTERNAL_WORKFLOW_EXECUTION initiatedEventId=11 decisionTaskCompletedEventId=9",
		"DecisionTaskScheduled")
	h.swfTurnOn("p", swfDo("RequestCancelExternalWorkflowExecution", m{"workflowId": "q", "runId": q}), swfDo("RequestCancelExternalWorkflowExecution", m{"workflowId": "q"}))
	swfSame(t, h.swfTail("p", p, 3, "workflowExecution"), "ExternalWorkflowExecutionCancelRequested workflowExecution={runId:"+q+",workflowId:q}",
		"ExternalWorkflowExecutionCancelRequested workflowExecution={runId:"+q+",workflowId:q}", "DecisionTaskScheduled")
	// The second request finds the first one and records nothing in the target.
	swfSame(t, h.swfTail("q", q, 2, "externalWorkflowExecution", "externalInitiatedEventId", "cause"), "DecisionTaskScheduled",
		"WorkflowExecutionCancelRequested externalWorkflowExecution={runId:"+p+",workflowId:p} externalInitiatedEventId=17")
	if info, _ := h.swfInfo("q", q); info["cancelRequested"] != true {
		t.Fatalf("target %v", info)
	}
	// An execution may signal another one and close in the same turn.
	h.swfTurnOn("p", swfDo("SignalExternalWorkflowExecution", m{"workflowId": "q", "signalName": "last"}), swfDo("CompleteWorkflowExecution", m{}))
	swfSame(t, h.swfTail("p", p, 2), "SignalExternalWorkflowExecutionInitiated", "WorkflowExecutionCompleted")
	swfSame(t, h.swfTail("q", q, 1, "signalName"), "WorkflowExecutionSignaled signalName=last")
	// An execution that signals itself reads the signal in its next task.
	h.swfTurnOn("q", swfDo("SignalExternalWorkflowExecution", m{"workflowId": "q", "signalName": "self"}))
	swfSame(t, h.swfTail("q", q, 4, "signalName"), "SignalExternalWorkflowExecutionInitiated signalName=self", "WorkflowExecutionSignaled signalName=self", "DecisionTaskScheduled", "ExternalWorkflowExecutionSignaled")
}

func TestSWFChildReportsEveryWayItCloses(t *testing.T) {
	keys := []string{"result", "reason", "details", "timeoutType", "initiatedEventId", "startedEventId", "cause"}
	for name, c := range map[string]struct {
		end  func(h *harness)
		want string
	}{
		"completed": {func(h *harness) { h.swfTurnOn("c", swfDo("CompleteWorkflowExecution", m{"result": "r"})) }, "ChildWorkflowExecutionCompleted result=r"},
		"failed":    {func(h *harness) { h.swfTurnOn("c", swfDo("FailWorkflowExecution", m{"reason": "why", "details": "d"})) }, "ChildWorkflowExecutionFailed reason=why details=d"},
		"canceled":  {func(h *harness) { h.swfTurnOn("c", swfDo("CancelWorkflowExecution", m{"details": "d"})) }, "ChildWorkflowExecutionCanceled details=d"},
		"timed out": {func(h *harness) { h.now = h.now.Add(51 * time.Second) }, "ChildWorkflowExecutionTimedOut timeoutType=START_TO_CLOSE"},
		"terminated": {func(h *harness) {
			h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "c", "reason": "why", "details": "d"})
		}, "ChildWorkflowExecutionTerminated"},
	} {
		for _, retention := range []string{"5", "NONE"} {
			t.Run(name+" retention "+retention, func(t *testing.T) {
				h := swfHarness(t)
				swfSetup(h, retention)
				swfKinds(h, "TERMINATE", "p", "c")
				p := h.swfStartKind("p")
				h.swfTurnOn("p", swfChild("c", m{"executionStartToCloseTimeout": "50"}))
				c.end(h)
				swfSame(t, h.swfTail("p", p, 2, keys...), "DecisionTaskScheduled", c.want+" initiatedEventId=5 startedEventId=6")
				if _, counts := h.swfInfo("p", p); fmt.Sprint(counts["openChildWorkflowExecutions"]) != "0" {
					t.Fatalf("open counts %v", counts)
				}
			})
		}
	}
}

func TestSWFStartChildWorkflowExecution(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "ABANDON", "p")
	swfKinds(h, "TERMINATE", "c")
	p := h.swfStartKind("p")
	h.swfTurnOn("p", swfChild("c", m{"input": "i", "control": "ctl", "tagList": []any{"x"}, "taskPriority": "7", "childPolicy": "ABANDON", "taskStartToCloseTimeout": "9",
		"executionStartToCloseTimeout": "NONE", "lambdaRole": "arn:aws:iam::000000000000:role/r"}))
	child := h.runOf("c")
	common := "childPolicy=ABANDON executionStartToCloseTimeout=NONE input=i lambdaRole=arn:aws:iam::000000000000:role/r tagList=[x] taskList={name:c} taskPriority=7 taskStartToCloseTimeout=9 workflowType={name:c,version:1}"
	keys := []string{"childPolicy", "executionStartToCloseTimeout", "input", "lambdaRole", "tagList", "taskList", "taskPriority", "taskStartToCloseTimeout", "workflowType",
		"workflowId", "control", "decisionTaskCompletedEventId", "parentInitiatedEventId", "parentWorkflowExecution", "workflowExecution", "initiatedEventId"}
	swfSame(t, h.swfTail("p", p, 3, keys...), "StartChildWorkflowExecutionInitiated "+common+" workflowId=c control=ctl decisionTaskCompletedEventId=4",
		"ChildWorkflowExecutionStarted workflowType={name:c,version:1} workflowExecution={runId:"+child+",workflowId:c} initiatedEventId=5", "DecisionTaskScheduled taskList={name:p}")
	swfSame(t, h.swfTail("c", child, 2, keys...), "WorkflowExecutionStarted "+common+" parentInitiatedEventId=5 parentWorkflowExecution={runId:"+p+",workflowId:p}",
		"DecisionTaskScheduled taskList={name:c} taskPriority=7")
	info, _ := h.swfInfo("c", child)
	if parent, _ := info["parent"].(m); parent["workflowId"] != "p" || parent["runId"] != p {
		t.Fatalf("child info %v", info)
	}
	if info, counts := h.swfInfo("p", p); fmt.Sprint(counts["openChildWorkflowExecutions"]) != "1" || info["parent"] != nil {
		t.Fatalf("parent %v %v", info, counts)
	}
	listed := h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}, "typeFilter": m{"name": "c"}}).body["executionInfos"].([]any)
	if len(listed) != 1 || listed[0].(m)["parent"].(m)["runId"] != p {
		t.Fatalf("listed %v", listed)
	}
	// A child that is running already is found after the start was initiated.
	h.swfTurnOn("p", swfChild("c", m{"control": "again"}))
	swfSame(t, h.swfTail("p", p, 3, "cause", "control", "workflowId", "initiatedEventId", "workflowType"), "StartChildWorkflowExecutionInitiated control=again workflowId=c workflowType={name:c,version:1}",
		"StartChildWorkflowExecutionFailed cause=WORKFLOW_ALREADY_RUNNING control=again workflowId=c initiatedEventId=10 workflowType={name:c,version:1}", "DecisionTaskScheduled")
	// NONE for the child still ends after the one year AWS allows.
	h.now = h.now.Add(time.Duration(swfYearSeconds-1) * time.Second)
	if info, _ := h.swfInfo("c", child); info["executionStatus"] != "OPEN" {
		t.Fatalf("child closed early %v", info)
	}
	h.now = h.now.Add(2 * time.Second)
	if info, _ := h.swfInfo("c", child); info["closeStatus"] != "TIMED_OUT" {
		t.Fatalf("child %v", info)
	}
}

func TestSWFChildAndContinuationFailureCauses(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "gone")
	h.swfOK("DeprecateWorkflowType", m{"domain": "d", "workflowType": m{"name": "gone", "version": "1"}})
	all := m{"taskList": m{"name": "p"}, "executionStartToCloseTimeout": "9", "taskStartToCloseTimeout": "9", "childPolicy": "ABANDON"}
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "bare", "version": "1"})
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "p", "version": "bare"})
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "p", "version": "gone"})
	h.swfOK("DeprecateWorkflowType", m{"domain": "d", "workflowType": m{"name": "p", "version": "gone"}})
	run := h.swfStartKind("p")
	without := func(member string) m {
		out := m{}
		for k, v := range all {
			if k != member {
				out[k] = v
			}
		}
		return out
	}
	for _, c := range []struct {
		kind, version, cause string
		attrs                m
	}{
		{"none", "none", "WORKFLOW_TYPE_DOES_NOT_EXIST", all},
		{"gone", "gone", "WORKFLOW_TYPE_DEPRECATED", all},
		{"bare", "bare", "DEFAULT_TASK_LIST_UNDEFINED", without("taskList")},
		{"bare", "bare", "DEFAULT_EXECUTION_START_TO_CLOSE_TIMEOUT_UNDEFINED", without("executionStartToCloseTimeout")},
		{"bare", "bare", "DEFAULT_TASK_START_TO_CLOSE_TIMEOUT_UNDEFINED", without("taskStartToCloseTimeout")},
		{"bare", "bare", "DEFAULT_CHILD_POLICY_UNDEFINED", without("childPolicy")},
	} {
		// The start was never initiated, so the failure names event 0.
		h.swfTurnOn("p", swfChild(c.kind, c.attrs))
		swfSame(t, h.swfTail("p", run, 2, "cause", "initiatedEventId", "workflowId"), "StartChildWorkflowExecutionFailed cause="+c.cause+" initiatedEventId=0 workflowId="+c.kind, "DecisionTaskScheduled")
		attrs := m{"workflowTypeVersion": c.version}
		for k, v := range c.attrs {
			attrs[k] = v
		}
		h.swfTurnOn("p", swfDo("ContinueAsNewWorkflowExecution", attrs))
		swfSame(t, h.swfTail("p", run, 2, "cause", "initiatedEventId", "workflowId"), "ContinueAsNewWorkflowExecutionFailed cause="+c.cause, "DecisionTaskScheduled")
	}
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_executions`); n != 1 {
		t.Fatalf("%d executions after failed starts", n)
	}
	// A close decision with an event the decider has not seen is refused.
	token := h.swfDecision("p").body["taskToken"]
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "p", "signalName": "s"})
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{swfDo("ContinueAsNewWorkflowExecution", m{})}})
	swfSame(t, h.swfTail("p", run, 2, "cause"), "ContinueAsNewWorkflowExecutionFailed cause=UNHANDLED_DECISION", "DecisionTaskScheduled")
	// The domain keeps 5000 executions. The turn counts the starts it initiated.
	fill := func(n int) string {
		return fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d) INSERT INTO swf_executions SELECT region,domain,'f'||i,'f'||i,type_name,type_version,'CLOSED','COMPLETED',start_ms,start_ms,tags,config,0,0,'',1,0,0 FROM swf_executions, n WHERE workflow_id='p'`, n)
	}
	inject(t, h.db, fill(swfMaxExecutions-2))
	swfKinds(h, "TERMINATE", "one", "two")
	h.swfTurnOn("p", swfChild("one", nil), swfChild("two", nil))
	swfSame(t, h.swfTail("p", run, 4, "cause", "workflowId"), "StartChildWorkflowExecutionInitiated workflowId=one", "StartChildWorkflowExecutionFailed cause=OPEN_WORKFLOWS_LIMIT_EXCEEDED workflowId=two",
		"ChildWorkflowExecutionStarted", "DecisionTaskScheduled")
	h.swfTurnOn("p", swfDo("ContinueAsNewWorkflowExecution", m{}))
	swfSame(t, h.swfTail("p", run, 2, "cause"), "ContinueAsNewWorkflowExecutionFailed cause=CONTINUE_AS_NEW_WORKFLOW_EXECUTION_RATE_EXCEEDED", "DecisionTaskScheduled")
	// With room for one, a child and a continuation of one turn do not both fit.
	inject(t, h.db, `DELETE FROM swf_executions WHERE run_id='f1'`)
	h.swfTurnOn("p", swfChild("two", nil), swfDo("ContinueAsNewWorkflowExecution", m{}))
	swfSame(t, h.swfTail("p", run, 4, "cause", "workflowId"), "StartChildWorkflowExecutionInitiated workflowId=two", "ContinueAsNewWorkflowExecutionFailed cause=CONTINUE_AS_NEW_WORKFLOW_EXECUTION_RATE_EXCEEDED",
		"ChildWorkflowExecutionStarted", "DecisionTaskScheduled")
	inject(t, h.db, `DELETE FROM swf_executions WHERE run_id='f2'`)
	h.swfTurnOn("p", swfDo("ContinueAsNewWorkflowExecution", m{}))
	if info, _ := h.swfInfo("p", run); info["closeStatus"] != "CONTINUED_AS_NEW" {
		t.Fatalf("not continued %v", info)
	}
}

func TestSWFOpenChildrenAreLimitedToOneThousand(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c", "c2", "c3")
	run := h.swfStartKind("p")
	h.swfTurnOn("p", swfChild("c", nil))
	inject(t, h.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<998) INSERT INTO swf_executions SELECT region,domain,'f'||i,'f'||i,type_name,type_version,status,'',start_ms,0,tags,config,0,0,'',1,0,deadline_ms FROM swf_executions, n WHERE workflow_id='c'`,
		`INSERT INTO swf_children SELECT c.region,c.domain,e.run_id,parent_workflow_id,parent_run_id,initiated_event,started_event FROM swf_children c, swf_executions e WHERE e.run_id LIKE 'f%' AND length(e.run_id)<5`)
	h.swfTurnOn("p", swfChild("c2", nil), swfChild("c3", nil))
	swfSame(t, h.swfTail("p", run, 4, "cause", "initiatedEventId", "workflowId"), "StartChildWorkflowExecutionInitiated workflowId=c2",
		"StartChildWorkflowExecutionFailed cause=OPEN_CHILDREN_LIMIT_EXCEEDED initiatedEventId=0 workflowId=c3", "ChildWorkflowExecutionStarted initiatedEventId=10", "DecisionTaskScheduled")
	if _, counts := h.swfInfo("p", run); fmt.Sprint(counts["openChildWorkflowExecutions"]) != "1000" {
		t.Fatalf("open counts %v", counts)
	}
	// Terminating the parent terminates all of them.
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "p"})
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_executions WHERE close_status='TERMINATED'`); n != 1001 {
		t.Fatalf("%d executions terminated", n)
	}
}

func TestSWFChildPolicyFollowsTerminationAndTimeout(t *testing.T) {
	for _, c := range []struct {
		name, policy, override string
		end                    string
		child                  []string
		status                 string
	}{
		{"terminate", "TERMINATE", "", "terminate", []string{"DecisionTaskScheduled", "WorkflowExecutionTerminated cause=CHILD_POLICY_APPLIED childPolicy=TERMINATE"}, "TERMINATED"},
		{"terminate on timeout", "TERMINATE", "", "timeout", []string{"DecisionTaskScheduled", "WorkflowExecutionTerminated cause=CHILD_POLICY_APPLIED childPolicy=TERMINATE"}, "TERMINATED"},
		{"request cancel", "REQUEST_CANCEL", "", "terminate", []string{"DecisionTaskScheduled", "WorkflowExecutionCancelRequested cause=CHILD_POLICY_APPLIED"}, ""},
		{"abandon", "ABANDON", "", "terminate", []string{"WorkflowExecutionStarted childPolicy=TERMINATE", "DecisionTaskScheduled"}, ""},
		{"the call overrides the policy", "ABANDON", "TERMINATE", "terminate", []string{"DecisionTaskScheduled", "WorkflowExecutionTerminated cause=CHILD_POLICY_APPLIED childPolicy=TERMINATE"}, "TERMINATED"},
		{"a completed parent leaves its child", "TERMINATE", "", "complete", []string{"WorkflowExecutionStarted childPolicy=TERMINATE", "DecisionTaskScheduled"}, ""},
		{"a continued parent leaves its child", "TERMINATE", "", "continue", []string{"WorkflowExecutionStarted childPolicy=TERMINATE", "DecisionTaskScheduled"}, ""},
	} {
		for _, retention := range []string{"5", "0"} {
			t.Run(c.name+" retention "+retention, func(t *testing.T) {
				h := swfHarness(t)
				swfSetup(h, retention)
				swfKinds(h, c.policy, "p")
				swfKinds(h, "TERMINATE", "c", "grand")
				h.swfStartKind("p")
				h.swfTurnOn("p", swfChild("c", m{"executionStartToCloseTimeout": "5000"}))
				child := h.runOf("c")
				switch c.end {
				case "terminate":
					in := m{"domain": "d", "workflowId": "p"}
					if c.override != "" {
						in["childPolicy"] = c.override
					}
					h.swfOK("TerminateWorkflowExecution", in)
				case "timeout":
					h.now = h.now.Add(1001 * time.Second)
				case "continue":
					h.swfTurnOn("p", swfDo("ContinueAsNewWorkflowExecution", m{}))
				default:
					h.swfTurnOn("p", swfDo("CompleteWorkflowExecution", m{}))
				}
				if retention == "0" && c.status != "" {
					expect(t, h.swf("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "c", "runId": child}}), 400, "UnknownResourceFault")
					return
				}
				swfSame(t, h.swfTail("c", child, 2, "cause", "childPolicy"), c.child...)
				info, _ := h.swfInfo("c", child)
				if got := str(info["closeStatus"]); got != c.status {
					t.Fatalf("child %v", info)
				}
				if c.status == "" {
					// The child goes on, and closing it finds no open parent.
					h.swfTurnOn("c", swfDo("CompleteWorkflowExecution", m{}))
				}
			})
		}
	}
}

func TestSWFChildPolicyReachesGrandchildrenByTheirOwnParentsPolicy(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p")
	swfKinds(h, "REQUEST_CANCEL", "c")
	swfKinds(h, "ABANDON", "g")
	p := h.swfStartKind("p")
	h.swfTurnOn("p", swfChild("c", nil))
	h.swfTurnOn("c", swfChild("g", nil))
	g := h.runOf("g")
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "p"})
	swfSame(t, h.swfTail("g", g, 1, "cause"), "WorkflowExecutionCancelRequested cause=CHILD_POLICY_APPLIED")
	// The parent closed first, so its history ends with its own termination.
	swfSame(t, h.swfTail("p", p, 1), "WorkflowExecutionTerminated")
}

func TestSWFContinueAsNewOpensANewRun(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "p", "version": "2", "defaultTaskList": m{"name": "p2"}, "defaultExecutionStartToCloseTimeout": "70",
		"defaultTaskStartToCloseTimeout": "8", "defaultChildPolicy": "ABANDON"})
	first := str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": "p", "workflowType": m{"name": "p", "version": "1"}, "input": "old", "tagList": []any{"old"},
		"taskPriority": "3", "executionStartToCloseTimeout": "500"}).body["runId"])
	h.swfTurnOn("p", swfDo("StartTimer", m{"timerId": "t", "startToFireTimeout": "10"}), swfDo("ContinueAsNewWorkflowExecution", m{"input": "new", "tagList": []any{"new"}, "childPolicy": "REQUEST_CANCEL"}))
	second := h.runOf("p")
	if second == first {
		t.Fatal("the run ID did not change")
	}
	keys := []string{"childPolicy", "executionStartToCloseTimeout", "input", "tagList", "taskList", "taskPriority", "taskStartToCloseTimeout", "workflowType", "newExecutionRunId", "continuedExecutionRunId", "decisionTaskCompletedEventId"}
	// What the decision leaves out comes from the type, not from the first run.
	common := "childPolicy=REQUEST_CANCEL executionStartToCloseTimeout=1000 input=new tagList=[new] taskList={name:p} taskStartToCloseTimeout=NONE workflowType={name:p,version:1}"
	swfSame(t, h.swfTail("p", first, 1, keys...), "WorkflowExecutionContinuedAsNew "+common+" newExecutionRunId="+second+" decisionTaskCompletedEventId=4")
	swfSame(t, h.swfTail("p", second, 2, keys...), "WorkflowExecutionStarted "+common+" continuedExecutionRunId="+first, "DecisionTaskScheduled taskList={name:p}")
	if info, _ := h.swfInfo("p", first); info["closeStatus"] != "CONTINUED_AS_NEW" {
		t.Fatalf("first run %v", info)
	}
	if h.swfOK("CountClosedWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}, "closeStatusFilter": m{"status": "CONTINUED_AS_NEW"}}).body["count"].(json.Number).String() != "1" {
		t.Fatal("the continued run is not listed by its close status")
	}
	// Another version of the type, and nothing given at all.
	h.swfTurnOn("p", swfDo("ContinueAsNewWorkflowExecution", m{"workflowTypeVersion": "2"}))
	third := h.runOf("p")
	swfSame(t, h.swfTail("p", third, 2, keys...), "WorkflowExecutionStarted childPolicy=ABANDON executionStartToCloseTimeout=70 taskList={name:p2} taskStartToCloseTimeout=8 workflowType={name:p,version:2} continuedExecutionRunId="+second,
		"DecisionTaskScheduled taskList={name:p2}")
	h.now = h.now.Add(20 * time.Second)
	h.swfTurnOn("p2", m{"decisionType": "ContinueAsNewWorkflowExecution"})
	fourth := h.runOf("p")
	if fourth == third {
		t.Fatal("the attributes are optional")
	}
	swfSame(t, h.swfTail("p", fourth, 2, "workflowType", "continuedExecutionRunId")[:1], "WorkflowExecutionStarted workflowType={name:p,version:2} continuedExecutionRunId="+third)
}

func TestSWFContinuedChildReportsToItsParent(t *testing.T) {
	for _, retention := range []string{"5", "NONE"} {
		t.Run(retention, func(t *testing.T) {
			h := swfHarness(t)
			swfSetup(h, retention)
			swfKinds(h, "TERMINATE", "p", "c")
			p := h.swfStartKind("p")
			h.swfTurnOn("p", swfChild("c", nil))
			first := h.runOf("c")
			h.swfTurnOn("p")
			h.swfTurnOn("c", swfDo("ContinueAsNewWorkflowExecution", m{}))
			second := h.runOf("c")
			// The parent hears nothing yet: one child is still open.
			swfSame(t, h.swfTail("p", p, 1), "DecisionTaskCompleted")
			if _, counts := h.swfInfo("p", p); fmt.Sprint(counts["openChildWorkflowExecutions"]) != "1" {
				t.Fatalf("open counts %v", counts)
			}
			swfSame(t, h.swfTail("c", second, 2, "continuedExecutionRunId", "parentInitiatedEventId", "parentWorkflowExecution")[:1],
				"WorkflowExecutionStarted continuedExecutionRunId="+first+" parentInitiatedEventId=5 parentWorkflowExecution={runId:"+p+",workflowId:p}")
			h.swfTurnOn("c", swfDo("CompleteWorkflowExecution", m{"result": "r"}))
			swfSame(t, h.swfTail("p", p, 2, "result", "workflowExecution", "initiatedEventId", "startedEventId"),
				"ChildWorkflowExecutionCompleted result=r workflowExecution={runId:"+second+",workflowId:c} initiatedEventId=5 startedEventId=6", "DecisionTaskScheduled")
		})
	}
}

func TestSWFDeadlinesOfRelatedExecutionsApplyInTimeOrder(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	p := h.swfStartKind("p")
	started := h.now
	h.swfTurnOn("p", swfChild("c", m{"executionStartToCloseTimeout": "20"}), swfDo("StartTimer", m{"timerId": "before", "startToFireTimeout": "10"}), swfDo("StartTimer", m{"timerId": "after", "startToFireTimeout": "30"}))
	h.swfTurnOn("p")
	h.now = started.Add(100 * time.Second)
	swfSame(t, h.swfTail("p", p, 4, "timerId", "timeoutType"), "TimerFired timerId=before", "DecisionTaskScheduled", "ChildWorkflowExecutionTimedOut timeoutType=START_TO_CLOSE", "TimerFired timerId=after")
	// A parent that times out first terminates the child at that moment.
	h = swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	h.swfStartKind("p")
	started = h.now
	h.swfTurnOn("p", swfChild("c", m{"executionStartToCloseTimeout": "2000"}))
	child := h.runOf("c")
	h.now = started.Add(5000 * time.Second)
	info, _ := h.swfInfo("c", child)
	if at, _ := info["closeTimestamp"].(json.Number).Float64(); info["closeStatus"] != "TERMINATED" || at != float64(started.Add(1000*time.Second).UnixMilli())/1000 {
		t.Fatalf("child %v", info)
	}
}

func TestSWFLinksSurviveARestart(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	p := h.swfStartKind("p")
	h.swfTurnOn("p", swfChild("c", nil), swfDo("StartTimer", m{"timerId": "t", "startToFireTimeout": "10"}))
	h.swfTurnOn("p", swfDo("ScheduleActivityTask", m{"activityId": "a", "activityType": m{"name": "act", "version": "1"}, "heartbeatTimeout": "NONE"}))
	task := h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}}).body
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "p", "signalName": "s"})
	h.swfTurnOn("p", swfDo("RequestCancelActivityTask", m{"activityId": "a"}))
	reopened, err := New(h.db, h.engine.cfg, []*Service{simpleWorkflow})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if h.swfOK("RecordActivityTaskHeartbeat", m{"taskToken": task["taskToken"]}).body["cancelRequested"] != true {
		t.Fatal("the cancellation request was lost")
	}
	h.now = h.now.Add(10 * time.Second)
	h.swfTurnOn("c", swfDo("CompleteWorkflowExecution", m{}))
	swfSame(t, h.swfTail("p", p, 3, "timerId"), "TimerFired timerId=t", "DecisionTaskScheduled", "ChildWorkflowExecutionCompleted")
}

func TestSWFLinksAtTheEventLimit(t *testing.T) {
	setup := func(t *testing.T) (*harness, string) {
		h := swfHarness(t)
		swfSetup(h, "5")
		swfKinds(h, "TERMINATE", "p", "c")
		return h, h.swfStartKind("p")
	}
	status := func(t *testing.T, h *harness, id, run, want string) {
		t.Helper()
		if info, _ := h.swfInfo(id, run); str(info["closeStatus"]) != want {
			t.Fatalf("%s: %v", id, info)
		}
	}
	t.Run("the started child event ends the parent and its child", func(t *testing.T) {
		h, p := setup(t)
		token := h.swfDecision("p").body["taskToken"]
		swfAtLimit(t, h, p, swfMaxEvents-2)
		h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{swfChild("c", nil)}})
		status(t, h, "p", p, "TERMINATED")
		var child string
		if err := h.db.QueryRow(`SELECT run_id FROM swf_executions WHERE workflow_id='c'`).Scan(&child); err != nil {
			t.Fatal(err)
		}
		status(t, h, "c", child, "TERMINATED")
		if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_tasks`); n != 0 {
			t.Fatalf("%d tasks remain", n)
		}
	})
	t.Run("a start the limit cut off starts nothing", func(t *testing.T) {
		h, p := setup(t)
		token := h.swfDecision("p").body["taskToken"]
		swfAtLimit(t, h, p, swfMaxEvents-2)
		h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{swfChild("c", nil), swfDo("StartTimer", m{"timerId": "t", "startToFireTimeout": "1"})}})
		status(t, h, "p", p, "TERMINATED")
		if n := swfCount(t, h, `SELECT (SELECT COUNT(*) FROM swf_executions WHERE workflow_id='c')+(SELECT COUNT(*) FROM swf_timers)`); n != 0 {
			t.Fatalf("%d started after the limit", n)
		}
	})
	t.Run("a timer at the limit is not kept", func(t *testing.T) {
		h, p := setup(t)
		token := h.swfDecision("p").body["taskToken"]
		swfAtLimit(t, h, p, swfMaxEvents-1)
		h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{swfDo("StartTimer", m{"timerId": "t", "startToFireTimeout": "1"})}})
		status(t, h, "p", p, "TERMINATED")
		if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_timers`); n != 0 {
			t.Fatalf("%d timers", n)
		}
	})
	t.Run("a target at the limit does not take the signal", func(t *testing.T) {
		h, p := setup(t)
		c := h.swfStartKind("c")
		swfAtLimit(t, h, c, swfMaxEvents)
		h.swfTurnOn("p", swfDo("SignalExternalWorkflowExecution", m{"workflowId": "c", "signalName": "s"}))
		status(t, h, "c", c, "TERMINATED")
		swfSame(t, h.swfTail("p", p, 2, "cause"), "SignalExternalWorkflowExecutionFailed cause=UNKNOWN_EXTERNAL_WORKFLOW_EXECUTION", "DecisionTaskScheduled")
	})
	t.Run("a parent at the limit ends when its child closes", func(t *testing.T) {
		h, p := setup(t)
		swfKinds(h, "TERMINATE", "c2")
		h.swfTurnOn("p", swfChild("c", nil), swfChild("c2", nil))
		c2 := h.runOf("c2")
		swfAtLimit(t, h, p, swfMaxEvents)
		h.swfTurnOn("c", swfDo("CompleteWorkflowExecution", m{}))
		status(t, h, "p", p, "TERMINATED")
		status(t, h, "c2", c2, "TERMINATED")
	})
}

func TestSWFRefusedLinkDecisions(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	run := h.swfStartKind("p")
	token := h.swfDecision("p").body["taskToken"]
	before := swfCount(t, h, `SELECT COUNT(*) FROM swf_events`)
	for name, decisions := range map[string][]any{
		"timer name":            {swfDo("StartTimer", m{"timerId": "a:b", "startToFireTimeout": "1"})},
		"timer NONE":            {swfDo("StartTimer", m{"timerId": "a", "startToFireTimeout": "NONE"})},
		"timer without time":    {swfDo("StartTimer", m{"timerId": "a"})},
		"timer without members": {m{"decisionType": "StartTimer"}},
		"child workflowId":      {swfChild("c", m{"workflowId": "a/b"})},
		"child type name":       {swfChild("c", m{"workflowType": m{"name": "a|b", "version": "1"}})},
		"child task list":       {swfChild("c", m{"taskList": m{"name": "a:b"}})},
		"child timeout":         {swfChild("c", m{"executionStartToCloseTimeout": "soon"})},
		"child task timeout":    {swfChild("c", m{"taskStartToCloseTimeout": "-1"})},
		"child priority":        {swfChild("c", m{"taskPriority": "high"})},
		"continuation version":  {swfDo("ContinueAsNewWorkflowExecution", m{"workflowTypeVersion": "a:b"})},
		"continuation timeout":  {swfDo("ContinueAsNewWorkflowExecution", m{"executionStartToCloseTimeout": "x"})},
		"continuation not last": {swfDo("ContinueAsNewWorkflowExecution", m{}), swfDo("CancelTimer", m{"timerId": "t"})},
		"attributes of another": {m{"decisionType": "CancelTimer", "startTimerDecisionAttributes": m{"timerId": "a", "startToFireTimeout": "1"}}},
		"an extra member":       {m{"decisionType": "CancelTimer", "cancelTimerDecisionAttributes": m{"timerId": "a"}, "scheduleLambdaFunctionDecisionAttributes": m{"id": "a", "name": "f"}}},
		"lambda":                {swfDo("ScheduleLambdaFunction", m{"id": "a", "name": "f"})},
	} {
		// A valid decision that comes first is not recorded either.
		if name != "continuation not last" {
			decisions = append([]any{swfDo("StartTimer", m{"timerId": "ok", "startToFireTimeout": "1"})}, decisions...)
		}
		r := h.swf("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": decisions})
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: got %d %s", name, r.status, r.raw)
		}
	}
	if after := swfCount(t, h, `SELECT COUNT(*) FROM swf_events`); after != before {
		t.Fatalf("a refused decision recorded %d events", after-before)
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token})
	swfSame(t, h.swfTail("p", run, 1), "DecisionTaskCompleted")
}

func TestSWFDeniedLinkDecisions(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	run := h.swfStartKind("p")
	for _, c := range []struct {
		decision m
		echo     string
	}{
		{swfDo("StartTimer", m{"timerId": "t", "startToFireTimeout": "1"}), " timerId=t"},
		{swfDo("CancelTimer", m{"timerId": "t"}), " timerId=t"},
		{swfDo("RequestCancelActivityTask", m{"activityId": "a"}), " activityId=a"},
		{swfDo("SignalExternalWorkflowExecution", m{"workflowId": "p", "signalName": "s", "control": "c"}), " workflowId=p control=c initiatedEventId=0"},
		{swfDo("RequestCancelExternalWorkflowExecution", m{"workflowId": "p", "runId": run}), " workflowId=p runId=" + run + " initiatedEventId=0"},
		{swfChild("c", nil), " workflowId=c workflowType={name:c,version:1} initiatedEventId=0"},
		{swfDo("ContinueAsNewWorkflowExecution", m{}), ""},
	} {
		typ := str(c.decision["decisionType"])
		h.policy.deny["swf:"+typ] = true
		h.swfTurnOn("p", c.decision)
		delete(h.policy.deny, "swf:"+typ)
		swfSame(t, h.swfTail("p", run, 2, "cause", "timerId", "activityId", "workflowId", "runId", "control", "workflowType", "initiatedEventId"), typ+"Failed cause=OPERATION_NOT_PERMITTED"+c.echo, "DecisionTaskScheduled")
	}
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_executions`); n != 1 {
		t.Fatalf("%d executions", n)
	}
}

func TestSWFLinkDecisionsAreAtomicUnderStorageFaults(t *testing.T) {
	type call = func(string, map[string]any) (map[string]any, error)
	must := func(t *testing.T, c call, op string, in m) map[string]any {
		t.Helper()
		out, err := c(op, in)
		if err != nil {
			t.Fatal(op, err)
		}
		return out
	}
	prepare := func(t *testing.T, c call) {
		must(t, c, "RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "5"})
		for _, name := range []string{"p", "c"} {
			must(t, c, "RegisterWorkflowType", m{"domain": "d", "name": name, "version": "1", "defaultTaskList": m{"name": name}, "defaultExecutionStartToCloseTimeout": "100", "defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "TERMINATE"})
		}
		must(t, c, "StartWorkflowExecution", m{"domain": "d", "workflowId": "p", "workflowType": m{"name": "p", "version": "1"}})
	}
	answer := func(t *testing.T, c call, list string, decisions ...any) m {
		token := must(t, c, "PollForDecisionTask", m{"domain": "d", "taskList": m{"name": list}})["taskToken"]
		return m{"taskToken": token, "decisions": decisions}
	}
	turn := func(t *testing.T, c call, list string, decisions ...any) {
		must(t, c, "RespondDecisionTaskCompleted", answer(t, c, list, decisions...))
	}
	timer := swfDo("StartTimer", m{"timerId": "t", "startToFireTimeout": "5"})
	for _, c := range []struct {
		name string
		mode faultMode
		prep func(t *testing.T, c call, clock *time.Time) (string, m)
	}{
		{"start a child, a timer and a signal", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c)
			return "RespondDecisionTaskCompleted", answer(t, c, "p", timer, swfChild("c", nil), swfDo("SignalExternalWorkflowExecution", m{"workflowId": "c", "signalName": "s"}))
		}},
		{"continue a child as new", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c)
			turn(t, c, "p", swfChild("c", nil))
			return "RespondDecisionTaskCompleted", answer(t, c, "c", swfDo("ContinueAsNewWorkflowExecution", m{}))
		}},
		{"terminate a parent", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c)
			turn(t, c, "p", swfChild("c", nil), timer)
			return "TerminateWorkflowExecution", m{"domain": "d", "workflowId": "p"}
		}},
		{"complete a child", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c)
			turn(t, c, "p", swfChild("c", nil))
			return "RespondDecisionTaskCompleted", answer(t, c, "c", swfDo("CompleteWorkflowExecution", m{}))
		}},
		{"settle a timer, a child and a parent", faultRecover, func(t *testing.T, c call, clock *time.Time) (string, m) {
			prepare(t, c)
			turn(t, c, "p", swfChild("c", m{"executionStartToCloseTimeout": "50"}), timer)
			*clock = clock.Add(200 * time.Second)
			return "CountClosedWorkflowExecutions", m{"domain": "d", "closeTimeFilter": m{"oldestDate": time.Unix(1, 0)}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, c.mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				clock := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				call := swfDirect(t, db, &clock, "")
				op, input := c.prep(t, call, &clock)
				return func(context.Context) error { _, err := call(op, input); return err }
			})
		})
	}
}
