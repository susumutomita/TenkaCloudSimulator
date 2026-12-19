package catalog

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func (e *cpEnv) inbound(name, stage string) string {
	e.t.Helper()
	state := e.stage(name, stage)
	if one, ok := state["inboundExecution"].(map[string]any); ok {
		return one["pipelineExecutionId"].(string)
	}
	ids := ""
	for _, item := range state["inboundExecutions"].([]any) {
		ids += item.(map[string]any)["pipelineExecutionId"].(string) + " "
	}
	return ids
}

func TestCodePipelineSupersededModeKeepsOnlyTheNewestWaitingExecution(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("p", nil))
	first, second := e.start("p"), e.start("p")
	if e.status("p", second) != "InProgress" || e.inbound("p", "Gate") != second {
		t.Fatalf("second execution must wait in front of the locked stage: %v", e.stage("p", "Gate"))
	}
	if _, queued := e.stage("p", "Gate")["inboundExecutions"]; queued {
		t.Fatal("SUPERSEDED mode reports one inbound execution")
	}
	e.h.now = e.h.now.Add(time.Second)
	third := e.start("p")
	if e.status("p", second) != "Superseded" || e.status("p", third) != "InProgress" || e.inbound("p", "Gate") != third {
		t.Fatalf("second %s third %s", e.status("p", second), e.status("p", third))
	}
	if e.stage("p", "Gate")["latestExecution"].(map[string]any)["pipelineExecutionId"] != first {
		t.Fatal("the locked stage must still hold the first execution")
	}
	// The source stage ran for every execution, the gate for one only.
	if got := e.count("SELECT count(*) FROM aws_codepipeline_actions WHERE action='Fetch'"); got != 3 {
		t.Fatalf("source actions %d", got)
	}
	e.ok(e.answer("p", e.token("p"), "Approved"))
	if e.status("p", first) != "Succeeded" || e.stage("p", "Gate")["latestExecution"].(map[string]any)["pipelineExecutionId"] != third {
		t.Fatal("the newest waiting execution must enter the unlocked stage")
	}
	if _, waiting := e.stage("p", "Gate")["inboundExecution"]; waiting {
		t.Fatal("no execution waits any more")
	}
	// A rejection fails the execution and releases the stage for the next one.
	fourth := e.start("p")
	rejected := e.ok(e.answer("p", e.token("p"), "Rejected"))
	if rejected["approvedAt"] == nil || e.status("p", third) != "Failed" || e.stage("p", "Gate")["latestExecution"].(map[string]any)["pipelineExecutionId"] != fourth {
		t.Fatalf("third %s", e.status("p", third))
	}
	failed := e.ok(e.cp("ListActionExecutions", map[string]any{"pipelineName": "p", "filter": map[string]any{"pipelineExecutionId": third}}))["actionExecutionDetails"].([]any)
	review := failed[0].(map[string]any)
	if len(failed) != 2 || review["status"] != "Failed" || fmt.Sprint(review["output"].(map[string]any)["executionResult"].(map[string]any)["errorDetails"]) != "map[code:JobFailed message:The approval action was rejected.]" {
		t.Fatalf("rejected action %v", failed)
	}
	if e.stored("site", "live/app.zip") != "release one" || e.count("SELECT count(*) FROM aws_codepipeline_actions WHERE action='Publish'") != 1 {
		t.Fatal("only the approved execution may deploy")
	}
}

