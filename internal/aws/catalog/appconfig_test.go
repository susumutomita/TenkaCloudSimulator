package catalog

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (h *harness) acCall(region, method, path string, body []byte, headers map[string]string) reply {
	h.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	sign(req, "appconfig", region)
	return h.do(req)
}

func (h *harness) ac(method, path string, body []byte, headers map[string]string) reply {
	h.t.Helper()
	return h.acCall("us-east-1", method, path, body, headers)
}

const acSchemaText = `{"type":"object","required":["limit"],"properties":{"limit":{"type":"integer","minimum":1}}}`

type acIDs struct{ app, env, profile, strategy string }

func (ids acIDs) env2() string { return "/applications/" + ids.app + "/environments/" + ids.env }
func (ids acIDs) prof() string {
	return "/applications/" + ids.app + "/configurationprofiles/" + ids.profile
}
func (ids acIDs) deps() string { return ids.env2() + "/deployments" }
func (ids acIDs) vers() string { return ids.prof() + "/hostedconfigurationversions" }

// acFixture builds one application with an environment, a hosted profile that
// carries a JSON Schema validator and a 10 minute 20 percent strategy.
func acFixture(t *testing.T, h *harness, duration, bake int) acIDs {
	t.Helper()
	var ids acIDs
	app := h.rest("appconfig", "POST", "/applications", map[string]any{"Name": "shop"})
	expect(t, app, 201, "")
	ids.app = str(app.body["Id"])
	env := h.rest("appconfig", "POST", "/applications/"+ids.app+"/environments", map[string]any{"Name": "prod"})
	expect(t, env, 201, "")
	ids.env = str(env.body["Id"])
	prof := h.rest("appconfig", "POST", "/applications/"+ids.app+"/configurationprofiles", map[string]any{"Name": "cfg", "LocationUri": "hosted",
		"Validators": []any{map[string]any{"Type": "JSON_SCHEMA", "Content": acSchemaText}}})
	expect(t, prof, 201, "")
	ids.profile = str(prof.body["Id"])
	st := h.rest("appconfig", "POST", "/deploymentstrategies", map[string]any{"Name": "s", "DeploymentDurationInMinutes": duration, "GrowthFactor": 20, "FinalBakeTimeInMinutes": bake, "ReplicateTo": "NONE"})
	expect(t, st, 201, "")
	ids.strategy = str(st.body["Id"])
	return ids
}

func (h *harness) acVersion(ids acIDs, content string, headers map[string]string) reply {
	h.t.Helper()
	if headers == nil {
		headers = map[string]string{}
	}
	headers["Content-Type"] = "application/json"
	return h.ac("POST", ids.vers(), []byte(content), headers)
}

func (h *harness) acStart(ids acIDs, version string) reply {
	h.t.Helper()
	return h.rest("appconfig", "POST", ids.deps(), map[string]any{"DeploymentStrategyId": ids.strategy, "ConfigurationProfileId": ids.profile, "ConfigurationVersion": version})
}

