package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func swfHarness(t *testing.T) *harness { return newHarness(t, simpleWorkflow) }

func (h *harness) swfIn(region, op string, input any) reply {
	h.t.Helper()
	b := h.binding("swf")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "swf", region)
	return h.do(req)
}

func (h *harness) swf(op string, input any) reply { return h.swfIn("us-east-1", op, input) }

func (h *harness) swfOK(op string, input any) reply {
	h.t.Helper()
	r := h.swf(op, input)
	expect(h.t, r, 200, "")
	return r
}

type m = map[string]any

// swfSetup registers a domain, a workflow type and an activity type.
func swfSetup(h *harness, retention string) {
	h.swfOK("RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": retention, "description": "demo"})
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "wf", "version": "1", "defaultTaskList": m{"name": "dl"},
		"defaultExecutionStartToCloseTimeout": "3600", "defaultTaskStartToCloseTimeout": "30", "defaultChildPolicy": "TERMINATE"})
	h.swfOK("RegisterActivityType", m{"domain": "d", "name": "act", "version": "1", "defaultTaskList": m{"name": "al"},
		"defaultTaskStartToCloseTimeout": "60", "defaultTaskScheduleToStartTimeout": "120", "defaultTaskScheduleToCloseTimeout": "600", "defaultTaskHeartbeatTimeout": "20"})
}

func (h *harness) swfStart(id string) string {
	h.t.Helper()
	return str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": id, "workflowType": m{"name": "wf", "version": "1"}, "input": "in", "tagList": []any{"t1"}}).body["runId"])
}

func (h *harness) swfDecision(list string) reply {
	return h.swfOK("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": list}, "identity": "decider"})
}

func (h *harness) swfEventTypes(id, run string) []string {
	h.t.Helper()
	r := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": id, "runId": run}})
	var out []string
	for _, e := range r.body["events"].([]any) {
		out = append(out, str(e.(m)["eventType"]))
	}
	return out
}

func sameStrings(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

func TestSWFWorkflowLifecycleOverTheWire(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "7")
	dom := h.swfOK("DescribeDomain", m{"name": "d"})
	info := dom.body["domainInfo"].(m)
	if info["status"] != "REGISTERED" || info["arn"] != "arn:aws:swf::000000000000:/domain/d" || info["description"] != "demo" ||
		dom.body["configuration"].(m)["workflowExecutionRetentionPeriodInDays"] != "7" {
		t.Fatalf("domain %v", dom.body)
	}
	run := h.swfStart("w1")
	if len(run) < 20 {
		t.Fatalf("run id %q", run)
	}
	dup := h.swf("StartWorkflowExecution", m{"domain": "d", "workflowId": "w1", "workflowType": m{"name": "wf", "version": "1"}})
	expect(t, dup, 400, "WorkflowExecutionAlreadyStartedFault")
	task := h.swfDecision("dl")
	token := str(task.body["taskToken"])
	if token == "" || task.body["startedEventId"].(json.Number).String() != "3" || task.body["workflowType"].(m)["name"] != "wf" || len(task.body["events"].([]any)) != 3 {
		t.Fatalf("decision task %v", task.body)
	}
	// A second poll finds nothing queued and returns the documented empty result.
	empty := h.swfDecision("dl")
	if empty.body["taskToken"] != "" {
		t.Fatalf("empty poll %v", empty.body)
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "executionContext": "ctx", "decisions": []any{
		m{"decisionType": "RecordMarker", "recordMarkerDecisionAttributes": m{"markerName": "mk", "details": "d"}},
		m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a1", "input": "ain"}},
	}})
	if got := h.swfEventTypes("w1", run); !sameStrings(got, []string{"WorkflowExecutionStarted", "DecisionTaskScheduled", "DecisionTaskStarted", "DecisionTaskCompleted", "MarkerRecorded", "ActivityTaskScheduled"}) {
		t.Fatalf("history %v", got)
	}
	expect(t, h.swf("RespondDecisionTaskCompleted", m{"taskToken": token}), 400, "UnknownResourceFault")
	pending := h.swfOK("CountPendingActivityTasks", m{"domain": "d", "taskList": m{"name": "al"}})
	if pending.body["count"].(json.Number).String() != "1" {
		t.Fatalf("pending %v", pending.body)
	}
	act := h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}, "identity": "worker"})
	if act.body["activityId"] != "a1" || act.body["input"] != "ain" || act.body["activityType"].(m)["name"] != "act" || act.body["workflowExecution"].(m)["runId"] != run {
		t.Fatalf("activity task %v", act.body)
	}
	hb := h.swfOK("RecordActivityTaskHeartbeat", m{"taskToken": act.body["taskToken"], "details": "50%"})
	if hb.body["cancelRequested"] != false {
		t.Fatalf("heartbeat %v", hb.body)
	}
	h.swfOK("RespondActivityTaskCompleted", m{"taskToken": act.body["taskToken"], "result": "ok"})
	expect(t, h.swf("RespondActivityTaskCompleted", m{"taskToken": act.body["taskToken"]}), 400, "UnknownResourceFault")
	d2 := h.swfDecision("dl")
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": d2.body["taskToken"], "decisions": []any{
		m{"decisionType": "CompleteWorkflowExecution", "completeWorkflowExecutionDecisionAttributes": m{"result": "done"}}}})
	want := []string{"WorkflowExecutionStarted", "DecisionTaskScheduled", "DecisionTaskStarted", "DecisionTaskCompleted", "MarkerRecorded", "ActivityTaskScheduled",
		"ActivityTaskStarted", "ActivityTaskCompleted", "DecisionTaskScheduled", "DecisionTaskStarted", "DecisionTaskCompleted", "WorkflowExecutionCompleted"}
	if got := h.swfEventTypes("w1", run); !sameStrings(got, want) {
		t.Fatalf("history %v", got)
	}
	detail := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w1", "runId": run}})
	ei := detail.body["executionInfo"].(m)
	if ei["executionStatus"] != "CLOSED" || ei["closeStatus"] != "COMPLETED" || detail.body["latestExecutionContext"] != "ctx" || ei["tagList"].([]any)[0] != "t1" ||
		detail.body["executionConfiguration"].(m)["taskList"].(m)["name"] != "dl" {
		t.Fatalf("describe %v", detail.body)
	}
	closed := h.swfOK("ListClosedWorkflowExecutions", m{"domain": "d", "closeStatusFilter": m{"status": "COMPLETED"}, "startTimeFilter": m{"oldestDate": 1}})
	if len(closed.body["executionInfos"].([]any)) != 1 {
		t.Fatalf("closed %v", closed.body)
	}
	open := h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}})
	if len(open.body["executionInfos"].([]any)) != 0 {
		t.Fatalf("open %v", open.body)
	}
	// The identifier can be reused once the previous run closed.
	if h.swfStart("w1") == run {
		t.Fatal("run id reused")
	}
	if n := h.swfOK("CountOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}}).body["count"].(json.Number).String(); n != "1" {
		t.Fatalf("open count %s", n)
	}
}