func TestCodePipelineQueuedModeEntersInStartOrderAndStopsAtFiftyExecutions(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("q", func(p map[string]any) { p["executionMode"], p["pipelineType"] = "QUEUED", "V2" }))
	var ids []string
	for i := 0; i < cpMaxQueuedExecutions; i++ {
		ids = append(ids, e.start("q"))
	}
	if e.inbound("q", "Gate") != ids[1]+" "+ids[2]+" "+func() string {
		rest := ""
		for _, id := range ids[3:] {
			rest += id + " "
		}
		return rest
	}() {
		t.Fatalf("queue %q", e.inbound("q", "Gate"))
	}
	before := e.count("SELECT count(*) FROM aws_codepipeline_executions")
	e.refused(e.cp("StartPipelineExecution", map[string]any{"name": "q"}), 400, "ConcurrentPipelineExecutionsLimitExceededException")
	if e.count("SELECT count(*) FROM aws_codepipeline_executions") != before || e.count("SELECT count(*) FROM aws_codepipeline_actions WHERE action='Fetch'") != cpMaxQueuedExecutions {
		t.Fatal("a refused start changed state")
	}
	e.ok(e.answer("q", e.token("q"), "Approved"))
	if e.status("q", ids[0]) != "Succeeded" || e.status("q", ids[1]) != "InProgress" || e.status("q", ids[2]) != "InProgress" ||
		e.stage("q", "Gate")["latestExecution"].(map[string]any)["pipelineExecutionId"] != ids[1] {
		t.Fatal("the oldest waiting execution enters first and none is superseded")
	}
	// One execution finished, so one more may start.
	e.start("q")
	if body := e.ok(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "q", "pipelineExecutionId": ids[1]})); body["pipelineExecution"].(map[string]any)["executionMode"] != "QUEUED" {
		t.Fatalf("mode %v", body)
	}
}

func TestCodePipelineRunOrderGroupsWaitForEveryApprovalBeforeTheNextGroup(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("g", func(p map[string]any) {
		p["stages"].([]any)[1] = cpStageOf("Gate",
			cpDeclared("Late", "Deploy", "S3", map[string]any{"runOrder": 2, "inputArtifacts": []any{map[string]any{"name": "app"}},
				"configuration": map[string]any{"BucketName": "site", "Extract": "false", "ObjectKey": "staged"}}),
			cpDeclared("Review", "Approval", "Manual", nil),
			cpDeclared("Second", "Approval", "Manual", map[string]any{"runOrder": 1}))
	}))
	id := e.start("g")
	second, _ := e.action("g", "Gate", "Second")["token"].(string)
	if second == "" || e.action("g", "Gate", "Late") != nil {
		t.Fatal("both approvals of runOrder 1 open together and runOrder 2 waits")
	}
	e.ok(e.answer("g", e.token("g"), "Approved"))
	if e.stored("site", "staged") != "<absent>" || e.status("g", id) != "InProgress" {
		t.Fatal("runOrder 2 started before every action of runOrder 1 completed")
	}
	e.ok(e.cp("PutApprovalResult", map[string]any{"pipelineName": "g", "stageName": "Gate", "actionName": "Second", "token": second, "result": map[string]any{"summary": "", "status": "Approved"}}))
	if e.stored("site", "staged") != "release one" || e.status("g", id) != "Succeeded" || e.action("g", "Gate", "Second")["summary"] != nil {
		t.Fatalf("status %s", e.status("g", id))
	}
	// One rejection fails the stage only after the other approval completed.
	id = e.start("g")
	second, _ = e.action("g", "Gate", "Second")["token"].(string)
	e.ok(e.answer("g", e.token("g"), "Rejected"))
	if e.status("g", id) != "InProgress" {
		t.Fatal("the stage must wait for the open approval")
	}
	e.ok(e.cp("PutApprovalResult", map[string]any{"pipelineName": "g", "stageName": "Gate", "actionName": "Second", "token": second, "result": map[string]any{"summary": "fine", "status": "Approved"}}))
	if e.status("g", id) != "Failed" || e.stage("g", "Gate")["latestExecution"].(map[string]any)["status"] != "Failed" {
		t.Fatalf("status %s", e.status("g", id))
	}
}

