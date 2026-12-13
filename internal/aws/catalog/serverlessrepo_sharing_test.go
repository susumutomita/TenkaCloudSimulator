package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

const sarNestedTemplate = `Transform: AWS::Serverless-2016-10-31
Resources:
  Zeta:
    Type: AWS::Serverless::Application
    Properties:
      Location:
        ApplicationId: arn:aws:serverlessrepo:us-east-1:111111111111:applications/zeta
        SemanticVersion: 2.0.0
  Alpha:
    Type: AWS::Serverless::Application
    Properties:
      Location:
        ApplicationId: arn:aws:serverlessrepo:eu-west-1:222222222222:applications/alpha
        SemanticVersion: 1.0.0-rc.1
  Again:
    Type: AWS::Serverless::Application
    Properties:
      Location:
        ApplicationId: arn:aws:serverlessrepo:us-east-1:111111111111:applications/zeta
        SemanticVersion: 2.0.0
  Packaged:
    Type: AWS::Serverless::Application
    Properties:
      Location: https://example.invalid/nested.yaml
  Fn:
    Type: AWS::Serverless::Function
`

func sarDependencyItems(t *testing.T, r reply) []string {
	t.Helper()
	items, ok := r.body["dependencies"].([]any)
	if !ok {
		t.Fatalf("dependencies %s", r.raw)
	}
	out := []string{}
	for _, item := range items {
		d := item.(map[string]any)
		if len(d) != 2 {
			t.Fatalf("dependency members %v", d)
		}
		out = append(out, str(d["applicationId"])+"@"+str(d["semanticVersion"]))
	}
	return out
}

func sarRestIn(h *harness, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "serverlessrepo", region)
	return h.do(req)
}

func TestServerlessRepositoryDependenciesComeFromTheVersionTemplate(t *testing.T) {
	h := sarHarness(t)
	// The first version nests nothing.
	r := h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); len(got) != 0 || r.body["nextToken"] != nil {
		t.Fatalf("first version %s", r.raw)
	}
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/2.0.0"), map[string]any{"templateBody": sarNestedTemplate}), 201, "")
	// Logical-ID order: Again (zeta, listed once although Zeta names it too), Alpha.
	want := []string{"arn:aws:serverlessrepo:us-east-1:111111111111:applications/zeta@2.0.0", "arn:aws:serverlessrepo:eu-west-1:222222222222:applications/alpha@1.0.0-rc.1"}
	r = h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); !reflect.DeepEqual(got, want) {
		t.Fatalf("latest version dependencies %v", got)
	}
	// SemanticVersion selects an older version; an unknown one is NotFound.
	r = h.rest("serverlessrepo", "GET", sarPath("/dependencies?semanticVersion=1.0.0"), nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); len(got) != 0 {
		t.Fatalf("1.0.0 dependencies %v", got)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies?semanticVersion=9.9.9"), nil), 404, "NotFoundException")
	// The same application in another Region does not exist.
	expect(t, sarRestIn(h, "ap-northeast-1", "GET", sarPath("/dependencies"), nil), 404, "NotFoundException")
	// An application without versions nests nothing.
	expect(t, h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "bare", "author": "a", "description": "d"}), 201, "")
	bare := "/applications/" + compute3EscapeARN("arn:aws:serverlessrepo:us-east-1:000000000000:applications/bare") + "/dependencies"
	r = h.rest("serverlessrepo", "GET", bare, nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); len(got) != 0 {
		t.Fatalf("bare dependencies %v", got)
	}
	expect(t, h.rest("serverlessrepo", "GET", bare+"?semanticVersion=1.0.0", nil), 404, "NotFoundException")
	expect(t, h.rest("serverlessrepo", "GET", "/applications/"+compute3EscapeARN(sarApp+"x")+"/dependencies", nil), 404, "NotFoundException")
}

