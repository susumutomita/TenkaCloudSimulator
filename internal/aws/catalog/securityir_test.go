package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

var irTeam = []any{
	map[string]any{"name": "Alice", "jobTitle": "Lead", "email": "alice@example.com"},
	map[string]any{"name": "Bobby", "jobTitle": "Engineer", "email": "bob@example.com"},
}

// irIn sends one Security Incident Response request signed for a Region.
func irIn(h *harness, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "security-ir", region)
	return h.do(req)
}

func irHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, securityIncidentResponse)
	expect(t, irIn(h, "us-east-1", "POST", "/v1/membership", map[string]any{"membershipName": "team-ir", "incidentResponseTeam": irTeam}), 201, "")
	return h
}

func (h *harness) ir(method, path string, input any) reply {
	h.t.Helper()
	return irIn(h, "us-east-1", method, path, input)
}

func irCase(extra map[string]any) map[string]any {
	input := map[string]any{
		"resolverType": "Self", "title": "Suspicious sign-ins", "description": "Console sign-ins from unknown addresses",
		"engagementType": "Security Incident", "reportedIncidentStartDate": 1760000000,
		"impactedAccounts": []any{"000000000000"},
		"watchers":         []any{map[string]any{"email": "watcher@example.com", "name": "Wanda", "jobTitle": "Analyst"}},
	}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

func (h *harness) irCreate(extra map[string]any) string {
	h.t.Helper()
	r := h.ir("POST", "/v1/create-case", irCase(extra))
	expect(h.t, r, 201, "")
	return str(r.body["caseId"])
}

func (h *harness) irGet(id string) map[string]any {
	h.t.Helper()
	r := h.ir("GET", "/v1/cases/"+id+"/get-case", nil)
	expect(h.t, r, 200, "")
	return r.body
}

func irDump(t *testing.T, h *harness) string {
	t.Helper()
	rows, err := h.db.Query("SELECT kind,id,document,tags,generation FROM aws_catalog_resources WHERE service='security-ir' ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var kind, id, doc, tags string
		var gen int64
		if err := rows.Scan(&kind, &id, &doc, &tags, &gen); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s %s %s %s %d\n", kind, id, doc, tags, gen)
	}
	return out.String()
}

func TestSecurityIRCaseLifecycleOverTheOfficialWire(t *testing.T) {
	h := irHarness(t)
	created := h.ir("POST", "/v1/create-case", irCase(map[string]any{"tags": map[string]any{"team": "red"}, "impactedServices": []any{"Amazon S3"}, "impactedAwsRegions": []any{map[string]any{"region": "us-west-2"}}, "threatActorIpAddresses": []any{map[string]any{"ipAddress": "203.0.113.7", "userAgent": "curl/8"}}}))
	expect(t, created, 201, "")
	id := str(created.body["caseId"])
	if len(id) != 10 || strings.Trim(id, "0123456789") != "" {
		t.Fatalf("case id %q is not a 10-digit number", id)
	}
	got := h.irGet(id)
	want := map[string]any{
		"caseArn": "arn:aws:security-ir:us-east-1:000000000000:case/" + id, "caseStatus": "Submitted", "resolverType": "Self",
		"title": "Suspicious sign-ins", "engagementType": "Security Incident", "impactedServices": []any{"Amazon S3"},
		"impactedAccounts": []any{"000000000000"}, "impactedAwsRegions": []any{map[string]any{"region": "us-west-2"}},
		"watchers":               []any{map[string]any{"email": "watcher@example.com", "name": "Wanda", "jobTitle": "Analyst"}},
		"threatActorIpAddresses": []any{map[string]any{"ipAddress": "203.0.113.7", "userAgent": "curl/8"}},
	}
	for key, value := range want {
		if !reflect.DeepEqual(got[key], value) {
			t.Fatalf("GetCase %s = %#v, want %#v", key, got[key], value)
		}
	}
	for _, absent := range []string{"closedDate", "closureCode", "pendingAction", "caseAttachments", "caseMetadata", "actualIncidentStartDate"} {
		if _, present := got[absent]; present {
			t.Fatalf("GetCase fabricated %s: %v", absent, got)
		}
	}
	if got["reportedIncidentStartDate"] != json.Number("1760000000") || got["createdDate"] != json.Number(fmt.Sprint(h.now.Unix())) || got["lastUpdatedDate"] != got["createdDate"] {
		t.Fatalf("timestamps are not epoch seconds: %v", got)
	}
	tags := h.ir("GET", "/v1/tags/"+url.PathEscape("arn:aws:security-ir:us-east-1:000000000000:case/"+id), nil)
	expect(t, tags, 200, "")
	if !reflect.DeepEqual(tags.body["tags"], map[string]any{"team": "red"}) {
		t.Fatalf("case tags %v", tags.body)
	}

	h.now = h.now.Add(time.Hour)
	expect(t, h.ir("POST", "/v1/cases/"+id+"/update-case-status", map[string]any{"caseStatus": "Detection and Analysis"}), 201, "")
	status := h.ir("POST", "/v1/cases/"+id+"/update-case-status", map[string]any{"caseStatus": "Post-incident Activities"})
	expect(t, status, 201, "")
	if status.body["caseStatus"] != "Post-incident Activities" {
		t.Fatalf("UpdateCaseStatus output %v", status.body)
	}
	update := h.ir("POST", "/v1/cases/"+id+"/update-case", map[string]any{
		"title": "Renamed", "actualIncidentStartDate": 1760000100, "engagementType": "Investigation",
		"watchersToAdd":                  []any{map[string]any{"email": "second@example.com"}},
		"watchersToDelete":               []any{map[string]any{"email": "watcher@example.com"}},
		"impactedServicesToAdd":          []any{"AWS IAM"},
		"threatActorIpAddressesToAdd":    []any{map[string]any{"ipAddress": "198.51.100.9"}},
		"threatActorIpAddressesToDelete": []any{map[string]any{"ipAddress": "203.0.113.7", "userAgent": "curl/8"}},
		"impactedAwsRegionsToDelete":     []any{map[string]any{"region": "us-west-2"}},
		"impactedAccountsToAdd":          []any{"111111111111"},
	})
	expect(t, update, 200, "")
	got = h.irGet(id)
	if got["title"] != "Renamed" || got["engagementType"] != "Investigation" || got["actualIncidentStartDate"] != json.Number("1760000100") ||
		!reflect.DeepEqual(got["watchers"], []any{map[string]any{"email": "second@example.com"}}) ||
		!reflect.DeepEqual(got["impactedServices"], []any{"Amazon S3", "AWS IAM"}) ||
		!reflect.DeepEqual(got["threatActorIpAddresses"], []any{map[string]any{"ipAddress": "198.51.100.9"}}) ||
		!reflect.DeepEqual(got["impactedAccounts"], []any{"000000000000", "111111111111"}) ||
		got["caseStatus"] != "Post-incident Activities" || got["createdDate"] == got["lastUpdatedDate"] {
		t.Fatalf("UpdateCase result %v", got)
	}
	if regions, _ := got["impactedAwsRegions"].([]any); len(regions) != 0 {
		t.Fatalf("deleted region remains: %v", got["impactedAwsRegions"])
	}

	h.now = h.now.Add(time.Hour)
	closed := h.ir("POST", "/v1/cases/"+id+"/close-case", nil)
	expect(t, closed, 200, "")
	if closed.body["caseStatus"] != "Closed" || closed.body["closedDate"] != json.Number(fmt.Sprint(h.now.Unix())) {
		t.Fatalf("CloseCase output %v", closed.body)
	}
	before := irDump(t, h)
	for _, c := range []struct{ path, op string }{{"close-case", ""}, {"update-case", "title"}, {"update-case-status", "status"}} {
		var body any
		switch c.op {
		case "title":
			body = map[string]any{"title": "late"}
		case "status":
			body = map[string]any{"caseStatus": "Detection and Analysis"}
		}
		r := h.ir("POST", "/v1/cases/"+id+"/"+c.path, body)
		expect(t, r, 409, "ConflictException")
		if r.body["resourceId"] != id || r.body["resourceType"] != "case" {
			t.Fatalf("conflict lacks its modeled members: %v", r.body)
		}
	}
	if irDump(t, h) != before {
		t.Fatal("refused writes on a closed case changed stored state")
	}
	if got = h.irGet(id); got["caseStatus"] != "Closed" || got["closedDate"] != closed.body["closedDate"] {
		t.Fatalf("closed case %v", got)
	}
}

func TestSecurityIRStatusTransitionsFollowTheSelfManagedTable(t *testing.T) {
	h := irHarness(t)
	statuses := []string{"Submitted", "Detection and Analysis", "Containment, Eradication and Recovery", "Post-incident Activities"}
	for _, from := range statuses {
		for _, to := range statuses {
			id := h.irCreate(nil)
			move := func(status string) reply {
				return h.ir("POST", "/v1/cases/"+id+"/update-case-status", map[string]any{"caseStatus": status})
			}
			if from != "Submitted" {
				expect(t, move("Detection and Analysis"), 201, "")
				if from != "Detection and Analysis" {
					expect(t, move(from), 201, "")
				}
			}
			before := irDump(t, h)
			r := move(to)
			// The pinned reference allows Submitted only to move to Detection and Analysis.
			if from != to && to != "Submitted" && (from != "Submitted" || to == "Detection and Analysis") {
				expect(t, r, 201, "")
				if h.irGet(id)["caseStatus"] != to {
					t.Fatalf("%s -> %s not stored", from, to)
				}
			} else {
				expect(t, r, 409, "ConflictException")
				if irDump(t, h) != before {
					t.Fatalf("refused %s -> %s changed state", from, to)
				}
			}
		}
	}
	id := h.irCreate(nil)
	for _, status := range []string{"Closed", "Acknowledged", "Ready to Close"} {
		expect(t, h.ir("POST", "/v1/cases/"+id+"/update-case-status", map[string]any{"caseStatus": status}), 400, "ValidationException")
	}
}

func TestSecurityIRCreateRefusalsLeaveNoCase(t *testing.T) {
	h := irHarness(t)
	for name, extra := range map[string]map[string]any{
		"aws resolver":       {"resolverType": "AWS"},
		"repeated watcher":   {"watchers": []any{map[string]any{"email": "A@example.com"}, map[string]any{"email": "a@example.com"}}},
		"repeated account":   {"impactedAccounts": []any{"000000000000", "000000000000"}},
		"short account":      {"impactedAccounts": []any{"123"}},
		"bad engagement":     {"engagementType": "Other"},
		"empty title":        {"title": ""},
		"too many watchers":  {"watchers": manyWatchers(31)},
		"unknown member":     {"caseMetadata": []any{map[string]any{"key": "k", "value": "v"}}},
		"bad address":        {"threatActorIpAddresses": []any{map[string]any{"ipAddress": "not-an-ip"}}},
		"unmodeled resolver": {"resolverType": "Other"},
	} {
		r := h.ir("POST", "/v1/create-case", irCase(extra))
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: got %d %s %s", name, r.status, r.code(), r.raw)
		}
		if r.body["reason"] == nil {
			t.Fatalf("%s: ValidationException lacks its required reason: %s", name, r.raw)
		}
	}
	if rows := irDump(t, h); strings.Contains(rows, "case ") {
		t.Fatalf("refused CreateCase stored a case:\n%s", rows)
	}
	if list := h.ir("POST", "/v1/list-cases", map[string]any{}); list.body["total"] != json.Number("0") {
		t.Fatalf("empty list %v", list.body)
	}
}

