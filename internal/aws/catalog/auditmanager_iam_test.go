package catalog

import (
	"slices"
	"strings"
	"testing"
)

type amCall struct {
	action, method, path string
	input                any
	// resources are the IAM resources authorized, in order, with this action.
	resources []string
}

// amCalls is one request per native operation against existing resources,
// with the resources the service authorization reference lists for it.
func amCalls(h *amHarness) []amCall {
	control := h.control("MFA")
	framework := h.framework("Baseline", map[string][]string{"Access": {control}})
	set := str(amPath(h.ok("GET", "/assessmentFrameworks/"+framework, nil), "framework", "controlSets", 0, "id"))
	assessment := h.assessment("Q4", framework)
	expect(h.t, h.importText(assessment, "Access", control, "x"), 200, "")
	folder := str(amPath(h.ok("GET", "/assessments/"+assessment+"/evidenceFolders", nil), "evidenceFolders", 0, "id"))
	evidence := str(amPath(h.ok("GET", amEvidencePath(assessment, "Access", folder)+"/evidence", nil), "evidence", 0, "id"))
	h.ok("PUT", "/assessments/"+assessment+"/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder})
	report := str(amPath(h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}), "assessmentReport", "id"))
	spare := h.control("spare")
	prefix := "arn:aws:auditmanager:us-east-1:000000000000:"
	a, f, c, cs := prefix+"assessment/"+assessment, prefix+"assessmentFramework/"+framework, prefix+"control/"+control, prefix+"assessment/"+assessment+"/controlSet/Access"
	sets := []any{map[string]any{"id": set, "name": "Access", "controls": []any{map[string]any{"id": control}}}}
	return []amCall{
		{"GetAssessmentFramework", "GET", "/assessmentFrameworks/" + framework, nil, []string{f}},
		{"ListAssessmentFrameworks", "GET", "/assessmentFrameworks?frameworkType=Custom", nil, []string{"*"}},
		{"UpdateAssessmentFramework", "PUT", "/assessmentFrameworks/" + framework, map[string]any{"name": "Baseline", "controlSets": sets}, []string{f, c}},
		{"CreateAssessmentFramework", "POST", "/assessmentFrameworks", map[string]any{"name": "new", "controlSets": amSets(map[string][]string{"Access": {control}})}, []string{prefix + "assessmentFramework/", c}},
		{"CreateAssessment", "POST", "/assessments", amAssessmentInput("new", framework), []string{"*"}},
		{"GetAssessment", "GET", "/assessments/" + assessment, nil, []string{a}},
		{"ListAssessments", "GET", "/assessments", nil, []string{"*"}},
		{"UpdateAssessment", "PUT", "/assessments/" + assessment, map[string]any{"scope": map[string]any{}}, []string{a}},
		{"BatchImportEvidenceToAssessmentControl", "POST", "/assessments/" + assessment + "/controlSets/Access/controls/" + control + "/evidence", map[string]any{"manualEvidence": []any{map[string]any{"textResponse": "y"}}}, []string{cs}},
		{"GetEvidenceFoldersByAssessment", "GET", "/assessments/" + assessment + "/evidenceFolders", nil, []string{a}},
		{"GetEvidenceFoldersByAssessmentControl", "GET", "/assessments/" + assessment + "/evidenceFolders-by-assessment-control/Access/" + control, nil, []string{cs}},
		{"GetEvidenceFolder", "GET", amEvidencePath(assessment, "Access", folder), nil, []string{cs}},
		{"GetEvidenceByEvidenceFolder", "GET", amEvidencePath(assessment, "Access", folder) + "/evidence", nil, []string{cs}},
		{"GetEvidence", "GET", amEvidencePath(assessment, "Access", folder) + "/evidence/" + evidence, nil, []string{cs}},
		{"AssociateAssessmentReportEvidenceFolder", "PUT", "/assessments/" + assessment + "/associateToAssessmentReport", map[string]any{"evidenceFolderId": folder}, []string{a}},
		{"BatchAssociateAssessmentReportEvidence", "PUT", "/assessments/" + assessment + "/batchAssociateToAssessmentReport", map[string]any{"evidenceFolderId": folder, "evidenceIds": []any{evidence}}, []string{a}},
		{"BatchDisassociateAssessmentReportEvidence", "PUT", "/assessments/" + assessment + "/batchDisassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder, "evidenceIds": []any{}}, []string{a}},
		{"CreateAssessmentReport", "POST", "/assessments/" + assessment + "/reports", map[string]any{"name": "again"}, []string{a}},
		{"ListAssessmentReports", "GET", "/assessmentReports", nil, []string{"*"}},
		{"DeleteAssessmentReport", "DELETE", "/assessments/" + assessment + "/reports/" + report, nil, []string{a}},
		{"DisassociateAssessmentReportEvidenceFolder", "PUT", "/assessments/" + assessment + "/disassociateFromAssessmentReport", map[string]any{"evidenceFolderId": folder}, []string{a}},
		{"DeleteControl", "DELETE", "/controls/" + spare, nil, []string{prefix + "control/" + spare}},
		{"UpdateAssessmentStatus", "PUT", "/assessments/" + assessment + "/status", map[string]any{"status": "INACTIVE"}, []string{a}},
		{"DeleteAssessment", "DELETE", "/assessments/" + assessment, nil, []string{a}},
		{"DeleteAssessmentFramework", "DELETE", "/assessmentFrameworks/" + framework, nil, []string{f}},
	}
}

