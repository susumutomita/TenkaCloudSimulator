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

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/organizations"
)

const (
	ctGlobalControl   = "arn:aws:controlcatalog:::control/aaaa1111global"
	ctRegionalControl = "arn:aws:controlcatalog:::control/bbbb2222regional"
	ctOtherControl    = "arn:aws:controlcatalog:::control/cccc3333other"
)

// ctCatalogJSON is operator-supplied synthetic data in the documented file form.
func ctCatalogJSON() string {
	return `{"controls":[
 {"Arn":"` + ctGlobalControl + `","Name":"Synthetic global control","Description":"Synthetic","Behavior":"PREVENTIVE","Severity":"HIGH",
  "RegionConfiguration":{"Scope":"GLOBAL"},"Implementation":{"Type":"AWS::Organizations::Policy","Identifier":"SYNTH_GLOBAL"},
  "Parameters":[{"Name":"AllowedRegions"},{"Name":"ExemptedPrincipalArns"}],"CreateTime":"2024-05-01T00:00:00Z","Aliases":["SYN.G.1"]},
 {"Arn":"` + ctRegionalControl + `","Name":"Synthetic regional control","Description":"Synthetic","Behavior":"DETECTIVE",
  "RegionConfiguration":{"Scope":"REGIONAL","DeployableRegions":["us-east-1"]},"Implementation":{"Type":"AWS::Config::ConfigRule","Identifier":"SYNTH_RULE"}},
 {"Arn":"` + ctOtherControl + `","Name":"Synthetic other control","Description":"Synthetic","Behavior":"PROACTIVE",
  "RegionConfiguration":{"Scope":"GLOBAL"},"Implementation":{"Type":"AWS::CloudFormation::Type::HOOK"}}]}`
}

type ctFixture struct {
	*harness
	org       *organizations.Store
	root, ou  string // OU ARNs
	child     string
	otherRoot string
}

func ctNewFixture(t *testing.T) *ctFixture {
	t.Helper()
	h := newHarness(t, controlTower, controlCatalog)
	ctRestart(t, h, ctCatalogJSON())
	authorize := func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	org, err := organizations.New(h.db, h.engine.cfg.Account, nil, authorize)
	if err != nil {
		t.Fatal(err)
	}
	f := &ctFixture{harness: h, org: org}
	out := f.orgCall("CreateOrganization", nil)
	orgID := out["Organization"].(map[string]any)["Id"].(string)
	rootID := f.orgCall("ListRoots", nil)["Roots"].([]any)[0].(map[string]any)["Id"].(string)
	unit := func(parent, name string) string {
		return f.orgCall("CreateOrganizationalUnit", map[string]any{"ParentId": parent, "Name": name})["OrganizationalUnit"].(map[string]any)["Arn"].(string)
	}
	f.ou = unit(rootID, "Workloads")
	f.child = unit(strings.TrimPrefix(f.ou[strings.LastIndex(f.ou, "/")+1:], ""), "Prod")
	f.otherRoot = unit(rootID, "Sandbox")
	f.root = "arn:aws:organizations::" + h.engine.cfg.Account + ":root/" + orgID + "/" + rootID
	return f
}

func (f *ctFixture) orgCall(op string, input map[string]any) map[string]any {
	f.t.Helper()
	out, code, err := f.org.Invoke(f.t.Context(), "management", "us-east-1", op, input)
	if err != nil {
		f.t.Fatalf("%s: %s %v", op, code, err)
	}
	return out
}

// ctRestart builds a new engine over the same database, as a process restart does.
func ctRestart(t *testing.T, h *harness, catalog string) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.ControlCatalog = nil
	if catalog != "" {
		parsed, err := ParseControlCatalog([]byte(catalog))
		if err != nil {
			t.Fatal(err)
		}
		cfg.ControlCatalog = parsed
	}
	engine, err := New(h.db, cfg, []*Service{controlTower, controlCatalog})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func (h *harness) ctIn(region, service, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, service, region)
	return h.do(req)
}

func (h *harness) ct(op string, input map[string]any) reply {
	h.t.Helper()
	return h.ctIn("us-east-1", "controltower", "POST", "/"+op, input)
}

func (f *ctFixture) enable(control, target string, extra map[string]any) reply {
	f.t.Helper()
	input := map[string]any{"controlIdentifier": control, "targetIdentifier": target}
	for k, v := range extra {
		input[k] = v
	}
	return f.ct("enable-control", input)
}

func (h *harness) ctCounts() string {
	h.t.Helper()
	var a, b, c int
	if err := h.db.QueryRow(`SELECT (SELECT count(*) FROM aws_ct_enabled_controls), (SELECT count(*) FROM aws_ct_tags), (SELECT count(*) FROM aws_ct_operations)`).Scan(&a, &b, &c); err != nil {
		h.t.Fatal(err)
	}
	return fmt.Sprintf("%d/%d/%d", a, b, c)
}