func TestSWFRefusalsChangeNothing(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "7")
	run := h.swfStart("w1")
	token := str(h.swfDecision("dl").body["taskToken"])
	snapshot := func() string {
		var out strings.Builder
		for _, table := range []string{"swf_domains", "swf_types", "swf_executions", "swf_events", "swf_tasks", "swf_timers", "swf_children", "swf_activity_cancels"} {
			rows, err := h.db.Query("SELECT * FROM " + table)
			if err != nil {
				t.Fatal(err)
			}
			cols, _ := rows.Columns()
			for rows.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				_ = rows.Scan(ptrs...)
				fmt.Fprintln(&out, table, vals)
			}
			rows.Close()
		}
		return out.String()
	}
	before := snapshot()
	schedule := m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a1"}}
	cases := []struct {
		op     string
		in     m
		status int
		code   string
	}{
		{"RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "1"}, 400, "DomainAlreadyExistsFault"},
		{"RegisterDomain", m{"name": "a/b", "workflowExecutionRetentionPeriodInDays": "1"}, 400, "ValidationException"},
		{"RegisterDomain", m{"name": "arn", "workflowExecutionRetentionPeriodInDays": "1"}, 400, "ValidationException"},
		{"RegisterDomain", m{"name": " x", "workflowExecutionRetentionPeriodInDays": "1"}, 400, "ValidationException"},
		{"RegisterDomain", m{"name": "x", "workflowExecutionRetentionPeriodInDays": "91"}, 400, "ValidationException"},
		{"RegisterDomain", m{"name": "x", "workflowExecutionRetentionPeriodInDays": "abc"}, 400, "ValidationException"},
		{"RegisterDomain", m{"name": "x", "workflowExecutionRetentionPeriodInDays": "1", "tags": []any{m{"key": "k", "value": "v!"}}}, 400, "ValidationException"},
		{"DescribeDomain", m{"name": "missing"}, 400, "UnknownResourceFault"},
		{"RegisterWorkflowType", m{"domain": "d", "name": "wf", "version": "1"}, 400, "TypeAlreadyExistsFault"},
		{"RegisterWorkflowType", m{"domain": "d", "name": "n", "version": "1", "defaultExecutionStartToCloseTimeout": "NONE"}, 400, "ValidationException"},
		{"RegisterWorkflowType", m{"domain": "d", "name": "n", "version": "1", "defaultTaskPriority": "x"}, 400, "ValidationException"},
		{"RegisterWorkflowType", m{"domain": "missing", "name": "n", "version": "1"}, 400, "UnknownResourceFault"},
		{"DeleteWorkflowType", m{"domain": "d", "workflowType": m{"name": "wf", "version": "1"}}, 400, "TypeNotDeprecatedFault"},
		{"UndeprecateWorkflowType", m{"domain": "d", "workflowType": m{"name": "wf", "version": "1"}}, 400, "TypeAlreadyExistsFault"},
		{"UndeprecateDomain", m{"name": "d"}, 400, "DomainAlreadyExistsFault"},
		{"StartWorkflowExecution", m{"domain": "d", "workflowId": "w2", "workflowType": m{"name": "nope", "version": "1"}}, 400, "UnknownResourceFault"},
		{"StartWorkflowExecution", m{"domain": "d", "workflowId": "w1", "workflowType": m{"name": "wf", "version": "1"}}, 400, "WorkflowExecutionAlreadyStartedFault"},
		{"StartWorkflowExecution", m{"domain": "d", "workflowId": "w:2", "workflowType": m{"name": "wf", "version": "1"}}, 400, "ValidationException"},
		{"StartWorkflowExecution", m{"domain": "d", "workflowId": "w3", "workflowType": m{"name": "wf", "version": "1"}, "tagList": []any{"1", "2", "3", "4", "5", "6"}}, 400, "ValidationException"},
		{"StartWorkflowExecution", m{"domain": "d", "workflowId": "w3", "workflowType": m{"name": "wf", "version": "1"}, "executionStartToCloseTimeout": "NONE"}, 400, "ValidationException"},
		{"SignalWorkflowExecution", m{"domain": "d", "workflowId": "none", "signalName": "s"}, 400, "UnknownResourceFault"},
		{"SignalWorkflowExecution", m{"domain": "d", "workflowId": "w1", "runId": "other", "signalName": "s"}, 400, "UnknownResourceFault"},
		{"TerminateWorkflowExecution", m{"domain": "d", "workflowId": "none"}, 400, "UnknownResourceFault"},
		{"ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}, "tagFilter": m{"tag": "a"}, "typeFilter": m{"name": "wf"}}, 400, "ValidationException"},
		{"ListClosedWorkflowExecutions", m{"domain": "d"}, 400, "ValidationException"},
		{"ListClosedWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}, "closeTimeFilter": m{"oldestDate": 1}}, 400, "ValidationException"},
		{"GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w1", "runId": "zzz"}}, 400, "UnknownResourceFault"},
		{"GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "other", "runId": run}}, 400, "UnknownResourceFault"},
		{"TagResource", m{"resourceArn": "arn:aws:swf::000000000000:/domain/missing", "tags": []any{m{"key": "a", "value": "b"}}}, 400, "UnknownResourceFault"},
		{"TagResource", m{"resourceArn": "arn:aws:swf::111111111111:/domain/d", "tags": []any{m{"key": "a", "value": "b"}}}, 400, "UnknownResourceFault"},
		{"TagResource", m{"resourceArn": "not-an-arn", "tags": []any{m{"key": "a", "value": "b"}}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "ScheduleLambdaFunction", "scheduleLambdaFunctionDecisionAttributes": m{"id": "l", "name": "f"}}}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "ScheduleActivityTask", "recordMarkerDecisionAttributes": m{"markerName": "x"}}}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "taskList": m{"name": "sticky"}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "CompleteWorkflowExecution"}, schedule}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "a:b", "version": "1"}, "activityId": "x"}}}}, 400, "ValidationException"},
		{"RespondActivityTaskCompleted", m{"taskToken": "unknown"}, 400, "UnknownResourceFault"},
		{"RespondDecisionTaskCompleted", m{"taskToken": "unknown"}, 400, "UnknownResourceFault"},
		// Naming rules of every identifier a request carries.
		{"RegisterDomain", m{"name": "x\x01y", "workflowExecutionRetentionPeriodInDays": "1"}, 400, "ValidationException"},
		{"RegisterWorkflowType", m{"domain": "d", "name": "n", "version": "1|2"}, 400, "ValidationException"},
		{"StartWorkflowExecution", m{"domain": "d", "workflowId": "w2", "workflowType": m{"name": "wf", "version": "1"}, "taskList": m{"name": "a/b"}}, 400, "ValidationException"},
		{"GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w:1", "runId": run}}, 400, "ValidationException"},
		{"StartWorkflowExecution", m{"domain": "missing", "workflowId": "w2", "workflowType": m{"name": "wf", "version": "1"}}, 400, "UnknownResourceFault"},
		// A resource ARN that is not a domain ARN, and a tag outside the documented characters.
		{"TagResource", m{"resourceArn": "arn:aws:swf:us-east-1", "tags": []any{m{"key": "a", "value": "b"}}}, 400, "ValidationException"},
		{"TagResource", m{"resourceArn": "arn:aws:swf::000000000000:domain/d", "tags": []any{m{"key": "a", "value": "b"}}}, 400, "ValidationException"},
		{"TagResource", m{"resourceArn": "arn:aws:swf::000000000000:/domain/d", "tags": []any{m{"key": "a", "value": "b!"}}}, 400, "ValidationException"},
		// Malformed decision attributes are refused before anything is recorded.
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "RecordMarker"}}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a|1"}}}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a1", "taskList": m{"name": "a:b"}}}}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a1", "scheduleToStartTimeout": "soon"}}}}, 400, "ValidationException"},
		{"RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a1", "taskPriority": "high"}}}}, 400, "ValidationException"},
		// A page token that does not decode is refused by every paged operation.
		{"ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}, "nextPageToken": "!!"}, 400, "ValidationException"},
		{"GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w1", "runId": run}, "nextPageToken": "!!"}, 400, "ValidationException"},
		{"PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "nextPageToken": "!!"}, 400, "ValidationException"},
	}
	for _, c := range cases {
		r := h.swf(c.op, c.in)
		if r.status != c.status || r.code() != c.code {
			t.Errorf("%s %v: got %d %s %s", c.op, c.in, r.status, r.code(), r.raw)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("a refused call changed state")
	}
	// The same token still completes after the refusals.
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": []any{schedule}})
	if got := h.swfEventTypes("w1", run); got[len(got)-1] != "ActivityTaskScheduled" {
		t.Fatalf("history %v", got)
	}
}

func TestSWFDeprecationRules(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.swfOK("DeprecateWorkflowType", m{"domain": "d", "workflowType": m{"name": "wf", "version": "1"}})
	expect(t, h.swf("DeprecateWorkflowType", m{"domain": "d", "workflowType": m{"name": "wf", "version": "1"}}), 400, "TypeDeprecatedFault")
	expect(t, h.swf("StartWorkflowExecution", m{"domain": "d", "workflowId": "w", "workflowType": m{"name": "wf", "version": "1"}}), 400, "TypeDeprecatedFault")
	desc := h.swfOK("DescribeWorkflowType", m{"domain": "d", "workflowType": m{"name": "wf", "version": "1"}})
	if desc.body["typeInfo"].(m)["status"] != "DEPRECATED" || desc.body["typeInfo"].(m)["deprecationDate"] == nil || desc.body["configuration"].(m)["defaultChildPolicy"] != "TERMINATE" {
		t.Fatalf("describe %v", desc.body)
	}
	h.swfOK("UndeprecateWorkflowType", m{"domain": "d", "workflowType": m{"name": "wf", "version": "1"}})
	h.swfStart("w")
	h.swfOK("DeprecateDomain", m{"name": "d"})
	expect(t, h.swf("DeprecateDomain", m{"name": "d"}), 400, "DomainDeprecatedFault")
	expect(t, h.swf("StartWorkflowExecution", m{"domain": "d", "workflowId": "w9", "workflowType": m{"name": "wf", "version": "1"}}), 400, "TypeDeprecatedFault")
	expect(t, h.swf("RegisterActivityType", m{"domain": "d", "name": "n", "version": "1"}), 400, "ValidationException")
	listed := h.swfOK("ListWorkflowTypes", m{"domain": "d", "registrationStatus": "DEPRECATED"})
	if len(listed.body["typeInfos"].([]any)) != 1 {
		t.Fatalf("a deprecated domain deprecates its types: %v", listed.body)
	}
	// Visibility still works and the existing execution keeps running.
	if n := h.swfOK("CountOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}}).body["count"].(json.Number).String(); n != "1" {
		t.Fatal(n)
	}
	h.swfOK("UndeprecateDomain", m{"name": "d"})
	h.swfOK("DeprecateActivityType", m{"domain": "d", "activityType": m{"name": "act", "version": "1"}})
	h.swfOK("DeleteActivityType", m{"domain": "d", "activityType": m{"name": "act", "version": "1"}})
	expect(t, h.swf("DescribeActivityType", m{"domain": "d", "activityType": m{"name": "act", "version": "1"}}), 400, "UnknownResourceFault")
}

func TestSWFDecisionOutcomes(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	run := h.swfStart("w1")
	tok := str(h.swfDecision("dl").body["taskToken"])
	// Signals arriving during a decision task make a close decision unhandled.
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "w1", "signalName": "go", "input": "x"})
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{m{"decisionType": "CompleteWorkflowExecution"}}})
	got := h.swfEventTypes("w1", run)
	if !sameStrings(got[len(got)-3:], []string{"DecisionTaskCompleted", "CompleteWorkflowExecutionFailed", "DecisionTaskScheduled"}) {
		t.Fatalf("history %v", got)
	}
	ev := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w1", "runId": run}, "reverseOrder": true})
	if ev.body["events"].([]any)[1].(m)["completeWorkflowExecutionFailedEventAttributes"].(m)["cause"] != "UNHANDLED_DECISION" {
		t.Fatalf("failure cause %v", ev.body["events"])
	}
	tok = str(h.swfDecision("dl").body["taskToken"])
	// Scheduling an unknown activity records the documented failure and wakes the decider.
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{
		m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "ghost", "version": "1"}, "activityId": "g"}}}})
	got = h.swfEventTypes("w1", run)
	if !sameStrings(got[len(got)-2:], []string{"ScheduleActivityTaskFailed", "DecisionTaskScheduled"}) {
		t.Fatalf("history %v", got)
	}
	tok = str(h.swfDecision("dl").body["taskToken"])
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{
		m{"decisionType": "FailWorkflowExecution", "failWorkflowExecutionDecisionAttributes": m{"reason": "r", "details": "d"}}}})
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w1", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "FAILED" {
		t.Fatal("not failed")
	}
	// Cancel request, then cancel decision.
	run = h.swfStart("w2")
	h.swfOK("RequestCancelWorkflowExecution", m{"domain": "d", "workflowId": "w2"})
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w2", "runId": run}}).body["executionInfo"].(m)["cancelRequested"] != true {
		t.Fatal("cancel not recorded")
	}
	tok = str(h.swfDecision("dl").body["taskToken"])
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{m{"decisionType": "CancelWorkflowExecution", "cancelWorkflowExecutionDecisionAttributes": m{"details": "bye"}}}})
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w2", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "CANCELED" {
		t.Fatal("not canceled")
	}
	// Termination closes at once and drops tasks.
	run = h.swfStart("w3")
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "w3", "reason": "stop", "details": "x"})
	if h.swfDecision("dl").body["taskToken"] != "" {
		t.Fatal("task of a terminated execution was served")
	}
	expect(t, h.swf("SignalWorkflowExecution", m{"domain": "d", "workflowId": "w3", "signalName": "s"}), 400, "UnknownResourceFault")
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w3", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "TERMINATED" {
		t.Fatal("not terminated")
	}
	// Activity failure and cancellation return to the decider.
	h.swfStart("w4")
	tok = str(h.swfDecision("dl").body["taskToken"])
	sched := func(id string) m {
		return m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": id}}
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{sched("x"), sched("x"), sched("y")}})
	events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w4", "runId": h.runOf("w4")}}).body["events"].([]any)
	var names []string
	for _, e := range events {
		names = append(names, str(e.(m)["eventType"]))
	}
	if !sameStrings(names[4:], []string{"ActivityTaskScheduled", "ScheduleActivityTaskFailed", "ActivityTaskScheduled", "DecisionTaskScheduled"}) {
		t.Fatalf("history %v", names)
	}
	a1 := h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}})
	a2 := h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}})
	h.swfOK("RespondActivityTaskFailed", m{"taskToken": a1.body["taskToken"], "reason": "bad", "details": "why"})
	h.swfOK("RespondActivityTaskCanceled", m{"taskToken": a2.body["taskToken"], "details": "c"})
	names = h.swfEventTypes("w4", h.runOf("w4"))
	if joined := "," + strings.Join(names, ",") + ","; strings.Count(joined, ",ActivityTaskFailed,")+strings.Count(joined, ",ActivityTaskCanceled,") != 2 {
		t.Fatalf("history %v", names)
	}
}

func (h *harness) runOf(id string) string {
	var run string
	if err := h.db.QueryRow(`SELECT run_id FROM swf_executions WHERE workflow_id=? ORDER BY start_ms DESC, rowid DESC LIMIT 1`, id).Scan(&run); err != nil {
		h.t.Fatal(err)
	}
	return run
}