func (h *harness) acCount(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func num(v any) string { return fmt.Sprint(v) }

func TestAppConfigRolloutOverTheEngineClock(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 10, 5)
	v1 := h.acVersion(ids, `{"limit":5}`, map[string]string{"VersionLabel": "v1", "Description": "first"})
	expect(t, v1, 201, "")
	if v1.raw != `{"limit":5}` || v1.header.Get("Version-Number") != "1" || v1.header.Get("Content-Type") != "application/json" || v1.header.Get("Versionlabel") != "v1" || v1.header.Get("Description") != "first" {
		t.Fatalf("version wire shape %q %v", v1.raw, v1.header)
	}
	// An invalid version is created (no validation at creation) but never deploys.
	expect(t, h.acVersion(ids, `{"limit":0}`, nil), 201, "")
	expect(t, h.ac("POST", ids.prof()+"/validators?configuration_version=1", nil, nil), 204, "")
	bad := h.ac("POST", ids.prof()+"/validators?configuration_version=2", nil, nil)
	expect(t, bad, 400, "BadRequestException")
	details := bad.body["Details"].(map[string]any)["InvalidConfiguration"].([]any)
	if bad.body["Reason"] != "InvalidConfiguration" || len(details) != 1 || details[0].(map[string]any)["Location"] != "#/limit" || details[0].(map[string]any)["Type"] != "JSON_SCHEMA" {
		t.Fatalf("validation body %s", bad.raw)
	}
	expect(t, h.acStart(ids, "2"), 400, "BadRequestException")
	if n := h.acCount("aws_appconfig_deployments"); n != 0 {
		t.Fatalf("refused start stored %d deployments", n)
	}
	start := h.acStart(ids, "v1")
	expect(t, start, 201, "")
	if start.body["State"] != "DEPLOYING" || num(start.body["DeploymentNumber"]) != "1" || num(start.body["PercentageComplete"]) != "0" || start.body["ConfigurationVersion"] != "1" ||
		start.body["VersionLabel"] != "v1" || start.body["ConfigurationLocationUri"] != "hosted" || start.body["GrowthType"] != "LINEAR" {
		t.Fatalf("start %s", start.raw)
	}
	env := h.rest("appconfig", "GET", ids.env2(), nil)
	if env.body["State"] != "DEPLOYING" {
		t.Fatalf("environment %s", env.raw)
	}
	expect(t, h.acStart(ids, "1"), 409, "ConflictException")
	steps := []struct {
		after time.Duration
		state string
		pct   string
	}{{time.Minute, "DEPLOYING", "0"}, {time.Minute, "DEPLOYING", "20"}, {5 * time.Minute, "DEPLOYING", "60"}, {3 * time.Minute, "BAKING", "100"}, {5 * time.Minute, "COMPLETE", "100"}}
	for _, step := range steps {
		h.now = h.now.Add(step.after)
		got := h.rest("appconfig", "GET", ids.deps()+"/1", nil)
		expect(t, got, 200, "")
		if got.body["State"] != step.state || num(got.body["PercentageComplete"]) != step.pct {
			t.Fatalf("at %s: %s", h.now, got.raw)
		}
	}
	done := h.rest("appconfig", "GET", ids.deps()+"/1", nil)
	if done.body["CompletedAt"] != "2026-11-06T12:15:00.000Z" {
		t.Fatalf("completion %s", done.raw)
	}
	var types []string
	for _, e := range done.body["EventLog"].([]any) {
		types = append(types, str(e.(map[string]any)["EventType"]))
	}
	if strings.Join(types, ",") != "DEPLOYMENT_STARTED,PERCENTAGE_UPDATED,PERCENTAGE_UPDATED,PERCENTAGE_UPDATED,PERCENTAGE_UPDATED,PERCENTAGE_UPDATED,BAKE_TIME_STARTED,DEPLOYMENT_COMPLETED" {
		t.Fatalf("events %v", types)
	}
	if env := h.rest("appconfig", "GET", ids.env2(), nil); env.body["State"] != "READY_FOR_DEPLOYMENT" {
		t.Fatalf("environment %s", env.raw)
	}
	// A stop without AllowRevert is refused for a completed deployment and changes nothing.
	expect(t, h.rest("appconfig", "DELETE", ids.deps()+"/1", nil), 400, "BadRequestException")
	if got := h.rest("appconfig", "GET", ids.deps()+"/1", nil); got.body["State"] != "COMPLETE" {
		t.Fatal(got.raw)
	}
	// A second deployment, rolled back while deploying, takes the next number.
	second := h.acStart(ids, "1")
	expect(t, second, 201, "")
	if num(second.body["DeploymentNumber"]) != "2" {
		t.Fatal(second.raw)
	}
	h.now = h.now.Add(4 * time.Minute)
	stopped := h.rest("appconfig", "DELETE", ids.deps()+"/2", nil)
	expect(t, stopped, 202, "")
	if stopped.body["State"] != "ROLLED_BACK" || num(stopped.body["PercentageComplete"]) != "40" {
		t.Fatalf("stop %s", stopped.raw)
	}
	if env := h.rest("appconfig", "GET", ids.env2(), nil); env.body["State"] != "ROLLED_BACK" {
		t.Fatalf("environment %s", env.raw)
	}
	h.now = h.now.Add(time.Hour)
	if got := h.rest("appconfig", "GET", ids.deps()+"/2", nil); got.body["State"] != "ROLLED_BACK" || num(got.body["PercentageComplete"]) != "40" {
		t.Fatalf("a stopped deployment advanced: %s", got.raw)
	}
	expect(t, h.rest("appconfig", "DELETE", ids.deps()+"/2", nil), 400, "BadRequestException")
}

