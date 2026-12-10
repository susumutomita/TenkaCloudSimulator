package catalog

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// state is every stored Audit Manager row and local object, for tests that
// require a refused request to change nothing.
func (h *amHarness) state() string {
	h.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT arn || document || tags || generation FROM aws_catalog_resources ORDER BY arn",
		"SELECT id || assessment || control_set || control || day FROM aws_auditmanager_folders ORDER BY seq",
		"SELECT id || folder || value || selected FROM aws_auditmanager_evidence ORDER BY seq",
		"SELECT id || status || name || bucket || object_key FROM aws_auditmanager_reports ORDER BY seq",
		"SELECT bucket || key || length(data) FROM am_test_objects ORDER BY bucket, key",
	} {
		rows, err := h.db.Query(query)
		if err != nil {
			h.t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				h.t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		rows.Close()
		out.WriteString("--\n")
	}
	return out.String()
}

// refused requires the status and code and that nothing was stored or changed.
func (h *amHarness) refused(before string, r reply, status int, code string) {
	h.t.Helper()
	expect(h.t, r, status, code)
	if after := h.state(); after != before {
		h.t.Fatalf("a refused request changed state:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestAuditManagerFrameworkLifecycleAndWireShapes(t *testing.T) {
	h := newAuditHarness(t)
	mfa, backup := h.control("MFA"), h.control("Backups")
	created := h.am("POST", "/assessmentFrameworks", map[string]any{"name": "Baseline", "description": "house rules", "complianceType": "SOC2",
		"controlSets": amSets(map[string][]string{"Access": {mfa}, "Backup": {mfa, backup}}), "tags": map[string]any{"team": "a"}})
	expect(t, created, 200, "")
	framework := amMap(created.body["framework"])
	id := str(framework["id"])
	if framework["arn"] != "arn:aws:auditmanager:us-east-1:000000000000:assessmentFramework/"+id || framework["type"] != "Custom" || framework["complianceType"] != "SOC2" ||
		framework["createdAt"] != amEpoch(h.now) || framework["lastUpdatedAt"] != amEpoch(h.now) || amPath(created.body, "framework", "tags", "team") != "a" {
		t.Fatalf("framework %s", created.raw)
	}
	if _, reported := framework["createdBy"]; reported {
		t.Fatalf("createdBy is not known to the simulator: %s", created.raw)
	}
	// A control set lists its controls with the members of GetControl.
	if amPath(created.body, "framework", "controlSets", 1, "name") != "Backup" || amPath(created.body, "framework", "controlSets", 1, "controls", 1, "id") != backup ||
		amPath(created.body, "framework", "controlSets", 1, "controls", 1, "name") != "Backups" || amPath(created.body, "framework", "controlSets", 1, "controls", 1, "type") != "Custom" ||
		amPath(created.body, "framework", "controlSets", 1, "controls", 1, "arn") != "arn:aws:auditmanager:us-east-1:000000000000:control/"+backup {
		t.Fatalf("control sets %s", created.raw)
	}
	access, backupSet := str(amPath(created.body, "framework", "controlSets", 0, "id")), str(amPath(created.body, "framework", "controlSets", 1, "id"))
	if len(access) != 36 || access == backupSet {
		t.Fatalf("control set ids %q %q", access, backupSet)
	}
	got := h.ok("GET", "/assessmentFrameworks/"+id, nil)
	if amPath(got, "framework", "description") != "house rules" || amPath(got, "framework", "controlSets", 0, "id") != access {
		t.Fatalf("get %v", got)
	}
	listed := h.ok("GET", "/assessmentFrameworks?frameworkType=Custom", nil)
	if len(amList(listed["frameworkMetadataList"])) != 1 || amPath(listed, "frameworkMetadataList", 0, "controlsCount") != json.Number("3") ||
		amPath(listed, "frameworkMetadataList", 0, "controlSetsCount") != json.Number("2") || amPath(listed, "frameworkMetadataList", 0, "type") != "Custom" ||
		amPath(listed, "frameworkMetadataList", 0, "createdAt") != amEpoch(h.now) {
		t.Fatalf("list %v", listed)
	}
	if standard := h.ok("GET", "/assessmentFrameworks?frameworkType=Standard", nil); len(amList(standard["frameworkMetadataList"])) != 0 {
		t.Fatalf("no standard framework is served: %v", standard)
	}
	expect(t, h.am("GET", "/assessmentFrameworks", nil), 400, "ValidationException")

	h.now = h.now.Add(90 * 1e9)
	// A set that names its id keeps it, a set without one is new, an omitted set is removed, omitted members stay.
	updated := h.ok("PUT", "/assessmentFrameworks/"+id, map[string]any{"name": "Baseline v2", "controlSets": []any{
		map[string]any{"id": backupSet, "name": "Backup and restore", "controls": []any{map[string]any{"id": backup}}},
		map[string]any{"name": "Change", "controls": []any{map[string]any{"id": mfa}}}}})
	if amPath(updated, "framework", "name") != "Baseline v2" || amPath(updated, "framework", "description") != "house rules" || amPath(updated, "framework", "controlSets", 0, "id") != backupSet ||
		amPath(updated, "framework", "controlSets", 0, "name") != "Backup and restore" || len(amList(amPath(updated, "framework", "controlSets", 0, "controls"))) != 1 ||
		amPath(updated, "framework", "controlSets", 1, "id") == access || len(amList(amPath(updated, "framework", "controlSets"))) != 2 ||
		amPath(updated, "framework", "lastUpdatedAt") != amEpoch(h.now) || amPath(updated, "framework", "createdAt") == amEpoch(h.now) || amPath(updated, "framework", "tags", "team") != "a" {
		t.Fatalf("update %v", updated)
	}
	expect(t, h.am("DELETE", "/assessmentFrameworks/"+id, nil), 200, "")
	missing := h.am("GET", "/assessmentFrameworks/"+id, nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	if missing.body["resourceId"] != id || missing.body["resourceType"] != "assessmentFramework" {
		t.Fatalf("not found members %s", missing.raw)
	}
	expect(t, h.am("DELETE", "/assessmentFrameworks/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, h.am("PUT", "/assessmentFrameworks/"+id, map[string]any{"name": "x", "controlSets": amSets(map[string][]string{"Access": {mfa}})}), 404, "ResourceNotFoundException")
}

func TestAuditManagerFrameworkRefusalsStoreNothing(t *testing.T) {
	h := newAuditHarness(t)
	mfa := h.control("MFA")
	id := h.framework("Baseline", map[string][]string{"Access": {mfa}})
	set := str(amPath(h.ok("GET", "/assessmentFrameworks/"+id, nil), "framework", "controlSets", 0, "id"))
	before := h.state()
	unknown := "00000000-0000-4000-8000-000000000000"
	one := func(name string, controls ...string) map[string]any {
		list := []any{}
		for _, control := range controls {
			list = append(list, map[string]any{"id": control})
		}
		return map[string]any{"name": name, "controls": list}
	}
	for name, sets := range map[string][]any{
		"repeated control set name": {one("Access", mfa), one("Access", mfa)},
		"repeated control in a set": {one("Access", mfa, mfa)},
	} {
		h.refused(before, h.am("POST", "/assessmentFrameworks", map[string]any{"name": name, "controlSets": sets}), 400, "ValidationException")
		h.refused(before, h.am("PUT", "/assessmentFrameworks/"+id, map[string]any{"name": name, "controlSets": sets}), 400, "ValidationException")
	}
	notFound := h.am("POST", "/assessmentFrameworks", map[string]any{"name": "x", "controlSets": []any{one("Access", mfa, unknown)}})
	h.refused(before, notFound, 404, "ResourceNotFoundException")
	if notFound.body["resourceId"] != unknown || notFound.body["resourceType"] != "control" {
		t.Fatalf("not found members %s", notFound.raw)
	}
	h.refused(before, h.am("PUT", "/assessmentFrameworks/"+id, map[string]any{"name": "x", "controlSets": []any{one("Access", unknown)}}), 404, "ResourceNotFoundException")
	// A control set id must be one of this framework's, once.
	with := func(setID string) map[string]any {
		return map[string]any{"id": setID, "name": "n" + setID[:4], "controls": []any{map[string]any{"id": mfa}}}
	}
	h.refused(before, h.am("PUT", "/assessmentFrameworks/"+id, map[string]any{"name": "x", "controlSets": []any{with(unknown)}}), 400, "ValidationException")
	twice := with(set)
	twice["name"] = "other"
	h.refused(before, h.am("PUT", "/assessmentFrameworks/"+id, map[string]any{"name": "x", "controlSets": []any{with(set), twice}}), 400, "ValidationException")
	// Model constraints: a name is required, a control set needs a name, a control id is a UUID.
	h.refused(before, h.am("POST", "/assessmentFrameworks", map[string]any{"controlSets": []any{one("Access", mfa)}}), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessmentFrameworks", map[string]any{"name": "x", "controlSets": []any{}}), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessmentFrameworks", map[string]any{"name": "x", "controlSets": []any{one("Access", "not-a-uuid")}}), 400, "ValidationException")
	h.refused(before, h.am("POST", "/assessmentFrameworks", map[string]any{"name": "x", "controlSets": []any{one("Access", mfa)}, "logo": "a.png"}), 400, "ValidationException")
}

func TestAuditManagerCustomFrameworkQuotaIsTheDocumentedHundred(t *testing.T) {
	h := newAuditHarness(t)
	mfa := h.control("MFA")
	for i := range amFrameworkQuota {
		h.framework(fmt.Sprint("f", i), map[string][]string{"Access": {mfa}})
	}
	before := h.state()
	h.refused(before, h.am("POST", "/assessmentFrameworks", map[string]any{"name": "one more", "controlSets": amSets(map[string][]string{"Access": {mfa}})}), 402, "ServiceQuotaExceededException")
	// The quota is per Region.
	tokyo := str(amPath(h.in("ap-northeast-1", "POST", "/controls", map[string]any{"name": "MFA", "controlMappingSources": []any{map[string]any{"sourceName": "m", "sourceType": "MANUAL"}}}).body, "control", "id"))
	expect(t, h.in("ap-northeast-1", "POST", "/assessmentFrameworks", map[string]any{"name": "tokyo", "controlSets": amSets(map[string][]string{"Access": {tokyo}})}), 200, "")
}

func TestAuditManagerCustomControlQuotaIsTheDocumentedFiveHundred(t *testing.T) {
	h := newAuditHarness(t)
	for i := range 500 {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			VALUES('auditmanager','us-east-1','control','','c%d','c%d','arn:aws:auditmanager:us-east-1:000000000000:control/c%d','{"name":"c"}','{}',%d,1)`, i, i, i, 1000+i))
	}
	expect(t, h.am("POST", "/controls", map[string]any{"name": "one more", "controlMappingSources": []any{map[string]any{"sourceName": "m", "sourceType": "MANUAL"}}}), 402, "ServiceQuotaExceededException")
	inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE id='c0'")
	h.control("fits again")
}

func TestAuditManagerDeleteControlRemovesItFromFrameworksAndAssessments(t *testing.T) {
	h := newAuditHarness(t)
	mfa, backup := h.control("MFA"), h.control("Backups")
	framework := h.framework("Baseline", map[string][]string{"Access": {mfa, backup}, "Backup": {mfa}})
	untouched := h.framework("Other", map[string][]string{"Access": {backup}})
	assessment := h.assessment("Q4", framework)
	expect(t, h.importText(assessment, "Access", mfa, "kept evidence"), 200, "")
	other := h.ok("GET", "/assessmentFrameworks/"+untouched, nil)
	h.now = h.now.Add(60 * 1e9)
	expect(t, h.am("DELETE", "/controls/"+mfa, nil), 200, "")
	expect(t, h.am("GET", "/controls/"+mfa, nil), 404, "ResourceNotFoundException")
	got := h.ok("GET", "/assessmentFrameworks/"+framework, nil)
	if len(amList(amPath(got, "framework", "controlSets", 0, "controls"))) != 1 || amPath(got, "framework", "controlSets", 0, "controls", 0, "id") != backup ||
		len(amList(amPath(got, "framework", "controlSets", 1, "controls"))) != 0 || amPath(got, "framework", "lastUpdatedAt") != amEpoch(h.now) {
		t.Fatalf("framework %v", got)
	}
	// A framework that did not use the control is not rewritten.
	if again := h.ok("GET", "/assessmentFrameworks/"+untouched, nil); fmt.Sprint(again) != fmt.Sprint(other) {
		t.Fatalf("unrelated framework changed: %v", again)
	}
	view := h.ok("GET", "/assessments/"+assessment, nil)
	if len(amList(amPath(view, "assessment", "framework", "controlSets", 0, "controls"))) != 1 || amPath(view, "assessment", "framework", "controlSets", 0, "controls", 0, "id") != backup ||
		len(amList(amPath(view, "assessment", "framework", "controlSets", 1, "controls"))) != 0 || amPath(view, "assessment", "metadata", "lastUpdated") != amEpoch(h.now) {
		t.Fatalf("assessment %v", view)
	}
	// Evidence already uploaded stays in its folder; the control accepts no more.
	folders := h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil)
	if len(amList(folders["evidenceFolders"])) != 1 || amPath(folders, "evidenceFolders", 0, "controlName") != "MFA" {
		t.Fatalf("folders %v", folders)
	}
	expect(t, h.importText(assessment, "Access", mfa, "late"), 404, "ResourceNotFoundException")
	expect(t, h.am("GET", "/assessments/"+assessment+"/evidenceFolders-by-assessment-control/Access/"+mfa, nil), 404, "ResourceNotFoundException")
	expect(t, h.am("DELETE", "/controls/"+mfa, nil), 404, "ResourceNotFoundException")
	// A control of another Region with the same use is not touched.
	if h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind='control'") != 1 {
		t.Fatal("exactly the named control is deleted")
	}
}

func TestAuditManagerTagKeysFollowTheOfficialPattern(t *testing.T) {
	h := newAuditHarness(t)
	mfa := h.control("MFA")
	framework := h.framework("Baseline", map[string][]string{"Access": {mfa}})
	assessment := h.assessment("Q4", framework)
	arn := "arn:aws:auditmanager:us-east-1:000000000000:assessment/" + assessment
	before := h.state()
	for _, key := range []string{"aws:reserved", "has space", "k@x", "日本"} {
		tags := map[string]any{key: "v"}
		h.refused(before, h.am("POST", "/controls", map[string]any{"name": "c", "controlMappingSources": []any{map[string]any{"sourceName": "m", "sourceType": "MANUAL"}}, "tags": tags}), 400, "ValidationException")
		h.refused(before, h.am("POST", "/assessmentFrameworks", map[string]any{"name": "f", "controlSets": amSets(map[string][]string{"Access": {mfa}}), "tags": tags}), 400, "ValidationException")
		input := amAssessmentInput("a", framework)
		input["tags"] = tags
		h.refused(before, h.am("POST", "/assessments", input), 400, "ValidationException")
		h.refused(before, h.am("POST", "/tags/"+strings.ReplaceAll(arn, "/", "%2F"), map[string]any{"tags": tags}), 400, "ValidationException")
	}
	// Every character of the official class is accepted, on every taggable resource.
	good := map[string]any{"Az09+-=._:/,;<": "v"}
	for _, resource := range []string{arn, "arn:aws:auditmanager:us-east-1:000000000000:assessmentFramework/" + framework, "arn:aws:auditmanager:us-east-1:000000000000:control/" + mfa} {
		path := "/tags/" + strings.ReplaceAll(resource, "/", "%2F")
		expect(t, h.am("POST", path, map[string]any{"tags": good}), 200, "")
		if listed := h.ok("GET", path, nil); amPath(listed, "tags", "Az09+-=._:/,;<") != "v" {
			t.Fatalf("tags of %s: %v", resource, listed)
		}
	}
	if got := h.ok("GET", "/assessments/"+assessment, nil); amPath(got, "assessment", "tags", "Az09+-=._:/,;<") != "v" {
		t.Fatalf("assessment tags %v", got)
	}
	expect(t, h.am("DELETE", "/tags/"+strings.ReplaceAll(arn, "/", "%2F")+"?tagKeys=Az09%2B-%3D._%3A%2F%2C%3B%3C", nil), 200, "")
	if got := h.ok("GET", "/assessments/"+assessment, nil); len(amMap(amPath(got, "assessment", "tags"))) != 0 {
		t.Fatalf("assessment tags %v", got)
	}
}

// The pinned model names 62 operations; every one the simulator does not bind
// answers HTTP 501, and a name the model does not have is not an operation.
func TestAuditManagerUnboundOperationsAnswer501(t *testing.T) {
	h := newAuditHarness(t)
	id := "00000000-0000-4000-8000-000000000000"
	unbound := map[string][2]string{
		"UpdateAssessmentControl": {"PUT", "/assessments/" + id + "/controlSets/Access/controls/" + id}, "UpdateAssessmentControlSetStatus": {"PUT", "/assessments/" + id + "/controlSets/Access/status"},
		"GetAssessmentReportUrl": {"GET", "/assessments/" + id + "/reports/" + id + "/url"}, "ValidateAssessmentReportIntegrity": {"POST", "/assessmentReports/integrity"},
		"GetEvidenceFileUploadUrl": {"GET", "/evidenceFileUploadUrl?fileName=a.txt"}, "GetChangeLogs": {"GET", "/assessments/" + id + "/changelogs"},
		"BatchCreateDelegationByAssessment": {"POST", "/assessments/" + id + "/delegations"}, "BatchDeleteDelegationByAssessment": {"PUT", "/assessments/" + id + "/delegations"},
		"GetDelegations": {"GET", "/delegations"}, "GetAccountStatus": {"GET", "/account/status"}, "RegisterAccount": {"POST", "/account/registerAccount"},
		"DeregisterAccount": {"POST", "/account/deregisterAccount"}, "RegisterOrganizationAdminAccount": {"POST", "/account/registerOrganizationAdminAccount"},
		"DeregisterOrganizationAdminAccount": {"POST", "/account/deregisterOrganizationAdminAccount"}, "GetOrganizationAdminAccount": {"GET", "/account/organizationAdminAccount"},
		"GetServicesInScope": {"GET", "/services"}, "ListKeywordsForDataSource": {"GET", "/dataSourceKeywords?source=AWS_Config"}, "ListNotifications": {"GET", "/notifications"},
		"GetInsights": {"GET", "/insights"}, "GetInsightsByAssessment": {"GET", "/insights/assessments/" + id}, "ListControlDomainInsights": {"GET", "/insights/control-domains"},
		"ListControlDomainInsightsByAssessment": {"GET", "/insights/control-domains-by-assessment?assessmentId=" + id}, "ListControlInsightsByControlDomain": {"GET", "/insights/controls?controlDomainId=" + id},
		"ListAssessmentControlInsightsByControlDomain": {"GET", "/insights/controls-by-assessment?controlDomainId=" + id + "&assessmentId=" + id},
		"StartAssessmentFrameworkShare":                {"POST", "/assessmentFrameworks/" + id + "/shareRequests"}, "ListAssessmentFrameworkShareRequests": {"GET", "/assessmentFrameworkShareRequests?requestType=SENT"},
		"UpdateAssessmentFrameworkShare": {"PUT", "/assessmentFrameworkShareRequests/" + id}, "DeleteAssessmentFrameworkShare": {"DELETE", "/assessmentFrameworkShareRequests/" + id + "?requestType=SENT"},
	}
	b := h.binding("auditmanager")
	var names []string
	for name := range b.model.Routes {
		if _, bound := b.ops[name]; !bound {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(b.model.Routes) != 62 || len(names) != len(unbound) {
		t.Fatalf("%d operations, %d unbound, %d listed: %v", len(b.model.Routes), len(names), len(unbound), names)
	}
	before := h.state()
	for _, name := range names {
		call, ok := unbound[name]
		if !ok {
			t.Fatalf("%s is unbound but not listed", name)
		}
		h.refused(before, h.am(call[0], call[1], nil), 501, "UnknownOperationException")
	}
	if len(h.policy.calls) != 0 {
		t.Fatalf("an unbound operation was authorized: %v", h.policy.calls)
	}
}