func manyWatchers(n int) []any {
	out := []any{}
	for i := 0; i < n; i++ {
		out = append(out, map[string]any{"email": fmt.Sprintf("w%d@example.com", i)})
	}
	return out
}

func TestSecurityIRCreateRequiresAnActiveMembershipInTheRegion(t *testing.T) {
	h := newHarness(t, securityIncidentResponse)
	r := irIn(h, "us-east-1", "POST", "/v1/create-case", irCase(nil))
	expect(t, r, 400, "SecurityIncidentResponseNotActiveException")
	membership := irIn(h, "us-east-1", "POST", "/v1/membership", map[string]any{"membershipName": "team-ir", "incidentResponseTeam": irTeam})
	expect(t, membership, 201, "")
	// Region isolation: the membership belongs to us-east-1 only.
	expect(t, irIn(h, "ap-northeast-1", "POST", "/v1/create-case", irCase(nil)), 400, "SecurityIncidentResponseNotActiveException")
	created := irIn(h, "us-east-1", "POST", "/v1/create-case", irCase(nil))
	expect(t, created, 201, "")
	id := str(created.body["caseId"])
	expect(t, irIn(h, "ap-northeast-1", "GET", "/v1/cases/"+id+"/get-case", nil), 404, "ResourceNotFoundException")
	expect(t, irIn(h, "ap-northeast-1", "POST", "/v1/cases/"+id+"/close-case", nil), 404, "ResourceNotFoundException")
	if list := irIn(h, "ap-northeast-1", "POST", "/v1/list-cases", map[string]any{}); list.body["total"] != json.Number("0") {
		t.Fatalf("another Region lists %v", list.body)
	}
	// A cancelled membership refuses new cases but keeps the old ones usable.
	expect(t, irIn(h, "us-east-1", "PUT", "/v1/membership/"+str(membership.body["membershipId"]), nil), 200, "")
	before := irDump(t, h)
	expect(t, irIn(h, "us-east-1", "POST", "/v1/create-case", irCase(nil)), 400, "SecurityIncidentResponseNotActiveException")
	if irDump(t, h) != before {
		t.Fatal("refused CreateCase changed state")
	}
	expect(t, irIn(h, "us-east-1", "POST", "/v1/cases/"+id+"/update-case-status", map[string]any{"caseStatus": "Detection and Analysis"}), 201, "")
}

