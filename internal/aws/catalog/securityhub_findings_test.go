package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// shFinding builds a valid custom finding of the test account. Each pair of
// extra arguments sets one top-level attribute; a nil value removes it.
func shFinding(id string, pairs ...any) map[string]any {
	finding := map[string]any{
		"SchemaVersion": "2018-10-08", "Id": id, "ProductArn": shTestProduct, "GeneratorId": "scanner", "AwsAccountId": "000000000000",
		"Types": []any{"Software and Configuration Checks/Vulnerabilities/CVE"}, "CreatedAt": "2026-11-06T11:00:00.123Z", "UpdatedAt": "2026-11-06T11:00:00.123Z",
		"Severity": map[string]any{"Label": "HIGH"}, "Title": "Title of " + id, "Description": "Description of " + id,
		"Resources": []any{map[string]any{"Type": "AwsEc2Instance", "Id": "i-" + id}},
	}
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] == nil {
			delete(finding, pairs[i].(string))
		} else {
			finding[pairs[i].(string)] = pairs[i+1]
		}
	}
	return finding
}

// shJoin renders values separated by single spaces.
func shJoin(values ...any) string { return strings.TrimSpace(fmt.Sprintln(values...)) }

func shImport(e *shEnv, findings ...any) reply {
	e.t.Helper()
	return e.ok("POST", "/findings/import", map[string]any{"Findings": findings})
}

// shImported imports findings that must all be accepted.
func shImported(e *shEnv, findings ...any) {
	e.t.Helper()
	if r := shImport(e, findings...); fmt.Sprint(r.body["FailedCount"]) != "0" || fmt.Sprint(r.body["SuccessCount"]) != fmt.Sprint(len(findings)) {
		e.t.Fatalf("import: %s", r.raw)
	}
}

func shFindings(e *shEnv, filters map[string]any) []map[string]any {
	e.t.Helper()
	input := map[string]any{}
	if filters != nil {
		input["Filters"] = filters
	}
	return shList(e.ok("POST", "/findings", input), "Findings")
}

func shIDs(findings []map[string]any) string {
	var ids []string
	for _, finding := range findings {
		ids = append(ids, finding["Id"].(string))
	}
	return strings.Join(ids, ",")
}

func shUpdate(e *shEnv, id string, pairs ...any) reply {
	e.t.Helper()
	input := map[string]any{"FindingIdentifiers": []any{map[string]any{"Id": id, "ProductArn": shTestProduct}}}
	for i := 0; i < len(pairs); i += 2 {
		input[pairs[i].(string)] = pairs[i+1]
	}
	return e.ok("PATCH", "/findings/batchupdate", input)
}

func TestSecurityHubImportPopulatesAndValidatesFindings(t *testing.T) {
	e := newSecurityHub(t)
	// Without a hub every finding fails with InvalidAccess and nothing is stored.
	before := e.dump()
	r := shImport(e, shFinding("a"), shFinding("b"))
	failed := shList(r, "FailedFindings")
	if fmt.Sprint(r.body["FailedCount"]) != "2" || fmt.Sprint(r.body["SuccessCount"]) != "0" || len(failed) != 2 || failed[0]["Id"] != "a" || failed[0]["ErrorCode"] != "InvalidAccess" || e.dump() != before {
		t.Fatalf("import without a hub: %s", r.raw)
	}
	e.enable(nil)
	shImported(e, shFinding("full", "Severity", map[string]any{"Normalized": 45, "Original": "5.0"}, "Confidence", 12, "UpdatedAt", "2026-11-06T11:00:00.123456789+09:00",
		"FirstObservedAt", "2026-11-06T09:00:00.9996Z", "Region", "eu-west-9", "ProductFields", map[string]any{"k": "v"}))
	found := shFindings(e, nil)
	if len(found) != 1 {
		t.Fatalf("findings = %v", found)
	}
	f := found[0]
	for path, want := range map[string]string{
		"Region": "us-east-1", "Workflow.Status": "NEW", "RecordState": "ACTIVE", "ProcessedAt": "2026-11-06T12:00:00.123Z",
		"Severity.Label": "MEDIUM", "Severity.Normalized": "45", "Severity.Original": "5.0",
		"FindingProviderFields.Severity.Label": "MEDIUM", "FindingProviderFields.Severity.Original": "5.0",
		"FindingProviderFields.Confidence": "12", "FindingProviderFields.Types": "[Software and Configuration Checks/Vulnerabilities/CVE]",
		// Nanoseconds are rounded to milliseconds, in the offset that was sent.
		"UpdatedAt": "2026-11-06T11:00:00.123+09:00", "FirstObservedAt": "2026-11-06T09:00:01.000Z", "CreatedAt": "2026-11-06T11:00:00.123Z",
		"ProductFields.k": "v", "Resources": "[map[Id:i-full Type:AwsEc2Instance]]",
	} {
		if got := fmt.Sprint(lookupPath(f, path)); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
	for _, absent := range []string{"ProductName", "CompanyName", "VerificationState", "Note", "WorkflowState"} {
		if _, present := f[absent]; present {
			t.Errorf("%s was invented: %v", absent, f[absent])
		}
	}

	long := strings.Repeat("x", 2049)
	pairs := map[string]any{}
	for i := 0; i < 51; i++ {
		pairs[fmt.Sprintf("k%d", i)] = "v"
	}
	resources := []any{}
	for i := 0; i < 33; i++ {
		resources = append(resources, map[string]any{"Type": "Other", "Id": fmt.Sprint(i)})
	}
	types := []any{}
	for i := 0; i < 51; i++ {
		types = append(types, fmt.Sprint("Effects/Data Exposure/", i))
	}
	invalid := map[string]map[string]any{
		"schema":            shFinding("x", "SchemaVersion", "2018-10-09"),
		"long id":           shFinding(strings.Repeat("i", 513)),
		"long title":        shFinding("x", "Title", long[:257]),
		"long description":  shFinding("x", "Description", long[:1025]),
		"no resources":      shFinding("x", "Resources", []any{}),
		"many resources":    shFinding("x", "Resources", resources),
		"product pairs":     shFinding("x", "ProductFields", pairs),
		"product key":       shFinding("x", "ProductFields", map[string]any{long[:129]: "v"}),
		"product value":     shFinding("x", "ProductFields", map[string]any{"k": long}),
		"user pairs":        shFinding("x", "UserDefinedFields", pairs),
		"user value":        shFinding("x", "UserDefinedFields", map[string]any{"k": long[:1025]}),
		"created format":    shFinding("x", "CreatedAt", "2026-11-06 11:00:00"),
		"updated no zone":   shFinding("x", "UpdatedAt", "2026-11-06T11:00:00"),
		"impossible date":   shFinding("x", "UpdatedAt", "2026-02-30T11:00:00Z"),
		"impossible hour":   shFinding("x", "FirstObservedAt", "2026-02-03T24:00:00Z"),
		"ten digits":        shFinding("x", "LastObservedAt", "2026-02-03T10:00:00.1234567890Z"),
		"offset bound":      shFinding("x", "UpdatedAt", "2026-11-06T11:00:00+18:01"),
		"offset minutes":    shFinding("x", "UpdatedAt", "2026-11-06T11:00:00+10:60"),
		"note time":         shFinding("x", "Note", map[string]any{"Text": "n", "UpdatedBy": "u", "UpdatedAt": "yesterday"}),
		"note text":         shFinding("x", "Note", map[string]any{"Text": long[:513], "UpdatedBy": "u", "UpdatedAt": "2026-11-06T11:00:00Z"}),
		"no severity":       shFinding("x", "Severity", nil),
		"empty severity":    shFinding("x", "Severity", map[string]any{"Original": "9"}),
		"provider original": shFinding("x", "Severity", nil, "FindingProviderFields", map[string]any{"Severity": map[string]any{"Original": "9"}}),
		"normalized high":   shFinding("x", "Severity", map[string]any{"Normalized": 101}),
		"normalized low":    shFinding("x", "Severity", map[string]any{"Normalized": -1}),
		"no types":          shFinding("x", "Types", nil),
		"empty types":       shFinding("x", "Types", []any{}),
		"many types":        shFinding("x", "Types", types),
		"provider types":    shFinding("x", "Types", nil, "FindingProviderFields", map[string]any{"Types": types}),
		"provider wins":     shFinding("x", "FindingProviderFields", map[string]any{"Severity": map[string]any{"Original": "9"}}),
		"provider empty":    shFinding("x", "FindingProviderFields", map[string]any{"Types": []any{}}),
		"confidence":        shFinding("x", "Confidence", 101),
		"criticality":       shFinding("x", "Criticality", -1),
		"large":             shFinding("x", "Resources", []any{map[string]any{"Type": "Other", "Id": "big", "Details": map[string]any{"Other": map[string]any{"blob": strings.Repeat("x", shFindingBytes)}}}}),
	}
	state := e.dump()
	for name, finding := range invalid {
		r := shImport(e, finding)
		failed := shList(r, "FailedFindings")
		if len(failed) != 1 || failed[0]["ErrorCode"] != "InvalidInput" || failed[0]["ErrorMessage"] == "" || fmt.Sprint(r.body["SuccessCount"]) != "0" || e.dump() != state {
			t.Errorf("%s: %s", name, r.raw[:min(len(r.raw), 300)])
		}
	}
	for name, finding := range map[string]map[string]any{
		"foreign product": shFinding("x", "ProductArn", "arn:aws:securityhub:us-east-1::product/aws/guardduty"),
		"peer product":    shFinding("x", "ProductArn", strings.Replace(shTestProduct, "us-east-1", "ap-northeast-1", 1)),
		"other account":   shFinding("x", "AwsAccountId", "111111111111"),
	} {
		r := shImport(e, finding)
		if failed := shList(r, "FailedFindings"); len(failed) != 1 || failed[0]["ErrorCode"] != "InvalidAccess" || e.dump() != state {
			t.Errorf("%s: %s", name, r.raw)
		}
	}
	// The official shape still rejects the whole request.
	e.refused(400, "InvalidInputException", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("x", "Unknown", "member")}})
	e.refused(400, "InvalidInputException", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("x", "Title", nil)}})
	e.refused(400, "InvalidInputException", "POST", "/findings/import", map[string]any{"Findings": []any{}})
	e.refused(400, "InvalidInputException", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("x", "FindingProviderFields", map[string]any{"Confidence": 101})}})
	// A batch stores its valid findings and reports the others.
	mixed := shImport(e, shFinding("good"), shFinding("bad", "SchemaVersion", "1"), shFinding("good-2", "Severity", map[string]any{"Label": "LOW"}))
	if shJoin(mixed.body["SuccessCount"], mixed.body["FailedCount"]) != "2 1" || shList(mixed, "FailedFindings")[0]["Id"] != "bad" || shIDs(shFindings(e, nil)) != "full,good,good-2" {
		t.Fatalf("mixed batch: %s", mixed.raw)
	}
	// Each accepted timestamp format parses, and the bounds are inclusive.
	for _, at := range []string{"2019-01-31T23:00:00Z", "2019-01-31T23:00:00.123456789Z", "2024-01-04T15:25:10+17:59", "2024-01-04T15:25:10-1759", "2024-01-04T15:25:10.123456789+17:59", "2024-01-04T15:25:10+18", "2024-01-04T15:25:10-18:00"} {
		if _, _, ok := shParseTime(at); !ok {
			t.Errorf("documented timestamp %s was refused", at)
		}
	}
	if at, stored, _ := shParseTime("2024-10-31T23:00:00.123456789Z"); stored != "2024-10-31T23:00:00.123Z" || at.Nanosecond() != 123_000_000 {
		t.Errorf("rounding gave %s", stored)
	}
	if at, _, _ := shParseTime("2024-01-04T15:25:10-1759"); at.Format(time.RFC3339) != "2024-01-05T09:24:10Z" {
		t.Errorf("offset parsed as %s", at.Format(time.RFC3339))
	}
}