func TestControlCatalogFileIsValidatedWhole(t *testing.T) {
	good := ctCatalogJSON()
	c, err := ParseControlCatalog([]byte(good))
	if err != nil || len(c.controls) != 3 {
		t.Fatalf("good file: %v", err)
	}
	if c, err := ParseControlCatalog([]byte(`{"controls":[]}`)); err != nil || len(c.controls) != 0 {
		t.Fatalf("empty file: %v", err)
	}
	bad := map[string]string{
		"duplicate key":       strings.Replace(good, `"Severity":"HIGH",`, `"Severity":"HIGH","Severity":"LOW",`, 1),
		"unknown member":      strings.Replace(good, `"Severity":"HIGH",`, `"Severity":"HIGH","Guidance":"Elective",`, 1),
		"unknown file member": strings.Replace(good, `{"controls"`, `{"version":1,"controls"`, 1),
		"trailing data":       good + `{}`,
		"trailing bracket":    good + `]`,
		"regional ARN form":   strings.Replace(good, ctGlobalControl, "arn:aws:controltower:us-east-1::control/AWS-GR_SYNTH", 1),
		"bad enum":            strings.Replace(good, `"Behavior":"PREVENTIVE"`, `"Behavior":"ADVISORY"`, 1),
		"missing name":        strings.Replace(good, `"Name":"Synthetic global control",`, ``, 1),
		"global with regions": strings.Replace(good, `{"Scope":"GLOBAL"},"Implementation":{"Type":"AWS::Organizations::Policy"`, `{"Scope":"GLOBAL","DeployableRegions":["us-east-1"]},"Implementation":{"Type":"AWS::Organizations::Policy"`, 1),
		"regional no regions": strings.Replace(good, `"DeployableRegions":["us-east-1"]`, `"DeployableRegions":[]`, 1),
		"repeated region":     strings.Replace(good, `"DeployableRegions":["us-east-1"]`, `"DeployableRegions":["us-east-1","us-east-1"]`, 1),
		"repeated ARN":        strings.Replace(good, ctOtherControl, ctGlobalControl, 1),
		"repeated parameter":  strings.Replace(good, `{"Name":"ExemptedPrincipalArns"}`, `{"Name":"AllowedRegions"}`, 1),
		"controls not list":   `{"controls":{}}`,
		"too deep":            `{"controls":[` + strings.Repeat("[", 20) + strings.Repeat("]", 20) + `]}`,
		"too large":           `{"controls":[]}` + strings.Repeat(" ", controlCatalogFileLimit),
	}
	for name, text := range bad {
		if _, err := ParseControlCatalog([]byte(text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	many := make([]string, controlCatalogMaxControls+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"Arn":"arn:aws:controlcatalog:::control/c%d","Name":"n","Description":"d","Behavior":"DETECTIVE","RegionConfiguration":{"Scope":"GLOBAL"}}`, i)
	}
	if _, err := ParseControlCatalog([]byte(`{"controls":[` + strings.Join(many, ",") + `]}`)); err == nil {
		t.Error("more controls than the local limit were accepted")
	}
	if _, err := ParseControlCatalog([]byte(`{"controls":[` + strings.Join(many[:controlCatalogMaxControls], ",") + `]}`)); err != nil {
		t.Errorf("the local limit itself was refused: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "controls.json")
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadControlCatalog(path); err != nil || len(c.controls) != 3 {
		t.Fatalf("load: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadControlCatalog(link); err == nil {
		t.Error("a symbolic link was accepted")
	}
	if _, err := LoadControlCatalog(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("a missing file was accepted")
	}
	huge := filepath.Join(dir, "huge.json")
	if err := os.WriteFile(huge, bytes.Repeat([]byte(" "), controlCatalogFileLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadControlCatalog(huge); err == nil {
		t.Error("an oversized file was accepted")
	}
}

func TestControlCatalogListsAndGetsOperatorControls(t *testing.T) {
	h := newHarness(t, controlTower, controlCatalog)
	cc := func(op string, input map[string]any) reply {
		query := url.Values{}
		for wire, member := range map[string]string{"maxResults": "MaxResults", "nextToken": "NextToken"} {
			if v, ok := input[member]; ok {
				query.Set(wire, fmt.Sprint(v))
				delete(input, member)
			}
		}
		if len(query) > 0 {
			op += "?" + query.Encode()
		}
		return h.ctIn("us-east-1", "controlcatalog", "POST", op, input)
	}
	r := cc("/list-controls", map[string]any{})
	expect(t, r, 200, "")
	if got := r.body["Controls"].([]any); len(got) != 0 {
		t.Fatalf("no file lists controls: %s", r.raw)
	}
	expect(t, cc("/get-control", map[string]any{"ControlArn": ctGlobalControl}), 404, "ResourceNotFoundException")
	ctRestart(t, h, ctCatalogJSON())
	r = cc("/get-control", map[string]any{"ControlArn": ctRegionalControl})
	expect(t, r, 200, "")
	if r.body["Name"] != "Synthetic regional control" || r.body["RegionConfiguration"].(map[string]any)["DeployableRegions"].([]any)[0] != "us-east-1" {
		t.Fatalf("GetControl: %s", r.raw)
	}
	r = cc("/get-control", map[string]any{"ControlArn": ctGlobalControl})
	if _, ok := r.body["CreateTime"].(json.Number); !ok {
		t.Fatalf("CreateTime must be epoch seconds on the rest-json wire: %s", r.raw)
	}
	expect(t, cc("/get-control", map[string]any{"ControlArn": "arn:aws:controltower:us-east-1::control/AWS-GR_SYNTH"}), 400, "ValidationException")
	expect(t, cc("/get-control", map[string]any{"ControlArn": "arn:aws:controlcatalog:::control/nothere"}), 404, "ResourceNotFoundException")
	// Paging follows the ARN order with tokens bound to the filter.
	var seen []string
	token := ""
	for range 4 {
		input := map[string]any{"MaxResults": 1}
		if token != "" {
			input["NextToken"] = token
		}
		r = cc("/list-controls", input)
		expect(t, r, 200, "")
		for _, c := range r.body["Controls"].([]any) {
			seen = append(seen, c.(map[string]any)["Arn"].(string))
			if _, ok := c.(map[string]any)["RegionConfiguration"]; ok {
				t.Fatalf("a summary carries only ControlSummary members: %s", r.raw)
			}
		}
		token = str(r.body["NextToken"])
		if token == "" {
			break
		}
	}
	if strings.Join(seen, ",") != strings.Join([]string{ctGlobalControl, ctRegionalControl, ctOtherControl}, ",") {
		t.Fatalf("paged controls: %v", seen)
	}
	r = cc("/list-controls", map[string]any{"MaxResults": 1})
	filtered := map[string]any{"MaxResults": 1, "NextToken": r.body["NextToken"], "Filter": map[string]any{"Implementations": map[string]any{"Types": []string{"AWS::Config::ConfigRule"}}}}
	expect(t, cc("/list-controls", filtered), 400, "ValidationException")
	for filter, want := range map[string]string{
		`{"Types":["AWS::Config::ConfigRule"]}`:                                ctRegionalControl,
		`{"Identifiers":["SYNTH_GLOBAL"]}`:                                     ctGlobalControl,
		`{"Types":["AWS::Config::ConfigRule"],"Identifiers":["SYNTH_GLOBAL"]}`: "",
		`{"Identifiers":["NONE"]}`:                                             "",
	} {
		var impl map[string]any
		_ = json.Unmarshal([]byte(filter), &impl)
		r = cc("/list-controls", map[string]any{"Filter": map[string]any{"Implementations": impl}})
		expect(t, r, 200, "")
		var got []string
		for _, c := range r.body["Controls"].([]any) {
			got = append(got, c.(map[string]any)["Arn"].(string))
		}
		if strings.Join(got, ",") != want {
			t.Errorf("filter %s: %v", filter, got)
		}
	}
	// IAM: both actions of each operation, before disclosure.
	h.policy.calls = nil
	expect(t, cc("/get-control", map[string]any{"ControlArn": ctGlobalControl}), 200, "")
	want := []string{"simulator-admin controltower:DescribeGuardrail *", "simulator-admin controlcatalog:GetControl " + ctGlobalControl}
	if strings.Join(h.policy.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("GetControl checks %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, cc("/list-controls", map[string]any{}), 200, "")
	want = []string{"simulator-admin controlcatalog:ListControls *", "simulator-admin controltower:ListGuardrails *"}
	if strings.Join(h.policy.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("ListControls checks %v", h.policy.calls)
	}
	for _, deny := range []string{"controltower:DescribeGuardrail", "controlcatalog:GetControl"} {
		h.policy.deny[deny] = true
		expect(t, cc("/get-control", map[string]any{"ControlArn": "arn:aws:controlcatalog:::control/nothere"}), 403, "AccessDeniedException")
		delete(h.policy.deny, deny)
	}
	for _, deny := range []string{"controlcatalog:ListControls", "controltower:ListGuardrails"} {
		h.policy.deny[deny] = true
		expect(t, cc("/list-controls", map[string]any{}), 403, "AccessDeniedException")
		delete(h.policy.deny, deny)
	}
	for _, path := range []string{"/common-controls", "/domains", "/objectives", "/list-control-mappings"} {
		expect(t, cc(path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestControlTowerEnabledControlLifecycleOverHTTP(t *testing.T) {
	f := ctNewFixture(t)
	f.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	r := f.enable(ctGlobalControl, f.ou, map[string]any{
		"parameters": []any{map[string]any{"key": "AllowedRegions", "value": []any{"us-east-1"}}},
		"tags":       map[string]any{"team": "blue"},
	})
	expect(t, r, 200, "")
	arn := str(r.body["arn"])
	enableOp := str(r.body["operationIdentifier"])
	if !strings.HasPrefix(arn, "arn:aws:controltower:us-east-1:000000000000:enabledcontrol/") || len(arn)-strings.LastIndex(arn, "/") != 17 || len(enableOp) != 36 {
		t.Fatalf("EnableControl: %s", r.raw)
	}
	r = f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": arn})
	expect(t, r, 200, "")
	d := r.body["enabledControlDetails"].(map[string]any)
	if d["controlIdentifier"] != ctGlobalControl || d["targetIdentifier"] != f.ou ||
		d["statusSummary"].(map[string]any)["status"] != "SUCCEEDED" || d["statusSummary"].(map[string]any)["lastOperationIdentifier"] != enableOp ||
		d["driftStatusSummary"].(map[string]any)["driftStatus"] != "UNKNOWN" || d["targetRegions"] != nil || d["parentIdentifier"] != nil {
		t.Fatalf("GetEnabledControl: %s", r.raw)
	}
	if params := d["parameters"].([]any); len(params) != 1 || params[0].(map[string]any)["value"].([]any)[0] != "us-east-1" {
		t.Fatalf("parameters: %s", r.raw)
	}
	r = f.ct("get-control-operation", map[string]any{"operationIdentifier": enableOp})
	expect(t, r, 200, "")
	op := r.body["controlOperation"].(map[string]any)
	if op["operationType"] != "ENABLE_CONTROL" || op["status"] != "SUCCEEDED" || op["startTime"] != "2026-11-06T12:00:00.123Z" || op["endTime"] != op["startTime"] || op["enabledControlIdentifier"] != arn {
		t.Fatalf("GetControlOperation (iso8601 wire timestamps with milliseconds): %s", r.raw)
	}
	// Update with identical parameters is refused; new parameters are stored.
	before := f.ctCounts()
	same := []any{map[string]any{"key": "AllowedRegions", "value": []any{"us-east-1"}}}
	expect(t, f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": same}), 400, "ValidationException")
	expect(t, f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": []any{map[string]any{"key": "Unknown", "value": 1}}}), 400, "ValidationException")
	if f.ctCounts() != before {
		t.Fatal("a refused update changed state")
	}
	r = f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": []any{
		map[string]any{"key": "ExemptedPrincipalArns", "value": []any{"arn:aws:iam::000000000000:role/Admin"}},
		map[string]any{"key": "AllowedRegions", "value": []any{"us-east-1", "us-west-2"}}}})
	expect(t, r, 200, "")
	updateOp := str(r.body["operationIdentifier"])
	r = f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": arn})
	d = r.body["enabledControlDetails"].(map[string]any)
	if d["statusSummary"].(map[string]any)["lastOperationIdentifier"] != updateOp || len(d["parameters"].([]any)) != 2 {
		t.Fatalf("after update: %s", r.raw)
	}
	// Tags over the REST routes.
	path := "/tags/" + url.PathEscape(arn)
	r = f.ctIn("us-east-1", "controltower", "GET", path, nil)
	expect(t, r, 200, "")
	if r.body["tags"].(map[string]any)["team"] != "blue" {
		t.Fatalf("tags: %s", r.raw)
	}
	expect(t, f.ctIn("us-east-1", "controltower", "POST", path, map[string]any{"tags": map[string]any{"env": "prod"}}), 204, "")
	expect(t, f.ctIn("us-east-1", "controltower", "DELETE", path+"?tagKeys=team", nil), 204, "")
	r = f.ctIn("us-east-1", "controltower", "GET", path, nil)
	if tags := r.body["tags"].(map[string]any); len(tags) != 1 || tags["env"] != "prod" {
		t.Fatalf("after retag: %s", r.raw)
	}
	missing := "/tags/" + url.PathEscape("arn:aws:controltower:us-east-1:000000000000:landingzone/ABCDEFGHIJKLMNOP")
	expect(t, f.ctIn("us-east-1", "controltower", "GET", missing, nil), 404, "ResourceNotFoundException")
	// The list holds the control; restart keeps it.
	ctRestart(t, f.harness, ctCatalogJSON())
	r = f.ct("list-enabled-controls", map[string]any{"targetIdentifier": f.ou})
	expect(t, r, 200, "")
	if got := r.body["enabledControls"].([]any); len(got) != 1 || got[0].(map[string]any)["arn"] != arn {
		t.Fatalf("list after restart: %s", r.raw)
	}
	// A restart without the file keeps enabled controls and their updates.
	ctRestart(t, f.harness, "")
	expect(t, f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": same}), 200, "")
	// Disable by identifier pair removes the control and its tags.
	ctRestart(t, f.harness, ctCatalogJSON())
	r = f.ct("disable-control", map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": f.ou})
	expect(t, r, 200, "")
	disableOp := str(r.body["operationIdentifier"])
	expect(t, f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": arn}), 404, "ResourceNotFoundException")
	if f.ctCounts() != "0/0/4" {
		t.Fatalf("after disable: %s", f.ctCounts())
	}
	r = f.ct("list-control-operations", map[string]any{})
	expect(t, r, 200, "")
	ops := r.body["controlOperations"].([]any)
	if len(ops) != 4 || ops[0].(map[string]any)["operationIdentifier"] != disableOp || ops[3].(map[string]any)["operationIdentifier"] != enableOp {
		t.Fatalf("operations newest first: %s", r.raw)
	}
	// Disable by enabled control ARN.
	arn = str(f.enable(ctOtherControl, f.ou, nil).body["arn"])
	expect(t, f.ct("disable-control", map[string]any{"enabledControlIdentifier": arn}), 200, "")
	expect(t, f.ct("disable-control", map[string]any{"enabledControlIdentifier": arn}), 404, "ResourceNotFoundException")
	// Operations not bound stay 501.
	for _, p := range []string{"/reset-enabled-control", "/create-landingzone", "/list-landingzones", "/enable-baseline", "/list-baselines", "/get-landingzone"} {
		expect(t, f.ctIn("us-east-1", "controltower", "POST", p, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestControlTowerRefusalsChangeNothing(t *testing.T) {
	f := ctNewFixture(t)
	ouID := f.ou[strings.LastIndex(f.ou, "/")+1:]
	orgPart := strings.Split(f.ou, "/")[1]
	cases := []struct {
		name, control, target string
		extra                 map[string]any
		status                int
		code                  string
	}{
		{"unknown control", "arn:aws:controlcatalog:::control/nothere", f.ou, nil, 404, "ResourceNotFoundException"},
		{"control tower form", "arn:aws:controltower:us-east-1::control/AWS-GR_SYNTH", f.ou, nil, 400, "ValidationException"},
		{"root target", ctGlobalControl, f.root, nil, 400, "ValidationException"},
		{"account target", ctGlobalControl, "arn:aws:organizations::000000000000:account/" + orgPart + "/111111111111", nil, 400, "ValidationException"},
		{"other management account", ctGlobalControl, strings.Replace(f.ou, "::000000000000:", "::111111111111:", 1), nil, 400, "ValidationException"},
		{"missing OU", ctGlobalControl, strings.Replace(f.ou, ouID, ouID[:len(ouID)-1]+"0", 1) + "0", nil, 404, "ResourceNotFoundException"},
		{"OU of another organization", ctGlobalControl, strings.Replace(f.ou, orgPart, "o-000000000000", 1), nil, 404, "ResourceNotFoundException"},
		{"unknown parameter", ctGlobalControl, f.ou, map[string]any{"parameters": []any{map[string]any{"key": "Nope", "value": true}}}, 400, "ValidationException"},
		{"repeated parameter", ctGlobalControl, f.ou, map[string]any{"parameters": []any{map[string]any{"key": "AllowedRegions", "value": 1}, map[string]any{"key": "AllowedRegions", "value": 2}}}, 400, "ValidationException"},
		{"parameter without value", ctGlobalControl, f.ou, map[string]any{"parameters": []any{map[string]any{"key": "AllowedRegions"}}}, 400, "ValidationException"},
		{"oversized parameters", ctGlobalControl, f.ou, map[string]any{"parameters": []any{map[string]any{"key": "AllowedRegions", "value": strings.Repeat("x", ctMaxParamBytes)}}}, 400, "ValidationException"},
		{"too many tags", ctGlobalControl, f.ou, map[string]any{"tags": ctManyTags(201)}, 400, "ValidationException"},
	}
	for _, c := range cases {
		before := f.ctCounts()
		r := f.enable(c.control, c.target, c.extra)
		if r.status != c.status || r.code() != c.code {
			t.Errorf("%s: %d %s %s", c.name, r.status, r.code(), r.raw)
		}
		if f.ctCounts() != before {
			t.Errorf("%s changed state", c.name)
		}
	}
	// Region: the regional control is deployable in us-east-1 only.
	before := f.ctCounts()
	r := f.ctIn("ap-northeast-1", "controltower", "POST", "/enable-control", map[string]any{"controlIdentifier": ctRegionalControl, "targetIdentifier": f.ou})
	expect(t, r, 400, "ValidationException")
	if f.ctCounts() != before {
		t.Fatal("a refused regional enable changed state")
	}
	expect(t, f.enable(ctRegionalControl, f.ou, nil), 200, "")
	before = f.ctCounts()
	r = f.enable(ctRegionalControl, f.ou, nil)
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(str(r.body["message"]), "already enabled") {
		t.Fatalf("a duplicate enable must say already enabled, as the AWS SDK examples expect: %s", r.raw)
	}
	for _, in := range []map[string]any{
		{},
		{"controlIdentifier": ctRegionalControl},
		{"targetIdentifier": f.ou},
		{"enabledControlIdentifier": "arn:aws:controltower:us-east-1:000000000000:enabledcontrol/AAAAAAAAAAAAAAAA", "controlIdentifier": ctRegionalControl, "targetIdentifier": f.ou},
	} {
		expect(t, f.ct("disable-control", in), 400, "ValidationException")
	}
	expect(t, f.ct("disable-control", map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": f.ou}), 404, "ResourceNotFoundException")
	expect(t, f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": "arn:aws:controltower:us-east-1:000000000000:enabledcontrol/AAAAAAAAAAAAAAAA", "parameters": []any{}}), 404, "ResourceNotFoundException")
	expect(t, f.ct("get-control-operation", map[string]any{"operationIdentifier": "00000000-0000-0000-0000-000000000000"}), 404, "ResourceNotFoundException")
	if f.ctCounts() != before {
		t.Fatal("refused calls changed state")
	}
}

func ctManyTags(n int) map[string]any {
	tags := map[string]any{}
	for i := range n {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	return tags
}

func TestControlTowerAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	f := ctNewFixture(t)
	arn := str(f.enable(ctGlobalControl, f.ou, nil).body["arn"])
	// EnableControl checks its own action on the new ARN, EnableGuardrail on *, and TagResource only with tags.
	f.policy.calls = nil
	r := f.enable(ctOtherControl, f.ou, nil)
	expect(t, r, 200, "")
	newARN := str(r.body["arn"])
	want := []string{"simulator-admin controltower:EnableControl " + newARN, "simulator-admin controltower:EnableGuardrail *"}
	if strings.Join(f.policy.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("EnableControl without tags checks %v", f.policy.calls)
	}
	expect(t, f.ct("disable-control", map[string]any{"enabledControlIdentifier": newARN}), 200, "")
	f.policy.calls = nil
	r = f.enable(ctOtherControl, f.ou, map[string]any{"tags": map[string]any{"a": "b"}})
	expect(t, r, 200, "")
	newARN = str(r.body["arn"])
	want = append(want[:0:0], "simulator-admin controltower:EnableControl "+newARN, "simulator-admin controltower:EnableGuardrail *", "simulator-admin controltower:TagResource "+newARN)
	if strings.Join(f.policy.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("EnableControl with tags checks %v", f.policy.calls)
	}
	expect(t, f.ct("disable-control", map[string]any{"enabledControlIdentifier": newARN}), 200, "")
	for _, action := range []string{"controltower:EnableControl", "controltower:EnableGuardrail", "controltower:TagResource"} {
		f.policy.deny[action] = true
		before := f.ctCounts()
		expect(t, f.enable(ctOtherControl, f.ou, map[string]any{"tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
		// Denied before any lookup: an unknown control is not disclosed.
		expect(t, f.enable("arn:aws:controlcatalog:::control/nothere", f.ou, map[string]any{"tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
		if f.ctCounts() != before {
			t.Fatalf("denied %s changed state", action)
		}
		delete(f.policy.deny, action)
	}
	missing := "arn:aws:controltower:us-east-1:000000000000:enabledcontrol/ZZZZZZZZZZZZZZZZ"
	checks := []struct {
		op    string
		input map[string]any
		deny  []string
	}{
		{"get-enabled-control", map[string]any{"enabledControlIdentifier": arn}, []string{"controltower:DescribeGuardrailForTarget *", "controltower:GetEnabledControl " + arn}},
		{"update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": []any{map[string]any{"key": "AllowedRegions", "value": 1}}}, []string{"controltower:UpdateEnabledControl " + arn}},
		{"disable-control", map[string]any{"enabledControlIdentifier": arn}, []string{"controltower:DisableGuardrail *", "controltower:DisableControl " + arn}},
		{"disable-control", map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": f.ou}, []string{"controltower:DisableGuardrail *", "controltower:DisableControl arn:aws:controltower:us-east-1:000000000000:enabledcontrol/*", "controltower:DisableControl " + arn}},
		{"list-enabled-controls", map[string]any{}, []string{"controltower:ListEnabledControls *", "controltower:ListGuardrailsForTarget *"}},
		{"list-control-operations", map[string]any{}, []string{"controltower:ListControlOperations *"}},
	}
	for _, c := range checks {
		f.policy.calls = nil
		before := f.ctCounts()
		for _, d := range c.deny {
			f.policy.deny[d] = true
			r := f.ct(c.op, c.input)
			expect(t, r, 403, "AccessDeniedException")
			if f.ctCounts() != before {
				t.Fatalf("%s denied by %s changed state", c.op, d)
			}
			delete(f.policy.deny, d)
		}
	}
	// A denied caller cannot tell a missing enabled control from an existing one.
	f.policy.deny["controltower:GetEnabledControl"] = true
	expect(t, f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": missing}), 403, "AccessDeniedException")
	delete(f.policy.deny, "controltower:GetEnabledControl")
	f.policy.deny["controltower:GetControlOperation"] = true
	expect(t, f.ct("get-control-operation", map[string]any{"operationIdentifier": "00000000-0000-0000-0000-000000000000"}), 403, "AccessDeniedException")
	delete(f.policy.deny, "controltower:GetControlOperation")
	path := "/tags/" + url.PathEscape(missing)
	for action, call := range map[string]func() reply{
		"controltower:ListTagsForResource": func() reply { return f.ctIn("us-east-1", "controltower", "GET", path, nil) },
		"controltower:TagResource": func() reply {
			return f.ctIn("us-east-1", "controltower", "POST", path, map[string]any{"tags": map[string]any{"a": "b"}})
		},
		"controltower:UntagResource": func() reply { return f.ctIn("us-east-1", "controltower", "DELETE", path+"?tagKeys=a", nil) },
	} {
		f.policy.deny[action] = true
		if r := call(); r.status != 403 {
			t.Errorf("%s denied answered %d %s", action, r.status, r.raw)
		}
		delete(f.policy.deny, action)
		if r := call(); r.status != 404 {
			t.Errorf("%s allowed on a missing ARN answered %d %s", action, r.status, r.raw)
		}
	}
}

func TestControlTowerListsPagesFiltersAndRegions(t *testing.T) {
	f := ctNewFixture(t)
	a := str(f.enable(ctGlobalControl, f.ou, nil).body["arn"])
	b := str(f.enable(ctOtherControl, f.ou, nil).body["arn"])
	c := str(f.enable(ctGlobalControl, f.child, nil).body["arn"])
	d := str(f.enable(ctGlobalControl, f.otherRoot, nil).body["arn"])
	list := func(input map[string]any) []string {
		t.Helper()
		var out []string
		token := ""
		for range 10 {
			in := map[string]any{"maxResults": 1}
			for k, v := range input {
				in[k] = v
			}
			if token != "" {
				in["nextToken"] = token
			}
			r := f.ct("list-enabled-controls", in)
			expect(t, r, 200, "")
			for _, e := range r.body["enabledControls"].([]any) {
				out = append(out, e.(map[string]any)["arn"].(string))
			}
			if token = str(r.body["nextToken"]); token == "" {
				return out
			}
		}
		t.Fatal("too many pages")
		return nil
	}
	join := func(v ...string) string { return strings.Join(v, ",") }
	for name, c := range map[string]struct {
		input map[string]any
		want  string
	}{
		"all":              {nil, join(a, b, c, d)},
		"target":           {map[string]any{"targetIdentifier": f.ou}, join(a, b)},
		"target children":  {map[string]any{"targetIdentifier": f.ou, "includeChildren": true}, join(a, b, c)},
		"child":            {map[string]any{"targetIdentifier": f.child, "includeChildren": true}, join(c)},
		"control":          {map[string]any{"filter": map[string]any{"controlIdentifiers": []string{ctOtherControl}}}, join(b)},
		"status":           {map[string]any{"filter": map[string]any{"statuses": []string{"SUCCEEDED"}}}, join(a, b, c, d)},
		"failed status":    {map[string]any{"filter": map[string]any{"statuses": []string{"FAILED"}}}, ""},
		"drift unknown":    {map[string]any{"filter": map[string]any{"driftStatuses": []string{"UNKNOWN"}}}, join(a, b, c, d)},
		"drift in sync":    {map[string]any{"filter": map[string]any{"driftStatuses": []string{"IN_SYNC"}}}, ""},
		"parent":           {map[string]any{"filter": map[string]any{"parentIdentifiers": []string{a}}}, ""},
		"inheritance":      {map[string]any{"filter": map[string]any{"inheritanceDriftStatuses": []string{"UNKNOWN"}}}, ""},
		"resource drift":   {map[string]any{"filter": map[string]any{"resourceDriftStatuses": []string{"UNKNOWN"}}}, ""},
		"target + control": {map[string]any{"targetIdentifier": f.ou, "filter": map[string]any{"controlIdentifiers": []string{ctGlobalControl}}}, join(a)},
	} {
		if got := join(list(c.input)...); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	expect(t, f.ct("list-enabled-controls", map[string]any{"targetIdentifier": f.root}), 400, "ValidationException")
	ouID := f.ou[strings.LastIndex(f.ou, "/")+1:]
	expect(t, f.ct("list-enabled-controls", map[string]any{"targetIdentifier": strings.Replace(f.ou, ouID, ouID+"0", 1)}), 404, "ResourceNotFoundException")
	// A token is bound to its filter.
	r := f.ct("list-enabled-controls", map[string]any{"maxResults": 1})
	expect(t, f.ct("list-enabled-controls", map[string]any{"maxResults": 1, "nextToken": r.body["nextToken"], "targetIdentifier": f.ou}), 400, "ValidationException")
	expect(t, f.ct("list-enabled-controls", map[string]any{"nextToken": "not-a-token"}), 400, "ValidationException")
	// Operations page newest first with filters.
	ops := func(input map[string]any) []string {
		t.Helper()
		var out []string
		token := ""
		for range 20 {
			in := map[string]any{"maxResults": 1}
			for k, v := range input {
				in[k] = v
			}
			if token != "" {
				in["nextToken"] = token
			}
			r := f.ct("list-control-operations", in)
			expect(t, r, 200, "")
			for _, e := range r.body["controlOperations"].([]any) {
				out = append(out, e.(map[string]any)["enabledControlIdentifier"].(string))
			}
			if token = str(r.body["nextToken"]); token == "" {
				return out
			}
		}
		t.Fatal("too many pages")
		return nil
	}
	expect(t, f.ct("disable-control", map[string]any{"enabledControlIdentifier": d}), 200, "")
	if got := join(ops(nil)...); got != join(d, d, c, b, a) {
		t.Fatalf("operations: %s", got)
	}
	for name, c := range map[string]struct {
		filter map[string]any
		want   string
	}{
		"type":    {map[string]any{"controlOperationTypes": []string{"DISABLE_CONTROL"}}, d},
		"target":  {map[string]any{"targetIdentifiers": []string{f.ou}}, join(b, a)},
		"control": {map[string]any{"controlIdentifiers": []string{ctOtherControl}}, b},
		"enabled": {map[string]any{"enabledControlIdentifiers": []string{a}}, a},
		"status":  {map[string]any{"statuses": []string{"IN_PROGRESS"}}, ""},
	} {
		if got := join(ops(map[string]any{"filter": c.filter})...); got != c.want {
			t.Errorf("operations %s: %s, want %s", name, got, c.want)
		}
	}
	// Regions are isolated.
	other := func(op string, input map[string]any) reply {
		return f.ctIn("ap-northeast-1", "controltower", "POST", "/"+op, input)
	}
	expect(t, other("get-enabled-control", map[string]any{"enabledControlIdentifier": a}), 404, "ResourceNotFoundException")
	expect(t, other("disable-control", map[string]any{"enabledControlIdentifier": a}), 404, "ResourceNotFoundException")
	r = other("list-enabled-controls", map[string]any{})
	if len(r.body["enabledControls"].([]any)) != 0 {
		t.Fatalf("other Region lists %s", r.raw)
	}
	r = other("list-control-operations", map[string]any{})
	if len(r.body["controlOperations"].([]any)) != 0 {
		t.Fatalf("other Region lists operations %s", r.raw)
	}
	r = other("enable-control", map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": f.ou})
	expect(t, r, 200, "")
	if !strings.HasPrefix(str(r.body["arn"]), "arn:aws:controltower:ap-northeast-1:") {
		t.Fatalf("other Region ARN: %s", r.raw)
	}
	// A token from another Region does not continue this one.
	r = f.ct("list-enabled-controls", map[string]any{"maxResults": 1})
	expect(t, other("list-enabled-controls", map[string]any{"maxResults": 1, "nextToken": r.body["nextToken"]}), 400, "ValidationException")
}

func TestControlTowerOperationsExpireAfterNinetyDays(t *testing.T) {
	f := ctNewFixture(t)
	f.now = time.Date(2026, 1, 1, 0, 0, 0, 500_000_000, time.UTC)
	first := str(f.enable(ctGlobalControl, f.ou, nil).body["operationIdentifier"])
	f.now = f.now.Add(ctOperationRetention)
	expect(t, f.ct("get-control-operation", map[string]any{"operationIdentifier": first}), 200, "")
	f.now = f.now.Add(time.Millisecond)
	expect(t, f.ct("get-control-operation", map[string]any{"operationIdentifier": first}), 404, "ResourceNotFoundException")
	r := f.ct("list-control-operations", map[string]any{})
	if len(r.body["controlOperations"].([]any)) != 0 {
		t.Fatalf("expired operation listed: %s", r.raw)
	}
	// The enabled control itself does not expire, and the next write purges the old record.
	r = f.ct("list-enabled-controls", map[string]any{})
	if len(r.body["enabledControls"].([]any)) != 1 {
		t.Fatalf("enabled control expired: %s", r.raw)
	}
	f.now = f.now.Add(2 * ctOperationRetention)
	second := str(f.enable(ctOtherControl, f.ou, nil).body["operationIdentifier"])
	var n int
	if err := f.db.QueryRow("SELECT count(*) FROM aws_ct_operations").Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored operations after purge: %d %v", n, err)
	}
	expect(t, f.ct("get-control-operation", map[string]any{"operationIdentifier": second}), 200, "")
}

func TestControlTowerLocalLimits(t *testing.T) {
	f := ctNewFixture(t)
	// Fill the Region to the enabled control limit with rows written as the service writes them.
	for i := range ctMaxEnabled {
		if _, err := f.db.Exec(`INSERT INTO aws_ct_enabled_controls(arn, region, seq, control, target, parameters, allowed, last_operation) VALUES(?, 'us-east-1', ?, ?, ?, '[]', '[]', '00000000-0000-0000-0000-000000000000')`,
			fmt.Sprintf("arn:aws:controltower:us-east-1:000000000000:enabledcontrol/FILL%012d", i), i+1, fmt.Sprintf("arn:aws:controlcatalog:::control/fill%d", i), f.ou); err != nil {
			t.Fatal(err)
		}
	}
	before := f.ctCounts()
	expect(t, f.enable(ctGlobalControl, f.ou, nil), 402, "ServiceQuotaExceededException")
	if f.ctCounts() != before {
		t.Fatal("a refused enable changed state")
	}
	// The limit is per Region.
	expect(t, f.ctIn("ap-northeast-1", "controltower", "POST", "/enable-control", map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": f.ou}), 200, "")
	if _, err := f.db.Exec(`DELETE FROM aws_ct_enabled_controls WHERE arn LIKE '%FILL00000000000_'`); err != nil {
		t.Fatal(err)
	}
	r := f.enable(ctGlobalControl, f.ou, map[string]any{"tags": ctManyTags(199)})
	expect(t, r, 200, "")
	path := "/tags/" + url.PathEscape(str(r.body["arn"]))
	expect(t, f.ctIn("us-east-1", "controltower", "POST", path, map[string]any{"tags": map[string]any{"k0": "replaced", "last": "x"}}), 204, "")
	expect(t, f.ctIn("us-east-1", "controltower", "POST", path, map[string]any{"tags": map[string]any{"extra": "x"}}), 400, "ValidationException")
	r = f.ctIn("us-east-1", "controltower", "GET", path, nil)
	if tags := r.body["tags"].(map[string]any); len(tags) != ctMaxTags || tags["k0"] != "replaced" || tags["extra"] != nil {
		t.Fatalf("tags after refused retag: %d", len(tags))
	}
	// The operation history keeps the newest records per Region.
	if _, err := f.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO aws_ct_operations(id, region, seq, type, control, target, enabled_control, at_ms)
		SELECT printf('%08x-0000-0000-0000-000000000000', i), 'us-east-1', 100000 + i, 'ENABLE_CONTROL', 'c', 't', 'e', ? FROM n`, ctMaxOperations, f.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	r = f.enable(ctOtherControl, f.ou, nil)
	expect(t, r, 200, "")
	last := str(r.body["operationIdentifier"])
	var n, newest int
	if err := f.db.QueryRow(`SELECT count(*), coalesce(sum(id=?),0) FROM aws_ct_operations WHERE region='us-east-1'`, last).Scan(&n, &newest); err != nil {
		t.Fatal(err)
	}
	if n != ctMaxOperations || newest != 1 {
		t.Fatalf("kept %d operations, newest kept %d", n, newest)
	}
	var other int
	if err := f.db.QueryRow(`SELECT count(*) FROM aws_ct_operations WHERE region='ap-northeast-1'`).Scan(&other); err != nil || other != 1 {
		t.Fatalf("the other Region's history was trimmed: %d %v", other, err)
	}
}

func TestControlTowerConcurrentEnablesAnswerAlreadyEnabledNotServerError(t *testing.T) {
	f := ctNewFixture(t)
	var wg sync.WaitGroup
	statuses := make(chan int, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- f.enable(ctGlobalControl, f.ou, nil).status
		}()
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for s := range statuses {
		counts[s]++
	}
	if counts[200] != 1 || counts[400] != 15 {
		t.Fatalf("statuses: %v", counts)
	}
	arn := str(f.ct("list-enabled-controls", map[string]any{}).body["enabledControls"].([]any)[0].(map[string]any)["arn"])
	statuses = make(chan int, 16)
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": []any{map[string]any{"key": "AllowedRegions", "value": i}}}).status
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 200 {
			t.Fatalf("concurrent update answered %d", s)
		}
	}
}

func TestControlTowerDisableByPairRechecksTheRowInTheTransaction(t *testing.T) {
	f := ctNewFixture(t)
	first := str(f.enable(ctGlobalControl, f.ou, nil).body["arn"])
	inner := f.engine.cfg.Authorize
	swapped := false
	f.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "controltower:DisableControl" && resource == first && !swapped {
			swapped = true
			// Another caller disables and re-enables the same pair while this one waits.
			if _, err := f.db.Exec(`UPDATE aws_ct_enabled_controls SET arn='arn:aws:controltower:us-east-1:000000000000:enabledcontrol/REPLACED00000000' WHERE arn=?`, first); err != nil {
				return "", err
			}
		}
		return inner(ctx, principal, action, resource)
	}
	expect(t, f.ct("disable-control", map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": f.ou}), 404, "ResourceNotFoundException")
	if f.ctCounts() != "1/0/1" {
		t.Fatalf("the replaced row was disabled: %s", f.ctCounts())
	}
}

func TestControlTowerDamagedStoredParametersAnswerServerError(t *testing.T) {
	f := ctNewFixture(t)
	arn := str(f.enable(ctGlobalControl, f.ou, nil).body["arn"])
	if _, err := f.db.Exec(`UPDATE aws_ct_enabled_controls SET parameters='{', allowed='{' WHERE arn=?`, arn); err != nil {
		t.Fatal(err)
	}
	expect(t, f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": arn}), 500, "")
	expect(t, f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": []any{}}), 500, "")
	var params string
	if err := f.db.QueryRow(`SELECT parameters FROM aws_ct_enabled_controls WHERE arn=?`, arn).Scan(&params); err != nil || params != "{" {
		t.Fatalf("damaged row changed: %q %v", params, err)
	}
	// Listing does not read parameters, so it still answers.
	expect(t, f.ct("list-enabled-controls", map[string]any{}), 200, "")
}

// ctFaultRun prepares a fresh database with an organization, one OU and one
// enabled control, then runs op against it.
func ctFaultRun(t *testing.T, db *sql.DB, op string, input func(ou, arn string) map[string]any) func(context.Context) error {
	t.Helper()
	catalog, err := ParseControlCatalog([]byte(ctCatalogJSON()))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", ControlCatalog: catalog,
		Now:       func() time.Time { return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) },
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
	e, err := New(db, cfg, []*Service{controlTower})
	if err != nil {
		t.Fatal(err)
	}
	org, err := organizations.New(db, "000000000000", nil, func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(name string, in map[string]any) map[string]any {
		out, code, err := org.Invoke(t.Context(), "management", "us-east-1", name, in)
		if err != nil {
			t.Fatalf("%s: %s %v", name, code, err)
		}
		return out
	}
	call("CreateOrganization", nil)
	root := call("ListRoots", nil)["Roots"].([]any)[0].(map[string]any)["Id"]
	ou := call("CreateOrganizationalUnit", map[string]any{"ParentId": root, "Name": "Workloads"})["OrganizationalUnit"].(map[string]any)["Arn"].(string)
	b := e.bindings[0]
	run := func(ctx context.Context, name string, in map[string]any) (map[string]any, error) {
		q := &request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: in}
		return q.execute()
	}
	out, err := run(t.Context(), "EnableControl", map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": ou, "tags": map[string]any{"a": "b"}})
	if err != nil {
		t.Fatal(err)
	}
	arn := out["arn"].(string)
	return func(ctx context.Context) error {
		_, err := run(ctx, op, input(ou, arn))
		return err
	}
}

func TestControlTowerStorageFaultsLeaveStateUnchanged(t *testing.T) {
	cases := map[string]func(ou, arn string) map[string]any{
		"EnableControl": func(ou, _ string) map[string]any {
			return map[string]any{"controlIdentifier": ctOtherControl, "targetIdentifier": ou, "tags": map[string]any{"x": "y"}}
		},
		"DisableControl": func(ou, _ string) map[string]any {
			return map[string]any{"controlIdentifier": ctGlobalControl, "targetIdentifier": ou}
		},
		"UpdateEnabledControl": func(_, arn string) map[string]any {
			return map[string]any{"enabledControlIdentifier": arn, "parameters": []any{map[string]any{"key": "AllowedRegions", "value": "x"}}}
		},
		"TagResource": func(_, arn string) map[string]any {
			return map[string]any{"resourceArn": arn, "tags": map[string]any{"c": "d"}}
		},
		"UntagResource": func(_, arn string) map[string]any { return map[string]any{"resourceArn": arn, "tagKeys": []any{"a"}} },
	}
	for op, input := range cases {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				return ctFaultRun(t, db, op, input)
			})
		})
	}
	reads := map[string]func(ou, arn string) map[string]any{
		"GetEnabledControl": func(_, arn string) map[string]any { return map[string]any{"enabledControlIdentifier": arn} },
		"ListEnabledControls": func(ou, _ string) map[string]any {
			return map[string]any{"targetIdentifier": ou, "includeChildren": true}
		},
		"ListControlOperations": func(string, string) map[string]any { return map[string]any{} },
		"ListTagsForResource":   func(_, arn string) map[string]any { return map[string]any{"resourceArn": arn} },
	}
	for op, input := range reads {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				return ctFaultRun(t, db, op, input)
			})
		})
	}
}

