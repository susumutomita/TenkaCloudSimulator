package catalog

import (
	"fmt"
	"testing"
)

// cpRetrying lets a stage retry once after a failure.
func cpRetrying(stage int, mode string) func(map[string]any) {
	return func(p map[string]any) {
		p["stages"].([]any)[stage].(map[string]any)["onFailure"] = map[string]any{"result": "RETRY", "retryConfiguration": map[string]any{"retryMode": mode}}
	}
}

// runs lists the actions of an execution with their results, the oldest first.
func (e *cpEnv) runs(name, id string) string {
	e.t.Helper()
	list := e.ok(e.cp("ListActionExecutions", map[string]any{"pipelineName": name, "filter": map[string]any{"pipelineExecutionId": id}}))["actionExecutionDetails"].([]any)
	text, seen := "", map[any]bool{}
	for i := len(list) - 1; i >= 0; i-- {
		one := list[i].(map[string]any)
		if seen[one["actionExecutionId"]] {
			e.t.Errorf("two actions have the ID %v", one["actionExecutionId"])
		}
		seen[one["actionExecutionId"]] = true
		text += fmt.Sprint(one["actionName"], " ", one["status"], ", ")
	}
	return text
}

func TestCodePipelineRetriesAFailedStageOnce(t *testing.T) {
	e := newCPEnv(t)
	metadata := func(name, stage string) string { return fmt.Sprint(e.stage(name, stage)["retryStageMetadata"]) }
	const once = "map[autoStageRetryAttempt:1 latestRetryTrigger:AutomatedStageRetry]"

	// The rejected approval opens again under another token.
	e.create(cpDeclaration("site", cpRetrying(1, "ALL_ACTIONS")))
	id := e.start("site")
	first := e.token("site")
	if metadata("site", "Gate") != "<nil>" {
		t.Error("a stage that did not fail has a retry")
	}
	e.ok(e.answer("site", first, "Rejected"))
	second := e.token("site")
	if second == first || e.status("site", id) != "InProgress" || metadata("site", "Gate") != once || metadata("site", "Source") != "<nil>" {
		t.Errorf("%s %s, %v", first, second, e.stage("site", "Gate"))
	}
	e.refused(e.answer("site", first, "Approved"), 400, "InvalidApprovalTokenException")
	e.ok(e.answer("site", second, "Approved"))
	if got := e.runs("site", id); e.status("site", id) != "Succeeded" || got != "Fetch Succeeded, Review Failed, Review Succeeded, Publish Succeeded, " {
		t.Errorf("%s: %s", e.status("site", id), got)
	}

	// The second failure ends the execution. The next one starts afresh.
	for range 2 {
		id = e.start("site")
		e.ok(e.answer("site", e.token("site"), "Rejected"))
		e.ok(e.answer("site", e.token("site"), "Rejected"))
		if got := e.runs("site", id); e.status("site", id) != "Failed" || got != "Fetch Succeeded, Review Failed, Review Failed, " || metadata("site", "Gate") != once {
			t.Errorf("%s: %s", e.status("site", id), got)
		}
	}

	// A stopped execution does not start again.
	id = e.start("site")
	e.ok(e.cp("StopPipelineExecution", map[string]any{"pipelineName": "site", "pipelineExecutionId": id, "abandon": true}))
	if got := e.runs("site", id); e.status("site", id) != "Stopped" || got != "Fetch Succeeded, Review Abandoned, " {
		t.Errorf("%s: %s", e.status("site", id), got)
	}
	e.ok(e.cp("DeletePipeline", map[string]any{"name": "site"}))
	if left := e.count("SELECT count(*) FROM aws_codepipeline_retried_actions"); left != 0 {
		t.Errorf("%d actions outlived their pipeline", left)
	}
}

func TestCodePipelineRetriesTheActionsThatItsModeNames(t *testing.T) {
	for mode, want := range map[string]string{
		"ALL_ACTIONS":    "Fetch Succeeded, Publish Succeeded, Broken Failed, Publish Succeeded, Broken Failed, ",
		"FAILED_ACTIONS": "Fetch Succeeded, Publish Succeeded, Broken Failed, Broken Failed, ",
	} {
		e := newCPEnv(t)
		declaration := cpDirect("site")
		stages := declaration["stages"].([]any)
		deploy := stages[len(stages)-1].(map[string]any)
		broken := cpDeployAction()
		broken["name"], broken["configuration"] = "Broken", map[string]any{"BucketName": "absent", "Extract": "false", "ObjectKey": "app.zip"}
		deploy["actions"] = append(deploy["actions"].([]any), broken)
		cpRetrying(len(stages)-1, mode)(declaration)
		e.create(declaration)
		id := e.start("site")
		if got := e.runs("site", id); e.status("site", id) != "Failed" || got != want {
			t.Errorf("%s: %s: %s", mode, e.status("site", id), got)
		}
	}
}
