package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func amEvidencePath(assessment, set, folder string) string {
	return "/assessments/" + assessment + "/controlSets/" + set + "/evidenceFolders/" + folder
}

func TestAuditManagerManualEvidenceIsStoredAndRead(t *testing.T) {
	h, control, _, assessment := amFixture(t)
	inject(t, h.db, "INSERT INTO am_test_objects VALUES('reports','evidence/org chart.pdf',x'255044462d'),('tokyo','evidence/tokyo.txt',x'61')")
	imported := h.am("POST", "/assessments/"+assessment+"/controlSets/Access/controls/"+control+"/evidence", map[string]any{"manualEvidence": []any{
		map[string]any{"textResponse": "MFA is enforced for the root user."}, map[string]any{"s3ResourcePath": "s3://reports/evidence/org chart.pdf"}}})
	expect(t, imported, 200, "")
	if errors, ok := imported.body["errors"].([]any); !ok || len(errors) != 0 {
		t.Fatalf("import %s", imported.raw)
	}
	folders := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+control, nil)
	folder := amMap(amPath(folders, "evidenceFolders", 0))
	id := str(folder["id"])
	for member, want := range map[string]any{"name": "2026-11-06", "date": amEpoch(h.now), "assessmentId": assessment, "controlSetId": "Access", "controlId": control, "controlName": "MFA",
		"author": "simulator-admin", "totalEvidence": json.Number("2"), "assessmentReportSelectionCount": json.Number("0"), "evidenceByTypeManualCount": json.Number("2"),
		"evidenceByTypeUserActivityCount": json.Number("0"), "evidenceByTypeConfigurationDataCount": json.Number("0"), "evidenceByTypeComplianceCheckCount": json.Number("0"), "evidenceByTypeComplianceCheckIssuesCount": json.Number("0")} {
		if folder[member] != want {
			t.Fatalf("folder %s is %v, want %v: %v", member, folder[member], want, folder)
		}
	}
	if one := h.ok("GET", amEvidencePath(assessment, "Access", id), nil); fmt.Sprint(one["evidenceFolder"]) != fmt.Sprint(folder) {
		t.Fatalf("GetEvidenceFolder %v", one)
	}
	listed := h.ok("GET", amEvidencePath(assessment, "Access", id)+"/evidence", nil)
	text, object := amMap(amPath(listed, "evidence", 0)), amMap(amPath(listed, "evidence", 1))
	for member, want := range map[string]any{"evidenceFolderId": id, "time": amEpoch(h.now), "dataSource": "Manual", "evidenceByType": "Manual", "evidenceAwsAccountId": "000000000000",
		"awsAccountId": "000000000000", "assessmentReportSelection": "No"} {
		if text[member] != want || object[member] != want {
			t.Fatalf("evidence %s is %v and %v, want %v", member, text[member], object[member], want)
		}
	}
	if amPath(text, "resourcesIncluded", 0, "value") != "MFA is enforced for the root user." || amPath(text, "resourcesIncluded", 0, "arn") != nil ||
		amPath(object, "resourcesIncluded", 0, "value") != "s3://reports/evidence/org chart.pdf" || amPath(object, "resourcesIncluded", 0, "arn") != "arn:aws:s3:::reports/evidence/org chart.pdf" {
		t.Fatalf("evidence content %v", listed)
	}
	// Nothing is evaluated, so no compliance check, IAM identity or event is reported.
	for _, member := range []string{"complianceCheck", "iamId", "eventName", "eventSource", "attributes"} {
		if _, reported := text[member]; reported {
			t.Fatalf("%s is reported: %v", member, text)
		}
	}
	one := h.ok("GET", amEvidencePath(assessment, "Access", id)+"/evidence/"+str(object["id"]), nil)
	if fmt.Sprint(one["evidence"]) != fmt.Sprint(object) {
		t.Fatalf("GetEvidence %v", one)
	}
	view := h.ok("GET", "/assessments/"+assessment, nil)
	if amPath(view, "assessment", "framework", "controlSets", 0, "manualEvidenceCount") != json.Number("2") || amPath(view, "assessment", "framework", "controlSets", 0, "controls", 0, "evidenceCount") != json.Number("2") ||
		amPath(view, "assessment", "framework", "controlSets", 0, "controls", 0, "assessmentReportEvidenceCount") != json.Number("0") {
		t.Fatalf("counts %v", view)
	}
}

