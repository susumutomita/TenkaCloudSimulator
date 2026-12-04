package catalog

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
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

// Reject a particular storage access on the same physical SQLite connection
// as the signed request. All other tables, constraints and transaction behavior
// are real. Removing the fault must allow the original request to succeed.
func TestWellArchitectedStorageFailuresAndRetry(t *testing.T) {
	cases := []struct {
		operation, table, column string
		action                   sqlite3.AuthorizerActionCode
	}{
		{"ImportLens", "aws_wa_tokens", "fingerprint", sqlite3.AUTH_READ},
		{"ImportLens", "aws_wa_lenses", "region", sqlite3.AUTH_READ},
		{"ImportLens", "aws_wa_lenses", "", sqlite3.AUTH_INSERT},
		{"ImportLens", "aws_wa_tokens", "", sqlite3.AUTH_DELETE},
		{"ImportLens", "aws_wa_tokens", "", sqlite3.AUTH_READ},
		{"ImportLens", "aws_wa_milestones", "snapshot", sqlite3.AUTH_READ},
		{"ImportLens", "aws_wa_lenses", "updated", sqlite3.AUTH_READ},
		{"ListLenses", "aws_wa_lenses", "spec", sqlite3.AUTH_READ},
		{"GetLens", "aws_wa_lenses", "tags", sqlite3.AUTH_READ},
		{"DeleteLens", "aws_wa_reviews", "lens", sqlite3.AUTH_READ},
		{"ListLensReviews", "aws_catalog_resources", "document", sqlite3.AUTH_READ},
		{"ListLensReviews", "aws_wa_reviews", "answers", sqlite3.AUTH_READ},
		{"ListMilestones", "aws_wa_milestones", "name", sqlite3.AUTH_READ},
		{"GetMilestone", "aws_wa_milestones", "snapshot", sqlite3.AUTH_READ},
		{"CreateMilestone", "aws_wa_milestones", "name", sqlite3.AUTH_READ},
		{"CreateMilestone", "aws_wa_milestones", "", sqlite3.AUTH_INSERT},
		{"AssociateLenses", "aws_wa_lenses", "version", sqlite3.AUTH_READ},
		{"AssociateLenses", "aws_wa_reviews", "", sqlite3.AUTH_INSERT},
		{"DisassociateLenses", "aws_wa_reviews", "", sqlite3.AUTH_DELETE},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/%s/%s/%d", tc.operation, tc.table, tc.column, tc.action), func(t *testing.T) {
			h := newHarness(t, wellArchitected)
			h.db.SetMaxOpenConns(1)
			a := waFixtureAPI{h}
			var req wellArchitectedMutation
			readOnly := false
			switch tc.operation {
			case "ListLenses", "GetLens", "ListLensReviews", "ListMilestones", "GetMilestone":
				readOnly = true
				mark := prepareWellArchitectedMutation(t, h, "CreateMilestone")
				a.call(mark.method, mark.path, mark.body, 200)
				base := strings.TrimSuffix(mark.path, "/milestones")
				lenses := a.call("GET", "/lenses", nil, 200)["LensSummaries"].([]any)
				arn := lenses[0].(map[string]any)["LensArn"].(string)
				switch tc.operation {
				case "ListLenses":
					req = wellArchitectedMutation{"GET", "/lenses", nil}
				case "GetLens":
					req = wellArchitectedMutation{"GET", "/lenses/" + url.PathEscape(arn), nil}
				case "ListLensReviews":
					req = wellArchitectedMutation{"GET", base + "/lensReviews", nil}
				case "ListMilestones":
					req = wellArchitectedMutation{"POST", base + "/milestonesSummaries", map[string]any{}}
				case "GetMilestone":
					req = wellArchitectedMutation{"GET", base + "/milestones/1", nil}
				}
			default:
				req = prepareWellArchitectedMutation(t, h, tc.operation)
			}
			before := wellArchitectedState(t, h.db)
			rejected := false
			setFailure := func(enabled bool) {
				conn, err := h.db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				err = conn.Raw(func(raw any) error {
					db := raw.(driver.Conn).Raw()
					if !enabled {
						return db.SetAuthorizer(nil)
					}
					return db.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, table, column, _, inner string) sqlite3.AuthorizerReturnCode {
						if action == tc.action && table == tc.table && column == tc.column && inner == "" {
							rejected = true
							return sqlite3.AUTH_DENY
						}
						return sqlite3.AUTH_OK
					})
				})
				closeErr := conn.Close()
				if err != nil || closeErr != nil {
					t.Fatal(err, closeErr)
				}
			}
			setFailure(true)
			response := h.rest("wellarchitected", req.method, req.path, req.body)
			setFailure(false)
			if !rejected || response.status != 500 || wellArchitectedState(t, h.db) != before {
				t.Fatalf("statement denied=%t, HTTP %d, unchanged state required: %s", rejected, response.status, response.raw)
			}
			a.call(req.method, req.path, req.body, 200)
			if unchanged := wellArchitectedState(t, h.db) == before; unchanged != readOnly {
				t.Fatalf("after successful retry, unchanged=%t readOnly=%t", unchanged, readOnly)
			}
		})
	}
}

