package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	gdLow    = "Policy:IAMUser/RootCredentialUsage"
	gdMedium = "UnauthorizedAccess:IAMUser/ConsoleLoginSuccess.B"
	gdHigh   = "Policy:S3/BucketPublicAccessGranted"
)

func guardDutyHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, guardDuty)
	// Non-zero milliseconds expose a timestamp truncated to seconds.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h *harness) gdIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, h.binding("guardduty").signingName(), region)
	return h.do(req)
}

func (h *harness) gd(method, path string, input any) reply {
	h.t.Helper()
	return h.gdIn("us-east-1", method, path, input)
}

func (h *harness) gdDetector(region string) string {
	h.t.Helper()
	created := h.gdIn(region, "POST", "/detector", map[string]any{"enable": true})
	expect(h.t, created, 200, "")
	return str(created.body["detectorId"])
}

func (h *harness) gdSample(detector string, types ...string) {
	h.t.Helper()
	expect(h.t, h.gd("POST", "/detector/"+detector+"/findings/create", map[string]any{"findingTypes": types}), 200, "")
}

func (h *harness) gdList(detector string, input map[string]any) []string {
	h.t.Helper()
	got := h.gd("POST", "/detector/"+detector+"/findings", input)
	expect(h.t, got, 200, "")
	var ids []string
	for _, id := range got.body["findingIds"].([]any) {
		ids = append(ids, id.(string))
	}
	return ids
}

func (h *harness) gdFindings(detector string, ids []string) map[string]map[string]any {
	h.t.Helper()
	got := h.gd("POST", "/detector/"+detector+"/findings/get", map[string]any{"findingIds": ids})
	expect(h.t, got, 200, "")
	out := map[string]map[string]any{}
	for _, f := range got.body["findings"].([]any) {
		finding := f.(map[string]any)
		out[finding["type"].(string)] = finding
	}
	return out
}

func gdCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func criterion(field string, condition map[string]any) map[string]any {
	return map[string]any{"findingCriteria": map[string]any{"criterion": map[string]any{field: condition}}}
}

func TestGuardDutySampleFindingsProjectOfficialWireShapes(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow, gdHigh, gdLow)
	ids := h.gdList(detector, map[string]any{})
	if len(ids) != 2 {
		t.Fatalf("one finding per listed type, duplicates once: %v", ids)
	}
	findings := h.gdFindings(detector, ids)
	high := findings[gdHigh]
	if len(high["id"].(string)) != 32 || high["arn"] != "arn:aws:guardduty:us-east-1:000000000000:detector/"+detector+"/finding/"+high["id"].(string) {
		t.Fatalf("finding identity %v", high)
	}
	if high["accountId"] != "000000000000" || high["region"] != "us-east-1" || high["partition"] != "aws" || high["schemaVersion"] != "2.0" {
		t.Fatalf("finding envelope %v", high)
	}
	if high["createdAt"] != "2026-11-06T12:00:00.123Z" || high["updatedAt"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("finding timestamps %v %v", high["createdAt"], high["updatedAt"])
	}
	if severity, ok := high["severity"].(json.Number); !ok || severity.String() != "8" {
		t.Fatalf("High severity must be the number 8: %#v", high["severity"])
	}
	if low := findings[gdLow]; low["severity"].(json.Number).String() != "2" {
		t.Fatalf("Low severity %v", low["severity"])
	}
	if high["resource"].(map[string]any)["resourceType"] != "AccessKey" {
		t.Fatalf("resource %v", high["resource"])
	}
	service := high["service"].(map[string]any)
	if service["archived"] != false || service["detectorId"] != detector || service["serviceName"] != "guardduty" || service["count"].(json.Number).String() != "1" ||
		service["eventFirstSeen"] != "2026-11-06T12:00:00.123Z" || service["additionalInfo"].(map[string]any)["value"] != `{"sample":true}` {
		t.Fatalf("service provenance %v", service)
	}
	if _, ok := service["userFeedback"]; ok {
		t.Fatalf("no feedback was given: %v", service)
	}
	// GetFindings returns only retained findings of the detector.
	if got := h.gdFindings(detector, []string{strings.Repeat("f", 32)}); len(got) != 0 {
		t.Fatalf("unknown finding returned %v", got)
	}
	expect(t, h.gd("POST", "/detector/"+detector+"/findings/statistics", map[string]any{"groupBy": "SEVERITY"}), 501, "UnknownOperationException")
	expect(t, h.gd("POST", "/detector/"+detector+"/member/invite", map[string]any{"accountIds": []any{"111111111111"}}), 501, "UnknownOperationException")
	expect(t, h.gd("POST", "/detector/"+detector+"/member/disassociate", map[string]any{"accountIds": []any{"111111111111"}}), 501, "UnknownOperationException")
}