func TestSWFTimeoutsAreSettledOnAccess(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "10")
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "short", "version": "1", "defaultTaskList": m{"name": "sl"}, "defaultExecutionStartToCloseTimeout": "100",
		"defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "ABANDON"})
	start := func(id string) string {
		return str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": id, "workflowType": m{"name": "short", "version": "1"}}).body["runId"])
	}
	// A decision task that is started and never answered times out and is rescheduled.
	run := start("a")
	h.swfDecision("sl")
	h.now = h.now.Add(11 * time.Second)
	if h.swfOK("CountPendingDecisionTasks", m{"domain": "d", "taskList": m{"name": "sl"}}).body["count"].(json.Number).String() != "1" {
		t.Fatal("decision task was not rescheduled")
	}
	got := h.swfEventTypes("a", run)
	if !sameStrings(got[len(got)-2:], []string{"DecisionTaskTimedOut", "DecisionTaskScheduled"}) {
		t.Fatalf("history %v", got)
	}
	// The execution timeout closes it with the documented event, at its deadline.
	h.now = h.now.Add(200 * time.Second)
	closed := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "a", "runId": run}})
	if closed.body["executionInfo"].(m)["closeStatus"] != "TIMED_OUT" {
		t.Fatalf("not timed out %v", closed.body)
	}
	ev := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "a", "runId": run}, "reverseOrder": true}).body["events"].([]any)
	if ev[0].(m)["eventType"] != "WorkflowExecutionTimedOut" || ev[0].(m)["workflowExecutionTimedOutEventAttributes"].(m)["childPolicy"] != "ABANDON" {
		t.Fatalf("timeout event %v", ev[0])
	}
	if h.swfDecision("sl").body["taskToken"] != "" {
		t.Fatal("a timed out execution still has a task")
	}
	// Activity timeouts: schedule-to-start, then heartbeat after a heartbeat extends the deadline.
	run = str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": "b", "workflowType": m{"name": "wf", "version": "1"}}).body["runId"])
	tok := str(h.swfDecision("dl").body["taskToken"])
	sched := m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "x",
		"scheduleToStartTimeout": "5", "taskList": m{"name": "zz"}}}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{sched}})
	h.now = h.now.Add(6 * time.Second)
	if h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "zz"}}).body["taskToken"] != "" {
		t.Fatal("expired activity task was served")
	}
	got = h.swfEventTypes("b", run)
	if !sameStrings(got[len(got)-2:], []string{"ActivityTaskTimedOut", "DecisionTaskScheduled"}) {
		t.Fatalf("history %v", got)
	}
	tok = str(h.swfDecision("dl").body["taskToken"])
	sched["scheduleActivityTaskDecisionAttributes"].(m)["activityId"] = "y"
	sched["scheduleActivityTaskDecisionAttributes"].(m)["scheduleToStartTimeout"] = "100"
	sched["scheduleActivityTaskDecisionAttributes"].(m)["startToCloseTimeout"] = "NONE"
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{sched}})
	a := h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "zz"}})
	for i := 0; i < 3; i++ {
		h.now = h.now.Add(15 * time.Second)
		h.swfOK("RecordActivityTaskHeartbeat", m{"taskToken": a.body["taskToken"], "details": fmt.Sprint(i)})
	}
	h.now = h.now.Add(21 * time.Second)
	expect(t, h.swf("RespondActivityTaskCompleted", m{"taskToken": a.body["taskToken"]}), 400, "UnknownResourceFault")
	events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "b", "runId": run}, "reverseOrder": true}).body["events"].([]any)
	timed := events[1].(m)
	if timed["eventType"] != "ActivityTaskTimedOut" || timed["activityTaskTimedOutEventAttributes"].(m)["timeoutType"] != "HEARTBEAT" || timed["activityTaskTimedOutEventAttributes"].(m)["details"] != "2" {
		t.Fatalf("heartbeat timeout %v", timed)
	}
}

func TestSWFRetentionRemovesClosedExecutions(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "2")
	run := h.swfStart("w")
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "w"})
	h.now = h.now.Add(47 * time.Hour)
	h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}})
	h.now = h.now.Add(2 * time.Hour)
	expect(t, h.swf("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}), 400, "UnknownResourceFault")
	var events int
	_ = h.db.QueryRow(`SELECT COUNT(*) FROM swf_events`).Scan(&events)
	if events != 0 {
		t.Fatalf("history of a purged execution remains: %d", events)
	}
	// NONE and 0 keep nothing once closed.
	h.swfOK("RegisterDomain", m{"name": "none", "workflowExecutionRetentionPeriodInDays": "NONE"})
	h.swfOK("RegisterWorkflowType", m{"domain": "none", "name": "wf", "version": "1", "defaultTaskList": m{"name": "dl"}, "defaultExecutionStartToCloseTimeout": "10", "defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "ABANDON"})
	run = str(h.swfOK("StartWorkflowExecution", m{"domain": "none", "workflowId": "w", "workflowType": m{"name": "wf", "version": "1"}}).body["runId"])
	h.swfOK("TerminateWorkflowExecution", m{"domain": "none", "workflowId": "w"})
	expect(t, h.swf("DescribeWorkflowExecution", m{"domain": "none", "execution": m{"workflowId": "w", "runId": run}}), 400, "UnknownResourceFault")
	if n := h.swfOK("CountClosedWorkflowExecutions", m{"domain": "none", "startTimeFilter": m{"oldestDate": 1}}).body["count"].(json.Number).String(); n != "0" {
		t.Fatal(n)
	}
}

func TestSWFStateSurvivesRestartAndRegionsAreIsolated(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "3")
	run := h.swfStart("w")
	tok := str(h.swfDecision("dl").body["taskToken"])
	// Another Region has no domain, no task and can not use the token.
	expect(t, h.swfIn("ap-northeast-1", "DescribeDomain", m{"name": "d"}), 400, "UnknownResourceFault")
	expect(t, h.swfIn("ap-northeast-1", "RespondDecisionTaskCompleted", m{"taskToken": tok}), 400, "UnknownResourceFault")
	h.swfIn("ap-northeast-1", "RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "1"})
	if n := h.swfIn("ap-northeast-1", "ListDomains", m{"registrationStatus": "REGISTERED"}).body["domainInfos"].([]any); len(n) != 1 {
		t.Fatal(n)
	}
	expect(t, h.swfIn("ap-northeast-1", "GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}), 400, "UnknownResourceFault")
	reopened, err := New(h.db, h.engine.cfg, []*Service{simpleWorkflow})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{m{"decisionType": "CompleteWorkflowExecution"}}})
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "COMPLETED" {
		t.Fatal("state lost across restart")
	}
	var rows int
	_ = h.db.QueryRow(`SELECT COUNT(*) FROM aws_catalog_resources WHERE service='swf'`).Scan(&rows)
	if rows != 0 {
		t.Fatal("SWF must not write shared catalog rows")
	}
}

func TestSWFAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "3")
	run := h.swfStart("w")
	tok := str(h.swfDecision("dl").body["taskToken"])
	dom := "arn:aws:swf::000000000000:/domain/"
	for _, c := range []struct {
		op string
		in m
	}{
		{"DescribeDomain", m{"name": "d"}}, {"DescribeDomain", m{"name": "ghost"}}, {"RegisterDomain", m{"name": "n", "workflowExecutionRetentionPeriodInDays": "1"}},
		{"DeprecateDomain", m{"name": "d"}}, {"StartWorkflowExecution", m{"domain": "d", "workflowId": "x", "workflowType": m{"name": "wf", "version": "1"}}},
		{"TerminateWorkflowExecution", m{"domain": "d", "workflowId": "w"}}, {"TerminateWorkflowExecution", m{"domain": "ghost", "workflowId": "w"}},
		{"RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{}}}, {"RespondActivityTaskCompleted", m{"taskToken": "nonsense"}},
		{"GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}},
		{"ListDomains", m{"registrationStatus": "REGISTERED"}}, {"TagResource", m{"resourceArn": dom + "d", "tags": []any{m{"key": "a", "value": "b"}}}},
	} {
		h.policy.deny["swf:"+c.op] = true
		r := h.swf(c.op, c.in)
		if r.status != 400 || r.code() != "OperationNotPermittedFault" {
			t.Errorf("%s: %d %s", c.op, r.status, r.raw)
		}
		delete(h.policy.deny, "swf:"+c.op)
	}
	// Denial scoped to one domain and a wildcard-only denial for unknown tokens.
	h.policy.deny["swf:DescribeDomain "+dom+"d"] = true
	expect(t, h.swf("DescribeDomain", m{"name": "d"}), 400, "OperationNotPermittedFault")
	h.swfOK("RegisterDomain", m{"name": "other", "workflowExecutionRetentionPeriodInDays": "1"})
	h.swfOK("DescribeDomain", m{"name": "other"})
	delete(h.policy.deny, "swf:DescribeDomain "+dom+"d")
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["executionInfo"].(m)["executionStatus"] != "OPEN" {
		t.Fatal("denied calls changed state")
	}
	h.policy.deny["swf:RespondDecisionTaskCompleted "+dom+"*"] = true
	expect(t, h.swf("RespondDecisionTaskCompleted", m{"taskToken": "nonsense"}), 400, "OperationNotPermittedFault")
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{}})
	h.policy.err = fmt.Errorf("policy store offline")
	expect(t, h.swf("DescribeDomain", m{"name": "d"}), 500, "")
}

func TestSWFPaginationTokens(t *testing.T) {
	h := swfHarness(t)
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		h.swfOK("RegisterDomain", m{"name": n, "workflowExecutionRetentionPeriodInDays": "1"})
	}
	h.swfOK("DeprecateDomain", m{"name": "e"})
	var seen []string
	token := ""
	for pages := 0; ; pages++ {
		in := m{"registrationStatus": "REGISTERED", "maximumPageSize": 3}
		if token != "" {
			in["nextPageToken"] = token
		}
		r := h.swfOK("ListDomains", in)
		for _, d := range r.body["domainInfos"].([]any) {
			seen = append(seen, str(d.(m)["name"]))
		}
		token = str(r.body["nextPageToken"])
		if token == "" {
			if pages != 1 {
				t.Fatalf("pages %d", pages)
			}
			break
		}
		// The token is bound to the operation, Region and filters.
		expect(t, h.swf("ListDomains", m{"registrationStatus": "DEPRECATED", "nextPageToken": token}), 400, "ValidationException")
		expect(t, h.swfIn("ap-northeast-1", "ListDomains", m{"registrationStatus": "REGISTERED", "nextPageToken": token}), 400, "ValidationException")
		expect(t, h.swf("ListWorkflowTypes", m{"domain": "a", "registrationStatus": "REGISTERED", "nextPageToken": token}), 400, "ValidationException")
	}
	if strings.Join(seen, "") != "abcd" {
		t.Fatalf("seen %v", seen)
	}
	rev := h.swfOK("ListDomains", m{"registrationStatus": "REGISTERED", "reverseOrder": true, "maximumPageSize": 2})
	if rev.body["domainInfos"].([]any)[0].(m)["name"] != "d" {
		t.Fatalf("reverse %v", rev.body)
	}
	expect(t, h.swf("ListDomains", m{"registrationStatus": "REGISTERED", "nextPageToken": "!!"}), 400, "ValidationException")
	token = str(rev.body["nextPageToken"])
	h.now = h.now.Add(25 * time.Hour)
	r := h.swf("ListDomains", m{"registrationStatus": "REGISTERED", "reverseOrder": true, "maximumPageSize": 2, "nextPageToken": token})
	if r.status != 400 || !strings.Contains(r.raw, "exceeded its maximum lifetime") {
		t.Fatalf("expired token: %s", r.raw)
	}
}

