package catalog

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

const waFixture = `{"schemaVersion":"2021-11-01","name":"Operations","description":"Team standard","pillars":[{"id":"operations","name":"Operations","questions":[{"id":"inspections","title":"How often is the equipment checked?","description":"Review the current schedule.","choices":[{"id":"schedule","title":"Documented schedule","improvementPlan":{"displayText":"Create a schedule."}},{"id":"evidence","title":"Recorded checks","improvementPlan":{"displayText":"Log checks."}},{"id":"checks_no","title":"None of these"}],"riskRules":[{"condition":"schedule && evidence","risk":"NO_RISK"},{"condition":"(schedule || evidence) && !checks_no","risk":"MEDIUM_RISK"},{"condition":"default","risk":"HIGH_RISK"}]},{"id":"ownership","title":"Is an owner named?","description":"Inspect the registry.","choices":[{"id":"owner","title":"Named owner","improvementPlan":{"displayText":"Register an owner."}}],"riskRules":[{"condition":"owner","risk":"NO_RISK"},{"condition":"default","risk":"HIGH_RISK"}]}]}]}`

func TestWellArchitectedLensFormatAndRules(t *testing.T) {
	if _, err := waParseLens(waFixture); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{strings.Repeat(" ", 32769), "null", "[]", "{} {}", strings.Replace(waFixture, "schemaVersion", "SCHEMAVERSION", 1), strings.Replace(waFixture, "\"name\":", "\"name\": \"duplicate\", \"name\":", 1), strings.Replace(waFixture, "2021-11-01", "2019-01-01", 1), strings.Replace(waFixture, "evidence)", "unknown)", 1), strings.Replace(waFixture, "schedule && evidence", "schedule & evidence", 1), strings.Replace(waFixture, "(schedule || evidence)", "(schedule || evidence", 1), strings.Replace(waFixture, "inspections", "ownership", 1), strings.Replace(waFixture, "default", "schedule", 1), strings.Replace(waFixture, "displayText", "DISPLAYTEXT", 1)} {
		if _, err := waParseLens(s); err == nil {
			t.Errorf("accepted invalid lens %.70s", s)
		}
	}
	for _, clause := range []string{"a", "valid || absent", "valid &&", "valid valid", "valid )", strings.Repeat("!", 18) + "valid", strings.Repeat("a", 513)} {
		if _, err := waCondition(clause, map[string]bool{"valid": true}, nil); err == nil {
			t.Errorf("accepted %s", clause)
		}
	}
}

