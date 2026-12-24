package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const ggAcct = "000000000000"

// ggCall sends one Greengrass V2 REST request signed for a Region.
func ggCall(h *harness, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "greengrass", region)
	return h.do(req)
}

func gg(h *harness, method, path string, input any) reply {
	h.t.Helper()
	return ggCall(h, "us-east-1", method, path, input)
}

func ggRecipeJSON(name, version string, extra map[string]any) []byte {
	recipe := map[string]any{"RecipeFormatVersion": "2020-01-25", "ComponentName": name, "ComponentVersion": version,
		"ComponentDescription": "Says hello", "ComponentPublisher": "Example",
		"Manifests": []any{map[string]any{"Name": "Linux", "Platform": map[string]any{"os": "linux", "architecture": "/amd64|aarch64/"},
			"Lifecycle": map[string]any{"run": "echo hello"}}}}
	for k, v := range extra {
		if v == nil {
			delete(recipe, k)
		} else {
			recipe[k] = v
		}
	}
	raw, _ := json.Marshal(recipe)
	return raw
}

func ggCreate(h *harness, region string, recipe []byte, extra map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"inlineRecipe": base64.StdEncoding.EncodeToString(recipe)}
	for k, v := range extra {
		input[k] = v
	}
	return ggCall(h, region, "POST", "/greengrass/v2/createComponentVersion", input)
}

func ggVersionARN(region, name, version string) string {
	return "arn:aws:greengrass:" + region + ":" + ggAcct + ":components:" + name + ":versions:" + version
}

func ggComponentPath(arn, suffix string) string {
	return "/greengrass/v2/components/" + url.PathEscape(arn) + suffix
}

func ggCount(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ggState fingerprints every Greengrass table, so a refusal can be shown to
// change nothing.
func ggState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, table := range []string{"aws_gg_components", "aws_gg_component_versions", "aws_gg_deployments", "aws_gg_targets", "aws_gg_connectivity", "aws_gg_tokens", "aws_gg_core_devices", "aws_gg_installed_components"} {
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY 1,2")
		if err != nil {
			t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "%s %v\n", table, values)
		}
		rows.Close()
	}
	return out.String()
}

func ggFields(t *testing.T, r reply, resourceType, id string) {
	t.Helper()
	if r.body["resourceType"] != resourceType || r.body["resourceId"] != id || r.body["message"] == nil {
		t.Fatalf("modeled members missing: %s", r.raw)
	}
}

