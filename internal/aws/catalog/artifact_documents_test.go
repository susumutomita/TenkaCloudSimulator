package catalog

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const (
	artifactReportA = "report-AAAAAAAAAAAAAAAA"
	artifactReportB = "report-BBBBBBBBBBBBBBBB"
)

func artifactReportJSON(id string, version int, extra string) string {
	return fmt.Sprintf(`{"id":%q,"version":%d,"name":"Synthetic report %s"%s}`, id, version, id[len(id)-1:], extra)
}

func artifactAgreementJSON(n int) string {
	return fmt.Sprintf(`{"id":"customer-agreement-%016d","arn":"arn:aws:artifact::000000000000:customer-agreement/customer-agreement-%016d","name":"Synthetic agreement %d"}`, n, n, n)
}

// artifactFileJSON is a file of two full reports, three short ones and three agreements.
func artifactFileJSON() string {
	full := `,"description":"Operator-supplied synthetic report","periodStart":"2026-01-01T00:00:00Z","periodEnd":"2026-06-30T23:59:59.250Z",` +
		`"createdAt":"2026-07-01T09:30:00.125Z","lastModifiedAt":"2026-07-02T09:30:00Z","state":"PUBLISHED","series":"Synthetic","category":"Training",` +
		`"companyName":"Example Operator","productName":"Simulator","termArn":"arn:aws:artifact:us-east-1::term/term-EXAMPLE:1","acceptanceType":"EXPLICIT",` +
		`"sequenceNumber":7,"uploadState":"COMPLETE","statusMessage":"ready"`
	reports := []string{artifactReportJSON(artifactReportA, 3, full), artifactReportJSON(artifactReportB, 1, "")}
	for _, suffix := range []string{"C", "D", "E"} {
		reports = append(reports, artifactReportJSON("report-"+strings.Repeat(suffix, 16), 1, ""))
	}
	agreements := []string{`{"id":"customer-agreement-0000000000000001","arn":"arn:aws:artifact::000000000000:customer-agreement/customer-agreement-0000000000000001",` +
		`"name":"Synthetic addendum","description":"Operator-supplied","agreementArn":"arn:aws:artifact:::agreement/agreement-EXAMPLE","effectiveStart":"2026-03-04T05:06:07.008Z",` +
		`"state":"ACTIVE","type":"DEFAULT","acceptanceTerms":["I accept"],"terminateTerms":["I terminate"]}`, artifactAgreementJSON(2), artifactAgreementJSON(3)}
	return `{"reports":[` + strings.Join(reports, ",") + `],"customerAgreements":[` + strings.Join(agreements, ",") + `]}`
}

// artifactRestart builds a new engine over the same database, as a process restart does.
func artifactRestart(t *testing.T, h *harness, file string) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.Artifact = nil
	if file != "" {
		parsed, err := ParseArtifactCatalog([]byte(file))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Artifact = parsed
	}
	engine, err := New(h.db, cfg, []*Service{artifact})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func artifactHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, artifact)
	artifactRestart(t, h, artifactFileJSON())
	return h
}

func (h *harness) artifactGet(path string) reply {
	h.t.Helper()
	return h.rest("artifact", "GET", path, nil)
}

func artifactIDs(t *testing.T, r reply, member string) []string {
	t.Helper()
	expect(t, r, 200, "")
	items, ok := r.body[member].([]any)
	if !ok {
		t.Fatalf("%s is not a list: %s", member, r.raw)
	}
	ids := []string{}
	for _, item := range items {
		ids = append(ids, str(item.(map[string]any)["id"]))
	}
	return ids
}

func TestArtifactListReportsReturnsTheOperatorFileInOfficialWireShape(t *testing.T) {
	h := artifactHarness(t)
	r := h.artifactGet("/v1/report/list")
	ids := artifactIDs(t, r, "reports")
	if strings.Join(ids, ",") != "report-AAAAAAAAAAAAAAAA,report-BBBBBBBBBBBBBBBB,report-CCCCCCCCCCCCCCCC,report-DDDDDDDDDDDDDDDD,report-EEEEEEEEEEEEEEEE" {
		t.Fatalf("reports are not in file order: %v", ids)
	}
	if _, more := r.body["nextToken"]; more {
		t.Fatal("a complete list carries a nextToken")
	}
	first := r.body["reports"].([]any)[0].(map[string]any)
	want := map[string]any{"id": artifactReportA, "name": "Synthetic report A", "description": "Operator-supplied synthetic report",
		"periodStart": "2026-01-01T00:00:00.000Z", "periodEnd": "2026-06-30T23:59:59.250Z", "state": "PUBLISHED",
		"arn": "arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:3", "series": "Synthetic", "category": "Training",
		"companyName": "Example Operator", "productName": "Simulator", "acceptanceType": "EXPLICIT", "uploadState": "COMPLETE", "statusMessage": "ready"}
	if first["version"].(interface{ String() string }).String() != "3" {
		t.Fatalf("version %v", first["version"])
	}
	delete(first, "version")
	if len(first) != len(want) {
		t.Fatalf("summary members %v", first)
	}
	for name, value := range want {
		if first[name] != value {
			t.Errorf("%s = %v, want %v", name, first[name], value)
		}
	}
	second := r.body["reports"].([]any)[1].(map[string]any)
	if len(second) != 4 || second["arn"] != "arn:aws:artifact:us-east-1::report/report-BBBBBBBBBBBBBBBB:1" {
		t.Fatalf("a report gained members the file does not hold: %v", second)
	}
}