func TestSecurityHubImportUpdatesOnlyWithALaterUpdatedAt(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	shImported(e, shFinding("f", "Title", "first", "UpdatedAt", "2026-11-06T11:00:00.500Z", "UserDefinedFields", map[string]any{"owner": "provider"},
		"VerificationState", "TRUE_POSITIVE", "Workflow", map[string]any{"Status": "NOTIFIED"}, "Note", map[string]any{"Text": "initial", "UpdatedBy": "p", "UpdatedAt": "2026-11-06T11:00:00Z"}))
	// The attributes a customer manages are accepted when the finding is created.
	f := shFindings(e, nil)[0]
	if shJoin(lookupPath(f, "Workflow.Status"), f["VerificationState"], lookupPath(f, "Note.Text"), lookupPath(f, "UserDefinedFields.owner")) != "NOTIFIED TRUE_POSITIVE initial provider" {
		t.Fatalf("created finding = %v", f)
	}
	state := e.dump()
	e.now = e.now.Add(time.Minute)
	// The same instant in another offset, and an earlier time, are ignored.
	for _, at := range []string{"2026-11-06T11:00:00.500Z", "2026-11-06T20:00:00.500+09:00", "2026-11-06T11:00:00.499Z", "2026-11-06T11:00:00.5004Z"} {
		shImported(e, shFinding("f", "Title", "ignored", "UpdatedAt", at))
		if e.dump() != state {
			t.Fatalf("an update with UpdatedAt %s changed the finding", at)
		}
	}
	shImported(e, shFinding("f", "Title", "second", "UpdatedAt", "2026-11-06T11:00:00.501Z", "UserDefinedFields", map[string]any{"owner": "changed"},
		"VerificationState", "FALSE_POSITIVE", "Workflow", map[string]any{"Status": "RESOLVED"}, "Note", map[string]any{"Text": "changed", "UpdatedBy": "p", "UpdatedAt": "2026-11-06T11:30:00Z"}, "SourceUrl", "https://example.com/f"))
	f = shFindings(e, nil)[0]
	if f["Title"] != "second" || f["SourceUrl"] != "https://example.com/f" || f["UpdatedAt"] != "2026-11-06T11:00:00.501Z" || f["ProcessedAt"] != "2026-11-06T12:01:00.123Z" {
		t.Fatalf("updated finding = %v", f)
	}
	// Note, UserDefinedFields, VerificationState and Workflow are not the provider's to update.
	if shJoin(lookupPath(f, "Workflow.Status"), f["VerificationState"], lookupPath(f, "Note.Text"), lookupPath(f, "UserDefinedFields.owner")) != "NOTIFIED TRUE_POSITIVE initial provider" {
		t.Fatalf("the provider changed customer attributes: %v", f)
	}
	// An update cannot add them either.
	shImported(e, shFinding("bare"))
	shImported(e, shFinding("bare", "UpdatedAt", "2026-11-06T11:30:00Z", "Note", map[string]any{"Text": "n", "UpdatedBy": "p", "UpdatedAt": "2026-11-06T11:30:00Z"}, "VerificationState", "BENIGN_POSITIVE", "UserDefinedFields", map[string]any{"k": "v"}))
	bare := shFindings(e, map[string]any{"Id": []any{map[string]any{"Value": "bare", "Comparison": "EQUALS"}}})[0]
	if bare["Note"] != nil || bare["VerificationState"] != nil || bare["UserDefinedFields"] != nil || fmt.Sprint(lookupPath(bare, "Workflow.Status")) != "NEW" {
		t.Fatalf("an update added customer attributes: %v", bare)
	}
}

func TestSecurityHubImportResetsTheWorkflowStatusAsDocumented(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	status := func(id string) string {
		f := shFindings(e, map[string]any{"Id": []any{map[string]any{"Value": id, "Comparison": "EQUALS"}}})
		return fmt.Sprint(lookupPath(f[0], "Workflow.Status"))
	}
	cases := []struct {
		id                    string
		before, after         []any
		workflow, wantWorkflo string
	}{
		{"reactivated", []any{"RecordState", "ARCHIVED"}, []any{"RecordState", "ACTIVE"}, "RESOLVED", "NEW"},
		{"reactivated-notified", []any{"RecordState", "ARCHIVED"}, []any{}, "NOTIFIED", "NEW"},
		{"suppressed", []any{"RecordState", "ARCHIVED"}, []any{"RecordState", "ACTIVE"}, "SUPPRESSED", "SUPPRESSED"},
		{"still-archived", []any{"RecordState", "ARCHIVED"}, []any{"RecordState", "ARCHIVED"}, "RESOLVED", "RESOLVED"},
		{"still-active", []any{}, []any{}, "RESOLVED", "RESOLVED"},
		{"failed", []any{"Compliance", map[string]any{"Status": "PASSED"}}, []any{"Compliance", map[string]any{"Status": "FAILED"}}, "RESOLVED", "NEW"},
		{"warning", []any{"Compliance", map[string]any{"Status": "PASSED"}}, []any{"Compliance", map[string]any{"Status": "WARNING"}}, "NOTIFIED", "NEW"},
		{"unavailable", []any{"Compliance", map[string]any{"Status": "PASSED"}}, []any{"Compliance", map[string]any{"Status": "NOT_AVAILABLE"}}, "RESOLVED", "NEW"},
		{"passed-again", []any{"Compliance", map[string]any{"Status": "PASSED"}}, []any{"Compliance", map[string]any{"Status": "PASSED"}}, "RESOLVED", "RESOLVED"},
		{"was-failed", []any{"Compliance", map[string]any{"Status": "FAILED"}}, []any{"Compliance", map[string]any{"Status": "WARNING"}}, "RESOLVED", "RESOLVED"},
	}
	for _, c := range cases {
		shImported(e, shFinding(c.id, c.before...))
		shUpdate(e, c.id, "Workflow", map[string]any{"Status": c.workflow})
		shImported(e, shFinding(c.id, append([]any{"UpdatedAt", "2026-11-06T11:30:00Z"}, c.after...)...))
		if got := status(c.id); got != c.wantWorkflo {
			t.Errorf("%s: workflow status %s, want %s", c.id, got, c.wantWorkflo)
		}
	}
}

