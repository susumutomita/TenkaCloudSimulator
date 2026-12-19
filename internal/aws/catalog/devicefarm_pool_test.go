package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// dfHarness serves Device Farm with us-west-2, its only Region, enabled.
func dfHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, deviceFarm)
	dfServeWest(h)
	return h
}

func dfServeWest(h *harness) {
	h.t.Helper()
	cfg := h.engine.cfg
	cfg.Regions = []string{"us-east-1", dfRegion, "ap-northeast-1"}
	engine, err := New(h.db, cfg, []*Service{deviceFarm})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
}

func dfIn(h *harness, region, op string, in map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(in)
	req := newJSONRequest(h, dfModel, op, data, region)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	return h.do(req)
}

func df(h *harness, op string, in map[string]any) reply {
	h.t.Helper()
	return dfIn(h, dfRegion, op, in)
}

func dfProjectARN(h *harness, name string) string {
	h.t.Helper()
	r := df(h, "CreateProject", map[string]any{"name": name})
	expect(h.t, r, 200, "")
	return str(r.body["project"].(map[string]any)["arn"])
}

func dfRule(attribute, operator, value string) map[string]any {
	return map[string]any{"attribute": attribute, "operator": operator, "value": value}
}

func dfCreate(h *harness, project, name string, extra map[string]any) reply {
	h.t.Helper()
	in := map[string]any{"projectArn": project, "name": name, "rules": []any{dfRule("PLATFORM", "EQUALS", `"ANDROID"`)}}
	for k, v := range extra {
		in[k] = v
	}
	return df(h, "CreateDevicePool", in)
}

func dfPoolARN(h *harness, project, name string) string {
	h.t.Helper()
	r := dfCreate(h, project, name, nil)
	expect(h.t, r, 200, "")
	return str(r.body["devicePool"].(map[string]any)["arn"])
}