func TestSWFHistoryPagesAndDecisionTaskPages(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	run := h.swfStart("w")
	for i := 0; i < 4; i++ {
		h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "w", "signalName": fmt.Sprint("s", i)})
	}
	first := h.swfOK("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "maximumPageSize": 2})
	if len(first.body["events"].([]any)) != 2 || first.body["nextPageToken"] == nil {
		t.Fatalf("first page %v", first.body)
	}
	tok := str(first.body["taskToken"])
	var ids []string
	next := str(first.body["nextPageToken"])
	for _, e := range first.body["events"].([]any) {
		ids = append(ids, e.(m)["eventId"].(json.Number).String())
	}
	for next != "" {
		r := h.swfOK("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "maximumPageSize": 2, "nextPageToken": next})
		if r.body["taskToken"] != tok {
			t.Fatalf("continuation must return the same task: %v", r.body)
		}
		for _, e := range r.body["events"].([]any) {
			ids = append(ids, e.(m)["eventId"].(json.Number).String())
		}
		next = str(r.body["nextPageToken"])
	}
	if strings.Join(ids, ",") != "1,2,3,4,5,6,7" {
		t.Fatalf("events %v", ids)
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{}})
	expect(t, h.swf("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "nextPageToken": str(first.body["nextPageToken"]), "maximumPageSize": 2}), 400, "UnknownResourceFault")
	page := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}, "maximumPageSize": 4})
	rest := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}, "maximumPageSize": 4, "nextPageToken": page.body["nextPageToken"]})
	if len(page.body["events"].([]any)) != 4 || len(rest.body["events"].([]any)) != 4 || rest.body["nextPageToken"] != nil {
		t.Fatalf("history pages %d %d", len(page.body["events"].([]any)), len(rest.body["events"].([]any)))
	}
}

func TestSWFVisibilityFiltersAndOrder(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "30")
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "wf", "version": "2", "defaultTaskList": m{"name": "dl"}, "defaultExecutionStartToCloseTimeout": "3600", "defaultTaskStartToCloseTimeout": "30", "defaultChildPolicy": "ABANDON"})
	for i, v := range []string{"1", "2", "1"} {
		h.now = h.now.Add(time.Minute)
		h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": fmt.Sprint("w", i), "workflowType": m{"name": "wf", "version": v}, "tagList": []any{fmt.Sprint("tag", i%2)}})
	}
	names := func(r reply) string {
		var out []string
		for _, e := range r.body["executionInfos"].([]any) {
			out = append(out, str(e.(m)["execution"].(m)["workflowId"]))
		}
		return strings.Join(out, ",")
	}
	since := m{"oldestDate": h.now.Add(-time.Hour).Unix()}
	if got := names(h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": since})); got != "w2,w1,w0" {
		t.Fatalf("newest first: %s", got)
	}
	if got := names(h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": since, "reverseOrder": true})); got != "w0,w1,w2" {
		t.Fatalf("reverse: %s", got)
	}
	if got := names(h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": since, "typeFilter": m{"name": "wf", "version": "1"}})); got != "w2,w0" {
		t.Fatalf("type: %s", got)
	}
	if got := names(h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": since, "tagFilter": m{"tag": "tag1"}})); got != "w1" {
		t.Fatalf("tag: %s", got)
	}
	if got := names(h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": since, "executionFilter": m{"workflowId": "w0"}})); got != "w0" {
		t.Fatalf("id: %s", got)
	}
	if got := names(h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": since["oldestDate"], "latestDate": h.now.Add(-90 * time.Second).Unix()}})); got != "w0" {
		t.Fatalf("window: %s", got)
	}
	page := h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": since, "maximumPageSize": 2})
	rest := h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": since, "maximumPageSize": 2, "nextPageToken": page.body["nextPageToken"]})
	if names(page) != "w2,w1" || names(rest) != "w0" || rest.body["nextPageToken"] != nil {
		t.Fatalf("pages %s | %s", names(page), names(rest))
	}
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "w1"})
	if got := names(h.swfOK("ListClosedWorkflowExecutions", m{"domain": "d", "closeTimeFilter": since, "closeStatusFilter": m{"status": "TERMINATED"}})); got != "w1" {
		t.Fatalf("closed: %s", got)
	}
}

