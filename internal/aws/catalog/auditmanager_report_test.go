package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// amSelected is an assessment with one piece of evidence selected for its report.
func amSelected(t *testing.T) (h *amHarness, control, assessment, folder string) {
	t.Helper()
	h, control, _, assessment = amFixture(t)
	expect(t, h.importText(assessment, "Access", control, "The root user has MFA."), 200, "")
	folder = str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
	return h, control, assessment, folder
}

func TestAuditManagerReportContainsOnlySelectedEvidence(t *testing.T) {
	h := newAuditHarness(t)
	mfa, backup, unused := h.control("MFA"), h.control("Backups"), h.control("Unused")
	assessment := h.assessment("Q4", h.framework("Baseline", map[string][]string{"Access": {mfa, unused}, "Backup": {backup}}))
	inject(t, h.db, "INSERT INTO am_test_objects VALUES('reports','evidence/restore.log',x'6f6b')")
	expect(t, h.importText(assessment, "Access", mfa, "selected one", "not selected"), 200, "")
	expect(t, h.am("POST", "/assessments/"+assessment+"/controlSets/Backup/controls/"+backup+"/evidence", map[string]any{"manualEvidence": []any{map[string]any{"s3ResourcePath": "s3://reports/evidence/restore.log"}}}), 200, "")
	h.now = h.now.Add(24 * time.Hour)
	expect(t, h.importText(assessment, "Access", mfa, "selected on day two"), 200, "")
	folders := amList(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil)["evidenceFolders"])
	first := str(amPath(h.ok("GET", amEvidencePath(assessment, "Access", str(amMap(folders[0])["id"]))+"/evidence", nil), "evidence", 0, "id"))
	h.ok("PUT", "/assessments/"+assessment+"/batchAssociateToAssessmentReport", map[string]any{"evidenceFolderId": amMap(folders[0])["id"], "evidenceIds": []any{first}})
	h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": amMap(folders[1])["id"]})
	h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": amMap(folders[2])["id"]})
	// The control summary is the control as it is when the report is generated.
	h.ok("PUT", "/controls/"+mfa, map[string]any{"name": "MFA", "actionPlanTitle": "Enable MFA", "actionPlanInstructions": "Use a hardware key.",
		"controlMappingSources": []any{map[string]any{"sourceName": "manual", "sourceType": "MANUAL"}}})
	expect(t, h.am("DELETE", "/controls/"+backup, nil), 200, "")
	created := h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "Q4_report-1.final", "description": "for the auditor"})
	expect(t, created, 200, "")
	report := amMap(created.body["assessmentReport"])
	id := str(report["id"])
	for member, want := range map[string]any{"name": "Q4_report-1.final", "description": "for the auditor", "awsAccountId": "000000000000", "assessmentId": assessment, "assessmentName": "Q4",
		"author": "simulator-admin", "status": "COMPLETE", "creationTime": amEpoch(h.now)} {
		if report[member] != want {
			t.Fatalf("report %s is %v, want %v", member, report[member], want)
		}
	}
	var data []byte
	if err := h.db.QueryRow("SELECT data FROM am_test_objects WHERE bucket='reports' AND key=?", "audits/auditmanager/"+assessment+"/Q4_report-1.final-"+id+".json").Scan(&data); err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	if err := decoder.Decode(&document); err != nil || decoder.Decode(new(any)) == nil {
		t.Fatalf("the report is one JSON document: %v", err)
	}
	for path, want := range map[string]any{
		"format": amReportFormat, "report.id": id, "report.name": "Q4_report-1.final", "report.description": "for the auditor", "report.generatedBy": "simulator-admin",
		"report.generatedAt": h.now.Format(time.RFC3339Nano), "report.awsAccountId": "000000000000", "report.totalControlsIncluded": float64(2), "report.assessmentReportSelection": float64(3),
		"assessment.id": assessment, "assessment.name": "Q4", "assessment.status": "ACTIVE", "assessment.region": "us-east-1", "assessment.frameworkName": "Baseline",
		"assessment.awsAccountsInScope.0.id": "000000000000", "assessment.auditOwners.0.roleArn": "arn:aws:iam::000000000000:role/auditor",
		"controlSets.0.name": "Access", "controlSets.0.controls.0.id": mfa, "controlSets.0.controls.0.name": "MFA", "controlSets.0.controls.0.controlSet": "Access",
		"controlSets.0.controls.0.description": "about MFA", "controlSets.0.controls.0.testingInformation": "test MFA", "controlSets.0.controls.0.actionPlanTitle": "Enable MFA",
		"controlSets.0.controls.0.actionPlanInstructions": "Use a hardware key.", "controlSets.0.controls.0.assessmentReportSelection": float64(2),
		"controlSets.0.controls.0.evidenceFolders.0.name": "2026-11-06", "controlSets.0.controls.0.evidenceFolders.0.evidence.0.id": first,
		"controlSets.0.controls.0.evidenceFolders.0.evidence.0.textResponse": "selected one", "controlSets.0.controls.0.evidenceFolders.0.evidence.0.dataSource": "Manual",
		"controlSets.0.controls.0.evidenceFolders.0.evidence.0.evidenceByType": "Manual", "controlSets.0.controls.0.evidenceFolders.0.evidence.0.complianceCheck": "Inconclusive",
		"controlSets.0.controls.0.evidenceFolders.1.name": "2026-11-07", "controlSets.0.controls.0.evidenceFolders.1.evidence.0.textResponse": "selected on day two",
		// A deleted control keeps its evidence under the name it had; its summary is gone.
		"controlSets.1.name": "Backup", "controlSets.1.controls.0.name": "Backups", "controlSets.1.controls.0.evidenceFolders.0.evidence.0.s3ResourcePath": "s3://reports/evidence/restore.log",
	} {
		var steps []any
		for _, step := range strings.Split(path, ".") {
			var index int
			if _, err := fmt.Sscanf(step, "%d", &index); err == nil {
				steps = append(steps, index)
			} else {
				steps = append(steps, step)
			}
		}
		if got := amPath(document, steps...); got != want {
			t.Fatalf("%s is %v, want %v\n%s", path, got, want, data)
		}
	}
	if strings.Contains(string(data), "not selected") || strings.Contains(string(data), "Unused") || len(amList(amPath(document, "controlSets", 0, "controls"))) != 1 ||
		len(amList(amPath(document, "controlSets", 0, "controls", 0, "evidenceFolders", 0, "evidence"))) != 1 || amPath(document, "controlSets", 1, "controls", 0, "description") != nil {
		t.Fatalf("the report holds evidence that was not selected:\n%s", data)
	}
}