func dfPools(h *harness) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='devicefarm' AND kind='devicePool'").Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestDeviceFarmDevicePoolLifecycleOverTheWire(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	if !strings.HasPrefix(project, "arn:aws:devicefarm:us-west-2:000000000000:project:") {
		t.Fatalf("project %s", project)
	}
	projectID := strings.TrimPrefix(project, "arn:aws:devicefarm:us-west-2:000000000000:project:")
	created := dfCreate(h, project, "phones", map[string]any{"description": "line one\nline two", "maxDevices": 3,
		"rules": []any{dfRule("PLATFORM", "EQUALS", `"ANDROID"`), dfRule("OS_VERSION", "GREATER_THAN_OR_EQUALS", `"12"`)}})
	expect(t, created, 200, "")
	pool := created.body["devicePool"].(map[string]any)
	arn := str(pool["arn"])
	if !strings.HasPrefix(arn, "arn:aws:devicefarm:us-west-2:000000000000:devicepool:"+projectID+"/") {
		t.Fatalf("pool arn %s", arn)
	}
	if pool["type"] != "PRIVATE" || pool["maxDevices"] != json.Number("3") || pool["description"] != "line one\nline two" || len(pool["rules"].([]any)) != 2 {
		t.Fatalf("created %s", created.raw)
	}
	got := df(h, "GetDevicePool", map[string]any{"arn": arn})
	expect(t, got, 200, "")
	if !strings.Contains(got.raw, `"maxDevices":3`) || got.body["devicePool"].(map[string]any)["name"] != "phones" {
		t.Fatalf("get %s", got.raw)
	}
	// The whole rule list is replaced; clearMaxDevices removes maxDevices.
	updated := df(h, "UpdateDevicePool", map[string]any{"arn": arn, "name": "tablets", "clearMaxDevices": true,
		"rules": []any{dfRule("FORM_FACTOR", "IN", `["TABLET"]`)}})
	expect(t, updated, 200, "")
	p := updated.body["devicePool"].(map[string]any)
	if p["name"] != "tablets" || p["maxDevices"] != nil || len(p["rules"].([]any)) != 1 || p["description"] != "line one\nline two" {
		t.Fatalf("updated %s", updated.raw)
	}
	// What Get returns round-trips through Update unchanged.
	again := df(h, "GetDevicePool", map[string]any{"arn": arn}).body["devicePool"].(map[string]any)
	round := map[string]any{"arn": arn, "name": again["name"], "description": again["description"], "rules": again["rules"]}
	if r := df(h, "UpdateDevicePool", round); r.status != 200 || fmt.Sprint(r.body["devicePool"]) != fmt.Sprint(again) {
		t.Fatalf("round trip %s", r.raw)
	}
	// clearMaxDevices=false changes nothing; maxDevices sets the value.
	expect(t, df(h, "UpdateDevicePool", map[string]any{"arn": arn, "clearMaxDevices": false}), 200, "")
	if r := df(h, "UpdateDevicePool", map[string]any{"arn": arn, "maxDevices": 7}); !strings.Contains(r.raw, `"maxDevices":7`) {
		t.Fatalf("max %s", r.raw)
	}
	var name string
	if err := h.db.QueryRow("SELECT name FROM aws_catalog_resources WHERE arn=?", arn).Scan(&name); err != nil || name != "tablets" {
		t.Fatalf("stored name %q %v", name, err)
	}
	listed := df(h, "ListDevicePools", map[string]any{"arn": project})
	expect(t, listed, 200, "")
	if items := listed.body["devicePools"].([]any); len(items) != 1 || listed.body["nextToken"] != nil {
		t.Fatalf("list %s", listed.raw)
	}
	if r := df(h, "ListDevicePools", map[string]any{"arn": project, "type": "PRIVATE"}); len(r.body["devicePools"].([]any)) != 1 {
		t.Fatalf("private %s", r.raw)
	}
	if r := df(h, "ListDevicePools", map[string]any{"arn": project, "type": "CURATED"}); r.status != 200 || len(r.body["devicePools"].([]any)) != 0 {
		t.Fatalf("curated %s", r.raw)
	}
	// Tags reach a pool by ARN through the generic tag operations.
	expect(t, df(h, "TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}), 200, "")
	if r := df(h, "ListTagsForResource", map[string]any{"ResourceARN": arn}); !strings.Contains(r.raw, `"team"`) {
		t.Fatalf("tags %s", r.raw)
	}
	deleted := df(h, "DeleteDevicePool", map[string]any{"arn": arn})
	expect(t, deleted, 200, "")
	if deleted.raw != "{}" {
		t.Fatalf("delete body %q", deleted.raw)
	}
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": arn}), 400, "NotFoundException")
	expect(t, df(h, "DeleteDevicePool", map[string]any{"arn": arn}), 400, "NotFoundException")
	expect(t, df(h, "UpdateDevicePool", map[string]any{"arn": arn, "name": "x"}), 400, "NotFoundException")
}

func TestDeviceFarmDevicePoolValidationChangesNothing(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	pool := dfPoolARN(h, project, "p")
	before := dfPools(h)
	bad := []map[string]any{
		{"rules": []any{dfRule("PLATFORM", "CONTAINS", `"ANDROID"`)}},
		{"rules": []any{dfRule("INSTANCE_ARN", "EQUALS", `"x"`)}},
		{"rules": []any{dfRule("APPIUM_VERSION", "EQUALS", `"1"`)}},
		{"rules": []any{map[string]any{"attribute": "PLATFORM", "operator": "EQUALS"}}},
		{"rules": []any{map[string]any{"operator": "EQUALS", "value": "x"}}},
		{"rules": []any{map[string]any{"attribute": "PLATFORM", "value": "x"}}},
		{"rules": []any{dfRule("MODEL", "CONTAINS", "Pixel\x00")}},
		{"name": "bad\x00name"},
		{"name": "bad\tname"},
		{"description": "bell\x07"},
		{"description": "del\x7f"},
	}
	for i, extra := range bad {
		r := dfCreate(h, project, "x", extra)
		expect(t, r, 400, "ArgumentException")
		if !strings.Contains(r.raw, `"message"`) {
			t.Fatalf("case %d body %s", i, r.raw)
		}
		upd := map[string]any{"arn": pool}
		for k, v := range extra {
			upd[k] = v
		}
		expect(t, df(h, "UpdateDevicePool", upd), 400, "ArgumentException")
	}
	// Every documented operator of OS_VERSION and MODEL is accepted.
	for _, op := range dfRuleOperators["OS_VERSION"] {
		expect(t, dfCreate(h, project, "os-"+op, map[string]any{"rules": []any{dfRule("OS_VERSION", op, `"12"`)}}), 200, "")
	}
	for _, op := range []string{"CONTAINS", "EQUALS", "IN", "NOT_IN"} {
		expect(t, dfCreate(h, project, "model-"+op, map[string]any{"rules": []any{dfRule("MODEL", op, `"Pixel"`)}}), 200, "")
	}
	created := dfPools(h) - before
	if created != 11 {
		t.Fatalf("created %d pools", created)
	}
	expect(t, df(h, "UpdateDevicePool", map[string]any{"arn": pool, "maxDevices": 2, "clearMaxDevices": true}), 400, "ArgumentException")
	expect(t, df(h, "UpdateDevicePool", map[string]any{"arn": pool, "maxDevices": 2, "clearMaxDevices": false}), 400, "ArgumentException")
	// The model allows an empty name and an empty rule list; REMOTE_DEBUG_ENABLED
	// is stored although AWS ignores it.
	expect(t, dfCreate(h, project, "", map[string]any{"rules": []any{}}), 200, "")
	expect(t, dfCreate(h, project, "debug", map[string]any{"rules": []any{dfRule("REMOTE_DEBUG_ENABLED", "EQUALS", "false")}}), 200, "")
	// A tab and a line break are allowed in a description.
	expect(t, dfCreate(h, project, "tabs", map[string]any{"description": "a\tb\r\nc"}), 200, "")
	// An enum outside the model and a missing required member are refused.
	expect(t, dfCreate(h, project, "x", map[string]any{"rules": []any{dfRule("COLOR", "EQUALS", "x")}}), 400, "")
	expect(t, df(h, "CreateDevicePool", map[string]any{"projectArn": project, "name": "x"}), 400, "")
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": project, "nextToken": "not-a-token"}), 400, "ArgumentException")
	if got := df(h, "GetDevicePool", map[string]any{"arn": pool}).body["devicePool"].(map[string]any); got["name"] != "p" || len(got["rules"].([]any)) != 1 {
		t.Fatalf("pool changed: %v", got)
	}
}

func TestDeviceFarmDevicePoolsNeedALiveProjectOfThisRegion(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	missing := "arn:aws:devicefarm:us-west-2:000000000000:project:00000000-0000-4000-8000-000000000000"
	expect(t, dfCreate(h, missing, "p", nil), 400, "NotFoundException")
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": missing}), 400, "NotFoundException")
	// A project ARN of another Region or account is not found, and a pool ARN
	// used as a project ARN is not a project.
	other := strings.Replace(project, "us-west-2", "us-east-1", 1)
	expect(t, dfCreate(h, other, "p", nil), 400, "NotFoundException")
	pool := dfPoolARN(h, project, "p")
	expect(t, dfCreate(h, pool, "p", nil), 400, "NotFoundException")
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": pool}), 400, "NotFoundException")
	// A project ARN is not a pool.
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": project}), 400, "NotFoundException")
	expect(t, df(h, "DeleteDevicePool", map[string]any{"arn": project}), 400, "NotFoundException")
	// A pool row of another Region (a damaged or foreign row) is not served.
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET region='us-east-1' WHERE arn=?", pool); err != nil {
		t.Fatal(err)
	}
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": pool}), 400, "NotFoundException")
	expect(t, df(h, "UpdateDevicePool", map[string]any{"arn": pool, "name": "n"}), 400, "NotFoundException")
	expect(t, df(h, "DeleteDevicePool", map[string]any{"arn": pool}), 400, "NotFoundException")
	if n := dfPools(h); n != 1 {
		t.Fatalf("pools %d", n)
	}
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET region='us-west-2' WHERE arn=?", pool); err != nil {
		t.Fatal(err)
	}
	if r := df(h, "ListDevicePools", map[string]any{"arn": project}); len(r.body["devicePools"].([]any)) != 1 {
		t.Fatalf("list %s", r.raw)
	}
	// The project's own region guard: a project row moved to another Region
	// is not found here.
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET region='ap-northeast-1' WHERE arn=?", project); err != nil {
		t.Fatal(err)
	}
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": project}), 400, "NotFoundException")
	expect(t, dfCreate(h, project, "q", nil), 400, "NotFoundException")
}

