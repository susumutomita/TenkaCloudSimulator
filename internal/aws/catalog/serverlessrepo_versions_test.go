package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

const sarApp = "arn:aws:serverlessrepo:us-east-1:000000000000:applications/versioned"

const sarTemplateYAML = `AWSTemplateFormatVersion: '2010-09-09'
Transform: AWS::Serverless-2016-10-31
Parameters:
  Stage:
    Type: String
    Default: dev
    Description: stage name
    AllowedValues: [dev, prod]
    MinLength: 2
    NoEcho: false
  Unused:
    Type: Number
    MaxValue: 10
Resources:
  Fn:
    Type: AWS::Serverless::Function
    Properties:
      FunctionName: !Sub "app-${Stage}"
  Role:
    Type: AWS::IAM::Role
    Properties:
      RoleName: fixed
      Tag: {Ref: Stage}
  Pol:
    Type: AWS::SQS::QueuePolicy
`

func sarHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, serverlessRepo)
	body := map[string]any{"name": "versioned", "author": "alice-dev", "description": "d", "semanticVersion": "1.0.0", "templateBody": sarTemplateYAML, "sourceCodeUrl": "https://example.invalid/src"}
	r := h.rest("serverlessrepo", "POST", "/applications", body)
	expect(t, r, 201, "")
	v, _ := r.body["version"].(map[string]any)
	if v == nil || v["semanticVersion"] != "1.0.0" || v["applicationId"] != sarApp || v["sourceCodeUrl"] != "https://example.invalid/src" {
		t.Fatalf("created version %v", r.body)
	}
	return h
}

func sarPath(suffix string) string { return "/applications/" + compute3EscapeARN(sarApp) + suffix }

func TestServerlessRepositoryVersionDerivesParametersAndCapabilities(t *testing.T) {
	h := sarHarness(t)
	got := h.rest("serverlessrepo", "GET", sarPath(""), nil)
	expect(t, got, 200, "")
	v := got.body["version"].(map[string]any)
	if fmt.Sprint(v["requiredCapabilities"]) != "[CAPABILITY_NAMED_IAM CAPABILITY_RESOURCE_POLICY]" {
		t.Fatalf("capabilities %v", v["requiredCapabilities"])
	}
	params := v["parameterDefinitions"].([]any)
	stage, unused := params[0].(map[string]any), params[1].(map[string]any)
	if stage["name"] != "Stage" || stage["type"] != "String" || stage["defaultValue"] != "dev" || fmt.Sprint(stage["allowedValues"]) != "[dev prod]" ||
		fmt.Sprint(stage["referencedByResources"]) != "[Fn Role]" || stage["noEcho"] != false || fmt.Sprint(stage["minLength"]) != "2" {
		t.Fatalf("Stage %v", stage)
	}
	if unused["name"] != "Unused" || fmt.Sprint(unused["referencedByResources"]) != "[]" || fmt.Sprint(unused["maxValue"]) != "10" {
		t.Fatalf("Unused %v", unused)
	}
	if _, has := v["templateUrl"]; has {
		t.Fatal("the simulator serves no template URL")
	}
	json := h.rest("serverlessrepo", "PUT", sarPath("/versions/2.0.0-beta.1"), map[string]any{"templateBody": `{"Resources":{"A":{"Type":"AWS::IAM::Role"},"N":{"Type":"AWS::Serverless::Application","Properties":{"Location":"https://example.invalid/t.yaml"}}}}`})
	expect(t, json, 201, "")
	if fmt.Sprint(json.body["requiredCapabilities"]) != "[CAPABILITY_AUTO_EXPAND CAPABILITY_IAM]" || json.body["semanticVersion"] != "2.0.0-beta.1" {
		t.Fatalf("json version %v", json.body)
	}
	latest := h.rest("serverlessrepo", "GET", sarPath(""), nil).body["version"].(map[string]any)
	if latest["semanticVersion"] != "2.0.0-beta.1" {
		t.Fatalf("latest %v", latest)
	}
	old := h.rest("serverlessrepo", "GET", sarPath("?semanticVersion=1.0.0"), nil).body["version"].(map[string]any)
	if old["semanticVersion"] != "1.0.0" {
		t.Fatalf("pinned %v", old)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("?semanticVersion=9.9.9"), nil), 404, "NotFoundException")
	updated := h.rest("serverlessrepo", "PATCH", sarPath(""), map[string]any{"description": "new"})
	expect(t, updated, 200, "")
	if updated.body["version"].(map[string]any)["semanticVersion"] != "2.0.0-beta.1" {
		t.Fatalf("update %v", updated.body)
	}
}