func TestGuardDutyRefusedRequestsStoreNothing(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	path := "/detector/" + detector + "/findings/create"
	expect(t, h.gd("POST", path, map[string]any{}), 400, "BadRequestException")
	expect(t, h.gd("POST", path, map[string]any{"findingTypes": []any{}}), 400, "BadRequestException")
	expect(t, h.gd("POST", path, map[string]any{"findingTypes": []any{gdLow, "Recon:EC2/PortProbeUnprotectedPort"}}), 400, "BadRequestException")
	expect(t, h.gd("POST", "/detector/"+strings.Repeat("0", 32)+"/findings/create", map[string]any{"findingTypes": []any{gdLow}}), 400, "BadRequestException")
	if n := gdCount(t, h.db, "aws_guardduty_findings"); n != 0 {
		t.Fatalf("refused generation stored %d findings", n)
	}
	list := "/detector/" + detector + "/findings"
	for name, condition := range map[string]map[string]any{
		"confidence":                    {"gt": 1},
		"service.additionalInfo.sample": {"eq": []any{"true"}},
	} {
		expect(t, h.gd("POST", list, criterion(name, condition)), 400, "BadRequestException")
	}
	for _, c := range []struct {
		field     string
		condition map[string]any
	}{
		{"type", map[string]any{"gt": 1}},
		{"type", map[string]any{}},
		{"type", map[string]any{"eq": []any{}}},
		{"service.archived", map[string]any{"eq": []any{"yes"}}},
		{"severity", map[string]any{"eq": []any{"11"}}},
		{"severity", map[string]any{"eq": []any{"07"}}},
		{"severity", map[string]any{"eq": []any{"0"}}},
		{"updatedAt", map[string]any{"eq": []any{"1"}}},
	} {
		if r := h.gd("POST", list, criterion(c.field, c.condition)); r.status != 400 || r.code() != "BadRequestException" {
			t.Fatalf("%s %v accepted: %d %s", c.field, c.condition, r.status, r.raw)
		}
	}
	values := make([]any, 51)
	for i := range values {
		values[i] = fmt.Sprint(i)
	}
	expect(t, h.gd("POST", list, criterion("id", map[string]any{"eq": values})), 400, "BadRequestException")
	many := map[string]any{}
	for i := 0; i < 51; i++ {
		many[fmt.Sprintf("x%d", i)] = map[string]any{"eq": []any{"a"}}
	}
	expect(t, h.gd("POST", list, map[string]any{"findingCriteria": map[string]any{"criterion": many}}), 400, "BadRequestException")
	expect(t, h.gd("POST", list, map[string]any{"sortCriteria": map[string]any{"attributeName": "confidence"}}), 400, "BadRequestException")
	// Filters are validated when stored, because suppression evaluates them.
	filter := func(c map[string]any) map[string]any {
		c["name"], c["action"] = "rule", "ARCHIVE"
		return c
	}
	expect(t, h.gd("POST", "/detector/"+detector+"/filter", filter(criterion("confidence", map[string]any{"gt": 1}))), 400, "BadRequestException")
	expect(t, h.gd("POST", "/detector/"+detector+"/filter", filter(map[string]any{"findingCriteria": map[string]any{"criterion": map[string]any{}}})), 400, "BadRequestException")
	if n := gdCount(t, h.db, "aws_catalog_resources WHERE kind='filter'"); n != 0 {
		t.Fatalf("refused filter stored: %d", n)
	}
}