func TestSWFTagsOnDomains(t *testing.T) {
	h := swfHarness(t)
	h.swfOK("RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "1", "tags": []any{m{"key": "env", "value": "dev"}}})
	arn := "arn:aws:swf::000000000000:/domain/d"
	h.swfOK("TagResource", m{"resourceArn": arn, "tags": []any{m{"key": "team", "value": "a b"}, m{"key": "env", "value": "prod"}}})
	tags := h.swfOK("ListTagsForResource", m{"resourceArn": arn}).body["tags"].([]any)
	if len(tags) != 2 || tags[0].(m)["key"] != "env" || tags[0].(m)["value"] != "prod" {
		t.Fatalf("tags %v", tags)
	}
	h.swfOK("UntagResource", m{"resourceArn": arn, "tagKeys": []any{"env", "missing"}})
	if len(h.swfOK("ListTagsForResource", m{"resourceArn": arn}).body["tags"].([]any)) != 1 {
		t.Fatal("untag")
	}
	var many []any
	for i := 0; i < 51; i++ {
		many = append(many, m{"key": fmt.Sprint("k", i), "value": ""})
	}
	expect(t, h.swf("TagResource", m{"resourceArn": arn, "tags": many[:50]}), 400, "TooManyTagsFault")
	expect(t, h.swf("RegisterDomain", m{"name": "x", "workflowExecutionRetentionPeriodInDays": "1", "tags": many}), 400, "TooManyTagsFault")
	if len(h.swfOK("ListTagsForResource", m{"resourceArn": arn}).body["tags"].([]any)) != 1 {
		t.Fatal("a refused tag call changed state")
	}
	expect(t, h.swf("DescribeDomain", m{"name": "x"}), 400, "UnknownResourceFault")
}

func TestSWFConcurrentStartsAndPolls(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[string]int{}
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.swf("StartWorkflowExecution", m{"domain": "d", "workflowId": "same", "workflowType": m{"name": "wf", "version": "1"}})
			mu.Lock()
			codes[fmt.Sprint(r.status, r.code())]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes["200"] != 1 || codes["400WorkflowExecutionAlreadyStartedFault"] != 11 || len(codes) != 2 {
		t.Fatalf("starts %v", codes)
	}
	for i := 0; i < 8; i++ {
		h.swfStart(fmt.Sprint("p", i))
	}
	tokens := map[string]int{}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.swf("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}})
			mu.Lock()
			tokens[fmt.Sprint(r.status)+fmt.Sprint(str(r.body["taskToken"]) != "")]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if tokens["200true"] != 9 || tokens["200false"] != 7 || len(tokens) != 2 {
		t.Fatalf("polls %v", tokens)
	}
	var started, distinct int
	_ = h.db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT token) FROM swf_tasks WHERE started_event>0`).Scan(&started, &distinct)
	if started != 9 || distinct != 9 {
		t.Fatalf("started %d distinct %d", started, distinct)
	}
}

func TestSWFDamagedRowsFailClosed(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	inject(t, h.db, `UPDATE swf_domains SET tags='not json'`)
	r := h.swf("DescribeDomain", m{"name": "d"})
	expect(t, r, 500, "")
	var tags string
	_ = h.db.QueryRow(`SELECT tags FROM swf_domains`).Scan(&tags)
	if tags != "not json" {
		t.Fatal("the damaged row was rewritten")
	}
	for _, c := range []struct {
		name, damage, op, read string
		in                     func(run string) m
	}{
		{"execution tags", `UPDATE swf_executions SET tags='not json'`, "DescribeWorkflowExecution", `SELECT tags FROM swf_executions`,
			func(run string) m { return m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}} }},
		{"execution configuration", `UPDATE swf_executions SET config='null'`, "DescribeWorkflowExecution", `SELECT config FROM swf_executions`,
			func(run string) m { return m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}} }},
		{"type configuration", `UPDATE swf_types SET config='not json' WHERE name='wf'`, "DescribeWorkflowType", `SELECT config FROM swf_types WHERE name='wf'`,
			func(string) m { return m{"domain": "d", "workflowType": m{"name": "wf", "version": "1"}} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := swfHarness(t)
			swfSetup(h, "1")
			run := h.swfStart("w")
			inject(t, h.db, c.damage)
			var before, after string
			_ = h.db.QueryRow(c.read).Scan(&before)
			expect(t, h.swf(c.op, c.in(run)), 500, "")
			_ = h.db.QueryRow(c.read).Scan(&after)
			if after != before {
				t.Fatalf("the damaged row was rewritten: %q", after)
			}
		})
	}
}

func TestSWFPriorityOrdersDecisionTasks(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	a := h.swfStart("low")
	h.now = h.now.Add(time.Second)
	b := str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": "high", "workflowType": m{"name": "wf", "version": "1"}, "taskPriority": "10"}).body["runId"])
	first := h.swfDecision("dl")
	if first.body["workflowExecution"].(m)["runId"] != b {
		t.Fatalf("higher priority first: %v", first.body["workflowExecution"])
	}
	if second := h.swfDecision("dl"); second.body["workflowExecution"].(m)["runId"] != a {
		t.Fatalf("then the older task: %v", second.body["workflowExecution"])
	}
}

func TestSWFEveryOfficialOperationIsBound(t *testing.T) {
	h := swfHarness(t)
	b := h.binding("swf")
	if len(b.model.Operations) != 39 || len(b.ops) != 39 {
		t.Fatalf("bound %d of %d", len(b.ops), len(b.model.Operations))
	}
	expect(t, h.swf("NotAnOperation", m{}), 400, "")
}

func TestSWFWritesAreAtomicUnderStorageFaults(t *testing.T) {
	build := func(t *testing.T, db *sql.DB) func(op string, input map[string]any) (map[string]any, error) {
		now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{simpleWorkflow})
		if err != nil {
			t.Fatal(err)
		}
		b := e.bindings[0]
		return func(op string, input map[string]any) (map[string]any, error) {
			return (&request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
		}
	}
	prepare := func(t *testing.T, call func(string, map[string]any) (map[string]any, error)) {
		for _, step := range []struct {
			op string
			in map[string]any
		}{
			{"RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "5"}},
			{"RegisterWorkflowType", m{"domain": "d", "name": "wf", "version": "1", "defaultTaskList": m{"name": "dl"}, "defaultExecutionStartToCloseTimeout": "100", "defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "ABANDON"}},
			{"RegisterActivityType", m{"domain": "d", "name": "act", "version": "1", "defaultTaskList": m{"name": "al"}, "defaultTaskScheduleToCloseTimeout": "100", "defaultTaskScheduleToStartTimeout": "100", "defaultTaskStartToCloseTimeout": "100"}},
		} {
			if _, err := call(step.op, step.in); err != nil {
				t.Fatal(step.op, err)
			}
		}
	}
	start := m{"domain": "d", "workflowId": "w", "workflowType": m{"name": "wf", "version": "1"}}
	for _, c := range []struct {
		name string
		prep func(t *testing.T, call func(string, map[string]any) (map[string]any, error)) map[string]any
		op   string
	}{
		{"register domain", func(t *testing.T, call func(string, map[string]any) (map[string]any, error)) map[string]any {
			return m{"name": "n", "workflowExecutionRetentionPeriodInDays": "1", "tags": []any{m{"key": "a", "value": "b"}}}
		}, "RegisterDomain"},
		{"start execution", func(t *testing.T, call func(string, map[string]any) (map[string]any, error)) map[string]any {
			prepare(t, call)
			return start
		}, "StartWorkflowExecution"},
		{"complete decision task", func(t *testing.T, call func(string, map[string]any) (map[string]any, error)) map[string]any {
			prepare(t, call)
			if _, err := call("StartWorkflowExecution", start); err != nil {
				t.Fatal(err)
			}
			task, err := call("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}})
			if err != nil {
				t.Fatal(err)
			}
			return m{"taskToken": task["taskToken"], "executionContext": "c", "decisions": []any{
				m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a"}},
				m{"decisionType": "RecordMarker", "recordMarkerDecisionAttributes": m{"markerName": "x"}}}}
		}, "RespondDecisionTaskCompleted"},
		{"terminate", func(t *testing.T, call func(string, map[string]any) (map[string]any, error)) map[string]any {
			prepare(t, call)
			if _, err := call("StartWorkflowExecution", start); err != nil {
				t.Fatal(err)
			}
			return m{"domain": "d", "workflowId": "w", "reason": "r"}
		}, "TerminateWorkflowExecution"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				call := build(t, db)
				input := c.prep(t, call)
				return func(context.Context) error { _, err := call(c.op, input); return err }
			})
		})
	}
}

func TestSWFDeadlinesRepeatAcrossPeriodsAndSurviveRestart(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "short", "version": "1", "defaultTaskList": m{"name": "sl"}, "defaultExecutionStartToCloseTimeout": "1000",
		"defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "ABANDON"})
	run := str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": "a", "workflowType": m{"name": "short", "version": "1"}}).body["runId"])
	for period := 0; period < 3; period++ {
		task := h.swfOK("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "sl"}})
		if task.body["taskToken"] == "" {
			t.Fatalf("period %d: no rescheduled decision task", period)
		}
		h.now = h.now.Add(11 * time.Second)
		if period == 1 {
			reopened, err := New(h.db, h.engine.cfg, []*Service{simpleWorkflow})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = reopened
		}
		expect(t, h.swf("RespondDecisionTaskCompleted", m{"taskToken": task.body["taskToken"]}), 400, "UnknownResourceFault")
	}
	count := 0
	for _, typ := range h.swfEventTypes("a", run) {
		if typ == "DecisionTaskTimedOut" {
			count++
		}
	}
	if count != 3 {
		t.Fatalf("expected one timeout per period, got %d", count)
	}
	h.now = h.now.Add(2000 * time.Second)
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "a", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "TIMED_OUT" {
		t.Fatal("the execution timeout did not apply after repeated task periods")
	}
}

func TestSWFDeniedDecisionsRecordOperationNotPermitted(t *testing.T) {
	sched := m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a"}}
	marker := m{"decisionType": "RecordMarker", "recordMarkerDecisionAttributes": m{"markerName": "mk"}}
	for _, c := range []struct {
		decision m
		action   string
		failed   string
	}{
		{sched, "ScheduleActivityTask", "ScheduleActivityTaskFailed"},
		{marker, "RecordMarker", "RecordMarkerFailed"},
		{m{"decisionType": "CompleteWorkflowExecution"}, "CompleteWorkflowExecution", "CompleteWorkflowExecutionFailed"},
		{m{"decisionType": "FailWorkflowExecution"}, "FailWorkflowExecution", "FailWorkflowExecutionFailed"},
		{m{"decisionType": "CancelWorkflowExecution"}, "CancelWorkflowExecution", "CancelWorkflowExecutionFailed"},
	} {
		t.Run(c.action, func(t *testing.T) {
			h := swfHarness(t)
			swfSetup(h, "1")
			run := h.swfStart("w")
			tok := str(h.swfDecision("dl").body["taskToken"])
			// The decision action is denied while the response action stays allowed.
			h.policy.deny["swf:"+c.action] = true
			h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{c.decision}})
			delete(h.policy.deny, "swf:"+c.action)
			events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}, "reverseOrder": true}).body["events"].([]any)
			if events[1].(m)["eventType"] != c.failed || events[0].(m)["eventType"] != "DecisionTaskScheduled" {
				t.Fatalf("history tail %v", events[:2])
			}
			key := string(c.failed[0]|0x20) + c.failed[1:] + "EventAttributes"
			if events[1].(m)[key].(m)["cause"] != "OPERATION_NOT_PERMITTED" {
				t.Fatalf("cause %v", events[1])
			}
			detail := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body
			if detail["executionInfo"].(m)["executionStatus"] != "OPEN" || detail["openCounts"].(m)["openActivityTasks"].(json.Number).String() != "0" {
				t.Fatalf("a refused decision took effect: %v", detail)
			}
			// The same decision runs once the action is allowed.
			tok = str(h.swfDecision("dl").body["taskToken"])
			h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{c.decision}})
			after := h.swfEventTypes("w", run)
			if after[len(after)-1] == c.failed || after[len(after)-1] == "DecisionTaskCompleted" {
				t.Fatalf("allowed decision did not run: %v", after)
			}
		})
	}
}

func TestSWFAuthorizesBothDomainARNForms(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.policy.deny["swf:DescribeDomain arn:aws:swf:us-east-1:000000000000:/domain/d"] = true
	expect(t, h.swf("DescribeDomain", m{"name": "d"}), 400, "OperationNotPermittedFault")
	delete(h.policy.deny, "swf:DescribeDomain arn:aws:swf:us-east-1:000000000000:/domain/d")
	h.policy.deny["swf:DescribeDomain arn:aws:swf::000000000000:/domain/d"] = true
	expect(t, h.swf("DescribeDomain", m{"name": "d"}), 400, "OperationNotPermittedFault")
	delete(h.policy.deny, "swf:DescribeDomain arn:aws:swf::000000000000:/domain/d")
	// A Region-qualified ARN of the request's Region names the domain; another Region's does not.
	h.swfOK("TagResource", m{"resourceArn": "arn:aws:swf:us-east-1:000000000000:/domain/d", "tags": []any{m{"key": "a", "value": "b"}}})
	expect(t, h.swf("TagResource", m{"resourceArn": "arn:aws:swf:ap-northeast-1:000000000000:/domain/d", "tags": []any{m{"key": "a", "value": "b"}}}), 400, "UnknownResourceFault")
}

func TestSWFEventLimitTerminatesOnlyThatExecution(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	run := h.swfStart("big")
	other := h.swfStart("small")
	inject(t, h.db, fmt.Sprintf(`UPDATE swf_executions SET next_event=%d WHERE run_id='%s'`, swfMaxEvents-1, run))
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "big", "signalName": "last-but-one"})
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "big", "signalName": "one-too-many"})
	detail := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "big", "runId": run}})
	if detail.body["executionInfo"].(m)["closeStatus"] != "TERMINATED" {
		t.Fatalf("not terminated: %v", detail.body)
	}
	events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "big", "runId": run}, "reverseOrder": true}).body["events"].([]any)
	last := events[0].(m)
	if last["eventId"].(json.Number).String() != fmt.Sprint(swfMaxEvents) || last["workflowExecutionTerminatedEventAttributes"].(m)["cause"] != "EVENT_LIMIT_EXCEEDED" {
		t.Fatalf("limit event %v", last)
	}
	// Nothing else in the domain is affected.
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "small", "signalName": "ok"})
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "small"})
	h.swfStart("fresh")
	h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}})
	if h.swfDecision("dl").body["taskToken"] == "" {
		t.Fatal("polls stopped working")
	}
	expect(t, h.swf("SignalWorkflowExecution", m{"domain": "d", "workflowId": "big", "signalName": "s"}), 400, "UnknownResourceFault")
	_ = other
}

func TestSWFEventLimitDuringTimeoutSettlementDoesNotBreakTheDomain(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "short", "version": "1", "defaultTaskList": m{"name": "sl"}, "defaultExecutionStartToCloseTimeout": "100",
		"defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "ABANDON"})
	run := str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": "a", "workflowType": m{"name": "short", "version": "1"}}).body["runId"])
	h.swfOK("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "sl"}})
	inject(t, h.db, fmt.Sprintf(`UPDATE swf_executions SET next_event=%d WHERE run_id='%s'`, swfMaxEvents, run))
	h.now = h.now.Add(11 * time.Second)
	h.swfOK("ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 1}})
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "a", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "TERMINATED" {
		t.Fatal("the execution at the limit was not terminated")
	}
	h.swfStart("b")
}

func swfRealPolicy(t *testing.T, h *harness, statements ...map[string]any) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": statements})
	p, err := core.ParsePolicy(b)
	if err != nil {
		t.Fatal(err)
	}
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		return core.Evaluate(p, action, resource), nil
	}
}

func TestSWFDomainARNForms(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.swfIn("ap-northeast-1", "RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "1"})
	allow := func(resource ...string) map[string]any {
		return map[string]any{"Effect": "Allow", "Action": "swf:*", "Resource": resource}
	}
	deny := func(resource string) map[string]any {
		return map[string]any{"Effect": "Deny", "Action": "swf:*", "Resource": resource}
	}
	regionless, us, ap := "arn:aws:swf::000000000000:/domain/d", "arn:aws:swf:us-east-1:000000000000:/domain/d", "arn:aws:swf:ap-northeast-1:000000000000:/domain/d"
	describe := func(region string) reply { return h.swfIn(region, "DescribeDomain", m{"name": "d"}) }
	t.Run("a Region form grants only that Region", func(t *testing.T) {
		swfRealPolicy(t, h, allow("arn:aws:swf:us-east-1:000000000000:/domain/*"))
		expect(t, describe("us-east-1"), 200, "")
		expect(t, describe("ap-northeast-1"), 400, "OperationNotPermittedFault")
	})
	t.Run("the Region-less form grants every Region", func(t *testing.T) {
		swfRealPolicy(t, h, allow(regionless))
		expect(t, describe("us-east-1"), 200, "")
		expect(t, describe("ap-northeast-1"), 200, "")
	})
	t.Run("an explicit deny on either form beats an allow on the other", func(t *testing.T) {
		swfRealPolicy(t, h, allow(regionless), deny(us))
		expect(t, describe("us-east-1"), 400, "OperationNotPermittedFault")
		expect(t, describe("ap-northeast-1"), 200, "")
		swfRealPolicy(t, h, allow(us), deny(regionless))
		expect(t, describe("us-east-1"), 400, "OperationNotPermittedFault")
		swfRealPolicy(t, h, allow("*"), deny(ap))
		expect(t, describe("ap-northeast-1"), 400, "OperationNotPermittedFault")
		expect(t, describe("us-east-1"), 200, "")
	})
	t.Run("an allow on the ARN that DescribeDomain returns grants", func(t *testing.T) {
		swfRealPolicy(t, h, allow("*"))
		arn := str(describe("us-east-1").body["domainInfo"].(m)["arn"])
		swfRealPolicy(t, h, allow(arn))
		expect(t, describe("us-east-1"), 200, "")
		expect(t, h.swf("ListTagsForResource", m{"resourceArn": arn}), 200, "")
	})
	t.Run("the ListDomains form grants ListDomains only and a deny still wins", func(t *testing.T) {
		model := "arn:aws:swf::000000000000:domain/*"
		swfRealPolicy(t, h, allow(model))
		expect(t, h.swf("ListDomains", m{"registrationStatus": "REGISTERED"}), 200, "")
		expect(t, describe("us-east-1"), 400, "OperationNotPermittedFault")
		swfRealPolicy(t, h, allow(model), deny("arn:aws:swf::000000000000:/domain/*"))
		expect(t, h.swf("ListDomains", m{"registrationStatus": "REGISTERED"}), 400, "OperationNotPermittedFault")
		swfRealPolicy(t, h, allow("arn:aws:swf::000000000000:/domain/*"))
		expect(t, h.swf("ListDomains", m{"registrationStatus": "REGISTERED"}), 200, "")
	})
	t.Run("a deny of ListDomains on the model form beats an allow of everything", func(t *testing.T) {
		swfRealPolicy(t, h, allow("*"), map[string]any{"Effect": "Deny", "Action": "swf:ListDomains", "Resource": "arn:aws:swf::000000000000:domain/*"})
		expect(t, h.swf("ListDomains", m{"registrationStatus": "REGISTERED"}), 400, "OperationNotPermittedFault")
		expect(t, h.swfIn("ap-northeast-1", "ListDomains", m{"registrationStatus": "REGISTERED"}), 400, "OperationNotPermittedFault")
		// The deny names ListDomains only.
		expect(t, describe("us-east-1"), 200, "")
	})
}

func TestSWFReadsOnePolicySnapshotPerRequest(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.swfStart("w")
	tok := str(h.swfDecision("dl").body["taskToken"])
	snapshots := 0
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		snapshots++
		return func(string, string) string { return "allowed" }, nil
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{
		m{"decisionType": "RecordMarker", "recordMarkerDecisionAttributes": m{"markerName": "a"}},
		m{"decisionType": "CompleteWorkflowExecution"}}})
	if snapshots != 1 {
		t.Fatalf("a request that checks the action and two decisions took %d policy snapshots", snapshots)
	}
}

func TestSWFTypeLimitIsTenThousandPerKind(t *testing.T) {
	h := swfHarness(t)
	h.swfOK("RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "1"})
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9999; i++ {
		if _, err := tx.Exec(`INSERT INTO swf_types(region,domain,kind,name,version,status,description,config,created_ms) VALUES('us-east-1','d','workflow',?,'1','REGISTERED','','{}',1)`, fmt.Sprint("t", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "last", "version": "1"})
	expect(t, h.swf("RegisterWorkflowType", m{"domain": "d", "name": "over", "version": "1"}), 400, "LimitExceededFault")
	h.swfOK("RegisterActivityType", m{"domain": "d", "name": "other-kind", "version": "1"})
}

func swfAtLimit(t *testing.T, h *harness, run string, next int) {
	t.Helper()
	inject(t, h.db, fmt.Sprintf(`UPDATE swf_executions SET next_event=%d WHERE run_id='%s'`, next, run))
}

func swfCount(t *testing.T, h *harness, query string) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSWFEventLimitRecordsOneTerminationAndNoLaterTask(t *testing.T) {
	marker := func(n string) m {
		return m{"decisionType": "RecordMarker", "recordMarkerDecisionAttributes": m{"markerName": n}}
	}
	t.Run("markers across the limit", func(t *testing.T) {
		h := swfHarness(t)
		swfSetup(h, "5")
		run := h.swfStart("w")
		tok := str(h.swfDecision("dl").body["taskToken"])
		swfAtLimit(t, h, run, swfMaxEvents-2)
		h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{marker("a"), marker("b"), marker("c")}})
		if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type='WorkflowExecutionTerminated'`); n != 1 {
			t.Fatalf("%d terminations", n)
		}
		if n := swfCount(t, h, `SELECT MAX(event_id) FROM swf_events`); n != swfMaxEvents {
			t.Fatalf("history ends at %d", n)
		}
	})
	t.Run("decision poll", func(t *testing.T) {
		h := swfHarness(t)
		swfSetup(h, "5")
		run := h.swfStart("w")
		swfAtLimit(t, h, run, swfMaxEvents)
		if h.swfDecision("dl").body["taskToken"] != "" {
			t.Fatal("a token for a closed execution was returned")
		}
		if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "TERMINATED" {
			t.Fatal("not terminated")
		}
		if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_tasks`); n != 0 {
			t.Fatalf("%d tasks remain", n)
		}
	})
	t.Run("activity schedule and poll", func(t *testing.T) {
		h := swfHarness(t)
		swfSetup(h, "5")
		run := h.swfStart("w")
		tok := str(h.swfDecision("dl").body["taskToken"])
		swfAtLimit(t, h, run, swfMaxEvents-1)
		h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{
			m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a"}}}})
		if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_tasks`); n != 0 {
			t.Fatalf("an activity task was queued for a terminated execution: %d", n)
		}
		run = h.swfStart("w2")
		tok = str(h.swfDecision("dl").body["taskToken"])
		h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{
			m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a"}}}})
		swfAtLimit(t, h, run, swfMaxEvents)
		if h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}}).body["taskToken"] != "" {
			t.Fatal("an activity token for a closed execution was returned")
		}
	})
	t.Run("a close decision after the limit", func(t *testing.T) {
		h := swfHarness(t)
		swfSetup(h, "5")
		run := h.swfStart("w")
		tok := str(h.swfDecision("dl").body["taskToken"])
		swfAtLimit(t, h, run, swfMaxEvents-1)
		// The marker takes the last slot, so the execution is terminated and the
		// close decision that follows it neither closes it again nor is recorded.
		h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{marker("a"), m{"decisionType": "CompleteWorkflowExecution", "completeWorkflowExecutionDecisionAttributes": m{"result": "r"}}}})
		info := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["executionInfo"].(m)
		if info["closeStatus"] != "TERMINATED" {
			t.Fatalf("close status %v", info["closeStatus"])
		}
		if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type='WorkflowExecutionTerminated'`); n != 1 {
			t.Fatalf("%d terminations", n)
		}
		if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type IN ('WorkflowExecutionCompleted','MarkerRecorded')`); n != 0 {
			t.Fatalf("%d events recorded after the limit", n)
		}
	})
}