func TestWellArchitectedCustomAnswersAndImmutableMilestones(t *testing.T) {
	h := newHarness(t, wellArchitected)
	call := func(method, path string, body any, status int) map[string]any {
		t.Helper()
		r := h.rest("wellarchitected", method, path, body)
		if r.status != status {
			t.Fatalf("%s %s: wanted %d got %d %.500s", method, path, status, r.status, r.raw)
		}
		return r.body
	}
	importLens := map[string]any{"JSONString": waFixture, "ClientRequestToken": "import", "Tags": map[string]any{"team": "a"}}
	imp := call("PUT", "/importLens", importLens, 200)
	arn := imp["LensArn"].(string)
	if imp["Status"] != "COMPLETE" || call("PUT", "/importLens", importLens, 200)["LensArn"] != arn {
		t.Fatal(imp)
	}
	lensPath := "/lenses/" + url.PathEscape(arn)
	if l := call("GET", lensPath, nil, 200)["Lens"].(map[string]any); l["Name"] != "Operations" || l["Tags"].(map[string]any)["team"] != "a" {
		t.Fatal(l)
	}
	call("GET", "/lenses?LensStatus=DRAFT", nil, 200)
	work := map[string]any{"WorkloadName": "process", "Description": "factory processes", "Environment": "PRODUCTION", "AwsRegions": []any{"us-east-1"}, "Lenses": []any{arn}, "ClientRequestToken": "work"}
	call("POST", "/workloads", work, 409)
	pub := map[string]any{"LensVersion": "v1.0", "ClientRequestToken": "publish"}
	call("POST", lensPath+"/versions", pub, 200)
	call("POST", lensPath+"/versions", pub, 200)
	base := "/workloads/" + call("POST", "/workloads", work, 200)["WorkloadId"].(string)
	reviews := base + "/lensReviews"
	review := reviews + "/" + url.PathEscape(arn)
	answer := review + "/answers/inspections"
	get := func(path string) map[string]any { return call("GET", path, nil, 200) }
	checkRisk := func(path, want string) {
		t.Helper()
		a := get(path)["Answer"].(map[string]any)
		if a["Risk"] != want {
			t.Fatalf("risk %v want %s", a, want)
		}
	}
	checkRisk(answer, "UNANSWERED")
	update := func(choices []string, notes string) map[string]any {
		return call("PATCH", answer, map[string]any{"SelectedChoices": choices, "Notes": notes}, 200)["Answer"].(map[string]any)
	}
	if v := update([]string{"checks_no"}, "initial"); v["Risk"] != "HIGH" {
		t.Fatal(v)
	}
	saved := get(answer)
	counts := get(review)["LensReview"].(map[string]any)["RiskCounts"]
	if !reflect.DeepEqual(counts, map[string]any{"HIGH": json.Number("1"), "UNANSWERED": json.Number("1")}) {
		t.Fatal(counts)
	}
	if got := get(base)["Workload"].(map[string]any)["RiskCounts"]; !reflect.DeepEqual(got, counts) {
		t.Fatal(got)
	}
	call("PATCH", answer, map[string]any{"SelectedChoices": []any{"checks_no", "schedule"}}, 400)
	call("PATCH", answer, map[string]any{"SelectedChoices": []any{"outside"}}, 400)
	if !reflect.DeepEqual(get(answer), saved) {
		t.Fatal("invalid updates changed the answer")
	}
	mil := map[string]any{"MilestoneName": "Initial audit", "ClientRequestToken": "milestone"}
	if _, err := h.db.Exec("CREATE TRIGGER wa_fail_token BEFORE INSERT ON aws_wa_tokens WHEN NEW.operation='CreateMilestone' BEGIN SELECT RAISE(ABORT,'exercise fault'); END"); err != nil {
		t.Fatal(err)
	}
	call("POST", base+"/milestones", mil, 500)
	if got := call("POST", base+"/milestonesSummaries", map[string]any{}, 200)["MilestoneSummaries"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	if _, err := h.db.Exec("DROP TRIGGER wa_fail_token"); err != nil {
		t.Fatal(err)
	}
	if result := call("POST", base+"/milestones", mil, 200); result["MilestoneNumber"] != json.Number("1") {
		t.Fatal(result)
	}
	call("POST", base+"/milestones", mil, 200)
	if v := update([]string{"schedule"}, "follow-up"); v["Risk"] != "MEDIUM" {
		t.Fatal(v)
	}
	if v := update([]string{"schedule", "evidence"}, "complete"); v["Risk"] != "NONE" {
		t.Fatal(v)
	}
	call("PATCH", base, map[string]any{"Notes": "new-workload-note"}, 200)
	checkRisk(answer+"?MilestoneNumber=1", "HIGH")
	if !reflect.DeepEqual(get(review + "?MilestoneNumber=1")["LensReview"].(map[string]any)["RiskCounts"], counts) {
		t.Fatal("snapshot counts changed")
	}
	if m := get(base + "/milestones/1")["Milestone"].(map[string]any)["Workload"].(map[string]any); m["Notes"] == "new-workload-note" || !reflect.DeepEqual(m["RiskCounts"], counts) {
		t.Fatal(m)
	}
	page := get(review + "/answers?MaxResults=1")
	token := page["NextToken"].(string)
	next := get(review + "/answers?MaxResults=1&NextToken=" + token)
	if len(next["AnswerSummaries"].([]any)) != 1 || next["NextToken"] != nil {
		t.Fatal(next)
	}
	call("GET", review+"/answers?MilestoneNumber=1&NextToken="+token, nil, 400)
	call("DELETE", lensPath+"?ClientRequestToken=delete&LensStatus=ALL", nil, 409)
	beforeDetach := get(answer)
	beforeDetachCounts := get(review)["LensReview"].(map[string]any)["RiskCounts"]
	call("PATCH", base+"/disassociateLenses", map[string]any{"LensAliases": []string{arn}}, 200)
	call("GET", answer, nil, 404)
	if got := get(base)["Workload"].(map[string]any)["RiskCounts"]; got != nil {
		t.Fatalf("detached lens still contributes risk: %v", got)
	}
	checkRisk(answer+"?MilestoneNumber=1", "HIGH")
	call("PATCH", base+"/associateLenses", map[string]any{"LensAliases": []string{arn}}, 200)
	if !reflect.DeepEqual(get(answer), beforeDetach) {
		t.Fatal("reattaching the lens did not restore the current answer")
	}
	if got := get(review)["LensReview"].(map[string]any)["RiskCounts"]; !reflect.DeepEqual(got, beforeDetachCounts) {
		t.Fatalf("reattaching the lens did not restore risk: %v", got)
	}
	call("PATCH", answer, map[string]any{"IsApplicable": false, "Reason": "OUT_OF_SCOPE"}, 200)
	checkRisk(answer, "NOT_APPLICABLE")
	call("PATCH", base+"/disassociateLenses", map[string]any{"LensAliases": []string{arn}}, 200)
	call("DELETE", lensPath+"?ClientRequestToken=delete&LensStatus=ALL", nil, 200)
	checkRisk(answer+"?MilestoneNumber=1", "HIGH")
	call("DELETE", base+"?ClientRequestToken=clean", nil, 200)
	call("GET", base+"/milestones/1", nil, 404)
	for _, table := range []string{"aws_wa_lenses", "aws_wa_reviews", "aws_wa_detached_reviews", "aws_wa_milestones"} {
		var count int
		if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("cleanup %s count %d %v", table, count, err)
		}
	}
}

func TestWellArchitectedLensCapBoundaries(t *testing.T) {
	var lens waLens
	if err := json.Unmarshal([]byte(waFixture), &lens); err != nil {
		t.Fatal(err)
	}
	cases := []func(*waLens){
		func(l *waLens) { l.Pillars[0].Questions[0].Choices[0].Plan = nil },
		func(l *waLens) { l.Pillars[0].Questions[0].Choices[0].Plan.Text = strings.Repeat("a", 2049) },
		func(l *waLens) { l.Pillars[0].ID = strings.Repeat("i", 65) },
		func(l *waLens) { l.Pillars[0].Questions[0].Rules[0].Risk = "HIGH_RISK" },
		func(l *waLens) { l.Pillars[0].Questions[0].Description = "" },
	}
	for _, mutate := range cases {
		var l waLens
		if err := json.Unmarshal([]byte(waFixture), &l); err != nil {
			t.Fatal(err)
		}
		mutate(&l)
		s, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := waParseLens(string(s)); err == nil {
			t.Fatal("accepted unrepresentable lens")
		}
	}
}
