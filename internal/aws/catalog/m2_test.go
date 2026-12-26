package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// m2Net is a test double of the native EC2 store: region/id -> VPC, with the
// kind encoded in the identifier prefix.
type m2Net struct {
	vpcs  map[string]string
	calls int
}

func (n *m2Net) resolve(_ context.Context, _ *sql.Tx, region string, subnets, groups []string) (string, error) {
	n.calls++
	vpc := ""
	for _, id := range append(append([]string{}, subnets...), groups...) {
		found, ok := n.vpcs[region+"/"+id]
		if !ok {
			return "", Failure("ValidationException", "The network resource "+id+" does not exist in Region "+region+".")
		}
		if vpc == "" {
			vpc = found
		}
		if found != vpc {
			return "", Failure("ValidationException", "The network resource "+id+" is not in the VPC "+vpc+".")
		}
	}
	return vpc, nil
}

type m2Harness struct {
	*harness
	net *m2Net
}

func newM2Harness(t *testing.T) *m2Harness {
	h := newHarness(t, mainframeModernization)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	net := &m2Net{vpcs: map[string]string{
		"us-east-1/subnet-0000000a": "vpc-1", "us-east-1/subnet-0000000b": "vpc-1", "us-east-1/sg-0000000a": "vpc-1",
		"us-east-1/subnet-0000000c": "vpc-2", "us-east-1/sg-0000000c": "vpc-2",
		"ap-northeast-1/subnet-0000000a": "vpc-9", "ap-northeast-1/sg-0000000a": "vpc-9",
	}}
	h.engine.cfg.M2Network = net.resolve
	return &m2Harness{harness: h, net: net}
}

// in sends a rest-json request signed for region.
func (h *m2Harness) in(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if object, isMap := input.(map[string]any); input != nil && (!isMap || object != nil) {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "m2", region)
	return h.do(req)
}

func (h *m2Harness) call(method, path string, input any) reply {
	h.t.Helper()
	return h.in("us-east-1", method, path, input)
}

func (h *m2Harness) ok(method, path string, input any) map[string]any {
	h.t.Helper()
	r := h.call(method, path, input)
	expect(h.t, r, 200, "")
	return r.body
}

// m2Seconds is the rest-json epoch-seconds text of a time with milliseconds.
func m2Seconds(at time.Time) string {
	return fmt.Sprintf("%d.%03d", at.Unix(), at.Nanosecond()/1_000_000)
}

func m2App(name string) map[string]any {
	return map[string]any{"name": name, "engineType": "microfocus", "definition": map[string]any{"content": `{"template-version":"2.0","name":"` + name + `"}`}}
}

func m2Env(name string) map[string]any {
	return map[string]any{"name": name, "engineType": "microfocus", "engineVersion": "8.0.6", "instanceType": "M2.m5.large",
		"subnetIds": []any{"subnet-0000000a", "subnet-0000000b"}, "securityGroupIds": []any{"sg-0000000a"}}
}

func m2With(base map[string]any, pairs ...any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] == nil {
			delete(out, pairs[i].(string))
			continue
		}
		out[pairs[i].(string)] = pairs[i+1]
	}
	return out
}

func (h *m2Harness) count(table, where string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table + " WHERE " + where).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *m2Harness) rows() (int, int) {
	return h.count("aws_catalog_resources", "service='m2'"), h.count("aws_m2_application_versions", "1")
}