func TestGuardDutySuppressionRulesArchiveOnlyNewMatchingFindings(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdHigh)
	rule := criterion("severity", map[string]any{"gte": 7})
	rule["name"], rule["action"] = "suppress-high", "ARCHIVE"
	expect(t, h.gd("POST", "/detector/"+detector+"/filter", rule), 200, "")
	noop := criterion("type", map[string]any{"eq": []any{gdLow}})
	noop["name"] = "saved-view"
	expect(t, h.gd("POST", "/detector/"+detector+"/filter", noop), 200, "")
	h.now = h.now.Add(time.Minute)
	h.gdSample(detector, gdHigh, gdLow)
	archived := h.gdList(detector, criterion("service.archived", map[string]any{"eq": []any{"true"}}))
	active := h.gdList(detector, criterion("service.archived", map[string]any{"neq": []any{"true"}}))
	if len(archived) != 1 || len(active) != 2 {
		t.Fatalf("archived %v active %v", archived, active)
	}
	got := h.gdFindings(detector, archived)
	if got[gdHigh] == nil || got[gdHigh]["createdAt"] != "2026-11-06T12:01:00.123Z" {
		t.Fatalf("only the new High finding is archived: %v", got)
	}
	// Changing the rule to NOOP stops suppression.
	expect(t, h.gd("POST", "/detector/"+detector+"/filter/suppress-high", map[string]any{"action": "NOOP"}), 200, "")
	h.gdSample(detector, gdHigh)
	if n := len(h.gdList(detector, criterion("service.archived", map[string]any{"eq": []any{"false"}}))); n != 3 {
		t.Fatalf("NOOP filter archived a finding: %d unarchived", n)
	}
}

// A filter stored by the previous release accepted any criteria. It still
// loads, but suppression refuses to guess what it means.
func TestGuardDutyLegacyFilterIsReportedNotSkipped(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	rule := criterion("severity", map[string]any{"gte": 7})
	rule["name"], rule["action"] = "legacy", "ARCHIVE"
	expect(t, h.gd("POST", "/detector/"+detector+"/filter", rule), 200, "")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.FindingCriteria',json('{"Criterion":{"service.action.actionType":{"Eq":["AWS_API_CALL"]}}}')) WHERE kind='filter'`)
	got := h.gd("GET", "/detector/"+detector+"/filter/legacy", nil)
	expect(t, got, 200, "")
	if _, ok := got.body["findingCriteria"].(map[string]any)["criterion"].(map[string]any)["service.action.actionType"]; !ok {
		t.Fatalf("legacy filter not readable: %v", got.body)
	}
	r := h.gd("POST", "/detector/"+detector+"/findings/create", map[string]any{"findingTypes": []any{gdHigh}})
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "legacy") {
		t.Fatalf("refusal must name the filter: %s", r.raw)
	}
	if n := gdCount(t, h.db, "aws_guardduty_findings"); n != 0 {
		t.Fatalf("refused generation stored %d findings", n)
	}
	// A NOOP legacy filter is not evaluated.
	expect(t, h.gd("POST", "/detector/"+detector+"/filter/legacy", map[string]any{"action": "NOOP"}), 200, "")
	h.gdSample(detector, gdHigh)
	expect(t, h.gd("POST", "/detector/"+detector+"/filter/legacy", map[string]any{"action": "ARCHIVE", "findingCriteria": map[string]any{"criterion": map[string]any{"type": map[string]any{"eq": []any{gdHigh}}}}}), 200, "")
	h.gdSample(detector, gdHigh)
	if n := len(h.gdList(detector, criterion("service.archived", map[string]any{"eq": []any{"true"}}))); n != 1 {
		t.Fatalf("updated filter must archive the new finding: %d", n)
	}
}

