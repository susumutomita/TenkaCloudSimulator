package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// amFixture is one control in one control set of one active assessment.
func amFixture(t *testing.T) (h *amHarness, control, framework, assessment string) {
	t.Helper()
	h = newAuditHarness(t)
	control = h.control("MFA")
	framework = h.framework("Baseline", map[string][]string{"Access": {control}})
	return h, control, framework, h.assessment("Q4", framework)
}

func TestAuditManagerAssessmentWireShapeAndEdits(t *testing.T) {
	h := newAuditHarness(t)
	mfa, backup := h.control("MFA"), h.control("Backups")
	created := h.am("POST", "/assessmentFrameworks", map[string]any{"name": "Baseline", "description": "house rules", "complianceType": "SOC2", "controlSets": amSets(map[string][]string{"Access": {mfa}, "Backup": {backup}})})
	framework := str(amPath(created.body, "framework", "id"))
	input := amAssessmentInput("Q4", framework)
	input["description"] = "fourth quarter"
	input["tags"] = map[string]any{"team": "a"}
	// Audit Manager ignores awsServices and shows it as empty.
	input["scope"] = map[string]any{"awsAccounts": []any{map[string]any{"id": "111122223333", "emailAddress": "a@example.com", "name": "member"}}, "awsServices": []any{map[string]any{"serviceName": "s3"}}}
	r := h.am("POST", "/assessments", input)
	expect(t, r, 200, "")
	id := str(amPath(r.body, "assessment", "metadata", "id"))
	check := func(body map[string]any) {
		t.Helper()
		a := amMap(body["assessment"])
		if a["arn"] != "arn:aws:auditmanager:us-east-1:000000000000:assessment/"+id || amPath(a, "awsAccount", "id") != "000000000000" || amPath(a, "tags", "team") != "a" ||
			amPath(a, "metadata", "name") != "Q4" || amPath(a, "metadata", "description") != "fourth quarter" || amPath(a, "metadata", "complianceType") != "SOC2" ||
			amPath(a, "metadata", "status") != "ACTIVE" || amPath(a, "metadata", "creationTime") != amEpoch(h.now) || amPath(a, "metadata", "lastUpdated") != amEpoch(h.now) ||
			amPath(a, "metadata", "assessmentReportsDestination", "destination") != "s3://reports/audits/" || amPath(a, "metadata", "roles", 0, "roleType") != "PROCESS_OWNER" ||
			amPath(a, "metadata", "scope", "awsAccounts", 0, "name") != "member" || len(amList(amPath(a, "metadata", "scope", "awsServices"))) != 0 || amPath(a, "metadata", "scope", "awsServices") == nil ||
			amPath(a, "framework", "id") != framework || amPath(a, "framework", "arn") != "arn:aws:auditmanager:us-east-1:000000000000:assessmentFramework/"+framework ||
			amPath(a, "framework", "metadata", "name") != "Baseline" || amPath(a, "framework", "metadata", "description") != "house rules" || amPath(a, "framework", "metadata", "complianceType") != "SOC2" ||
			amPath(a, "framework", "controlSets", 1, "id") != "Backup" || amPath(a, "framework", "controlSets", 1, "status") != "ACTIVE" ||
			amPath(a, "framework", "controlSets", 1, "controls", 0, "id") != backup || amPath(a, "framework", "controlSets", 1, "controls", 0, "evidenceCount") != json.Number("0") ||
			amPath(a, "framework", "controlSets", 1, "manualEvidenceCount") != json.Number("0") || amPath(a, "framework", "controlSets", 1, "systemEvidenceCount") != json.Number("0") {
			t.Fatalf("assessment %v", body)
		}
	}
	check(r.body)
	got := h.ok("GET", "/assessments/"+id, nil)
	check(got)
	if _, reported := got["userRole"]; reported {
		t.Fatalf("userRole is not known to the simulator: %v", got)
	}
	created2 := h.now
	h.now = h.now.Add(2 * time.Hour)
	// scope is required; members that are left out keep their stored value.
	expect(t, h.am("PUT", "/assessments/"+id, map[string]any{"assessmentName": "x"}), 400, "ValidationException")
	updated := h.ok("PUT", "/assessments/"+id, map[string]any{"scope": map[string]any{"awsAccounts": []any{map[string]any{"id": "000000000000"}}}})
	if amPath(updated, "assessment", "metadata", "name") != "Q4" || amPath(updated, "assessment", "metadata", "description") != "fourth quarter" || amPath(updated, "assessment", "metadata", "scope", "awsAccounts", 0, "id") != "000000000000" ||
		amPath(updated, "assessment", "metadata", "roles", 0, "roleArn") != "arn:aws:iam::000000000000:role/auditor" || amPath(updated, "assessment", "metadata", "lastUpdated") != amEpoch(h.now) || amPath(updated, "assessment", "metadata", "creationTime") != amEpoch(created2) {
		t.Fatalf("update %v", updated)
	}
	// Everything GetAssessment reports for the editable members is accepted back.
	updated = h.ok("PUT", "/assessments/"+id, map[string]any{"assessmentName": "Q4 final", "assessmentDescription": "closed", "scope": amPath(got, "assessment", "metadata", "scope"),
		"assessmentReportsDestination": map[string]any{"destinationType": "S3", "destination": "s3://other"},
		"roles":                        []any{map[string]any{"roleType": "RESOURCE_OWNER", "roleArn": "arn:aws:iam::000000000000:role/owner"}}})
	if amPath(updated, "assessment", "metadata", "name") != "Q4 final" || amPath(updated, "assessment", "metadata", "description") != "closed" || amPath(updated, "assessment", "metadata", "scope", "awsAccounts", 0, "id") != "111122223333" ||
		amPath(updated, "assessment", "metadata", "assessmentReportsDestination", "destination") != "s3://other" || amPath(updated, "assessment", "metadata", "roles", 0, "roleType") != "RESOURCE_OWNER" {
		t.Fatalf("update %v", updated)
	}
	// Deleting the framework does not affect the assessment created from it.
	expect(t, h.am("DELETE", "/assessmentFrameworks/"+framework, nil), 200, "")
	if still := h.ok("GET", "/assessments/"+id, nil); amPath(still, "assessment", "framework", "metadata", "name") != "Baseline" || amPath(still, "assessment", "framework", "controlSets", 0, "controls", 0, "id") != mfa {
		t.Fatalf("assessment after framework deletion %v", still)
	}
}