func TestDeviceFarmServesUsWest2Only(t *testing.T) {
	h := dfHarness(t)
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		for _, op := range []string{"CreateProject", "ListProjects", "ListDevicePools"} {
			r := dfIn(h, region, op, map[string]any{"name": "p", "arn": "arn:aws:devicefarm:us-west-2:000000000000:project:x-0000000000"})
			expect(t, r, 400, "ArgumentException")
			if !strings.Contains(r.raw, "us-west-2") {
				t.Fatalf("%s %s: %s", region, op, r.raw)
			}
		}
	}
	if len(h.policy.calls) != 0 {
		t.Fatalf("refused Region was authorized: %v", h.policy.calls)
	}
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows %d %v", n, err)
	}
}

func TestDeviceFarmDevicePoolAuthorization(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	pool := dfPoolARN(h, project, "p")
	h.policy.calls = nil
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": pool}), 200, "")
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": project}), 200, "")
	want := []string{"simulator-admin devicefarm:GetDevicePool " + pool, "simulator-admin devicefarm:ListDevicePools " + project}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("calls %v", h.policy.calls)
	}
	cases := []struct {
		action, resource string
		call             func() reply
	}{
		{"devicefarm:CreateDevicePool", project, func() reply { return dfCreate(h, project, "new", nil) }},
		{"devicefarm:GetDevicePool", pool, func() reply { return df(h, "GetDevicePool", map[string]any{"arn": pool}) }},
		{"devicefarm:ListDevicePools", project, func() reply { return df(h, "ListDevicePools", map[string]any{"arn": project}) }},
		{"devicefarm:UpdateDevicePool", pool, func() reply { return df(h, "UpdateDevicePool", map[string]any{"arn": pool, "name": "changed"}) }},
		{"devicefarm:DeleteDevicePool", pool, func() reply { return df(h, "DeleteDevicePool", map[string]any{"arn": pool}) }},
	}
	for _, c := range cases {
		// Explicit deny on the documented resource.
		h.policy.deny[c.action+" "+c.resource] = true
		expect(t, c.call(), 403, "AccessDeniedException")
		delete(h.policy.deny, c.action+" "+c.resource)
		// Implicit deny.
		h.engine.cfg.Authorize = func(ctx context.Context, principal, a, resource string) (string, error) {
			if a == c.action {
				return "implicit-deny", nil
			}
			return h.policy.authorize(ctx, principal, a, resource)
		}
		expect(t, c.call(), 403, "AccessDeniedException")
		h.engine.cfg.Authorize = h.policy.authorize
	}
	// Nothing changed under any refusal.
	got := df(h, "GetDevicePool", map[string]any{"arn": pool})
	if got.body["devicePool"].(map[string]any)["name"] != "p" || dfPools(h) != 1 {
		t.Fatalf("after denials %s", got.raw)
	}
	// A denied caller learns nothing about a missing pool or project.
	missingPool := pool[:len(pool)-4] + "beef"
	h.policy.deny["devicefarm:GetDevicePool"] = true
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": missingPool}), 403, "AccessDeniedException")
	h.policy.deny["devicefarm:ListDevicePools"] = true
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": project + "0"}), 403, "AccessDeniedException")
	// Allowed again, each operation succeeds.
	h.policy.deny = map[string]bool{}
	for _, c := range cases {
		expect(t, c.call(), 200, "")
	}
}