func TestCodePipelineStopWaitsForOrAbandonsOpenApprovals(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("s", nil))
	stop := func(id string, abandon bool, reason any) reply {
		input := map[string]any{"pipelineName": "s", "pipelineExecutionId": id, "abandon": abandon}
		if reason != nil {
			input["reason"] = reason
		}
		return e.cp("StopPipelineExecution", input)
	}
	first, waiting := e.start("s"), e.start("s")
	// An inbound execution stops at once and does not enter the stage later.
	if body := e.ok(stop(waiting, false, "not needed")); body["pipelineExecutionId"] != waiting || e.status("s", waiting) != "Stopped" {
		t.Fatalf("inbound stop %v", body)
	}
	e.refused(stop(waiting, false, nil), 400, "PipelineExecutionNotStoppableException")
	e.refused(stop("00000000-0000-4000-8000-000000000000", true, nil), 400, "PipelineExecutionNotStoppableException")
	// Stop and wait keeps the approval open.
	token := e.token("s")
	e.ok(stop(first, false, nil))
	gate := e.stage("s", "Gate")["latestExecution"].(map[string]any)
	if e.status("s", first) != "Stopping" || gate["status"] != "Stopping" || e.action("s", "Gate", "Review")["status"] != "InProgress" {
		t.Fatalf("stopping %v", gate)
	}
	e.refused(stop(first, false, nil), 400, "DuplicatedStopRequestException")
	next := e.start("s")
	if e.inbound("s", "Gate") != next {
		t.Fatal("a stopping execution keeps its stage locked")
	}
	e.h.now = e.h.now.Add(time.Minute)
	e.ok(e.answer("s", token, "Approved"))
	if e.status("s", first) != "Stopped" || e.action("s", "Gate", "Review")["token"] == token || e.stored("site", "live/app.zip") != "<absent>" {
		t.Fatal("after the approval the execution is Stopped and nothing later runs")
	}
	if e.stage("s", "Gate")["latestExecution"].(map[string]any)["pipelineExecutionId"] != next {
		t.Fatal("the stopped execution must unlock the stage")
	}
	// Stop and wait, then abandon while Stopping.
	e.ok(stop(next, false, "first reason"))
	token = e.token("s")
	e.ok(stop(next, true, nil))
	if e.status("s", next) != "Stopped" || e.action("s", "Gate", "Review")["status"] != "Abandoned" || e.stage("s", "Gate")["latestExecution"].(map[string]any)["status"] != "Stopped" {
		t.Fatalf("abandoned %v", e.stage("s", "Gate"))
	}
	e.refused(e.answer("s", token, "Approved"), 400, "InvalidApprovalTokenException")
	e.refused(stop(next, true, nil), 400, "PipelineExecutionNotStoppableException")
	// Abandon directly, with a reason that the history reports.
	last := e.start("s")
	e.ok(stop(last, true, "bug fix"))
	summaries := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "s"}))["pipelineExecutionSummaries"].([]any)
	reasons := ""
	for _, item := range summaries {
		summary := item.(map[string]any)
		trigger, _ := summary["stopTrigger"].(map[string]any)
		reasons += fmt.Sprint(summary["status"], ":", trigger["reason"], " ")
	}
	if reasons != "Stopped:bug fix Stopped:first reason Stopped:not needed Stopped:<nil> " {
		t.Fatalf("stop reasons %q", reasons)
	}
	if e.count("SELECT count(*) FROM aws_codepipeline_actions WHERE action='Publish'") != 0 {
		t.Fatal("a stopped execution deployed")
	}
}

func TestCodePipelineApprovalTokensAreRefusedOnceAnsweredExpiredOrUnknown(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("a", nil))
	e.start("a")
	token := e.token("a")
	put := func(stage, action, token string) reply {
		return e.cp("PutApprovalResult", map[string]any{"pipelineName": "a", "stageName": stage, "actionName": action, "token": token, "result": map[string]any{"summary": "x", "status": "Approved"}})
	}
	other := "11111111-1111-4111-8111-111111111111"
	e.refused(put("Gate", "Review", other), 400, "InvalidApprovalTokenException")
	e.refused(put("Nowhere", "Review", token), 400, "StageNotFoundException")
	e.refused(put("Gate", "Nobody", token), 400, "ActionNotFoundException")
	// The token of this approval does not answer another action.
	e.refused(put("Release", "Publish", token), 400, "InvalidApprovalTokenException")
	e.refused(e.cp("PutApprovalResult", map[string]any{"pipelineName": "missing", "stageName": "Gate", "actionName": "Review", "token": token, "result": map[string]any{"summary": "x", "status": "Approved"}}), 400, "PipelineNotFoundException")
	e.refused(e.cp("PutApprovalResult", map[string]any{"pipelineName": "a", "stageName": "Gate", "actionName": "Review", "token": token, "result": map[string]any{"summary": "x", "status": "Maybe"}}), 400, "ValidationException")
	if e.action("a", "Gate", "Review")["status"] != "InProgress" {
		t.Fatal("a refused answer changed the approval")
	}
	e.ok(put("Gate", "Review", token))
	e.refused(put("Gate", "Review", token), 400, "ApprovalAlreadyCompletedException")
}

