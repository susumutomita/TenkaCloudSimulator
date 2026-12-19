package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// lwCatalogJSON is an operator-supplied local workload definition written the
// way the documented file is.
const lwCatalogJSON = `{"workloads":[
 {"workloadName":"LocalApp","displayName":"Local application","description":"Operator definition","documentationUrl":"https://example.com/doc","status":"ACTIVE",
  "deploymentPatterns":[
   {"deploymentPatternName":"Single","displayName":"Single instance","status":"ACTIVE","workloadVersionName":"v2026-01","specifications":[
     {"name":"KeyPairName","required":"Yes","description":"EC2 key pair name."},
     {"name":"EnableEbsVolumeEncryption","required":"Yes","allowedValues":["Yes","No"]},
     {"name":"EbsKmsKeyArn","required":"Yes","conditionals":[{"name":"EnableEbsVolumeEncryption","comparator":"Equal","value":"Yes"}]},
     {"name":"InstallSoftware","required":"No","allowedValues":["Yes","No"]},
     {"name":"MediaUri","required":"Yes","conditionals":[{"name":"InstallSoftware","comparator":"NotEqual","value":"No"}]},
     {"name":"Timezone","required":"No"}]},
   {"deploymentPatternName":"Retired","status":"INACTIVE","specifications":[{"name":"KeyPairName","required":"No"}]}]},
 {"workloadName":"Old","status":"DISABLED","deploymentPatterns":[{"deploymentPatternName":"Single","status":"ACTIVE","specifications":[{"name":"KeyPairName","required":"No"}]}]},
 {"workloadName":"Third","status":"ACTIVE","deploymentPatterns":[]}]}`

func lwValidSpecs() map[string]any {
	return map[string]any{"KeyPairName": "local-key", "EnableEbsVolumeEncryption": "No", "InstallSoftware": "No"}
}

func lwHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, launchWizard)
	// Non-zero milliseconds so a stored timestamp truncated to seconds is noticed.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	lwRestart(t, h, lwCatalogJSON)
	return h
}

// lwRestart builds a new engine over the same database, as a process restart does.
func lwRestart(t *testing.T, h *harness, catalog string) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.LaunchWizard = nil
	if catalog != "" {
		parsed, err := ParseLaunchWizardCatalog([]byte(catalog))
		if err != nil {
			t.Fatal(err)
		}
		cfg.LaunchWizard = parsed
	}
	engine, err := New(h.db, cfg, []*Service{launchWizard})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func (h *harness) lwIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "launchwizard", region)
	return h.do(req)
}

func (h *harness) lw(op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	return h.lwIn("us-east-1", "POST", "/"+strings.ToLower(op[:1])+op[1:], input)
}

func (h *harness) lwCreate(name string, extra map[string]any) reply {
	h.t.Helper()
	in := map[string]any{"workloadName": "LocalApp", "deploymentPatternName": "Single", "name": name, "specifications": lwValidSpecs()}
	for k, v := range extra {
		in[k] = v
	}
	return h.lw("CreateDeployment", in)
}

func lwCount(t *testing.T, h *harness, table string) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func lwTagPath(arn string) string { return "/tags/" + url.PathEscape(arn) }