func TestSecurityHubProviderFieldsFollowTheDocumentedPrecedence(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	get := func(id string) string {
		f := shFindings(e, map[string]any{"Id": []any{map[string]any{"Value": id, "Comparison": "EQUALS"}}})[0]
		return fmt.Sprint(f["Confidence"], "/", lookupPath(f, "FindingProviderFields.Confidence"), " ", lookupPath(f, "Severity.Label"), ":", lookupPath(f, "Severity.Normalized"), "/", lookupPath(f, "FindingProviderFields.Severity.Label"))
	}
	fields := func(confidence any, label string) map[string]any {
		out := map[string]any{}
		if confidence != nil {
			out["Confidence"] = confidence
		}
		if label != "" {
			out["Severity"] = map[string]any{"Label": label}
		}
		return out
	}
	// New finding: only FindingProviderFields, only the top level, and both.
	shImported(e, shFinding("provider", "Severity", nil, "FindingProviderFields", fields(42, "LOW")))
	shImported(e, shFinding("top", "Confidence", 42, "Severity", map[string]any{"Label": "LOW"}))
	shImported(e, shFinding("both", "Confidence", 1, "Severity", map[string]any{"Label": "CRITICAL", "Normalized": 99}, "FindingProviderFields", fields(42, "LOW")))
	for _, id := range []string{"provider", "top", "both"} {
		if got := get(id); got != "42/42 LOW:1/LOW" {
			t.Errorf("new finding %s = %s", id, got)
		}
	}
	// Update of a finding the customer has not changed.
	later := []any{"UpdatedAt", "2026-11-06T11:30:00Z"}
	shImported(e, shFinding("provider", append(later, "Severity", nil, "FindingProviderFields", fields(50, "HIGH"))...))
	shImported(e, shFinding("top", append(later, "Confidence", 50, "Severity", map[string]any{"Label": "HIGH"})...))
	shImported(e, shFinding("both", append(later, "Confidence", 60, "Severity", map[string]any{"Label": "CRITICAL"}, "FindingProviderFields", fields(50, "HIGH"))...))
	for id, want := range map[string]string{"provider": "50/50 HIGH:70/HIGH", "top": "50/50 HIGH:70/HIGH", "both": "60/50 CRITICAL:90/HIGH"} {
		if got := get(id); got != want {
			t.Errorf("updated finding %s = %s, want %s", id, got, want)
		}
	}
	// An update that names neither place keeps both stored values of an optional attribute.
	shImported(e, shFinding("top", "UpdatedAt", "2026-11-06T11:40:00Z"))
	if got := get("top"); got != "50/50 HIGH:70/HIGH" {
		t.Errorf("update without Confidence = %s", got)
	}
	// After BatchUpdateFindings the provider only changes FindingProviderFields.
	for _, id := range []string{"provider", "top", "both"} {
		shUpdate(e, id, "Confidence", 7, "Severity", map[string]any{"Label": "INFORMATIONAL"})
	}
	latest := []any{"UpdatedAt", "2026-11-06T11:50:00Z"}
	shImported(e, shFinding("provider", append(latest, "Severity", nil, "FindingProviderFields", fields(80, "MEDIUM"))...))
	shImported(e, shFinding("top", append(latest, "Confidence", 80, "Severity", map[string]any{"Label": "MEDIUM"})...))
	shImported(e, shFinding("both", append(latest, "Confidence", 90, "Severity", map[string]any{"Label": "LOW"}, "FindingProviderFields", fields(80, "MEDIUM"))...))
	for _, id := range []string{"provider", "top", "both"} {
		if got := get(id); got != "7/80 INFORMATIONAL:0/MEDIUM" {
			t.Errorf("customer-updated finding %s = %s", id, got)
		}
	}
	// Only the attributes the customer changed are shielded.
	shImported(e, shFinding("types", "Confidence", 1))
	shUpdate(e, "types", "Types", []any{"Effects/Data Exposure"})
	shImported(e, shFinding("types", append(later, "Confidence", 2, "Types", []any{"TTPs/Discovery"}, "RelatedFindings", []any{map[string]any{"ProductArn": shTestProduct, "Id": "top"}})...))
	f := shFindings(e, map[string]any{"Id": []any{map[string]any{"Value": "types", "Comparison": "EQUALS"}}})[0]
	if got := shJoin(f["Types"], lookupPath(f, "FindingProviderFields.Types"), f["Confidence"], f["RelatedFindings"], lookupPath(f, "FindingProviderFields.RelatedFindings")); got != "[Effects/Data Exposure] [TTPs/Discovery] 2 [map[Id:top ProductArn:"+shTestProduct+"]] [map[Id:top ProductArn:"+shTestProduct+"]]" {
		t.Errorf("partly shielded finding = %s", got)
	}
}