func TestGreengrassComponentLifecycleProjectsOfficialShapes(t *testing.T) {
	h := newHarness(t, greengrassV2)
	h.now = time.Date(2026, 12, 13, 1, 2, 3, 456_000_000, time.UTC)
	created := ggCreate(h, "us-east-1", ggRecipeJSON("com.example.Hello", "1.0.0", nil), map[string]any{"tags": map[string]any{"team": "a"}})
	expect(t, created, 201, "")
	arn := ggVersionARN("us-east-1", "com.example.Hello", "1.0.0")
	if created.body["arn"] != arn || created.body["componentName"] != "com.example.Hello" || created.body["componentVersion"] != "1.0.0" {
		t.Fatalf("create %s", created.raw)
	}
	if ts, ok := created.body["creationTimestamp"].(json.Number); !ok || ts.String() != fmt.Sprintf("%d.456", h.now.Unix()) {
		t.Fatalf("creationTimestamp must be epoch seconds with milliseconds: %s", created.raw)
	}
	if status := created.body["status"].(map[string]any); status["componentState"] != "DEPLOYABLE" {
		t.Fatalf("status %s", created.raw)
	}
	for _, version := range []string{"1.10.0", "1.2.0", "1.10.0-beta.1"} {
		h.now = h.now.Add(time.Second)
		expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("com.example.Hello", version, nil), nil), 201, "")
	}

	described := gg(h, "GET", ggComponentPath(arn, "/metadata"), nil)
	expect(t, described, 200, "")
	platforms := described.body["platforms"].([]any)
	platform := platforms[0].(map[string]any)
	if described.body["publisher"] != "Example" || described.body["description"] != "Says hello" || platform["name"] != "Linux" ||
		platform["attributes"].(map[string]any)["architecture"] != "/amd64|aarch64/" || described.body["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("describe %s", described.raw)
	}

	recipe := gg(h, "GET", ggComponentPath(arn, ""), nil)
	expect(t, recipe, 200, "")
	raw, _ := base64.StdEncoding.DecodeString(str(recipe.body["recipe"]))
	if recipe.body["recipeOutputFormat"] != "JSON" || !bytes.Equal(raw, ggRecipeJSON("com.example.Hello", "1.0.0", nil)) {
		t.Fatalf("a JSON recipe must come back as sent: %s", recipe.raw)
	}
	asYAML := gg(h, "GET", ggComponentPath(arn, "?recipeOutputFormat=YAML"), nil)
	expect(t, asYAML, 200, "")
	text, _ := base64.StdEncoding.DecodeString(str(asYAML.body["recipe"]))
	var parsed map[string]any
	if err := yaml.Unmarshal(text, &parsed); err != nil || parsed["ComponentVersion"] != "1.0.0" || asYAML.body["recipeOutputFormat"] != "YAML" || bytes.HasPrefix(bytes.TrimSpace(text), []byte("{")) {
		t.Fatalf("YAML rendering %q: %v", text, err)
	}

	listed := gg(h, "GET", "/greengrass/v2/components", nil)
	expect(t, listed, 200, "")
	components := listed.body["components"].([]any)
	latest := components[0].(map[string]any)["latestVersion"].(map[string]any)
	if len(components) != 1 || latest["componentVersion"] != "1.10.0" || components[0].(map[string]any)["arn"] != "arn:aws:greengrass:us-east-1:"+ggAcct+":components:com.example.Hello" {
		t.Fatalf("list components %s", listed.raw)
	}
	if _, ok := latest["creationTimestamp"].(json.Number); !ok {
		t.Fatalf("latestVersion timestamp %s", listed.raw)
	}
	versions := gg(h, "GET", ggComponentPath("arn:aws:greengrass:us-east-1:"+ggAcct+":components:com.example.Hello", "/versions"), nil)
	expect(t, versions, 200, "")
	var order []string
	for _, v := range versions.body["componentVersions"].([]any) {
		order = append(order, str(v.(map[string]any)["componentVersion"]))
	}
	if strings.Join(order, " ") != "1.10.0 1.10.0-beta.1 1.2.0 1.0.0" {
		t.Fatalf("greater versions must come first: %v", order)
	}

	conflict := ggCreate(h, "us-east-1", ggRecipeJSON("com.example.Hello", "1.0.0", nil), nil)
	expect(t, conflict, 409, "ConflictException")
	ggFields(t, conflict, "componentVersion", arn)

	for _, version := range []string{"1.0.0", "1.10.0", "1.2.0"} {
		expect(t, gg(h, "DELETE", ggComponentPath(ggVersionARN("us-east-1", "com.example.Hello", version), ""), nil), 204, "")
	}
	missing := gg(h, "GET", ggComponentPath(arn, "/metadata"), nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	ggFields(t, missing, "componentVersion", arn)
	expect(t, gg(h, "DELETE", ggComponentPath(arn, ""), nil), 404, "ResourceNotFoundException")
	if ggCount(t, h.db, "aws_gg_components") != 1 {
		t.Fatal("the component must remain while a version is left")
	}
	expect(t, gg(h, "DELETE", ggComponentPath(ggVersionARN("us-east-1", "com.example.Hello", "1.10.0-beta.1"), ""), nil), 204, "")
	if ggCount(t, h.db, "aws_gg_components") != 0 || len(gg(h, "GET", "/greengrass/v2/components", nil).body["components"].([]any)) != 0 {
		t.Fatal("deleting the last version must remove the component")
	}
	expect(t, gg(h, "GET", ggComponentPath("arn:aws:greengrass:us-east-1:"+ggAcct+":components:com.example.Hello", "/versions"), nil), 404, "ResourceNotFoundException")
}