func TestDeviceFarmDevicePoolPagesFollowTheToken(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	other := dfProjectARN(h, "other")
	dfPoolARN(h, other, "elsewhere")
	for i := 0; i < dfPoolPage+5; i++ {
		dfPoolARN(h, project, fmt.Sprintf("p%03d", i))
	}
	first := df(h, "ListDevicePools", map[string]any{"arn": project})
	expect(t, first, 200, "")
	token := str(first.body["nextToken"])
	if len(first.body["devicePools"].([]any)) != dfPoolPage || token == "" {
		t.Fatalf("first page %d %q", len(first.body["devicePools"].([]any)), token)
	}
	second := df(h, "ListDevicePools", map[string]any{"arn": project, "nextToken": token})
	items := second.body["devicePools"].([]any)
	if len(items) != 5 || second.body["nextToken"] != nil || items[0].(map[string]any)["name"] != fmt.Sprintf("p%03d", dfPoolPage) {
		t.Fatalf("second page %s", second.raw)
	}
	// A token is bound to its project and type filter.
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": other, "nextToken": token}), 400, "ArgumentException")
	expect(t, df(h, "ListDevicePools", map[string]any{"arn": project, "type": "PRIVATE", "nextToken": token}), 400, "ArgumentException")
	if r := df(h, "ListDevicePools", map[string]any{"arn": other}); len(r.body["devicePools"].([]any)) != 1 {
		t.Fatalf("other %s", r.raw)
	}
}