// Each operation is authorized as its own action on exactly the resources the
// service authorization reference lists, and on nothing else.
func TestAuditManagerAuthorizesTheReferenceActionsAndResources(t *testing.T) {
	h := newAuditHarness(t)
	calls := amCalls(h)
	native := 0
	for _, op := range h.binding("auditmanager").spec.Ops {
		if op.Kind == Native {
			native++
		}
	}
	if native != len(calls) {
		t.Fatalf("%d native operations, %d covered", native, len(calls))
	}
	for _, c := range calls {
		h.policy.calls = nil
		expect(t, h.am(c.method, c.path, c.input), 200, "")
		var got []string
		for _, call := range h.policy.calls {
			parts := strings.SplitN(call, " ", 3)
			if parts[0] != "simulator-admin" {
				t.Fatalf("%s authorized %q", c.action, call)
			}
			if c.action == "CreateAssessmentReport" && parts[1] == "s3:PutObject" && strings.HasPrefix(parts[2], "arn:aws:s3:::reports/audits/auditmanager/") {
				continue
			}
			if parts[1] != "auditmanager:"+c.action {
				t.Fatalf("%s authorized %q", c.action, call)
			}
			resource := parts[2]
			if c.action == "CreateAssessmentFramework" && strings.HasPrefix(resource, "arn:aws:auditmanager:us-east-1:000000000000:assessmentFramework/") {
				resource = resource[:len(resource)-36]
			}
			got = append(got, resource)
		}
		if !slices.Equal(got, c.resources) {
			t.Fatalf("%s authorized on %v, want %v", c.action, got, c.resources)
		}
	}
}