func TestSecurityHubBatchUpdateFindingsChangesCustomerAttributesOnly(t *testing.T) {
	e := newSecurityHub(t)
	identifiers := func(ids ...string) []any {
		out := []any{}
		for _, id := range ids {
			out = append(out, map[string]any{"Id": id, "ProductArn": shTestProduct})
		}
		return out
	}
	e.refused(401, "InvalidAccessException", "PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": identifiers("a"), "Confidence": 1})
	e.enable(nil)
	shImported(e, shFinding("a", "Severity", map[string]any{"Label": "HIGH", "Original": "8.1"}), shFinding("b"), shFinding("c"))
	many := []string{}
	for i := 0; i < 101; i++ {
		many = append(many, fmt.Sprint("m", i))
	}
	fields := map[string]any{}
	for i := 0; i < 51; i++ {
		fields[fmt.Sprintf("k%d", i)] = "v"
	}
	for name, input := range map[string]map[string]any{
		"no change":        {"FindingIdentifiers": identifiers("a")},
		"no identifiers":   {"FindingIdentifiers": []any{}, "Confidence": 1},
		"101 identifiers":  {"FindingIdentifiers": identifiers(many...), "Confidence": 1},
		"empty severity":   {"FindingIdentifiers": identifiers("a"), "Severity": map[string]any{}},
		"empty workflow":   {"FindingIdentifiers": identifiers("a"), "Workflow": map[string]any{}},
		"long note":        {"FindingIdentifiers": identifiers("a"), "Note": map[string]any{"Text": strings.Repeat("n", 513), "UpdatedBy": "me"}},
		"many types":       {"FindingIdentifiers": identifiers("a"), "Types": make([]any, 0)},
		"many user fields": {"FindingIdentifiers": identifiers("a"), "UserDefinedFields": fields},
		"long user value":  {"FindingIdentifiers": identifiers("a"), "UserDefinedFields": map[string]any{"k": strings.Repeat("v", 1025)}},
		"confidence range": {"FindingIdentifiers": identifiers("a"), "Confidence": 101},
		"normalized range": {"FindingIdentifiers": identifiers("a"), "Severity": map[string]any{"Normalized": 101}},
		"unknown member":   {"FindingIdentifiers": identifiers("a"), "RecordState": "ARCHIVED"},
	} {
		if name == "many types" {
			types := []any{}
			for i := 0; i < 51; i++ {
				types = append(types, fmt.Sprint("Effects/", i))
			}
			input["Types"] = types
		}
		before := e.dump()
		if r := e.call("PATCH", "/findings/batchupdate", input); r.status != 400 || r.code() != "InvalidInputException" || e.dump() != before {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	e.now = e.now.Add(time.Hour)
	r := e.ok("PATCH", "/findings/batchupdate", map[string]any{
		"FindingIdentifiers": []any{map[string]any{"Id": "a", "ProductArn": shTestProduct}, map[string]any{"Id": "missing", "ProductArn": shTestProduct},
			map[string]any{"Id": "b", "ProductArn": shTestProduct}, map[string]any{"Id": "b", "ProductArn": shTestProduct},
			map[string]any{"Id": "c", "ProductArn": "arn:aws:securityhub:us-east-1::product/aws/guardduty"}},
		"Note": map[string]any{"Text": "looked at it", "UpdatedBy": "analyst"}, "Severity": map[string]any{"Normalized": 39}, "VerificationState": "BENIGN_POSITIVE",
		"Confidence": 0, "Criticality": 100, "Types": []any{"Effects/Data Exposure"}, "UserDefinedFields": map[string]any{"ticket": "T-1"},
		"Workflow": map[string]any{"Status": "SUPPRESSED"}, "RelatedFindings": []any{map[string]any{"ProductArn": shTestProduct, "Id": "b"}},
	})
	processed, unprocessed := shList(r, "ProcessedFindings"), shList(r, "UnprocessedFindings")
	if len(processed) != 1 || processed[0]["Id"] != "a" || processed[0]["ProductArn"] != shTestProduct || len(unprocessed) != 4 {
		t.Fatalf("BatchUpdateFindings = %s", r.raw)
	}
	wantErrors := []string{"missing FindingNotFound Finding Not Found", "b DuplicatedFindingIdentifier Finding Identifier is duplicated", "b DuplicatedFindingIdentifier Finding Identifier is duplicated", "c FindingNotFound Finding Not Found"}
	for i, u := range unprocessed {
		if got := fmt.Sprint(lookupPath(u, "FindingIdentifier.Id"), " ", u["ErrorCode"], " ", u["ErrorMessage"]); got != wantErrors[i] {
			t.Errorf("unprocessed[%d] = %s, want %s", i, got, wantErrors[i])
		}
	}
	found := shFindings(e, nil)
	a := found[0]
	for path, want := range map[string]string{
		"Note.Text": "looked at it", "Note.UpdatedBy": "analyst", "Note.UpdatedAt": "2026-11-06T13:00:00.123Z",
		"Severity.Label": "LOW", "Severity.Normalized": "39", "Severity.Original": "8.1", "VerificationState": "BENIGN_POSITIVE",
		"Confidence": "0", "Criticality": "100", "Types": "[Effects/Data Exposure]", "UserDefinedFields.ticket": "T-1", "Workflow.Status": "SUPPRESSED",
		"RelatedFindings": "[map[Id:b ProductArn:" + shTestProduct + "]]",
		// The update leaves the provider's values and the timestamps alone.
		"UpdatedAt": "2026-11-06T11:00:00.123Z", "ProcessedAt": "2026-11-06T12:00:00.123Z", "FindingProviderFields.Severity.Label": "HIGH",
		"FindingProviderFields.Types": "[Software and Configuration Checks/Vulnerabilities/CVE]", "Title": "Title of a",
	} {
		if got := fmt.Sprint(lookupPath(a, path)); got != want {
			t.Errorf("%s = %s, want %s", path, got, want)
		}
	}
	if shJoin(lookupPath(found[1], "Workflow.Status"), found[1]["Confidence"], lookupPath(found[2], "Workflow.Status")) != "NEW <nil> NEW" {
		t.Errorf("an unprocessed finding changed: %v", found[1:])
	}
	// A new Label replaces a Normalized value that no longer fits it.
	shUpdate(e, "a", "Severity", map[string]any{"Label": "CRITICAL"})
	shUpdate(e, "b", "Severity", map[string]any{"Label": "MEDIUM", "Normalized": 55, "Product": 5.5})
	found = shFindings(e, nil)
	if got := shJoin(lookupPath(found[0], "Severity.Label"), lookupPath(found[0], "Severity.Normalized"), lookupPath(found[1], "Severity.Normalized"), lookupPath(found[1], "Severity.Product")); got != "CRITICAL 90 55 5.5" {
		t.Errorf("severity updates = %s", got)
	}
	// A finding that would exceed 240 KB is reported, not stored.
	shImported(e, shFinding("big", "Resources", []any{map[string]any{"Type": "Other", "Id": "big", "Details": map[string]any{"Other": map[string]any{"blob": strings.Repeat("x", shFindingBytes-1200)}}}}))
	state := e.dump()
	big := shUpdate(e, "big", "UserDefinedFields", map[string]any{"k": strings.Repeat("v", 1024), "k2": strings.Repeat("v", 1024)})
	if u := shList(big, "UnprocessedFindings"); len(u) != 1 || u[0]["ErrorCode"] != "FindingSizeExceeded" || u[0]["ErrorMessage"] != "Finding size exceeded 240 KB" || e.dump() != state {
		t.Fatalf("oversized update = %s", big.raw[:min(len(big.raw), 300)])
	}
}

func TestSecurityHubGetFindingsEvaluatesEachSupportedFilter(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	shImported(e,
		shFinding("one", "GeneratorId", "gen-one", "Title", "Open bucket", "Description", "A bucket is public", "SourceUrl", "https://example.com/one",
			"Types", []any{"Effects/Data Exposure", "TTPs/Discovery"}, "Severity", map[string]any{"Label": "CRITICAL", "Product": 9.5, "Original": "9.5"}, "Confidence", 90, "Criticality", 80,
			"CreatedAt", "2026-11-01T00:00:00Z", "UpdatedAt", "2026-11-02T00:00:00Z", "FirstObservedAt", "2026-10-30T00:00:00Z", "LastObservedAt", "2026-11-05T12:00:00+09:00",
			"ProductName", "Scanner", "CompanyName", "Example", "AwsAccountName", "prod",
			"Remediation", map[string]any{"Recommendation": map[string]any{"Text": "Block public access"}},
			"ProductFields", map[string]any{"rule": "s3-public", "tier": "gold"}, "UserDefinedFields", map[string]any{"owner": "storage"},
			"Resources", []any{map[string]any{"Type": "AwsS3Bucket", "Id": "arn:aws:s3:::open", "Partition": "aws", "Region": "us-east-1", "Tags": map[string]any{"env": "prod"}, "ApplicationName": "shop", "ApplicationArn": "arn:aws:resource-groups:us-east-1:000000000000:group/shop"},
				map[string]any{"Type": "AwsIamRole", "Id": "role-1", "Tags": map[string]any{"env": "shared"}}},
			"Compliance", map[string]any{"Status": "FAILED", "SecurityControlId": "S3.1", "AssociatedStandards": []any{map[string]any{"StandardsId": "standards/pci-dss/v/3.2.1"}}},
			"VerificationState", "TRUE_POSITIVE", "WorkflowState", "ASSIGNED", "Workflow", map[string]any{"Status": "NOTIFIED"},
			"RelatedFindings", []any{map[string]any{"ProductArn": shTestProduct, "Id": "two"}},
			"Note", map[string]any{"Text": "triaged", "UpdatedBy": "alice", "UpdatedAt": "2026-11-03T00:00:00Z"}),
		shFinding("two", "RecordState", "ARCHIVED", "Severity", map[string]any{"Label": "LOW"}, "Confidence", 10),
		shFinding("three", "Title", "Open port", "Severity", map[string]any{"Normalized": 40}, "CreatedAt", "2026-11-06T11:59:00Z", "Resources", []any{map[string]any{"Type": "AwsEc2Instance", "Id": "i-3", "Region": "eu-west-1"}}),
	)
	str := func(comparison, value string) map[string]any {
		return map[string]any{"Comparison": comparison, "Value": value}
	}
	eq := func(value string) []any { return []any{str("EQUALS", value)} }
	cases := []struct {
		filter string
		values []any
		want   string
	}{
		{"Id", eq("two"), "two"}, {"ProductArn", eq(shTestProduct), "one,two,three"}, {"AwsAccountId", eq("000000000000"), "one,two,three"},
		{"GeneratorId", eq("gen-one"), "one"}, {"Region", eq("us-east-1"), "one,two,three"}, {"Region", eq("eu-west-1"), ""},
		{"Type", eq("TTPs/Discovery"), "one"}, {"SeverityLabel", eq("MEDIUM"), "three"}, {"Title", eq("Open port"), "three"},
		{"Description", eq("A bucket is public"), "one"}, {"RecommendationText", eq("Block public access"), "one"}, {"SourceUrl", eq("https://example.com/one"), "one"},
		{"ProductName", eq("Scanner"), "one"}, {"CompanyName", eq("Example"), "one"}, {"AwsAccountName", eq("prod"), "one"},
		{"ResourceType", eq("AwsIamRole"), "one"}, {"ResourceId", eq("i-3"), "three"}, {"ResourcePartition", eq("aws"), "one"}, {"ResourceRegion", eq("eu-west-1"), "three"},
		{"ResourceApplicationName", eq("shop"), "one"}, {"ResourceApplicationArn", eq("arn:aws:resource-groups:us-east-1:000000000000:group/shop"), "one"},
		{"ComplianceStatus", eq("FAILED"), "one"}, {"ComplianceSecurityControlId", eq("S3.1"), "one"}, {"ComplianceAssociatedStandardsId", eq("standards/pci-dss/v/3.2.1"), "one"},
		{"VerificationState", eq("TRUE_POSITIVE"), "one"}, {"WorkflowState", eq("ASSIGNED"), "one"}, {"WorkflowStatus", eq("NEW"), "two,three"},
		{"RecordState", eq("ARCHIVED"), "two"}, {"RelatedFindingsProductArn", eq(shTestProduct), "one"}, {"RelatedFindingsId", eq("two"), "one"},
		{"NoteText", eq("triaged"), "one"}, {"NoteUpdatedBy", eq("alice"), "one"},
		{"FindingProviderFieldsRelatedFindingsId", eq("two"), "one"}, {"FindingProviderFieldsRelatedFindingsProductArn", eq(shTestProduct), "one"},
		{"FindingProviderFieldsSeverityLabel", eq("LOW"), "two"}, {"FindingProviderFieldsSeverityOriginal", eq("9.5"), "one"}, {"FindingProviderFieldsTypes", eq("Effects/Data Exposure"), "one"},
		// Comparisons: values are case sensitive; inclusions are joined by OR, exclusions by AND.
		{"Title", eq("open port"), ""}, {"Title", []any{str("PREFIX", "Open")}, "one,three"}, {"Title", []any{str("EQUALS", "Open port"), str("PREFIX", "Title of")}, "two,three"},
		{"Title", []any{str("NOT_EQUALS", "Open port")}, "one,two"}, {"Title", []any{str("NOT_EQUALS", "Open port"), str("PREFIX_NOT_EQUALS", "Title")}, "one"},
		{"Title", []any{str("PREFIX", "Open"), str("NOT_EQUALS", "Open port")}, "one"}, {"Title", []any{str("PREFIX", "Open"), str("PREFIX_NOT_EQUALS", "Open b")}, "three"},
		// A list attribute matches when any value matches, and is excluded when any value is.
		{"ResourceType", []any{str("NOT_EQUALS", "AwsIamRole")}, "two,three"}, {"ResourceType", []any{str("PREFIX", "AwsS3"), str("PREFIX", "AwsEc2")}, "one,two,three"},
		// An absent attribute matches no inclusion and every exclusion.
		{"NoteText", []any{str("NOT_EQUALS", "triaged")}, "two,three"}, {"SourceUrl", []any{str("PREFIX_NOT_EQUALS", "https://")}, "two,three"},
		{"Confidence", []any{map[string]any{"Gte": 90}}, "one"}, {"Confidence", []any{map[string]any{"Gt": 10}}, "one"}, {"Confidence", []any{map[string]any{"Lt": 90}}, "two"},
		{"Confidence", []any{map[string]any{"Lte": 10}}, "two"}, {"Confidence", []any{map[string]any{"Eq": 10}}, "two"}, {"Confidence", []any{map[string]any{"Gte": 10, "Lt": 90}}, "two"},
		{"Confidence", []any{map[string]any{"Eq": 10}, map[string]any{"Eq": 90}}, "one,two"}, {"Confidence", []any{map[string]any{"Gt": 10, "Lt": 90}}, ""},
		{"Criticality", []any{map[string]any{"Eq": 80}}, "one"}, {"SeverityNormalized", []any{map[string]any{"Gte": 40, "Lte": 40}}, "three"}, {"SeverityProduct", []any{map[string]any{"Gt": 9.4}}, "one"},
		{"FindingProviderFieldsConfidence", []any{map[string]any{"Lt": 50}}, "two"}, {"FindingProviderFieldsCriticality", []any{map[string]any{"Gte": 80}}, "one"},
		{"CreatedAt", []any{map[string]any{"Start": "2026-11-01T00:00:00Z", "End": "2026-11-01T00:00:00Z"}}, "one"},
		{"CreatedAt", []any{map[string]any{"Start": "2026-11-01T00:00:00.001Z", "End": "2026-11-06T10:59:59.999Z"}}, ""},
		{"CreatedAt", []any{map[string]any{"Start": "2026-11-01T09:00:00+09:00", "End": "2026-11-01T09:00:00+09:00"}, map[string]any{"Start": "2026-11-06T11:59:00Z", "End": "2026-11-06T11:59:00Z"}}, "one,three"},
		{"UpdatedAt", []any{map[string]any{"Start": "2026-11-02T00:00:00Z", "End": "2026-11-02T00:00:00Z"}}, "one"}, {"FirstObservedAt", []any{map[string]any{"Start": "2026-10-01T00:00:00Z", "End": "2026-10-31T00:00:00Z"}}, "one"},
		{"LastObservedAt", []any{map[string]any{"Start": "2026-11-05T03:00:00Z", "End": "2026-11-05T03:00:00Z"}}, "one"}, {"NoteUpdatedAt", []any{map[string]any{"Start": "2026-11-03T00:00:00Z", "End": "2026-11-04T00:00:00Z"}}, "one"},
		// DateRange ends at the engine clock, 2026-11-06T12:00:00.123Z.
		{"CreatedAt", []any{map[string]any{"DateRange": map[string]any{"Value": 1, "Unit": "DAYS"}}}, "two,three"}, {"CreatedAt", []any{map[string]any{"DateRange": map[string]any{"Value": 6, "Unit": "DAYS"}}}, "one,two,three"},
		{"CreatedAt", []any{map[string]any{"DateRange": map[string]any{"Value": 5, "Unit": "DAYS"}}}, "two,three"},
		{"ProductFields", []any{map[string]any{"Key": "rule", "Value": "s3-public", "Comparison": "EQUALS"}}, "one"}, {"ProductFields", []any{map[string]any{"Key": "rule", "Value": "gold", "Comparison": "EQUALS"}}, ""},
		{"ProductFields", []any{map[string]any{"Key": "rule", "Value": "x", "Comparison": "EQUALS"}, map[string]any{"Key": "tier", "Value": "gold", "Comparison": "EQUALS"}}, "one"},
		{"ProductFields", []any{map[string]any{"Key": "rule", "Value": "s3-public", "Comparison": "NOT_EQUALS"}}, "two,three"},
		{"UserDefinedFields", []any{map[string]any{"Key": "owner", "Value": "storage", "Comparison": "EQUALS"}}, "one"},
		{"ResourceTags", []any{map[string]any{"Key": "env", "Value": "shared", "Comparison": "EQUALS"}}, "one"}, {"ResourceTags", []any{map[string]any{"Key": "env", "Value": "prod", "Comparison": "NOT_EQUALS"}}, "two,three"},
	}
	covered := map[string]bool{}
	for _, c := range cases {
		covered[c.filter] = true
		if got := shIDs(shFindings(e, map[string]any{c.filter: c.values})); got != c.want {
			t.Errorf("%s %v matched %q, want %q", c.filter, c.values, got, c.want)
		}
	}
	shape := e.engine.bindings[0].model.shape("AwsSecurityFindingFilters")
	for name := range shFilterPaths {
		if !covered[name] {
			t.Errorf("supported filter %s has no case", name)
		}
		if _, official := shape.Members[name]; !official {
			t.Errorf("filter %s is not an official member", name)
		}
	}
	// Filters on different attributes are joined by AND.
	if got := shIDs(shFindings(e, map[string]any{"Title": []any{str("PREFIX", "Open")}, "SeverityLabel": eq("MEDIUM")})); got != "three" {
		t.Errorf("two attributes matched %q", got)
	}
	twenty := []any{}
	for i := 0; i < 21; i++ {
		twenty = append(twenty, str("EQUALS", fmt.Sprint(i)))
	}
	eleven := map[string]any{}
	for _, name := range []string{"Id", "Title", "Description", "Region", "Type", "SourceUrl", "ProductName", "CompanyName", "NoteText", "RecordState", "GeneratorId"} {
		eleven[name] = eq("x")
	}
	for name, filters := range map[string]map[string]any{
		"unsupported attribute":   {"NetworkSourceIpV4": []any{map[string]any{"Cidr": "10.0.0.0/8"}}},
		"unsupported detail":      {"ResourceAwsS3BucketOwnerName": eq("x")},
		"keyword":                 {"Keyword": []any{map[string]any{"Value": "x"}}},
		"boolean":                 {"Sample": []any{map[string]any{"Value": true}}},
		"contains":                {"Title": []any{str("CONTAINS", "Open")}},
		"not contains":            {"Title": []any{str("NOT_CONTAINS", "Open")}},
		"contains word":           {"Title": []any{str("CONTAINS_WORD", "Open")}},
		"equals and not equals":   {"Title": []any{str("EQUALS", "a"), str("NOT_EQUALS", "b")}},
		"equals and prefix not":   {"Title": []any{str("EQUALS", "a"), str("PREFIX_NOT_EQUALS", "b")}},
		"no comparison":           {"Title": []any{map[string]any{"Value": "a"}}},
		"no value":                {"Title": []any{map[string]any{"Comparison": "EQUALS"}}},
		"no values":               {"Title": []any{}},
		"21 values":               {"Title": twenty},
		"11 attributes":           eleven,
		"empty number":            {"Confidence": []any{map[string]any{}}},
		"date start only":         {"CreatedAt": []any{map[string]any{"Start": "2026-11-01T00:00:00Z"}}},
		"date both forms":         {"CreatedAt": []any{map[string]any{"Start": "2026-11-01T00:00:00Z", "End": "2026-11-02T00:00:00Z", "DateRange": map[string]any{"Value": 1, "Unit": "DAYS"}}}},
		"date format":             {"CreatedAt": []any{map[string]any{"Start": "2026-11-01", "End": "2026-11-02T00:00:00Z"}}},
		"date end format":         {"CreatedAt": []any{map[string]any{"Start": "2026-11-01T00:00:00Z", "End": "tomorrow"}}},
		"date reversed":           {"CreatedAt": []any{map[string]any{"Start": "2026-11-02T00:00:00Z", "End": "2026-11-01T00:00:00Z"}}},
		"range zero":              {"CreatedAt": []any{map[string]any{"DateRange": map[string]any{"Value": 0, "Unit": "DAYS"}}}},
		"range huge":              {"CreatedAt": []any{map[string]any{"DateRange": map[string]any{"Value": 36501, "Unit": "DAYS"}}}},
		"range without unit":      {"CreatedAt": []any{map[string]any{"DateRange": map[string]any{"Value": 1}}}},
		"map without key":         {"ProductFields": []any{map[string]any{"Value": "x", "Comparison": "EQUALS"}}},
		"map without value":       {"ProductFields": []any{map[string]any{"Key": "x", "Comparison": "EQUALS"}}},
		"map without comparison":  {"ProductFields": []any{map[string]any{"Key": "x", "Value": "y"}}},
		"map contains":            {"ProductFields": []any{map[string]any{"Key": "x", "Value": "y", "Comparison": "CONTAINS"}}},
		"map equals and negation": {"ProductFields": []any{map[string]any{"Key": "x", "Value": "y", "Comparison": "EQUALS"}, map[string]any{"Key": "x", "Value": "z", "Comparison": "NOT_EQUALS"}}},
	} {
		if r := e.call("POST", "/findings", map[string]any{"Filters": filters}); r.status != 400 || r.code() != "InvalidInputException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// Ten attributes and twenty values are within the documented limits.
	delete(eleven, "GeneratorId")
	eleven["Title"] = twenty[:20]
	e.ok("POST", "/findings", map[string]any{"Filters": eleven})
	// Findings of the peer Region are not returned.
	e.in("ap-northeast-1", "POST", "/accounts", map[string]any{"EnableDefaultStandards": false})
	if r := e.in("ap-northeast-1", "POST", "/findings", map[string]any{}); r.raw != `{"Findings":[]}` {
		t.Fatalf("peer Region findings = %s", r.raw)
	}
	e.in("ap-northeast-1", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("one", "ProductArn", strings.Replace(shTestProduct, "us-east-1", "ap-northeast-1", 1), "Title", "peer")}})
	if got := shFindings(e, map[string]any{"Id": eq("one")}); len(got) != 1 || got[0]["Title"] != "Open bucket" {
		t.Fatalf("the peer Region's finding replaced or joined this one: %v", got)
	}
}