func TestAppConfigRevertRules(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 0, 0)
	expect(t, h.acVersion(ids, `{"limit":5}`, nil), 201, "")
	revert := func(n int) reply {
		req := httptest.NewRequest("DELETE", ids.deps()+fmt.Sprintf("/%d", n), nil)
		req.Header.Set("Allow-Revert", "true")
		sign(req, "appconfig", "us-east-1")
		return h.do(req)
	}
	first := h.acStart(ids, "1")
	if first.body["State"] != "COMPLETE" || num(first.body["PercentageComplete"]) != "100" {
		t.Fatalf("a zero-length rollout completes at once: %s", first.raw)
	}
	expect(t, h.acStart(ids, "1"), 201, "")
	// Only the latest deployment may be reverted.
	expect(t, revert(1), 400, "BadRequestException")
	h.now = h.now.Add(73 * time.Hour)
	expect(t, revert(2), 400, "BadRequestException")
	h.now = h.now.Add(-72 * time.Hour)
	reverted := revert(2)
	expect(t, reverted, 202, "")
	if reverted.body["State"] != "REVERTED" {
		t.Fatal(reverted.raw)
	}
	if env := h.rest("appconfig", "GET", ids.env2(), nil); env.body["State"] != "REVERTED" {
		t.Fatal(env.raw)
	}
	expect(t, revert(2), 400, "BadRequestException")
	expect(t, revert(9), 404, "ResourceNotFoundException")
}

func TestAppConfigBakingStopNeedsAllowRevert(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 1, 30)
	expect(t, h.acVersion(ids, `{"limit":5}`, nil), 201, "")
	expect(t, h.acStart(ids, "1"), 201, "")
	h.now = h.now.Add(2 * time.Minute)
	if got := h.rest("appconfig", "GET", ids.deps()+"/1", nil); got.body["State"] != "BAKING" {
		t.Fatal(got.raw)
	}
	expect(t, h.rest("appconfig", "DELETE", ids.deps()+"/1", nil), 400, "BadRequestException")
	req := httptest.NewRequest("DELETE", ids.deps()+"/1", nil)
	req.Header.Set("Allow-Revert", "true")
	sign(req, "appconfig", "us-east-1")
	if r := h.do(req); r.status != 202 || r.body["State"] != "ROLLED_BACK" {
		t.Fatal(r.raw)
	}
}

func TestAppConfigRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 10, 0)
	expect(t, h.acVersion(ids, `{"limit":5}`, map[string]string{"VersionLabel": "shared"}), 201, "")
	expect(t, h.acVersion(ids, `{"limit":6}`, map[string]string{"VersionLabel": "shared"}), 201, "")
	// Ambiguous labels, a numeric label and a stale latest version are refused.
	expect(t, h.acStart(ids, "shared"), 400, "BadRequestException")
	expect(t, h.acVersion(ids, `{}`, map[string]string{"VersionLabel": "123"}), 400, "BadRequestException")
	expect(t, h.acVersion(ids, `{}`, map[string]string{"Latest-Version-Number": "1"}), 409, "ConflictException")
	expect(t, h.acVersion(ids, `{"limit":7}`, map[string]string{"Latest-Version-Number": "2"}), 201, "")
	expect(t, h.acVersion(ids, `{}`, map[string]string{"Description": "café"}), 400, "BadRequestException")
	expect(t, h.ac("POST", ids.vers(), nil, map[string]string{"Content-Type": "application/json"}), 400, "BadRequestException")
	if n := h.acCount("aws_appconfig_versions"); n != 3 {
		t.Fatalf("%d versions", n)
	}
	// Unsupported start options.
	base := map[string]any{"DeploymentStrategyId": ids.strategy, "ConfigurationProfileId": ids.profile, "ConfigurationVersion": "3"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for key, value := range base {
			m[key] = value
		}
		m[k] = v
		return m
	}
	for name, body := range map[string]map[string]any{
		"tags":       with("Tags", map[string]any{"a": "b"}),
		"kms":        with("KmsKeyIdentifier", "alias/x"),
		"extensions": with("DynamicExtensionParameters", map[string]any{"a#b": "c"}),
		"predefined": with("DeploymentStrategyId", "AppConfig.AllAtOnce"),
		"unknown":    with("LatestDeploymentNumber", 1),
	} {
		if r := h.rest("appconfig", "POST", ids.deps(), body); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	exp := h.rest("appconfig", "POST", "/deploymentstrategies", map[string]any{"Name": "exp", "DeploymentDurationInMinutes": 10, "GrowthFactor": 10, "GrowthType": "EXPONENTIAL", "ReplicateTo": "NONE"})
	expect(t, exp, 201, "")
	expect(t, h.rest("appconfig", "POST", ids.deps(), with("DeploymentStrategyId", str(exp.body["Id"]))), 400, "BadRequestException")
	// Profiles outside the hosted store, with LAMBDA validators, feature flags or KMS keys.
	mk := func(body map[string]any) string {
		body["Name"] = fmt.Sprintf("p%d", len(body))
		r := h.rest("appconfig", "POST", "/applications/"+ids.app+"/configurationprofiles", body)
		expect(t, r, 201, "")
		return str(r.body["Id"])
	}
	other := mk(map[string]any{"LocationUri": "s3://bucket/key", "RetrievalRoleArn": "arn:aws:iam::000000000000:role/r"})
	lambda := mk(map[string]any{"LocationUri": "hosted", "Validators": []any{map[string]any{"Type": "LAMBDA", "Content": "arn:aws:lambda:us-east-1:000000000000:function:f"}}, "Description": "l"})
	flags := mk(map[string]any{"LocationUri": "hosted", "Type": "AWS.AppConfig.FeatureFlags", "Description": "f"})
	kms := mk(map[string]any{"LocationUri": "hosted", "KmsKeyIdentifier": "alias/k", "Description": "kk"})
	vers := func(id string) string {
		return "/applications/" + ids.app + "/configurationprofiles/" + id + "/hostedconfigurationversions"
	}
	for _, id := range []string{other, flags, kms} {
		if r := h.ac("POST", vers(id), []byte(`{}`), map[string]string{"Content-Type": "application/json"}); r.status != 400 {
			t.Errorf("version for %s: %d %s", id, r.status, r.raw)
		}
	}
	expect(t, h.ac("POST", vers(lambda), []byte(`{}`), map[string]string{"Content-Type": "application/json"}), 201, "")
	expect(t, h.ac("POST", "/applications/"+ids.app+"/configurationprofiles/"+lambda+"/validators?configuration_version=1", nil, nil), 400, "BadRequestException")
	expect(t, h.ac("POST", "/applications/"+ids.app+"/configurationprofiles/"+other+"/validators?configuration_version=1", nil, nil), 400, "BadRequestException")
	if n := h.acCount("aws_appconfig_deployments"); n != 0 {
		t.Fatalf("refusals stored %d deployments", n)
	}
	if n := h.acCount("aws_appconfig_versions"); n != 4 {
		t.Fatalf("refusals stored versions: %d", n)
	}
	// Unsupported validator keywords are refused when the profile is saved.
	for _, schema := range []string{`{"format":"email"}`, `{"patternProperties":{}}`, `{"items":[{}]}`, `{"$ref":"http://x/y"}`, `[]`, `{"type":"widget"}`, `{"pattern":"("}`} {
		r := h.rest("appconfig", "POST", "/applications/"+ids.app+"/configurationprofiles", map[string]any{"Name": "bad", "LocationUri": "hosted", "Validators": []any{map[string]any{"Type": "JSON_SCHEMA", "Content": schema}}})
		expect(t, r, 400, "BadRequestException")
	}
	expect(t, h.rest("appconfig", "PATCH", ids.prof(), map[string]any{"Validators": []any{map[string]any{"Type": "JSON_SCHEMA", "Content": `{"format":"x"}`}}}), 400, "BadRequestException")
}