func TestCodePipelineApprovalTimesOutOnTheEngineClockAndUnlocksTheStage(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("t", nil))
	begun := e.h.now
	first := e.start("t")
	token := e.token("t")
	waiting := e.start("t")
	// One millisecond before seven days the approval is still open.
	e.h.now = begun.Add(7*24*time.Hour - time.Millisecond)
	if e.status("t", first) != "InProgress" || e.action("t", "Gate", "Review")["token"] != token {
		t.Fatal("the approval expired early")
	}
	// At seven days a read reports the failure at the deadline, and the
	// waiting execution holds the stage with a new approval from now.
	e.h.now = begun.Add(7 * 24 * time.Hour)
	if e.status("t", first) != "Failed" || e.status("t", waiting) != "InProgress" {
		t.Fatalf("first %s waiting %s", e.status("t", first), e.status("t", waiting))
	}
	expired := e.ok(e.cp("ListActionExecutions", map[string]any{"pipelineName": "t", "filter": map[string]any{"pipelineExecutionId": first}}))["actionExecutionDetails"].([]any)[0].(map[string]any)
	if expired["status"] != "Failed" || !cpEpoch(t, expired["lastUpdateTime"]).Equal(begun.Add(7*24*time.Hour)) ||
		expired["output"].(map[string]any)["executionResult"].(map[string]any)["errorDetails"].(map[string]any)["code"] != "JobFailed" {
		t.Fatalf("expired action %v", expired)
	}
	e.refused(e.answer("t", token, "Approved"), 400, "InvalidApprovalTokenException")
	second := e.token("t")
	if second == token || e.stage("t", "Gate")["latestExecution"].(map[string]any)["pipelineExecutionId"] != waiting {
		t.Fatal("the waiting execution must enter the unlocked stage")
	}
	// The second approval has its own seven days, well past the first period.
	e.h.now = begun.Add(14*24*time.Hour - time.Millisecond)
	if e.status("t", waiting) != "InProgress" {
		t.Fatal("the second approval inherited the first deadline")
	}
	e.h.now = begun.Add(14 * 24 * time.Hour)
	if e.status("t", waiting) != "Failed" || e.stored("site", "live/app.zip") != "<absent>" {
		t.Fatalf("second period %s", e.status("t", waiting))
	}
}

func TestCodePipelineApprovalHonoursTimeoutInMinutes(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("m", func(p map[string]any) {
		p["stages"].([]any)[1] = cpStageOf("Gate", cpDeclared("Review", "Approval", "Manual", map[string]any{"timeoutInMinutes": 5,
			"configuration": map[string]any{"CustomData": "look", "ExternalEntityLink": "http://example.com"}}))
	}))
	begun := e.h.now
	id := e.start("m")
	e.h.now = begun.Add(5*time.Minute - time.Millisecond)
	if e.status("m", id) != "InProgress" {
		t.Fatal("expired before five minutes")
	}
	e.h.now = begun.Add(5 * time.Minute)
	if e.status("m", id) != "Failed" {
		t.Fatal("still open after five minutes")
	}
	for _, minutes := range []int{4, 86401} {
		e.refused(e.cp("CreatePipeline", map[string]any{"pipeline": cpDeclaration("bad", func(p map[string]any) {
			p["stages"].([]any)[1] = cpStageOf("Gate", cpDeclared("Review", "Approval", "Manual", map[string]any{"timeoutInMinutes": minutes}))
		})}), 400, "ValidationException")
	}
}