func TestGuardDutyListFindingsCriteriaSortAndPages(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow)
	h.now = h.now.Add(time.Second)
	h.gdSample(detector, gdHigh)
	h.now = h.now.Add(time.Second)
	h.gdSample(detector, gdMedium, "Stealth:S3/ServerAccessLoggingDisabled")
	all := h.gdList(detector, map[string]any{})
	types := func(ids []string) []string {
		found := h.gdFindings(detector, ids)
		var out []string
		for _, id := range ids {
			for name, f := range found {
				if f["id"] == id {
					out = append(out, name)
				}
			}
		}
		return out
	}
	if got := types(h.gdList(detector, criterion("severity", map[string]any{"eq": []any{"1", "2", "3"}}))); len(got) != 2 || slices.Contains(got, gdHigh) {
		t.Fatalf("LOW equality %v", got)
	}
	if got := types(h.gdList(detector, criterion("severity", map[string]any{"notEquals": []any{"2"}, "lessThan": 8}))); !slices.Equal(got, []string{gdMedium}) {
		t.Fatalf("severity neq and lt %v", got)
	}
	if got := types(h.gdList(detector, criterion("type", map[string]any{"equals": []any{gdHigh}}))); !slices.Equal(got, []string{gdHigh}) {
		t.Fatalf("type equality %v", got)
	}
	second := time.Date(2026, 11, 6, 12, 0, 1, 123_000_000, time.UTC).UnixMilli()
	if got := types(h.gdList(detector, criterion("updatedAt", map[string]any{"greaterThanOrEqual": second, "lessThan": second + 1}))); !slices.Equal(got, []string{gdHigh}) {
		t.Fatalf("updatedAt window %v", got)
	}
	if got := h.gdList(detector, criterion("updatedAt", map[string]any{"greaterThan": second + 999})); len(got) != 2 {
		t.Fatalf("updatedAt gt %v", got)
	}
	for field, value := range map[string]string{"accountId": "000000000000", "region": "us-east-1", "resource.resourceType": "AccessKey", "id": all[0]} {
		want := 4
		if field == "id" {
			want = 1
		}
		if got := h.gdList(detector, criterion(field, map[string]any{"eq": []any{value}})); len(got) != want {
			t.Fatalf("%s equality returned %v", field, got)
		}
		if got := h.gdList(detector, criterion(field, map[string]any{"neq": []any{value}})); len(got) != 4-want {
			t.Fatalf("%s inequality returned %v", field, got)
		}
	}
	sorted := types(h.gdList(detector, map[string]any{"sortCriteria": map[string]any{"attributeName": "severity", "orderBy": "DESC"}}))
	if sorted[0] != gdHigh || sorted[1] != gdMedium {
		t.Fatalf("severity DESC %v", sorted)
	}
	ascending := types(h.gdList(detector, map[string]any{"sortCriteria": map[string]any{"attributeName": "type", "orderBy": "ASC"}}))
	if !slices.IsSorted(ascending) {
		t.Fatalf("type ASC %v", ascending)
	}
	byTime := h.gdList(detector, map[string]any{"sortCriteria": map[string]any{"attributeName": "updatedAt", "orderBy": "DESC"}})
	if byTime[3] != all[0] {
		t.Fatalf("updatedAt DESC %v / %v", byTime, all)
	}
	// Pages of two follow the issued tokens and end without a token.
	var paged []string
	input := map[string]any{"maxResults": 2}
	for pages := 0; ; pages++ {
		got := h.gd("POST", "/detector/"+detector+"/findings", input)
		expect(t, got, 200, "")
		for _, id := range got.body["findingIds"].([]any) {
			paged = append(paged, id.(string))
		}
		token, ok := got.body["nextToken"].(string)
		if !ok {
			if pages != 1 {
				t.Fatalf("expected two pages, got %d", pages+1)
			}
			break
		}
		// A token is bound to its query.
		expect(t, h.gd("POST", "/detector/"+detector+"/findings", map[string]any{"maxResults": 2, "nextToken": token, "sortCriteria": map[string]any{"attributeName": "type"}}), 400, "BadRequestException")
		expect(t, h.gd("POST", "/detector/"+detector+"/findings", map[string]any{"nextToken": token + "0"}), 400, "BadRequestException")
		input = map[string]any{"maxResults": 2, "nextToken": token}
	}
	if !slices.Equal(paged, all) {
		t.Fatalf("pages %v != %v", paged, all)
	}
	expect(t, h.gd("POST", "/detector/"+detector+"/findings", map[string]any{"nextToken": "0.00"}), 400, "BadRequestException")
}