func TestAuditManagerManualEvidenceRefusalsStoreNothing(t *testing.T) {
	h, control, framework, assessment := amFixture(t)
	other := h.assessment("other", framework)
	inject(t, h.db, "INSERT INTO am_test_objects VALUES('tokyo','evidence/tokyo.txt',x'61')")
	expect(t, h.importText(assessment, "Access", control, "kept"), 200, "")
	folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	evidence := str(amPath(h.ok("GET", amEvidencePath(assessment, "Access", folder)+"/evidence", nil), "evidence", 0, "id"))
	before := h.state()
	path := "/assessments/" + assessment + "/controlSets/Access/controls/" + control + "/evidence"
	for name, item := range map[string]map[string]any{
		"two members":              {"textResponse": "a", "s3ResourcePath": "s3://reports/a"},
		"no member":                {},
		"uploaded file":            {"evidenceFileName": "chart.pdf"},
		"missing object":           {"s3ResourcePath": "s3://reports/evidence/none.pdf"},
		"object of another Region": {"s3ResourcePath": "s3://tokyo/evidence/tokyo.txt"},
		"bucket only":              {"s3ResourcePath": "s3://reports"},
		"bucket and slash":         {"s3ResourcePath": "s3://reports/"},
		"no bucket":                {"s3ResourcePath": "s3:///evidence/tokyo.txt"},
		"not an S3 URI":            {"s3ResourcePath": "https://reports/a"},
		"empty text":               {"textResponse": ""},
		"text over 1000":           {"textResponse": strings.Repeat("a", 1001)},
	} {
		// One refused item refuses the whole batch.
		r := h.am("POST", path, map[string]any{"manualEvidence": []any{map[string]any{"textResponse": "valid"}, item}})
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		h.refused(before, r, 400, "ValidationException")
	}
	h.refused(before, h.am("POST", path, map[string]any{"manualEvidence": []any{}}), 400, "ValidationException")
	many := make([]string, 51)
	for i := range many {
		many[i] = "x"
	}
	h.refused(before, h.importText(assessment, "Access", control, many...), 400, "ValidationException")
	unknown := "00000000-0000-4000-8000-000000000000"
	h.refused(before, h.importText(unknown, "Access", control, "x"), 404, "ResourceNotFoundException")
	h.refused(before, h.importText(assessment, "Nowhere", control, "x"), 404, "ResourceNotFoundException")
	missing := h.importText(assessment, "Access", unknown, "x")
	h.refused(before, missing, 404, "ResourceNotFoundException")
	if missing.body["resourceType"] != "control" || missing.body["resourceId"] != unknown {
		t.Fatalf("not found members %s", missing.raw)
	}
	// Reads name the assessment the folder belongs to and the folder the evidence belongs to.
	expect(t, h.am("GET", amEvidencePath(other, "Access", folder), nil), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", amEvidencePath(other, "Access", folder)+"/evidence", nil), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", amEvidencePath(assessment, "Access", unknown), nil), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", amEvidencePath(assessment, "Access", folder)+"/evidence/"+unknown, nil), 404, "ResourceNotFoundException")
	expect(t, h.importText(other, "Access", control, "elsewhere"), 200, "")
	elsewhere := str(amPath(h.ok("GET", "/assessments/"+other+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	expect(t, h.am("GET", amEvidencePath(other, "Access", elsewhere)+"/evidence/"+evidence, nil), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", "/assessments/"+unknown+"/evidenceFolders", nil), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", "/assessments/"+unknown+"/evidenceFolders-by-assessment-control/Access/"+control, nil), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Nowhere/"+control, nil), 404, "ResourceNotFoundException")
}

// The quota is per control and per UTC day of the engine clock, and holds on
// the second and third day as on the first.
func TestAuditManagerDailyManualEvidenceQuotaPerControl(t *testing.T) {
	h := newAuditHarness(t)
	mfa, backup := h.control("MFA"), h.control("Backups")
	assessment := h.assessment("Q4", h.framework("Baseline", map[string][]string{"Access": {mfa, backup}, "Backup": {mfa}}))
	fifty := make([]string, 50)
	for i := range fifty {
		fifty[i] = fmt.Sprint("evidence ", i)
	}
	h.now = time.Date(2026, 11, 6, 23, 59, 59, 999_000_000, time.UTC)
	for day := range 3 {
		expect(t, h.importText(assessment, "Access", mfa, fifty...), 200, "")
		expect(t, h.importText(assessment, "Access", mfa, fifty[:49]...), 200, "")
		before := h.state()
		h.refused(before, h.importText(assessment, "Access", mfa, "ninety-nine plus two", "over"), 400, "ValidationException")
		expect(t, h.importText(assessment, "Access", mfa, "the hundredth"), 200, "")
		before = h.state()
		h.refused(before, h.importText(assessment, "Access", mfa, "one more"), 400, "ValidationException")
		// Another control, and the same control in another control set, have their own count.
		expect(t, h.importText(assessment, "Access", backup, "other control"), 200, "")
		expect(t, h.importText(assessment, "Backup", mfa, "other control set"), 200, "")
		if n := h.count("SELECT count(*) FROM aws_auditmanager_folders"); n != 3*(day+1) {
			t.Fatalf("day %d: %d folders", day, n)
		}
		// One millisecond later is the next UTC day.
		h.now = h.now.Add(time.Millisecond)
		if day == 1 {
			h.now = h.now.Add(40 * 24 * time.Hour)
		}
		h.now = time.Date(h.now.Year(), h.now.Month(), h.now.Day(), 23, 59, 59, 999_000_000, time.UTC).Add(-24 * time.Hour).Add(24 * time.Hour)
	}
	folders := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+mfa, nil)
	if len(amList(folders["evidenceFolders"])) != 3 || amPath(folders, "evidenceFolders", 0, "name") != "2026-11-06" || amPath(folders, "evidenceFolders", 1, "name") != "2026-11-07" ||
		amPath(folders, "evidenceFolders", 2, "name") != "2026-12-18" || amPath(folders, "evidenceFolders", 2, "totalEvidence") != json.Number("100") {
		t.Fatalf("folders %v", folders)
	}
}

func TestAuditManagerEvidenceStorageBudget(t *testing.T) {
	h, control, _, assessment := amFixture(t)
	expect(t, h.importText(assessment, "Access", control, "first"), 200, "")
	inject(t, h.db, fmt.Sprintf("UPDATE aws_auditmanager_evidence SET value=CAST(zeroblob(%d) AS TEXT)", amEvidenceBytes-4))
	expect(t, h.importText(assessment, "Access", control, "four"), 200, "")
	before := h.state()
	h.refused(before, h.importText(assessment, "Access", control, "x"), 400, "ValidationException")
}

func TestAuditManagerEvidenceListsFilterAndPage(t *testing.T) {
	h := newAuditHarness(t)
	mfa, backup := h.control("MFA"), h.control("Backups")
	framework := h.framework("Baseline", map[string][]string{"Access": {mfa, backup}, "Backup": {mfa}})
	assessment, other := h.assessment("Q4", framework), h.assessment("other", framework)
	expect(t, h.importText(assessment, "Access", mfa, "a", "b", "c"), 200, "")
	expect(t, h.importText(assessment, "Access", backup, "d"), 200, "")
	expect(t, h.importText(assessment, "Backup", mfa, "e"), 200, "")
	expect(t, h.importText(other, "Access", mfa, "f"), 200, "")
	h.now = h.now.Add(24 * time.Hour)
	expect(t, h.importText(assessment, "Access", mfa, "g"), 200, "")
	all := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil)
	if len(amList(all["evidenceFolders"])) != 4 || all["nextToken"] != nil {
		t.Fatalf("folders of the assessment %v", all)
	}
	// Only the folders of this assessment, control set and control.
	mine := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+mfa, nil)
	if len(amList(mine["evidenceFolders"])) != 2 || amPath(mine, "evidenceFolders", 0, "totalEvidence") != json.Number("3") || amPath(mine, "evidenceFolders", 1, "name") != "2026-11-07" {
		t.Fatalf("folders of the control %v", mine)
	}
	page := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders?maxResults=2", nil)
	token := str(page["nextToken"])
	if len(amList(page["evidenceFolders"])) != 2 || token == "" {
		t.Fatalf("page %v", page)
	}
	rest := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders?maxResults=2&nextToken="+token, nil)
	if len(amList(rest["evidenceFolders"])) != 2 || rest["nextToken"] != nil || amPath(rest, "evidenceFolders", 1, "name") != "2026-11-07" {
		t.Fatalf("page 2 %v", rest)
	}
	expect(t, h.am("GET", "/assessments/"+other+"/evidenceFolders?nextToken="+token, nil), 400, "ValidationException")
	expect(t, h.am("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+mfa+"?nextToken="+token, nil), 400, "ValidationException")
	byControl := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+mfa+"?maxResults=1", nil)
	if len(amList(byControl["evidenceFolders"])) != 1 || byControl["nextToken"] == nil {
		t.Fatalf("by control %v", byControl)
	}
	byControl = h.ok("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+mfa+"?maxResults=1&nextToken="+str(byControl["nextToken"]), nil)
	if amPath(byControl, "evidenceFolders", 0, "name") != "2026-11-07" || byControl["nextToken"] != nil {
		t.Fatalf("by control page 2 %v", byControl)
	}
	folder := str(amPath(mine, "evidenceFolders", 0, "id"))
	var seen []string
	next := ""
	for range 3 {
		evidence := h.ok("GET", amEvidencePath(assessment, "Access", folder)+"/evidence?maxResults=1"+next, nil)
		if len(amList(evidence["evidence"])) != 1 {
			t.Fatalf("evidence page %v", evidence)
		}
		seen = append(seen, str(amPath(evidence, "evidence", 0, "resourcesIncluded", 0, "value")))
		next = "&nextToken=" + str(evidence["nextToken"])
	}
	if strings.Join(seen, "") != "abc" || next != "&nextToken=" {
		t.Fatalf("evidence pages %v then %q", seen, next)
	}
	expect(t, h.am("GET", amEvidencePath(assessment, "Access", folder)+"/evidence?nextToken="+token, nil), 400, "ValidationException")
}

// The AWS SDK code example passes a folder ID as controlSetId, so a folder is
// found by its own ID inside the assessment; the folder's own control set is
// still authorized.
func TestAuditManagerFolderReadsAuthorizeTheFoldersControlSet(t *testing.T) {
	h, control, _, assessment := amFixture(t)
	expect(t, h.importText(assessment, "Access", control, "a"), 200, "")
	folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	evidence := str(amPath(h.ok("GET", amEvidencePath(assessment, folder, folder)+"/evidence", nil), "evidence", 0, "id"))
	expect(t, h.am("GET", amEvidencePath(assessment, folder, folder), nil), 200, "")
	expect(t, h.am("GET", amEvidencePath(assessment, folder, folder)+"/evidence/"+evidence, nil), 200, "")
	arn := "arn:aws:auditmanager:us-east-1:000000000000:assessment/" + assessment + "/controlSet/"
	for action, path := range map[string]string{"GetEvidenceFolder": "", "GetEvidenceByEvidenceFolder": "/evidence", "GetEvidence": "/evidence/" + evidence} {
		h.policy.deny = map[string]bool{"auditmanager:" + action + " " + arn + "Access": true}
		expect(t, h.am("GET", amEvidencePath(assessment, folder, folder)+path, nil), 403, "AccessDeniedException")
		expect(t, h.am("GET", amEvidencePath(assessment, "Access", folder)+path, nil), 403, "AccessDeniedException")
		h.policy.deny = map[string]bool{"auditmanager:" + action + " " + arn + folder: true}
		expect(t, h.am("GET", amEvidencePath(assessment, folder, folder)+path, nil), 403, "AccessDeniedException")
		expect(t, h.am("GET", amEvidencePath(assessment, "Access", folder)+path, nil), 200, "")
	}
}

func TestAuditManagerReportSelection(t *testing.T) {
	h, control, framework, assessment := amFixture(t)
	other := h.assessment("other", framework)
	expect(t, h.importText(assessment, "Access", control, "a", "b", "c"), 200, "")
	expect(t, h.importText(other, "Access", control, "x"), 200, "")
	folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	foreign := str(amPath(h.ok("GET", "/assessments/"+other+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	var ids []any
	for _, item := range amList(h.ok("GET", amEvidencePath(assessment, "Access", folder)+"/evidence", nil)["evidence"]) {
		ids = append(ids, amMap(item)["id"])
	}
	selection := func() string {
		out := ""
		for _, item := range amList(h.ok("GET", amEvidencePath(assessment, "Access", folder)+"/evidence", nil)["evidence"]) {
			out += str(amMap(item)["assessmentReportSelection"]) + " "
		}
		return out + fmt.Sprint(amPath(h.ok("GET", amEvidencePath(assessment, "Access", folder), nil), "evidenceFolder", "assessmentReportSelectionCount"), " ",
			amPath(h.ok("GET", "/assessments/"+assessment, nil), "assessment", "framework", "controlSets", 0, "controls", 0, "assessmentReportEvidenceCount"))
	}
	added := h.ok("PUT", "/assessments/"+assessment+"/batchAssociateToAssessmentReport", map[string]any{"evidenceFolderId": folder, "evidenceIds": ids[:2]})
	if fmt.Sprint(added["evidenceIds"]) != fmt.Sprint(ids[:2]) || len(amList(added["errors"])) != 0 || added["errors"] == nil || selection() != "Yes Yes No 2 2" {
		t.Fatalf("batch associate %v, %s", added, selection())
	}
	removed := h.ok("PUT", "/assessments/"+assessment+"/batchDisassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder, "evidenceIds": ids[:1]})
	if fmt.Sprint(removed["evidenceIds"]) != fmt.Sprint(ids[:1]) || selection() != "No Yes No 1 1" {
		t.Fatalf("batch disassociate %v, %s", removed, selection())
	}
	if r := h.am("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder}); r.status != 200 || strings.TrimSpace(r.raw) != "{}" || selection() != "Yes Yes Yes 3 3" {
		t.Fatalf("associate folder %d %s, %s", r.status, r.raw, selection())
	}
	before := h.state()
	unknown := "00000000-0000-4000-8000-000000000000"
	// One unknown evidence ID refuses the batch and leaves the selection as it was.
	h.refused(before, h.am("PUT", "/assessments/"+assessment+"/batchDisassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder, "evidenceIds": []any{ids[0], unknown}}), 404, "ResourceNotFoundException")
	for _, op := range []string{"associateToAssessmentReport", "disassociateFromAssessmentReport", "batchAssociateToAssessmentReport", "batchDisassociateFromAssessmentReport"} {
		input := map[string]any{"evidenceFolderId": foreign}
		if strings.HasPrefix(op, "batch") {
			input["evidenceIds"] = ids[:1]
		}
		// A folder of another assessment, an unknown folder and an unknown assessment are not found.
		h.refused(before, h.am("PUT", "/assessments/"+assessment+"/"+op, input), 404, "ResourceNotFoundException")
		input["evidenceFolderId"] = folder
		h.refused(before, h.am("PUT", "/assessments/"+unknown+"/"+op, input), 404, "ResourceNotFoundException")
		h.refused(before, h.am("PUT", "/assessments/"+other+"/"+op, input), 404, "ResourceNotFoundException")
		delete(input, "evidenceFolderId")
		h.refused(before, h.am("PUT", "/assessments/"+assessment+"/"+op, input), 400, "ValidationException")
	}
	// Evidence of another folder of the same assessment is not in the named folder.
	h.now = h.now.Add(24 * time.Hour)
	expect(t, h.importText(assessment, "Access", control, "next day"), 200, "")
	h.now = h.now.Add(-24 * time.Hour)
	second := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 1, "id"))
	later := amPath(h.ok("GET", amEvidencePath(assessment, "Access", second)+"/evidence", nil), "evidence", 0, "id")
	before = h.state()
	h.refused(before, h.am("PUT", "/assessments/"+assessment+"/batchDisassociateFromAssessmentReport", map[string]any{"evidenceFolderId": second, "evidenceIds": []any{ids[0]}}), 404, "ResourceNotFoundException")
	h.refused(before, h.am("PUT", "/assessments/"+assessment+"/batchAssociateToAssessmentReport", map[string]any{"evidenceFolderId": folder, "evidenceIds": []any{later}}), 404, "ResourceNotFoundException")
	fiftyOne := make([]any, 51)
	for i := range fiftyOne {
		fiftyOne[i] = ids[0]
	}
	h.refused(before, h.am("PUT", "/assessments/"+assessment+"/batchAssociateToAssessmentReport", map[string]any{"evidenceFolderId": folder, "evidenceIds": fiftyOne}), 400, "ValidationException")
	if r := h.am("PUT", "/assessments/"+assessment+"/disassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder}); r.status != 200 || selection() != "No No No 0 0" {
		t.Fatalf("disassociate folder %d %s, %s", r.status, r.raw, selection())
	}
	// The other assessment's selection never moved.
	if n := h.count("SELECT count(*) FROM aws_auditmanager_evidence WHERE folder=? AND selected=1", foreign); n != 0 {
		t.Fatalf("%d foreign evidence selected", n)
	}
}

// Many callers at once never see an internal error, and the daily quota holds.
func TestAuditManagerConcurrentWritesNeverFailInternally(t *testing.T) {
	h, control, _, assessment := amFixture(t)
	expect(t, h.importText(assessment, "Access", control, "seed"), 200, "")
	folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[string]int{}
	run := func(name string, call func() reply) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := call()
			mu.Lock()
			defer mu.Unlock()
			statuses[fmt.Sprint(name, " ", r.status)]++
			if r.status >= 500 {
				t.Errorf("%s: %d %s", name, r.status, r.raw)
			}
		}()
	}
	for i := range 30 {
		run("import", func() reply { return h.importText(assessment, "Access", control, "a", "b", "c", "d") })
		run("select", func() reply {
			return h.am("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
		})
		run("report", func() reply {
			return h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": fmt.Sprint("r", i)})
		})
		run("update", func() reply {
			return h.am("PUT", "/assessments/"+assessment, map[string]any{"scope": map[string]any{}, "assessmentName": fmt.Sprint("n", i)})
		})
		run("tag", func() reply {
			return h.am("POST", "/tags/arn:aws:auditmanager:us-east-1:000000000000:assessment%2F"+assessment, map[string]any{"tags": map[string]any{fmt.Sprint("k", i): "v"}})
		})
	}
	wg.Wait()
	if n := h.count("SELECT count(*) FROM aws_auditmanager_evidence"); n != 97 || statuses["import 200"] != 24 || statuses["import 400"] != 6 {
		t.Fatalf("%d evidence rows, %v", n, statuses)
	}
	if h.count("SELECT count(*) FROM aws_auditmanager_reports WHERE status='COMPLETE'") != statuses["report 200"] || h.count("SELECT count(*) FROM am_test_objects") != statuses["report 200"] {
		t.Fatalf("reports and objects differ: %v", statuses)
	}
}