func TestAuditManagerReportRefusalsStoreNothing(t *testing.T) {
	h, control, framework, assessment := amFixture(t)
	expect(t, h.importText(assessment, "Access", control, "not selected"), 200, "")
	before := h.state()
	// At least one piece of evidence must be added to the assessment report first.
	h.refused(before, h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "empty"}), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "q", "queryStatement": "SELECT 1"}), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "has space"}), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"description": "no name"}), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessments/00000000-0000-4000-8000-000000000000/reports", map[string]any{"name": "r"}), 404, "ResourceNotFoundException")
	// Evidence selected in another assessment does not count for this one.
	other := h.assessment("other", framework)
	expect(t, h.importText(other, "Access", control, "theirs"), 200, "")
	h.ok("PUT", "/assessments/"+other+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": amPath(h.ok("GET", "/assessments/"+other+"/evidenceFolders", nil), "evidenceFolders", 0, "id")})
	before = h.state()
	h.refused(before, h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "still-empty"}), 400, "ValidationException")
}

// A report that cannot be published is recorded as FAILED and the bucket is
// left exactly as it was, also when the store refuses after a partial write.
func TestAuditManagerUnpublishableReportIsFailedAndLeavesTheBucketUntouched(t *testing.T) {
	for name, arrange := range map[string]func(h *amHarness, assessment string){
		"bucket does not exist": func(h *amHarness, assessment string) {
			h.ok("PUT", "/assessments/"+assessment, map[string]any{"scope": map[string]any{}, "assessmentReportsDestination": map[string]any{"destinationType": "S3", "destination": "s3://nowhere/x"}})
		},
		"bucket of another Region": func(h *amHarness, assessment string) {
			h.ok("PUT", "/assessments/"+assessment, map[string]any{"scope": map[string]any{}, "assessmentReportsDestination": map[string]any{"destinationType": "S3", "destination": "s3://tokyo"}})
		},
		"destination without a bucket": func(h *amHarness, assessment string) {
			h.ok("PUT", "/assessments/"+assessment, map[string]any{"scope": map[string]any{}, "assessmentReportsDestination": map[string]any{"destinationType": "S3", "destination": "s3:///x"}})
		},
		"no destination": func(h *amHarness, assessment string) {
			h.ok("PUT", "/assessments/"+assessment, map[string]any{"scope": map[string]any{}, "assessmentReportsDestination": map[string]any{"destinationType": "S3"}})
		},
		"store refuses after writing": func(h *amHarness, assessment string) { h.refuseAfterWrite = true },
	} {
		t.Run(name, func(t *testing.T) {
			h, _, assessment, _ := amSelected(t)
			arrange(h, assessment)
			report := h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"})
			if amPath(report, "assessmentReport", "status") != "FAILED" || h.count("SELECT count(*) FROM am_test_objects") != 0 ||
				h.count("SELECT count(*) FROM aws_auditmanager_reports WHERE status='FAILED' AND bucket='' AND object_key=''") != 1 {
				t.Fatalf("report %v, %d objects", report, h.count("SELECT count(*) FROM am_test_objects"))
			}
			if listed := h.ok("GET", "/assessmentReports", nil); amPath(listed, "assessmentReports", 0, "status") != "FAILED" {
				t.Fatalf("list %v", listed)
			}
		})
	}
	// An engine without a local Amazon S3 records FAILED too and reads no S3 evidence.
	h := newHarness(t, auditManager)
	a := &amHarness{harness: h}
	control := a.control("MFA")
	assessment := a.assessment("Q4", a.framework("Baseline", map[string][]string{"Access": {control}}))
	expect(t, a.importText(assessment, "Access", control, "text"), 200, "")
	expect(t, a.am("POST", "/assessments/"+assessment+"/controlSets/Access/controls/"+control+"/evidence", map[string]any{"manualEvidence": []any{map[string]any{"s3ResourcePath": "s3://reports/a"}}}), 400, "ValidationException")
	a.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": amPath(a.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id")})
	if report := a.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}); amPath(report, "assessmentReport", "status") != "FAILED" {
		t.Fatalf("report %v", report)
	}
}