func TestM2ApplicationVersionsKeepTheirDefinitions(t *testing.T) {
	h := newM2Harness(t)
	created := h.ok("POST", "/applications", m2With(m2App("payroll"), "description", "first"))
	id := str(created["applicationId"])
	if fmt.Sprint(created["applicationVersion"]) != "1" {
		t.Fatalf("create %v", created)
	}
	first := h.ok("GET", "/applications/"+id+"/versions/1", nil)
	app := h.ok("GET", "/applications/"+id, nil)
	stamp, isNumber := first["creationTime"].(json.Number)
	if first["definitionContent"] != `{"template-version":"2.0","name":"payroll"}` || first["name"] != "payroll" || first["status"] != "Available" ||
		first["description"] != "first" || !isNumber || string(stamp) != m2Seconds(h.now) || app["latestVersion"].(map[string]any)["creationTime"] != stamp {
		t.Fatalf("version 1 %v / %v", first, app)
	}

	h.now = h.now.Add(time.Minute)
	second := h.ok("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 1, "definition": map[string]any{"content": `{"v":2}`}})
	if fmt.Sprint(second["applicationVersion"]) != "2" {
		t.Fatalf("update %v", second)
	}
	h.now = h.now.Add(time.Minute)
	h.ok("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 2, "description": "third"})
	third := h.ok("GET", "/applications/"+id+"/versions/3", nil)
	if third["definitionContent"] != `{"v":2}` || third["description"] != "third" || third["creationTime"] != json.Number(m2Seconds(h.now)) {
		t.Fatalf("description-only update copies the previous definition: %v", third)
	}
	if got := h.ok("GET", "/applications/"+id+"/versions/1", nil); got["definitionContent"] != `{"template-version":"2.0","name":"payroll"}` || got["description"] != "first" {
		t.Fatalf("earlier version changed: %v", got)
	}

	page := h.ok("GET", "/applications/"+id+"/versions?maxResults=2", nil)
	items := page["applicationVersions"].([]any)
	if len(items) != 2 || fmt.Sprint(items[0].(map[string]any)["applicationVersion"]) != "1" || page["nextToken"] != "2" {
		t.Fatalf("first page %v", page)
	}
	rest := h.ok("GET", "/applications/"+id+"/versions?maxResults=2&nextToken=2", nil)
	if items := rest["applicationVersions"].([]any); len(items) != 1 || fmt.Sprint(items[0].(map[string]any)["applicationVersion"]) != "3" || rest["nextToken"] != nil {
		t.Fatalf("second page %v", rest)
	}
	if all := h.ok("GET", "/applications/"+id+"/versions", nil); len(all["applicationVersions"].([]any)) != 3 || all["nextToken"] != nil {
		t.Fatalf("default page %v", all)
	}
	for _, token := range []string{"x", "0", "-1", "02", "2a"} {
		expect(t, h.call("GET", "/applications/"+id+"/versions?nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
	}
	expect(t, h.call("GET", "/applications/"+id+"/versions/4", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", "/applications/missing0001/versions/1", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", "/applications/missing0001/versions", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 2, "description": "stale"}), 409, "ConflictException")

	expect(t, h.call("DELETE", "/applications/"+id, nil), 200, "")
	if _, versions := h.rows(); versions != 0 {
		t.Fatalf("versions left after delete: %d", versions)
	}
}

func TestM2DefaultVersionPageIsFifty(t *testing.T) {
	h := newM2Harness(t)
	id := str(h.ok("POST", "/applications", m2App("paged"))["applicationId"])
	for v := 1; v < m2MaxVersions; v++ {
		h.ok("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": v, "description": fmt.Sprint(v)})
	}
	if m2DefaultPage != 50 || m2MaxVersions != 25 {
		t.Fatal("limits changed")
	}
	// 25 versions fit in the default page; a page of 24 leaves one.
	if got := h.ok("GET", "/applications/"+id+"/versions", nil); len(got["applicationVersions"].([]any)) != 25 || got["nextToken"] != nil {
		t.Fatalf("default page %v", got)
	}
	if got := h.ok("GET", "/applications/"+id+"/versions?maxResults=24", nil); got["nextToken"] != "24" {
		t.Fatalf("page of 24 %v", got)
	}
	expect(t, h.call("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 25, "description": "26"}), 400, "ValidationException")
	if _, versions := h.rows(); versions != 25 {
		t.Fatalf("versions %d", versions)
	}
}

func TestM2RefusedRequestsChangeNothing(t *testing.T) {
	h := newM2Harness(t)
	id := str(h.ok("POST", "/applications", m2App("kept"))["applicationId"])
	envID := str(h.ok("POST", "/environments", m2Env("kept-env"))["environmentId"])
	arn := "arn:aws:m2:us-east-1:000000000000:app/" + id
	beforeRows, beforeVersions := h.rows()
	for name, test := range map[string]struct {
		method, path string
		input        map[string]any
		code         string
		status       int
	}{
		"s3 location":          {"POST", "/applications", m2With(m2App("a1"), "definition", map[string]any{"s3Location": "s3://b/k"}), "ValidationException", 400},
		"both":                 {"POST", "/applications", m2With(m2App("a2"), "definition", map[string]any{"s3Location": "s3://b/k", "content": "{}"}), "ValidationException", 400},
		"neither":              {"POST", "/applications", m2With(m2App("a3"), "definition", map[string]any{}), "ValidationException", 400},
		"array":                {"POST", "/applications", m2With(m2App("a4"), "definition", map[string]any{"content": "[1]"}), "ValidationException", 400},
		"null":                 {"POST", "/applications", m2With(m2App("a5"), "definition", map[string]any{"content": "null"}), "ValidationException", 400},
		"trailing":             {"POST", "/applications", m2With(m2App("a6"), "definition", map[string]any{"content": `{"a":1}]`}), "ValidationException", 400},
		"two objects":          {"POST", "/applications", m2With(m2App("a7"), "definition", map[string]any{"content": `{} {}`}), "ValidationException", 400},
		"not json":             {"POST", "/applications", m2With(m2App("a8"), "definition", map[string]any{"content": "nope"}), "ValidationException", 400},
		"kms":                  {"POST", "/applications", m2With(m2App("a9"), "kmsKeyId", "alias/x"), "ValidationException", 400},
		"control description":  {"POST", "/applications", m2With(m2App("b1"), "description", "a\x00b"), "ValidationException", 400},
		"reserved tag":         {"POST", "/applications", m2With(m2App("b2"), "tags", map[string]any{"aws:x": "v"}), "ValidationException", 400},
		"reserved tag case":    {"POST", "/applications", m2With(m2App("b3"), "tags", map[string]any{"AWS:x": "v"}), "ValidationException", 400},
		"engine":               {"POST", "/applications", m2With(m2App("b4"), "engineType", "other"), "ValidationException", 400},
		"duplicate name":       {"POST", "/applications", m2App("kept"), "ConflictException", 409},
		"update s3":            {"PATCH", "/applications/" + id, map[string]any{"currentApplicationVersion": 1, "definition": map[string]any{"s3Location": "s3://b/k"}}, "ValidationException", 400},
		"update control":       {"PATCH", "/applications/" + id, map[string]any{"currentApplicationVersion": 1, "description": "\x07"}, "ValidationException", 400},
		"update stale":         {"PATCH", "/applications/" + id, map[string]any{"currentApplicationVersion": 2, "description": "x"}, "ConflictException", 409},
		"tag reserved":         {"POST", "/tags/" + url.PathEscape(arn), map[string]any{"tags": map[string]any{"Aws:k": "v"}}, "ValidationException", 400},
		"env kms":              {"POST", "/environments", m2With(m2Env("e1"), "kmsKeyId", "k"), "ValidationException", 400},
		"env storage":          {"POST", "/environments", m2With(m2Env("e2"), "storageConfigurations", []any{map[string]any{"efs": map[string]any{"fileSystemId": "fs-1", "mountPoint": "/m2/mount/x"}}}), "ValidationException", 400},
		"env no version":       {"POST", "/environments", m2With(m2Env("e3"), "engineVersion", nil), "ValidationException", 400},
		"env no subnets":       {"POST", "/environments", m2With(m2Env("e4"), "subnetIds", nil), "ValidationException", 400},
		"env empty subnets":    {"POST", "/environments", m2With(m2Env("e4b"), "subnetIds", []any{}), "ValidationException", 400},
		"env no groups":        {"POST", "/environments", m2With(m2Env("e5"), "securityGroupIds", nil), "ValidationException", 400},
		"env duplicate subnet": {"POST", "/environments", m2With(m2Env("e6"), "subnetIds", []any{"subnet-0000000a", "subnet-0000000a"}), "ValidationException", 400},
		"env missing subnet":   {"POST", "/environments", m2With(m2Env("e7"), "subnetIds", []any{"subnet-0000000f"}), "ValidationException", 400},
		"env other vpc":        {"POST", "/environments", m2With(m2Env("e8"), "securityGroupIds", []any{"sg-0000000c"}), "ValidationException", 400},
		"env capacity zero":    {"POST", "/environments", m2With(m2Env("e9"), "highAvailabilityConfig", map[string]any{"desiredCapacity": 0}), "ValidationException", 400},
		"env capacity 101":     {"POST", "/environments", m2With(m2Env("f1"), "highAvailabilityConfig", map[string]any{"desiredCapacity": 101}), "ValidationException", 400},
		"env capacity 13":      {"POST", "/environments", m2With(m2Env("f2"), "highAvailabilityConfig", map[string]any{"desiredCapacity": 13}), "ServiceQuotaExceededException", 402},
		"env window format":    {"POST", "/environments", m2With(m2Env("f3"), "preferredMaintenanceWindow", "sun:23:45"), "ValidationException", 400},
		"env window day":       {"POST", "/environments", m2With(m2Env("f4"), "preferredMaintenanceWindow", "sund:23:45-mon:00:15"), "ValidationException", 400},
		"env window hour":      {"POST", "/environments", m2With(m2Env("f5"), "preferredMaintenanceWindow", "sun:24:00-mon:00:15"), "ValidationException", 400},
		"env window minute":    {"POST", "/environments", m2With(m2Env("f6"), "preferredMaintenanceWindow", "sun:23:60-mon:00:15"), "ValidationException", 400},
		"env window digits":    {"POST", "/environments", m2With(m2Env("f7"), "preferredMaintenanceWindow", "sun:1:00-sun:02:00"), "ValidationException", 400},
		"env window 24h":       {"POST", "/environments", m2With(m2Env("f8"), "preferredMaintenanceWindow", "sun:01:00-mon:01:00"), "ValidationException", 400},
		"env window empty":     {"POST", "/environments", m2With(m2Env("f9"), "preferredMaintenanceWindow", "sun:01:00-sun:01:00"), "ValidationException", 400},
		"env control":          {"POST", "/environments", m2With(m2Env("g1"), "description", "a\nb"), "ValidationException", 400},
		"env reserved tag":     {"POST", "/environments", m2With(m2Env("g2"), "tags", map[string]any{"aWs:k": "v"}), "ValidationException", 400},
		"env duplicate name":   {"POST", "/environments", m2Env("kept-env"), "ConflictException", 409},
		"env engine":           {"POST", "/environments", m2With(m2Env("g3"), "engineType", "cobol"), "ValidationException", 400},
		"list app names":       {"GET", "/applications?names=kept", nil, "ValidationException", 400},
		"list env names":       {"GET", "/environments?names=kept-env", nil, "ValidationException", 400},
		"delete missing app":   {"DELETE", "/applications/missing0001", nil, "ValidationException", 400},
		"delete missing env":   {"DELETE", "/environments/missing0001", nil, "ValidationException", 400},
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, h.call(test.method, test.path, test.input), test.status, test.code)
			if rows, versions := h.rows(); rows != beforeRows || versions != beforeVersions {
				t.Fatalf("refusal changed state: %d/%d -> %d/%d", beforeRows, beforeVersions, rows, versions)
			}
		})
	}
	if r := h.call("POST", "/applications", m2With(m2App("c1"), "definition", map[string]any{"s3Location": "s3://b/k"})); !strings.Contains(r.raw, "does not read application definitions from Amazon S3") {
		t.Fatalf("s3Location refusal %s", r.raw)
	}
	if got := h.ok("GET", "/applications/"+id, nil); fmt.Sprint(got["latestVersion"].(map[string]any)["applicationVersion"]) != "1" || got["description"] != nil {
		t.Fatalf("application changed %v", got)
	}
	if got := h.ok("GET", "/environments/"+envID, nil); got["status"] != "Available" {
		t.Fatalf("environment %v", got)
	}
}

func TestM2MaintenanceWindowsInsideTheRule(t *testing.T) {
	h := newM2Harness(t)
	for i, window := range []string{"sun:23:45-mon:00:15", "sat:01:00-sat:03:00", "SUN:23:00-MON:22:59", "mon:00:00-mon:00:01"} {
		r := h.ok("POST", "/environments", m2With(m2Env(fmt.Sprintf("w%d", i)), "preferredMaintenanceWindow", window))
		if got := h.ok("GET", "/environments/"+str(r["environmentId"]), nil); got["preferredMaintenanceWindow"] != window {
			t.Fatalf("window %s -> %v", window, got)
		}
	}
}

func TestM2EnvironmentLifecycle(t *testing.T) {
	h := newM2Harness(t)
	created := h.ok("POST", "/environments", m2With(m2Env("batch"), "description", "fixture", "highAvailabilityConfig", map[string]any{"desiredCapacity": 12},
		"publiclyAccessible", true, "networkType", "dual", "tags", map[string]any{"team": "a"}))
	id := str(created["environmentId"])
	if len(id) != 10 || len(created) != 1 {
		t.Fatalf("create %v", created)
	}
	got := h.ok("GET", "/environments/"+id, nil)
	if got["environmentArn"] != "arn:aws:m2:us-east-1:000000000000:env/"+id || got["status"] != "Available" || got["vpcId"] != "vpc-1" ||
		got["engineVersion"] != "8.0.6" || got["instanceType"] != "M2.m5.large" || got["description"] != "fixture" || got["publiclyAccessible"] != true ||
		got["networkType"] != "dual" || fmt.Sprint(got["highAvailabilityConfig"].(map[string]any)["desiredCapacity"]) != "12" ||
		fmt.Sprint(got["subnetIds"]) != "[subnet-0000000a subnet-0000000b]" || fmt.Sprint(got["securityGroupIds"]) != "[sg-0000000a]" ||
		got["tags"].(map[string]any)["team"] != "a" || got["actualCapacity"] != nil || got["loadBalancerArn"] != nil || got["preferredMaintenanceWindow"] != nil {
		t.Fatalf("get %v", got)
	}
	if got["creationTime"] != json.Number(m2Seconds(h.now)) {
		t.Fatalf("creationTime %v", got["creationTime"])
	}
	h.ok("POST", "/environments", m2With(m2Env("online"), "engineType", "bluage", "engineVersion", "3.5.0"))
	all := h.ok("GET", "/environments", nil)["environments"].([]any)
	blu := h.ok("GET", "/environments?engineType=bluage", nil)["environments"].([]any)
	if len(all) != 2 || len(blu) != 1 || blu[0].(map[string]any)["name"] != "online" || all[0].(map[string]any)["engineVersion"] != "8.0.6" {
		t.Fatalf("lists %v / %v", all, blu)
	}
	page := h.ok("GET", "/environments?maxResults=1", nil)
	next := h.ok("GET", "/environments?maxResults=1&nextToken="+url.QueryEscape(str(page["nextToken"])), nil)
	if len(page["environments"].([]any)) != 1 || next["environments"].([]any)[0].(map[string]any)["name"] != "online" || next["nextToken"] != nil {
		t.Fatalf("paging %v / %v", page, next)
	}

	path := "/environments/" + id
	for _, input := range []map[string]any{{}, {"engineVersion": "9.0"}, {"forceUpdate": true, "instanceType": "M2.m5.large"}, {"applyDuringMaintenanceWindow": true, "desiredCapacity": 1}, {"preferredMaintenanceWindow": "bad"}, {"desiredCapacity": -1}} {
		expect(t, h.call("PATCH", path, input), 400, "ValidationException")
	}
	expect(t, h.call("PATCH", path, map[string]any{"desiredCapacity": 13, "instanceType": "M2.m5.xlarge"}), 402, "ServiceQuotaExceededException")
	if response := h.ok("PATCH", path, map[string]any{"desiredCapacity": 0}); len(response) != 1 || response["environmentId"] != id {
		t.Fatalf("update: %v", response)
	}
	if after := h.ok("GET", path, nil); fmt.Sprint(lookupPath(after, "highAvailabilityConfig.desiredCapacity")) != "0" || after["instanceType"] != got["instanceType"] {
		t.Fatalf("update after refusal: %v", after)
	}
	escaped := url.PathEscape(str(got["environmentArn"]))
	expect(t, h.call("POST", "/tags/"+escaped, map[string]any{"tags": map[string]any{"k": "v"}}), 200, "")
	if tags := h.ok("GET", "/tags/"+escaped, nil)["tags"].(map[string]any); len(tags) != 2 {
		t.Fatalf("tags %v", tags)
	}
	expect(t, h.call("DELETE", "/tags/"+escaped+"?tagKeys=k", nil), 200, "")

	// Names are unique within the account, so another Region refuses it too.
	expect(t, h.in("ap-northeast-1", "POST", "/environments", m2With(m2Env("batch"), "subnetIds", []any{"subnet-0000000a"})), 409, "ConflictException")
	other := h.in("ap-northeast-1", "POST", "/environments", m2With(m2Env("tokyo"), "subnetIds", []any{"subnet-0000000a"}))
	expect(t, other, 200, "")
	if got := h.in("ap-northeast-1", "GET", "/environments/"+str(other.body["environmentId"]), nil); got.body["vpcId"] != "vpc-9" {
		t.Fatalf("tokyo %v", got.body)
	}
	expect(t, h.in("ap-northeast-1", "GET", "/environments/"+id, nil), 404, "ResourceNotFoundException")
	if items := h.in("ap-northeast-1", "GET", "/environments", nil).body["environments"].([]any); len(items) != 1 {
		t.Fatalf("Region isolation %v", items)
	}
	// The us-east-1 network does not resolve another Region's subnet.
	expect(t, h.call("POST", "/environments", m2With(m2Env("cross"), "subnetIds", []any{"subnet-0000000c"}, "securityGroupIds", []any{"sg-0000000a"})), 400, "ValidationException")

	expect(t, h.call("DELETE", "/environments/"+id, nil), 200, "")
	expect(t, h.call("GET", "/environments/"+id, nil), 404, "ResourceNotFoundException")
	// The name is free again once the environment is deleted.
	h.ok("POST", "/environments", m2Env("batch"))
}

func TestM2EnvironmentWithoutNativeNetworkIsRefused(t *testing.T) {
	h := newM2Harness(t)
	h.engine.cfg.M2Network = nil
	expect(t, h.call("POST", "/environments", m2Env("nonet")), 400, "ValidationException")
	if rows, _ := h.rows(); rows != 0 {
		t.Fatalf("stored %d rows", rows)
	}
}

func TestM2DocumentedQuotas(t *testing.T) {
	h := newM2Harness(t)
	for i := 0; i < 20; i++ {
		h.ok("POST", "/applications", m2App(fmt.Sprintf("app-%02d", i)))
		h.ok("POST", "/environments", m2Env(fmt.Sprintf("env-%02d", i)))
	}
	expect(t, h.call("POST", "/applications", m2App("app-20")), 402, "ServiceQuotaExceededException")
	expect(t, h.call("POST", "/environments", m2Env("env-20")), 402, "ServiceQuotaExceededException")
	if rows, versions := h.rows(); rows != 40 || versions != 20 {
		t.Fatalf("rows %d versions %d", rows, versions)
	}
	// The quota is per Region.
	expect(t, h.in("ap-northeast-1", "POST", "/applications", m2App("app-20")), 200, "")
}

func TestM2AuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := newM2Harness(t)
	role := "arn:aws:iam::000000000000:role/m2-runtime"
	created := h.ok("POST", "/applications", m2With(m2App("seen"), "roleArn", role, "tags", map[string]any{"t": "1"}))
	id := str(created["applicationId"])
	arn := "arn:aws:m2:us-east-1:000000000000:app/" + id
	calls := strings.Join(h.policy.calls, "\n")
	for _, want := range []string{"m2:CreateApplication *", "iam:PassRole " + role, "m2:TagResource " + arn} {
		if !strings.Contains(calls, want) {
			t.Fatalf("missing check %q in\n%s", want, calls)
		}
	}
	h.policy.calls = nil
	h.ok("POST", "/applications", m2App("untagged"))
	if calls := strings.Join(h.policy.calls, "\n"); strings.Contains(calls, "TagResource") || strings.Contains(calls, "PassRole") {
		t.Fatalf("unexpected dependent checks\n%s", calls)
	}
	h.policy.calls = nil
	envID := str(h.ok("POST", "/environments", m2With(m2Env("seen-env"), "tags", map[string]any{"t": "1"}))["environmentId"])
	envARN := "arn:aws:m2:us-east-1:000000000000:env/" + envID
	if calls := strings.Join(h.policy.calls, "\n"); !strings.Contains(calls, "m2:CreateEnvironment *") || !strings.Contains(calls, "m2:TagResource "+envARN) {
		t.Fatalf("environment checks\n%s", calls)
	}

	h.policy.calls = nil
	h.ok("GET", "/applications", nil)
	h.ok("GET", "/environments", nil)
	h.ok("GET", "/environments/"+envID, nil)
	h.ok("GET", "/applications/"+id+"/versions", nil)
	h.ok("GET", "/applications/"+id+"/versions/1", nil)
	calls = strings.Join(h.policy.calls, "\n")
	for _, want := range []string{"m2:ListApplications *", "m2:ListEnvironments *", "m2:GetEnvironment " + envARN, "m2:ListApplicationVersions " + arn, "m2:GetApplicationVersion " + arn} {
		if !strings.Contains(calls, want) {
			t.Fatalf("missing check %q in\n%s", want, calls)
		}
	}
	rows, versions := h.rows()
	decisions := map[string]func(string, string) string{
		"explicit": func(string, string) string { return "explicit-deny" },
		"implicit": func(string, string) string { return "implicit-deny" },
	}
	for mode, decide := range decisions {
		for _, test := range []struct {
			name, action, method, path string
			input                      map[string]any
		}{
			{"pass role", "iam:PassRole", "POST", "/applications", m2With(m2App("denied-role"), "roleArn", role)},
			{"tag app", "m2:TagResource", "POST", "/applications", m2With(m2App("denied-tag"), "tags", map[string]any{"t": "1"})},
			{"create app", "m2:CreateApplication", "POST", "/applications", m2App("denied-app")},
			{"tag env", "m2:TagResource", "POST", "/environments", m2With(m2Env("denied-tag"), "tags", map[string]any{"t": "1"})},
			{"create env", "m2:CreateEnvironment", "POST", "/environments", m2Env("denied-env")},
			{"version of existing", "m2:GetApplicationVersion", "GET", "/applications/" + id + "/versions/1", nil},
			{"version of missing", "m2:GetApplicationVersion", "GET", "/applications/missing0001/versions/1", nil},
			{"versions of existing", "m2:ListApplicationVersions", "GET", "/applications/" + id + "/versions", nil},
			{"versions of missing", "m2:ListApplicationVersions", "GET", "/applications/missing0001/versions", nil},
			{"update", "m2:UpdateApplication", "PATCH", "/applications/" + id, map[string]any{"currentApplicationVersion": 1, "definition": map[string]any{"content": "{}"}}},
			{"update env", "m2:UpdateEnvironment", "PATCH", "/environments/" + envID, map[string]any{"instanceType": "M2.m5.xlarge"}},
			{"get env", "m2:GetEnvironment", "GET", "/environments/" + envID, nil},
			{"delete env", "m2:DeleteEnvironment", "DELETE", "/environments/" + envID, nil},
			{"delete app", "m2:DeleteApplication", "DELETE", "/applications/" + id, nil},
		} {
			t.Run(mode+" "+test.name, func(t *testing.T) {
				h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
					if action == test.action {
						return decide(action, resource), nil
					}
					return "allowed", nil
				}
				expect(t, h.call(test.method, test.path, test.input), 403, "AccessDeniedException")
				if r, v := h.rows(); r != rows || v != versions {
					t.Fatalf("denied request changed state")
				}
			})
		}
	}
	// A deny on one application's ARN stops reading its versions only.
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if resource == arn {
			return "explicit-deny", nil
		}
		return "allowed", nil
	}
	expect(t, h.call("GET", "/applications/"+id+"/versions/1", nil), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/applications/missing0001/versions/1", nil), 404, "ResourceNotFoundException")
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) {
		return "", errors.New("authorizer down")
	}
	if r := h.call("GET", "/applications/"+id+"/versions/1", nil); r.status != 500 {
		t.Fatalf("authorizer failure %d %s", r.status, r.raw)
	}
}