func TestSecurityHubGetFindingsSortsAndPages(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	shImported(e, shFinding("a", "Confidence", 50, "Title", "m", "CreatedAt", "2026-11-03T00:00:00Z"), shFinding("b", "Title", "z", "CreatedAt", "2026-11-01T09:00:00+09:00"),
		shFinding("c", "Confidence", 5, "Title", "a", "CreatedAt", "2026-11-02T00:00:00Z"), shFinding("d", "Confidence", 100, "Title", "m", "CreatedAt", "2026-11-04T00:00:00Z"),
		shFinding("e", "Confidence", 50, "Title", "b", "CreatedAt", "2026-11-05T00:00:00Z"))
	list := func(input map[string]any) (string, string) {
		t.Helper()
		r := e.ok("POST", "/findings", input)
		token, _ := r.body["NextToken"].(string)
		return shIDs(shList(r, "Findings")), token
	}
	sorted := func(pairs ...string) []any {
		out := []any{}
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, map[string]any{"Field": pairs[i], "SortOrder": pairs[i+1]})
		}
		return out
	}
	for want, criteria := range map[string][]any{
		// A finding without the attribute follows those that have it.
		"c,a,e,d,b": sorted("Confidence", "asc"), "d,a,e,c,b": sorted("Confidence", "desc"),
		"c,e,a,d,b": sorted("Title", "asc"), "b,a,d,e,c": sorted("Title", "desc"),
		"b,c,a,d,e": sorted("CreatedAt", "asc"), "e,d,a,c,b": sorted("CreatedAt", "desc"),
		"c,e,d,a,b": sorted("Title", "asc", "Confidence", "desc"), "e,d,c,b,a": sorted("Id", "desc"),
	} {
		if got, _ := list(map[string]any{"SortCriteria": criteria}); got != want {
			t.Errorf("%v sorted %s, want %s", criteria, got, want)
		}
	}
	for _, criteria := range [][]any{sorted("Severity.Label", "asc"), sorted("ComplianceStatus", "desc"), {map[string]any{"Field": "Title"}}, {map[string]any{"SortOrder": "asc"}}} {
		e.refused(400, "InvalidInputException", "POST", "/findings", map[string]any{"SortCriteria": criteria})
	}
	// Unsorted pages follow the order of first import.
	first, token := list(map[string]any{"MaxResults": 2})
	second, token2 := list(map[string]any{"MaxResults": 2, "NextToken": token})
	third, token3 := list(map[string]any{"MaxResults": 2, "NextToken": token2})
	if first != "a,b" || second != "c,d" || third != "e" || token3 != "" {
		t.Fatalf("pages = %s | %s | %s", first, second, third)
	}
	// An exactly full last page has no token.
	if got, last := list(map[string]any{"MaxResults": 5}); got != "a,b,c,d,e" || last != "" {
		t.Fatalf("full page %s with token %q", got, last)
	}
	// A finding imported between two pages is not skipped and none is repeated.
	shImported(e, shFinding("f"))
	if again, _ := list(map[string]any{"MaxResults": 2, "NextToken": token2}); again != "e,f" {
		t.Fatalf("page after an import = %s", again)
	}
	criteria := sorted("Confidence", "desc")
	p1, t1 := list(map[string]any{"MaxResults": 2, "SortCriteria": criteria})
	p2, t2 := list(map[string]any{"MaxResults": 2, "SortCriteria": criteria, "NextToken": t1})
	p3, t3 := list(map[string]any{"MaxResults": 2, "SortCriteria": criteria, "NextToken": t2})
	if p1 != "d,a" || p2 != "e,c" || p3 != "b,f" || t3 != "" {
		t.Fatalf("sorted pages = %s | %s | %s", p1, p2, p3)
	}
	// A token is bound to the filters, the sort order and the Region.
	for _, input := range []map[string]any{
		{"NextToken": t1}, {"NextToken": token, "SortCriteria": criteria}, {"NextToken": token, "Filters": map[string]any{"Id": []any{map[string]any{"Value": "a", "Comparison": "EQUALS"}}}},
		{"NextToken": "not-a-token"}, {"NextToken": token[:31] + "g"},
	} {
		e.refused(400, "InvalidInputException", "POST", "/findings", input)
	}
	e.in("ap-northeast-1", "POST", "/accounts", map[string]any{"EnableDefaultStandards": false})
	if r := e.in("ap-northeast-1", "POST", "/findings", map[string]any{"NextToken": token}); r.status != 400 {
		t.Fatalf("a token of another Region was accepted: %s", r.raw)
	}
	e.refused(400, "InvalidInputException", "POST", "/findings", map[string]any{"MaxResults": 101})
	e.refused(400, "InvalidInputException", "POST", "/findings", map[string]any{"MaxResults": 0})
	// Without MaxResults a page holds 100 findings.
	batch := []any{}
	for i := 0; i < 100; i++ {
		batch = append(batch, shFinding(fmt.Sprintf("bulk-%03d", i)))
	}
	shImported(e, batch...)
	page := e.ok("POST", "/findings", map[string]any{})
	if len(shList(page, "Findings")) != 100 || page.body["NextToken"] == nil {
		t.Fatalf("default page holds %d findings", len(shList(page, "Findings")))
	}
	rest := e.ok("POST", "/findings", map[string]any{"NextToken": page.body["NextToken"]})
	if len(shList(rest, "Findings")) != 6 || rest.body["NextToken"] != nil {
		t.Fatalf("last page holds %d findings", len(shList(rest, "Findings")))
	}
}