func TestWellArchitectedRejectsInvalidLensAndTokenReuse(t *testing.T) {
	a := waFixtureAPI{newHarness(t, wellArchitected)}
	for _, raw := range []string{
		"", "{!", `{"name":!}`, strings.Repeat("[", 20) + strings.Repeat("]", 20),
		strings.Replace(waFixture, `"riskRules":[{"condition":"owner","risk":"NO_RISK"},{"condition":"default","risk":"HIGH_RISK"}]`, `"riskRules":[]`, 1),
	} {
		a.call("PUT", "/importLens", map[string]any{"JSONString": raw, "ClientRequestToken": "retry"}, 400)
	}
	imported := a.lens(waFixture, "retry")
	var receipt string
	if err := a.h.db.QueryRow("SELECT result FROM aws_wa_tokens WHERE token='retry'").Scan(&receipt); err != nil {
		t.Fatal(err)
	}
	a.sql("UPDATE aws_wa_tokens SET result='damaged' WHERE token='retry'")
	before := wellArchitectedState(t, a.h.db)
	a.call("PUT", "/importLens", map[string]any{"JSONString": waFixture, "ClientRequestToken": "retry"}, 500)
	if wellArchitectedState(t, a.h.db) != before {
		t.Fatal("unreadable receipt changed committed state")
	}
	a.sql("UPDATE aws_wa_tokens SET result=? WHERE token='retry'", receipt)
	if got := a.lens(waFixture, "retry"); got != imported {
		t.Fatalf("replay created another lens %s", got)
	}
	// A full receipt store cannot acknowledge a new import. Once one entry
	// expires, the same request can reclaim it and publish a single lens.
	a.sql(`WITH RECURSIVE counter(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM counter WHERE n<?)
 INSERT INTO aws_wa_tokens SELECT 'us-east-1','ImportLens','used-'||n,'x','{}',? FROM counter`, maxIdempotencyRows-1, a.h.now.Unix())
	body := map[string]any{"JSONString": waFixture, "ClientRequestToken": "new"}
	r := a.h.rest("wellarchitected", "PUT", "/importLens", body)
	expect(t, r, 402, "ServiceQuotaExceededException")
	if got := len(a.call("GET", "/lenses", nil, 200)["LensSummaries"].([]any)); got != 1 {
		t.Fatalf("unacknowledged import left %d lenses", got)
	}
	a.sql("UPDATE aws_wa_tokens SET created=? WHERE token='used-1'", a.h.now.Unix()-idempotencyLifetime)
	if next := a.lens(waFixture, "new"); next == imported || a.lens(waFixture, "new") != next {
		t.Fatal("expired slot did not permit one replayable new lens")
	}
}