func TestAuditManagerReportRecordsListNewestFirstAndDelete(t *testing.T) {
	h, control, assessment, _ := amSelected(t)
	other := h.assessment("other", str(amPath(h.ok("GET", "/assessmentFrameworks?frameworkType=Custom", nil), "frameworkMetadataList", 0, "id")))
	expect(t, h.importText(other, "Access", control, "x"), 200, "")
	var ids []string
	for i := range 3 {
		h.now = h.now.Add(time.Minute)
		ids = append(ids, str(amPath(h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": fmt.Sprint("r", i)}), "assessmentReport", "id")))
	}
	// The AWS SDK example reads the report it just created as the first item of the list.
	newest := h.ok("GET", "/assessmentReports?maxResults=1", nil)
	if amPath(newest, "assessmentReports", 0, "id") != ids[2] || amPath(newest, "assessmentReports", 0, "creationTime") != amEpoch(h.now) || amPath(newest, "assessmentReports", 0, "description") != nil || newest["nextToken"] == nil {
		t.Fatalf("newest %v", newest)
	}
	second := h.ok("GET", "/assessmentReports?maxResults=1&nextToken="+str(newest["nextToken"]), nil)
	if amPath(second, "assessmentReports", 0, "id") != ids[1] || second["nextToken"] == nil {
		t.Fatalf("second %v", second)
	}
	third := h.ok("GET", "/assessmentReports?maxResults=1&nextToken="+str(second["nextToken"]), nil)
	if amPath(third, "assessmentReports", 0, "id") != ids[0] || third["nextToken"] != nil {
		t.Fatalf("third %v", third)
	}
	if all := h.ok("GET", "/assessmentReports", nil); len(amList(all["assessmentReports"])) != 3 || amPath(all, "assessmentReports", 2, "name") != "r0" {
		t.Fatalf("all %v", all)
	}
	expect(t, h.am("GET", "/assessmentReports?nextToken=AAAA", nil), 400, "ValidationException")
	expect(t, h.am("GET", "/assessments?nextToken="+str(newest["nextToken"]), nil), 400, "ValidationException")
	before := h.state()
	unknown := "00000000-0000-4000-8000-000000000000"
	// A report is deleted through its own assessment only.
	h.refused(before, h.am("DELETE", "/assessments/"+other+"/reports/"+ids[1], nil), 404, "ResourceNotFoundException")
	h.refused(before, h.am("DELETE", "/assessments/"+unknown+"/reports/"+ids[1], nil), 404, "ResourceNotFoundException")
	missing := h.am("DELETE", "/assessments/"+assessment+"/reports/"+unknown, nil)
	h.refused(before, missing, 404, "ResourceNotFoundException")
	if missing.body["resourceType"] != "assessmentReport" {
		t.Fatalf("not found members %s", missing.raw)
	}
	if r := h.am("DELETE", "/assessments/"+assessment+"/reports/"+ids[1], nil); r.status != 200 || strings.TrimSpace(r.raw) != "{}" {
		t.Fatalf("delete %d %s", r.status, r.raw)
	}
	left := h.ok("GET", "/assessmentReports", nil)
	if len(amList(left["assessmentReports"])) != 2 || amPath(left, "assessmentReports", 0, "id") != ids[2] || amPath(left, "assessmentReports", 1, "id") != ids[0] {
		t.Fatalf("left %v", left)
	}
	// Only the record is deleted; the three objects stay in the bucket.
	if n := h.count("SELECT count(*) FROM am_test_objects"); n != 3 {
		t.Fatalf("%d objects", n)
	}
	expect(t, h.am("DELETE", "/assessments/"+assessment+"/reports/"+ids[1], nil), 404, "ResourceNotFoundException")
}

func TestAuditManagerReportRecordCapPerRegion(t *testing.T) {
	h, _, assessment, _ := amSelected(t)
	arn := "arn:aws:auditmanager:us-east-1:000000000000:assessment/" + assessment
	for i := range amReportRows {
		inject(t, h.db, fmt.Sprintf("INSERT INTO aws_auditmanager_reports(id,region,assessment,assessment_id,assessment_name,name,description,author,status,created_ms,bucket,object_key) VALUES('r%d','ap-northeast-1','%s','%s','Q4','r','','a','COMPLETE',1,'','')", i, arn, assessment))
	}
	// Records of another Region do not count.
	h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "fits"})
	inject(t, h.db, "UPDATE aws_auditmanager_reports SET region='us-east-1' WHERE id<>'r0'")
	before := h.state()
	h.refused(before, h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "over"}), 400, "ValidationException")
}