func TestGreengrassYAMLRecipeIsKeptAndConvertedInOrder(t *testing.T) {
	h := newHarness(t, greengrassV2)
	recipe := []byte("---\nRecipeFormatVersion: '2020-01-25'\nComponentName: com.example.Yaml\nComponentVersion: 2.0.0\nComponentConfiguration:\n  DefaultConfiguration:\n    Zeta: 1\n    Alpha: 1.5\n    Flag: true\n    Empty: null\nManifests:\n  - Platform:\n      os: '*'\n    Lifecycle:\n      run: &cmd echo hi\n      install: *cmd\n")
	expect(t, ggCreate(h, "us-east-1", recipe, nil), 201, "")
	arn := ggVersionARN("us-east-1", "com.example.Yaml", "2.0.0")
	same := gg(h, "GET", ggComponentPath(arn, ""), nil)
	raw, _ := base64.StdEncoding.DecodeString(str(same.body["recipe"]))
	if same.body["recipeOutputFormat"] != "YAML" || !bytes.Equal(raw, recipe) {
		t.Fatalf("a YAML recipe must come back as sent without recipeOutputFormat: %s", same.raw)
	}
	asJSON := gg(h, "GET", ggComponentPath(arn, "?recipeOutputFormat=JSON"), nil)
	text, _ := base64.StdEncoding.DecodeString(str(asJSON.body["recipe"]))
	want := `{"RecipeFormatVersion":"2020-01-25","ComponentName":"com.example.Yaml","ComponentVersion":"2.0.0","ComponentConfiguration":{"DefaultConfiguration":{"Zeta":1,"Alpha":1.5,"Flag":true,"Empty":null}},"Manifests":[{"Platform":{"os":"*"},"Lifecycle":{"run":"echo hi","install":"echo hi"}}]}`
	if string(text) != want {
		t.Fatalf("JSON rendering\n got %s\nwant %s", text, want)
	}
}