func TestSecurityHubFindingsExpireOnTheEngineClock(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	start := e.now
	day := 24 * time.Hour
	// ProcessedAt is the clock; "future" was updated ten days after it.
	shImported(e, shFinding("active"), shFinding("archived", "RecordState", "ARCHIVED"),
		shFinding("future", "UpdatedAt", "2026-11-16T12:00:00.123Z"), shFinding("future-archived", "RecordState", "ARCHIVED", "UpdatedAt", "2026-11-16T12:00:00.123Z"))
	at := func(elapsed time.Duration) string {
		e.now = start.Add(elapsed)
		return shIDs(shFindings(e, nil))
	}
	for _, step := range []struct {
		elapsed time.Duration
		want    string
	}{
		{30*day - time.Millisecond, "active,archived,future,future-archived"}, {30 * day, "active,future,future-archived"},
		{40*day - time.Millisecond, "active,future,future-archived"}, {40 * day, "active,future"},
		{90*day - time.Millisecond, "active,future"}, {90 * day, "future"}, {100*day - time.Millisecond, "future"}, {100 * day, ""}, {400 * day, ""},
	} {
		if got := at(step.elapsed); got != step.want {
			t.Errorf("after %v: %q, want %q", step.elapsed, got, step.want)
		}
	}
	// An expired finding cannot be updated, and its ID starts a new finding
	// even with an older UpdatedAt.
	e.now = start.Add(90 * day)
	if u := shList(shUpdate(e, "active", "Confidence", 1), "UnprocessedFindings"); len(u) != 1 || u[0]["ErrorCode"] != "FindingNotFound" {
		t.Fatalf("update of an expired finding = %v", u)
	}
	shImported(e, shFinding("active", "UpdatedAt", "2026-01-01T00:00:00Z", "Title", "reborn"))
	reborn := shFindings(e, map[string]any{"Id": []any{map[string]any{"Value": "active", "Comparison": "EQUALS"}}})
	if len(reborn) != 1 || reborn[0]["Title"] != "reborn" || fmt.Sprint(lookupPath(reborn[0], "Workflow.Status")) != "NEW" {
		t.Fatalf("re-imported finding = %v", reborn)
	}
	// The import removed the rows that had expired.
	var rows int
	if err := e.store.Database().QueryRow("SELECT COUNT(*) FROM aws_securityhub_finding").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("%d finding rows after the import, want 2 (%v)", rows, err)
	}
	// An update by the provider renews the retention, again and again; an
	// update by the customer does not.
	e.now = start
	shImported(e, shFinding("renewed", "UpdatedAt", "2026-11-06T12:00:00.123Z"), shFinding("customer"))
	for period := 1; period <= 5; period++ {
		e.now = start.Add(time.Duration(period) * 80 * day)
		shImported(e, shFinding("renewed", "UpdatedAt", e.now.Format("2006-01-02T15:04:05.000Z")))
		if period == 1 {
			shUpdate(e, "customer", "Confidence", 5)
		}
	}
	if got := shIDs(shFindings(e, nil)); got != "renewed" {
		t.Fatalf("after five periods: %q", got)
	}
	e.now = e.now.Add(90 * day)
	if got := shIDs(shFindings(e, nil)); got != "" {
		t.Fatalf("90 days after the last update: %q", got)
	}
	// Archiving a finding shortens its retention to 30 days from the update.
	e.now = start
	shImported(e, shFinding("later-archived", "UpdatedAt", "2026-11-06T12:00:00.123Z"))
	e.now = start.Add(50 * day)
	shImported(e, shFinding("later-archived", "UpdatedAt", e.now.Format("2006-01-02T15:04:05.000Z"), "RecordState", "ARCHIVED"))
	at = func(elapsed time.Duration) string {
		e.now = start.Add(elapsed)
		return shIDs(shFindings(e, map[string]any{"Id": []any{map[string]any{"Value": "later-archived", "Comparison": "EQUALS"}}}))
	}
	if got := at(80*day - time.Millisecond); got != "later-archived" {
		t.Fatalf("archived finding before its expiry: %q", got)
	}
	if got := at(80 * day); got != "" {
		t.Fatalf("archived finding after its expiry: %q", got)
	}
}