func TestSecurityIRActiveSelfManagedCaseQuota(t *testing.T) {
	h := irHarness(t)
	ids := []string{}
	for i := 0; i < securityIRActiveCaseQuota; i++ {
		ids = append(ids, h.irCreate(nil))
	}
	before := irDump(t, h)
	r := h.ir("POST", "/v1/create-case", irCase(nil))
	expect(t, r, 402, "ServiceQuotaExceededException")
	if r.body["serviceCode"] != "security-ir" || r.body["resourceType"] != "case" || r.body["resourceId"] != "us-east-1" {
		t.Fatalf("quota exception members %v", r.body)
	}
	if irDump(t, h) != before {
		t.Fatal("refused CreateCase changed state")
	}
	// Another Region has its own quota, and a closed case frees a slot.
	expect(t, irIn(h, "ap-northeast-1", "POST", "/v1/membership", map[string]any{"membershipName": "tokyo-ir", "incidentResponseTeam": irTeam}), 201, "")
	expect(t, irIn(h, "ap-northeast-1", "POST", "/v1/create-case", irCase(nil)), 201, "")
	expect(t, h.ir("POST", "/v1/cases/"+ids[0]+"/close-case", nil), 200, "")
	h.irCreate(nil)
	expect(t, h.ir("POST", "/v1/create-case", irCase(nil)), 402, "ServiceQuotaExceededException")
	if total := h.ir("POST", "/v1/list-cases", map[string]any{}).body["total"]; total != json.Number("101") {
		t.Fatalf("total counts open and closed cases, got %v", total)
	}
}