func TestGreengrassRecipeValidationRefusesBeforeStoring(t *testing.T) {
	h := newHarness(t, greengrassV2)
	big := strings.Repeat("x", ggRecipeBytes)
	cases := []struct {
		name   string
		recipe []byte
		input  map[string]any
	}{
		{"format version", ggRecipeJSON("a.b", "1.0.0", map[string]any{"RecipeFormatVersion": "2021-01-01"}), nil},
		{"missing name", ggRecipeJSON("a.b", "1.0.0", map[string]any{"ComponentName": nil}), nil},
		{"name too long", ggRecipeJSON(strings.Repeat("n", 129), "1.0.0", nil), nil},
		{"name colon", ggRecipeJSON("a:b", "1.0.0", nil), nil},
		{"name control", ggRecipeJSON("a\u0001b", "1.0.0", nil), nil},
		{"version not semver", ggRecipeJSON("a.b", "1.0", nil), nil},
		{"version leading zero", ggRecipeJSON("a.b", "01.0.0", nil), nil},
		{"version over 999999", ggRecipeJSON("a.b", "1000000.0.0", nil), nil},
		{"version too long", ggRecipeJSON("a.b", "1.0.0-"+strings.Repeat("a", 60), nil), nil},
		{"description not text", ggRecipeJSON("a.b", "1.0.0", map[string]any{"ComponentDescription": 3}), nil},
		{"manifests not list", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": map[string]any{}}), nil},
		{"manifest not object", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{"x"}}), nil},
		{"artifacts", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Artifacts": []any{map[string]any{"URI": "s3://bucket/key"}}}}}), nil},
		{"artifacts not list", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Artifacts": "s3://bucket/key"}}}), nil},
		{"empty manifest name", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Name": ""}}}), nil},
		{"platform not object", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Platform": "linux"}}}), nil},
		{"platform runtime", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Platform": map[string]any{"runtime": "aws_nucleus_classic"}}}}), nil},
		{"platform value form", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Platform": map[string]any{"os": "-linux"}}}}), nil},
		{"platform value type", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Platform": map[string]any{"os": 1}}}}), nil},
		{"platform half regex", ggRecipeJSON("a.b", "1.0.0", map[string]any{"Manifests": []any{map[string]any{"Platform": map[string]any{"os": "/linux"}}}}), nil},
		{"over 16 KB", ggRecipeJSON("a.b", "1.0.0", map[string]any{"ComponentDescription": big}), nil},
		{"NUL", append(ggRecipeJSON("a.b", "1.0.0", nil), 0), nil},
		{"JSON trailing data", append(ggRecipeJSON("a.b", "1.0.0", nil), []byte("]")...), nil},
		{"JSON list", []byte(`[1]`), nil},
		{"YAML two documents", []byte("RecipeFormatVersion: '2020-01-25'\nComponentName: a.b\nComponentVersion: 1.0.0\n---\nx: 1\n"), nil},
		{"YAML merge key", []byte("RecipeFormatVersion: '2020-01-25'\nComponentName: a.b\nComponentVersion: 1.0.0\nbase: &b {x: 1}\nother:\n  <<: *b\n"), nil},
		{"YAML binary", []byte("RecipeFormatVersion: '2020-01-25'\nComponentName: a.b\nComponentVersion: 1.0.0\nblob: !!binary aGk=\n"), nil},
		{"YAML infinity", []byte("RecipeFormatVersion: '2020-01-25'\nComponentName: a.b\nComponentVersion: 1.0.0\nn: .inf\n"), nil},
		{"YAML scalar", []byte("just text\n"), nil},
		{"YAML syntax", []byte("a: [\n"), nil},
		{"lambda function", nil, map[string]any{"lambdaFunction": map[string]any{"lambdaArn": "arn:aws:lambda:us-east-1:000000000000:function:f:1"}}},
		{"no recipe", nil, map[string]any{}},
		{"reserved tag", ggRecipeJSON("a.b", "1.0.0", nil), map[string]any{"tags": map[string]any{"aws:x": "y"}}},
		{"control in tag", ggRecipeJSON("a.b", "1.0.0", nil), map[string]any{"tags": map[string]any{"k": "v\u0000"}}},
	}
	tooMany := map[string]any{}
	for i := 0; i <= ggTagLimit; i++ {
		tooMany[fmt.Sprintf("k%d", i)] = "v"
	}
	cases = append(cases, struct {
		name   string
		recipe []byte
		input  map[string]any
	}{"51 tags", ggRecipeJSON("a.b", "1.0.0", nil), map[string]any{"tags": tooMany}})
	for _, c := range cases {
		input := map[string]any{}
		if c.recipe != nil {
			input["inlineRecipe"] = base64.StdEncoding.EncodeToString(c.recipe)
		}
		for k, v := range c.input {
			input[k] = v
		}
		got := gg(h, "POST", "/greengrass/v2/createComponentVersion", input)
		if got.status != 400 || got.code() != "ValidationException" {
			t.Fatalf("%s: want 400 ValidationException, got %d %s", c.name, got.status, got.raw)
		}
	}
	if state := ggState(t, h.db); state != "" {
		t.Fatalf("refused recipes stored state:\n%s", state)
	}
	for name, recipe := range map[string][]byte{
		"prerelease and build": ggRecipeJSON("a.ok", "1.0.0-rc.1+build.5", nil),
		"star and regex":       ggRecipeJSON("b.ok", "999999.0.0", map[string]any{"Manifests": []any{map[string]any{"Platform": map[string]any{"os": "*", "runtime": "aws_nucleus_lite", "architecture": "/.+/"}, "Artifacts": []any{}}}}),
		"no manifests":         ggRecipeJSON("c.ok", "0.0.1", map[string]any{"Manifests": nil, "ComponentDescription": nil, "ComponentPublisher": nil}),
		"exactly 16 KB":        ggPadRecipe(t, ggRecipeBytes),
	} {
		if got := gg(h, "POST", "/greengrass/v2/createComponentVersion", map[string]any{"inlineRecipe": base64.StdEncoding.EncodeToString(recipe)}); got.status != 201 {
			t.Fatalf("%s must be accepted: %d %s", name, got.status, got.raw)
		}
	}
}

// ggPadRecipe builds a valid recipe of exactly n bytes.
func ggPadRecipe(t *testing.T, n int) []byte {
	t.Helper()
	base := ggRecipeJSON("d.ok", "1.0.0", map[string]any{"ComponentDescription": ""})
	pad := n - len(base)
	out := ggRecipeJSON("d.ok", "1.0.0", map[string]any{"ComponentDescription": strings.Repeat("p", pad)})
	if len(out) != n {
		t.Fatalf("padded recipe is %d bytes", len(out))
	}
	return out
}

func TestGreengrassPublicComponentsAreRefusedNotFaked(t *testing.T) {
	h := newHarness(t, greengrassV2)
	expect(t, gg(h, "GET", "/greengrass/v2/components?scope=PUBLIC", nil), 400, "ValidationException")
	public := "arn:aws:greengrass:us-east-1:aws:components:aws.greengrass.Nucleus:versions:2.14.0"
	expect(t, gg(h, "GET", ggComponentPath(public, "/metadata"), nil), 400, "ValidationException")
	expect(t, gg(h, "GET", ggComponentPath("arn:aws:greengrass:us-east-1:aws:components:aws.greengrass.Nucleus", "/versions"), nil), 400, "ValidationException")
	expect(t, gg(h, "GET", "/tags/"+url.PathEscape(public), nil), 400, "ValidationException")
	if len(h.policy.calls) != 0 {
		t.Fatalf("refused input must not reach authorization: %v", h.policy.calls)
	}
	expect(t, gg(h, "GET", "/greengrass/v2/components?scope=PRIVATE", nil), 200, "")
}

func TestGreengrassComponentAuthorizationPrecedesDisclosureAndWrites(t *testing.T) {
	h := newHarness(t, greengrassV2)
	component := "arn:aws:greengrass:us-east-1:" + ggAcct + ":components:com.example.Auth"
	h.policy.deny["greengrass:CreateComponentVersion "+component] = true
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("com.example.Auth", "1.0.0", nil), nil), 403, "AccessDeniedException")
	if ggState(t, h.db) != "" {
		t.Fatal("a denied create stored state")
	}
	delete(h.policy.deny, "greengrass:CreateComponentVersion "+component)
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("com.example.Auth", "1.0.0", nil), nil), 201, "")
	arn := ggVersionARN("us-east-1", "com.example.Auth", "1.0.0")
	absent := ggVersionARN("us-east-1", "com.example.Auth", "9.9.9")
	for _, op := range []struct{ action, method, path string }{
		{"DescribeComponent", "GET", "/metadata"}, {"GetComponent", "GET", ""}, {"DeleteComponent", "DELETE", ""},
	} {
		h.policy.deny["greengrass:"+op.action] = true
		// A denial answers alike whether or not the version exists.
		expect(t, gg(h, op.method, ggComponentPath(arn, op.path), nil), 403, "AccessDeniedException")
		expect(t, gg(h, op.method, ggComponentPath(absent, op.path), nil), 403, "AccessDeniedException")
		delete(h.policy.deny, "greengrass:"+op.action)
	}
	h.policy.deny["greengrass:ListComponents *"] = true
	expect(t, gg(h, "GET", "/greengrass/v2/components", nil), 403, "AccessDeniedException")
	h.policy.deny["greengrass:ListComponentVersions "+component] = true
	expect(t, gg(h, "GET", ggComponentPath(component, "/versions"), nil), 403, "AccessDeniedException")
	if ggCount(t, h.db, "aws_gg_component_versions") != 1 {
		t.Fatal("a denied delete removed the version")
	}
	h.policy.calls = nil
	expect(t, gg(h, "GET", ggComponentPath(arn, "/metadata"), nil), 200, "")
	if len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin greengrass:DescribeComponent "+arn {
		t.Fatalf("DescribeComponent must be evaluated on the version ARN: %v", h.policy.calls)
	}
}

func TestGreengrassListsPageWithTokensBoundToTheirScope(t *testing.T) {
	h := newHarness(t, greengrassV2)
	for _, name := range []string{"p.one", "p.two", "p.three"} {
		expect(t, ggCreate(h, "us-east-1", ggRecipeJSON(name, "1.0.0", nil), nil), 201, "")
	}
	var names []string
	token := ""
	for page := 0; page < 4; page++ {
		path := "/greengrass/v2/components?maxResults=1"
		if token != "" {
			path += "&nextToken=" + token
		}
		got := gg(h, "GET", path, nil)
		expect(t, got, 200, "")
		for _, c := range got.body["components"].([]any) {
			names = append(names, str(c.(map[string]any)["componentName"]))
		}
		token = str(got.body["nextToken"])
		if token == "" {
			break
		}
	}
	if strings.Join(names, ",") != "p.one,p.two,p.three" {
		t.Fatalf("paged components %v", names)
	}
	expect(t, gg(h, "GET", "/greengrass/v2/components?nextToken=00000000000000000000000000000001", nil), 400, "ValidationException")
	for _, v := range []string{"1.1.0", "1.2.0"} {
		expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("p.one", v, nil), nil), 201, "")
	}
	component := "arn:aws:greengrass:us-east-1:" + ggAcct + ":components:p.one"
	first := gg(h, "GET", ggComponentPath(component, "/versions?maxResults=2"), nil)
	expect(t, first, 200, "")
	second := gg(h, "GET", ggComponentPath(component, "/versions?maxResults=2&nextToken="+str(first.body["nextToken"])), nil)
	expect(t, second, 200, "")
	if items := second.body["componentVersions"].([]any); len(items) != 1 || items[0].(map[string]any)["componentVersion"] != "1.0.0" || second.body["nextToken"] != nil {
		t.Fatalf("second page %s", second.raw)
	}
	other := "arn:aws:greengrass:us-east-1:" + ggAcct + ":components:p.two"
	expect(t, gg(h, "GET", ggComponentPath(other, "/versions?nextToken="+str(first.body["nextToken"])), nil), 400, "ValidationException")
}