func TestGuardDutyFindingUpdatesAreAllOrNothing(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow, gdHigh)
	ids := h.gdList(detector, map[string]any{})
	base := "/detector/" + detector + "/findings/"
	bad := append(slices.Clone(ids), strings.Repeat("a", 32))
	expect(t, h.gd("POST", base+"archive", map[string]any{"findingIds": bad}), 400, "BadRequestException")
	expect(t, h.gd("POST", base+"feedback", map[string]any{"findingIds": bad, "feedback": "USEFUL"}), 400, "BadRequestException")
	if n := gdCount(t, h.db, "aws_guardduty_findings WHERE archived=1 OR feedback IS NOT NULL"); n != 0 {
		t.Fatalf("refused update changed %d findings", n)
	}
	expect(t, h.gd("POST", base+"archive", map[string]any{"findingIds": ids}), 200, "")
	for _, f := range h.gdFindings(detector, ids) {
		if f["service"].(map[string]any)["archived"] != true || f["updatedAt"] != "2026-11-06T12:00:00.123Z" {
			t.Fatalf("archive %v", f)
		}
	}
	expect(t, h.gd("POST", base+"unarchive", map[string]any{"findingIds": ids[:1]}), 200, "")
	if n := len(h.gdList(detector, criterion("service.archived", map[string]any{"eq": []any{"false"}}))); n != 1 {
		t.Fatalf("unarchive left %d unarchived", n)
	}
	expect(t, h.gd("POST", base+"feedback", map[string]any{"findingIds": ids, "feedback": "NOT_USEFUL", "comments": "expected"}), 200, "")
	for _, f := range h.gdFindings(detector, ids) {
		if f["service"].(map[string]any)["userFeedback"] != "NOT_USEFUL" {
			t.Fatalf("feedback %v", f)
		}
	}
	var comments string
	_ = h.db.QueryRow("SELECT comments FROM aws_guardduty_findings LIMIT 1").Scan(&comments)
	if comments != "expected" {
		t.Fatalf("comments %q", comments)
	}
	expect(t, h.gd("POST", base+"archive", map[string]any{"findingIds": []any{}}), 200, "")
	// Another detector's finding is not this detector's.
	other := h.gdDetector("ap-northeast-1")
	expect(t, h.gdIn("ap-northeast-1", "POST", "/detector/"+other+"/findings/archive", map[string]any{"findingIds": ids[:1]}), 400, "BadRequestException")
}

func TestGuardDutyFindingsExpireAfterNinetyDays(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow)
	ids := h.gdList(detector, map[string]any{})
	start := h.now
	h.now = start.Add(90*24*time.Hour - time.Millisecond)
	if len(h.gdList(detector, map[string]any{})) != 1 {
		t.Fatal("a finding younger than 90 days must be listed")
	}
	h.now = start.Add(90 * 24 * time.Hour)
	if got := h.gdList(detector, map[string]any{}); len(got) != 0 {
		t.Fatalf("expired finding listed %v", got)
	}
	if got := h.gdFindings(detector, ids); len(got) != 0 {
		t.Fatalf("expired finding returned %v", got)
	}
	expect(t, h.gd("POST", "/detector/"+detector+"/findings/archive", map[string]any{"findingIds": ids}), 400, "BadRequestException")
	if n := gdCount(t, h.db, "aws_guardduty_findings"); n != 1 {
		t.Fatalf("reads must not delete: %d", n)
	}
	h.gdSample(detector, gdHigh)
	if n := gdCount(t, h.db, "aws_guardduty_findings"); n != 1 {
		t.Fatalf("the next generation deletes expired findings: %d rows", n)
	}
	// A second period expires the second finding too.
	h.now = h.now.Add(180 * 24 * time.Hour)
	if got := h.gdList(detector, map[string]any{}); len(got) != 0 {
		t.Fatalf("second period %v", got)
	}
}

func TestGuardDutyFindingBudgetIsCountedInTheWriteTransaction(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow)
	arn := "arn:aws:guardduty:us-east-1:000000000000:detector/" + detector
	for i := 0; i < guardDutyFindingLimit-2; i++ {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_guardduty_findings(detector_arn,id,type,severity,resource_type,created_ms,updated_ms,archived) VALUES('%s','%032x','%s',2,'AccessKey',%d,%d,0)", arn, i, gdLow, h.now.UnixMilli(), h.now.UnixMilli()))
	}
	expect(t, h.gd("POST", "/detector/"+detector+"/findings/create", map[string]any{"findingTypes": []any{gdLow, gdHigh}}), 400, "BadRequestException")
	if n := gdCount(t, h.db, "aws_guardduty_findings"); n != guardDutyFindingLimit-1 {
		t.Fatalf("refused generation stored findings: %d", n)
	}
	h.gdSample(detector, gdHigh)
	// Expired findings do not count against the budget.
	h.now = h.now.Add(91 * 24 * time.Hour)
	h.gdSample(detector, gdLow, gdHigh)
}