func TestArtifactGetReportMetadataFindsOnlyTheHeldVersion(t *testing.T) {
	h := artifactHarness(t)
	for _, path := range []string{"/v1/report/getMetadata?reportId=" + artifactReportA, "/v1/report/getMetadata?reportId=" + artifactReportA + "&reportVersion=3"} {
		r := h.artifactGet(path)
		expect(t, r, 200, "")
		detail := r.body["reportDetails"].(map[string]any)
		if detail["createdAt"] != "2026-07-01T09:30:00.125Z" || detail["lastModifiedAt"] != "2026-07-02T09:30:00.000Z" ||
			detail["termArn"] != "arn:aws:artifact:us-east-1::term/term-EXAMPLE:1" || fmt.Sprint(detail["sequenceNumber"]) != "7" ||
			detail["arn"] != "arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:3" || fmt.Sprint(detail["version"]) != "3" || len(detail) != 19 {
			t.Fatalf("%s: %v", path, detail)
		}
	}
	for name, path := range map[string]string{
		"another version": "/v1/report/getMetadata?reportId=" + artifactReportA + "&reportVersion=2",
		"unknown report":  "/v1/report/getMetadata?reportId=report-ZZZZZZZZZZZZZZZZ",
		"unknown version": "/v1/report/getMetadata?reportId=report-ZZZZZZZZZZZZZZZZ&reportVersion=1",
	} {
		if r := h.artifactGet(path); r.status != 404 || r.code() != "ResourceNotFoundException" {
			t.Errorf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	for name, path := range map[string]string{
		"no report id":    "/v1/report/getMetadata",
		"short report id": "/v1/report/getMetadata?reportId=report-AAAA",
		"version zero":    "/v1/report/getMetadata?reportId=" + artifactReportA + "&reportVersion=0",
		"version text":    "/v1/report/getMetadata?reportId=" + artifactReportA + "&reportVersion=latest",
	} {
		if r := h.artifactGet(path); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
}

func TestArtifactListCustomerAgreementsAddsTheAccountAndActiveState(t *testing.T) {
	h := artifactHarness(t)
	r := h.artifactGet("/v1/customer-agreement/list")
	if ids := artifactIDs(t, r, "customerAgreements"); len(ids) != 3 || ids[0] != "customer-agreement-0000000000000001" {
		t.Fatalf("agreements %v", ids)
	}
	first := r.body["customerAgreements"].([]any)[0].(map[string]any)
	if first["awsAccountId"] != "000000000000" || first["state"] != "ACTIVE" || first["effectiveStart"] != "2026-03-04T05:06:07.008Z" ||
		first["agreementArn"] != "arn:aws:artifact:::agreement/agreement-EXAMPLE" || first["type"] != "DEFAULT" ||
		fmt.Sprint(first["acceptanceTerms"]) != "[I accept]" || fmt.Sprint(first["terminateTerms"]) != "[I terminate]" || len(first) != 11 {
		t.Fatalf("agreement %v", first)
	}
	second := r.body["customerAgreements"].([]any)[1].(map[string]any)
	if second["state"] != "ACTIVE" || second["awsAccountId"] != "000000000000" || len(second) != 5 {
		t.Fatalf("an agreement without a state in the file: %v", second)
	}
}

func TestArtifactPagesCoverEveryRecordOnceAndTokensAreBound(t *testing.T) {
	h := artifactHarness(t)
	var seen []string
	path, pages := "/v1/report/list?maxResults=2", 0
	var firstToken string
	for {
		r := h.artifactGet(path)
		seen = append(seen, artifactIDs(t, r, "reports")...)
		pages++
		token := str(r.body["nextToken"])
		if token == "" {
			break
		}
		if firstToken == "" {
			firstToken = token
		}
		path = "/v1/report/list?maxResults=2&nextToken=" + token
	}
	if pages != 3 || len(seen) != 5 || seen[4] != "report-EEEEEEEEEEEEEEEE" || seen[2] != "report-CCCCCCCCCCCCCCCC" {
		t.Fatalf("pages %d: %v", pages, seen)
	}
	// A token continues with another page size.
	if ids := artifactIDs(t, h.artifactGet("/v1/report/list?maxResults=300&nextToken="+firstToken), "reports"); len(ids) != 3 || ids[0] != "report-CCCCCCCCCCCCCCCC" {
		t.Fatalf("continued page %v", ids)
	}
	agreements := h.artifactGet("/v1/customer-agreement/list?maxResults=1")
	agreementToken := str(agreements.body["nextToken"])
	if ids := artifactIDs(t, agreements, "customerAgreements"); len(ids) != 1 || agreementToken == "" {
		t.Fatalf("agreement page %v %q", ids, agreementToken)
	}
	digest := h.engine.artifact.digest
	for name, path := range map[string]string{
		"token of another operation": "/v1/report/list?nextToken=" + agreementToken,
		"report token on agreements": "/v1/customer-agreement/list?nextToken=" + firstToken,
		"garbled token":              "/v1/report/list?nextToken=" + firstToken[:31] + "g",
		"short token":                "/v1/report/list?nextToken=abc",
		"token at the start":         "/v1/report/list?nextToken=" + pageToken("ListReports", "", digest, 0),
		"token at the end":           "/v1/report/list?nextToken=" + pageToken("ListReports", "", digest, 5),
		"token past the end":         "/v1/report/list?nextToken=" + pageToken("ListReports", "", digest, 6),
		"page size zero":             "/v1/report/list?maxResults=0",
		"page size above the model":  "/v1/report/list?maxResults=301",
		"page size text":             "/v1/customer-agreement/list?maxResults=many",
		"unknown query member":       "/v1/report/list?category=Training",
	} {
		if r := h.artifactGet(path); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	if ids := artifactIDs(t, h.artifactGet("/v1/report/list?nextToken="+pageToken("ListReports", "", digest, 4)), "reports"); len(ids) != 1 {
		t.Fatalf("the last valid token returned %v", ids)
	}
	// A token does not outlive the file it was issued for.
	artifactRestart(t, h, artifactFileJSON())
	if ids := artifactIDs(t, h.artifactGet("/v1/report/list?maxResults=2&nextToken="+firstToken), "reports"); len(ids) != 2 || ids[0] != "report-CCCCCCCCCCCCCCCC" {
		t.Fatalf("a restart with the same file changed the page: %v", ids)
	}
	artifactRestart(t, h, strings.Replace(artifactFileJSON(), "Synthetic report B", "Renamed report", 1))
	expect(t, h.artifactGet("/v1/report/list?maxResults=2&nextToken="+firstToken), 400, "ValidationException")
}

func TestArtifactAuthorizesBeforeItDisclosesAReport(t *testing.T) {
	h := artifactHarness(t)
	calls := func() string {
		h.policy.mu.Lock()
		defer h.policy.mu.Unlock()
		joined := strings.Join(h.policy.calls, "\n")
		h.policy.calls = nil
		return joined
	}
	expect(t, h.artifactGet("/v1/report/list"), 200, "")
	expect(t, h.artifactGet("/v1/customer-agreement/list"), 200, "")
	expect(t, h.artifactGet("/v1/report/getMetadata?reportId="+artifactReportA), 200, "")
	expect(t, h.artifactGet("/v1/report/getMetadata?reportId="+artifactReportA+"&reportVersion=9"), 404, "")
	expect(t, h.artifactGet("/v1/report/getMetadata?reportId=report-ZZZZZZZZZZZZZZZZ"), 404, "")
	want := "simulator-admin artifact:ListReports *\nsimulator-admin artifact:ListCustomerAgreements *\n" +
		"simulator-admin artifact:GetReportMetadata arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:3\n" +
		"simulator-admin artifact:GetReportMetadata arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:9\n" +
		"simulator-admin artifact:GetReportMetadata arn:aws:artifact:us-east-1::report/report-ZZZZZZZZZZZZZZZZ:*"
	if got := calls(); got != want {
		t.Fatalf("authorization calls:\n%s", got)
	}
	// A denied caller gets the same answer for a held and an unknown report.
	h.policy.deny["artifact:GetReportMetadata"] = true
	for _, id := range []string{artifactReportA, "report-ZZZZZZZZZZZZZZZZ"} {
		r := h.artifactGet("/v1/report/getMetadata?reportId=" + id)
		if r.status != 403 || r.code() != "AccessDeniedException" || strings.Contains(r.raw, "Synthetic") || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
			t.Fatalf("%s: %d %s %s", id, r.status, r.code(), r.raw)
		}
	}
	delete(h.policy.deny, "artifact:GetReportMetadata")
	// A deny on one report ARN leaves the other report readable. The denied
	// caller is answered from the "*" ARN, like a caller of an unknown report.
	h.policy.deny["artifact:GetReportMetadata arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:3"] = true
	hidden := h.artifactGet("/v1/report/getMetadata?reportId=" + artifactReportA)
	if hidden.status != 404 || hidden.code() != "ResourceNotFoundException" || strings.Contains(hidden.raw, "Synthetic") || hidden.header.Get("X-Simulator-IAM-Decision") != "allowed" {
		t.Fatalf("a report denied at its held version: %d %s %v", hidden.status, hidden.raw, hidden.header)
	}
	expect(t, h.artifactGet("/v1/report/getMetadata?reportId="+artifactReportA+"&reportVersion=3"), 403, "AccessDeniedException")
	expect(t, h.artifactGet("/v1/report/getMetadata?reportId="+artifactReportB), 200, "")
	if got := calls(); !strings.HasSuffix(got, "report-AAAAAAAAAAAAAAAA:3\nsimulator-admin artifact:GetReportMetadata arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:*\n"+
		"simulator-admin artifact:GetReportMetadata arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:3\nsimulator-admin artifact:GetReportMetadata arn:aws:artifact:us-east-1::report/report-BBBBBBBBBBBBBBBB:1") {
		t.Fatalf("authorization calls of the hidden read:\n%s", got)
	}
	for action, path := range map[string]string{"artifact:ListReports": "/v1/report/list", "artifact:ListCustomerAgreements": "/v1/customer-agreement/list"} {
		h.policy.deny[action] = true
		if r := h.artifactGet(path); r.status != 403 || r.code() != "AccessDeniedException" || strings.Contains(r.raw, "ynthetic") {
			t.Fatalf("%s: %d %s", action, r.status, r.raw)
		}
		delete(h.policy.deny, action)
		expect(t, h.artifactGet(path), 200, "")
	}
	// Without an allowing statement the answer is an implicit deny.
	cfg := h.engine.cfg
	cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	engine, err := New(h.db, cfg, []*Service{artifact})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	for _, path := range []string{"/v1/report/list", "/v1/customer-agreement/list", "/v1/report/getMetadata?reportId=" + artifactReportA} {
		r := h.artifactGet(path)
		if r.status != 403 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" || strings.Contains(r.raw, "ynthetic") {
			t.Fatalf("%s: %d %s", path, r.status, r.raw)
		}
	}
}

// artifactGlob matches an IAM resource pattern with * and ?.
func artifactGlob(pattern, text string) bool {
	if pattern == "" {
		return text == ""
	}
	switch pattern[0] {
	case '*':
		return artifactGlob(pattern[1:], text) || text != "" && artifactGlob(pattern, text[1:])
	case '?':
		return text != "" && artifactGlob(pattern[1:], text[1:])
	}
	return text != "" && pattern[0] == text[0] && artifactGlob(pattern[1:], text[1:])
}

// artifactPolicy evaluates GetReportMetadata statements the way an identity
// policy does: an explicit deny wins, an allow is needed, patterns are globs.
func artifactPolicy(t *testing.T, h *harness, allow, deny []string) {
	t.Helper()
	const prefix = "arn:aws:artifact:us-east-1::report/"
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if action != "artifact:GetReportMetadata" {
			return "implicitDeny", nil
		}
		for _, pattern := range deny {
			if artifactGlob(prefix+pattern, resource) {
				return "explicitDeny", nil
			}
		}
		for _, pattern := range allow {
			if artifactGlob(prefix+pattern, resource) {
				return "allowed", nil
			}
		}
		return "implicitDeny", nil
	}
	engine, err := New(h.db, cfg, []*Service{artifact})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

// A caller who may not read a report gets one answer for a held report and
// for a report that is not held, with and without reportVersion.
func TestArtifactDeniedCallerCannotTellAHeldReportFromAnUnknownOne(t *testing.T) {
	h := newHarness(t, artifact)
	file := `{"reports":[` + artifactReportJSON(artifactReportA, 30, "") + `,` + artifactReportJSON(artifactReportB, 30, "") + `,` + artifactReportJSON("report-CCCCCCCCCCCCCCCC", 7, "") + `]}`
	artifactRestart(t, h, file)
	const unknown = "report-ZZZZZZZZZZZZZZZZ"
	answer := func(id, version string) string {
		t.Helper()
		path := "/v1/report/getMetadata?reportId=" + id
		if version != "" {
			path += "&reportVersion=" + version
		}
		r := h.artifactGet(path)
		if r.status != 200 && strings.Contains(r.raw, "Synthetic") {
			t.Fatalf("a refused read disclosed the report: %s", r.raw)
		}
		return fmt.Sprintf("%d %s %s %s", r.status, r.code(), r.header.Get("X-Simulator-IAM-Decision"), strings.ReplaceAll(r.raw, id, "ID"))
	}
	same := func(name, held, missing string, versions ...string) {
		t.Helper()
		for _, version := range versions {
			if a, z := answer(held, version), answer(missing, version); a != z || strings.HasPrefix(a, "200") {
				t.Errorf("%s, version %q: held %q, unknown %q", name, version, a, z)
			}
		}
	}
	// An allow whose pattern covers single-digit versions only: version 30 is
	// not readable, and the caller must not learn that the report is held.
	artifactPolicy(t, h, []string{artifactReportA + ":?", unknown + ":?"}, nil)
	same("one-character allow", artifactReportA, unknown, "", "30", "3")
	if got := answer(artifactReportA, ""); !strings.HasPrefix(got, "404 ResourceNotFoundException allowed") {
		t.Errorf("one-character allow without a version: %s", got)
	}
	// An allow on every version with a deny on the held one.
	artifactPolicy(t, h, []string{artifactReportA + ":*", unknown + ":*"}, []string{artifactReportA + ":30", unknown + ":30"})
	same("deny on the held version", artifactReportA, unknown, "", "30", "29")
	if got := answer(artifactReportA, ""); !strings.HasPrefix(got, "404 ResourceNotFoundException allowed") {
		t.Errorf("deny on the held version without a version: %s", got)
	}
	if got := answer(artifactReportA, "30"); !strings.HasPrefix(got, "403 AccessDeniedException explicitDeny") {
		t.Errorf("deny on the held version, named: %s", got)
	}
	// A third held report that no statement names is refused like an unknown one.
	same("no statement", artifactReportB, "report-YYYYYYYYYYYYYYYY", "", "30")
	if got := answer(artifactReportB, ""); !strings.HasPrefix(got, "403 AccessDeniedException implicitDeny") {
		t.Errorf("no statement: %s", got)
	}
	// A deny that covers every version, and no allow at all.
	artifactPolicy(t, h, []string{"*"}, []string{artifactReportA + ":*", unknown + ":*"})
	same("deny on every version", artifactReportA, unknown, "", "30")
	artifactPolicy(t, h, nil, nil)
	same("no allow", artifactReportA, unknown, "", "30")
	// The grant itself still works: the held version's ARN, exactly or by pattern.
	artifactPolicy(t, h, []string{artifactReportA + ":30", "report-CCCCCCCCCCCCCCCC:?"}, nil)
	for _, read := range [][2]string{{artifactReportA, ""}, {artifactReportA, "30"}, {"report-CCCCCCCCCCCCCCCC", ""}, {"report-CCCCCCCCCCCCCCCC", "7"}} {
		if got := answer(read[0], read[1]); !strings.HasPrefix(got, "200  allowed") {
			t.Errorf("an allowed read of %v: %s", read, got)
		}
	}
	// An allow on the "*" ARN alone does not grant a held version that a deny covers.
	artifactPolicy(t, h, []string{"*"}, []string{artifactReportA + ":3?"})
	if got := answer(artifactReportA, ""); !strings.HasPrefix(got, "404 ResourceNotFoundException allowed") {
		t.Errorf("deny by pattern on the held version: %s", got)
	}
}

func TestArtifactAuthorizerFailureIsAnInternalErrorWithoutDisclosure(t *testing.T) {
	h := artifactHarness(t)
	h.policy.err = fmt.Errorf("policy store unavailable")
	for _, path := range []string{"/v1/report/getMetadata?reportId=" + artifactReportA, "/v1/report/getMetadata?reportId=" + artifactReportA + "&reportVersion=3",
		"/v1/report/getMetadata?reportId=report-ZZZZZZZZZZZZZZZZ", "/v1/report/list", "/v1/customer-agreement/list"} {
		if r := h.artifactGet(path); r.status != 500 || strings.Contains(r.raw, "ynthetic") || strings.Contains(r.raw, "policy store") {
			t.Errorf("%s: %d %s", path, r.status, r.raw)
		}
	}
}

func TestArtifactDefaultPageHoldsEveryRecordOfTheLargestFile(t *testing.T) {
	h := newHarness(t, artifact)
	reports, agreements := make([]string, 300), make([]string, 300)
	for i := range reports {
		reports[i] = artifactReportJSON(fmt.Sprintf("report-%016d", i), 1, "")
		agreements[i] = artifactAgreementJSON(i)
	}
	artifactRestart(t, h, `{"reports":[`+strings.Join(reports, ",")+`],"customerAgreements":[`+strings.Join(agreements, ",")+`]}`)
	for path, member := range map[string]string{"/v1/report/list": "reports", "/v1/customer-agreement/list": "customerAgreements"} {
		r := h.artifactGet(path)
		if ids := artifactIDs(t, r, member); len(ids) != 300 || r.body["nextToken"] != nil {
			t.Fatalf("%s without maxResults returned %d records, token %v", path, len(ids), r.body["nextToken"])
		}
		limited := h.artifactGet(path + "?maxResults=299")
		if ids := artifactIDs(t, limited, member); len(ids) != 299 || str(limited.body["nextToken"]) == "" {
			t.Fatalf("%s with maxResults=299 returned %d records", path, len(ids))
		}
	}
}

func TestArtifactWithoutAFileHoldsNoDocumentAndStoresNothing(t *testing.T) {
	h := newHarness(t, artifact)
	for path, member := range map[string]string{"/v1/report/list": "reports", "/v1/customer-agreement/list": "customerAgreements"} {
		r := h.artifactGet(path)
		if ids := artifactIDs(t, r, member); len(ids) != 0 || len(r.body) != 1 {
			t.Fatalf("%s: %s", path, r.raw)
		}
	}
	expect(t, h.artifactGet("/v1/report/getMetadata?reportId="+artifactReportA), 404, "ResourceNotFoundException")
	artifactRestart(t, h, artifactFileJSON())
	expect(t, h.artifactGet("/v1/report/list"), 200, "")
	var rows int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("the operator file or a read stored %d rows: %v", rows, err)
	}
}

func TestArtifactOperationsOutsideThePinnedModelMatchNoRoute(t *testing.T) {
	h := artifactHarness(t)
	// Operations of the current API reference that the pinned model lacks
	// match no route at all.
	for _, path := range []string{"/v1/agreement/list", "/v1/report/listVersions?reportId=" + artifactReportA, "/v1/customer-agreement/get"} {
		if r := h.artifactGet(path); r.status != 404 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s: %d %s", path, r.status, r.raw)
		}
	}
	h.policy.mu.Lock()
	defer h.policy.mu.Unlock()
	if len(h.policy.calls) != 0 {
		t.Fatalf("an unimplemented operation reached authorization: %v", h.policy.calls)
	}
}