func TestAuditManagerAssessmentRefusalsStoreNothing(t *testing.T) {
	h, _, framework, assessment := amFixture(t)
	before := h.state()
	with := func(change func(map[string]any)) map[string]any {
		input := amAssessmentInput("x", framework)
		change(input)
		return input
	}
	// In CreateAssessment, roleType can only be PROCESS_OWNER.
	h.refused(before, h.am("POST", "/assessments", with(func(in map[string]any) {
		in["roles"] = []any{map[string]any{"roleType": "PROCESS_OWNER", "roleArn": "arn:aws:iam::000000000000:role/a"}, map[string]any{"roleType": "RESOURCE_OWNER", "roleArn": "arn:aws:iam::000000000000:role/b"}}
	})), 400, "ValidationException")
	missing := h.am("POST", "/assessments", with(func(in map[string]any) { in["frameworkId"] = "00000000-0000-4000-8000-000000000000" }))
	h.refused(before, missing, 404, "ResourceNotFoundException")
	if missing.body["resourceType"] != "assessmentFramework" {
		t.Fatalf("not found members %s", missing.raw)
	}
	for _, member := range []string{"name", "assessmentReportsDestination", "scope", "roles", "frameworkId"} {
		h.refused(before, h.am("POST", "/assessments", with(func(in map[string]any) { delete(in, member) })), 400, "ValidationException")
	}
	h.refused(before, h.am("POST", "/assessments", with(func(in map[string]any) {
		in["assessmentReportsDestination"] = map[string]any{"destination": "https://reports"}
	})), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessments", with(func(in map[string]any) {
		in["scope"] = map[string]any{"awsAccounts": []any{map[string]any{"id": "12"}}}
	})), 400, "ValidationException")
	unknown := "00000000-0000-4000-8000-000000000000"
	h.refused(before, h.am("GET", "/assessments/"+unknown, nil), 404, "ResourceNotFoundException")
	h.refused(before, h.am("PUT", "/assessments/"+unknown, map[string]any{"scope": map[string]any{}}), 404, "ResourceNotFoundException")
	h.refused(before, h.am("PUT", "/assessments/"+unknown+"/status", map[string]any{"status": "INACTIVE"}), 404, "ResourceNotFoundException")
	h.refused(before, h.am("DELETE", "/assessments/"+unknown, nil), 404, "ResourceNotFoundException")
	h.refused(before, h.am("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "PAUSED"}), 400, "ValidationException")
	h.refused(before, h.am("GET", "/assessments/not-a-uuid", nil), 400, "ValidationException")
}

func TestAuditManagerInactiveIsIrreversibleAndReadOnly(t *testing.T) {
	h, control, _, assessment := amFixture(t)
	expect(t, h.importText(assessment, "Access", control, "before"), 200, "")
	folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	// ACTIVE to ACTIVE changes nothing but succeeds.
	same := h.ok("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "ACTIVE"})
	if amPath(same, "assessment", "metadata", "status") != "ACTIVE" || amPath(same, "assessment", "framework", "controlSets", 0, "status") != "ACTIVE" {
		t.Fatalf("status %v", same)
	}
	h.now = h.now.Add(time.Minute)
	inactive := h.ok("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "INACTIVE"})
	if amPath(inactive, "assessment", "metadata", "status") != "INACTIVE" || amPath(inactive, "assessment", "framework", "controlSets", 0, "status") != "REVIEWED" ||
		amPath(inactive, "assessment", "framework", "controlSets", 0, "controls", 0, "status") != "REVIEWED" || amPath(inactive, "assessment", "metadata", "lastUpdated") != amEpoch(h.now) {
		t.Fatalf("inactive %v", inactive)
	}
	before := h.state()
	h.refused(before, h.am("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "ACTIVE"}), 400, "ValidationException")
	h.refused(before, h.am("PUT", "/assessments/"+assessment, map[string]any{"scope": map[string]any{}, "assessmentName": "renamed"}), 400, "ValidationException")
	h.refused(before, h.importText(assessment, "Access", control, "after"), 400, "ValidationException")
	expect(t, h.am("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "INACTIVE"}), 200, "")
	// Evidence stays readable, the report selection can change and a report
	// can still be generated.
	h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
	if report := h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "closing"}); amPath(report, "assessmentReport", "status") != "COMPLETE" {
		t.Fatalf("report %v", report)
	}
	h.ok("PUT", "/assessments/"+assessment+"/disassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder})
	if listed := h.ok("GET", "/assessments?status=INACTIVE", nil); len(amList(listed["assessmentMetadata"])) != 1 {
		t.Fatalf("list %v", listed)
	}
}

func TestAuditManagerActiveAssessmentQuotaCountsOnlyActiveOnes(t *testing.T) {
	h, _, framework, first := amFixture(t)
	for i := 1; i < amAssessmentQuota; i++ {
		h.assessment(fmt.Sprint("a", i), framework)
	}
	before := h.state()
	h.refused(before, h.am("POST", "/assessments", amAssessmentInput("one more", framework)), 402, "ServiceQuotaExceededException")
	expect(t, h.am("PUT", "/assessments/"+first+"/status", map[string]any{"status": "INACTIVE"}), 200, "")
	h.assessment("fits after one became inactive", framework)
	expect(t, h.am("POST", "/assessments", amAssessmentInput("full again", framework)), 402, "ServiceQuotaExceededException")
}

func TestAuditManagerListsFilterAndPage(t *testing.T) {
	h, control, framework, first := amFixture(t)
	second, third := h.assessment("second", framework), h.assessment("third", framework)
	expect(t, h.am("PUT", "/assessments/"+second+"/status", map[string]any{"status": "INACTIVE"}), 200, "")
	all := h.ok("GET", "/assessments", nil)
	if len(amList(all["assessmentMetadata"])) != 3 || amPath(all, "assessmentMetadata", 0, "id") != first || amPath(all, "assessmentMetadata", 0, "roles", 0, "roleType") != "PROCESS_OWNER" ||
		amPath(all, "assessmentMetadata", 0, "creationTime") != amEpoch(h.now) || all["nextToken"] != nil {
		t.Fatalf("list %v", all)
	}
	active := h.ok("GET", "/assessments?status=ACTIVE", nil)
	if len(amList(active["assessmentMetadata"])) != 2 || amPath(active, "assessmentMetadata", 1, "id") != third {
		t.Fatalf("active %v", active)
	}
	page := h.ok("GET", "/assessments?maxResults=1", nil)
	token := str(page["nextToken"])
	if len(amList(page["assessmentMetadata"])) != 1 || amPath(page, "assessmentMetadata", 0, "id") != first || token == "" {
		t.Fatalf("page %v", page)
	}
	page = h.ok("GET", "/assessments?maxResults=1&nextToken="+token, nil)
	if amPath(page, "assessmentMetadata", 0, "id") != second || page["nextToken"] == nil {
		t.Fatalf("page 2 %v", page)
	}
	page = h.ok("GET", "/assessments?maxResults=1&nextToken="+str(page["nextToken"]), nil)
	if amPath(page, "assessmentMetadata", 0, "id") != third || page["nextToken"] != nil {
		t.Fatalf("page 3 %v", page)
	}
	// A token belongs to its operation, Region and filter.
	expect(t, h.am("GET", "/assessments?status=ACTIVE&nextToken="+token, nil), 400, "ValidationException")
	expect(t, h.am("GET", "/assessmentFrameworks?frameworkType=Custom&nextToken="+token, nil), 400, "ValidationException")
	expect(t, h.in("ap-northeast-1", "GET", "/assessments?nextToken="+token, nil), 400, "ValidationException")
	expect(t, h.am("GET", "/assessments?nextToken=AAAA", nil), 400, "ValidationException")
	expect(t, h.am("GET", "/assessments?maxResults=0", nil), 400, "ValidationException")
	expect(t, h.am("GET", "/assessments?maxResults=1001", nil), 400, "ValidationException")

	for i := range 2 {
		h.framework(fmt.Sprint("more", i), map[string][]string{"Access": {control}})
	}
	frameworks := h.ok("GET", "/assessmentFrameworks?frameworkType=Custom&maxResults=2", nil)
	if len(amList(frameworks["frameworkMetadataList"])) != 2 || amPath(frameworks, "frameworkMetadataList", 0, "id") != framework || frameworks["nextToken"] == nil {
		t.Fatalf("frameworks %v", frameworks)
	}
	frameworks = h.ok("GET", "/assessmentFrameworks?frameworkType=Custom&maxResults=2&nextToken="+str(frameworks["nextToken"]), nil)
	if len(amList(frameworks["frameworkMetadataList"])) != 1 || amPath(frameworks, "frameworkMetadataList", 0, "name") != "more1" || frameworks["nextToken"] != nil {
		t.Fatalf("frameworks page 2 %v", frameworks)
	}
	// A list without maxResults returns the simulator's default of 100 and a token for the rest.
	for i := range amDefaultPage - 3 {
		h.framework(fmt.Sprint("fill", i), map[string][]string{"Access": {control}})
	}
	if full := h.ok("GET", "/assessmentFrameworks?frameworkType=Custom", nil); len(amList(full["frameworkMetadataList"])) != amDefaultPage || full["nextToken"] != nil {
		t.Fatalf("default page %d %v", len(amList(full["frameworkMetadataList"])), full["nextToken"])
	}
}

func TestAuditManagerDeleteAssessmentRemovesEvidenceAndReportRecords(t *testing.T) {
	h, control, framework, assessment := amFixture(t)
	other := h.assessment("kept", framework)
	for _, id := range []string{assessment, other} {
		expect(t, h.importText(id, "Access", control, "evidence of "+id), 200, "")
		folder := str(amPath(h.ok("GET", "/assessments/"+id+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
		h.ok("PUT", "/assessments/"+id+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
		h.ok("POST", "/assessments/"+id+"/reports", map[string]any{"name": "r"})
	}
	expect(t, h.am("DELETE", "/assessments/"+assessment, nil), 200, "")
	expect(t, h.am("GET", "/assessments/"+assessment, nil), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", "/assessments/"+assessment+"/evidenceFolders", nil), 404, "ResourceNotFoundException")
	for table, want := range map[string]int{"aws_auditmanager_folders": 1, "aws_auditmanager_evidence": 1, "aws_auditmanager_reports": 1} {
		if n := h.count("SELECT count(*) FROM " + table); n != want {
			t.Fatalf("%s holds %d rows, want %d", table, n, want)
		}
	}
	// The published object is the customer's and stays in the bucket.
	if n := h.count("SELECT count(*) FROM am_test_objects WHERE key LIKE ?", "%"+assessment+"%"); n != 1 {
		t.Fatalf("%d objects of the deleted assessment", n)
	}
	if reports := h.ok("GET", "/assessmentReports", nil); len(amList(reports["assessmentReports"])) != 1 || amPath(reports, "assessmentReports", 0, "assessmentId") != other {
		t.Fatalf("reports %v", reports)
	}
	if !strings.Contains(h.state(), other) {
		t.Fatal("the other assessment is kept")
	}
}
