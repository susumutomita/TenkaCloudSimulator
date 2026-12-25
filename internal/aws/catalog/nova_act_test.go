package catalog

import (
	"strings"
	"testing"
	"time"
)

// TestNovaActRunsAndActsEndOnce walks the way of the official client and tries
// to leave it: a final status stays, an ended run takes nothing new, and the
// clock ends what the client forgot.
func TestNovaActRunsAndActsEndOnce(t *testing.T) {
	const stamp = "2006-01-02T15:04:05.000Z"
	h := newHarness(t, novaAct)
	call := func(method, path string, input any) reply {
		t.Helper()
		return h.rest(novaActModel, method, path, input)
	}
	ok := func(r reply, status int) map[string]any { t.Helper(); expect(t, r, status, ""); return r.body }
	refused := func(r reply, status int, code, member, value string) {
		t.Helper()
		expect(t, r, status, code)
		if r.body[member] != value {
			t.Fatalf("%s %v, want %s", member, r.raw, value)
		}
	}
	client := map[string]any{"modelId": "nova-act-latest", "clientInfo": map[string]any{"compatibilityVersion": 1}}
	start := func(definition string) string {
		t.Helper()
		return "/workflow-definitions/" + definition + "/workflow-runs/" + str(ok(call("PUT", "/workflow-definitions/"+definition+"/workflow-runs", client), 201)["workflowRunId"])
	}
	for _, name := range []string{"shop", "shop2"} {
		ok(call("PUT", "/workflow-definitions", map[string]any{"name": name}), 201)
	}
	refused(call("PUT", "/workflow-definitions", map[string]any{"name": "shop"}), 409, "ConflictException", "resourceId", "shop")
	refused(call("PUT", "/workflow-definitions", map[string]any{"name": "export", "exportConfig": map[string]any{"s3BucketName": "traces"}}), 400, "ValidationException", "reason", "FieldValidationFailed")
	refused(call("PUT", "/workflow-definitions/shop/workflow-runs", map[string]any{"modelId": "m", "clientInfo": client["clientInfo"], "logGroupName": "/runs"}), 400, "ValidationException", "reason", "FieldValidationFailed")

	run := start("shop")
	session := run + "/sessions/" + str(ok(call("PUT", run+"/sessions", map[string]any{}), 201)["sessionId"])
	first := session + "/acts/" + str(ok(call("PUT", session+"/acts", map[string]any{"task": "buy milk"}), 201)["actId"])
	h.now = h.now.Add(time.Hour)
	late := str(ok(call("PUT", session+"/acts", map[string]any{"task": "buy tea"}), 201)["actId"])

	// The run of one definition is not found below another one.
	other := strings.Replace(session, "/shop/", "/shop2/", 1)
	refused(call("PUT", other+"/acts", map[string]any{"task": "t"}), 404, "ResourceNotFoundException", "resourceType", "workflowRun")
	refused(call("PUT", strings.Replace(run, "/shop/", "/shop2/", 1)+"/sessions", map[string]any{}), 404, "ResourceNotFoundException", "resourceType", "workflowRun")
	refused(call("PUT", strings.Replace(first, "/shop/", "/shop2/", 1), map[string]any{"status": "FAILED"}), 404, "ResourceNotFoundException", "resourceType", "workflowRun")

	ok(call("PUT", first, map[string]any{"status": "PENDING_HUMAN_ACTION"}), 200)
	ok(call("PUT", first, map[string]any{"status": "FAILED", "error": map[string]any{"message": "no milk"}}), 200)
	ended := h.now
	h.now = h.now.Add(23 * time.Hour)
	ok(call("PUT", first, map[string]any{"status": "FAILED"}), 200)
	refused(call("PUT", first, map[string]any{"status": "RUNNING"}), 400, "ValidationException", "reason", "InvalidStatus")
	acts := func(query string) string {
		t.Helper()
		text := ""
		for _, item := range ok(call("POST", "/workflow-definitions/shop/acts"+query, map[string]any{"sortOrder": "Descending"}), 200)["actSummaries"].([]any) {
			act := item.(map[string]any)
			text += str(act["status"]) + " " + str(act["endedAt"]) + ";"
		}
		return text
	}
	failed := "FAILED " + ended.Format(stamp) + ";"
	if got := acts(""); got != "RUNNING ;"+failed {
		t.Fatalf("acts %q", got)
	}
	h.now = h.now.Add(time.Hour)
	timedOut := "TIMED_OUT " + h.now.Format(stamp) + ";"
	h.now = h.now.Add(time.Minute)
	if got := acts("?sessionId=" + session[len(session)-36:]); got != timedOut+failed {
		t.Fatalf("acts %q", got)
	}
	if got := acts("?workflowRunId="+late) + acts("?sessionId="+late); got != "" {
		t.Fatalf("acts of another run or session %q", got)
	}
	refused(call("PUT", session+"/acts/"+late, map[string]any{"status": "SUCCEEDED"}), 400, "ValidationException", "reason", "InvalidStatus")

	refused(call("PUT", run, map[string]any{"status": "DELETING"}), 400, "ValidationException", "reason", "InvalidStatus")
	ok(call("PUT", run, map[string]any{"status": "SUCCEEDED"}), 200)
	second := start("shop")
	h.now = h.now.Add(novaActRunTimeout)
	if got := ok(call("GET", second, nil), 200); got["status"] != "TIMED_OUT" || got["endedAt"] != h.now.Format(stamp) {
		t.Fatalf("run %v", got)
	}
	for path, input := range map[string]map[string]any{run + "/sessions": {}, session + "/acts": {"task": "t"}, second + "/sessions": {}} {
		refused(call("PUT", path, input), 409, "ConflictException", "resourceType", "workflowRun")
	}
	if got := ok(call("DELETE", "/workflow-definitions/shop", nil), 202); got["status"] != "DELETING" {
		t.Fatalf("delete %v", got)
	}
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&left); err != nil || left != 1 {
		t.Fatalf("%d rows left, %v", left, err)
	}
}