func TestDeviceFarmDevicePoolLimitIsPerProject(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	other := dfProjectARN(h, "other")
	for i := 0; i < dfPoolsPerProject; i++ {
		dfPoolARN(h, project, fmt.Sprintf("p%d", i))
	}
	expect(t, dfCreate(h, project, "over", nil), 400, "LimitExceededException")
	if n := dfPools(h); n != dfPoolsPerProject {
		t.Fatalf("pools %d", n)
	}
	expect(t, dfCreate(h, other, "fine", nil), 200, "")
}

func TestDeviceFarmDeleteProjectRemovesItsPoolsAndTheirTags(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	keep := dfProjectARN(h, "keep")
	pool := dfPoolARN(h, project, "p")
	kept := dfPoolARN(h, keep, "k")
	expect(t, df(h, "TagResource", map[string]any{"ResourceARN": pool, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 200, "")
	h.policy.deny["devicefarm:DeleteProject"] = true
	expect(t, df(h, "DeleteProject", map[string]any{"arn": project}), 403, "AccessDeniedException")
	if dfPools(h) != 2 {
		t.Fatal("denied delete removed a pool")
	}
	delete(h.policy.deny, "devicefarm:DeleteProject")
	expect(t, df(h, "DeleteProject", map[string]any{"arn": project}), 200, "")
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": pool}), 400, "NotFoundException")
	expect(t, df(h, "ListTagsForResource", map[string]any{"ResourceARN": pool}), 400, "")
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": kept}), 200, "")
	if dfPools(h) != 1 {
		t.Fatalf("pools %d", dfPools(h))
	}
}

func TestDeviceFarmProjectLookupIsByARNOnly(t *testing.T) {
	h := dfHarness(t)
	a := dfProjectARN(h, "a")
	expect(t, df(h, "DeleteProject", map[string]any{"arn": a}), 200, "")
	// A project whose name is the ARN of a deleted project is not found by it.
	r := df(h, "CreateProject", map[string]any{"name": a})
	expect(t, r, 200, "")
	expect(t, df(h, "GetProject", map[string]any{"arn": a}), 400, "NotFoundException")
	expect(t, df(h, "DeleteProject", map[string]any{"arn": a}), 400, "NotFoundException")
	expect(t, df(h, "UpdateProject", map[string]any{"arn": a, "name": "x"}), 400, "NotFoundException")
	if got := df(h, "ListProjects", map[string]any{}); len(got.body["projects"].([]any)) != 1 {
		t.Fatalf("projects %s", got.raw)
	}
}

func TestDeviceFarmDevicePoolsSurviveRestart(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	pool := dfPoolARN(h, project, "p")
	expect(t, df(h, "UpdateDevicePool", map[string]any{"arn": pool, "maxDevices": 4}), 200, "")
	dfServeWest(h)
	got := df(h, "GetDevicePool", map[string]any{"arn": pool})
	expect(t, got, 200, "")
	if !strings.Contains(got.raw, `"maxDevices":4`) {
		t.Fatalf("after restart %s", got.raw)
	}
	if r := df(h, "ListDevicePools", map[string]any{"arn": project}); len(r.body["devicePools"].([]any)) != 1 {
		t.Fatalf("list %s", r.raw)
	}
}

// Projects stored by the previous generic implementation, including one in a
// Region Device Farm does not serve, keep loading: the start-up succeeds, the
// us-west-2 project takes pools, and the other is kept but not served.
func TestDeviceFarmPreviousProjectRowsStillLoad(t *testing.T) {
	h := dfHarness(t)
	west := "arn:aws:devicefarm:us-west-2:000000000000:project:11111111-1111-4111-8111-111111111111"
	east := "arn:aws:devicefarm:us-east-1:000000000000:project:22222222-2222-4222-8222-222222222222"
	for _, p := range []struct{ region, id, arn string }{{"us-west-2", "11111111-1111-4111-8111-111111111111", west}, {"us-east-1", "22222222-2222-4222-8222-222222222222", east}} {
		doc := fmt.Sprintf(`{"arn":%q,"created":"2026-11-01T09:30:00.25Z","defaultJobTimeoutMinutes":150,"name":"old"}`, p.arn)
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			VALUES('devicefarm','%s','project','','%s','old','%s','%s','{}',%d,1)`, p.region, p.id, p.arn, doc, 900+len(p.region)))
	}
	dfServeWest(h)
	got := df(h, "GetProject", map[string]any{"arn": west})
	expect(t, got, 200, "")
	if !strings.Contains(got.raw, `"created":1793525400.25`) {
		t.Fatalf("project %s", got.raw)
	}
	pool := dfPoolARN(h, west, "p")
	expect(t, df(h, "GetProject", map[string]any{"arn": east}), 400, "NotFoundException")
	expect(t, dfIn(h, "us-east-1", "GetProject", map[string]any{"arn": east}), 400, "ArgumentException")
	expect(t, df(h, "DeleteProject", map[string]any{"arn": west}), 200, "")
	expect(t, df(h, "GetDevicePool", map[string]any{"arn": pool}), 400, "NotFoundException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE arn=?", east).Scan(&n); err != nil || n != 1 {
		t.Fatalf("east row %d %v", n, err)
	}
}

func TestDeviceFarmConcurrentPoolUpdatesNeverFail(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	pool := dfPoolARN(h, project, "p")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			statuses <- df(h, "UpdateDevicePool", map[string]any{"arn": pool, "maxDevices": i + 1}).status
		}(i)
		go func(i int) {
			defer wg.Done()
			statuses <- dfCreate(h, project, fmt.Sprintf("c%d", i), nil).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 200 {
			t.Fatalf("status %d", s)
		}
	}
	if dfPools(h) != 21 {
		t.Fatalf("pools %d", dfPools(h))
	}
}

func TestDeviceFarmRunsAndUploadsStayUnimplemented(t *testing.T) {
	h := dfHarness(t)
	for _, op := range []string{"ScheduleRun", "GetRun", "ListRuns", "StopRun", "DeleteRun", "CreateUpload", "GetUpload", "ListUploads",
		"UpdateUpload", "DeleteUpload", "ListDevices", "GetDevice", "GetDevicePoolCompatibility"} {
		expect(t, df(h, op, map[string]any{}), 501, "UnknownOperationException")
	}
}

// A storage failure at any point of a device pool operation fails the request
// and leaves every table as it was; a retry without the failure succeeds.
func TestDeviceFarmDevicePoolStorageFaultsAreAtomic(t *testing.T) {
	cases := []struct {
		name, op string
		in       func(project, pool string) map[string]any
	}{
		{"create", "CreateDevicePool", func(project, _ string) map[string]any {
			return map[string]any{"projectArn": project, "name": "n", "rules": []any{dfRule("PLATFORM", "EQUALS", `"IOS"`)}}
		}},
		{"update", "UpdateDevicePool", func(_, pool string) map[string]any { return map[string]any{"arn": pool, "name": "renamed"} }},
		{"delete", "DeleteDevicePool", func(_, pool string) map[string]any { return map[string]any{"arn": pool} }},
		{"list", "ListDevicePools", func(project, _ string) map[string]any { return map[string]any{"arn": project} }},
		{"get", "GetDevicePool", func(_, pool string) map[string]any { return map[string]any{"arn": pool} }},
	}
	for _, c := range cases {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{dfRegion}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{deviceFarm})
			if err != nil {
				t.Fatal(err)
			}
			b := e.bindings[0]
			call := func(name string, input map[string]any) (map[string]any, error) {
				return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: dfRegion, input: input}).execute()
			}
			p, err := call("CreateProject", map[string]any{"name": "p"})
			if err != nil {
				t.Fatal(err)
			}
			project := p["project"].(map[string]any)["arn"].(string)
			d, err := call("CreateDevicePool", map[string]any{"projectArn": project, "name": "d", "rules": []any{dfRule("PLATFORM", "EQUALS", `"ANDROID"`)}})
			if err != nil {
				t.Fatal(err)
			}
			pool := d["devicePool"].(map[string]any)["arn"].(string)
			return func(context.Context) error {
				_, err := call(c.op, c.in(project, pool))
				return err
			}
		}
		t.Run(c.name, func(t *testing.T) {
			t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
			t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
		})
	}
}