func TestGreengrassRegionsAndRestartsKeepTheirOwnState(t *testing.T) {
	h := newHarness(t, greengrassV2)
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("r.one", "1.0.0", nil), nil), 201, "")
	east := ggVersionARN("us-east-1", "r.one", "1.0.0")
	if got := ggCall(h, "ap-northeast-1", "GET", "/greengrass/v2/components", nil); len(got.body["components"].([]any)) != 0 {
		t.Fatalf("another Region lists the component: %s", got.raw)
	}
	expect(t, ggCall(h, "ap-northeast-1", "GET", ggComponentPath(east, "/metadata"), nil), 404, "ResourceNotFoundException")
	expect(t, ggCall(h, "ap-northeast-1", "DELETE", ggComponentPath(east, ""), nil), 404, "ResourceNotFoundException")
	expect(t, ggCall(h, "ap-northeast-1", "POST", "/tags/"+url.PathEscape(east), map[string]any{"tags": map[string]any{"k": "v"}}), 404, "ResourceNotFoundException")
	// The same name and version is a separate component in another Region.
	expect(t, ggCreate(h, "ap-northeast-1", ggRecipeJSON("r.one", "1.0.0", nil), nil), 201, "")
	otherAccount := strings.Replace(east, ggAcct, "111111111111", 1)
	expect(t, gg(h, "GET", ggComponentPath(otherAccount, "/metadata"), nil), 404, "ResourceNotFoundException")

	restarted := newHarnessOnServices(t, h.db, greengrassV2)
	if got := gg(restarted, "GET", ggComponentPath(east, "/metadata"), nil); got.status != 200 || got.body["componentVersion"] != "1.0.0" {
		t.Fatalf("component lost on restart: %s", got.raw)
	}
}