func TestM2ClientTokens(t *testing.T) {
	h := newM2Harness(t)
	env := m2With(m2Env("tokened"), "clientToken", "token-1")
	first := h.ok("POST", "/environments", env)
	h.now = h.now.Add(59 * time.Minute)
	if again := h.ok("POST", "/environments", env); again["environmentId"] != first["environmentId"] {
		t.Fatalf("replay within the hour %v %v", first, again)
	}
	expect(t, h.call("POST", "/environments", m2With(env, "description", "different")), 409, "ConflictException")
	// The token expires after one hour; the same name is then a new request
	// that conflicts on the name, and a renamed request succeeds with it.
	h.now = h.now.Add(2 * time.Minute)
	expect(t, h.call("POST", "/environments", env), 409, "ConflictException")
	renamed := h.ok("POST", "/environments", m2With(env, "name", "tokened-2"))
	if renamed["environmentId"] == first["environmentId"] {
		t.Fatal("expired token replayed")
	}
	if n := h.count("aws_catalog_idempotency", "service='m2' AND operation='CreateEnvironment'"); n != 1 {
		t.Fatalf("token rows %d", n)
	}

	app := m2With(m2App("tokened"), "clientToken", "token-a")
	made := h.ok("POST", "/applications", app)
	h.now = h.now.Add(23 * time.Hour)
	if again := h.ok("POST", "/applications", app); again["applicationId"] != made["applicationId"] {
		t.Fatalf("application replay %v %v", made, again)
	}
	if _, versions := h.rows(); versions != 1 {
		t.Fatalf("replay stored another version: %d", versions)
	}
}