func TestCodePipelineUpdateResolvesExpiredApprovalBeforeCancellation(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("gate", nil))
	expired, waiting := e.start("gate"), e.start("gate")
	e.h.now = e.h.now.Add(7 * 24 * time.Hour)
	// The update is the first request at the deadline. The old declaration
	// must release the stage before the new one cancels unfinished work.
	e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("gate", nil)}))
	if got := e.status("gate", expired); got != "Failed" {
		t.Fatalf("expired execution is %s, want Failed", got)
	}
	if got := e.status("gate", waiting); got != "InProgress" {
		t.Fatalf("execution entering the released stage is %s, want InProgress", got)
	}
	e.ok(e.answer("gate", e.token("gate"), "Approved"))
	if e.status("gate", waiting) != "Cancelled" || e.stored("site", "live/app.zip") != "<absent>" {
		t.Fatal("the execution in the released stage must cancel without deploying")
	}
}

func TestCodePipelineUpdateAddsAVersionAndCancelsExecutions(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("u", nil))
	created := e.h.now
	inStage, waiting := e.start("u"), e.start("u")
	token := e.token("u")
	e.h.now = created.Add(time.Hour)
	updated := e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("u", func(p map[string]any) {
		p["version"] = 40 // the service assigns the version
		p["stages"].([]any)[2].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"].(map[string]any)["ObjectKey"] = "next/app.zip"
	})}))["pipeline"].(map[string]any)
	if updated["version"] != json.Number("2") || updated["executionMode"] != "SUPERSEDED" {
		t.Fatalf("updated %v", updated)
	}
	if e.status("u", waiting) != "Cancelled" || e.status("u", inStage) != "InProgress" {
		t.Fatalf("waiting %s in stage %s", e.status("u", waiting), e.status("u", inStage))
	}
	current := e.ok(e.cp("GetPipeline", map[string]any{"name": "u"}))
	metadata := current["metadata"].(map[string]any)
	if current["pipeline"].(map[string]any)["version"] != json.Number("2") || metadata["pipelineArn"] != "arn:aws:codepipeline:us-east-1:000000000000:u" ||
		!cpEpoch(t, metadata["created"]).Equal(created) || !cpEpoch(t, metadata["updated"]).Equal(e.h.now) {
		t.Fatalf("current %v", current)
	}
	old := e.ok(e.cp("GetPipeline", map[string]any{"name": "u", "version": 1}))["pipeline"].(map[string]any)
	key := old["stages"].([]any)[2].(map[string]any)["actions"].([]any)[0].(map[string]any)["configuration"].(map[string]any)["ObjectKey"]
	if old["version"] != json.Number("1") || key != "live/app.zip" {
		t.Fatalf("version 1 %v", old)
	}
	if again := e.ok(e.cp("GetPipeline", map[string]any{"name": "u", "version": 2}))["pipeline"].(map[string]any); again["version"] != json.Number("2") {
		t.Fatalf("version 2 %v", again)
	}
	e.refused(e.cp("GetPipeline", map[string]any{"name": "u", "version": 3}), 400, "PipelineVersionNotFoundException")
	e.refused(e.cp("GetPipeline", map[string]any{"name": "missing"}), 400, "PipelineNotFoundException")
	e.refused(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDeclaration("missing", nil)}), 400, "ValidationException")
	// The execution inside the stage is cancelled once its approval completes
	// and runs nothing of either version afterwards.
	fresh := e.start("u")
	if e.inbound("u", "Gate") != fresh {
		t.Fatal("the old execution keeps the stage until its approval completes")
	}
	e.ok(e.answer("u", token, "Approved"))
	if e.status("u", inStage) != "Cancelled" || e.stored("site", "live/app.zip") != "<absent>" || e.stored("site", "next/app.zip") != "<absent>" {
		t.Fatalf("in stage %s", e.status("u", inStage))
	}
	e.ok(e.answer("u", e.token("u"), "Approved"))
	if e.status("u", fresh) != "Succeeded" || e.stored("site", "next/app.zip") != "release one" {
		t.Fatal("the new version must deploy to its own key")
	}
	if body := e.ok(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "u", "pipelineExecutionId": fresh})); body["pipelineExecution"].(map[string]any)["pipelineVersion"] != json.Number("2") {
		t.Fatalf("execution version %v", body)
	}
	// succeededInStage looks at the current version only.
	filtered := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "u", "filter": map[string]any{"succeededInStage": map[string]any{"stageName": "Source"}}}))["pipelineExecutionSummaries"].([]any)
	if len(filtered) != 1 || filtered[0].(map[string]any)["pipelineExecutionId"] != fresh {
		t.Fatalf("filtered %v", filtered)
	}
	if none := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "u", "filter": map[string]any{"succeededInStage": map[string]any{"stageName": "Gate2"}}}))["pipelineExecutionSummaries"].([]any); len(none) != 0 {
		t.Fatalf("unknown stage %v", none)
	}
}