func TestServerlessRepositoryDependencyPagesFollowTheirToken(t *testing.T) {
	h := sarHarness(t)
	var resources strings.Builder
	for i := range 3 {
		fmt.Fprintf(&resources, `"N%d":{"Type":"AWS::Serverless::Application","Properties":{"Location":{"ApplicationId":"arn:aws:serverlessrepo:us-east-1:111111111111:applications/n%d","SemanticVersion":"1.0.%d"}}},`, i, i, i)
	}
	template := `{"Resources":{` + strings.TrimSuffix(resources.String(), ",") + `}}`
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/2.0.0"), map[string]any{"templateBody": template}), 201, "")
	var seen []string
	path := sarPath("/dependencies?maxItems=1")
	var token string
	for page := 0; ; page++ {
		r := h.rest("serverlessrepo", "GET", path, nil)
		expect(t, r, 200, "")
		got := sarDependencyItems(t, r)
		if len(got) != 1 {
			t.Fatalf("page %d %v", page, got)
		}
		seen = append(seen, got...)
		next, _ := r.body["nextToken"].(string)
		if next == "" {
			break
		}
		token = next
		path = sarPath("/dependencies?maxItems=1&nextToken=" + next)
	}
	if len(seen) != 3 || !strings.HasSuffix(seen[0], "/n0@1.0.0") || !strings.HasSuffix(seen[2], "/n2@1.0.2") {
		t.Fatalf("pages %v", seen)
	}
	// The token belongs to version 2.0.0 of this application in this Region.
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies?semanticVersion=1.0.0&nextToken="+token), nil), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies?nextToken=0000000000000000000000000000000a"), nil), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/3.0.0"), map[string]any{"templateBody": template}), 201, "")
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies?nextToken="+token), nil), 400, "BadRequestException")
	r := h.rest("serverlessrepo", "GET", sarPath("/dependencies?semanticVersion=2.0.0&maxItems=2&nextToken="+token), nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); len(got) != 1 || r.body["nextToken"] != nil {
		t.Fatalf("resumed page %v", r.raw)
	}
	for _, bad := range []string{"0", "101"} {
		expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies?maxItems="+bad), nil), 400, "BadRequestException")
	}
}