func TestGuardDutyFindingsAuthorizeBeforeDisclosure(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow)
	missing := "/detector/" + strings.Repeat("0", 32)
	ids := map[string]any{"findingIds": []any{}}
	accounts := map[string]any{"accountIds": []any{"111111111111"}}
	for _, c := range []struct {
		action, method, path string
		input                map[string]any
	}{
		{"CreateSampleFindings", "POST", "/findings/create", map[string]any{"findingTypes": []any{gdLow}}},
		{"ListFindings", "POST", "/findings", map[string]any{}},
		{"GetFindings", "POST", "/findings/get", ids},
		{"ArchiveFindings", "POST", "/findings/archive", ids},
		{"UnarchiveFindings", "POST", "/findings/unarchive", ids},
		{"UpdateFindingsFeedback", "POST", "/findings/feedback", map[string]any{"findingIds": []any{}, "feedback": "USEFUL"}},
		{"CreateMembers", "POST", "/member", map[string]any{"accountDetails": []any{map[string]any{"accountId": "111111111111", "email": "member@example.com"}}}},
		{"GetMembers", "POST", "/member/get", accounts},
		{"ListMembers", "GET", "/member", nil},
		{"DeleteMembers", "POST", "/member/delete", accounts},
	} {
		var input any
		if c.input != nil {
			input = c.input
		}
		h.policy.calls = nil
		before := gdCount(t, h.db, "aws_guardduty_findings") + gdCount(t, h.db, "aws_guardduty_members")
		h.policy.deny["guardduty:"+c.action] = true
		for _, path := range []string{"/detector/" + detector + c.path, missing + c.path} {
			r := h.gd(c.method, path, input)
			if r.status != 403 || r.code() != "AccessDeniedException" {
				t.Fatalf("%s explicit deny on %s: %d %s", c.action, path, r.status, r.raw)
			}
		}
		h.policy.deny = map[string]bool{}
		if after := gdCount(t, h.db, "aws_guardduty_findings") + gdCount(t, h.db, "aws_guardduty_members"); after != before {
			t.Fatalf("%s changed state while denied", c.action)
		}
		if !slices.Contains(h.policy.calls, "simulator-admin guardduty:"+c.action+" *") {
			t.Fatalf("%s must check guardduty:%s on *: %v", c.action, c.action, h.policy.calls)
		}
		if r := h.gd(c.method, missing+c.path, input); r.status != 400 || r.code() != "BadRequestException" {
			t.Fatalf("%s allowed on a missing detector: %d %s", c.action, r.status, r.raw)
		}
	}
}

func TestGuardDutyFindingsRegionsRestartAndDetectorDeletion(t *testing.T) {
	h := guardDutyHarness(t)
	east := h.gdDetector("us-east-1")
	tokyo := h.gdDetector("ap-northeast-1")
	h.gdSample(east, gdLow, gdHigh, gdMedium)
	expect(t, h.gdIn("ap-northeast-1", "POST", "/detector/"+east+"/findings", map[string]any{}), 400, "BadRequestException")
	if got := h.gdIn("ap-northeast-1", "POST", "/detector/"+tokyo+"/findings", map[string]any{}); len(got.body["findingIds"].([]any)) != 0 {
		t.Fatalf("Region isolation %v", got.body)
	}
	expect(t, h.gd("POST", "/detector/"+east+"/member", map[string]any{"accountDetails": []any{map[string]any{"accountId": "111111111111", "email": "member@example.com"}}}), 200, "")
	first := h.gd("POST", "/detector/"+east+"/findings", map[string]any{"maxResults": 1})
	token := first.body["nextToken"].(string)
	all := h.gdList(east, map[string]any{})
	// Restart: a new engine on the same database keeps state and page tokens.
	restarted, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{guardDuty})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	if got := h.gdList(east, map[string]any{}); !slices.Equal(got, all) {
		t.Fatalf("after restart %v != %v", got, all)
	}
	next := h.gd("POST", "/detector/"+east+"/findings", map[string]any{"maxResults": 1, "nextToken": token})
	expect(t, next, 200, "")
	if next.body["findingIds"].([]any)[0] != all[1] {
		t.Fatalf("token after restart %v", next.body)
	}
	members := h.gd("POST", "/detector/"+east+"/member/get", map[string]any{"accountIds": []any{"111111111111"}})
	if len(members.body["members"].([]any)) != 1 {
		t.Fatalf("member after restart %v", members.body)
	}
	expect(t, h.gd("DELETE", "/detector/"+east, nil), 200, "")
	if n := gdCount(t, h.db, "aws_guardduty_findings") + gdCount(t, h.db, "aws_guardduty_members"); n != 0 {
		t.Fatalf("deleting the detector left %d rows", n)
	}
}