// A denied caller changes nothing and learns nothing: an explicit deny, an
// implicit deny, and a request for a resource that does not exist all answer
// AccessDeniedException with HTTP 403.
func TestAuditManagerDeniedCallersChangeAndLearnNothing(t *testing.T) {
	for _, decision := range []string{"explicit-deny", "implicit-deny"} {
		t.Run(decision, func(t *testing.T) {
			h := newAuditHarness(t)
			calls := amCalls(h)
			for _, c := range calls {
				for i := range c.resources {
					// Deny the i-th resource only: every listed resource is checked.
					seen := 0
					h.decide = func(action, resource string) string {
						if action != "auditmanager:"+c.action {
							return ""
						}
						seen++
						if seen == i+1 {
							return decision
						}
						return ""
					}
					before := h.state()
					r := h.am(c.method, c.path, c.input)
					h.refused(before, r, 403, "AccessDeniedException")
					if r.header.Get("X-Simulator-IAM-Decision") != decision {
						t.Fatalf("%s decision %q", c.action, r.header.Get("X-Simulator-IAM-Decision"))
					}
				}
			}
			h.decide = func(string, string) string { return decision }
			unknown := "00000000-0000-4000-8000-000000000000"
			for _, path := range []string{"/assessmentFrameworks/" + unknown, "/assessments/" + unknown, "/assessments/" + unknown + "/evidenceFolders", amEvidencePath(unknown, "Access", unknown),
				amEvidencePath(unknown, "Access", unknown) + "/evidence", amEvidencePath(unknown, "Access", unknown) + "/evidence/" + unknown, "/assessments/" + unknown + "/evidenceFolders-by-assessment-control/Access/" + unknown} {
				expect(t, h.am("GET", path, nil), 403, "AccessDeniedException")
			}
			for _, path := range []string{"/assessmentFrameworks/" + unknown, "/assessments/" + unknown, "/controls/" + unknown, "/assessments/" + unknown + "/reports/" + unknown} {
				expect(t, h.am("DELETE", path, nil), 403, "AccessDeniedException")
			}
			expect(t, h.am("POST", "/assessments/"+unknown+"/reports", map[string]any{"name": "r"}), 403, "AccessDeniedException")
			expect(t, h.am("POST", "/assessments/"+unknown+"/controlSets/Access/controls/"+unknown+"/evidence", map[string]any{"manualEvidence": []any{map[string]any{"textResponse": "x"}}}), 403, "AccessDeniedException")
		})
	}
}

// The generic control and settings operations use "*", the resource the
// service authorization reference gives an operation without resource types;
// the others use the control's ARN.
func TestAuditManagerControlAndSettingsResources(t *testing.T) {
	h := newAuditHarness(t)
	id := h.control("MFA")
	arn := "arn:aws:auditmanager:us-east-1:000000000000:control/" + id
	source := []any{map[string]any{"sourceName": "m", "sourceType": "MANUAL"}}
	for _, c := range []amCall{
		{"CreateControl", "POST", "/controls", map[string]any{"name": "c", "controlMappingSources": source}, []string{"*"}},
		{"ListControls", "GET", "/controls?controlType=Custom", nil, []string{"*"}},
		{"GetSettings", "GET", "/settings/ALL", nil, []string{"*"}},
		{"UpdateSettings", "PUT", "/settings", map[string]any{"snsTopic": "arn:aws:sns:us-east-1:000000000000:audit"}, []string{"*"}},
		{"GetControl", "GET", "/controls/" + id, nil, []string{arn}},
		{"UpdateControl", "PUT", "/controls/" + id, map[string]any{"name": "MFA", "controlMappingSources": source}, []string{arn}},
		{"TagResource", "POST", "/tags/" + strings.ReplaceAll(arn, "/", "%2F"), map[string]any{"tags": map[string]any{"k": "v"}}, []string{arn}},
	} {
		h.policy.calls = nil
		expect(t, h.am(c.method, c.path, c.input), 200, "")
		var got []string
		for _, call := range h.policy.calls {
			got = append(got, strings.TrimPrefix(call, "simulator-admin auditmanager:"+c.action+" "))
		}
		if !slices.Equal(got, c.resources) {
			t.Fatalf("%s authorized %v, want %v", c.action, got, c.resources)
		}
		h.policy.deny = map[string]bool{"auditmanager:" + c.action + " " + c.resources[0]: true}
		before := h.state()
		h.refused(before, h.am(c.method, c.path, c.input), 403, "AccessDeniedException")
		h.policy.deny = map[string]bool{}
	}
}