// newHarnessOnServices serves the given services from an open database, as a
// restarted simulator does.
func newHarnessOnServices(t *testing.T, db *sql.DB, services ...*Service) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: ggAcct, DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, services)
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func TestGreengrassClientTokensReplayForEightHours(t *testing.T) {
	h := newHarness(t, greengrassV2)
	h.now = time.Date(2026, 12, 13, 0, 0, 0, 250_000_000, time.UTC)
	recipe := ggRecipeJSON("t.one", "1.0.0", nil)
	first := ggCreate(h, "us-east-1", recipe, map[string]any{"clientToken": "token-1"})
	expect(t, first, 201, "")
	h.now = h.now.Add(7 * time.Hour)
	replay := ggCreate(h, "us-east-1", recipe, map[string]any{"clientToken": "token-1"})
	expect(t, replay, 201, "")
	if replay.raw != first.raw {
		t.Fatalf("replay differs:\n%s\n%s", replay.raw, first.raw)
	}
	mismatch := ggCreate(h, "us-east-1", ggRecipeJSON("t.one", "2.0.0", nil), map[string]any{"clientToken": "token-1"})
	expect(t, mismatch, 409, "ConflictException")
	ggFields(t, mismatch, "clientToken", "token-1")
	// After 8 hours the token is forgotten and purged in the same write, so
	// reusing it creates a new version instead of colliding with the old row.
	h.now = h.now.Add(time.Hour + time.Millisecond)
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("t.one", "2.0.0", nil), map[string]any{"clientToken": "token-1"}), 201, "")
	if ggCount(t, h.db, "aws_gg_tokens") != 1 || ggCount(t, h.db, "aws_gg_component_versions") != 2 {
		t.Fatal("expired token was not replaced")
	}
	h.now = h.now.Add(16 * time.Hour)
	expect(t, ggCreate(h, "us-east-1", recipe, map[string]any{"clientToken": "token-1"}), 409, "ConflictException")
}