// The destination is authorized before the transaction; a destination that
// changed in between is refused instead of being written without authorization.
func TestAuditManagerReportDestinationChangedDuringGeneration(t *testing.T) {
	h, _, assessment, _ := amSelected(t)
	inject(t, h.db, "INSERT INTO am_test_buckets VALUES('swapped','us-east-1')")
	h.decide = func(action, resource string) string {
		if action == "s3:PutObject" {
			inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.assessmentReportsDestination.destination','s3://swapped') WHERE kind='assessment'`)
		}
		return ""
	}
	r := h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"})
	expect(t, r, 400, "ValidationException")
	if h.count("SELECT count(*) FROM am_test_objects")+h.count("SELECT count(*) FROM aws_auditmanager_reports") != 0 {
		t.Fatal("a report was written to a destination that was not authorized")
	}
	h.decide = nil
	if report := h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}); amPath(report, "assessmentReport", "status") != "COMPLETE" || h.count("SELECT count(*) FROM am_test_objects WHERE bucket='swapped'") != 1 {
		t.Fatalf("retry %v", report)
	}
}

func TestAuditManagerStateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	h := newAuditHarnessOn(t, store.Database())
	inject(t, h.db, "INSERT INTO am_test_buckets VALUES('reports','us-east-1')")
	control := h.control("MFA")
	framework := h.framework("Baseline", map[string][]string{"Access": {control}})
	assessment := h.assessment("Q4", framework)
	expect(t, h.importText(assessment, "Access", control, "kept across restart"), 200, "")
	folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
	report := str(amPath(h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}), "assessmentReport", "id"))
	expect(t, h.am("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "INACTIVE"}), 200, "")
	before := h.state()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h = newAuditHarnessOn(t, store.Database())
	if after := h.state(); after != before {
		t.Fatalf("start-up changed stored state:\n%s\n%s", before, after)
	}
	if got := h.ok("GET", "/assessments/"+assessment, nil); amPath(got, "assessment", "metadata", "status") != "INACTIVE" || amPath(got, "assessment", "framework", "controlSets", 0, "controls", 0, "assessmentReportEvidenceCount") != json.Number("1") {
		t.Fatalf("assessment %v", got)
	}
	if got := h.ok("GET", "/assessmentFrameworks/"+framework, nil); amPath(got, "framework", "controlSets", 0, "controls", 0, "id") != control {
		t.Fatalf("framework %v", got)
	}
	if got := h.ok("GET", amEvidencePath(assessment, "Access", folder)+"/evidence", nil); amPath(got, "evidence", 0, "resourcesIncluded", 0, "value") != "kept across restart" || amPath(got, "evidence", 0, "assessmentReportSelection") != "Yes" {
		t.Fatalf("evidence %v", got)
	}
	if got := h.ok("GET", "/assessmentReports", nil); amPath(got, "assessmentReports", 0, "id") != report {
		t.Fatalf("reports %v", got)
	}
	// The inactive assessment is still read-only after the restart.
	expect(t, h.importText(assessment, "Access", control, "late"), 400, "ValidationException")
}

func TestAuditManagerRegionsAreIsolated(t *testing.T) {
	h, control, framework, assessment, folder := func() (*amHarness, string, string, string, string) {
		h, control, assessment, folder := amSelected(t)
		return h, control, str(amPath(h.ok("GET", "/assessmentFrameworks?frameworkType=Custom", nil), "frameworkMetadataList", 0, "id")), assessment, folder
	}()
	report := str(amPath(h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}), "assessmentReport", "id"))
	before := h.state()
	tokyo := func(method, path string, input any) reply { return h.in("ap-northeast-1", method, path, input) }
	for name, r := range map[string]reply{
		"get framework":      tokyo("GET", "/assessmentFrameworks/"+framework, nil),
		"update framework":   tokyo("PUT", "/assessmentFrameworks/"+framework, map[string]any{"name": "x", "controlSets": amSets(map[string][]string{"Access": {control}})}),
		"delete framework":   tokyo("DELETE", "/assessmentFrameworks/"+framework, nil),
		"create framework":   tokyo("POST", "/assessmentFrameworks", map[string]any{"name": "x", "controlSets": amSets(map[string][]string{"Access": {control}})}),
		"create assessment":  tokyo("POST", "/assessments", amAssessmentInput("x", framework)),
		"get assessment":     tokyo("GET", "/assessments/"+assessment, nil),
		"update":             tokyo("PUT", "/assessments/"+assessment, map[string]any{"scope": map[string]any{}}),
		"status":             tokyo("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "INACTIVE"}),
		"delete assessment":  tokyo("DELETE", "/assessments/"+assessment, nil),
		"delete control":     tokyo("DELETE", "/controls/"+control, nil),
		"import":             tokyo("POST", "/assessments/"+assessment+"/controlSets/Access/controls/"+control+"/evidence", map[string]any{"manualEvidence": []any{map[string]any{"textResponse": "x"}}}),
		"folders":            tokyo("GET", "/assessments/"+assessment+"/evidenceFolders", nil),
		"folders of control": tokyo("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+control, nil),
		"folder":             tokyo("GET", amEvidencePath(assessment, "Access", folder), nil),
		"evidence":           tokyo("GET", amEvidencePath(assessment, "Access", folder)+"/evidence", nil),
		"select":             tokyo("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder}),
		"deselect":           tokyo("PUT", "/assessments/"+assessment+"/disassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder}),
		"create report":      tokyo("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}),
		"delete report":      tokyo("DELETE", "/assessments/"+assessment+"/reports/"+report, nil),
	} {
		if r.status != 404 || r.code() != "ResourceNotFoundException" {
			t.Fatalf("%s from another Region: %d %s", name, r.status, r.raw)
		}
	}
	if after := h.state(); after != before {
		t.Fatal("a request for another Region changed this Region")
	}
	for path, member := range map[string]string{"/assessments": "assessmentMetadata", "/assessmentFrameworks?frameworkType=Custom": "frameworkMetadataList", "/assessmentReports": "assessmentReports"} {
		r := tokyo("GET", path, nil)
		expect(t, r, 200, "")
		if list, ok := r.body[member].([]any); !ok || len(list) != 0 {
			t.Fatalf("%s lists another Region: %s", path, r.raw)
		}
	}
	// The same workflow runs independently in the other Region and publishes to that Region's bucket.
	other := str(amPath(tokyo("POST", "/controls", map[string]any{"name": "MFA", "controlMappingSources": []any{map[string]any{"sourceName": "m", "sourceType": "MANUAL"}}}).body, "control", "id"))
	fw := str(amPath(tokyo("POST", "/assessmentFrameworks", map[string]any{"name": "Tokyo", "controlSets": amSets(map[string][]string{"Access": {other}})}).body, "framework", "id"))
	input := amAssessmentInput("Tokyo", fw)
	input["assessmentReportsDestination"] = map[string]any{"destinationType": "S3", "destination": "s3://tokyo"}
	created := tokyo("POST", "/assessments", input)
	id := str(amPath(created.body, "assessment", "metadata", "id"))
	if created.status != 200 || amPath(created.body, "assessment", "arn") != "arn:aws:auditmanager:ap-northeast-1:000000000000:assessment/"+id {
		t.Fatalf("tokyo assessment %s", created.raw)
	}
	expect(t, tokyo("POST", "/assessments/"+id+"/controlSets/Access/controls/"+other+"/evidence", map[string]any{"manualEvidence": []any{map[string]any{"textResponse": "tokyo"}}}), 200, "")
	tokyoFolder := amPath(tokyo("GET", "/assessments/"+id+"/evidenceFolders", nil).body, "evidenceFolders", 0, "id")
	expect(t, tokyo("PUT", "/assessments/"+id+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": tokyoFolder}), 200, "")
	if r := tokyo("POST", "/assessments/"+id+"/reports", map[string]any{"name": "r"}); amPath(r.body, "assessmentReport", "status") != "COMPLETE" || h.count("SELECT count(*) FROM am_test_objects WHERE bucket='tokyo'") != 1 {
		t.Fatalf("tokyo report %s", r.raw)
	}
	if reports := h.ok("GET", "/assessmentReports", nil); len(amList(reports["assessmentReports"])) != 1 {
		t.Fatalf("reports of us-east-1 %v", reports)
	}
}

// Controls and settings stored by the release before the native workflow are
// read as they are and take part in frameworks, assessments and deletion.
func TestAuditManagerRowsOfThePreviousReleaseStillWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := newStore(store.Database()); err != nil {
		t.Fatal(err)
	}
	old := "0b7c1f6e-3a52-4d0e-9c1b-5f2a8e7d4c90"
	inject(t, store.Database(), `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('auditmanager','us-east-1','control','','`+old+`','fixture-mfa','arn:aws:auditmanager:us-east-1:000000000000:control/`+old+`',
		 '{"actionPlanTitle":"Enable MFA","controlMappingSources":[{"sourceName":"Root MFA","sourceSetUpOption":"Procedural_Controls_Mapping","sourceType":"MANUAL"}],"createdAt":"2026-11-01T10:00:00.25Z","description":"Root user has MFA","lastUpdatedAt":"2026-11-02T10:00:00Z","name":"fixture-mfa","state":"ACTIVE","testingInformation":"Check the root user","type":"Custom"}',
		 '{"k":"v"}',1,3),
		('auditmanager','us-east-1','settings','','default','default','arn:aws:auditmanager:us-east-1:000000000000:settings',
		 '{"defaultProcessOwners":[{"roleArn":"arn:aws:iam::000000000000:role/auditor","roleType":"PROCESS_OWNER"}],"deregistrationPolicy":{"deleteResources":"DEFAULT"},"evidenceFinderEnablement":{"enablementStatus":"DISABLED"},"isAwsOrgEnabled":false,"snsTopic":"arn:aws:sns:us-east-1:000000000000:audit"}',
		 '{}',2,2)`, "UPDATE aws_catalog_sequence SET next=3")
	h := newAuditHarnessOn(t, store.Database())
	inject(t, h.db, "INSERT INTO am_test_buckets VALUES('reports','us-east-1')")
	got := h.ok("GET", "/controls/"+old, nil)
	if amPath(got, "control", "name") != "fixture-mfa" || amPath(got, "control", "tags", "k") != "v" || amPath(got, "control", "createdAt") != json.Number("1793527200.25") {
		t.Fatalf("control %v", got)
	}
	if settings := h.ok("GET", "/settings/ALL", nil); amPath(settings, "settings", "snsTopic") != "arn:aws:sns:us-east-1:000000000000:audit" {
		t.Fatalf("settings %v", settings)
	}
	framework := h.framework("Baseline", map[string][]string{"Access": {old}})
	if view := h.ok("GET", "/assessmentFrameworks/"+framework, nil); amPath(view, "framework", "controlSets", 0, "controls", 0, "actionPlanTitle") != "Enable MFA" {
		t.Fatalf("framework %v", view)
	}
	assessment := h.assessment("Q4", framework)
	expect(t, h.importText(assessment, "Access", old, "evidence for the old control"), 200, "")
	expect(t, h.am("DELETE", "/controls/"+old, nil), 200, "")
	if view := h.ok("GET", "/assessments/"+assessment, nil); len(amList(amPath(view, "assessment", "framework", "controlSets", 0, "controls"))) != 0 {
		t.Fatalf("assessment %v", view)
	}
}

// Every statement of a multi-row write can fail; a failed request leaves every table as it was.
// TestAuditManagerReportStorageFailures sweeps the report operations that the
// sweep above does not reach: the savepoint of a report the store refuses,
// the record deletion and the record listing.
func TestAuditManagerReportStorageFailures(t *testing.T) {
	for name, c := range map[string]struct {
		mode   faultMode
		refuse bool
		call   func(h *amHarness, assessment, report string) reply
	}{
		"CreateAssessmentReport refused by the store": {faultAtomic, true, func(h *amHarness, assessment, _ string) reply {
			return h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "again"})
		}},
		"DeleteAssessmentReport": {faultAtomic, false, func(h *amHarness, assessment, report string) reply {
			return h.am("DELETE", "/assessments/"+assessment+"/reports/"+report, nil)
		}},
		"ListAssessmentReports": {faultReported, false, func(h *amHarness, _, _ string) reply { return h.am("GET", "/assessmentReports", nil) }},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, c.mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				if _, err := newStore(db); err != nil {
					t.Fatal(err)
				}
				h := newAuditHarnessOn(t, db)
				inject(t, db, "INSERT INTO am_test_buckets VALUES('reports','us-east-1')")
				control := h.control("MFA")
				assessment := h.assessment("Q4", h.framework("Baseline", map[string][]string{"Access": {control}}))
				expect(t, h.importText(assessment, "Access", control, "x"), 200, "")
				folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
				h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
				report := str(amPath(h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}), "assessmentReport", "id"))
				h.refuseAfterWrite = c.refuse
				return func(context.Context) error {
					r := c.call(h, assessment, report)
					if r.status != 200 {
						return errors.New(r.raw)
					}
					if c.refuse && amPath(r.body, "assessmentReport", "status") != "FAILED" {
						t.Fatalf("a refused report was not FAILED: %s", r.raw)
					}
					return nil
				}
			})
		})
	}
}