func TestServerlessRepositoryUnreadableNestedLocationsAreRefused(t *testing.T) {
	h := sarHarness(t)
	count := func() (n int) {
		if err := h.db.QueryRow("SELECT count(*) FROM aws_sar_versions").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := count()
	nested := func(properties string) string {
		return `{"Resources":{"N":{"Type":"AWS::Serverless::Application"` + properties + `}}}`
	}
	location := func(body string) string { return nested(`,"Properties":{"Location":` + body + `}`) }
	arn := `"arn:aws:serverlessrepo:us-east-1:111111111111:applications/n"`
	cases := map[string]string{
		"no properties":      nested(""),
		"no location":        nested(`,"Properties":{}`),
		"number location":    location(`5`),
		"list location":      location(`[` + arn + `]`),
		"intrinsic location": "Resources:\n  N:\n    Type: AWS::Serverless::Application\n    Properties:\n      Location: !FindInMap [M, K, V]\n",
		"fn mapping":         location(`{"Fn::If":["C",{},{}]}`),
		"extra member":       location(`{"ApplicationId":` + arn + `,"SemanticVersion":"1.0.0","Other":"x"}`),
		"missing version":    location(`{"ApplicationId":` + arn + `,"Other":"x"}`),
		"not an arn":         location(`{"ApplicationId":"n","SemanticVersion":"1.0.0"}`),
		"other service arn":  location(`{"ApplicationId":"arn:aws:lambda:us-east-1:111111111111:applications/n","SemanticVersion":"1.0.0"}`),
		"short account":      location(`{"ApplicationId":"arn:aws:serverlessrepo:us-east-1:11111111111:applications/n","SemanticVersion":"1.0.0"}`),
		"bad name":           location(`{"ApplicationId":"arn:aws:serverlessrepo:us-east-1:111111111111:applications/a_b","SemanticVersion":"1.0.0"}`),
		"intrinsic arn":      "Resources:\n  N:\n    Type: AWS::Serverless::Application\n    Properties:\n      Location:\n        ApplicationId: !Ref App\n        SemanticVersion: 1.0.0\n",
		"empty version":      location(`{"ApplicationId":` + arn + `,"SemanticVersion":""}`),
		"control version":    location(`{"ApplicationId":` + arn + `,"SemanticVersion":"1.0.0\u0007"}`),
		"long version":       location(`{"ApplicationId":` + arn + `,"SemanticVersion":"` + strings.Repeat("1", 256) + `"}`),
		"mapping version":    location(`{"ApplicationId":` + arn + `,"SemanticVersion":{"a":1}}`),
	}
	for name, template := range cases {
		r := h.rest("serverlessrepo", "PUT", sarPath("/versions/5.0.0"), map[string]any{"templateBody": template})
		expect(t, r, 400, "BadRequestException")
		if !strings.Contains(r.raw, "nested application N") {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	if count() != before {
		t.Fatal("a refused version was stored")
	}
	// The longest accepted version and an ARN of another partition are listed as written.
	long := strings.Repeat("1", 255)
	template := location(`{"ApplicationId":"arn:aws-cn:serverlessrepo:cn-north-1:111111111111:applications/n","SemanticVersion":"` + long + `"}`)
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/5.0.0"), map[string]any{"templateBody": template}), 201, "")
	r := h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); len(got) != 1 || got[0] != "arn:aws-cn:serverlessrepo:cn-north-1:111111111111:applications/n@"+long {
		t.Fatalf("dependencies %v", got)
	}
}

func TestServerlessRepositoryVersionsOfTheEarlierReleaseRefuseDependencies(t *testing.T) {
	h := newHarness(t, serverlessRepo)
	expect(t, h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "versioned", "author": "a", "description": "d"}), 201, "")
	// The version table exactly as the earlier release created and wrote it.
	for _, statement := range []string{
		"DROP TABLE aws_sar_versions",
		`CREATE TABLE aws_sar_versions(
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	application TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	semver TEXT NOT NULL,
	created TEXT NOT NULL,
	source_code_url TEXT,
	parameters TEXT NOT NULL,
	capabilities TEXT NOT NULL,
	UNIQUE(application, semver))`,
		`INSERT INTO aws_sar_versions(application, semver, created, source_code_url, parameters, capabilities) VALUES('` + sarApp + `','1.0.0','2026-11-06T12:00:00.123Z','https://example.invalid/s','[]','["CAPABILITY_AUTO_EXPAND"]')`,
	} {
		if _, err := h.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	restarted, err := New(h.db, h.engine.cfg, []*Service{serverlessRepo})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	got := h.rest("serverlessrepo", "GET", sarPath(""), nil)
	expect(t, got, 200, "")
	if v := got.body["version"].(map[string]any); v["semanticVersion"] != "1.0.0" || v["sourceCodeUrl"] != "https://example.invalid/s" {
		t.Fatalf("old version %v", v)
	}
	r := h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil)
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "earlier release") {
		t.Fatalf("refusal %s", r.raw)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/versions"), nil), 200, "")
	// A second restart keeps the migrated table as it is.
	if h.engine, err = New(h.db, h.engine.cfg, []*Service{serverlessRepo}); err != nil {
		t.Fatal(err)
	}
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/2.0.0"), map[string]any{"templateBody": sarNestedTemplate}), 201, "")
	r = h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); len(got) != 2 {
		t.Fatalf("new version dependencies %v", got)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies?semanticVersion=1.0.0"), nil), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "DELETE", sarPath(""), nil), 204, "")
}

func TestServerlessRepositoryDamagedDependenciesAreReported(t *testing.T) {
	h := sarHarness(t)
	inject(t, h.db, "UPDATE aws_sar_versions SET dependencies='{' WHERE semver='1.0.0'")
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil), 500, "")
	var stored string
	if err := h.db.QueryRow("SELECT dependencies FROM aws_sar_versions WHERE semver='1.0.0'").Scan(&stored); err != nil || stored != "{" {
		t.Fatalf("damaged row changed: %q %v", stored, err)
	}
}