func TestCodePipelineKeepsTheHundredMostRecentEarlierVersions(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDirect("v"))
	for i := 0; i < cpKeptVersions+1; i++ {
		e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDirect("v")}))
	}
	// The current version is 102; versions 2 to 101 are kept.
	e.refused(e.cp("GetPipeline", map[string]any{"name": "v", "version": 1}), 400, "PipelineVersionNotFoundException")
	for _, version := range []int{2, 101, 102} {
		if p := e.ok(e.cp("GetPipeline", map[string]any{"name": "v", "version": version}))["pipeline"].(map[string]any); p["version"] != json.Number(fmt.Sprint(version)) {
			t.Fatalf("version %d: %v", version, p)
		}
	}
	if e.count("SELECT count(*) FROM aws_codepipeline_versions") != cpKeptVersions {
		t.Fatal("version bound")
	}
}

func TestCodePipelineStopCancelledInStageExecutionEndsStopped(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("c", nil))
	id := e.start("c")
	e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": cpDirect("c")}))
	// The Gate stage left the declaration; the open approval is still answerable.
	e.ok(e.cp("StopPipelineExecution", map[string]any{"pipelineName": "c", "pipelineExecutionId": id}))
	if e.status("c", id) != "Stopping" {
		t.Fatal(e.status("c", id))
	}
	var token string
	if err := e.h.db.QueryRow("SELECT token FROM aws_codepipeline_actions WHERE action='Review'").Scan(&token); err != nil {
		t.Fatal(err)
	}
	e.ok(e.answer("c", token, "Rejected"))
	if e.status("c", id) != "Stopped" {
		t.Fatal(e.status("c", id))
	}
	if next := e.start("c"); e.status("c", next) != "Succeeded" {
		t.Fatal("the two-stage version runs to the end")
	}
}

func TestCodePipelineRepeatedClientRequestTokenStartsOneExecution(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDirect("i"))
	first := e.ok(e.cp("StartPipelineExecution", map[string]any{"name": "i", "clientRequestToken": "token-1"}))["pipelineExecutionId"]
	again := e.ok(e.cp("StartPipelineExecution", map[string]any{"name": "i", "clientRequestToken": "token-1"}))["pipelineExecutionId"]
	other := e.ok(e.cp("StartPipelineExecution", map[string]any{"name": "i", "clientRequestToken": "token-2"}))["pipelineExecutionId"]
	if first != again || first == other || e.count("SELECT count(*) FROM aws_codepipeline_executions") != 2 {
		t.Fatalf("%v %v %v", first, again, other)
	}
	// The same token in another pipeline is a different request.
	e.create(cpDirect("j"))
	if id := e.ok(e.cp("StartPipelineExecution", map[string]any{"name": "j", "clientRequestToken": "token-1"}))["pipelineExecutionId"]; id == first {
		t.Fatal("token leaked across pipelines")
	}
}

func TestCodePipelineReplaySurvivesAnUnrunnableUpdate(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDirect("replay"))
	start := map[string]any{"name": "replay", "clientRequestToken": "original"}
	first := e.ok(e.cp("StartPipelineExecution", start))["pipelineExecutionId"]
	next := cpDirect("replay")
	next["pipelineType"], next["executionMode"] = "V2", "PARALLEL"
	e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": next}))
	if again := e.ok(e.cp("StartPipelineExecution", start))["pipelineExecutionId"]; again != first {
		t.Fatalf("replay returned %v, want %v", again, first)
	}
	e.refused(e.cp("StartPipelineExecution", map[string]any{"name": "replay", "clientRequestToken": "fresh"}), 400, "ValidationException")
	if e.count("SELECT count(*) FROM aws_codepipeline_executions") != 1 {
		t.Fatal("a replay or refused start created a second execution")
	}
}