func TestServerlessRepositoryRefusedVersionsChangeNothing(t *testing.T) {
	h := sarHarness(t)
	count := func() (n int) {
		if err := h.db.QueryRow("SELECT count(*) FROM aws_sar_versions").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	apps := func() (n int) {
		if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='serverlessrepo'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	versions, rows := count(), apps()
	ok := `{"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`
	cases := map[string]map[string]any{
		"duplicate":        {"v": "1.0.0", "t": ok},
		"build metadata":   {"v": "1.1.0+b", "t": ok},
		"leading zero":     {"v": "01.0.0", "t": ok},
		"two parts":        {"v": "1.0", "t": ok},
		"long":             {"v": "1.0.0-" + strings.Repeat("a", 260), "t": ok},
		"empty body":       {"v": "3.0.0", "t": ""},
		"bom":              {"v": "3.0.0", "t": "\xef\xbb\xbf" + ok},
		"text before root": {"v": "3.0.0", "t": "note\n" + ok},
		"two documents":    {"v": "3.0.0", "t": ok + "\n---\n" + ok},
		"no resources":     {"v": "3.0.0", "t": `{"Resources":{}}`},
		"unknown section":  {"v": "3.0.0", "t": `{"Bogus":1,"Resources":{"A":{"Type":"X"}}}`},
		"duplicate key":    {"v": "3.0.0", "t": `{"Resources":{"A":{"Type":"X"},"A":{"Type":"Y"}}}`},
		"no type":          {"v": "3.0.0", "t": `{"Resources":{"A":{}}}`},
		"anchor":           {"v": "3.0.0", "t": "Resources:\n  A: &a\n    Type: X\n  B: *a\n"},
		"parameter type":   {"v": "3.0.0", "t": `{"Parameters":{"P":{"Type":"AWS::EC2::KeyPair::KeyName"}},"Resources":{"A":{"Type":"X"}}}`},
		"parameter attr":   {"v": "3.0.0", "t": `{"Parameters":{"P":{"Type":"String","Bogus":1}},"Resources":{"A":{"Type":"X"}}}`},
		"fraction bound":   {"v": "3.0.0", "t": `{"Parameters":{"P":{"Type":"Number","MaxValue":1.5}},"Resources":{"A":{"Type":"X"}}}`},
		"too large":        {"v": "3.0.0", "t": `{"Description":"` + strings.Repeat("x", sarTemplateBytes) + `","Resources":{"A":{"Type":"X"}}}`},
	}
	for name, c := range cases {
		r := h.rest("serverlessrepo", "PUT", sarPath("/versions/"+fmt.Sprint(c["v"])), map[string]any{"templateBody": c["t"]})
		want, code := 400, "BadRequestException"
		if name == "duplicate" {
			want, code = 409, "ConflictException"
		}
		if r.status != want || r.code() != code {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
		// The same body at application creation must leave no application behind.
		if name != "duplicate" && name != "build metadata" && name != "leading zero" && name != "two parts" && name != "long" {
			r = h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "other", "author": "a", "description": "d", "semanticVersion": "3.0.0", "templateBody": c["t"]})
			expect(t, r, 400, "BadRequestException")
		}
	}
	for name, body := range map[string]map[string]any{
		"no body":      {},
		"url":          {"templateUrl": "https://example.invalid/t", "templateBody": ok},
		"archive":      {"sourceCodeArchiveUrl": "https://example.invalid/z", "templateBody": ok},
		"empty source": {"sourceCodeUrl": "", "templateBody": ok},
	} {
		expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/4.0.0"), body), 400, "BadRequestException")
		_ = name
	}
	for name, body := range map[string]map[string]any{
		"version only": {"semanticVersion": "1.0.0"},
		"body only":    {"templateBody": ok},
		"source only":  {"sourceCodeUrl": "https://example.invalid/s"},
	} {
		body["name"], body["author"], body["description"] = "other", "a", "d"
		if r := h.rest("serverlessrepo", "POST", "/applications", body); r.status != 400 {
			t.Fatalf("%s: %d", name, r.status)
		}
	}
	expect(t, h.rest("serverlessrepo", "PUT", "/applications/"+compute3EscapeARN(sarApp+"x")+"/versions/1.0.0", map[string]any{"templateBody": ok}), 400, "BadRequestException")
	if count() != versions || apps() != rows {
		t.Fatalf("refusals changed state: versions %d->%d applications %d->%d", versions, count(), rows, apps())
	}
}

func TestServerlessRepositoryVersionListPagesAndLimit(t *testing.T) {
	h := sarHarness(t)
	ok := map[string]any{"templateBody": `{"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`}
	for i := 1; i < sarVersionsPerApplication; i++ {
		expect(t, h.rest("serverlessrepo", "PUT", sarPath(fmt.Sprintf("/versions/1.%d.0", i)), ok), 201, "")
	}
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/2.0.0"), ok), 400, "BadRequestException")
	page := h.rest("serverlessrepo", "GET", sarPath("/versions?maxItems=60"), nil)
	expect(t, page, 200, "")
	items, token := page.body["versions"].([]any), str(page.body["nextToken"])
	if len(items) != 60 || token == "" || items[0].(map[string]any)["semanticVersion"] != "1.0.0" || items[0].(map[string]any)["sourceCodeUrl"] != "https://example.invalid/src" {
		t.Fatalf("first page %d %q %v", len(items), token, items[0])
	}
	if _, has := items[1].(map[string]any)["parameterDefinitions"]; has {
		t.Fatal("summaries carry no parameter definitions")
	}
	rest := h.rest("serverlessrepo", "GET", sarPath("/versions?maxItems=60&nextToken="+token), nil)
	expect(t, rest, 200, "")
	if got := rest.body["versions"].([]any); len(got) != 40 || rest.body["nextToken"] != nil {
		t.Fatalf("last page %d", len(got))
	}
	whole := h.rest("serverlessrepo", "GET", sarPath("/versions"), nil)
	if len(whole.body["versions"].([]any)) != 100 || whole.body["nextToken"] != nil {
		t.Fatal("default page must hold all 100 versions")
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/versions?nextToken=bogus"), nil), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/versions?maxItems=0"), nil), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/versions?maxItems=101"), nil), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "GET", "/applications/"+compute3EscapeARN(sarApp+"x")+"/versions", nil), 404, "NotFoundException")
	// A token from one application is refused on another.
	expect(t, h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "second", "author": "a", "description": "d"}), 201, "")
	other := "/applications/" + compute3EscapeARN("arn:aws:serverlessrepo:us-east-1:000000000000:applications/second") + "/versions?nextToken=" + token
	expect(t, h.rest("serverlessrepo", "GET", other, nil), 400, "BadRequestException")
	empty := h.rest("serverlessrepo", "GET", strings.Replace(other, "?nextToken="+token, "", 1), nil)
	expect(t, empty, 200, "")
	if fmt.Sprint(empty.body["versions"]) != "[]" {
		t.Fatalf("application without versions %v", empty.body)
	}
}