func TestArtifactIsOneGlobalScopeAndKeepsSettingsAcrossARestart(t *testing.T) {
	h := artifactHarness(t)
	tokyo := func(method, path string, body string) reply {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		sign(req, "artifact", "ap-northeast-1")
		return h.do(req)
	}
	if ids := artifactIDs(t, tokyo("GET", "/v1/report/list", ""), "reports"); len(ids) != 5 {
		t.Fatalf("reports seen from another Region: %v", ids)
	}
	detail := tokyo("GET", "/v1/report/getMetadata?reportId="+artifactReportB, "")
	expect(t, detail, 200, "")
	if arn := detail.body["reportDetails"].(map[string]any)["arn"]; arn != "arn:aws:artifact:us-east-1::report/report-BBBBBBBBBBBBBBBB:1" {
		t.Fatalf("a report ARN followed the signing Region: %v", arn)
	}
	// The stored setting is the row the generic handler has always written.
	expect(t, tokyo("PUT", "/v1/account-settings/put", `{"notificationSubscriptionStatus":"SUBSCRIBED"}`), 200, "")
	first := h.artifactGet("/v1/report/list?maxResults=1")
	artifactRestart(t, h, artifactFileJSON())
	settings := h.artifactGet("/v1/account-settings/get")
	expect(t, settings, 200, "")
	if settings.body["accountSettings"].(map[string]any)["notificationSubscriptionStatus"] != "SUBSCRIBED" {
		t.Fatalf("the setting did not survive: %s", settings.raw)
	}
	if ids := artifactIDs(t, h.artifactGet("/v1/report/list?maxResults=1&nextToken="+str(first.body["nextToken"])), "reports"); len(ids) != 1 || ids[0] != artifactReportB {
		t.Fatalf("a token issued before the restart continued at %v", ids)
	}
	// A restart without the file serves no document and keeps the setting.
	artifactRestart(t, h, "")
	if ids := artifactIDs(t, h.artifactGet("/v1/report/list"), "reports"); len(ids) != 0 {
		t.Fatalf("reports without a file: %v", ids)
	}
	expect(t, h.artifactGet("/v1/account-settings/get"), 200, "")
	expect(t, h.rest("artifact", "GET", "/v1/report/list", map[string]any{"maxResults": 1}), 400, "ValidationException")
}