// sarOrganization creates the team's organization, managed by the team's own
// account, and returns its ID.
func sarOrganization(t *testing.T, h *harness) (*organizations.Store, string) {
	t.Helper()
	org, err := organizations.New(h.db, h.engine.cfg.Account, nil, func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	out, code, err := org.Invoke(t.Context(), "management", "us-east-1", "CreateOrganization", nil)
	if err != nil {
		t.Fatalf("CreateOrganization: %s %v", code, err)
	}
	return org, out["Organization"].(map[string]any)["Id"].(string)
}

func sarPolicy(t *testing.T, h *harness) []any {
	t.Helper()
	r := h.rest("serverlessrepo", "GET", sarPath("/policy"), nil)
	expect(t, r, 200, "")
	statements, _ := r.body["statements"].([]any)
	return statements
}

func sarUnshareCall(h *harness, org string) reply {
	h.t.Helper()
	return h.rest("serverlessrepo", "POST", sarPath("/unshare"), map[string]any{"organizationId": org})
}

func sarCount(t *testing.T, db *sql.DB, query string, args ...any) (n int) {
	t.Helper()
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return
}

func sarOrgPolicy(orgs ...any) map[string]any {
	return map[string]any{"statements": []any{map[string]any{"statementId": "org", "principals": []any{"*"}, "principalOrgIDs": orgs, "actions": []any{"Deploy", "UnshareApplication"}}}}
}

func TestServerlessRepositoryUnshareRemovesTheOrganizationAndForbidsResharing(t *testing.T) {
	h := sarHarness(t)
	_, org := sarOrganization(t, h)
	const other = "o-zzzzzzzzzz"
	// Without a policy the application is not shared with the organization.
	expect(t, sarUnshareCall(h, org), 404, "NotFoundException")
	policy := map[string]any{"statements": []any{
		map[string]any{"statementId": "org", "principals": []any{"*"}, "principalOrgIDs": []any{org}, "actions": []any{"Deploy", "UnshareApplication"}},
		map[string]any{"statementId": "both", "principals": []any{"111111111111"}, "principalOrgIDs": []any{org, other}, "actions": []any{"Deploy"}},
		map[string]any{"statementId": "account", "principals": []any{"222222222222"}, "actions": []any{"GetApplication"}},
	}}
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), policy), 200, "")
	// An organization the team's account does not manage is refused.
	r := sarUnshareCall(h, other)
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "management account") || len(sarPolicy(t, h)) != 3 {
		t.Fatalf("refusal %s", r.raw)
	}
	expect(t, sarUnshareCall(h, org), 204, "")
	want := []any{
		map[string]any{"statementId": "both", "principals": []any{"111111111111"}, "principalOrgIDs": []any{other}, "actions": []any{"Deploy"}},
		map[string]any{"statementId": "account", "principals": []any{"222222222222"}, "actions": []any{"GetApplication"}},
	}
	if got := sarPolicy(t, h); !reflect.DeepEqual(got, want) {
		t.Fatalf("policy after unshare %v", got)
	}
	// No statement names the organization any more.
	expect(t, sarUnshareCall(h, org), 404, "NotFoundException")
	// The application cannot be shared with that organization again.
	r = h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(other, org))
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "cannot be shared with it again") || !reflect.DeepEqual(sarPolicy(t, h), want) {
		t.Fatalf("reshare %s", r.raw)
	}
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(other)), 200, "")
	if n := sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared WHERE application=? AND org=?", sarApp, org); n != 1 {
		t.Fatalf("unshared records %d", n)
	}
	// The record survives a restart and is deleted with the application.
	restarted, err := New(h.db, h.engine.cfg, []*Service{serverlessRepo})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org)), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "DELETE", sarPath(""), nil), 204, "")
	if n := sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared"); n != 0 {
		t.Fatalf("unshared records after delete %d", n)
	}
}