func TestSWFActivityResultAtTheEventLimitQueuesNoDecisionTask(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	run := h.swfStart("w")
	tok := str(h.swfDecision("dl").body["taskToken"])
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{
		m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": "a"}}}})
	act := h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}})
	swfAtLimit(t, h, run, 24999)
	h.swfOK("RespondActivityTaskCompleted", m{"taskToken": act.body["taskToken"], "result": "r"})
	if n := h.swfOK("CountPendingDecisionTasks", m{"domain": "d", "taskList": m{"name": "dl"}}).body["count"].(json.Number).String(); n != "0" {
		t.Fatalf("a terminated execution has %s decision tasks", n)
	}
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_tasks`); n != 0 {
		t.Fatalf("%d tasks remain", n)
	}
	if h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["executionInfo"].(m)["closeStatus"] != "TERMINATED" {
		t.Fatal("not terminated")
	}
}

func TestSWFStartTakesEachSettingFromTheRequestOrRefusesWithDefaultUndefinedFault(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	// A workflow type without defaults: every required setting must come with the request.
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "bare", "version": "1"})
	given := m{"name": "given"}
	for _, c := range []struct {
		in         m
		code, text string
	}{
		{m{}, "DefaultUndefinedFault", "A task list must be given"},
		{m{"taskList": given}, "DefaultUndefinedFault", "An executionStartToCloseTimeout must be given"},
		{m{"taskList": given, "executionStartToCloseTimeout": "60"}, "DefaultUndefinedFault", "A taskStartToCloseTimeout must be given"},
		{m{"taskList": given, "executionStartToCloseTimeout": "60", "taskStartToCloseTimeout": "1.5"}, "ValidationException", "taskStartToCloseTimeout must be a whole number of seconds or NONE"},
		{m{"taskList": given, "executionStartToCloseTimeout": "60", "taskStartToCloseTimeout": "NONE"}, "DefaultUndefinedFault", "A childPolicy must be given"},
		{m{"taskList": given, "executionStartToCloseTimeout": "60", "taskStartToCloseTimeout": "NONE", "childPolicy": "ABANDON", "taskPriority": "high"}, "ValidationException", "taskPriority must be an integer"},
	} {
		in := m{"domain": "d", "workflowId": "b", "workflowType": m{"name": "bare", "version": "1"}}
		for k, v := range c.in {
			in[k] = v
		}
		if r := h.swf("StartWorkflowExecution", in); r.status != 400 || r.code() != c.code || !strings.Contains(r.raw, c.text) {
			t.Errorf("%v: got %d %s %s", c.in, r.status, r.code(), r.raw)
		}
	}
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_executions`); n != 0 {
		t.Fatalf("a refused start stored %d executions", n)
	}
	role := "arn:aws:iam::000000000000:role/swf-lambda"
	run := str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": "b", "workflowType": m{"name": "bare", "version": "1"}, "taskList": given,
		"executionStartToCloseTimeout": "60", "taskStartToCloseTimeout": "NONE", "childPolicy": "ABANDON", "taskPriority": "-3", "lambdaRole": role}).body["runId"])
	cfg := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "b", "runId": run}}).body["executionConfiguration"].(m)
	if cfg["taskList"].(m)["name"] != "given" || cfg["taskPriority"] != "-3" || cfg["lambdaRole"] != role || cfg["childPolicy"] != "ABANDON" ||
		cfg["taskStartToCloseTimeout"] != "NONE" || cfg["executionStartToCloseTimeout"] != "60" {
		t.Fatalf("configuration %v", cfg)
	}
	first := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "b", "runId": run}}).body["events"].([]any)[0].(m)
	started := first["workflowExecutionStartedEventAttributes"].(m)
	if started["lambdaRole"] != role || started["taskPriority"] != "-3" || started["taskList"].(m)["name"] != "given" {
		t.Fatalf("started event %v", started)
	}
	// The first decision task waits on the given list, not on a default.
	if n := h.swfOK("CountPendingDecisionTasks", m{"domain": "d", "taskList": given}).body["count"].(json.Number).String(); n != "1" {
		t.Fatalf("pending on the given list: %s", n)
	}
}