// Rows written by the earlier catalog release have no stored versions: that
// release discarded the definition.
func TestM2EarlierReleaseApplicationsKeepWorking(t *testing.T) {
	h := newM2Harness(t)
	id := str(h.ok("POST", "/applications", m2App("legacy"))["applicationId"])
	h.ok("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 1, "description": "second"})
	inject(t, h.db, "DELETE FROM aws_m2_application_versions")
	// Restart on the same database: start-up must accept the rows.
	engine, err := New(h.db, h.engine.cfg, []*Service{mainframeModernization})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if got := h.ok("GET", "/applications/"+id, nil); fmt.Sprint(got["latestVersion"].(map[string]any)["applicationVersion"]) != "2" || got["status"] != "Created" {
		t.Fatalf("legacy get %v", got)
	}
	if got := h.ok("GET", "/applications/"+id+"/versions", nil); len(got["applicationVersions"].([]any)) != 0 {
		t.Fatalf("legacy versions %v", got)
	}
	r := h.call("GET", "/applications/"+id+"/versions/2", nil)
	expect(t, r, 404, "ResourceNotFoundException")
	if !strings.Contains(r.raw, "earlier simulator release") {
		t.Fatalf("legacy message %s", r.raw)
	}
	expect(t, h.call("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 2, "description": "third"}), 400, "ValidationException")
	h.ok("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 2, "definition": map[string]any{"content": `{"v":3}`}})
	h.ok("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 3, "description": "fourth"})
	if got := h.ok("GET", "/applications/"+id+"/versions/4", nil); got["definitionContent"] != `{"v":3}` {
		t.Fatalf("version 4 %v", got)
	}
	expect(t, h.call("DELETE", "/applications/"+id, nil), 200, "")
}

func TestM2StateSurvivesRestart(t *testing.T) {
	h := newM2Harness(t)
	id := str(h.ok("POST", "/applications", m2App("durable"))["applicationId"])
	envID := str(h.ok("POST", "/environments", m2Env("durable-env"))["environmentId"])
	engine, err := New(h.db, h.engine.cfg, []*Service{mainframeModernization})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if got := h.ok("GET", "/applications/"+id+"/versions/1", nil); got["name"] != "durable" {
		t.Fatalf("after restart %v", got)
	}
	if got := h.ok("GET", "/environments/"+envID, nil); got["vpcId"] != "vpc-1" {
		t.Fatalf("after restart %v", got)
	}
}

func TestM2ConcurrentUpdatesNeverFail(t *testing.T) {
	h := newM2Harness(t)
	id := str(h.ok("POST", "/applications", m2App("busy"))["applicationId"])
	var wg sync.WaitGroup
	statuses := make(chan int, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- h.call("PATCH", "/applications/"+id, map[string]any{"currentApplicationVersion": 1, "definition": map[string]any{"content": fmt.Sprintf(`{"n":%d}`, i)}}).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	won := 0
	for status := range statuses {
		switch status {
		case 200:
			won++
		case 409:
		default:
			t.Fatalf("status %d", status)
		}
	}
	if _, versions := h.rows(); won != 1 || versions != 2 {
		t.Fatalf("won %d versions %d", won, versions)
	}
}

func TestM2StoredRowsThatCannotBeReadAnswer500(t *testing.T) {
	h := newM2Harness(t)
	id := str(h.ok("POST", "/applications", m2App("damaged"))["applicationId"])
	inject(t, h.db, "UPDATE aws_m2_application_versions SET version='x'")
	if r := h.call("GET", "/applications/"+id+"/versions", nil); r.status != 500 {
		t.Fatalf("damaged list %d %s", r.status, r.raw)
	}
}

func TestM2UnboundOperationsAnswer501(t *testing.T) {
	h := newM2Harness(t)
	for _, test := range []struct{ method, path string }{
		{"GET", "/engine-versions"}, {"GET", "/signed-bi-url"}, {"GET", "/applications/abc/batch-job-executions/job1/steps"},
	} {
		expect(t, h.call(test.method, test.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

// Unsigned first-party requests to /applications and /environments are not
// routed to m2 without X-Simulator-Service, so the served reference requires it.
func TestM2ReferenceRequiresTheServiceHeader(t *testing.T) {
	h := newM2Harness(t)
	paths := h.engine.OpenAPI()["m2"]["paths"].(map[string]any)
	for _, path := range []string{"/applications", "/environments", "/applications/{applicationId}/versions/{applicationVersion}"} {
		for method, raw := range paths[path].(map[string]any) {
			header := raw.(map[string]any)["parameters"].([]any)[0].(map[string]any)
			if header["name"] != "X-Simulator-Service" || header["required"] != true || header["schema"].(map[string]any)["default"] != "m2" {
				t.Fatalf("%s %s: %v", method, path, header)
			}
		}
	}
	unsigned := httptest.NewRequest("GET", "/environments", nil)
	if h.engine.Owns(unsigned) {
		t.Fatal("an unsigned request without the header was routed")
	}
	unsigned.Header.Set("X-Simulator-Service", "m2")
	if !h.engine.Owns(unsigned) {
		t.Fatal("the header does not route an unsigned request")
	}
}