func TestArtifactConcurrentReadsNeverFail(t *testing.T) {
	h := artifactHarness(t)
	h.faults = nil // Requests run at the same time.
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			path := []string{"/v1/report/list?maxResults=2", "/v1/customer-agreement/list", "/v1/report/getMetadata?reportId=" + artifactReportA}[i%3]
			req := httptest.NewRequest("GET", path, nil)
			sign(req, "artifact", "us-east-1")
			recorder := httptest.NewRecorder()
			h.engine.ServeHTTP(recorder, req)
			if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "Synthetic") {
				failures <- fmt.Sprint(path, " ", recorder.Code)
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
}

func TestArtifactDocumentsFileIsRefusedWhole(t *testing.T) {
	report := func(extra string) string {
		return `{"reports":[` + artifactReportJSON(artifactReportA, 1, extra) + `]}`
	}
	agreement := func(extra string) string {
		return `{"customerAgreements":[{"id":"customer-agreement-0000000000000001","arn":"arn:aws:artifact::000000000000:customer-agreement/x"` + extra + `}]}`
	}
	many := func(member string, n int, item func(int) string) string {
		items := make([]string, n)
		for i := range items {
			items[i] = item(i)
		}
		return `{"` + member + `":[` + strings.Join(items, ",") + `]}`
	}
	for name, file := range map[string]string{
		"not JSON":                        `{"reports":`,
		"two documents":                   `{"reports":[]}{}`,
		"trailing bracket":                `{"reports":[]}]`,
		"a list":                          `[]`,
		"number as a key":                 `{1:2}`,
		"number as a nested key":          `{"reports":[{1:2}]}`,
		"unterminated list":               `{"reports":[`,
		"unknown list":                    `{"agreements":[]}`,
		"member in another case":          `{"Reports":[]}`,
		"reports not a list":              `{"reports":{}}`,
		"duplicate list":                  `{"reports":[],"reports":[]}`,
		"duplicate member":                `{"reports":[{"id":"report-AAAAAAAAAAAAAAAA","id":"report-BBBBBBBBBBBBBBBB","version":1}]}`,
		"nested too deeply":               `{"customerAgreements":[{"id":"customer-agreement-0000000000000001","acceptanceTerms":[[["x"]]]}]}`,
		"report not an object":            `{"reports":["report-AAAAAAAAAAAAAAAA"]}`,
		"unknown report member":           report(`,"title":"x"`),
		"supplied report arn":             report(`,"arn":"arn:aws:artifact:us-east-1::report/report-AAAAAAAAAAAAAAAA:1"`),
		"deleted report":                  report(`,"deletedAt":"2026-01-01T00:00:00Z"`),
		"missing report id":               `{"reports":[{"version":1}]}`,
		"missing version":                 `{"reports":[{"id":"report-AAAAAAAAAAAAAAAA"}]}`,
		"report id pattern":               `{"reports":[{"id":"report-AAAA","version":1}]}`,
		"version zero":                    `{"reports":[{"id":"report-AAAAAAAAAAAAAAAA","version":0}]}`,
		"version text":                    `{"reports":[{"id":"report-AAAAAAAAAAAAAAAA","version":"1"}]}`,
		"unpublished report":              report(`,"state":"UNPUBLISHED"`),
		"unknown state":                   report(`,"state":"DRAFT"`),
		"unknown acceptance type":         report(`,"acceptanceType":"IMPLICIT"`),
		"unknown upload state":            report(`,"uploadState":"DONE"`),
		"report document without terms":   report(`,"reportDocument":{"text":"x"}`),
		"empty document":                  report(`,"termDocument":{"text":""},"reportDocument":{"text":"x"}`),
		"document with a content type":    report(`,"termDocument":{"text":"x","contentType":"text/html"},"reportDocument":{"text":"x"}`),
		"document that is not a PDF":      report(`,"termDocument":{"text":"x"},"reportDocument":{"pdf":"PGh0bWw+"}`),
		"name outside the pattern":        report(`,"series":"a.b"`),
		"description with a tag":          report(`,"description":"<b>"`),
		"empty category":                  report(`,"category":""`),
		"long product name":               report(`,"productName":"` + strings.Repeat("a", 257) + `"`),
		"epoch timestamp":                 report(`,"periodStart":1767225600`),
		"timestamp finer than a ms":       report(`,"periodEnd":"2026-01-01T00:00:00.0001Z"`),
		"timestamp without a zone":        report(`,"createdAt":"2026-01-01T00:00:00"`),
		"timestamp past year 9999 in UTC": report(`,"periodEnd":"9999-12-31T23:59:59-05:00"`),
		"timestamp in year 0000":          report(`,"periodStart":"0000-01-01T00:00:00Z"`),
		"timestamp before year 0001":      report(`,"createdAt":"0001-01-01T00:00:00+01:00"`),
		"agreement start past year 9999":  agreement(`,"effectiveStart":"9999-12-31T23:59:59.999-00:01"`),
		"sequence number zero":            report(`,"sequenceNumber":0`),
		"sequence number text":            report(`,"sequenceNumber":"7"`),
		"report listed twice":             `{"reports":[` + artifactReportJSON(artifactReportA, 1, "") + `,` + artifactReportJSON(artifactReportA, 2, "") + `]}`,
		"too many reports":                many("reports", 301, func(i int) string { return artifactReportJSON(fmt.Sprintf("report-%016d", i), 1, "") }),
		"too many agreements":             many("customerAgreements", 301, artifactAgreementJSON),
		"agreement not an object":         `{"customerAgreements":[1]}`,
		"agreement without an arn":        `{"customerAgreements":[{"id":"customer-agreement-0000000000000001"}]}`,
		"agreement without an id":         `{"customerAgreements":[{"arn":"arn:aws:artifact::000000000000:customer-agreement/x"}]}`,
		"agreement id pattern":            `{"customerAgreements":[{"id":"agreement-1","arn":"arn:aws:artifact::000000000000:customer-agreement/x"}]}`,
		"terminated agreement":            agreement(`,"state":"CUSTOMER_TERMINATED"`),
		"agreement end":                   agreement(`,"effectiveEnd":"2026-01-01T00:00:00Z"`),
		"organization agreement":          agreement(`,"organizationArn":"arn:aws:organizations::000000000000:organization/o-example"`),
		"supplied account":                agreement(`,"awsAccountId":"000000000000"`),
		"agreement ARN of another kind":   agreement(`,"agreementArn":"arn:aws:artifact:::report/x"`),
		"unknown agreement type":          agreement(`,"type":"SPECIAL"`),
		"eleven acceptance terms":         agreement(`,"acceptanceTerms":["1","2","3","4","5","6","7","8","9","10","11"]`),
		"agreement start as a number":     agreement(`,"effectiveStart":1`),
		"agreement id listed twice":       `{"customerAgreements":[` + artifactAgreementJSON(1) + `,` + strings.Replace(artifactAgreementJSON(1), "customer-agreement/customer", "customer-agreement/other", 1) + `]}`,
		"agreement arn listed twice":      `{"customerAgreements":[` + artifactAgreementJSON(1) + `,` + strings.Replace(artifactAgreementJSON(1), `"id":"customer-agreement-0000000000000001"`, `"id":"customer-agreement-0000000000000009"`, 1) + `]}`,
		"larger than the file limit":      `{"reports":[` + strings.Repeat(" ", artifactFileLimit) + `]}`,
	} {
		if catalog, err := ParseArtifactCatalog([]byte(file)); err == nil || catalog != nil || !strings.Contains(err.Error(), "Artifact documents file") {
			t.Errorf("%s was accepted: %v", name, err)
		}
	}
	for name, file := range map[string]string{
		"empty object": `{}`, "empty lists": `{"reports":[],"customerAgreements":[]}`, "the test file": artifactFileJSON(),
		"first and last UTC instants": `{"reports":[` + artifactReportJSON(artifactReportA, 1, `,"periodStart":"0001-01-01T00:00:00Z","periodEnd":"9999-12-31T23:59:59.999Z","createdAt":"0001-01-01T09:00:00+09:00","lastModifiedAt":"9999-12-31T18:59:59-05:00"`) + `]}`,
		"exactly the limits": `{"reports":[` + strings.TrimSuffix(strings.TrimPrefix(many("reports", 300, func(i int) string { return artifactReportJSON(fmt.Sprintf("report-%016d", i), 1, "") }), `{"reports":[`), `]}`) + `],` +
			strings.TrimPrefix(many("customerAgreements", 300, artifactAgreementJSON), `{`),
	} {
		if _, err := ParseArtifactCatalog([]byte(file)); err != nil {
			t.Errorf("%s was refused: %v", name, err)
		}
	}
	catalog, err := ParseArtifactCatalog([]byte(artifactFileJSON()))
	if err != nil || catalog.Reports() != 5 || catalog.CustomerAgreements() != 3 {
		t.Fatalf("counts %v %v", catalog, err)
	}
}

