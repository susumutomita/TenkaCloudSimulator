package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestResilienceHubAssessmentExplainsTheSimulatorRules(t *testing.T) {
	h := rhHarness(t)
	post := func(path string, input map[string]any) reply { return h.rest("resiliencehub", "POST", path, input) }
	objective := func(rto, rpo int) map[string]any { return map[string]any{"rtoInSecs": rto, "rpoInSecs": rpo} }
	created := post("/create-resiliency-policy", map[string]any{"policyName": "gold", "tier": "Critical",
		"policy": map[string]any{"Software": objective(3600, 86400), "Hardware": objective(600, 300), "AZ": objective(600, 300)}})
	expect(t, created, 200, "")
	policy := str(created.body["policy"].(map[string]any)["policyArn"])
	app := h.rhApp("us-east-1", "shop")
	resource := func(name, kind string) string {
		return fmt.Sprintf(`{"logicalResourceId":{"identifier":%q},"type":%q,"name":%q}`, name, kind, name)
	}
	component := func(name, resources string) string {
		return fmt.Sprintf(`{"name":%q,"type":"AWS::ResilienceHub::AppComponent","resourceNames":[%s]}`, name, resources)
	}
	publish := func(components ...string) {
		h.rhPut(app, `{"resources":[`+strings.Join([]string{resource("web1", "AWS::EC2::Instance"), resource("web2", "AWS::EC2::Instance"), resource("orders", "AWS::DynamoDB::Table"),
			resource("daily", "AWS::Backup::BackupPlan"), resource("ledger", "AWS::RDS::DBInstance"), resource("cache", "AWS::ElastiCache::ReplicationGroup"), resource("old", "AWS::EC2::Volume")}, ",")+
			`],"appComponents":[`+strings.Join(components, ",")+`],"excludedResources":{"logicalResourceIds":[{"identifier":"old"}]}}`)
		expect(t, h.rh("PublishAppVersion", map[string]any{"appArn": app}), 200, "")
	}
	publish(component("web", `"web1","web2"`), component("data", `"orders","daily","old"`), component("books", `"ledger"`), component("cache", `"cache"`))
	start := func(version string) reply {
		return post("/start-app-assessment", map[string]any{"appArn": app, "appVersion": version, "assessmentName": "first", "tags": map[string]any{"team": "a"}})
	}

	// Refused before anything is stored: a draft, a version that does not
	// exist and a caller denied on the application.
	expect(t, start("draft"), 400, "ValidationException")
	expect(t, start("2"), 404, "ResourceNotFoundException")
	h.policy.deny["resiliencehub:StartAppAssessment "+app] = true
	expect(t, start("release"), 403, "AccessDeniedException")
	clear(h.policy.deny)
	if left := h.rest("resiliencehub", "GET", "/list-app-assessments", nil); left.status != 200 || len(left.body["assessmentSummaries"].([]any)) != 0 {
		t.Fatalf("a refused request stored an assessment: %s", left.raw)
	}

	assess := func(status string) (map[string]any, map[string]string) {
		t.Helper()
		started := start("release")
		expect(t, started, 200, "")
		arn := str(started.body["assessment"].(map[string]any)["assessmentArn"])
		described := post("/describe-app-assessment", map[string]any{"assessmentArn": arn})
		got := described.body["assessment"].(map[string]any)
		if got["complianceStatus"] != status || got["assessmentStatus"] != "Success" || !strings.HasPrefix(str(got["message"]), rhProvenance) {
			t.Fatalf("want %s: %s", status, described.raw)
		}
		rules, input := map[string]string{}, map[string]any{"assessmentArn": arn, "maxResults": 3}
		for more := true; more; {
			page := post("/list-app-component-compliances", input)
			expect(t, page, 200, "")
			for _, item := range page.body["componentCompliances"].([]any) {
				component := item.(map[string]any)
				for disruption, value := range component["compliance"].(map[string]any) {
					entry := value.(map[string]any)
					if !strings.HasPrefix(str(entry["message"]), rhProvenance) {
						t.Fatalf("no provenance: %v", entry)
					}
					rules[str(component["appComponentName"])+" "+disruption] = strings.TrimSuffix(fmt.Sprint(entry["complianceStatus"], " ", strings.TrimPrefix(str(entry["rpoReferenceId"]), rhRulePrefix)), " ")
				}
			}
			input["nextToken"], more = page.body["nextToken"], page.body["nextToken"] != nil
		}
		return got, rules
	}

	// Without a policy there is nothing to compare; a policy set later applies
	// to the next assessment.
	if got, rules := assess("MissingPolicy"); got["policy"] != nil || len(rules) != 0 {
		t.Fatalf("missing policy: %v %v", got, rules)
	}
	expect(t, post("/update-app", map[string]any{"appArn": app, "policyArn": policy}), 200, "")
	breached, rules := assess("PolicyBreached")
	if want := map[string]string{"web Software": "PolicyMet rebuild", "web Hardware": "PolicyMet second-resource", "web AZ": "PolicyBreached rebuild",
		"data Software": "PolicyMet restore", "data Hardware": "PolicyMet several-zones", "data AZ": "PolicyMet several-zones",
		"books Software": "PolicyBreached no-backup", "books Hardware": "PolicyBreached no-backup", "books AZ": "PolicyBreached no-backup",
		"cache Software": "NotApplicable", "cache Hardware": "NotApplicable", "cache AZ": "NotApplicable"}; fmt.Sprint(rules) != fmt.Sprint(want) {
		t.Fatalf("rules\n%v, want\n%v", rules, want)
	}
	if zone := breached["compliance"].(map[string]any)["AZ"].(map[string]any); zone["currentRtoInSecs"] != nil || !strings.Contains(str(zone["message"]), "cache") {
		t.Fatalf("the application counts its worst Application Component: %v", zone)
	}
	publish(component("data", `"orders","daily"`))
	assess("NotApplicable") // the other resources belong to no Application Component

	// Every read is authorized on the application; the application owns them.
	arn := str(breached["assessmentArn"])
	if !slices.Contains(h.policy.calls, "simulator-admin resiliencehub:ListAppComponentCompliances "+app) || !slices.Contains(h.policy.calls, "simulator-admin resiliencehub:TagResource "+arn) {
		t.Fatalf("authorized %v", h.policy.calls)
	}
	expect(t, post("/delete-app-assessment", map[string]any{"assessmentArn": arn}), 200, "")
	expect(t, post("/delete-app", map[string]any{"appArn": app}), 200, "")
	if left := h.rest("resiliencehub", "GET", "/list-app-assessments", nil); left.status != 200 || len(left.body["assessmentSummaries"].([]any)) != 0 {
		t.Fatalf("assessments outlive their application: %s", left.raw)
	}
}