func TestServerlessRepositoryUnshareIsLimitedToTheManagementAccount(t *testing.T) {
	h := sarHarness(t)
	org, err := organizations.New(h.db, h.engine.cfg.Account, nil, func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	const named = "o-abcdefghij"
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(named)), 200, "")
	// The team's account belongs to no organization yet.
	expect(t, sarUnshareCall(h, named), 400, "BadRequestException")
	out, code, err := org.Invoke(t.Context(), "management", "us-east-1", "CreateOrganization", nil)
	if err != nil {
		t.Fatalf("CreateOrganization: %s %v", code, err)
	}
	id := out["Organization"].(map[string]any)["Id"].(string)
	// It manages its own organization, not the one the policy names.
	expect(t, sarUnshareCall(h, named), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(named, id)), 200, "")
	// After the organization is deleted the account manages none.
	if _, code, err := org.Invoke(t.Context(), "management", "us-east-1", "DeleteOrganization", nil); err != nil {
		t.Fatalf("DeleteOrganization: %s %v", code, err)
	}
	expect(t, sarUnshareCall(h, id), 400, "BadRequestException")
	if got := sarPolicy(t, h); !reflect.DeepEqual(got, sarOrgPolicy(named, id)["statements"]) {
		t.Fatalf("policy changed %v", got)
	}
	if n := sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared"); n != 0 {
		t.Fatalf("unshared records %d", n)
	}
}

func TestServerlessRepositoryUnshareValidatesBeforeAuthorization(t *testing.T) {
	h := sarHarness(t)
	h.policy.calls = nil
	for _, org := range []string{"", "o-abcdefghi", "o-ABCDEFGHIJ", "x-abcdefghij", "o-" + strings.Repeat("a", 33), "o-abcdefghij\n"} {
		expect(t, sarUnshareCall(h, org), 400, "BadRequestException")
	}
	expect(t, h.rest("serverlessrepo", "POST", sarPath("/unshare"), map[string]any{}), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "POST", "/applications/versioned/unshare", map[string]any{"organizationId": "o-abcdefghij"}), 400, "BadRequestException")
	if len(h.policy.calls) != 0 {
		t.Fatalf("refused input was authorized: %v", h.policy.calls)
	}
	// The longest documented ID passes validation and then needs its management account.
	sarOrganization(t, h)
	r := sarUnshareCall(h, "o-"+strings.Repeat("a", 32))
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "management account") {
		t.Fatalf("refusal %s", r.raw)
	}
}

func TestServerlessRepositorySharingOperationsAuthorizeTheApplication(t *testing.T) {
	h := sarHarness(t)
	_, org := sarOrganization(t, h)
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org)), 200, "")
	type evaluation struct{ action, resource string }
	var seen []evaluation
	decision := map[string]string{}
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		seen = append(seen, evaluation{action, resource})
		if d, ok := decision[action]; ok {
			return d, nil
		}
		return "allowed", nil
	}
	calls := map[string]func() reply{
		"serverlessrepo:UnshareApplication":          func() reply { return sarUnshareCall(h, org) },
		"serverlessrepo:ListApplicationDependencies": func() reply { return h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil) },
	}
	for _, action := range []string{"serverlessrepo:ListApplicationDependencies", "serverlessrepo:UnshareApplication"} {
		call := calls[action]
		for _, d := range []string{"denied", "explicit-deny"} {
			decision[action], seen = d, nil
			expect(t, call(), 403, "AccessDeniedException")
			if want := []evaluation{{action, sarApp}}; !reflect.DeepEqual(seen, want) {
				t.Fatalf("%s %s evaluations %v", action, d, seen)
			}
			if len(sarPolicy(t, h)) != 1 || sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared") != 0 {
				t.Fatalf("%s %s changed state", action, d)
			}
		}
		delete(decision, action)
		// A denied caller learns nothing about an application that does not exist.
		decision[action] = "denied"
		missing := "/applications/" + compute3EscapeARN(sarApp+"x")
		if action == "serverlessrepo:UnshareApplication" {
			expect(t, h.rest("serverlessrepo", "POST", missing+"/unshare", map[string]any{"organizationId": org}), 403, "AccessDeniedException")
		} else {
			expect(t, h.rest("serverlessrepo", "GET", missing+"/dependencies", nil), 403, "AccessDeniedException")
		}
		delete(decision, action)
		seen = nil
		r := call()
		if r.status >= 300 {
			t.Fatalf("%s allowed: %d %s", action, r.status, r.raw)
		}
		if want := []evaluation{{action, sarApp}}; !reflect.DeepEqual(seen, want) {
			t.Fatalf("%s allowed evaluations %v", action, seen)
		}
	}
	if sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared") != 1 {
		t.Fatal("the allowed unshare was not recorded")
	}
}