func TestGuardDutyConcurrentSampleGenerationNeverFails(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			statuses <- h.gd("POST", "/detector/"+detector+"/findings/create", map[string]any{"findingTypes": []any{gdLow}}).status
		}()
		go func() {
			defer wg.Done()
			statuses <- h.gd("POST", "/detector/"+detector+"/member", map[string]any{"accountDetails": []any{map[string]any{"accountId": "222222222222", "email": "member@example.com"}}}).status
		}()
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 {
			t.Fatalf("concurrent request answered %d", status)
		}
	}
	if n := gdCount(t, h.db, "aws_guardduty_findings"); n != 20 {
		t.Fatalf("findings %d", n)
	}
	if n := gdCount(t, h.db, "aws_guardduty_members"); n != 1 {
		t.Fatalf("members %d", n)
	}
}

func TestGuardDutySampleGenerationStorageFailuresAreAtomic(t *testing.T) {
	sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{guardDuty})
		if err != nil {
			t.Fatal(err)
		}
		b := e.bindings[0]
		run := func(ctx context.Context, op string, input map[string]any) (map[string]any, error) {
			q := &request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}
			return q.execute()
		}
		created, err := run(context.Background(), "CreateDetector", map[string]any{"Enable": true})
		if err != nil {
			t.Fatal(err)
		}
		detector := created["DetectorId"].(string)
		if _, err := run(context.Background(), "CreateFilter", map[string]any{"DetectorId": detector, "Name": "rule", "Action": "ARCHIVE",
			"FindingCriteria": map[string]any{"Criterion": map[string]any{"severity": map[string]any{"Gte": int64(7)}}}}); err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			_, err := run(ctx, "CreateSampleFindings", map[string]any{"DetectorId": detector, "FindingTypes": []any{gdLow, gdHigh}})
			return err
		}
	})
}

// gdFaultEngine prepares a detector with two findings and two members on db
// and returns a runner for one operation of it.
func gdFaultEngine(t *testing.T, db *sql.DB) (func(context.Context, string, map[string]any) (map[string]any, error), string, []any) {
	t.Helper()
	cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) },
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
	e, err := New(db, cfg, []*Service{guardDuty})
	if err != nil {
		t.Fatal(err)
	}
	b := e.bindings[0]
	run := func(ctx context.Context, op string, input map[string]any) (map[string]any, error) {
		q := &request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}
		return q.execute()
	}
	created, err := run(context.Background(), "CreateDetector", map[string]any{"Enable": true})
	if err != nil {
		t.Fatal(err)
	}
	detector := created["DetectorId"].(string)
	if _, err := run(context.Background(), "CreateSampleFindings", map[string]any{"DetectorId": detector, "FindingTypes": []any{gdLow, gdHigh}}); err != nil {
		t.Fatal(err)
	}
	if _, err := run(context.Background(), "CreateMembers", map[string]any{"DetectorId": detector, "AccountDetails": []any{
		map[string]any{"AccountId": "111111111111", "Email": "one@example.com"}, map[string]any{"AccountId": "222222222222", "Email": "two@example.com"}}}); err != nil {
		t.Fatal(err)
	}
	listed, err := run(context.Background(), "ListFindings", map[string]any{"DetectorId": detector})
	if err != nil {
		t.Fatal(err)
	}
	// Native outputs are already projected onto the wire member names.
	return run, detector, listed["findingIds"].([]any)
}