func TestAppConfigDeletionGuardsAndCascade(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 10, 0)
	expect(t, h.acVersion(ids, `{"limit":5}`, nil), 201, "")
	expect(t, h.acStart(ids, "1"), 201, "")
	// DeleteHostedConfigurationVersion models no ConflictException, so its refusal is a BadRequestException.
	expect(t, h.rest("appconfig", "DELETE", ids.vers()+"/1", nil), 400, "BadRequestException")
	for path, code := range map[string]string{ids.env2(): "ConflictException", ids.prof(): "ConflictException", "/deployementstrategies/" + ids.strategy: "BadRequestException"} {
		if r := h.rest("appconfig", "DELETE", path, nil); r.code() != code {
			t.Errorf("%s: %d %s", path, r.status, r.raw)
		}
	}
	if h.acCount("aws_appconfig_versions") != 1 || h.acCount("aws_appconfig_deployments") != 1 {
		t.Fatal("guarded deletions changed state")
	}
	h.now = h.now.Add(11 * time.Minute)
	expect(t, h.rest("appconfig", "DELETE", ids.vers()+"/1", nil), 204, "")
	expect(t, h.rest("appconfig", "GET", ids.vers()+"/1", nil), 404, "ResourceNotFoundException")
	// The counter keeps numbers unique after deletion.
	if v := h.acVersion(ids, `{"limit":5}`, nil); v.header.Get("Version-Number") != "2" {
		t.Fatal(v.header)
	}
	expect(t, h.rest("appconfig", "DELETE", ids.prof(), nil), 204, "")
	if h.acCount("aws_appconfig_versions") != 0 || h.acCount("aws_appconfig_counters") != 1 {
		t.Fatalf("profile deletion left %d versions, %d counters", h.acCount("aws_appconfig_versions"), h.acCount("aws_appconfig_counters"))
	}
	if got := h.rest("appconfig", "GET", ids.deps()+"/1", nil); got.status != 200 || got.body["State"] != "COMPLETE" {
		t.Fatalf("history after profile deletion: %s", got.raw)
	}
	expect(t, h.rest("appconfig", "DELETE", ids.env2(), nil), 204, "")
	if h.acCount("aws_appconfig_deployments") != 0 || h.acCount("aws_appconfig_counters") != 0 {
		t.Fatal("environment deletion left rows")
	}
	expect(t, h.rest("appconfig", "GET", ids.deps()+"/1", nil), 404, "ResourceNotFoundException")
}

func TestAppConfigPaginationAndOrder(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 0, 0)
	for i := 1; i <= 5; i++ {
		expect(t, h.acVersion(ids, fmt.Sprintf(`{"limit":%d}`, i), map[string]string{"VersionLabel": fmt.Sprintf("l%d", i%2)}), 201, "")
		expect(t, h.acStart(ids, fmt.Sprint(i)), 201, "")
	}
	var seen []string
	path := ids.deps() + "?max_results=2"
	for pages := 0; ; pages++ {
		r := h.rest("appconfig", "GET", path, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["Items"].([]any) {
			seen = append(seen, num(item.(map[string]any)["DeploymentNumber"]))
		}
		token, more := r.body["NextToken"].(string)
		if !more {
			break
		}
		if pages > 5 {
			t.Fatal("pagination does not end")
		}
		path = ids.deps() + "?max_results=2&next_token=" + token
	}
	if strings.Join(seen, ",") != "5,4,3,2,1" {
		t.Fatalf("deployments %v", seen)
	}
	first := h.rest("appconfig", "GET", ids.vers()+"?max_results=2", nil)
	token := str(first.body["NextToken"])
	expect(t, h.rest("appconfig", "GET", ids.vers()+"?max_results=2&next_token="+token, nil), 200, "")
	// A token is bound to its operation, listing and filter.
	expect(t, h.rest("appconfig", "GET", ids.deps()+"?next_token="+token, nil), 400, "BadRequestException")
	expect(t, h.rest("appconfig", "GET", ids.vers()+"?next_token="+token+"&version_label=l1", nil), 400, "BadRequestException")
	expect(t, h.rest("appconfig", "GET", ids.vers()+"?next_token=x", nil), 400, "BadRequestException")
	expect(t, h.rest("appconfig", "GET", ids.vers()+"?max_results=51", nil), 400, "BadRequestException")
	filtered := h.rest("appconfig", "GET", ids.vers()+"?version_label=l1", nil)
	if items := filtered.body["Items"].([]any); len(items) != 3 || num(items[0].(map[string]any)["VersionNumber"]) != "5" {
		t.Fatal(filtered.raw)
	}
}