func TestServerlessRepositoryUnshareOfAReplacedApplicationIsNotFound(t *testing.T) {
	h := sarHarness(t)
	_, org := sarOrganization(t, h)
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org)), 200, "")
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "serverlessrepo:UnshareApplication" {
			// The application is deleted and created again after the lookup.
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET seq=seq+1000 WHERE arn=?", sarApp); err != nil {
				return "", err
			}
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	expect(t, sarUnshareCall(h, org), 404, "NotFoundException")
	if len(sarPolicy(t, h)) != 1 || sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared") != 0 {
		t.Fatal("an unshare of a replaced application changed state")
	}
}

func TestServerlessRepositoryCancelledWritesCommitNothing(t *testing.T) {
	h := sarHarness(t)
	_, org := sarOrganization(t, h)
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org)), 200, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.engine.cfg.Authorize = func(c context.Context, principal, action, resource string) (string, error) {
		cancel() // the client goes away after authorization
		return h.policy.authorize(c, principal, action, resource)
	}
	send := func(method, path string, input any) reply {
		data, _ := json.Marshal(input)
		req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
		sign(req, "serverlessrepo", "us-east-1")
		return h.do(req)
	}
	if r := send("POST", sarPath("/unshare"), map[string]any{"organizationId": org}); r.status < 400 {
		t.Fatalf("cancelled unshare answered %d", r.status)
	}
	if r := send("PUT", sarPath("/versions/2.0.0"), map[string]any{"templateBody": sarNestedTemplate}); r.status < 400 {
		t.Fatalf("cancelled version answered %d", r.status)
	}
	if len(sarPolicy(t, h)) != 1 || sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared") != 0 || sarCount(t, h.db, "SELECT count(*) FROM aws_sar_versions") != 1 {
		t.Fatal("a cancelled request committed")
	}
}

func TestServerlessRepositoryConcurrentSharingWritesNeverFail(t *testing.T) {
	h := sarHarness(t)
	_, org := sarOrganization(t, h)
	const other = "o-zzzzzzzzzz"
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org, other)), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 32)
	for i := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r reply
			switch i % 3 {
			case 0:
				r = sarUnshareCall(h, org)
			case 1:
				r = h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(other))
			default:
				r = h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil)
			}
			// The engine's generation check refuses a write that lost a race with
			// HTTP 400 and asks for a retry; nothing may answer 500.
			raced := r.status == 400 && strings.Contains(r.raw, "changed concurrently")
			if r.status >= 400 && r.status != 404 && !raced {
				t.Errorf("concurrent call %d: %d %s", i%3, r.status, r.raw)
			}
			statuses <- r.status
		}()
	}
	wg.Wait()
	close(statuses)
	unshared := 0
	for status := range statuses {
		switch status {
		case 204:
			unshared++
		case 200, 400, 404:
		default:
			t.Fatalf("concurrent sharing write answered %d", status)
		}
	}
	if unshared > 1 {
		t.Fatalf("%d unshares succeeded", unshared)
	}
}

func TestServerlessRepositoryUnshareStorageFaults(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	for label, mode := range map[string]faultMode{"atomic": faultAtomic, "recover": faultRecover} {
		t.Run(label, func(t *testing.T) {
			sweepFaultsMode(t, mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{serverlessRepo})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				expect(t, h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "versioned", "author": "a", "description": "d"}), 201, "")
				_, org := sarOrganization(t, h)
				expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org)), 200, "")
				return func(context.Context) error {
					r := sarUnshareCall(h, org)
					if r.status == 204 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%d", r.status)
				}
			})
		})
	}
}