// Every GuardDuty write leaves storage unchanged when any storage operation
// fails, and every read reports the failure instead of a partial answer.
func TestGuardDutyStorageFailuresAreAtomicOrReported(t *testing.T) {
	writes := []struct {
		op    string
		input func(detector string, ids []any) map[string]any
	}{
		{"ArchiveFindings", func(d string, ids []any) map[string]any { return map[string]any{"DetectorId": d, "FindingIds": ids} }},
		{"UpdateFindingsFeedback", func(d string, ids []any) map[string]any {
			return map[string]any{"DetectorId": d, "FindingIds": ids, "Feedback": "USEFUL"}
		}},
		{"CreateMembers", func(d string, _ []any) map[string]any {
			return map[string]any{"DetectorId": d, "AccountDetails": []any{map[string]any{"AccountId": "333333333333", "Email": "three@example.com"}, map[string]any{"AccountId": "444444444444", "Email": "four@example.com"}}}
		}},
		{"DeleteMembers", func(d string, _ []any) map[string]any {
			return map[string]any{"DetectorId": d, "AccountIds": []any{"111111111111", "222222222222"}}
		}},
	}
	for _, c := range writes {
		t.Run(c.op, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				run, detector, ids := gdFaultEngine(t, db)
				return func(ctx context.Context) error {
					_, err := run(ctx, c.op, c.input(detector, ids))
					return err
				}
			})
		})
	}
	reads := []struct {
		op    string
		input func(detector string, ids []any) map[string]any
	}{
		{"ListFindings", func(d string, _ []any) map[string]any { return map[string]any{"DetectorId": d, "MaxResults": int64(1)} }},
		{"GetFindings", func(d string, ids []any) map[string]any { return map[string]any{"DetectorId": d, "FindingIds": ids} }},
		{"GetMembers", func(d string, _ []any) map[string]any {
			return map[string]any{"DetectorId": d, "AccountIds": []any{"111111111111", "999999999999"}}
		}},
		{"ListMembers", func(d string, _ []any) map[string]any {
			return map[string]any{"DetectorId": d, "OnlyAssociated": "false"}
		}},
	}
	for _, c := range reads {
		t.Run(c.op, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				run, detector, ids := gdFaultEngine(t, db)
				return func(ctx context.Context) error {
					_, err := run(ctx, c.op, c.input(detector, ids))
					return err
				}
			})
		})
	}
}

func TestGuardDutySortAndInclusiveBounds(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow, gdMedium, gdHigh)
	all := h.gdList(detector, map[string]any{})
	// SortCriteria without an attribute keeps creation order.
	if got := h.gdList(detector, map[string]any{"sortCriteria": map[string]any{"orderBy": "DESC"}}); !slices.Equal(got, all) {
		t.Fatalf("unsorted order %v != %v", got, all)
	}
	expect(t, h.gd("POST", "/detector/"+detector+"/findings/get", map[string]any{"findingIds": all, "sortCriteria": map[string]any{"attributeName": "title"}}), 400, "BadRequestException")
	inclusive := h.gdList(detector, criterion("severity", map[string]any{"lte": 5, "greaterThanOrEqual": 5}))
	if found := h.gdFindings(detector, inclusive); len(found) != 1 || found[gdMedium] == nil {
		t.Fatalf("inclusive bounds %v", found)
	}
	if got := h.gdList(detector, criterion("severity", map[string]any{"lessThanOrEqual": 4})); len(got) != 1 {
		t.Fatalf("lessThanOrEqual %v", got)
	}
	if got := h.gdList(detector, criterion("severity", map[string]any{"greaterThan": 5})); len(got) != 1 {
		t.Fatalf("greaterThan %v", got)
	}
}

// Gt, Gte, Lt and Lte are 32-bit Integer members in the official model; the
// Long operators carry epoch milliseconds.
func TestGuardDutyIntegerOperatorsKeepTheirModelRange(t *testing.T) {
	h := guardDutyHarness(t)
	detector := h.gdDetector("us-east-1")
	h.gdSample(detector, gdLow)
	list := "/detector/" + detector + "/findings"
	for _, op := range []string{"gt", "gte", "lt", "lte"} {
		for _, value := range []int64{1700000000000, 2147483648, -2147483649} {
			expect(t, h.gd("POST", list, criterion("updatedAt", map[string]any{op: value})), 400, "BadRequestException")
		}
	}
	if got := h.gdList(detector, criterion("updatedAt", map[string]any{"lte": 2147483647, "gte": -2147483648})); len(got) != 0 {
		t.Fatalf("no finding was updated inside the 32-bit range: %v", got)
	}
	if got := h.gdList(detector, criterion("updatedAt", map[string]any{"greaterThanOrEqual": 1700000000000})); len(got) != 1 {
		t.Fatalf("the Long operator takes epoch milliseconds: %v", got)
	}
	rule := criterion("updatedAt", map[string]any{"gte": 1700000000000})
	rule["name"], rule["action"] = "wide", "ARCHIVE"
	expect(t, h.gd("POST", "/detector/"+detector+"/filter", rule), 400, "BadRequestException")
}