func TestAppConfigVersionLimits(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 0, 0)
	for i := 0; i < acMaxVersionsPerProfile; i++ {
		expect(t, h.acVersion(ids, `{"limit":1}`, nil), 201, "")
	}
	expect(t, h.acVersion(ids, `{"limit":1}`, nil), 402, "ServiceQuotaExceededException")
	if h.acCount("aws_appconfig_versions") != acMaxVersionsPerProfile {
		t.Fatal("limit refusal stored a version")
	}
	// The team byte budget is shared by every profile.
	h2 := newHarness(t, appConfig)
	ids2 := acFixture(t, h2, 0, 0)
	big := `{"x":"` + strings.Repeat("a", 200<<10) + `"}`
	for i := 0; i < acMaxHostedBytes/len(big); i++ {
		expect(t, h2.acVersion(ids2, big, nil), 201, "")
	}
	expect(t, h2.acVersion(ids2, big, nil), 402, "ServiceQuotaExceededException")
	expect(t, h2.acVersion(ids2, strings.Repeat("a", 300<<10), nil), 400, "BadRequestException")
}

func TestAppConfigAuthorization(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 10, 0)
	expect(t, h.acVersion(ids, `{"limit":5}`, nil), 201, "")
	prefix := "arn:aws:appconfig:us-east-1:000000000000:"
	appARN := prefix + "application/" + ids.app
	for _, c := range []struct {
		action, resource string
		call             func() reply
	}{
		{"appconfig:StartDeployment", prefix + "deploymentstrategy/" + ids.strategy, func() reply { return h.acStart(ids, "1") }},
		{"appconfig:StartDeployment", appARN + "/environment/" + ids.env, func() reply { return h.acStart(ids, "1") }},
		{"appconfig:StartDeployment", appARN + "/configurationprofile/" + ids.profile, func() reply { return h.acStart(ids, "1") }},
		{"appconfig:CreateHostedConfigurationVersion", appARN, func() reply { return h.acVersion(ids, `{}`, nil) }},
		{"appconfig:GetHostedConfigurationVersion", appARN + "/configurationprofile/" + ids.profile, func() reply { return h.ac("GET", ids.vers()+"/1", nil, nil) }},
		{"appconfig:ListHostedConfigurationVersions", "", func() reply { return h.ac("GET", ids.vers(), nil, nil) }},
		{"appconfig:ValidateConfiguration", "", func() reply { return h.ac("POST", ids.prof()+"/validators?configuration_version=1", nil, nil) }},
		{"appconfig:ListDeployments", appARN + "/environment/" + ids.env, func() reply { return h.rest("appconfig", "GET", ids.deps(), nil) }},
	} {
		h.policy.deny = map[string]bool{c.action: true}
		if c.resource != "" {
			h.policy.deny = map[string]bool{c.action + " " + c.resource: true}
		}
		if r := c.call(); r.status != 403 || r.header.Get("X-Simulator-IAM-Decision") == "allowed" {
			t.Errorf("%s on %s: %d %s", c.action, c.resource, r.status, r.raw)
		}
	}
	if h.acCount("aws_appconfig_deployments") != 0 || h.acCount("aws_appconfig_versions") != 1 {
		t.Fatal("a denied call changed state")
	}
	// Existence is not disclosed to a caller denied on every resource.
	h.policy.deny = map[string]bool{"appconfig:GetDeployment": true, "appconfig:StopDeployment": true}
	expect(t, h.rest("appconfig", "GET", ids.deps()+"/1", nil), 403, "AccessDeniedException")
	expect(t, h.rest("appconfig", "GET", "/applications/zzzzzz/environments/yyyyyy/deployments/7", nil), 403, "AccessDeniedException")
	expect(t, h.rest("appconfig", "DELETE", ids.deps()+"/9", nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	expect(t, h.rest("appconfig", "GET", "/applications/zzzzzz/environments/yyyyyy/deployments/7", nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("appconfig", "GET", ids.deps()+"/7", nil), 404, "ResourceNotFoundException")
}

func TestAppConfigRegionsAreIsolated(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 0, 0)
	expect(t, h.acVersion(ids, `{"limit":5}`, nil), 201, "")
	expect(t, h.acStart(ids, "1"), 201, "")
	for _, path := range []string{ids.deps(), ids.deps() + "/1", ids.vers(), ids.vers() + "/1"} {
		if r := h.acCall("ap-northeast-1", "GET", path, nil, nil); r.status != 404 {
			t.Errorf("%s: %d %s", path, r.status, r.raw)
		}
	}
}

func TestAppConfigStateSurvivesRestartAndLegacyRows(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 10, 5)
	expect(t, h.acVersion(ids, `{"limit":5}`, nil), 201, "")
	expect(t, h.acStart(ids, "1"), 201, "")
	h.now = h.now.Add(4 * time.Minute)
	before := h.rest("appconfig", "GET", ids.deps()+"/1", nil).raw
	restart := func() {
		engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{appConfig})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	restart()
	if after := h.rest("appconfig", "GET", ids.deps()+"/1", nil).raw; after != before {
		t.Fatalf("restart changed the deployment:\n%s\n%s", before, after)
	}
	// A database written before this version has applications, environments
	// and profiles but none of the rollout tables.
	for _, table := range []string{"aws_appconfig_deployments", "aws_appconfig_versions", "aws_appconfig_counters"} {
		if _, err := h.db.Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	if env := h.rest("appconfig", "GET", ids.env2(), nil); env.body["State"] != "READY_FOR_DEPLOYMENT" {
		t.Fatal(env.raw)
	}
	expect(t, h.rest("appconfig", "GET", ids.deps(), nil), 200, "")
	expect(t, h.rest("appconfig", "GET", ids.deps()+"/1", nil), 404, "ResourceNotFoundException")
	if v := h.acVersion(ids, `{"limit":5}`, nil); v.status != 201 || v.header.Get("Version-Number") != "1" {
		t.Fatal(v.raw)
	}
	expect(t, h.acStart(ids, "1"), 201, "")
}

func TestAppConfigAtomicFailure(t *testing.T) {
	h := newHarness(t, appConfig)
	ids := acFixture(t, h, 10, 0)
	expect(t, h.acVersion(ids, `{"limit":5}`, nil), 201, "")
	if _, err := h.db.Exec("CREATE TRIGGER ac_fail BEFORE INSERT ON aws_appconfig_deployments BEGIN SELECT RAISE(ABORT,'exercise fault'); END"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.acStart(ids, "1"), 500, "")
	var next sql.NullInt64
	_ = h.db.QueryRow("SELECT next FROM aws_appconfig_counters WHERE kind='deployment'").Scan(&next)
	if next.Valid {
		t.Fatal("a failed start consumed a deployment number")
	}
	if _, err := h.db.Exec("DROP TRIGGER ac_fail"); err != nil {
		t.Fatal(err)
	}
	if r := h.acStart(ids, "1"); r.status != 201 || num(r.body["DeploymentNumber"]) != "1" {
		t.Fatal(r.raw)
	}
}

func TestAppConfigUnboundOperationsStay501(t *testing.T) {
	h := newHarness(t, appConfig)
	for _, c := range []struct{ method, path string }{{"GET", "/settings"}, {"PATCH", "/settings"}, {"GET", "/extensions"}, {"POST", "/extensions"}} {
		expect(t, h.rest("appconfig", c.method, c.path, map[string]any{}), 501, "UnknownOperationException")
	}
}