func TestControlTowerParameterLimitsAndExactDocumentNumbers(t *testing.T) {
	f := ctNewFixture(t)
	// A control with more parameter names than the local limit, so only the
	// limit can refuse 101 distinct, allowed keys.
	names := make([]string, ctMaxParameters+1)
	for i := range names {
		names[i] = fmt.Sprintf(`{"Name":"P%d"}`, i)
	}
	const wide = "arn:aws:controlcatalog:::control/wide1"
	catalog := strings.Replace(ctCatalogJSON(), `{"controls":[`, `{"controls":[{"Arn":"`+wide+`","Name":"Wide","Description":"Synthetic","Behavior":"DETECTIVE","RegionConfiguration":{"Scope":"GLOBAL"},"Parameters":[`+strings.Join(names, ",")+`]},`, 1)
	ctRestart(t, f.harness, catalog)
	params := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = map[string]any{"key": fmt.Sprintf("P%d", i), "value": i}
		}
		return out
	}
	before := f.ctCounts()
	expect(t, f.enable(wide, f.ou, map[string]any{"parameters": params(ctMaxParameters + 1)}), 400, "ValidationException")
	if f.ctCounts() != before {
		t.Fatal("a refused enable changed state")
	}
	r := f.enable(wide, f.ou, map[string]any{"parameters": params(ctMaxParameters)})
	expect(t, r, 200, "")
	arn := str(r.body["arn"])
	expect(t, f.ct("update-enabled-control", map[string]any{"enabledControlIdentifier": arn, "parameters": params(ctMaxParameters + 1)}), 400, "ValidationException")
	// A document number keeps its exact text, beyond float64 precision.
	update := func(parameters string) reply {
		req := httptest.NewRequest("POST", "/update-enabled-control", strings.NewReader(`{"enabledControlIdentifier":"`+arn+`","parameters":`+parameters+`}`))
		sign(req, "controltower", "us-east-1")
		return f.do(req)
	}
	expect(t, update(`[{"key":"P0","value":12345678901234567890},{"key":"P1","value":{"n":0.1000000000000000055511151231257827,"m":1.50,"tiny":1e-400}}]`), 200, "")
	r = f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": arn})
	for _, kept := range []string{`"value":12345678901234567890`, `"n":0.1000000000000000055511151231257827`, `"m":1.50`, `"tiny":1e-400`} {
		if !strings.Contains(r.raw, kept) {
			t.Fatalf("document number %s changed: %s", kept, r.raw)
		}
	}
	// A number beyond the range of a double is refused, at any depth, and
	// changes nothing.
	before = f.ctCounts()
	for _, parameters := range []string{`[{"key":"P0","value":1e400}]`, `[{"key":"P0","value":{"n":[-1E+309]}}]`} {
		expect(t, update(parameters), 400, "ValidationException")
	}
	if f.ctCounts() != before {
		t.Fatal("a refused document number changed state")
	}
	if again := f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": arn}); again.raw != r.raw {
		t.Fatalf("a refused document number changed the control: %s", again.raw)
	}
	ctRestart(t, f.harness, "")
	r = f.ct("get-enabled-control", map[string]any{"enabledControlIdentifier": arn})
	if !strings.Contains(r.raw, `"value":12345678901234567890`) {
		t.Fatalf("stored document number changed: %s", r.raw)
	}
	// Tokens of ListControlOperations are bound to the request.
	expect(t, f.ct("list-control-operations", map[string]any{"nextToken": "not-a-token"}), 400, "ValidationException")
	r = f.ct("list-control-operations", map[string]any{"maxResults": 1})
	expect(t, r, 200, "")
	expect(t, f.ct("list-control-operations", map[string]any{"maxResults": 1, "nextToken": r.body["nextToken"], "filter": map[string]any{"statuses": []string{"SUCCEEDED"}}}), 400, "ValidationException")
	expect(t, f.ct("list-control-operations", map[string]any{"maxResults": 1, "nextToken": r.body["nextToken"]}), 200, "")
}