func TestServerlessRepositoryDamagedPoliciesAreReportedByUnshare(t *testing.T) {
	for name, damage := range map[string]string{
		"statements":   `json_set(document, '$.Statements', 'x')`,
		"statement":    `json_set(document, '$.Statements', json_array('x'))`,
		"organization": `json_set(document, '$.Statements[0].PrincipalOrgIDs', 'x')`,
	} {
		t.Run(name, func(t *testing.T) {
			h := sarHarness(t)
			_, org := sarOrganization(t, h)
			expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org)), 200, "")
			inject(t, h.db, "UPDATE aws_catalog_resources SET document="+damage+" WHERE arn='"+sarApp+"/policy'")
			var before string
			if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", sarApp+"/policy").Scan(&before); err != nil {
				t.Fatal(err)
			}
			expect(t, sarUnshareCall(h, org), 500, "")
			var after string
			if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", sarApp+"/policy").Scan(&after); err != nil || after != before {
				t.Fatalf("damaged policy changed: %v", err)
			}
			if sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared") != 0 {
				t.Fatal("unshare recorded for a damaged policy")
			}
		})
	}
}

func TestServerlessRepositoryUnshareRefusesAMemberAccount(t *testing.T) {
	h := sarHarness(t)
	if _, err := organizations.New(h.db, h.engine.cfg.Account, nil, func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The team's account joined an organization that another account manages.
	const org = "o-memberorg01"
	at := h.now.UnixMilli()
	for _, statement := range []string{
		fmt.Sprintf("INSERT INTO aws_org_accounts(id,generation,created) VALUES('%s','g1',%d)", h.engine.cfg.Account, at),
		fmt.Sprintf("INSERT INTO aws_org_events(org,root,management,account,parent,event,at) VALUES('%s','r-root','111111111111','%s','r-root','JOIN',%d)", org, h.engine.cfg.Account, at),
	} {
		inject(t, h.db, statement)
	}
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/policy"), sarOrgPolicy(org)), 200, "")
	r := sarUnshareCall(h, org)
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "management account") || len(sarPolicy(t, h)) != 1 || sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared") != 0 {
		t.Fatalf("a member account unshared: %s", r.raw)
	}
}

func TestServerlessRepositoryForgedDependencyTokenIsRefused(t *testing.T) {
	h := sarHarness(t)
	var id int64
	var seq int64
	if err := h.db.QueryRow("SELECT v.id, a.seq FROM aws_sar_versions v JOIN aws_catalog_resources a ON a.arn=v.application").Scan(&id, &seq); err != nil {
		t.Fatal(err)
	}
	// A token with the right digest and a position past the end of the list.
	scope := fmt.Sprintf("%s\x00%d\x00%d", sarApp, seq, id)
	forged := pageToken("ListApplicationDependencies", "us-east-1", scope, 99)
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies?nextToken="+forged), nil), 400, "BadRequestException")
	end := pageToken("ListApplicationDependencies", "us-east-1", scope, 0)
	r := h.rest("serverlessrepo", "GET", sarPath("/dependencies?nextToken="+end), nil)
	expect(t, r, 200, "")
	if got := sarDependencyItems(t, r); len(got) != 0 {
		t.Fatalf("dependencies %v", got)
	}
}

func TestServerlessRepositoryDependenciesOfAnApplicationDeletedMeanwhileAreNotFound(t *testing.T) {
	h := sarHarness(t)
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "serverlessrepo:ListApplicationDependencies" {
			// A DeleteApplication commits after the lookup found the application.
			if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE arn=?", sarApp); err != nil {
				return "", err
			}
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/dependencies"), nil), 404, "NotFoundException")
}

func TestServerlessRepositoryUnshareOfAnUnknownApplicationIsNotFound(t *testing.T) {
	h := sarHarness(t)
	_, org := sarOrganization(t, h)
	r := h.rest("serverlessrepo", "POST", "/applications/"+compute3EscapeARN(sarApp+"x")+"/unshare", map[string]any{"organizationId": org})
	expect(t, r, 404, "NotFoundException")
	if sarCount(t, h.db, "SELECT count(*) FROM aws_sar_unshared") != 0 {
		t.Fatal("an unshare of an unknown application was recorded")
	}
}