func TestGreengrassComponentQuotasAreDocumentedLimits(t *testing.T) {
	h := newHarness(t, greengrassV2)
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("q.full", "0.0.0", nil), nil), 201, "")
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_gg_component_versions SELECT 'us-east-1','q.full','1.0.'||i,'JSON','{}','{}',NULL,NULL,'[]','{}',0 FROM n`, ggVersionQuota-1))
	full := ggCreate(h, "us-east-1", ggRecipeJSON("q.full", "9.0.0", nil), nil)
	expect(t, full, 402, "ServiceQuotaExceededException")
	if full.body["quotaCode"] == nil || full.body["serviceCode"] != "greengrass" {
		t.Fatalf("modeled quota members missing: %s", full.raw)
	}
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_gg_components SELECT 'us-east-1','q.c'||i,-i,'{}' FROM n`, ggComponentQuota-1),
		`INSERT INTO aws_gg_component_versions SELECT region,name,'0.0.1','JSON','{}','{}',NULL,NULL,'[]','{}',0 FROM aws_gg_components WHERE name LIKE 'q.c%'`)
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("q.new", "1.0.0", nil), nil), 402, "ServiceQuotaExceededException")
	// The quota is per Region.
	expect(t, ggCreate(h, "ap-northeast-1", ggRecipeJSON("q.new", "1.0.0", nil), nil), 201, "")
	// A new version of an existing component is not a new component.
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("q.c1", "1.0.0", nil), nil), 201, "")
}

func TestGreengrassRecipeParserRefusesWhatItCannotRepresent(t *testing.T) {
	head := "RecipeFormatVersion: '2020-01-25'\nComponentName: a.b\nComponentVersion: 1.0.0\n"
	var bomb strings.Builder
	bomb.WriteString(head + "l0: &l0 [" + strings.Repeat("xxxxxxxxxx,", 9) + "x]\n")
	for i := 1; i < 8; i++ {
		fmt.Fprintf(&bomb, "l%d: &l%d [%s*l%d]\n", i, i, strings.Repeat(fmt.Sprintf("*l%d,", i-1), 9), i-1)
	}
	deep := head + "d: " + strings.Repeat("[", 70) + strings.Repeat("]", 70) + "\n"
	for name, recipe := range map[string]string{
		"JSON syntax":     `{"RecipeFormatVersion":`,
		"alias expansion": bomb.String(),
		"nesting":         deep,
		"integer key":     head + "1: x\n",
		"repeated key":    head + "x: 1\nx: 2\n",
		"custom tag":      head + "x: !custom 1\n",
	} {
		if _, err := ggParseRecipe([]byte(recipe)); err == nil {
			t.Fatalf("%s must be refused", name)
		} else if f, ok := err.(*fault); !ok || f.kind != "validation" {
			t.Fatalf("%s: want a validation fault, got %v", name, err)
		}
	}
	ok, err := ggParseRecipe([]byte(head + "t: 2001-12-14\nb: yes\nf: false\nh: 0x1F\n"))
	if err != nil {
		t.Fatal(err)
	}
	if string(ok.json) != `{"RecipeFormatVersion":"2020-01-25","ComponentName":"a.b","ComponentVersion":"1.0.0","t":"2001-12-14","b":"yes","f":false,"h":31}` {
		t.Fatalf("YAML scalars %s", ok.json)
	}
}

func TestGreengrassSemanticVersionPrecedence(t *testing.T) {
	ordered := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.0.1", "1.2.0", "1.10.0", "2.0.0"}
	for i := range ordered {
		for j := range ordered {
			got, want := ggSemverCompare(ordered[i], ordered[j]), ggSign(i-j)
			if got != want {
				t.Fatalf("compare %s %s = %d, want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
	if ggSemverCompare("1.0.0+a", "1.0.0+b") != 0 || !ggSemverLess("1.0.0+a", "1.0.0+b") || ggSemverLess("1.0.0+b", "1.0.0+a") {
		t.Fatal("build metadata has no precedence; text breaks the tie")
	}
	if ggSemverCompare("x", "y") != -1 {
		t.Fatal("unparsed versions compare as text")
	}
}

func TestGreengrassComponentWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for _, op := range []string{"create", "delete", "tag"} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: ggAcct, DefaultPrincipal: "simulator-admin",
				Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) }}, []*Service{greengrassV2})
			if err != nil {
				t.Fatal(err)
			}
			send := func(ctx context.Context, method, path string, body any) (int, string) {
				var raw []byte
				if body != nil {
					raw, _ = json.Marshal(body)
				}
				req := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
				sign(req, "greengrass", "us-east-1")
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, req)
				return recorder.Code, recorder.Body.String()
			}
			create := func(ctx context.Context, version string) (int, string) {
				return send(ctx, "POST", "/greengrass/v2/createComponentVersion", map[string]any{"clientToken": "t-" + strings.ReplaceAll(version, ".", "-"),
					"inlineRecipe": base64.StdEncoding.EncodeToString(ggRecipeJSON("f.c", version, nil)), "tags": map[string]any{"k": "v"}})
			}
			if code, body := create(context.Background(), "1.0.0"); code != 201 {
				t.Fatal(body)
			}
			arn := ggVersionARN("us-east-1", "f.c", "1.0.0")
			return func(ctx context.Context) error {
				var code int
				var body string
				switch op {
				case "create":
					code, body = create(ctx, "2.0.0")
				case "delete":
					code, body = send(ctx, "DELETE", ggComponentPath(arn, ""), nil)
				default:
					code, body = send(ctx, "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"x": "y"}})
				}
				if code >= 300 {
					return fmt.Errorf("status %d: %s", code, body)
				}
				return nil
			}
		}
		t.Run(op, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	}
}