func TestWellArchitectedDamagedMilestoneAndRiskRules(t *testing.T) {
	a := waFixtureAPI{newHarness(t, wellArchitected)}
	mark := prepareWellArchitectedMutation(t, a.h, "CreateMilestone")
	base := strings.TrimSuffix(mark.path, "/milestones")
	a.call("GET", mark.path+"/1", nil, 404)
	a.call(mark.method, mark.path, mark.body, 200)
	var savedSnapshot string
	if err := a.h.db.QueryRow("SELECT snapshot FROM aws_wa_milestones WHERE number=1").Scan(&savedSnapshot); err != nil {
		t.Fatal(err)
	}
	original := a.call("GET", mark.path+"/1", nil, 200)["Milestone"].(map[string]any)
	for _, snapshot := range []string{`{"Workload":null}`, `{"Workload":"not an object"}`} {
		a.sql("UPDATE aws_wa_milestones SET snapshot=? WHERE number=1", snapshot)
		a.call("POST", base+"/milestonesSummaries", map[string]any{}, 500)
	}
	a.sql("UPDATE aws_wa_milestones SET snapshot=? WHERE number=1", savedSnapshot)
	summaries := a.call("POST", base+"/milestonesSummaries", map[string]any{}, 200)["MilestoneSummaries"].([]any)
	if len(summaries) != 1 || summaries[0].(map[string]any)["MilestoneName"] != original["MilestoneName"] {
		t.Fatal("restoring the snapshot did not recover the original milestone", summaries)
	}
	lenses := a.call("GET", base+"/lensReviews", nil, 200)["LensReviewSummaries"].([]any)
	arn := lenses[0].(map[string]any)["LensArn"].(string)
	lensPath := base + "/lensReviews/" + url.PathEscape(arn)
	for _, broken := range []struct {
		from, to string
		status   int
	}{
		{"schedule && evidence", "unknown_choice", 400},
		{`"condition":"default","risk":"HIGH_RISK"`, `"condition":"schedule","risk":"HIGH_RISK"`, 500},
	} {
		a.sql("UPDATE aws_wa_lenses SET spec=? WHERE arn=?", strings.Replace(waFixture, broken.from, broken.to, 1), arn)
		before := wellArchitectedState(t, a.h.db)
		a.call("GET", lensPath+"/answers/inspections", nil, broken.status)
		a.call("GET", lensPath+"/answers", nil, broken.status)
		a.call("GET", base+"/lensReviews", nil, broken.status)
		a.call("PATCH", lensPath+"/answers/inspections", map[string]any{"Notes": "unsaved"}, broken.status)
		if wellArchitectedState(t, a.h.db) != before {
			t.Fatal("invalid stored rule partially changed the workload or answer")
		}
	}
	a.sql("UPDATE aws_wa_lenses SET spec=? WHERE arn=?", waFixture, arn)
	// A damaged review read back after the update must roll back the answer and its aggregate together.
	a.sql("CREATE TRIGGER damage_review AFTER UPDATE ON aws_wa_reviews BEGIN UPDATE aws_wa_reviews SET answers='null' WHERE workload=NEW.workload AND lens=NEW.lens; END")
	before := wellArchitectedState(t, a.h.db)
	a.call("PATCH", lensPath+"/answers/inspections", map[string]any{"Notes": "not saved"}, 500)
	if wellArchitectedState(t, a.h.db) != before {
		t.Fatal("unreadable updated review escaped the transaction")
	}
	a.sql("DROP TRIGGER damage_review")
	fixed := a.call("PATCH", lensPath+"/answers/inspections", map[string]any{"Notes": "saved"}, 200)["Answer"].(map[string]any)
	if fixed["Notes"] != "saved" || fixed["Risk"] != "HIGH" || original["MilestoneName"] != "audit" {
		t.Fatal(fixed, original)
	}
}

func TestWellArchitectedAttachmentAndMilestoneBudgets(t *testing.T) {
	a := waFixtureAPI{newHarness(t, wellArchitected)}
	var lens waLens
	if err := json.Unmarshal([]byte(waFixture), &lens); err != nil {
		t.Fatal(err)
	}
	// One imported lens remains below 32 KiB, but 19 of their immutable
	// definitions no longer fit in a single 512 KiB workload snapshot.
	q := lens.Pillars[0].Questions[1]
	q.Description = strings.Repeat("x", 1800)
	lens.Pillars[0].Questions = nil
	for n := 0; n < 15; n++ {
		q.ID = fmt.Sprintf("owner%02d", n)
		lens.Pillars[0].Questions = append(lens.Pillars[0].Questions, q)
	}
	raw, err := json.Marshal(lens)
	if err != nil {
		t.Fatal(err)
	}
	arns := make([]string, 20)
	base := a.work("wellarchitected")
	for n := range arns {
		token := fmt.Sprintf("lens%02d", n)
		arn := a.lens(string(raw), token)
		a.call("POST", "/lenses/"+url.PathEscape(arn)+"/versions", map[string]any{"LensVersion": "1", "ClientRequestToken": token}, 200)
		arns[n] = arn
		if n < 19 {
			a.call("PATCH", base+"/associateLenses", map[string]any{"LensAliases": []string{arn}}, 200)
		}
	}
	published := a.call("GET", "/lenses?LensStatus=PUBLISHED", nil, 200)["LensSummaries"].([]any)
	if len(published) != 20 {
		t.Fatalf("expected 20 published lenses, got %d", len(published))
	}
	before := wellArchitectedState(t, a.h.db)
	a.call("PATCH", base+"/associateLenses", map[string]any{"LensAliases": []string{arns[19]}}, 400)
	mark := map[string]any{"MilestoneName": "annual audit", "ClientRequestToken": "audit"}
	a.call("POST", base+"/milestones", mark, 402)
	if wellArchitectedState(t, a.h.db) != before {
		t.Fatal("a rejected association or oversize snapshot changed the workload")
	}
	// Free attachment slots and shrink the snapshot, then retry both operations.
	for _, arn := range arns[:10] {
		a.call("PATCH", base+"/disassociateLenses", map[string]any{"LensAliases": []string{arn}}, 200)
	}
	a.call("PATCH", base+"/associateLenses", map[string]any{"LensAliases": []string{arns[19]}}, 200)
	saved := a.call("POST", base+"/milestones", mark, 200)
	replay := a.call("POST", base+"/milestones", mark, 200)
	if saved["MilestoneNumber"] != json.Number("1") || replay["MilestoneNumber"] != saved["MilestoneNumber"] {
		t.Fatal(saved, replay)
	}
}