func TestArtifactCustomerAgreementARNMustBelongToTheSimulatorAccount(t *testing.T) {
	h := newHarness(t, artifact)
	for name, arn := range map[string]string{
		"another account": "arn:aws:artifact::111111111111:customer-agreement/customer-agreement-0000000000000001",
		"another kind":    "arn:aws:artifact::000000000000:agreement/customer-agreement-0000000000000001",
		"no resource":     "arn:aws:artifact::000000000000:customer-agreement/",
	} {
		catalog, err := ParseArtifactCatalog([]byte(`{"customerAgreements":[{"id":"customer-agreement-0000000000000001","arn":"` + arn + `"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		cfg := h.engine.cfg
		cfg.Artifact = catalog
		if _, err := New(h.db, cfg, []*Service{artifact}); err == nil || !strings.Contains(err.Error(), "customer-agreement/") {
			t.Errorf("%s started: %v", name, err)
		}
	}
}

func TestLoadArtifactCatalogReadsOnlyARegularBoundedFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "documents.json")
	if err := os.WriteFile(good, []byte(artifactFileJSON()), 0o600); err != nil {
		t.Fatal(err)
	}
	if catalog, err := LoadArtifactCatalog(good); err != nil || catalog.Reports() != 5 {
		t.Fatalf("load: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.json")
	if err := os.WriteFile(large, []byte(`{"reports":[`+strings.Repeat(" ", artifactFileLimit)+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"reports":[{}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "unreadable.json")
	if err := os.WriteFile(unreadable, []byte(`{}`), 0o000); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"missing": filepath.Join(dir, "none.json"), "link": link, "directory": dir, "large": large, "invalid": bad, "unreadable": unreadable} {
		if name == "unreadable" && os.Geteuid() == 0 {
			continue
		}
		if catalog, err := LoadArtifactCatalog(path); err == nil || catalog != nil || !strings.Contains(err.Error(), "Artifact documents file") {
			t.Errorf("%s was loaded: %v", name, err)
		}
	}
}