func TestSWFExecutionTimeoutIsCappedAtOneYear(t *testing.T) {
	h := swfHarness(t)
	h.swfOK("RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "1"})
	// 99999999 seconds is more than three years.
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "long", "version": "1", "defaultTaskList": m{"name": "dl"},
		"defaultExecutionStartToCloseTimeout": "99999999", "defaultTaskStartToCloseTimeout": "NONE", "defaultChildPolicy": "ABANDON"})
	begin := h.now
	run := str(h.swfOK("StartWorkflowExecution", m{"domain": "d", "workflowId": "w", "workflowType": m{"name": "long", "version": "1"}}).body["runId"])
	describe := func() m {
		return h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["executionInfo"].(m)
	}
	year := 365 * 24 * time.Hour
	h.now = begin.Add(year - time.Millisecond)
	if info := describe(); info["executionStatus"] != "OPEN" {
		t.Fatalf("closed before a year: %v", info)
	}
	h.now = begin.Add(year)
	info := describe()
	closed, _ := info["closeTimestamp"].(json.Number).Float64()
	if info["closeStatus"] != "TIMED_OUT" || int64(closed) != begin.Add(year).Unix() {
		t.Fatalf("not timed out at one year: %v", info)
	}
}

func TestSWFDecisionPollStartsAtThePreviousTaskRunsBackwardsAndRefusesAForgedToken(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.swfStart("w")
	first := h.swfDecision("dl")
	// The official sample response of a first decision task holds 0.
	if previous, ok := first.body["previousStartedEventId"].(json.Number); !ok || previous.String() != "0" {
		t.Fatalf("first decision task: previousStartedEventId %v", first.body["previousStartedEventId"])
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": first.body["taskToken"], "decisions": []any{
		m{"decisionType": "RecordMarker", "recordMarkerDecisionAttributes": m{"markerName": "mk"}}}})
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "w", "signalName": "go"})
	ids := func(r reply) string {
		var out []string
		for _, e := range r.body["events"].([]any) {
			out = append(out, e.(m)["eventId"].(json.Number).String())
		}
		return strings.Join(out, ",")
	}
	// Events 1-8; the previous decision task started at event 3.
	second := h.swfOK("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "startAtPreviousStartedEvent": true})
	if ids(second) != "3,4,5,6,7,8" || second.body["previousStartedEventId"].(json.Number).String() != "3" {
		t.Fatalf("from the previous started event: %s %v", ids(second), second.body["previousStartedEventId"])
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": second.body["taskToken"], "decisions": []any{}})
	h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "w", "signalName": "again"})
	poll := m{"domain": "d", "taskList": m{"name": "dl"}, "reverseOrder": true, "maximumPageSize": 3}
	third := h.swfOK("PollForDecisionTask", poll)
	if ids(third) != "12,11,10" || third.body["startedEventId"].(json.Number).String() != "12" {
		t.Fatalf("newest first: %s", ids(third))
	}
	poll["nextPageToken"] = third.body["nextPageToken"]
	rest := h.swfOK("PollForDecisionTask", poll)
	if ids(rest) != "9,8,7" || rest.body["taskToken"] != third.body["taskToken"] {
		t.Fatalf("next page: %s %v", ids(rest), rest.body["taskToken"])
	}
	// Page tokens are not signed; one that names no decision task is refused.
	raw, _ := json.Marshal(swfTokenBody{Operation: "PollForDecisionTask", Region: "us-east-1", Scope: swfScope("d\x00dl"), Key: "no-task", Issued: h.now.UnixMilli()})
	forged := h.swf("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "nextPageToken": base64.RawURLEncoding.EncodeToString(raw)})
	if forged.status != 400 || forged.code() != "ValidationException" || !strings.Contains(forged.raw, "The nextPageToken is not valid") {
		t.Fatalf("forged token: %d %s", forged.status, forged.raw)
	}
}

func TestSWFScheduleActivityTaskRecordsTheDocumentedFailureCause(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.swfOK("RegisterActivityType", m{"domain": "d", "name": "bare", "version": "1"})
	h.swfOK("RegisterActivityType", m{"domain": "d", "name": "old", "version": "1", "defaultTaskList": m{"name": "al"}})
	h.swfOK("DeprecateActivityType", m{"domain": "d", "activityType": m{"name": "old", "version": "1"}})
	run := h.swfStart("w")
	schedule := func(name, id string, extra m) m {
		attrs := m{"activityType": m{"name": name, "version": "1"}, "activityId": id}
		for k, v := range extra {
			attrs[k] = v
		}
		return m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": attrs}
	}
	list := m{"name": "bl"}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": h.swfDecision("dl").body["taskToken"], "decisions": []any{
		schedule("old", "a1", nil),
		schedule("bare", "a2", nil),
		schedule("bare", "a3", m{"taskList": list}),
		schedule("bare", "a4", m{"taskList": list, "scheduleToCloseTimeout": "100"}),
		schedule("bare", "a5", m{"taskList": list, "scheduleToCloseTimeout": "100", "scheduleToStartTimeout": "50"}),
		schedule("bare", "a6", m{"taskList": list, "scheduleToCloseTimeout": "100", "scheduleToStartTimeout": "50", "startToCloseTimeout": "20", "taskPriority": "7"}),
	}})
	events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["events"].([]any)
	causes := []string{"ACTIVITY_TYPE_DEPRECATED", "DEFAULT_TASK_LIST_UNDEFINED", "DEFAULT_SCHEDULE_TO_CLOSE_TIMEOUT_UNDEFINED",
		"DEFAULT_SCHEDULE_TO_START_TIMEOUT_UNDEFINED", "DEFAULT_START_TO_CLOSE_TIMEOUT_UNDEFINED"}
	if len(events) != 11 {
		t.Fatalf("%d events", len(events))
	}
	for i, cause := range causes {
		e := events[4+i].(m)
		if e["eventType"] != "ScheduleActivityTaskFailed" || e["scheduleActivityTaskFailedEventAttributes"].(m)["cause"] != cause {
			t.Fatalf("decision %d: %v", i, e)
		}
	}
	scheduled := events[9].(m)["activityTaskScheduledEventAttributes"].(m)
	if events[9].(m)["eventType"] != "ActivityTaskScheduled" || scheduled["activityId"] != "a6" || scheduled["taskPriority"] != "7" ||
		scheduled["taskList"].(m)["name"] != "bl" || scheduled["heartbeatTimeout"] != nil {
		t.Fatalf("scheduled %v", events[9])
	}
	// A failed decision wakes the decider.
	if events[10].(m)["eventType"] != "DecisionTaskScheduled" {
		t.Fatalf("last event %v", events[10])
	}
	counts := h.swfOK("DescribeWorkflowExecution", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}}).body["openCounts"].(m)
	if counts["openActivityTasks"].(json.Number).String() != "1" || counts["openDecisionTasks"].(json.Number).String() != "1" {
		t.Fatalf("open counts %v", counts)
	}
}

func TestSWFOpenActivityTasksAreLimitedToOneThousandPerExecution(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	run := h.swfStart("w")
	tok := h.swfDecision("dl").body["taskToken"]
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<999)
		INSERT INTO swf_tasks(token,region,domain,run_id,kind,task_list,priority,seq,activity_id,activity_name,activity_version,input,
		scheduled_event,started_event,scheduled_ms,started_ms,heartbeat_ms,heartbeat_details,to_start,to_close,start_to_close,heartbeat)
		SELECT 'seeded-'||i,'us-east-1','d','%s','activity','al',0,100000+i,'seeded-'||i,'act','1','',2,0,%d,0,0,'','NONE','NONE','NONE','' FROM n`, run, h.now.UnixMilli()))
	sched := func(id string) m {
		return m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": m{"activityType": m{"name": "act", "version": "1"}, "activityId": id}}
	}
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{sched("one-thousandth"), sched("one-too-many")}})
	events := h.swfOK("GetWorkflowExecutionHistory", m{"domain": "d", "execution": m{"workflowId": "w", "runId": run}, "reverseOrder": true, "maximumPageSize": 3}).body["events"].([]any)
	failed := events[1].(m)["scheduleActivityTaskFailedEventAttributes"]
	if events[2].(m)["eventType"] != "ActivityTaskScheduled" || failed == nil || failed.(m)["cause"] != "OPEN_ACTIVITIES_LIMIT_EXCEEDED" || failed.(m)["activityId"] != "one-too-many" {
		t.Fatalf("events %v", events)
	}
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_tasks WHERE kind='activity'`); n != 1000 {
		t.Fatalf("%d open activity tasks", n)
	}
}

