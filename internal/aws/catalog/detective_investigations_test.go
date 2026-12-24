package catalog

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An investigation reports what the events recorded since its graph was
// created prove about one identity, and keeps it.
func TestDetectiveInvestigationReportsRecordedEvents(t *testing.T) {
	h := newTrailHarness(t, cloudTrail, guardDuty, detective)
	stop := func(principal, agent, trail string) {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("User-Agent", agent)
		w, done := h.engine.AuditNative(httptest.NewRecorder(), r, principal, NativeCall{Source: "cloudtrail.amazonaws.com", Name: "StopLogging", Region: "us-east-1"})
		if trail == "missing" {
			NoteError(w, "TrailNotFoundException", "")
			w.WriteHeader(400)
		} else {
			w.WriteHeader(200)
		}
		done()
	}
	detector := h.gdDetector("us-east-1")
	stop("intruder", "before", "audit") // in the second of the creation, and before it
	graph := detectiveNewGraph(t, h)
	const user = "arn:aws:iam::000000000000:user/team/intruder"
	start := func(entity string) reply {
		h.t.Helper()
		return h.detective("/investigations/startInvestigation", map[string]any{"GraphArn": graph, "EntityArn": entity,
			"ScopeStartTime": h.now.Add(-3 * time.Hour).Format(time.RFC3339), "ScopeEndTime": h.now.Format(time.RFC3339)})
	}
	expect(t, start(user), 404, "ResourceNotFoundException")
	expect(t, start("arn:aws:iam::000000000000:root"), 400, "ValidationException")
	stop("intruder", "usual", "audit")
	stop("colleague", "shared", "audit")
	h.now = h.now.Add(4 * time.Hour)
	stop("intruder", "usual", "audit")
	stop("intruder", "shared", "missing")
	stop("intruder", "new", "audit")
	supplied := syntheticEvent(h, time.Hour) // supplied evidence is not ingested
	supplied.EventSource, supplied.EventName, supplied.PrincipalARN = "cloudtrail.amazonaws.com", "StopLogging", user
	if _, err := supply(h, "us-east-1", supplied); err != nil {
		t.Fatal(err)
	}
	started := start(user)
	expect(t, started, 200, "")
	id := str(started.body["InvestigationId"])
	stop("intruder", "later", "audit")

	at := map[string]any{"GraphArn": graph, "InvestigationId": id}
	got := h.detective("/investigations/getInvestigation", at)
	expect(t, got, 200, "")
	if _, rated := got.body["Severity"]; rated || got.body["Status"] != "SUCCESSFUL" || got.body["EntityType"] != "IAM_USER" || got.body["EntityArn"] != user {
		t.Fatalf("investigation: %s", got.raw)
	}
	details := func(kind, member string) []map[string]any {
		h.t.Helper()
		out := []map[string]any{}
		input := map[string]any{"GraphArn": graph, "InvestigationId": id, "IndicatorType": kind, "MaxResults": 1}
		for {
			page := h.detective("/investigations/listIndicators", input)
			for _, item := range detectiveItems(t, page, "Indicators") {
				out = append(out, item["IndicatorDetail"].(map[string]any)[member].(map[string]any))
			}
			if page.body["NextToken"] == nil {
				return out
			}
			input["NextToken"] = page.body["NextToken"]
		}
	}
	tactics := details("TTP_OBSERVED", "TTPsObservedDetail")
	if len(tactics) != 1 || num(tactics[0]["APISuccessCount"]) != "2" || num(tactics[0]["APIFailureCount"]) != "1" ||
		!strings.Contains(str(tactics[0]["Procedure"]), "Simulator rule trail-logging-stopped, first seen in CloudTrail event ") {
		t.Fatalf("tactics: %v", tactics)
	}
	agents := details("NEW_USER_AGENT", "NewUserAgentDetail")
	if len(agents) != 2 || agents[0]["UserAgent"] != "shared" || agents[0]["IsNewForEntireAccount"] != false ||
		agents[1]["UserAgent"] != "new" || agents[1]["IsNewForEntireAccount"] != true {
		t.Fatalf("user agents: %v", agents)
	}
	// A refused call gives no finding, and the finding of "before" is not in the graph.
	findings := details("RELATED_FINDING", "RelatedFindingDetail")
	if len(findings) != 2 || findings[0]["Type"] != "Stealth:IAMUser/CloudTrailLoggingDisabled" || !strings.Contains(str(findings[0]["Arn"]), detector+"/finding/") {
		t.Fatalf("findings: %v", findings)
	}
	expect(t, h.detective("/investigations/listIndicators", map[string]any{"GraphArn": graph, "InvestigationId": id, "IndicatorType": "IMPOSSIBLE_TRAVEL"}), 400, "ValidationException")

	list := func(input map[string]any) reply {
		input["GraphArn"] = graph
		return h.detective("/investigations/listInvestigations", input)
	}
	expect(t, list(map[string]any{"FilterCriteria": map[string]any{"Severity": map[string]any{"Value": "HIGH"}}}), 400, "ValidationException")
	expect(t, h.detective("/investigations/updateInvestigationState", map[string]any{"GraphArn": graph, "InvestigationId": id, "State": "ARCHIVED"}), 200, "")
	archived := map[string]any{"FilterCriteria": map[string]any{"State": map[string]any{"Value": "ARCHIVED"}}}
	if a, b := detectiveItems(t, list(map[string]any{}), "InvestigationDetails"), detectiveItems(t, list(archived), "InvestigationDetails"); len(a) != 0 || len(b) != 1 || b[0]["InvestigationId"] != id {
		t.Fatalf("active %v, archived %v", a, b)
	}

	h.policy.deny["detective:GetInvestigation"] = true
	h.policy.calls = nil
	at["InvestigationId"] = strings.Repeat("0", 21) // a denied caller does not learn that it is missing
	expect(t, h.detective("/investigations/getInvestigation", at), 403, "AccessDeniedException")
	if len(h.policy.calls) != 1 || !strings.Contains(h.policy.calls[0], graph) {
		t.Fatalf("authorized on %v", h.policy.calls)
	}
	expect(t, h.detective("/graph/removal", map[string]any{"GraphArn": graph}), 200, "")
	if left := detectiveDump(t, h.db); left != "" {
		t.Fatalf("left after the graph: %s", left)
	}
}
