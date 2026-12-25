package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// Evidence follows the event history: what is recorded under a mapping, an
// active assessment and this Region, once each, whenever it is read.
func TestAuditManagerCollectsCloudTrailEventsAsEvidence(t *testing.T) {
	h := &amHarness{harness: newTrailHarness(t, auditManager, cloudTrail)}
	var document []byte
	h.engine.cfg.AuditManagerS3.Write = func(_ context.Context, _ *sql.Tx, _, _, _ string, data []byte) error {
		document = data
		return nil
	}
	call := func(region, op, name string, status int) {
		t.Helper()
		if r := trailCall(h.harness, region, "TCSIMALICE", op, map[string]any{"Name": name}); r.status != status {
			t.Fatalf("%s %d %s", op, r.status, r.raw)
		}
	}
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		expect(t, trailCall(h.harness, region, "TCSIMALICE", "CreateTrail", map[string]any{"Name": "audit", "S3BucketName": "logs"}), 200, "")
	}
	mapped := func(keywords ...string) map[string]any {
		sources := []any{map[string]any{"sourceName": "config", "sourceSetUpOption": "System_Controls_Mapping", "sourceType": "AWS_Config",
			"sourceKeyword": map[string]any{"keywordInputType": "SELECT_FROM_LIST", "keywordValue": "cloudtrail_StopLogging"}}}
		for _, keyword := range keywords {
			sources = append(sources, map[string]any{"sourceName": keyword, "sourceSetUpOption": "System_Controls_Mapping", "sourceType": "AWS_Cloudtrail",
				"sourceKeyword": map[string]any{"keywordInputType": "SELECT_FROM_LIST", "keywordValue": keyword}})
		}
		return map[string]any{"name": "logging", "controlMappingSources": sources}
	}
	control := str(amPath(h.ok("POST", "/controls", mapped("cloudtrail_StartLogging", "cloudtrail_GetTrail")), "control", "id"))
	framework := h.framework("Baseline", map[string][]string{"Access": {control}})
	call("us-east-1", "StartLogging", "audit", 200) // before the assessment
	assessment := h.assessment("Q4", framework)
	outside := amAssessmentInput("outside", framework)
	outside["scope"] = map[string]any{"awsAccounts": []any{map[string]any{"id": "111111111111"}}}
	other := str(amPath(h.ok("POST", "/assessments", outside), "assessment", "metadata", "id"))
	counts := func(want string) map[string]any {
		t.Helper()
		folder := amMap(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0))
		set := amPath(h.ok("GET", "/assessments/"+assessment, nil), "assessment", "framework", "controlSets", 0)
		if got := fmt.Sprintf("%v %v %v %v %v", folder["totalEvidence"], folder["evidenceByTypeUserActivityCount"], folder["evidenceByTypeManualCount"], amMap(set)["systemEvidenceCount"], amMap(set)["manualEvidenceCount"]); got != want {
			t.Fatalf("counts %s, want %s", got, want)
		}
		return folder
	}
	if folders := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil); len(amList(folders["evidenceFolders"])) != 0 {
		t.Fatalf("evidence without an event: %v", folders)
	}
	h.now = h.now.Add(time.Minute)
	call("us-east-1", "StartLogging", "audit", 200)
	call("us-east-1", "StartLogging", "missing", 400)
	call("us-east-1", "GetTrail", "audit", 200)
	call("us-east-1", "StopLogging", "audit", 200)
	call("ap-northeast-1", "StartLogging", "audit", 200)
	started := lookup(h.harness, map[string]any{"LookupAttributes": []any{map[string]any{"AttributeKey": "EventName", "AttributeValue": "StartLogging"}}})[1]
	supplied := syntheticEvent(h.harness, 0) // supplied events are no evidence
	supplied.EventSource, supplied.EventName = "cloudtrail.amazonaws.com", "StartLogging"
	if _, err := supply(h.harness, "us-east-1", supplied); err != nil {
		t.Fatal(err)
	}
	at := h.now
	h.now = h.now.Add(25 * time.Hour) // read a day later: the evidence keeps the time of its event
	folder := counts("2 2 0 2 0")
	if _, named := folder["author"]; named || folder["name"] != "2026-11-06" || folder["date"] != json.Number(fmt.Sprint(at.Unix())) {
		t.Fatalf("folder %v", folder)
	}
	path := amEvidencePath(assessment, "Access", str(folder["id"])) + "/evidence"
	listed := amList(h.ok("GET", path, nil)["evidence"])
	first, failed := amMap(listed[0]), amMap(listed[1])
	if first["dataSource"] != "AWS CloudTrail" || first["evidenceByType"] != "User activity" || first["eventSource"] != "cloudtrail.amazonaws.com" || first["eventName"] != "StartLogging" ||
		first["time"] != json.Number(fmt.Sprint(at.Unix())) || amPath(first, "attributes", "eventID") != started["EventId"] || amPath(first, "attributes", "userName") != "simulator-admin" ||
		amPath(first, "resourcesIncluded", 0, "value") != started["CloudTrailEvent"] || amPath(failed, "attributes", "errorCode") != "TrailNotFoundException" {
		t.Fatalf("evidence %v\nevent %v", listed, started)
	}
	if one := h.ok("GET", path+"/"+str(first["id"]), nil); fmt.Sprint(one["evidence"]) != fmt.Sprint(first) {
		t.Fatalf("GetEvidence %v", one)
	}
	h.policy.deny["auditmanager:GetEvidence"] = true
	expect(t, h.am("GET", path+"/"+str(first["id"]), nil), 403, "AccessDeniedException")
	h.ok("PUT", "/assessments/"+assessment+"/batchAssociateToAssessmentReport", map[string]any{"evidenceFolderId": folder["id"], "evidenceIds": []any{first["id"]}})
	h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "first"})
	var report map[string]any
	if err := json.Unmarshal(document, &report); err != nil || amPath(report, "controlSets", 0, "controls", 0, "evidenceFolders", 0, "evidence", 0, "cloudTrailEvent", "eventID") != started["EventId"] {
		t.Fatalf("report %v %s", err, document)
	}

	// An event meets the mapping and the status it was recorded under.
	h.now = at
	call("us-east-1", "StartLogging", "audit", 200)
	h.ok("PUT", "/controls/"+control, mapped("cloudtrail_StopLogging"))
	call("us-east-1", "StartLogging", "audit", 200)
	call("us-east-1", "StopLogging", "audit", 200)
	h.ok("PUT", "/assessments/"+assessment+"/status", map[string]any{"status": "INACTIVE"})
	call("us-east-1", "StopLogging", "audit", 200)
	counts("4 4 0 4 0")
	if h.count("SELECT count(*) FROM aws_auditmanager_folders WHERE assessment<>?", "arn:aws:auditmanager:us-east-1:000000000000:assessment/"+assessment) != 0 {
		t.Fatalf("assessment %s without the account in scope collected evidence", other)
	}

	// A database of an earlier version opens with its evidence as manual and collects from then on.
	inject(t, h.db, "DROP INDEX aws_auditmanager_evidence_event; ALTER TABLE aws_auditmanager_evidence DROP COLUMN event; DROP TABLE aws_auditmanager_collection")
	call("us-east-1", "StopLogging", "audit", 200)
	engine, err := New(h.db, h.engine.cfg, []*Service{auditManager, cloudTrail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	counts("4 0 4 0 4")
	assessment = h.assessment("Q1", framework)
	call("us-east-1", "StopLogging", "audit", 200)
	counts("1 1 0 1 0")
}