func TestSWFLimitsOfDomainsPerRegionAndExecutionsPerDomain(t *testing.T) {
	h := swfHarness(t)
	for i := 0; i < 100; i++ {
		h.swfOK("RegisterDomain", m{"name": fmt.Sprint("d", i), "workflowExecutionRetentionPeriodInDays": "1"})
	}
	r := h.swf("RegisterDomain", m{"name": "over", "workflowExecutionRetentionPeriodInDays": "1"})
	if r.status != 400 || r.code() != "LimitExceededFault" || !strings.Contains(r.raw, "100 domains per Region") {
		t.Fatalf("101st domain: %d %s", r.status, r.raw)
	}
	expect(t, h.swf("DescribeDomain", m{"name": "over"}), 400, "UnknownResourceFault")
	h.swfIn("ap-northeast-1", "RegisterDomain", m{"name": "over", "workflowExecutionRetentionPeriodInDays": "1"})
	expect(t, h.swfIn("ap-northeast-1", "DescribeDomain", m{"name": "over"}), 200, "")

	// Closed executions within their retention count toward the 5000 per domain.
	h.swfOK("RegisterWorkflowType", m{"domain": "d0", "name": "wf", "version": "1", "defaultTaskList": m{"name": "dl"},
		"defaultExecutionStartToCloseTimeout": "60", "defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "ABANDON"})
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<4999)
		INSERT INTO swf_executions(region,domain,run_id,workflow_id,type_name,type_version,status,close_status,start_ms,close_ms,tags,config,
		cancel_requested,last_activity_ms,context,next_event,pending,deadline_ms)
		SELECT 'us-east-1','d0','seeded-'||i,'seeded-'||i,'wf','1','CLOSED','TERMINATED',%[1]d,%[1]d,'[]','{}',0,0,'',2,0,0 FROM n`, h.now.UnixMilli()))
	start := func(region, id string) reply {
		return h.swfIn(region, "StartWorkflowExecution", m{"domain": "d0", "workflowId": id, "workflowType": m{"name": "wf", "version": "1"}})
	}
	expect(t, start("us-east-1", "last"), 200, "")
	r = start("us-east-1", "over")
	if r.status != 400 || r.code() != "LimitExceededFault" || !strings.Contains(r.raw, "5000 executions per domain") {
		t.Fatalf("5001st execution: %d %s", r.status, r.raw)
	}
	if n := swfCount(t, h, `SELECT COUNT(*) FROM swf_executions WHERE workflow_id='over'`); n != 0 {
		t.Fatal("the refused execution was stored")
	}
}

func TestSWFTypeListsFilterByNameAndStatusRunBackwardsAndPage(t *testing.T) {
	h := swfHarness(t)
	h.swfOK("RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "1"})
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "a", "version": "1", "description": "first"})
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "a", "version": "2"})
	// An empty duration is the same as leaving the default out.
	h.swfOK("RegisterWorkflowType", m{"domain": "d", "name": "b", "version": "1", "defaultTaskStartToCloseTimeout": ""})
	h.swfOK("DeprecateWorkflowType", m{"domain": "d", "workflowType": m{"name": "a", "version": "2"}})
	desc := h.swfOK("DescribeWorkflowType", m{"domain": "d", "workflowType": m{"name": "b", "version": "1"}}).body
	if cfg, _ := desc["configuration"].(m); cfg["defaultTaskStartToCloseTimeout"] != nil {
		t.Fatalf("an empty default was stored: %v", desc)
	}
	names := func(r reply) string {
		var out []string
		for _, info := range r.body["typeInfos"].([]any) {
			wt := info.(m)["workflowType"].(m)
			out = append(out, str(wt["name"])+"/"+str(wt["version"]))
		}
		return strings.Join(out, ",")
	}
	list := func(in m) reply {
		in["domain"] = "d"
		return h.swfOK("ListWorkflowTypes", in)
	}
	registered := list(m{"registrationStatus": "REGISTERED"})
	if names(registered) != "a/1,b/1" || registered.body["typeInfos"].([]any)[0].(m)["description"] != "first" {
		t.Fatalf("registered %v", registered.body)
	}
	for _, c := range []struct {
		in   m
		want string
	}{
		{m{"registrationStatus": "REGISTERED", "name": "a"}, "a/1"},
		{m{"registrationStatus": "DEPRECATED", "name": "a"}, "a/2"},
		{m{"registrationStatus": "DEPRECATED", "name": "b"}, ""},
		{m{"registrationStatus": "REGISTERED", "reverseOrder": true}, "b/1,a/1"},
	} {
		if got := names(list(c.in)); got != c.want {
			t.Errorf("%v: %s", c.in, got)
		}
	}
	page := list(m{"registrationStatus": "REGISTERED", "maximumPageSize": 1})
	token := str(page.body["nextPageToken"])
	if names(page) != "a/1" || token == "" {
		t.Fatalf("first page %v", page.body)
	}
	if rest := list(m{"registrationStatus": "REGISTERED", "maximumPageSize": 1, "nextPageToken": token}); names(rest) != "b/1" || rest.body["nextPageToken"] != nil {
		t.Fatalf("second page %v", rest.body)
	}
	// The token belongs to the filters it was issued for.
	expect(t, h.swf("ListWorkflowTypes", m{"domain": "d", "registrationStatus": "REGISTERED", "name": "b", "maximumPageSize": 1, "nextPageToken": token}), 400, "ValidationException")
}

func TestSWFCloseTimeFilterSelectsAndOrdersByCloseTime(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "30")
	base := h.now
	h.swfStart("x")
	h.now = base.Add(time.Minute)
	h.swfStart("y")
	h.now = base.Add(2 * time.Minute)
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "y"})
	h.now = base.Add(3 * time.Minute)
	h.swfOK("TerminateWorkflowExecution", m{"domain": "d", "workflowId": "x"})
	ids := func(in m) string {
		in["domain"] = "d"
		var out []string
		for _, info := range h.swfOK("ListClosedWorkflowExecutions", in).body["executionInfos"].([]any) {
			out = append(out, str(info.(m)["execution"].(m)["workflowId"]))
		}
		return strings.Join(out, ",")
	}
	between := base.Add(150 * time.Second).Unix()
	for _, c := range []struct {
		in   m
		want string
	}{
		{m{"closeTimeFilter": m{"oldestDate": 1}}, "x,y"},
		{m{"closeTimeFilter": m{"oldestDate": 1}, "reverseOrder": true}, "y,x"},
		{m{"startTimeFilter": m{"oldestDate": 1}}, "y,x"},
		{m{"closeTimeFilter": m{"oldestDate": between}}, "x"},
		{m{"closeTimeFilter": m{"oldestDate": 1, "latestDate": between}}, "y"},
	} {
		if got := ids(c.in); got != c.want {
			t.Errorf("%v: %s", c.in, got)
		}
	}
}

func TestSWFPolicySnapshotFailureRefusesWithoutChange(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "1")
	h.swfStart("w")
	tok := h.swfDecision("dl").body["taskToken"]
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return nil, errors.New("policy store offline")
	}
	expect(t, h.swf("RegisterDomain", m{"name": "n", "workflowExecutionRetentionPeriodInDays": "1"}), 500, "")
	expect(t, h.swf("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{m{"decisionType": "CompleteWorkflowExecution"}}}), 500, "")
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
	expect(t, h.swf("RegisterDomain", m{"name": "n", "workflowExecutionRetentionPeriodInDays": "1"}), 500, "")
	h.engine.cfg.AuthorizeSnapshot = nil
	expect(t, h.swf("DescribeDomain", m{"name": "n"}), 400, "UnknownResourceFault")
	// The decision task is still open and completes once the policy can be read.
	h.swfOK("RespondDecisionTaskCompleted", m{"taskToken": tok, "decisions": []any{m{"decisionType": "CompleteWorkflowExecution"}}})
}

// swfDirect serves SWF operations on db without HTTP, with a clock the caller
// can move and one action the caller's policy denies.
func swfDirect(t *testing.T, db *sql.DB, clock *time.Time, deny string) func(string, map[string]any) (map[string]any, error) {
	cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return *clock },
		Authorize: func(_ context.Context, _, action, _ string) (string, error) {
			if action == deny {
				return "explicit-deny", nil
			}
			return "allowed", nil
		}}
	e, err := New(db, cfg, []*Service{simpleWorkflow})
	if err != nil {
		t.Fatal(err)
	}
	b := e.bindings[0]
	return func(op string, input map[string]any) (map[string]any, error) {
		return (&request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
	}
}

func TestSWFEachRequestIsAtomicUnderStorageFaults(t *testing.T) {
	type call = func(string, map[string]any) (map[string]any, error)
	must := func(t *testing.T, c call, op string, in m) map[string]any {
		t.Helper()
		out, err := c(op, in)
		if err != nil {
			t.Fatal(op, err)
		}
		return out
	}
	prepare := func(t *testing.T, c call, ids ...string) {
		must(t, c, "RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "5"})
		must(t, c, "RegisterWorkflowType", m{"domain": "d", "name": "wf", "version": "1", "defaultTaskList": m{"name": "dl"}, "defaultExecutionStartToCloseTimeout": "100", "defaultTaskStartToCloseTimeout": "10", "defaultChildPolicy": "ABANDON"})
		must(t, c, "RegisterActivityType", m{"domain": "d", "name": "act", "version": "1", "defaultTaskList": m{"name": "al"}, "defaultTaskScheduleToCloseTimeout": "100", "defaultTaskScheduleToStartTimeout": "100", "defaultTaskStartToCloseTimeout": "100"})
		for _, id := range ids {
			must(t, c, "StartWorkflowExecution", m{"domain": "d", "workflowId": id, "workflowType": m{"name": "wf", "version": "1"}})
		}
	}
	decision := func(t *testing.T, c call) any {
		return must(t, c, "PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}})["taskToken"]
	}
	schedule := func(name string, extra m) m {
		attrs := m{"activityType": m{"name": name, "version": "1"}, "activityId": "a"}
		for k, v := range extra {
			attrs[k] = v
		}
		return m{"decisionType": "ScheduleActivityTask", "scheduleActivityTaskDecisionAttributes": attrs}
	}
	activity := func(t *testing.T, c call) any {
		prepare(t, c, "w")
		must(t, c, "RespondDecisionTaskCompleted", m{"taskToken": decision(t, c), "decisions": []any{schedule("act", nil)}})
		return must(t, c, "PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}})["taskToken"]
	}
	execution := func(t *testing.T, c call) m {
		prepare(t, c, "w")
		out := must(t, c, "ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": time.Unix(1, 0)}})
		return out["executionInfos"].([]any)[0].(map[string]any)["execution"].(map[string]any)
	}
	oldest := m{"oldestDate": time.Unix(1, 0)}
	for _, c := range []struct {
		name, deny string
		mode       faultMode
		prep       func(t *testing.T, c call, clock *time.Time) (string, m)
	}{
		{"poll decision task", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			return "PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}}
		}},
		{"poll the next page of a decision task", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			for _, s := range []string{"a", "b", "c"} {
				must(t, c, "SignalWorkflowExecution", m{"domain": "d", "workflowId": "w", "signalName": s})
			}
			page := must(t, c, "PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "maximumPageSize": int64(2)})
			return "PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}, "maximumPageSize": int64(2), "nextPageToken": page["nextPageToken"]}
		}},
		{"poll activity task", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			must(t, c, "RespondDecisionTaskCompleted", m{"taskToken": decision(t, c), "decisions": []any{schedule("act", nil)}})
			return "PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}}
		}},
		{"complete activity task", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			return "RespondActivityTaskCompleted", m{"taskToken": activity(t, c), "result": "r"}
		}},
		{"record heartbeat", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			return "RecordActivityTaskHeartbeat", m{"taskToken": activity(t, c), "details": "half"}
		}},
		{"signal", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			return "SignalWorkflowExecution", m{"domain": "d", "workflowId": "w", "signalName": "s"}
		}},
		{"request cancel", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			return "RequestCancelWorkflowExecution", m{"domain": "d", "workflowId": "w"}
		}},
		{"complete the execution", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			return "RespondDecisionTaskCompleted", m{"taskToken": decision(t, c), "decisions": []any{m{"decisionType": "CompleteWorkflowExecution"}}}
		}},
		{"a failed schedule wakes the decider", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			return "RespondDecisionTaskCompleted", m{"taskToken": decision(t, c), "decisions": []any{schedule("ghost", nil)}}
		}},
		{"a denied decision is recorded as refused", "swf:RecordMarker", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			return "RespondDecisionTaskCompleted", m{"taskToken": decision(t, c), "decisions": []any{m{"decisionType": "RecordMarker", "recordMarkerDecisionAttributes": m{"markerName": "x"}}}}
		}},
		{"register workflow type", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			must(t, c, "RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "5"})
			return "RegisterWorkflowType", m{"domain": "d", "name": "wf", "version": "1"}
		}},
		{"list workflow types", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c)
			return "ListWorkflowTypes", m{"domain": "d", "registrationStatus": "REGISTERED"}
		}},
		{"list domains", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c)
			return "ListDomains", m{"registrationStatus": "REGISTERED"}
		}},
		{"describe execution", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			return "DescribeWorkflowExecution", m{"domain": "d", "execution": execution(t, c)}
		}},
		{"read history", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			return "GetWorkflowExecutionHistory", m{"domain": "d", "execution": execution(t, c)}
		}},
		{"list open executions", "", faultAtomic, func(t *testing.T, c call, _ *time.Time) (string, m) {
			prepare(t, c, "w")
			return "ListOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": oldest}
		}},
		// Settlement commits before the request runs, so a fault after it
		// leaves the settled state; a retry must then answer.
		{"settle every kind of deadline", "", faultRecover, func(t *testing.T, c call, clock *time.Time) (string, m) {
			prepare(t, c, "decision", "activity", "execution")
			decision(t, c) // the decision task of "decision" starts and is never answered
			must(t, c, "RespondDecisionTaskCompleted", m{"taskToken": decision(t, c), "decisions": []any{schedule("act", m{"scheduleToStartTimeout": "5"})}})
			*clock = clock.Add(200 * time.Second)
			return "CountClosedWorkflowExecutions", m{"domain": "d", "closeTimeFilter": oldest}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sweepFaultsMode(t, c.mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				clock := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				call := swfDirect(t, db, &clock, c.deny)
				op, input := c.prep(t, call, &clock)
				return func(context.Context) error { _, err := call(op, input); return err }
			})
		})
	}
}
