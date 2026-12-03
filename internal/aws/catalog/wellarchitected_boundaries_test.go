package catalog

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

type waFixtureAPI struct{ h *harness }

func (a waFixtureAPI) call(method, path string, body any, status int) map[string]any {
	a.h.t.Helper()
	r := a.h.rest("wellarchitected", method, path, body)
	if r.status != status {
		a.h.t.Fatalf("%s %s got %d %s want %d", method, path, r.status, r.raw, status)
	}
	return r.body
}
func (a waFixtureAPI) lens(spec, token string) string {
	a.h.t.Helper()
	return a.call("PUT", "/importLens", map[string]any{"JSONString": spec, "ClientRequestToken": token}, 200)["LensArn"].(string)
}
func (a waFixtureAPI) work(arn string) string {
	a.h.t.Helper()
	return "/workloads/" + a.call("POST", "/workloads", map[string]any{"WorkloadName": "Operations", "Description": "Review operations", "Environment": "PREPRODUCTION", "Lenses": []string{arn}, "AwsRegions": []string{"us-east-1"}, "ClientRequestToken": "work"}, 200)["WorkloadId"].(string)
}
func (a waFixtureAPI) sql(stmt string, args ...any) {
	a.h.t.Helper()
	if _, err := a.h.db.Exec(stmt, args...); err != nil {
		a.h.t.Fatal(err)
	}
}
func TestWellArchitectedScopesLimitsAndFailureFrames(t *testing.T) {
	a := waFixtureAPI{newHarness(t, wellArchitected)}
	bad := map[string]any{"WorkloadName": "Invalid alias", "Description": "Bad ARN", "Environment": "PRODUCTION", "Lenses": []string{"arn:aws:ec2:us-east-1::lens/foreign"}, "ClientRequestToken": "wrong-arn"}
	a.call("POST", "/workloads", bad, 404)
	if rows := a.call("POST", "/workloadsSummaries", map[string]any{}, 200)["WorkloadSummaries"].([]any); len(rows) != 0 {
		t.Fatal("invalid ARN left a workload")
	}
	base := a.work("arn:aws:wellarchitected:us-east-1::lens/wellarchitected")
	mil := func(name, token string) map[string]any {
		return map[string]any{"MilestoneName": name, "ClientRequestToken": token}
	}
	a.call("POST", base+"/milestones", mil("Initial", "no-review"), 409)
	a.call("PUT", "/importLens", map[string]any{"JSONString": "{}", "ClientRequestToken": "invalid"}, 400)
	arn := a.lens(waFixture, "first")
	lp := "/lenses/" + url.PathEscape(arn)
	a.call("PUT", "/importLens", map[string]any{"JSONString": waFixture, "ClientRequestToken": "first", "Tags": map[string]string{"modified": "yes"}}, 409)
	a.call("PUT", "/importLens", map[string]any{"JSONString": waFixture, "LensAlias": arn, "ClientRequestToken": "existing"}, 400)
	a.call("GET", "/lenses/"+url.PathEscape(strings.Replace(arn, "us-east-1", "ap-northeast-1", 1)), nil, 404)
	a.call("GET", lp+"?LensVersion=absent", nil, 404)
	a.call("DELETE", lp+"?LensStatus=PUBLISHED&ClientRequestToken=delete", nil, 404)
	a.call("POST", lp+"/versions", map[string]any{"LensVersion": "invalid/version", "ClientRequestToken": "version"}, 400)
	a.h.policy.deny["wellarchitected:CreateLensVersion "+arn] = true
	publish := map[string]any{"LensVersion": "1.0", "ClientRequestToken": "version"}
	a.call("POST", lp+"/versions", publish, 403)
	delete(a.h.policy.deny, "wellarchitected:CreateLensVersion "+arn)
	a.sql("CREATE TRIGGER wa_skip_publish BEFORE UPDATE ON aws_wa_lenses BEGIN SELECT RAISE(IGNORE); END")
	a.call("POST", lp+"/versions", publish, 500)
	a.sql("DROP TRIGGER wa_skip_publish")
	a.call("POST", lp+"/versions", publish, 200)
	a.call("POST", lp+"/versions", map[string]any{"LensVersion": "2", "ClientRequestToken": "again"}, 409)
	if len(a.call("GET", "/lenses?LensType=AWS_OFFICIAL", nil, 200)["LensSummaries"].([]any)) != 0 {
		t.Fatal("official lenses appeared")
	}
	a.call("GET", lp, nil, 200)
	missing := strings.TrimSuffix(arn, arn[len(arn)-32:]) + strings.Repeat("0", 32)
	for _, aliases := range [][]string{{missing}, {strings.Replace(arn, "us-east-1", "ap-northeast-1", 1)}} {
		a.call("PATCH", base+"/associateLenses", map[string]any{"LensAliases": aliases}, 404)
	}
	a.call("PATCH", base+"/disassociateLenses", map[string]any{"LensAliases": []string{arn}}, 404)
	a.call("PATCH", base+"/associateLenses", map[string]any{"LensAliases": []string{arn, arn}}, 400)
	if len(a.call("GET", base+"/lensReviews", nil, 200)["LensReviewSummaries"].([]any)) != 0 {
		t.Fatal("failed batch partially attached")
	}
	a.call("PATCH", base+"/associateLenses", map[string]any{"LensAliases": []string{arn}}, 200)
	rp := base + "/lensReviews/" + url.PathEscape(arn)
	answer := rp + "/answers/inspections"
	a.call("GET", rp+"/answers/missing", nil, 404)
	a.call("GET", rp+"/answers?QuestionPriority=PRIORITIZED", nil, 400)
	rows := a.call("GET", rp+"/answers?PillarId=unsupported", nil, 200)["AnswerSummaries"].([]any)
	if len(rows) != 0 {
		t.Fatal(rows)
	}
	for _, input := range []map[string]any{{"ChoiceUpdates": map[string]any{"schedule": map[string]any{"Status": "SELECTED"}}}, {"Reason": "OUT_OF_SCOPE"}, {"SelectedChoices": []string{"schedule"}, "IsApplicable": false}} {
		a.call("PATCH", answer, input, 400)
	}
	a.call("PATCH", answer, map[string]any{"IsApplicable": false}, 200)
	a.call("PATCH", answer, map[string]any{"IsApplicable": true}, 200)
	a.sql("CREATE TRIGGER wa_skip_answer BEFORE UPDATE ON aws_wa_reviews BEGIN SELECT RAISE(IGNORE); END")
	a.call("PATCH", answer, map[string]any{"Notes": "unsaved"}, 500)
	a.sql("DROP TRIGGER wa_skip_answer")
	if a.call("GET", answer, nil, 200)["Answer"].(map[string]any)["Notes"] != nil {
		t.Fatal("ignored answer write leaked")
	}
	a.call("POST", base+"/milestones", mil("First mark", "mark"), 200)
	a.call("POST", base+"/milestones", mil("First mark", "mark-again"), 409)
	for n := 2; n <= 100; n++ {
		name := fmt.Sprintf("Audit %03d", n)
		a.call("POST", base+"/milestones", mil(name, name), 200)
	}
	r := a.h.rest("wellarchitected", "POST", base+"/milestones", mil("Overflow mark", "overflow"))
	expect(t, r, 402, "ServiceQuotaExceededException")
	if m := a.call("GET", base+"/milestones/100", nil, 200)["Milestone"].(map[string]any); m["MilestoneName"] != "Audit 100" {
		t.Fatal(m)
	}
	page := a.call("POST", base+"/milestonesSummaries", map[string]any{"MaxResults": 50}, 200)
	if len(page["MilestoneSummaries"].([]any)) != 50 {
		t.Fatal(page)
	}
	next := a.call("POST", base+"/milestonesSummaries", map[string]any{"MaxResults": 50, "NextToken": page["NextToken"]}, 200)
	if next["NextToken"] != nil {
		t.Fatal(next)
	}
	// Damage only test-owned persisted input and prove rejection rather than partial projected output.
	a.sql("UPDATE aws_wa_milestones SET snapshot='broken' WHERE number=100")
	a.call("GET", base+"/milestones/100", nil, 500)
	a.call("POST", base+"/milestonesSummaries", map[string]any{}, 500)
	a.sql("UPDATE aws_wa_reviews SET answers='null'")
	a.call("GET", answer, nil, 500)
	a.sql("UPDATE aws_wa_reviews SET answers='{}'")
	a.sql("UPDATE aws_wa_lenses SET tags='broken' WHERE arn=?", arn)
	a.call("GET", lp, nil, 500)
	a.call("GET", "/lenses", nil, 500)
	a.sql("UPDATE aws_wa_lenses SET tags='{}'")
	a.sql("UPDATE aws_wa_lenses SET spec='broken' WHERE arn=?", arn)
	a.call("GET", lp, nil, 500)
	a.call("GET", answer, nil, 500)
	a.sql("UPDATE aws_wa_lenses SET spec=? WHERE arn=?", waFixture, arn)
	a.call("DELETE", base+"?ClientRequestToken=finish", nil, 200)
	a.call("DELETE", lp+"?LensStatus=ALL&ClientRequestToken=finish", nil, 200)
	a.call("GET", lp, nil, 404)
}
func TestWellArchitectedActualDocumentAndStorageBudgets(t *testing.T) {
	a := waFixtureAPI{newHarness(t, wellArchitected)}
	var spec waLens
	if err := json.Unmarshal([]byte(waFixture), &spec); err != nil {
		t.Fatal(err)
	}
	proto := spec.Pillars[0].Questions[1]
	spec.Pillars = nil
	for n := 0; n < 2; n++ {
		p := waPillar{ID: fmt.Sprintf("pillar%d", n), Name: "Team"}
		for k := 0; k < 20; k++ {
			q := proto
			q.ID = fmt.Sprintf("question%02d", 20*n+k)
			p.Questions = append(p.Questions, q)
		}
		spec.Pillars = append(spec.Pillars, p)
	}
	doc, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	arn := a.lens(string(doc), "lens")
	lensPath := "/lenses/" + url.PathEscape(arn)
	a.call("POST", lensPath+"/versions", map[string]any{"LensVersion": "1", "ClientRequestToken": "version"}, 200)
	w := a.work(arn)
	prefix := w + "/lensReviews/" + url.PathEscape(arn) + "/answers/"
	failed := false
	notes := strings.Repeat("文", 680)
	for k := 0; k < 40; k++ {
		path := prefix + fmt.Sprintf("question%02d", k)
		r := a.h.rest("wellarchitected", "PATCH", path, map[string]any{"Notes": notes})
		if r.status >= 400 {
			expect(t, r, 400, "ValidationException")
			if k < 30 {
				t.Fatal(r)
			}
			if a.call("GET", path, nil, 200)["Answer"].(map[string]any)["Notes"] != nil {
				t.Fatal("over-budget notes survived")
			}
			failed = true
			break
		}
	}
	if !failed {
		t.Fatal("per-review storage limit was not enforced")
	}
	for i := 1; i < 100; i++ {
		a.lens(waFixture, fmt.Sprintf("draft%d", i))
	}
	r := a.h.rest("wellarchitected", "PUT", "/importLens", map[string]any{"JSONString": waFixture, "ClientRequestToken": "overflow"})
	expect(t, r, 402, "ServiceQuotaExceededException")
	var n int
	if err := a.h.db.QueryRow("SELECT count(*) FROM aws_wa_lenses").Scan(&n); err != nil || n != 100 {
		t.Fatalf("lens capacity %d %v", n, err)
	}
	// Persisted rows retain their real byte costs; a large prior record simulates an already exhausted team quota.
	a.sql("UPDATE aws_wa_lenses SET spec=zeroblob(16777216) WHERE arn=(SELECT arn FROM aws_wa_lenses WHERE arn!=? LIMIT 1)", arn)
	s := a.h.rest("wellarchitected", "PATCH", prefix+"question00", map[string]any{"Notes": "must roll back"})
	expect(t, s, 400, "ValidationException")
	if got := a.call("GET", prefix+"question00", nil, 200)["Answer"].(map[string]any)["Notes"]; got != notes {
		t.Fatal("capacity failure changed earlier notes")
	}
}