func TestCodePipelineReplayExpiresWithThePendingApproval(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("replay", nil))
	start := map[string]any{"name": "replay", "clientRequestToken": "original"}
	e.ok(e.cp("StartPipelineExecution", start))
	next := cpDeclaration("replay", nil)
	next["pipelineType"], next["executionMode"] = "V2", "PARALLEL"
	e.ok(e.cp("UpdatePipeline", map[string]any{"pipeline": next}))
	// No intervening read advances the expired approval. This request
	// must not replay a newly finished execution after its history ends.
	e.h.now = e.h.now.AddDate(0, cpHistoryMonths, 0)
	e.refused(e.cp("StartPipelineExecution", start), 400, "ValidationException")
	if got := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "replay"}))["pipelineExecutionSummaries"].([]any); len(got) != 0 {
		t.Fatalf("retained expired execution %v", got)
	}
}

func TestCodePipelineHistoryEndsTwelveMonthsAfterTheStartTime(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDeclaration("h", nil))
	begun := e.h.now
	done := e.start("h")
	e.ok(e.cp("StopPipelineExecution", map[string]any{"pipelineName": "h", "pipelineExecutionId": done, "abandon": true}))
	e.h.now = begun.AddDate(0, 12, 0).Add(-time.Millisecond)
	if e.status("h", done) != "Stopped" {
		t.Fatal("history ended early")
	}
	open := e.start("h")
	e.h.now = begun.AddDate(0, 12, 0)
	e.refused(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "h", "pipelineExecutionId": done}), 400, "PipelineExecutionNotFoundException")
	e.refused(e.cp("ListActionExecutions", map[string]any{"pipelineName": "h", "filter": map[string]any{"pipelineExecutionId": done}}), 400, "PipelineExecutionNotFoundException")
	summaries := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "h"}))["pipelineExecutionSummaries"].([]any)
	if len(summaries) != 1 || summaries[0].(map[string]any)["pipelineExecutionId"] != open || e.count("SELECT count(*) FROM aws_codepipeline_actions WHERE action='Review' AND status='Abandoned'") != 0 {
		t.Fatalf("history %v", summaries)
	}
	// The second execution is younger; it leaves when its own 12 months end.
	e.h.now = begun.AddDate(0, 13, 0)
	if e.status("h", open) != "Failed" {
		t.Fatal(e.status("h", open))
	}
	e.h.now = begun.AddDate(0, 24, 0)
	if got := e.ok(e.cp("ListPipelineExecutions", map[string]any{"pipelineName": "h"}))["pipelineExecutionSummaries"].([]any); len(got) != 0 {
		t.Fatalf("second period %v", got)
	}
}

func TestCodePipelineKeepsAtMostAThousandFinishedExecutions(t *testing.T) {
	e := newCPEnv(t)
	e.create(cpDirect("k"))
	first := e.start("k")
	inject(t, e.h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
 INSERT INTO aws_codepipeline_executions(id,pipeline,version,mode,status,stage,place,trigger_detail,start_ms,update_ms)
 SELECT printf('00000000-0000-4000-8000-%%012d',i),'arn:aws:codepipeline:us-east-1:000000000000:k',1,'SUPERSEDED','Succeeded',1,'done','x',%d,%d FROM n`,
		cpKeptExecutions, e.h.now.UnixMilli(), e.h.now.UnixMilli()))
	e.refused(e.cp("GetPipelineExecution", map[string]any{"pipelineName": "k", "pipelineExecutionId": first}), 400, "PipelineExecutionNotFoundException")
	// A refused request stores nothing; the next successful one drops the row.
	e.ok(e.cp("GetPipelineState", map[string]any{"name": "k"}))
	if a, b := e.count("SELECT count(*) FROM aws_codepipeline_executions"), e.count("SELECT count(*) FROM aws_codepipeline_actions"); a != cpKeptExecutions || b != 0 {
		t.Fatal(a, b, "the oldest finished execution and its actions must be dropped")
	}
}