func TestSecurityHubDisabledHubKeepsFindingsForTheDocumentedTime(t *testing.T) {
	day := 24 * time.Hour
	for _, c := range []struct {
		away time.Duration
		want string
	}{
		{30*day - time.Millisecond, "active,archived"}, {30 * day, "active"}, {90*day - time.Millisecond, "active"}, {90 * day, ""}, {500 * day, ""},
	} {
		e := newSecurityHub(t)
		e.enable(nil)
		// Far-future UpdatedAt values keep the findings' own retention out of the way.
		shImported(e, shFinding("active", "UpdatedAt", "2030-01-01T00:00:00Z"), shFinding("archived", "RecordState", "ARCHIVED", "UpdatedAt", "2030-01-01T00:00:00Z"))
		e.in("ap-northeast-1", "POST", "/accounts", map[string]any{"EnableDefaultStandards": false})
		e.in("ap-northeast-1", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("peer", "ProductArn", strings.Replace(shTestProduct, "us-east-1", "ap-northeast-1", 1), "RecordState", "ARCHIVED", "UpdatedAt", "2030-01-01T00:00:00Z")}})
		e.ok("DELETE", "/accounts", nil)
		// While the hub is disabled nothing is ingested or readable.
		if r := shImport(e, shFinding("during")); fmt.Sprint(r.body["FailedCount"]) != "1" {
			t.Fatal(r.raw)
		}
		e.refused(401, "InvalidAccessException", "POST", "/findings", map[string]any{})
		e.now = e.now.Add(c.away)
		e.enable(nil)
		if got := shIDs(shFindings(e, nil)); got != c.want {
			t.Errorf("re-enabled after %v: %q, want %q", c.away, got, c.want)
		}
		// The peer Region was never disabled and keeps its archived finding.
		if r := e.in("ap-northeast-1", "POST", "/findings", map[string]any{}); len(shList(r, "Findings")) != 1 {
			t.Errorf("after %v the peer Region lost its finding: %s", c.away, r.raw)
		}
	}
}

func TestSecurityHubFindingLimitIsCountedInTheWriteTransaction(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	tx, err := e.store.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	insert := func(region, id string, expires int64) {
		if _, err := tx.Exec("INSERT INTO aws_securityhub_finding(region,product_arn,id,updated_ms,archived,expires_ms,customer,attributes,document) VALUES(?,?,?,0,0,?,'{}','{}','{}')", region, shTestProduct, id, expires); err != nil {
			t.Fatal(err)
		}
	}
	live := e.now.Add(time.Hour).UnixMilli()
	for i := 0; i < shFindingLimit-1; i++ {
		insert("us-east-1", fmt.Sprint("live-", i), live)
	}
	// Expired findings and findings of another Region do not count.
	insert("us-east-1", "expired", e.now.UnixMilli())
	insert("ap-northeast-1", "peer", live)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// The second new finding of the batch exceeds the limit: neither is stored.
	e.refused(429, "LimitExceededException", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("n1"), shFinding("n2")}})
	shImported(e, shFinding("n1"))
	e.refused(429, "LimitExceededException", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("n2")}})
	// An update of a stored finding needs no room.
	shImported(e, shFinding("n1", "UpdatedAt", "2026-11-06T11:30:00Z", "Title", "updated"))
}

func TestSecurityHubStoredFindingDamageIsReportedNotRepaired(t *testing.T) {
	for _, damage := range []string{
		"UPDATE aws_securityhub_finding SET document='{'", "UPDATE aws_securityhub_finding SET document='null'", "UPDATE aws_securityhub_finding SET customer='['", "UPDATE aws_securityhub_finding SET customer='null'",
		"UPDATE aws_securityhub_finding SET attributes='{'", `UPDATE aws_securityhub_finding SET attributes='{"Id":"f"}'`, "UPDATE aws_securityhub_finding SET attributes='null'",
		"UPDATE aws_securityhub_hub SET tags='['", "UPDATE aws_securityhub_hub SET tags='null'",
	} {
		e := newSecurityHub(t)
		e.enable(nil)
		shImported(e, shFinding("f"))
		inject(t, e.store.Database(), damage)
		e.restart()
		state := e.dump()
		failed := 0
		for _, request := range []shOperation{
			{"", "GET", "/accounts", nil, ""}, {"", "POST", "/findings", map[string]any{}, ""},
			{"", "POST", "/findings", map[string]any{"Filters": map[string]any{"Id": []any{map[string]any{"Value": "f", "Comparison": "EQUALS"}}}}, ""},
			{"", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("f", "UpdatedAt", "2026-11-06T11:30:00Z")}}, ""},
			{"", "PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": []any{map[string]any{"Id": "f", "ProductArn": shTestProduct}}, "Confidence": 1}, ""},
		} {
			if r := e.call(request.method, request.path, request.input); r.status == 500 {
				failed++
			} else if r.status != 200 {
				t.Errorf("%s: %s %s gave %d %s", damage, request.method, request.path, r.status, r.raw)
			}
		}
		if failed == 0 || e.dump() != state {
			t.Errorf("%s: %d requests reported it; state changed: %v", damage, failed, e.dump() != state)
		}
	}
}