// TestNovaActAuthorizesDefinitionAndRun checks the two resource types that the
// service authorization reference requires, and that a refusal tells nothing.
func TestNovaActAuthorizesDefinitionAndRun(t *testing.T) {
	h := newHarness(t, novaAct)
	h.rest(novaActModel, "PUT", "/workflow-definitions", map[string]any{"name": "shop"})
	created := h.rest(novaActModel, "PUT", "/workflow-definitions/shop/workflow-runs", map[string]any{"modelId": "m", "clientInfo": map[string]any{"compatibilityVersion": 1}})
	definition := "arn:aws:nova-act:us-east-1:000000000000:workflow-definition/shop"
	missing := "00000000-0000-4000-8000-000000000000"
	for _, id := range []string{str(created.body["workflowRunId"]), missing} {
		run := "/workflow-definitions/shop/workflow-runs/" + id
		for action, request := range map[string]func() reply{
			"GetWorkflowRun":    func() reply { return h.rest(novaActModel, "GET", run, nil) },
			"UpdateWorkflowRun": func() reply { return h.rest(novaActModel, "PUT", run, map[string]any{"status": "FAILED"}) },
			"DeleteWorkflowRun": func() reply { return h.rest(novaActModel, "DELETE", run, nil) },
			"CreateSession":     func() reply { return h.rest(novaActModel, "PUT", run+"/sessions", nil) },
			"ListSessions":      func() reply { return h.rest(novaActModel, "POST", run, nil) },
			"CreateAct": func() reply {
				return h.rest(novaActModel, "PUT", run+"/sessions/"+missing+"/acts", map[string]any{"task": "t"})
			},
			"UpdateAct": func() reply {
				return h.rest(novaActModel, "PUT", run+"/sessions/"+missing+"/acts/"+missing, map[string]any{"status": "FAILED"})
			},
		} {
			for _, resource := range []string{definition, definition + "/workflow-run/" + id} {
				h.policy.deny = map[string]bool{"nova-act:" + action + " " + resource: true}
				if got := request(); got.status != 403 || strings.Contains(got.raw, "exist") {
					t.Fatalf("%s denied on %s: %d %s", action, resource, got.status, got.raw)
				}
			}
		}
	}
}