// The simulator authorizes CreateControl, CreateAssessmentFramework and
// CreateAssessment with TagResource as well (the service authorization
// reference names no dependent action for them): it is checked only when the
// request carries tags.
func TestAuditManagerTagsOnCreateNeedTagResource(t *testing.T) {
	h := newAuditHarness(t)
	control := h.control("MFA")
	framework := h.framework("Baseline", map[string][]string{"Access": {control}})
	creates := map[string]func(tagged bool) reply{
		"control": func(tagged bool) reply {
			input := map[string]any{"name": "c", "controlMappingSources": []any{map[string]any{"sourceName": "m", "sourceType": "MANUAL"}}}
			if tagged {
				input["tags"] = map[string]any{"team": "a"}
			}
			return h.am("POST", "/controls", input)
		},
		"assessmentFramework": func(tagged bool) reply {
			input := map[string]any{"name": "f", "controlSets": amSets(map[string][]string{"Access": {control}})}
			if tagged {
				input["tags"] = map[string]any{"team": "a"}
			}
			return h.am("POST", "/assessmentFrameworks", input)
		},
		"assessment": func(tagged bool) reply {
			input := amAssessmentInput("a", framework)
			if tagged {
				input["tags"] = map[string]any{"team": "a"}
			}
			return h.am("POST", "/assessments", input)
		},
	}
	for kind, create := range creates {
		tagging := func() []string {
			var out []string
			for _, call := range h.policy.calls {
				if strings.Contains(call, " auditmanager:TagResource ") {
					out = append(out, call)
				}
			}
			return out
		}
		for _, decision := range []string{"explicit-deny", "implicit-deny"} {
			h.decide = func(action, _ string) string {
				if action == "auditmanager:TagResource" {
					return decision
				}
				return ""
			}
			before := h.state()
			h.refused(before, create(true), 403, "AccessDeniedException")
			// Without tags the same caller may create.
			h.policy.calls = nil
			expect(t, create(false), 200, "")
			if len(tagging()) != 0 {
				t.Fatalf("%s without tags checked TagResource: %v", kind, tagging())
			}
		}
		h.decide = nil
		h.policy.calls = nil
		expect(t, create(true), 200, "")
		if checks := tagging(); len(checks) != 1 || !strings.Contains(checks[0], " arn:aws:auditmanager:us-east-1:000000000000:"+kind+"/") {
			t.Fatalf("%s with tags checked %v", kind, checks)
		}
	}
}

// Manual evidence in Amazon S3 is read, and a report is published, with the
// caller's own Amazon S3 permissions.
func TestAuditManagerUsesTheCallersS3Permissions(t *testing.T) {
	h, control, assessment, _ := amSelected(t)
	inject(t, h.db, "INSERT INTO am_test_objects VALUES('reports','evidence/a.txt',x'61')")
	path := "/assessments/" + assessment + "/controlSets/Access/controls/" + control + "/evidence"
	evidence := map[string]any{"manualEvidence": []any{map[string]any{"textResponse": "t"}, map[string]any{"s3ResourcePath": "s3://reports/evidence/a.txt"}}}
	for _, decision := range []string{"explicit-deny", "implicit-deny"} {
		h.decide = func(action, resource string) string {
			if action == "s3:GetObject" && resource == "arn:aws:s3:::reports/evidence/a.txt" || action == "s3:PutObject" {
				return decision
			}
			return ""
		}
		before := h.state()
		h.refused(before, h.am("POST", path, evidence), 403, "AccessDeniedException")
		h.refused(before, h.am("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"}), 403, "AccessDeniedException")
		// Text evidence needs no Amazon S3 permission.
		expect(t, h.importText(assessment, "Access", control, "text only"), 200, "")
	}
	h.decide = nil
	h.policy.calls = nil
	expect(t, h.am("POST", path, evidence), 200, "")
	report := h.ok("POST", "/assessments/"+assessment+"/reports", map[string]any{"name": "r"})
	want := []string{"simulator-admin s3:GetObject arn:aws:s3:::reports/evidence/a.txt",
		"simulator-admin s3:PutObject arn:aws:s3:::reports/audits/auditmanager/" + assessment + "/r-" + str(amPath(report, "assessmentReport", "id")) + ".json"}
	var got []string
	for _, call := range h.policy.calls {
		if strings.Contains(call, " s3:") {
			got = append(got, call)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("S3 checks %v, want %v", got, want)
	}
}