func TestGreengrassDamagedRowsFailWithoutChange(t *testing.T) {
	h := newHarness(t, greengrassV2, iotCore)
	ggIoT(h, "us-east-1", "/things/core-1")
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("dmg.c", "1.0.0", nil), nil), 201, "")
	id := ggDeploymentID(t, ggDeploy(h, ggThingARN("us-east-1", "core-1"), map[string]any{"components": map[string]any{}}))
	expect(t, gg(h, "PUT", "/greengrass/things/core-1/connectivityInfo", map[string]any{"ConnectivityInfo": []any{}}), 200, "")
	arn := ggVersionARN("us-east-1", "dmg.c", "1.0.0")
	inject(t, h.db, "UPDATE aws_gg_component_versions SET tags='{', platforms='['",
		"UPDATE aws_gg_deployments SET components='[', tags='[', policies='[', job='['",
		"UPDATE aws_gg_connectivity SET info='{'")
	before := ggState(t, h.db)
	for _, r := range []reply{
		gg(h, "GET", ggComponentPath(arn, "/metadata"), nil),
		gg(h, "GET", ggComponentPath(arn, ""), nil),
		gg(h, "GET", "/greengrass/v2/components", nil),
		gg(h, "GET", "/greengrass/v2/deployments/"+id, nil),
		gg(h, "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"a": "b"}}),
		gg(h, "GET", "/greengrass/things/core-1/connectivityInfo", nil),
	} {
		expect(t, r, 500, "InternalServerException")
	}
	if ggState(t, h.db) != before {
		t.Fatal("a damaged row was changed")
	}
}

func TestGreengrassRefusesRecipeShapesAndStaleOrPublicTargets(t *testing.T) {
	h := newHarness(t, greengrassV2)
	head := "RecipeFormatVersion: '2020-01-25'\nComponentName: a.b\nComponentVersion: 1.0.0\n"
	for name, recipe := range map[string]string{
		"YAML list":        "- RecipeFormatVersion: '2020-01-25'\n",
		"YAML scalar":      "'2020-01-25'\n",
		"bad boolean":      head + "ComponentDescription: !!bool maybe\n",
		"integer overflow": head + "n: !!int 99999999999999999999999\n",
	} {
		expect(t, ggCreate(h, "us-east-1", []byte(recipe), nil), 400, "ValidationException")
		if ggState(t, h.db) != "" {
			t.Fatalf("%s stored state", name)
		}
	}
	public := "arn:aws:greengrass:us-east-1:aws:components:aws.greengrass.Nucleus:versions:2.14.0"
	expect(t, gg(h, "DELETE", ggComponentPath(public, ""), nil), 400, "ValidationException")
	expect(t, gg(h, "GET", ggComponentPath(public, ""), nil), 400, "ValidationException")
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0"} {
		expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("s.c", v, nil), nil), 201, "")
	}
	component := "arn:aws:greengrass:us-east-1:" + ggAcct + ":components:s.c"
	page := gg(h, "GET", ggComponentPath(component, "/versions?maxResults=2"), nil)
	expect(t, page, 200, "")
	for _, v := range []string{"1.1.0", "1.2.0"} {
		expect(t, gg(h, "DELETE", ggComponentPath(ggVersionARN("us-east-1", "s.c", v), ""), nil), 204, "")
	}
	// The token pointed past versions that no longer exist.
	expect(t, gg(h, "GET", ggComponentPath(component, "/versions?nextToken="+str(page.body["nextToken"])), nil), 400, "ValidationException")
}