// The ASFF limits are stated in characters: a text of multi-byte characters
// at the limit is accepted, and one character more is refused.
func TestSecurityHubLengthsCountCharactersNotBytes(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	kanji := func(n int) string { return strings.Repeat("日", n) }
	fields := func(key, value int) map[string]any { return map[string]any{kanji(key): kanji(value)} }
	note := func(n int) map[string]any {
		return map[string]any{"Text": kanji(n), "UpdatedBy": "u", "UpdatedAt": "2026-11-06T11:00:00.000Z"}
	}
	cases := []struct {
		name      string
		at, above map[string]any
	}{
		{"Id", map[string]any{"Id": kanji(512)}, map[string]any{"Id": kanji(513)}},
		{"Title", map[string]any{"Title": kanji(256)}, map[string]any{"Title": kanji(257)}},
		{"Description", map[string]any{"Description": kanji(1024)}, map[string]any{"Description": kanji(1025)}},
		{"Note", map[string]any{"Note": note(512)}, map[string]any{"Note": note(513)}},
		{"ProductFields key", map[string]any{"ProductFields": fields(128, 1)}, map[string]any{"ProductFields": fields(129, 1)}},
		{"ProductFields value", map[string]any{"ProductFields": fields(1, 2048)}, map[string]any{"ProductFields": fields(1, 2049)}},
		{"UserDefinedFields value", map[string]any{"UserDefinedFields": fields(1, 1024)}, map[string]any{"UserDefinedFields": fields(1, 1025)}},
	}
	for i, c := range cases {
		build := func(id string, extra map[string]any) map[string]any {
			finding := shFinding(id)
			for key, value := range extra {
				finding[key] = value
			}
			return finding
		}
		shImported(e, build(fmt.Sprintf("ok-%d", i), c.at))
		r := shImport(e, build(fmt.Sprintf("over-%d", i), c.above))
		if failed := shList(r, "FailedFindings"); len(failed) != 1 || failed[0]["ErrorCode"] != "InvalidInput" {
			t.Fatalf("%s above the limit: %s", c.name, r.raw)
		}
	}
	if id := shFindings(e, nil)[0]["Id"].(string); id != kanji(512) {
		t.Fatalf("first finding %q", id)
	}
	identifier := []any{map[string]any{"Id": kanji(512), "ProductArn": shTestProduct}}
	e.ok("PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": identifier, "Note": map[string]any{"Text": kanji(512), "UpdatedBy": "u"}})
	e.refused(400, "InvalidInputException", "PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": identifier, "Note": map[string]any{"Text": kanji(513), "UpdatedBy": "u"}})
	e.ok("PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": identifier, "UserDefinedFields": fields(128, 1024)})
	e.refused(400, "InvalidInputException", "PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": identifier, "UserDefinedFields": fields(1, 1025)})
}

// GetFindings decodes only the documents of the page it returns: filters and
// sorting read the attributes column. A damaged document outside the page
// therefore does not take part in a query, and one on the page is reported.
func TestSecurityHubGetFindingsDecodesOnlyThePage(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	shImported(e, shFinding("f1", "Confidence", 10), shFinding("f2", "Confidence", 20), shFinding("f3", "Confidence", 30))
	inject(t, e.store.Database(), "UPDATE aws_securityhub_finding SET document='{' WHERE id<>'f1'")
	equals := func(value string) []any { return []any{map[string]any{"Value": value, "Comparison": "EQUALS"}} }
	for _, input := range []map[string]any{
		{"MaxResults": 1},
		{"Filters": map[string]any{"Title": equals("Title of f1")}},
		{"Filters": map[string]any{"Confidence": []any{map[string]any{"Lte": 15}}}},
		{"MaxResults": 1, "SortCriteria": []any{map[string]any{"Field": "Confidence", "SortOrder": "asc"}}},
	} {
		if got := shIDs(shList(e.ok("POST", "/findings", input), "Findings")); got != "f1" {
			t.Fatalf("%v: %s", input, got)
		}
	}
	for _, input := range []map[string]any{
		{"MaxResults": 2},
		{"MaxResults": 1, "SortCriteria": []any{map[string]any{"Field": "Confidence", "SortOrder": "desc"}}},
	} {
		if r := e.call("POST", "/findings", input); r.status != 500 {
			t.Fatalf("%v: %d %s", input, r.status, r.raw)
		}
	}
}

// Repeating a sort field cannot change the order, so a repeated criterion is
// dropped instead of being evaluated again for every comparison.
func TestSecurityHubRepeatedSortFieldKeepsTheFirstOrder(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	shImported(e, shFinding("a", "Confidence", 10, "Criticality", 2), shFinding("b", "Confidence", 10, "Criticality", 1), shFinding("c", "Confidence", 5, "Criticality", 3))
	criteria := []any{map[string]any{"Field": "Confidence", "SortOrder": "desc"}}
	for i := 0; i < 1000; i++ {
		criteria = append(criteria, map[string]any{"Field": "Confidence", "SortOrder": "asc"})
	}
	criteria = append(criteria, map[string]any{"Field": "Criticality", "SortOrder": "asc"})
	query, err := shCompile(map[string]any{"SortCriteria": criteria}, e.now)
	if err != nil || len(query.sorts) != 2 {
		t.Fatalf("sorts %v %v", query, err)
	}
	if got := shIDs(shList(e.ok("POST", "/findings", map[string]any{"SortCriteria": criteria}), "Findings")); got != "b,a,c" {
		t.Fatalf("order %s", got)
	}
}

// The key and value entries follow every write of a finding: a provider
// update and BatchUpdateFindings replace them, and expiry removes them.
func TestSecurityHubKeyValueFiltersFollowEveryWrite(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	pair := func(name, key, value string) map[string]any {
		return map[string]any{name: []any{map[string]any{"Key": key, "Value": value, "Comparison": "EQUALS"}}}
	}
	shImported(e, shFinding("f", "ProductFields", map[string]any{"rule": "a"}, "UserDefinedFields", map[string]any{"owner": "x"},
		"Resources", []any{map[string]any{"Type": "Other", "Id": "r", "Tags": map[string]any{"env": "prod"}}}))
	shImported(e, shFinding("f", "UpdatedAt", "2026-11-06T11:30:00.001Z", "ProductFields", map[string]any{"rule": "b"},
		"Resources", []any{map[string]any{"Type": "Other", "Id": "r", "Tags": map[string]any{"env": "test"}}}))
	for filter, want := range map[string]string{"rule=a": "", "rule=b": "f", "env=prod": "", "env=test": "f", "owner=x": "f"} {
		key, value, _ := strings.Cut(filter, "=")
		name := map[string]string{"rule": "ProductFields", "env": "ResourceTags", "owner": "UserDefinedFields"}[key]
		if got := shIDs(shFindings(e, pair(name, key, value))); got != want {
			t.Fatalf("%s matched %q, want %q", filter, got, want)
		}
	}
	identifier := []any{map[string]any{"Id": "f", "ProductArn": shTestProduct}}
	e.ok("PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": identifier, "UserDefinedFields": map[string]any{"owner": "y"}})
	if shIDs(shFindings(e, pair("UserDefinedFields", "owner", "y"))) != "f" || shIDs(shFindings(e, pair("UserDefinedFields", "owner", "x"))) != "" {
		t.Fatal("UserDefinedFields filter does not follow BatchUpdateFindings")
	}
	e.now = e.now.Add(91 * 24 * time.Hour)
	shImported(e, shFinding("g"))
	var rows int
	if err := e.store.Database().QueryRow("SELECT COUNT(*) FROM aws_securityhub_finding_field").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d key and value entries left after expiry: %v", rows, err)
	}
}

// Timestamps stay within the years 0001 to 9999 after rounding and after
// conversion to UTC.
func TestSecurityHubTimestampsStayWithinFourDigitYears(t *testing.T) {
	for text, ok := range map[string]bool{
		"9999-12-31T23:59:59.999Z": true, "9999-12-31T23:59:59.9994Z": true, "9999-12-31T23:59:59.9995Z": false, "9999-12-31T23:59:59.9999Z": false,
		"9999-12-31T23:00:00-05:00": false, "0001-01-01T00:00:00Z": true, "0001-01-01T00:00:00+01:00": false, "0001-01-01T00:00:00-01:00": true,
	} {
		if _, _, got := shParseTime(text); got != ok {
			t.Errorf("%s accepted %v, want %v", text, got, ok)
		}
	}
	e := newSecurityHub(t)
	e.enable(nil)
	r := shImport(e, shFinding("late", "UpdatedAt", "9999-12-31T23:59:59.9999Z"))
	if failed := shList(r, "FailedFindings"); len(failed) != 1 || failed[0]["ErrorCode"] != "InvalidInput" {
		t.Fatalf("import: %s", r.raw)
	}
}

// AssumeRolePolicyDocument follows its official pattern: tab, line feed,
// carriage return, printable ASCII and U+00A1 to U+00FF.
func TestSecurityHubAssumeRolePolicyDocumentFollowsItsPattern(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	role := func(id, document string) map[string]any {
		return shFinding(id, "Resources", []any{map[string]any{"Type": "AwsIamRole", "Id": "role",
			"Details": map[string]any{"AwsIamRole": map[string]any{"AssumeRolePolicyDocument": document}}}})
	}
	shImported(e, role("ok", "{\"Version\":\"2012-10-17\"}\t\r\n¡ÿ"))
	for _, document := range []string{"\u0001", "a\u0000", "日本", "Ā", " ", "\u007f"} {
		e.refused(400, "InvalidInputException", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("other"), role("bad", document)}})
	}
}