func TestServerlessRepositoryVersionsAuthorizationRestartAndCleanup(t *testing.T) {
	h := sarHarness(t)
	ok := map[string]any{"templateBody": `{"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`}
	var seen []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		seen = append(seen, action+" "+resource)
		switch {
		case strings.HasPrefix(action, "serverlessrepo:ListApplicationVersions") && strings.HasSuffix(resource, "/versioned"):
			return "denied", nil
		case action == "serverlessrepo:CreateApplicationVersion":
			return "explicit-deny", nil
		}
		return "allowed", nil
	}
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/5.0.0"), ok), 403, "AccessDeniedException")
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/versions"), nil), 403, "AccessDeniedException")
	// An unknown application is answered only after authorization.
	seen = nil
	expect(t, h.rest("serverlessrepo", "PUT", "/applications/"+compute3EscapeARN(sarApp+"x")+"/versions/5.0.0", ok), 403, "AccessDeniedException")
	if len(seen) != 1 || !strings.HasPrefix(seen[0], "serverlessrepo:CreateApplicationVersion ") {
		t.Fatalf("evaluations %v", seen)
	}
	var n int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_sar_versions").Scan(&n)
	if n != 1 {
		t.Fatalf("denied writes stored %d versions", n)
	}
	h.engine.cfg.Authorize = h.policy.authorize
	h.now = h.now.Add(48 * time.Hour * 365)
	restarted, err := New(h.db, h.engine.cfg, []*Service{serverlessRepo})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	got := h.rest("serverlessrepo", "GET", sarPath(""), nil).body["version"].(map[string]any)
	if got["semanticVersion"] != "1.0.0" || got["creationTime"] != "2026-11-06T12:00:00Z" {
		t.Fatalf("after restart %v", got)
	}
	// A second Region holds its own application of the same name, and its
	// page token is refused in the first Region.
	tokyo := "/applications/" + compute3EscapeARN("arn:aws:serverlessrepo:ap-northeast-1:000000000000:applications/versioned")
	expect(t, h.in("ap-northeast-1", "serverlessrepo", "POST", "/applications", map[string]any{"name": "versioned", "author": "a", "description": "d", "semanticVersion": "1.0.0", "templateBody": ok["templateBody"]}), 201, "")
	expect(t, h.in("ap-northeast-1", "serverlessrepo", "PUT", tokyo+"/versions/1.1.0", ok), 201, "")
	page := h.in("ap-northeast-1", "serverlessrepo", "GET", tokyo+"/versions?maxItems=1", nil)
	expect(t, page, 200, "")
	token := str(page.body["nextToken"])
	if token == "" {
		t.Fatalf("first page %v", page.body)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/versions?nextToken="+token), nil), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "DELETE", sarPath(""), nil), 204, "")
	_ = h.db.QueryRow("SELECT count(*) FROM aws_sar_versions WHERE application=?", sarApp).Scan(&n)
	if n != 0 {
		t.Fatalf("deleting the application left %d versions", n)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/versions"), nil), 404, "NotFoundException")
	kept := h.in("ap-northeast-1", "serverlessrepo", "GET", tokyo+"/versions?nextToken="+token, nil)
	expect(t, kept, 200, "")
	if got := kept.body["versions"].([]any); len(got) != 1 || got[0].(map[string]any)["semanticVersion"] != "1.1.0" {
		t.Fatalf("the other Region's versions after the delete: %v", kept.body)
	}
}

func TestServerlessRepositoryVersionOfAnApplicationDeletedMeanwhileIsRefused(t *testing.T) {
	h := sarHarness(t)
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "serverlessrepo:CreateApplicationVersion" {
			// A DeleteApplication commits after the lookup found the application.
			if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE arn=?", sarApp); err != nil {
				return "", err
			}
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	r := h.rest("serverlessrepo", "PUT", sarPath("/versions/2.0.0"), map[string]any{"templateBody": `{"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`})
	expect(t, r, 400, "BadRequestException")
	if !strings.Contains(r.raw, "does not exist") {
		t.Fatalf("refusal %s", r.raw)
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_sar_versions").Scan(&n); err != nil || n != 0 {
		t.Fatalf("versions after the delete: %d %v", n, err)
	}
}

func TestServerlessRepositoryParameterBoundsAre32BitIntegers(t *testing.T) {
	h := sarHarness(t)
	template := func(bounds string) map[string]any {
		return map[string]any{"templateBody": `{"Parameters":{"P":{"Type":"Number",` + bounds + `}},"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`}
	}
	for _, bounds := range []string{`"MaxValue":9007199254740993`, `"MaxValue":2147483648`, `"MinValue":-2147483649`, `"MaxLength":"4294967296"`} {
		expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/7.0.0"), template(bounds)), 400, "BadRequestException")
	}
	check := func(stage string, version map[string]any) {
		p := version["parameterDefinitions"].([]any)[0].(map[string]any)
		if fmt.Sprint(p["minValue"]) != "-2147483648" || fmt.Sprint(p["maxValue"]) != "2147483647" {
			t.Fatalf("%s: %v", stage, p)
		}
	}
	created := h.rest("serverlessrepo", "PUT", sarPath("/versions/7.0.0"), template(`"MinValue":-2147483648,"MaxValue":2147483647`))
	expect(t, created, 201, "")
	check("created", created.body)
	got := h.rest("serverlessrepo", "GET", sarPath("?semanticVersion=7.0.0"), nil)
	expect(t, got, 200, "")
	check("read", got.body["version"].(map[string]any))
}

// A template parameter without Type is refused with the modeled 400 at
// both operations that read a template, and neither stores anything.
func TestServerlessRepositoryParameterWithoutTypeIsRefused(t *testing.T) {
	h := sarHarness(t)
	count := func(query string) (n int) {
		if err := h.db.QueryRow(query).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	const versionRows = "SELECT count(*) FROM aws_sar_versions"
	const applicationRows = "SELECT count(*) FROM aws_catalog_resources WHERE service='serverlessrepo'"
	versions, apps := count(versionRows), count(applicationRows)
	template := "Parameters:\n  Stage: {Default: dev}\nResources:\n  A:\n    Type: AWS::SNS::Topic\n"
	for name, r := range map[string]reply{
		"CreateApplicationVersion": h.rest("serverlessrepo", "PUT", sarPath("/versions/5.0.0"), map[string]any{"templateBody": template}),
		"CreateApplication":        h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "untyped", "author": "a", "description": "d", "semanticVersion": "1.0.0", "templateBody": template}),
	} {
		if r.status != 400 || r.code() != "BadRequestException" || !strings.Contains(r.raw, "Parameter Stage needs a Type") {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if count(versionRows) != versions || count(applicationRows) != apps {
		t.Fatalf("refusals changed state: versions %d->%d applications %d->%d", versions, count(versionRows), apps, count(applicationRows))
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath("?semanticVersion=5.0.0"), nil), 404, "NotFoundException")
}

func TestServerlessRepositoryLengthsCountCharacters(t *testing.T) {
	h := sarHarness(t)
	ok := `{"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`
	// 24 ASCII characters and 1,000 two-byte characters: 1,024 characters in 2,024 bytes.
	url := "https://example.invalid/" + strings.Repeat("é", 1000)
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/8.0.0"), map[string]any{"templateBody": ok, "sourceCodeUrl": url + "é"}), 400, "BadRequestException")
	created := h.rest("serverlessrepo", "PUT", sarPath("/versions/8.0.0"), map[string]any{"templateBody": ok, "sourceCodeUrl": url})
	expect(t, created, 201, "")
	if created.body["sourceCodeUrl"] != url {
		t.Fatalf("source code URL %v", created.body["sourceCodeUrl"])
	}
	described := func(description string) map[string]any {
		return map[string]any{"templateBody": `{"Parameters":{"P":{"Type":"String","Description":"` + description + `"}},"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`}
	}
	// 4,000 three-byte characters are 12,000 bytes.
	text := strings.Repeat("あ", 4000)
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/9.0.0"), described(text+"あ")), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "PUT", sarPath("/versions/9.0.0"), described(text)), 201, "")
	got := h.rest("serverlessrepo", "GET", sarPath("?semanticVersion=9.0.0"), nil).body["version"].(map[string]any)
	if got["parameterDefinitions"].([]any)[0].(map[string]any)["description"] != text {
		t.Fatalf("description not kept: %v", got["parameterDefinitions"])
	}
}

func TestServerlessRepositoryVersionStorageFaults(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	ok := `{"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`
	calls := map[string]func(h *harness) reply{
		"CreateApplicationVersion": func(h *harness) reply {
			return h.rest("serverlessrepo", "PUT", sarPath("/versions/2.0.0"), map[string]any{"templateBody": ok, "sourceCodeUrl": "https://example.invalid/s"})
		},
		"CreateApplication": func(h *harness) reply {
			return h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "second", "author": "a", "description": "d", "semanticVersion": "1.0.0", "templateBody": ok})
		},
	}
	for name, call := range calls {
		for label, mode := range map[string]faultMode{"atomic": faultAtomic, "recover": faultRecover} {
			t.Run(name+"/"+label, func(t *testing.T) {
				sweepFaultsMode(t, mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
					h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
					engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{serverlessRepo})
					if err != nil {
						t.Fatal(err)
					}
					h.engine = engine
					expect(t, h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "versioned", "author": "a", "description": "d", "semanticVersion": "1.0.0", "templateBody": ok}), 201, "")
					return func(context.Context) error {
						r := call(h)
						if r.status == 201 {
							return nil
						}
						if r.status != 500 {
							t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
						}
						return fmt.Errorf("%s: %s", name, r.raw)
					}
				})
			})
		}
	}
}