func TestSecurityIRStoredCaseLimitCountsClosedCases(t *testing.T) {
	h := irHarness(t)
	for i := 0; i < securityIRStoredCaseLimit; i++ {
		id := h.irCreate(nil)
		expect(t, h.ir("POST", "/v1/cases/"+id+"/close-case", nil), 200, "")
	}
	r := h.ir("POST", "/v1/create-case", irCase(nil))
	expect(t, r, 402, "ServiceQuotaExceededException")
	if strings.Count(irDump(t, h), "case ") != securityIRStoredCaseLimit {
		t.Fatal("refused CreateCase stored a case")
	}
}

func TestSecurityIRUpdateCaseRefusalsChangeNothing(t *testing.T) {
	h := irHarness(t)
	id := h.irCreate(nil)
	other := h.irCreate(nil)
	update := func(body map[string]any) reply { return h.ir("POST", "/v1/cases/"+id+"/update-case", body) }
	before := irDump(t, h)
	watcher := func(email string) []any { return []any{map[string]any{"email": email}} }
	for name, body := range map[string]map[string]any{
		"case metadata":             {"caseMetadata": []any{map[string]any{"key": "k", "value": "v"}}},
		"add existing watcher":      {"watchersToAdd": watcher("WATCHER@example.com")},
		"delete unknown watcher":    {"watchersToDelete": watcher("nobody@example.com")},
		"delete with other name":    {"watchersToDelete": []any{map[string]any{"email": "watcher@example.com", "name": "Someone else"}}},
		"add and delete same":       {"watchersToAdd": watcher("new@example.com"), "watchersToDelete": watcher("new@example.com")},
		"repeated delete":           {"impactedServicesToDelete": []any{"a1", "a1"}},
		"repeated add":              {"impactedAccountsToAdd": []any{"111111111111", "111111111111"}},
		"unknown member":            {"closureCode": "Duplicate"},
		"too many watchers":         {"watchersToAdd": manyWatchers(30)},
		"title and bad delete":      {"title": "changed", "impactedAwsRegionsToDelete": []any{map[string]any{"region": "eu-west-1"}}},
		"empty title":               {"title": ""},
		"delete missing address ua": {"threatActorIpAddressesToDelete": []any{map[string]any{"ipAddress": "203.0.113.1"}}},
	} {
		r := update(body)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: got %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	if irDump(t, h) != before {
		t.Fatal("refused UpdateCase changed stored state")
	}
	// A watcher is matched by email without regard to case.
	expect(t, update(map[string]any{"watchersToDelete": watcher("WATCHER@EXAMPLE.com")}), 200, "")
	if w, _ := h.irGet(id)["watchers"].([]any); len(w) != 0 {
		t.Fatalf("case-insensitive delete left %v", w)
	}
	expect(t, h.ir("POST", "/v1/cases/9999999999/update-case", map[string]any{"title": "x"}), 404, "ResourceNotFoundException")
	expect(t, h.ir("POST", "/v1/cases/"+other+"/update-case", map[string]any{"title": "ok"}), 200, "")
	if h.irGet(id)["title"] != "Suspicious sign-ins" {
		t.Fatal("update leaked to another case")
	}
}

func TestSecurityIRClientTokenReplayAndMismatch(t *testing.T) {
	h := irHarness(t)
	input := irCase(map[string]any{"clientToken": "token-1"})
	first := h.ir("POST", "/v1/create-case", input)
	expect(t, first, 201, "")
	again := h.ir("POST", "/v1/create-case", input)
	expect(t, again, 201, "")
	if first.body["caseId"] != again.body["caseId"] || strings.Count(irDump(t, h), "case ") != 1 {
		t.Fatalf("replay created a second case: %v %v", first.body, again.body)
	}
	expect(t, h.ir("POST", "/v1/create-case", irCase(map[string]any{"clientToken": "token-1", "title": "different"})), 409, "ConflictException")
	if strings.Count(irDump(t, h), "case ") != 1 {
		t.Fatal("mismatched token created a case")
	}
	// After the 24-hour token lifetime the token no longer pins the request.
	h.now = h.now.Add(25 * time.Hour)
	expect(t, h.ir("POST", "/v1/create-case", irCase(map[string]any{"clientToken": "token-1", "title": "different"})), 201, "")
}

func TestSecurityIRListCasesPagesAndBindsTokens(t *testing.T) {
	h := irHarness(t)
	ids := []string{}
	for i := 0; i < 3; i++ {
		ids = append(ids, h.irCreate(map[string]any{"title": fmt.Sprintf("case %d", i)}))
	}
	expect(t, h.ir("POST", "/v1/cases/"+ids[1]+"/close-case", nil), 200, "")
	page := h.ir("POST", "/v1/list-cases", map[string]any{"maxResults": 2})
	expect(t, page, 200, "")
	items := page.body["items"].([]any)
	if len(items) != 2 || page.body["total"] != json.Number("3") || str(page.body["nextToken"]) == "" {
		t.Fatalf("first page %v", page.body)
	}
	first := items[0].(map[string]any)
	if first["caseId"] != ids[0] || first["caseStatus"] != "Submitted" || first["resolverType"] != "Self" || first["title"] != "case 0" || first["caseArn"] == nil {
		t.Fatalf("summary %v", first)
	}
	if second := items[1].(map[string]any); second["caseStatus"] != "Closed" || second["closedDate"] == nil {
		t.Fatalf("closed summary %v", second)
	}
	for _, leaked := range []string{"description", "watchers", "pendingAction"} {
		if _, ok := first[leaked]; ok {
			t.Fatalf("summary leaks %s", leaked)
		}
	}
	token := str(page.body["nextToken"])
	last := h.ir("POST", "/v1/list-cases", map[string]any{"maxResults": 2, "nextToken": token})
	expect(t, last, 200, "")
	if rest := last.body["items"].([]any); len(rest) != 1 || rest[0].(map[string]any)["caseId"] != ids[2] || last.body["nextToken"] != nil {
		t.Fatalf("last page %v", last.body)
	}
	expect(t, h.ir("POST", "/v1/list-cases", map[string]any{"nextToken": "garbage"}), 400, "ValidationException")
	expect(t, h.ir("POST", "/v1/list-cases", map[string]any{"maxResults": 26}), 400, "ValidationException")
	expect(t, h.ir("POST", "/v1/list-cases", map[string]any{"maxResults": 0}), 400, "ValidationException")
	// A token from one Region is refused in another.
	expect(t, irIn(h, "ap-northeast-1", "POST", "/v1/list-cases", map[string]any{"nextToken": token}), 400, "ValidationException")
}

func TestSecurityIRCasesSurviveARestart(t *testing.T) {
	h := irHarness(t)
	id := h.irCreate(map[string]any{"tags": map[string]any{"k": "v"}})
	expect(t, h.ir("POST", "/v1/cases/"+id+"/update-case-status", map[string]any{"caseStatus": "Detection and Analysis"}), 201, "")
	expect(t, h.ir("POST", "/v1/cases/"+id+"/update-case-status", map[string]any{"caseStatus": "Containment, Eradication and Recovery"}), 201, "")
	expect(t, h.ir("POST", "/v1/cases/"+id+"/update-case", map[string]any{"watchersToAdd": []any{map[string]any{"email": "late@example.com"}}}), 200, "")
	closedID := h.irCreate(nil)
	expect(t, h.ir("POST", "/v1/cases/"+closedID+"/close-case", nil), 200, "")
	want := map[string]map[string]any{id: h.irGet(id), closedID: h.irGet(closedID)}
	reopened, err := New(h.db, h.engine.cfg, []*Service{securityIncidentResponse})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	for caseID, expected := range want {
		if got := h.irGet(caseID); !reflect.DeepEqual(got, expected) {
			t.Fatalf("case %s changed across a restart:\n%v\n%v", caseID, got, expected)
		}
	}
	// Nothing time-dependent is evaluated by a background goroutine: a later
	// clock changes no case until a request writes one.
	h.now = h.now.Add(72 * time.Hour)
	if got := h.irGet(closedID); !reflect.DeepEqual(got, want[closedID]) {
		t.Fatalf("clock movement changed a closed case: %v", got)
	}
	expect(t, h.ir("POST", "/v1/cases/"+id+"/close-case", nil), 200, "")
	if tags := h.ir("GET", "/v1/tags/"+url.PathEscape("arn:aws:security-ir:us-east-1:000000000000:case/"+id), nil); !reflect.DeepEqual(tags.body["tags"], map[string]any{"k": "v"}) {
		t.Fatalf("tags after restart %v", tags.body)
	}
}

func TestSecurityIRMembershipRowsWrittenBeforeCasesStillAdmitCases(t *testing.T) {
	h := newHarness(t, securityIncidentResponse)
	// The document exactly as the membership-only version of the service stored it.
	legacy := `{"accountId":"000000000000","customerType":"Standalone","incidentResponseTeam":[],"membershipActivationTimestamp":"2026-11-06T12:00:00Z","membershipArn":"arn:aws:security-ir:us-east-1:000000000000:membership/m-legacy00000001","membershipId":"m-legacy00000001","membershipName":"legacy","membershipStatus":"Active","numberOfAccountsCovered":1,"region":"us-east-1"}`
	if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('security-ir','us-east-1','membership','','m-legacy00000001','m-legacy00000001','arn:aws:security-ir:us-east-1:000000000000:membership/m-legacy00000001',?,'{}',1,1)`, legacy); err != nil {
		t.Fatal(err)
	}
	created := h.ir("POST", "/v1/create-case", irCase(nil))
	expect(t, created, 201, "")
	if list := h.ir("POST", "/v1/memberships", map[string]any{}); len(list.body["items"].([]any)) != 1 {
		t.Fatalf("legacy membership listing %v", list.body)
	}
}

func TestSecurityIRAuthorizationPrecedesDisclosureAndRefusalsChangeNothing(t *testing.T) {
	h := irHarness(t)
	id := h.irCreate(nil)
	arn := "arn:aws:security-ir:us-east-1:000000000000:case/" + id
	before := irDump(t, h)
	for _, c := range []struct {
		action, method, path string
		body                 any
	}{
		{"security-ir:GetCase", "GET", "/v1/cases/" + id + "/get-case", nil},
		{"security-ir:UpdateCase", "POST", "/v1/cases/" + id + "/update-case", map[string]any{"title": "x"}},
		{"security-ir:UpdateCaseStatus", "POST", "/v1/cases/" + id + "/update-case-status", map[string]any{"caseStatus": "Detection and Analysis"}},
		{"security-ir:CloseCase", "POST", "/v1/cases/" + id + "/close-case", nil},
	} {
		h.policy.deny[c.action+" "+arn] = true
		expect(t, h.ir(c.method, c.path, c.body), 403, "AccessDeniedException")
		delete(h.policy.deny, c.action+" "+arn)
		// Denial of the action must also hide whether a missing case exists.
		h.policy.deny[c.action] = true
		missing := strings.Replace(c.path, id, "9999999999", 1)
		expect(t, h.ir(c.method, missing, c.body), 403, "AccessDeniedException")
		delete(h.policy.deny, c.action)
	}
	h.policy.deny["security-ir:ListCases *"] = true
	expect(t, h.ir("POST", "/v1/list-cases", map[string]any{}), 403, "AccessDeniedException")
	delete(h.policy.deny, "security-ir:ListCases *")
	h.policy.deny["security-ir:CreateCase"] = true
	expect(t, h.ir("POST", "/v1/create-case", irCase(nil)), 403, "AccessDeniedException")
	delete(h.policy.deny, "security-ir:CreateCase")
	// A tagged create also needs TagResource on the new case; an untagged one does not.
	h.policy.deny["security-ir:TagResource"] = true
	expect(t, h.ir("POST", "/v1/create-case", irCase(map[string]any{"tags": map[string]any{"a": "b"}})), 403, "AccessDeniedException")
	expect(t, h.ir("POST", "/v1/membership", map[string]any{"membershipName": "second", "incidentResponseTeam": irTeam, "tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
	expect(t, h.ir("POST", "/v1/create-case", irCase(nil)), 201, "")
	delete(h.policy.deny, "security-ir:TagResource")
	if got := strings.Count(irDump(t, h), "case "); got != 2 {
		t.Fatalf("expected the original case and the untagged one, got %d", got)
	}
	if !strings.HasPrefix(irDump(t, h), strings.SplitN(before, "\n", 3)[0]) {
		t.Fatal("denied calls changed an earlier row")
	}
}

// irImplicit allows only the listed actions, to test allow and implicit deny.
func TestSecurityIRIdentityPolicyAllowAndImplicitDeny(t *testing.T) {
	h := irHarness(t)
	id := h.irCreate(nil)
	allowed := map[string]bool{"security-ir:GetCase": true, "security-ir:ListCases": true}
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if allowed[action] {
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
	restricted, err := New(h.db, cfg, []*Service{securityIncidentResponse})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restricted
	expect(t, h.ir("GET", "/v1/cases/"+id+"/get-case", nil), 200, "")
	expect(t, h.ir("POST", "/v1/list-cases", map[string]any{}), 200, "")
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/create-case", irCase(nil)},
		{"POST", "/v1/cases/" + id + "/update-case", map[string]any{"title": "x"}},
		{"POST", "/v1/cases/" + id + "/update-case-status", map[string]any{"caseStatus": "Detection and Analysis"}},
		{"POST", "/v1/cases/" + id + "/close-case", nil},
	} {
		r := h.ir(c.method, c.path, c.body)
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Fatalf("decision header %q", r.header.Get("X-Simulator-IAM-Decision"))
		}
	}
	if h.irGet(id)["title"] != "Suspicious sign-ins" || h.irGet(id)["caseStatus"] != "Submitted" {
		t.Fatal("implicitly denied calls changed the case")
	}
}

func TestSecurityIRUnboundOperationsAreRefusedWith501(t *testing.T) {
	h := irHarness(t)
	id := h.irCreate(nil)
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/cases/" + id + "/create-comment"},
		{"PUT", "/v1/cases/" + id + "/update-case-comment/abc"},
		{"POST", "/v1/cases/" + id + "/list-comments"},
		{"POST", "/v1/cases/" + id + "/get-presigned-url"},
		{"GET", "/v1/cases/" + id + "/get-presigned-url/0f8fad5b-d9cb-469f-a165-70867728950e"},
		{"POST", "/v1/cases/" + id + "/list-case-edits"},
		{"GET", "/v1/cases/" + id + "/list-investigations"},
		{"POST", "/v1/cases/" + id + "/update-resolver-type"},
		{"POST", "/v1/cases/" + id + "/feedback/r1/send-feedback"},
		{"POST", "/v1/membership/m-abcdefghij/batch-member-details"},
	} {
		before := irDump(t, h)
		expect(t, h.ir(c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
		if irDump(t, h) != before {
			t.Fatalf("%s %s changed state", c.method, c.path)
		}
	}
}

func TestSecurityIRErrorMembersRequiredByTheModel(t *testing.T) {
	h := irHarness(t)
	id := h.irCreate(nil)
	wire := h.ir("POST", "/v1/create-case", map[string]any{"resolverType": "Self"})
	expect(t, wire, 400, "ValidationException")
	if wire.body["reason"] != "FIELD_VALIDATION_FAILED" {
		t.Fatalf("shape validation reason %v", wire.body)
	}
	semantic := h.ir("POST", "/v1/create-case", irCase(map[string]any{"resolverType": "AWS"}))
	if semantic.body["reason"] != "OTHER" {
		t.Fatalf("semantic refusal reason %v", semantic.body)
	}
	if r := h.ir("GET", "/v1/cases/"+id+"/get-case", nil); r.body["message"] != nil {
		t.Fatalf("success body %v", r.body)
	}
	// A shape without extra members gets only its message.
	missing := h.ir("GET", "/v1/cases/9999999999/get-case", nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	if len(missing.body) != 1 {
		t.Fatalf("ResourceNotFoundException body %v", missing.body)
	}
	other := &binding{spec: &Service{Model: "other"}, model: h.binding("security-ir").model}
	if other.errorMembers("ValidationException", &fault{kind: "validation"}) != nil {
		t.Fatal("another service must not receive Security Incident Response members")
	}
}

func TestSecurityIRStorageFailureLeavesTheCaseAndRetryApplies(t *testing.T) {
	h := irHarness(t)
	id := h.irCreate(nil)
	if _, err := h.db.Exec("CREATE TRIGGER ir_reject BEFORE UPDATE ON aws_catalog_resources WHEN NEW.kind='case' BEGIN SELECT RAISE(ABORT, 'injected local failure'); END"); err != nil {
		t.Fatal(err)
	}
	before := irDump(t, h)
	expect(t, h.ir("POST", "/v1/cases/"+id+"/close-case", nil), 500, "")
	if irDump(t, h) != before {
		t.Fatal("failed write changed the case")
	}
	if _, err := h.db.Exec("DROP TRIGGER ir_reject"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.ir("POST", "/v1/cases/"+id+"/close-case", nil), 200, "")
	// A write that lost the race to a concurrent change reports ConflictException.
	other := h.irCreate(nil)
	if _, err := h.db.Exec("CREATE TRIGGER ir_race BEFORE UPDATE ON aws_catalog_resources WHEN NEW.kind='case' BEGIN UPDATE aws_catalog_resources SET generation=generation+5 WHERE 0; SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	r := h.ir("POST", "/v1/cases/"+other+"/close-case", nil)
	expect(t, r, 409, "ConflictException")
	if r.body["resourceId"] != other {
		t.Fatalf("conflict members %v", r.body)
	}
}