func TestAuditManagerStorageFailuresAreAtomic(t *testing.T) {
	type call struct {
		method, path string
		input        any
	}
	for name, last := range map[string]func(control, framework, assessment, folder string) call{
		"DeleteControl": func(control, _, _, _ string) call { return call{"DELETE", "/controls/" + control, nil} },
		"BatchImportEvidenceToAssessmentControl": func(control, _, assessment, _ string) call {
			return call{"POST", "/assessments/" + assessment + "/controlSets/Access/controls/" + control + "/evidence", map[string]any{"manualEvidence": []any{map[string]any{"textResponse": "a"}, map[string]any{"textResponse": "b"}}}}
		},
		"CreateAssessmentReport": func(_, _, assessment, _ string) call {
			return call{"POST", "/assessments/" + assessment + "/reports", map[string]any{"name": "r"}}
		},
		"UpdateAssessmentStatus": func(_, _, assessment, _ string) call {
			return call{"PUT", "/assessments/" + assessment + "/status", map[string]any{"status": "INACTIVE"}}
		},
		"DeleteAssessment": func(_, _, assessment, _ string) call { return call{"DELETE", "/assessments/" + assessment, nil} },
		"CreateAssessment": func(_, framework, _, _ string) call {
			return call{"POST", "/assessments", amAssessmentInput("second", framework)}
		},
		"BatchDisassociateAssessmentReportEvidence": func(_, _, assessment, folder string) call {
			return call{"PUT", "/assessments/" + assessment + "/disassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				if _, err := newStore(db); err != nil {
					t.Fatal(err)
				}
				h := newAuditHarnessOn(t, db)
				inject(t, db, "INSERT INTO am_test_buckets VALUES('reports','us-east-1')")
				control := h.control("MFA")
				framework := h.framework("Baseline", map[string][]string{"Access": {control}})
				assessment := h.assessment("Q4", framework)
				expect(t, h.importText(assessment, "Access", control, "x"), 200, "")
				folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
				h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
				c := last(control, framework, assessment, folder)
				return func(context.Context) error {
					if r := h.am(c.method, c.path, c.input); r.status != 200 {
						return errors.New(r.raw)
					}
					return nil
				}
			})
		})
	}
}