// The hand-off that deploys is tested with the local CloudFormation in
// internal/aws/serverlessrepo_handoff_test.go; here nothing serves it.
func TestServerlessRepositoryHandsNothingOverWithoutLocalCloudFormation(t *testing.T) {
	h := sarHarness(t)
	expect(t, h.rest("serverlessrepo", "POST", sarPath("/changesets"), map[string]any{"stackName": "s"}), 501, "UnknownOperationException")
	expect(t, h.rest("serverlessrepo", "POST", sarPath("/templates"), map[string]any{}), 400, "BadRequestException")
	expect(t, h.rest("serverlessrepo", "GET", sarPath("/templates/t"), nil), 404, "NotFoundException")
}

func TestServerlessRepositoryStoredVersionRowsAreValidatedOnRead(t *testing.T) {
	h := sarHarness(t)
	if _, err := h.db.Exec("UPDATE aws_sar_versions SET parameters='not json'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.rest("serverlessrepo", "GET", sarPath(""), nil), 500, "")
}

func TestServerlessRepositoryApplicationsFromTheEarlierReleaseStillLoad(t *testing.T) {
	h := newHarness(t, serverlessRepo)
	// The earlier release stored an application row and no version table.
	expect(t, h.rest("serverlessrepo", "POST", "/applications", map[string]any{"name": "old", "author": "a", "description": "d"}), 201, "")
	if _, err := h.db.Exec("DROP TABLE aws_sar_versions"); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(h.db, h.engine.cfg, []*Service{serverlessRepo})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	id := compute3EscapeARN("arn:aws:serverlessrepo:us-east-1:000000000000:applications/old")
	got := h.rest("serverlessrepo", "GET", "/applications/"+id, nil)
	expect(t, got, 200, "")
	if _, has := got.body["version"]; has {
		t.Fatalf("an application without versions reports %v", got.body["version"])
	}
	expect(t, h.rest("serverlessrepo", "PUT", "/applications/"+id+"/versions/1.0.0", map[string]any{"templateBody": `{"Resources":{"A":{"Type":"AWS::SNS::Topic"}}}`}), 201, "")
}

func TestServerlessRepositoryTemplateRefusalsStoreNothing(t *testing.T) {
	h := sarHarness(t)
	count := func() (n int) {
		if err := h.db.QueryRow("SELECT count(*) FROM aws_sar_versions").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	before := count()
	resource := `"Resources":{"A":{"Type":"X"}}`
	var many strings.Builder
	for i := range sarMaxParameters + 1 {
		fmt.Fprintf(&many, `"P%d":{"Type":"String"},`, i)
	}
	deep := strings.Repeat(`{"a":`, sarMaxDepth+1) + "1" + strings.Repeat("}", sarMaxDepth+1)
	cases := map[string]string{
		"not a document":       "[1, 2",
		"logical id":           `{"Resources":{"A-1":{"Type":"X"}}}`,
		"resource list":        `{"Resources":{"A":["Type","X"]}}`,
		"non-text key":         "Resources:\n  A: {Type: X}\n1: x\n",
		"too deep":             `{"Metadata":` + deep + `,` + resource + `}`,
		"parameters list":      `{"Parameters":["P"],` + resource + `}`,
		"too many parameters":  `{"Parameters":{` + strings.TrimSuffix(many.String(), ",") + `},` + resource + `}`,
		"parameter name":       `{"Parameters":{"P-1":{"Type":"String"}},` + resource + `}`,
		"parameter list":       `{"Parameters":{"P":["String"]},` + resource + `}`,
		"long description":     `{"Parameters":{"P":{"Type":"String","Description":"` + strings.Repeat("d", 4001) + `"}},` + resource + `}`,
		"noecho":               `{"Parameters":{"P":{"Type":"String","NoEcho":"maybe"}},` + resource + `}`,
		"allowed values text":  `{"Parameters":{"P":{"Type":"String","AllowedValues":"a"}},` + resource + `}`,
		"allowed values items": `{"Parameters":{"P":{"Type":"String","AllowedValues":[{"a":1}]}},` + resource + `}`,
		"intrinsic default":    "Parameters:\n  P: {Type: String, Default: !Ref X}\nResources:\n  A: {Type: X}\n",
	}
	for name, template := range cases {
		r := h.rest("serverlessrepo", "PUT", sarPath("/versions/4.0.0"), map[string]any{"templateBody": template})
		if r.status != 400 || r.code() != "BadRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if count() != before {
		t.Fatal("a refused template stored a version")
	}
}

func TestServerlessRepositoryReferencesFollowRefAndSubForms(t *testing.T) {
	h := sarHarness(t)
	template := `Parameters:
  Tagged: {Type: String, NoEcho: "True"}
  Listed: {Type: String}
  Mapped: {Type: String}
Resources:
  ByTag:
    Type: X
    Properties: {Name: !Ref Tagged}
  BySubList:
    Type: X
    Properties: {Name: !Sub ["${Listed}-x", {}]}
  BySubMap:
    Type: X
    Properties: {Name: {"Fn::Sub": "${Mapped.Attr}"}, Other: {"Fn::Sub": ["${Listed}", {}]}}
`
	r := h.rest("serverlessrepo", "PUT", sarPath("/versions/4.0.0"), map[string]any{"templateBody": template})
	expect(t, r, 201, "")
	got := map[string]string{}
	for _, item := range r.body["parameterDefinitions"].([]any) {
		p := item.(map[string]any)
		got[str(p["name"])] = fmt.Sprint(p["referencedByResources"])
		if p["name"] == "Tagged" && p["noEcho"] != true {
			t.Fatalf("NoEcho %v", p)
		}
	}
	want := map[string]string{"Tagged": "[ByTag]", "Listed": "[BySubList BySubMap]", "Mapped": "[BySubMap]"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("references %v", got)
	}
}