func TestLaunchWizardOperatorFileIsValidatedWhole(t *testing.T) {
	if _, err := ParseLaunchWizardCatalog([]byte(lwCatalogJSON)); err != nil {
		t.Fatal(err)
	}
	pattern := func(spec string) string {
		return `{"workloads":[{"workloadName":"W","status":"ACTIVE","deploymentPatterns":[{"deploymentPatternName":"P","status":"ACTIVE","specifications":[` + spec + `]}]}]}`
	}
	long := strings.Repeat("x", lwMaxText+1)
	for name, doc := range map[string]string{
		"unknown member":         `{"workloads":[],"extra":1}`,
		"case mismatch":          `{"Workloads":[]}`,
		"duplicate key":          `{"workloads":[],"workloads":[]}`,
		"trailing document":      `{"workloads":[]}{}`,
		"not json":               `{"workloads":[`,
		"missing workloads":      `{}`,
		"wrong type":             `{"workloads":{}}`,
		"bad workload name":      `{"workloads":[{"workloadName":"1abc","status":"ACTIVE","deploymentPatterns":[]}]}`,
		"duplicate workload":     `{"workloads":[{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[]},{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[]}]}`,
		"bad workload status":    `{"workloads":[{"workloadName":"A","status":"active","deploymentPatterns":[]}]}`,
		"missing patterns":       `{"workloads":[{"workloadName":"A","status":"ACTIVE"}]}`,
		"long description":       `{"workloads":[{"workloadName":"A","status":"ACTIVE","description":"` + long + `","deploymentPatterns":[]}]}`,
		"long pattern text":      `{"workloads":[{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[{"deploymentPatternName":"P","status":"ACTIVE","statusMessage":"` + long + `","specifications":[{"name":"abc","required":"No"}]}]}]}`,
		"long field text":        pattern(`{"name":"abc","required":"No","description":"` + long + `"}`),
		"long allowed value":     pattern(`{"name":"abc","required":"No","allowedValues":["` + strings.Repeat("v", lwMaxValue+1) + `"]}`),
		"bad pattern name":       `{"workloads":[{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[{"deploymentPatternName":"-x","status":"ACTIVE","specifications":[{"name":"abc","required":"No"}]}]}]}`,
		"duplicate pattern":      `{"workloads":[{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[{"deploymentPatternName":"P","status":"ACTIVE","specifications":[{"name":"abc","required":"No"}]},{"deploymentPatternName":"P","status":"ACTIVE","specifications":[{"name":"abc","required":"No"}]}]}]}`,
		"bad pattern status":     `{"workloads":[{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[{"deploymentPatternName":"P","status":"GONE","specifications":[{"name":"abc","required":"No"}]}]}]}`,
		"short version name":     `{"workloads":[{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[{"deploymentPatternName":"P","status":"ACTIVE","workloadVersionName":"v1","specifications":[{"name":"abc","required":"No"}]}]}]}`,
		"no specifications":      pattern(``),
		"short field name":       pattern(`{"name":"ab","required":"No"}`),
		"field name pattern":     pattern(`{"name":"a b c","required":"No"}`),
		"duplicate field":        pattern(`{"name":"abc","required":"No"},{"name":"abc","required":"No"}`),
		"required true":          pattern(`{"name":"abc","required":"true"}`),
		"empty allowed values":   pattern(`{"name":"abc","required":"No","allowedValues":[]}`),
		"duplicate allowed":      pattern(`{"name":"abc","required":"No","allowedValues":["a","a"]}`),
		"empty allowed value":    pattern(`{"name":"abc","required":"No","allowedValues":[""]}`),
		"empty conditionals":     pattern(`{"name":"abc","required":"No","conditionals":[]}`),
		"bad comparator":         pattern(`{"name":"abc","required":"No"},{"name":"def","required":"Yes","conditionals":[{"name":"abc","comparator":"Equals","value":"x"}]}`),
		"empty condition value":  pattern(`{"name":"abc","required":"No"},{"name":"def","required":"Yes","conditionals":[{"name":"abc","comparator":"Equal","value":""}]}`),
		"condition on itself":    pattern(`{"name":"abc","required":"Yes","conditionals":[{"name":"abc","comparator":"Equal","value":"x"}]}`),
		"condition unknown name": pattern(`{"name":"abc","required":"Yes","conditionals":[{"name":"zzz","comparator":"Equal","value":"x"}]}`),
		"six conditionals":       pattern(`{"name":"abc","required":"No"},{"name":"def","required":"Yes","conditionals":[` + strings.Repeat(`{"name":"abc","comparator":"Equal","value":"x"},`, 5) + `{"name":"abc","comparator":"Equal","value":"x"}]}`),
		"too deep":               `{"workloads":[[[[[[[[[[[[]]]]]]]]]]]]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseLaunchWizardCatalog([]byte(doc)); err == nil {
				t.Fatalf("accepted %s", doc)
			}
		})
	}
	t.Run("limits", func(t *testing.T) {
		var workloads []string
		for i := 0; i <= lwMaxWorkloads; i++ {
			workloads = append(workloads, fmt.Sprintf(`{"workloadName":"W%d","status":"ACTIVE","deploymentPatterns":[]}`, i))
		}
		if _, err := ParseLaunchWizardCatalog([]byte(`{"workloads":[` + strings.Join(workloads, ",") + `]}`)); err == nil {
			t.Fatal("accepted too many workloads")
		}
		if _, err := ParseLaunchWizardCatalog([]byte(`{"workloads":[` + strings.Join(workloads[:lwMaxWorkloads], ",") + `]}`)); err != nil {
			t.Fatalf("refused %d workloads: %v", lwMaxWorkloads, err)
		}
		var patterns, fields []string
		for i := 0; i <= lwMaxPatterns; i++ {
			patterns = append(patterns, fmt.Sprintf(`{"deploymentPatternName":"P%d","status":"ACTIVE","specifications":[{"name":"abc","required":"No"}]}`, i))
			fields = append(fields, fmt.Sprintf(`{"name":"f%03d","required":"No"}`, i))
		}
		if _, err := ParseLaunchWizardCatalog([]byte(`{"workloads":[{"workloadName":"A","status":"ACTIVE","deploymentPatterns":[` + strings.Join(patterns, ",") + `]}]}`)); err == nil {
			t.Fatal("accepted too many patterns")
		}
		if _, err := ParseLaunchWizardCatalog([]byte(pattern(strings.Join(fields, ",")))); err == nil {
			t.Fatal("accepted too many specification fields")
		}
		if _, err := ParseLaunchWizardCatalog([]byte(pattern(strings.Join(fields[:lwMaxFields], ",")))); err != nil {
			t.Fatalf("refused %d fields: %v", lwMaxFields, err)
		}
		if _, err := ParseLaunchWizardCatalog(make([]byte, lwFileLimit+1)); err == nil {
			t.Fatal("accepted an oversized document")
		}
	})
	t.Run("files", func(t *testing.T) {
		dir := t.TempDir()
		good := filepath.Join(dir, "good.json")
		if err := os.WriteFile(good, []byte(lwCatalogJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		if c, err := LoadLaunchWizardCatalog(good); err != nil || len(c.Workloads) != 3 {
			t.Fatalf("load: %v", err)
		}
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(good, link); err != nil {
			t.Fatal(err)
		}
		big := filepath.Join(dir, "big.json")
		if err := os.WriteFile(big, make([]byte, lwFileLimit+1), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{filepath.Join(dir, "missing.json"), link, big, dir} {
			if _, err := LoadLaunchWizardCatalog(path); err == nil {
				t.Fatalf("loaded %s", path)
			}
		}
	})
}

func TestLaunchWizardWorkloadDefinitionsAreServedFromTheOperatorFile(t *testing.T) {
	h := lwHarness(t)
	r := h.lw("ListWorkloads", map[string]any{"maxResults": 1})
	expect(t, r, 200, "")
	items := r.body["workloads"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["workloadName"] != "LocalApp" || items[0].(map[string]any)["displayName"] != "Local application" {
		t.Fatalf("first page: %s", r.raw)
	}
	token := str(r.body["nextToken"])
	r = h.lw("ListWorkloads", map[string]any{"maxResults": 1, "nextToken": token})
	if items := r.body["workloads"].([]any); len(items) != 1 || items[0].(map[string]any)["workloadName"] != "Old" {
		t.Fatalf("second page: %s", r.raw)
	}
	r = h.lw("ListWorkloads", map[string]any{"maxResults": 1, "nextToken": str(r.body["nextToken"])})
	if items := r.body["workloads"].([]any); len(items) != 1 || items[0].(map[string]any)["workloadName"] != "Third" || r.body["nextToken"] != nil {
		t.Fatalf("last page: %s", r.raw)
	}
	r = h.lw("ListWorkloads", nil)
	if len(r.body["workloads"].([]any)) != 3 || r.body["nextToken"] != nil {
		t.Fatalf("default page: %s", r.raw)
	}
	// A token is bound to its operation.
	expect(t, h.lw("ListWorkloadDeploymentPatterns", map[string]any{"workloadName": "LocalApp", "nextToken": token}), 400, "ValidationException")
	expect(t, h.lw("ListWorkloads", map[string]any{"nextToken": "nonsense"}), 400, "ValidationException")

	r = h.lw("GetWorkload", map[string]any{"workloadName": "LocalApp"})
	expect(t, r, 200, "")
	w := r.body["workload"].(map[string]any)
	if w["status"] != "ACTIVE" || w["documentationUrl"] != "https://example.com/doc" || w["description"] != "Operator definition" || w["iconUrl"] != nil {
		t.Fatalf("workload: %s", r.raw)
	}
	expect(t, h.lw("GetWorkload", map[string]any{"workloadName": "Missing"}), 404, "ResourceNotFoundException")

	r = h.lw("ListWorkloadDeploymentPatterns", map[string]any{"workloadName": "LocalApp", "maxResults": 1})
	patterns := r.body["workloadDeploymentPatterns"].([]any)
	first := patterns[0].(map[string]any)
	if len(patterns) != 1 || first["deploymentPatternName"] != "Single" || first["workloadVersionName"] != "v2026-01" || first["specifications"] != nil || r.body["nextToken"] == nil {
		t.Fatalf("patterns: %s", r.raw)
	}
	r = h.lw("ListWorkloadDeploymentPatterns", map[string]any{"workloadName": "LocalApp", "maxResults": 1, "nextToken": str(r.body["nextToken"])})
	if p := r.body["workloadDeploymentPatterns"].([]any); len(p) != 1 || p[0].(map[string]any)["status"] != "INACTIVE" {
		t.Fatalf("patterns page 2: %s", r.raw)
	}
	r = h.lw("ListWorkloadDeploymentPatterns", map[string]any{"workloadName": "Third"})
	if p := r.body["workloadDeploymentPatterns"].([]any); len(p) != 0 {
		t.Fatalf("empty patterns: %s", r.raw)
	}
	expect(t, h.lw("ListWorkloadDeploymentPatterns", map[string]any{"workloadName": "Missing"}), 404, "ResourceNotFoundException")

	r = h.lw("GetWorkloadDeploymentPattern", map[string]any{"workloadName": "LocalApp", "deploymentPatternName": "Single"})
	expect(t, r, 200, "")
	specs := r.body["workloadDeploymentPattern"].(map[string]any)["specifications"].([]any)
	kms := specs[2].(map[string]any)
	if len(specs) != 6 || kms["name"] != "EbsKmsKeyArn" || kms["required"] != "Yes" ||
		kms["conditionals"].([]any)[0].(map[string]any)["comparator"] != "Equal" ||
		specs[1].(map[string]any)["allowedValues"].([]any)[1] != "No" || specs[0].(map[string]any)["description"] != "EC2 key pair name." {
		t.Fatalf("pattern: %s", r.raw)
	}
	expect(t, h.lw("GetWorkloadDeploymentPattern", map[string]any{"workloadName": "LocalApp", "deploymentPatternName": "Missing"}), 404, "ResourceNotFoundException")
	expect(t, h.lw("GetWorkloadDeploymentPattern", map[string]any{"workloadName": "Missing", "deploymentPatternName": "Single"}), 404, "ResourceNotFoundException")

	// Without the file there are no workloads at all.
	lwRestart(t, h, "")
	r = h.lw("ListWorkloads", nil)
	expect(t, r, 200, "")
	if len(r.body["workloads"].([]any)) != 0 {
		t.Fatalf("workloads without a file: %s", r.raw)
	}
	expect(t, h.lw("GetWorkload", map[string]any{"workloadName": "LocalApp"}), 404, "ResourceNotFoundException")
	expect(t, h.lwCreate("d", nil), 404, "ResourceNotFoundException")
}

func TestLaunchWizardCreateRefusesInvalidSpecificationsWithoutWriting(t *testing.T) {
	h := lwHarness(t)
	with := func(changes map[string]any) map[string]any {
		specs := lwValidSpecs()
		for k, v := range changes {
			if v == nil {
				delete(specs, k)
			} else {
				specs[k] = v
			}
		}
		return map[string]any{"specifications": specs}
	}
	for name, tc := range map[string]struct {
		extra   map[string]any
		status  int
		code    string
		message string
	}{
		"missing required":          {with(map[string]any{"KeyPairName": nil}), 400, "ValidationException", "KeyPairName is required"},
		"value not allowed":         {with(map[string]any{"EnableEbsVolumeEncryption": "Maybe"}), 400, "ValidationException", "EnableEbsVolumeEncryption must be one of"},
		"conditional Equal holds":   {with(map[string]any{"EnableEbsVolumeEncryption": "Yes"}), 400, "ValidationException", "EbsKmsKeyArn is required"},
		"conditional NotEqual":      {with(map[string]any{"InstallSoftware": "Yes"}), 400, "ValidationException", "MediaUri is required"},
		"NotEqual when absent":      {with(map[string]any{"InstallSoftware": nil}), 400, "ValidationException", "MediaUri is required"},
		"unknown specification":     {with(map[string]any{"Extra": "x"}), 400, "ValidationException", "Extra is not a specification"},
		"inactive pattern":          {map[string]any{"deploymentPatternName": "Retired"}, 400, "ValidationException", "ACTIVE"},
		"disabled workload":         {map[string]any{"workloadName": "Old"}, 400, "ValidationException", "ACTIVE"},
		"unknown workload":          {map[string]any{"workloadName": "Missing"}, 404, "ResourceNotFoundException", "workload"},
		"unknown pattern":           {map[string]any{"deploymentPatternName": "Missing"}, 404, "ResourceNotFoundException", "pattern"},
		"reserved tag key":          {map[string]any{"tags": map[string]any{"aws:owner": "x"}}, 400, "ValidationException", "aws:"},
		"model name pattern":        {map[string]any{"name": "has space"}, 400, "ValidationException", ""},
		"model specification key":   {with(map[string]any{"a b": "x"}), 400, "ValidationException", ""},
		"empty specifications":      {map[string]any{"specifications": map[string]any{}}, 400, "ValidationException", ""},
		"model specification value": {with(map[string]any{"Timezone": strings.Repeat("x", 1501)}), 400, "ValidationException", ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := h.lwCreate("bad", tc.extra)
			expect(t, r, tc.status, tc.code)
			if !strings.Contains(str(r.body["message"]), tc.message) {
				t.Fatalf("message: %s", r.raw)
			}
			if lwCount(t, h, "aws_lw_deployments") != 0 || lwCount(t, h, "aws_lw_events") != 0 {
				t.Fatal("a refused create wrote state")
			}
		})
	}
	// Every problem is reported at once.
	r := h.lwCreate("bad", with(map[string]any{"KeyPairName": nil, "Extra": "x"}))
	if msg := str(r.body["message"]); !strings.Contains(msg, "KeyPairName is required") || !strings.Contains(msg, "Extra is not") {
		t.Fatalf("combined: %s", r.raw)
	}
	// The conditions that do not hold leave the field optional.
	expect(t, h.lwCreate("ok", with(map[string]any{"InstallSoftware": "No"})), 200, "")
	expect(t, h.lwCreate("ok", with(map[string]any{"InstallSoftware": "Yes", "MediaUri": "s3://bucket/media", "EnableEbsVolumeEncryption": "Yes", "EbsKmsKeyArn": "key"})), 200, "")
}

func TestLaunchWizardDeploymentIsRecordedAsNotProvisioned(t *testing.T) {
	h := lwHarness(t)
	r := h.lwCreate("first", map[string]any{"tags": map[string]any{"team": "a"}})
	expect(t, r, 200, "")
	id := str(r.body["deploymentId"])
	if !lwDeploymentID.MatchString(id) || len(id) != 36 {
		t.Fatalf("id %q", id)
	}
	r = h.lw("GetDeployment", map[string]any{"deploymentId": id})
	expect(t, r, 200, "")
	d := r.body["deployment"].(map[string]any)
	created, ok := d["createdAt"].(json.Number)
	if !ok || created.String() != "1793966400.123" {
		t.Fatalf("createdAt must be epoch seconds with milliseconds: %s", r.raw)
	}
	if d["status"] != "FAILED" || d["deploymentArn"] != "arn:aws:launchwizard:us-east-1:000000000000:deployment/"+id || d["name"] != "first" ||
		d["patternName"] != "Single" || d["workloadName"] != "LocalApp" || d["specifications"].(map[string]any)["KeyPairName"] != "local-key" ||
		d["tags"].(map[string]any)["team"] != "a" || d["resourceGroup"] != nil || d["deletedAt"] != nil {
		t.Fatalf("deployment: %s", r.raw)
	}
	r = h.lw("ListDeploymentEvents", map[string]any{"deploymentId": id})
	expect(t, r, 200, "")
	events := r.body["deploymentEvents"].([]any)
	if len(events) != 2 {
		t.Fatalf("events: %s", r.raw)
	}
	validation, provisioning := events[0].(map[string]any), events[1].(map[string]any)
	if validation["name"] != "SpecificationValidation" || validation["status"] != "COMPLETED" || validation["statusReason"] != nil ||
		provisioning["name"] != "ResourceProvisioning" || provisioning["status"] != "FAILED" || provisioning["statusReason"] != lwNotProvisioned {
		t.Fatalf("events: %s", r.raw)
	}
	if ts, ok := provisioning["timestamp"].(json.Number); !ok || ts.String() != "1793966400.123" {
		t.Fatalf("event timestamp: %s", r.raw)
	}
	r = h.lw("ListDeploymentEvents", map[string]any{"deploymentId": id, "maxResults": 1})
	if len(r.body["deploymentEvents"].([]any)) != 1 || r.body["nextToken"] == nil {
		t.Fatalf("event page: %s", r.raw)
	}
	r = h.lw("ListDeploymentEvents", map[string]any{"deploymentId": id, "maxResults": 1, "nextToken": str(r.body["nextToken"])})
	if e := r.body["deploymentEvents"].([]any); len(e) != 1 || e[0].(map[string]any)["status"] != "FAILED" || r.body["nextToken"] != nil {
		t.Fatalf("event page 2: %s", r.raw)
	}
	r = h.lw("ListDeployments", nil)
	list := r.body["deployments"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["status"] != "FAILED" || list[0].(map[string]any)["id"] != id {
		t.Fatalf("list: %s", r.raw)
	}
	if _, ok := list[0].(map[string]any)["createdAt"].(json.Number); !ok {
		t.Fatalf("list createdAt: %s", r.raw)
	}
	expect(t, h.lw("GetDeployment", map[string]any{"deploymentId": "missing-1"}), 404, "ResourceNotFoundException")
	expect(t, h.lw("ListDeploymentEvents", map[string]any{"deploymentId": "missing-1"}), 404, "ResourceNotFoundException")
	expect(t, h.lw("GetDeployment", map[string]any{"deploymentId": "bad id"}), 400, "ValidationException")
	expect(t, h.lw("ListDeploymentEvents", map[string]any{"deploymentId": id, "maxResults": 101}), 400, "ValidationException")

	// Delete removes the deployment and its events at once.
	r = h.lw("DeleteDeployment", map[string]any{"deploymentId": id})
	expect(t, r, 200, "")
	if r.body["status"] != "DELETED" {
		t.Fatalf("delete: %s", r.raw)
	}
	if lwCount(t, h, "aws_lw_deployments") != 0 || lwCount(t, h, "aws_lw_events") != 0 {
		t.Fatal("delete left rows")
	}
	expect(t, h.lw("GetDeployment", map[string]any{"deploymentId": id}), 404, "ResourceNotFoundException")
	expect(t, h.lw("DeleteDeployment", map[string]any{"deploymentId": id}), 404, "ResourceNotFoundException")
}

func TestLaunchWizardDryRunAuthorizesAndValidatesWithoutWriting(t *testing.T) {
	h := lwHarness(t)
	dry := map[string]any{"dryRun": true}
	r := h.lwCreate("dry", dry)
	expect(t, r, 400, "DryRunOperation")
	expect(t, h.lwCreate("dry", map[string]any{"dryRun": true, "specifications": map[string]any{"Extra": "x"}}), 400, "ValidationException")
	expect(t, h.lwCreate("dry", map[string]any{"dryRun": true, "workloadName": "Missing"}), 404, "ResourceNotFoundException")
	h.policy.deny["launchwizard:TagResource"] = true
	expect(t, h.lwCreate("dry", dry), 400, "DryRunOperation")
	expect(t, h.lwCreate("dry", map[string]any{"dryRun": true, "tags": map[string]any{"k": "v"}}), 400, "UnauthorizedOperation")
	h.policy.deny["launchwizard:CreateDeployment"] = true
	// A denied caller learns nothing about the specifications or workloads.
	expect(t, h.lwCreate("dry", map[string]any{"dryRun": true, "workloadName": "Missing"}), 400, "UnauthorizedOperation")
	expect(t, h.lwCreate("dry", map[string]any{"dryRun": false}), 403, "AccessDeniedException")
	if lwCount(t, h, "aws_lw_deployments") != 0 {
		t.Fatal("a dry run wrote state")
	}
}

// lwDecisions lets one test answer allowed, implicitDeny or explicit-deny.
func lwDecisions(h *harness, decide func(action, resource string) string) {
	h.engine.cfg.Authorize = func(_ context.Context, principal, action, resource string) (string, error) {
		h.policy.mu.Lock()
		h.policy.calls = append(h.policy.calls, principal+" "+action+" "+resource)
		h.policy.mu.Unlock()
		return decide(action, resource), nil
	}
}

func TestLaunchWizardAuthorizationUsesTheReferenceActionsBeforeDisclosure(t *testing.T) {
	h := lwHarness(t)
	id := str(h.lwCreate("kept", nil).body["deploymentId"])
	arn := "arn:aws:launchwizard:us-east-1:000000000000:deployment/" + id
	h.policy.calls = nil
	expect(t, h.lwCreate("tagged", map[string]any{"tags": map[string]any{"k": "v"}}), 200, "")
	if len(h.policy.calls) != 2 || !strings.HasSuffix(h.policy.calls[0], " launchwizard:CreateDeployment "+strings.TrimSuffix(strings.Fields(h.policy.calls[1])[2], "")) ||
		!strings.Contains(h.policy.calls[1], " launchwizard:TagResource arn:aws:launchwizard:us-east-1:000000000000:deployment/") {
		t.Fatalf("tagged create calls: %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, h.lwCreate("untagged", nil), 200, "")
	if len(h.policy.calls) != 1 || !strings.Contains(h.policy.calls[0], " launchwizard:CreateDeployment arn:aws:launchwizard:us-east-1:000000000000:deployment/") {
		t.Fatalf("untagged create calls: %v", h.policy.calls)
	}
	checks := []struct {
		op, method, path, resource string
		input                      map[string]any
	}{
		{"GetDeployment", "POST", "/getDeployment", arn, map[string]any{"deploymentId": id}},
		{"DeleteDeployment", "POST", "/deleteDeployment", arn, map[string]any{"deploymentId": id}},
		{"ListDeployments", "POST", "/listDeployments", "*", map[string]any{}},
		{"ListDeploymentEvents", "POST", "/listDeploymentEvents", "*", map[string]any{"deploymentId": id}},
		{"ListWorkloads", "POST", "/listWorkloads", "*", map[string]any{}},
		{"GetWorkload", "POST", "/getWorkload", "*", map[string]any{"workloadName": "LocalApp"}},
		{"ListWorkloadDeploymentPatterns", "POST", "/listWorkloadDeploymentPatterns", "*", map[string]any{"workloadName": "LocalApp"}},
		{"GetWorkloadDeploymentPattern", "POST", "/getWorkloadDeploymentPattern", "*", map[string]any{"workloadName": "LocalApp", "deploymentPatternName": "Single"}},
		{"ListTagsForResource", "GET", lwTagPath(arn), arn, nil},
		{"TagResource", "POST", lwTagPath(arn), arn, map[string]any{"tags": map[string]any{"a": "b"}}},
		{"UntagResource", "DELETE", lwTagPath(arn) + "?tagKeys=a", arn, nil},
		{"CreateDeployment", "POST", "/createDeployment", "", map[string]any{"workloadName": "LocalApp", "deploymentPatternName": "Single", "name": "n", "specifications": lwValidSpecs()}},
	}
	for _, decision := range []string{"explicit-deny", "implicitDeny"} {
		for _, c := range checks {
			t.Run(decision+"/"+c.op, func(t *testing.T) {
				lwDecisions(h, func(action, resource string) string {
					if action == "launchwizard:"+c.op {
						return decision
					}
					return "allowed"
				})
				h.policy.calls = nil
				before := lwCount(t, h, "aws_lw_deployments")
				var body any
				if c.input != nil {
					body = c.input
				}
				r := h.lwIn("us-east-1", c.method, c.path, body)
				expect(t, r, 403, "AccessDeniedException")
				if lwCount(t, h, "aws_lw_deployments") != before {
					t.Fatal("a denied call changed state")
				}
				want := " launchwizard:" + c.op + " " + c.resource
				if len(h.policy.calls) != 1 || !strings.Contains(h.policy.calls[0], want) {
					t.Fatalf("calls %v, want %q", h.policy.calls, want)
				}
				// Denial comes before the lookup of a missing deployment.
				if c.resource == arn {
					missing := strings.ReplaceAll(c.path, url.PathEscape(id), url.PathEscape("missing-1"))
					var input any
					if c.input != nil {
						copied := map[string]any{}
						for k, v := range c.input {
							copied[k] = v
						}
						if _, ok := copied["deploymentId"]; ok {
							copied["deploymentId"] = "missing-1"
						}
						input = copied
					}
					expect(t, h.lwIn("us-east-1", c.method, missing, input), 403, "AccessDeniedException")
				}
			})
		}
	}
	// A tagged create denied only TagResource is refused whole.
	lwDecisions(h, func(action, _ string) string {
		if action == "launchwizard:TagResource" {
			return "explicit-deny"
		}
		return "allowed"
	})
	before := lwCount(t, h, "aws_lw_deployments")
	expect(t, h.lwCreate("t", map[string]any{"tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
	expect(t, h.lwCreate("t", nil), 200, "")
	if lwCount(t, h, "aws_lw_deployments") != before+1 {
		t.Fatal("the TagResource denial wrote a deployment")
	}
	// The deployment survives every denied call above.
	lwDecisions(h, func(string, string) string { return "allowed" })
	expect(t, h.lw("GetDeployment", map[string]any{"deploymentId": id}), 200, "")
}

func TestLaunchWizardActiveDeploymentQuotaIsPerRegion(t *testing.T) {
	h := lwHarness(t)
	var first string
	for i := 0; i < lwActiveDeployments; i++ {
		r := h.lwCreate(fmt.Sprintf("d%d", i), nil)
		expect(t, r, 200, "")
		if i == 0 {
			first = str(r.body["deploymentId"])
		}
	}
	r := h.lwCreate("over", nil)
	expect(t, r, 400, "ResourceLimitException")
	if lwCount(t, h, "aws_lw_deployments") != lwActiveDeployments {
		t.Fatal("the refused create wrote a row")
	}
	// Another Region has its own quota.
	in := map[string]any{"workloadName": "LocalApp", "deploymentPatternName": "Single", "name": "tokyo", "specifications": lwValidSpecs()}
	expect(t, h.lwIn("ap-northeast-1", "POST", "/createDeployment", in), 200, "")
	expect(t, h.lw("DeleteDeployment", map[string]any{"deploymentId": first}), 200, "")
	expect(t, h.lwCreate("again", nil), 200, "")
	expect(t, h.lwCreate("again", nil), 400, "ResourceLimitException")
	// Paging over the full Region: 75 items fit the default page.
	r = h.lw("ListDeployments", nil)
	if len(r.body["deployments"].([]any)) != lwActiveDeployments || r.body["nextToken"] != nil {
		t.Fatalf("listed %d", len(r.body["deployments"].([]any)))
	}
}

func TestLaunchWizardConcurrentCreatesNeverExceedTheQuota(t *testing.T) {
	h := lwHarness(t)
	var wg sync.WaitGroup
	statuses := make(chan int, lwActiveDeployments+20)
	for i := 0; i < lwActiveDeployments+20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- h.lwCreate(fmt.Sprintf("c%d", i), nil).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	ok := 0
	for s := range statuses {
		switch s {
		case 200:
			ok++
		case 400:
		default:
			t.Fatalf("status %d", s)
		}
	}
	if ok != lwActiveDeployments || lwCount(t, h, "aws_lw_deployments") != lwActiveDeployments {
		t.Fatalf("created %d", ok)
	}
}

func TestLaunchWizardDeploymentsAreIsolatedByRegionAndSurviveRestart(t *testing.T) {
	h := lwHarness(t)
	id := str(h.lwCreate("kept", map[string]any{"tags": map[string]any{"k": "v"}}).body["deploymentId"])
	expect(t, h.lwIn("ap-northeast-1", "POST", "/getDeployment", map[string]any{"deploymentId": id}), 404, "ResourceNotFoundException")
	expect(t, h.lwIn("ap-northeast-1", "POST", "/deleteDeployment", map[string]any{"deploymentId": id}), 404, "ResourceNotFoundException")
	expect(t, h.lwIn("ap-northeast-1", "POST", "/listDeploymentEvents", map[string]any{"deploymentId": id}), 404, "ResourceNotFoundException")
	r := h.lwIn("ap-northeast-1", "POST", "/listDeployments", map[string]any{})
	if len(r.body["deployments"].([]any)) != 0 {
		t.Fatalf("other Region lists: %s", r.raw)
	}
	arn := "arn:aws:launchwizard:us-east-1:000000000000:deployment/" + id
	expect(t, h.lwIn("ap-northeast-1", "GET", lwTagPath(arn), nil), 404, "ResourceNotFoundException")
	// A token of one Region does not page another.
	h.lwCreate("second", nil)
	page := h.lw("ListDeployments", map[string]any{"maxResults": 1})
	expect(t, h.lwIn("ap-northeast-1", "POST", "/listDeployments", map[string]any{"maxResults": 1, "nextToken": str(page.body["nextToken"])}), 400, "ValidationException")

	lwRestart(t, h, "")
	r = h.lw("GetDeployment", map[string]any{"deploymentId": id})
	expect(t, r, 200, "")
	if d := r.body["deployment"].(map[string]any); d["status"] != "FAILED" || d["tags"].(map[string]any)["k"] != "v" {
		t.Fatalf("after restart: %s", r.raw)
	}
	if e := h.lw("ListDeploymentEvents", map[string]any{"deploymentId": id}).body["deploymentEvents"].([]any); len(e) != 2 {
		t.Fatal("events lost on restart")
	}
}

func TestLaunchWizardStartUpWritesNoRow(t *testing.T) {
	h := lwHarness(t)
	// A catalog that did not pass the file parser is still validated.
	cfg := h.engine.cfg
	cfg.LaunchWizard = &LaunchWizardCatalog{Workloads: []LaunchWizardWorkload{{WorkloadName: "1"}}}
	if _, err := New(h.db, cfg, []*Service{launchWizard}); err == nil || !strings.Contains(err.Error(), "Launch Wizard workloads") {
		t.Fatalf("an invalid configured catalog was accepted: %v", err)
	}
	lwRestart(t, h, lwCatalogJSON)
	if lwCount(t, h, "aws_lw_deployments") != 0 || lwCount(t, h, "aws_catalog_resources") != 0 {
		t.Fatal("start-up wrote rows")
	}
}

func TestLaunchWizardListDeploymentsFiltersAndTokens(t *testing.T) {
	h := lwHarness(t)
	for i := 0; i < 3; i++ {
		expect(t, h.lwCreate(fmt.Sprintf("d%d", i), nil), 200, "")
	}
	// A row stored for another workload by the same table.
	if _, err := h.db.Exec(`INSERT INTO aws_lw_deployments(region,id,name,workload,pattern,specifications,tags,status,created_ms) VALUES('us-east-1','other-1','o','Other','P','{"a":"b"}','{}','FAILED',1)`); err != nil {
		t.Fatal(err)
	}
	count := func(filters ...map[string]any) int {
		items := make([]any, len(filters))
		for i, f := range filters {
			items[i] = f
		}
		r := h.lw("ListDeployments", map[string]any{"filters": items})
		expect(t, r, 200, "")
		return len(r.body["deployments"].([]any))
	}
	f := func(name string, values ...string) map[string]any {
		v := make([]any, len(values))
		for i, s := range values {
			v[i] = s
		}
		return map[string]any{"name": name, "values": v}
	}
	if n := count(f("WORKLOAD_NAME", "LocalApp")); n != 3 {
		t.Fatalf("workload filter %d", n)
	}
	if n := count(f("WORKLOAD_NAME", "LocalApp", "Other")); n != 4 {
		t.Fatalf("OR within a filter %d", n)
	}
	if n := count(f("DEPLOYMENT_STATUS", "FAILED")); n != 4 {
		t.Fatalf("status filter %d", n)
	}
	if n := count(f("DEPLOYMENT_STATUS", "COMPLETED")); n != 0 {
		t.Fatalf("status filter %d", n)
	}
	if n := count(f("WORKLOAD_NAME", "Other"), f("DEPLOYMENT_STATUS", "FAILED")); n != 1 {
		t.Fatalf("AND across filters %d", n)
	}
	if n := count(f("WORKLOAD_NAME", "Other"), f("DEPLOYMENT_STATUS", "COMPLETED")); n != 0 {
		t.Fatalf("AND across filters %d", n)
	}
	if n := count(f("WORKLOAD_NAME")); n != 0 {
		t.Fatalf("empty values %d", n)
	}
	expect(t, h.lw("ListDeployments", map[string]any{"filters": []any{map[string]any{"values": []any{"x"}}}}), 400, "ValidationException")
	expect(t, h.lw("ListDeployments", map[string]any{"filters": []any{f("NAME", "x")}}), 400, "ValidationException")

	page := h.lw("ListDeployments", map[string]any{"maxResults": 2, "filters": []any{f("WORKLOAD_NAME", "LocalApp")}})
	if len(page.body["deployments"].([]any)) != 2 || page.body["nextToken"] == nil {
		t.Fatalf("page: %s", page.raw)
	}
	token := str(page.body["nextToken"])
	// The token is bound to its filters.
	expect(t, h.lw("ListDeployments", map[string]any{"maxResults": 2, "nextToken": token}), 400, "ValidationException")
	next := h.lw("ListDeployments", map[string]any{"maxResults": 2, "nextToken": token, "filters": []any{f("WORKLOAD_NAME", "LocalApp")}})
	if d := next.body["deployments"].([]any); len(d) != 1 || d[0].(map[string]any)["name"] != "d2" || next.body["nextToken"] != nil {
		t.Fatalf("next page: %s", next.raw)
	}
	expect(t, h.lw("ListDeployments", map[string]any{"maxResults": 0}), 400, "ValidationException")
}

func TestLaunchWizardTagsAreStoredPerDeployment(t *testing.T) {
	h := lwHarness(t)
	id := str(h.lwCreate("tagged", map[string]any{"tags": map[string]any{"a": "1"}}).body["deploymentId"])
	arn := "arn:aws:launchwizard:us-east-1:000000000000:deployment/" + id
	expect(t, h.lwIn("us-east-1", "POST", lwTagPath(arn), map[string]any{"tags": map[string]any{"b": "2", "a": "3"}}), 200, "")
	r := h.lwIn("us-east-1", "GET", lwTagPath(arn), nil)
	if tags := r.body["tags"].(map[string]any); len(tags) != 2 || tags["a"] != "3" || tags["b"] != "2" {
		t.Fatalf("tags: %s", r.raw)
	}
	expect(t, h.lwIn("us-east-1", "DELETE", lwTagPath(arn)+"?tagKeys=a&tagKeys=missing", nil), 200, "")
	r = h.lwIn("us-east-1", "GET", lwTagPath(arn), nil)
	if tags := r.body["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
		t.Fatalf("after untag: %s", r.raw)
	}
	expect(t, h.lwIn("us-east-1", "POST", lwTagPath(arn), map[string]any{"tags": map[string]any{"aws:x": "1"}}), 400, "ValidationException")
	expect(t, h.lwIn("us-east-1", "DELETE", lwTagPath(arn)+"?tagKeys=aws:x", nil), 400, "ValidationException")
	many := map[string]any{}
	for i := 0; i < lwMaxTags; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	expect(t, h.lwIn("us-east-1", "POST", lwTagPath(arn), map[string]any{"tags": many}), 400, "ValidationException")
	delete(many, "k0")
	expect(t, h.lwIn("us-east-1", "POST", lwTagPath(arn), map[string]any{"tags": many}), 200, "")
	if tags := h.lwIn("us-east-1", "GET", lwTagPath(arn), nil).body["tags"].(map[string]any); len(tags) != lwMaxTags {
		t.Fatalf("stored %d tags", len(tags))
	}
	for _, other := range []string{
		"arn:aws:launchwizard:us-east-1:111111111111:deployment/" + id,
		"arn:aws:launchwizard:ap-northeast-1:000000000000:deployment/" + id,
		"arn:aws:launchwizard:us-east-1:000000000000:workload/" + id,
		"arn:aws:launchwizard:us-east-1:000000000000:deployment/bad_id",
		"arn:aws:launchwizard:us-east-1:000000000000:deployment/missing-1",
	} {
		expect(t, h.lwIn("us-east-1", "GET", lwTagPath(other), nil), 404, "ResourceNotFoundException")
	}
	// A refused tag change leaves the stored tags alone.
	if tags := h.lwIn("us-east-1", "GET", lwTagPath(arn), nil).body["tags"].(map[string]any); len(tags) != lwMaxTags {
		t.Fatal("refused tagging changed tags")
	}
}

func TestLaunchWizardDamagedRowsAnswerInternalErrorsAndStayUnchanged(t *testing.T) {
	h := lwHarness(t)
	for name, sql := range map[string]string{
		"specifications": `INSERT INTO aws_lw_deployments(region,id,name,workload,pattern,specifications,tags,status,created_ms) VALUES('us-east-1','bad-1','n','w','p','not json','{}','FAILED',1)`,
		"tags":           `INSERT INTO aws_lw_deployments(region,id,name,workload,pattern,specifications,tags,status,created_ms) VALUES('us-east-1','bad-1','n','w','p','{}','null','FAILED',1)`,
		"status":         `INSERT INTO aws_lw_deployments(region,id,name,workload,pattern,specifications,tags,status,created_ms) VALUES('us-east-1','bad-1','n','w','p','{}','{}','BROKEN',1)`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := h.db.Exec("DELETE FROM aws_lw_deployments"); err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.Exec(sql); err != nil {
				t.Fatal(err)
			}
			expect(t, h.lw("GetDeployment", map[string]any{"deploymentId": "bad-1"}), 500, "InternalServerException")
			expect(t, h.lw("DeleteDeployment", map[string]any{"deploymentId": "bad-1"}), 500, "InternalServerException")
			expect(t, h.lw("ListDeployments", nil), 500, "InternalServerException")
			if lwCount(t, h, "aws_lw_deployments") != 1 {
				t.Fatal("damaged row was changed")
			}
		})
	}
	if _, err := h.db.Exec("DELETE FROM aws_lw_deployments"); err != nil {
		t.Fatal(err)
	}
	id := str(h.lwCreate("ok", nil).body["deploymentId"])
	if _, err := h.db.Exec("UPDATE aws_lw_events SET status='BROKEN' WHERE seq=2"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.lw("ListDeploymentEvents", map[string]any{"deploymentId": id}), 500, "InternalServerException")
}

func TestLaunchWizardEveryOfficialOperationIsBound(t *testing.T) {
	h := lwHarness(t)
	b := h.binding(lwModel)
	for name := range b.model.Routes {
		if b.ops[name] == nil {
			t.Fatalf("%s is not bound", name)
		}
	}
	if len(b.model.Routes) != 12 {
		t.Fatalf("the pinned model has %d operations", len(b.model.Routes))
	}
	// A path that names no official operation is not served.
	expect(t, h.lwIn("us-east-1", "POST", "/updateDeployment", map[string]any{}), 404, "UnknownOperationException")
}

// lwFaultEngine serves the service with the test workloads over a fault database.
func lwFaultEngine(t *testing.T, db *sql.DB) *Engine {
	t.Helper()
	parsed, err := ParseLaunchWizardCatalog([]byte(lwCatalogJSON))
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", LaunchWizard: parsed,
		Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{launchWizard})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func lwServe(ctx context.Context, e *Engine, path, body string) (int, string) {
	req := httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx)
	sign(req, "launchwizard", "us-east-1")
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, req)
	return recorder.Code, recorder.Body.String()
}

func TestLaunchWizardWritesAreAtomicUnderStorageFaults(t *testing.T) {
	create := `{"workloadName":"LocalApp","deploymentPatternName":"Single","name":"atomic","specifications":{"KeyPairName":"k","EnableEbsVolumeEncryption":"No","InstallSoftware":"No"},"tags":{"a":"b"}}`
	creation := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e := lwFaultEngine(t, db)
		return func(ctx context.Context) error {
			if code, body := lwServe(ctx, e, "/createDeployment", create); code != 200 {
				return fmt.Errorf("status %d: %s", code, body)
			}
			return nil
		}
	}
	deletion := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e := lwFaultEngine(t, db)
		code, body := lwServe(context.Background(), e, "/createDeployment", create)
		if code != 200 {
			t.Fatal(body)
		}
		var out struct{ DeploymentID string }
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			if code, body := lwServe(ctx, e, "/deleteDeployment", `{"deploymentId":"`+out.DeploymentID+`"}`); code != 200 {
				return fmt.Errorf("status %d: %s", code, body)
			}
			return nil
		}
	}
	t.Run("create atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, creation) })
	t.Run("create retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, creation) })
	t.Run("delete atomic", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, deletion) })
}

func TestLaunchWizardConcurrentTagAndDeleteNeverAnswerInternalErrors(t *testing.T) {
	h := lwHarness(t)
	id := str(h.lwCreate("raced", nil).body["deploymentId"])
	arn := "arn:aws:launchwizard:us-east-1:000000000000:deployment/" + id
	var wg sync.WaitGroup
	statuses := make(chan int, 64)
	for i := 0; i < 30; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			statuses <- h.lwIn("us-east-1", "POST", lwTagPath(arn), map[string]any{"tags": map[string]any{fmt.Sprintf("k%d", i): "v"}}).status
		}(i)
		go func(i int) {
			defer wg.Done()
			if i == 15 {
				statuses <- h.lw("DeleteDeployment", map[string]any{"deploymentId": id}).status
				return
			}
			statuses <- h.lw("ListDeploymentEvents", map[string]any{"deploymentId": id}).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 200 && s != 404 {
			t.Fatalf("status %d", s)
		}
	}
	if lwCount(t, h, "aws_lw_deployments") != 0 || lwCount(t, h, "aws_lw_events") != 0 {
		t.Fatal("the delete did not remove the deployment")
	}
}

// The model's TagKey pattern ^(?!aws:)[a-zA-Z+-=._:/]+$ applies to every tag
// key a request carries, not only to the aws: prefix.
func TestLaunchWizardTagKeysFollowTheModelPattern(t *testing.T) {
	h := lwHarness(t)
	id := str(h.lwCreate("tagged", map[string]any{"tags": map[string]any{"keep": "v"}}).body["deploymentId"])
	arn := "arn:aws:launchwizard:us-east-1:000000000000:deployment/" + id
	for _, key := range []string{"has space", "k@x", "a!b", "日本", "aws:x", "tab\tkey", "a>b"} {
		t.Run(key, func(t *testing.T) {
			r := h.lwCreate("bad", map[string]any{"tags": map[string]any{key: "v"}})
			expect(t, r, 400, "ValidationException")
			expect(t, h.lwIn("us-east-1", "POST", lwTagPath(arn), map[string]any{"tags": map[string]any{key: "v"}}), 400, "ValidationException")
			expect(t, h.lwIn("us-east-1", "DELETE", lwTagPath(arn)+"?tagKeys="+url.QueryEscape(key), nil), 400, "ValidationException")
			if lwCount(t, h, "aws_lw_deployments") != 1 {
				t.Fatal("a refused tag key created a deployment")
			}
			tags := h.lwIn("us-east-1", "GET", lwTagPath(arn), nil).body["tags"].(map[string]any)
			if len(tags) != 1 || tags["keep"] != "v" {
				t.Fatalf("a refused tag key changed the tags: %v", tags)
			}
		})
	}
	// Every character of the class, including the +-= range, is accepted.
	for _, key := range []string{"Team", "a+b", "a-b", "a=b", "a.b", "a_b", "a:b", "a/b", "a,b", "a1", "<x;"} {
		expect(t, h.lwIn("us-east-1", "POST", lwTagPath(arn), map[string]any{"tags": map[string]any{key: "v"}}), 200, "")
		expect(t, h.lwIn("us-east-1", "DELETE", lwTagPath(arn)+"?tagKeys="+url.QueryEscape(key), nil), 200, "")
	}
	expect(t, h.lwCreate("good", map[string]any{"tags": map[string]any{"cost-center/a": "v"}}), 200, "")
}

// A denied caller cannot learn whether a deployment's events or a workload or
// pattern exist: authorization precedes each lookup.
func TestLaunchWizardDenialPrecedesEveryLookup(t *testing.T) {
	h := lwHarness(t)
	for _, c := range []struct {
		op    string
		input map[string]any
	}{
		{"ListDeploymentEvents", map[string]any{"deploymentId": "missing-1"}},
		{"GetWorkload", map[string]any{"workloadName": "Missing"}},
		{"ListWorkloadDeploymentPatterns", map[string]any{"workloadName": "Missing"}},
		{"GetWorkloadDeploymentPattern", map[string]any{"workloadName": "Missing", "deploymentPatternName": "Single"}},
		{"GetWorkloadDeploymentPattern", map[string]any{"workloadName": "LocalApp", "deploymentPatternName": "Missing"}},
		{"CreateDeployment", map[string]any{"workloadName": "Missing", "deploymentPatternName": "Single", "name": "n", "specifications": lwValidSpecs()}},
	} {
		for _, decision := range []string{"explicit-deny", "implicitDeny"} {
			t.Run(decision+"/"+c.op, func(t *testing.T) {
				lwDecisions(h, func(action, _ string) string {
					if action == "launchwizard:"+c.op {
						return decision
					}
					return "allowed"
				})
				expect(t, h.lw(c.op, c.input), 403, "AccessDeniedException")
				lwDecisions(h, func(string, string) string { return "allowed" })
				expect(t, h.lw(c.op, c.input), 404, "ResourceNotFoundException")
			})
		}
	}
}
