package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const grafanaRole = "arn:aws:iam::000000000000:role/grafana"

// grafanaTest drives Amazon Managed Grafana in the two Regions of the harness.
type grafanaTest struct{ *harness }

func newGrafanaTest(t *testing.T) *grafanaTest {
	t.Helper()
	g := &grafanaTest{newHarness(t, grafana)}
	// A clock with milliseconds, so second-precision comparisons cannot pass by accident.
	g.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return g
}

func (g *grafanaTest) restart(cfg Config) {
	g.t.Helper()
	engine, err := New(g.db, cfg, []*Service{grafana})
	if err != nil {
		g.t.Fatal(err)
	}
	g.engine = engine
}

func (g *grafanaTest) call(region, method, path string, input any) reply {
	g.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "grafana", region)
	return g.do(req)
}

func grafanaWorkspaceBody(extra map[string]any) map[string]any {
	body := map[string]any{"accountAccessType": "CURRENT_ACCOUNT", "authenticationProviders": []any{"AWS_SSO"}, "permissionType": "CUSTOMER_MANAGED", "workspaceRoleArn": grafanaRole}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func (g *grafanaTest) workspace(region string, extra map[string]any) string {
	g.t.Helper()
	r := g.call(region, "POST", "/workspaces", grafanaWorkspaceBody(extra))
	expect(g.t, r, 202, "")
	return str(r.body["workspace"].(map[string]any)["id"])
}

func (g *grafanaTest) describe(region, id string) map[string]any {
	g.t.Helper()
	r := g.call(region, "GET", "/workspaces/"+id, nil)
	expect(g.t, r, 200, "")
	return r.body["workspace"].(map[string]any)
}

// snapshot is every stored Grafana row, permission and the sequence position.
func (g *grafanaTest) snapshot() string {
	g.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT region||' '||arn||' '||document||' '||tags||' '||generation||' '||seq FROM aws_catalog_resources WHERE service='grafana' ORDER BY arn",
		"SELECT seq||' '||workspace_arn||' '||user_type||' '||user_id||' '||role FROM aws_grafana_permissions ORDER BY seq",
		"SELECT 'next '||next FROM aws_catalog_sequence",
	} {
		rows, err := g.db.Query(query)
		if err != nil {
			g.t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				g.t.Fatal(err)
			}
			out.WriteString(line + "\n")
		}
		rows.Close()
	}
	return out.String()
}

func (g *grafanaTest) refused(what, before string, r reply, status int, code string) {
	g.t.Helper()
	if r.status != status || r.code() != code {
		g.t.Fatalf("%s: want %d %s, got %d %s: %s", what, status, code, r.status, r.code(), r.raw)
	}
	if after := g.snapshot(); after != before {
		g.t.Fatalf("%s changed state:\nbefore %s\nafter  %s", what, before, after)
	}
}

func grafanaUser(n int) map[string]any {
	return map[string]any{"id": fmt.Sprintf("%08x-1111-2222-3333-444455556666", n), "type": "SSO_USER"}
}

func grafanaGroup(n int) map[string]any {
	return map[string]any{"id": fmt.Sprintf("0123456789-%08x-aaaa-bbbb-cccc-ddddeeeeffff", n), "type": "SSO_GROUP"}
}

func grafanaInstruction(action, role string, users ...map[string]any) map[string]any {
	list := []any{}
	for _, user := range users {
		list = append(list, user)
	}
	return map[string]any{"action": action, "role": role, "users": list}
}

// grant sends one UpdatePermissions request and returns its reported errors.
func (g *grafanaTest) grant(region, id string, instructions ...map[string]any) []any {
	g.t.Helper()
	batch := []any{}
	for _, instruction := range instructions {
		batch = append(batch, instruction)
	}
	r := g.call(region, "PATCH", "/workspaces/"+id+"/permissions", map[string]any{"updateInstructionBatch": batch})
	expect(g.t, r, 200, "")
	problems, ok := r.body["errors"].([]any)
	if !ok {
		g.t.Fatalf("errors must always be a list: %s", r.raw)
	}
	return problems
}

// permissions lists every page as "ROLE TYPE id" lines in service order.
func (g *grafanaTest) permissions(region, id, query string) []string {
	g.t.Helper()
	var lines []string
	token := ""
	for {
		path := "/workspaces/" + id + "/permissions?" + query
		if token != "" {
			path += "&nextToken=" + token
		}
		r := g.call(region, "GET", path, nil)
		expect(g.t, r, 200, "")
		for _, item := range r.body["permissions"].([]any) {
			entry := item.(map[string]any)
			user := entry["user"].(map[string]any)
			lines = append(lines, str(entry["role"])+" "+str(user["type"])+" "+str(user["id"]))
		}
		if token = str(r.body["nextToken"]); token == "" {
			return lines
		}
	}
}

func TestGrafanaPermissionsWireShapeAndInstructionOutcomes(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	if r := g.call("us-east-1", "GET", "/workspaces/"+id+"/permissions", nil); r.status != 200 || r.raw != `{"permissions":[]}` {
		t.Fatalf("an empty workspace lists no permission: %d %s", r.status, r.raw)
	}
	if problems := g.grant("us-east-1", id); len(problems) != 0 {
		t.Fatalf("an empty batch reports nothing: %v", problems)
	}
	if problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", grafanaUser(1)), grafanaInstruction("ADD", "EDITOR", grafanaGroup(1), grafanaUser(2)),
		grafanaInstruction("ADD", "VIEWER", grafanaUser(3)), grafanaInstruction("ADD", "VIEWER")); len(problems) != 0 {
		t.Fatalf("adds reported %v", problems)
	}
	want := []string{"ADMIN SSO_USER " + str(grafanaUser(1)["id"]), "EDITOR SSO_GROUP " + str(grafanaGroup(1)["id"]), "EDITOR SSO_USER " + str(grafanaUser(2)["id"]), "VIEWER SSO_USER " + str(grafanaUser(3)["id"])}
	if got := g.permissions("us-east-1", id, ""); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("permissions %v", got)
	}
	raw := g.call("us-east-1", "GET", "/workspaces/"+id+"/permissions?maxResults=1", nil)
	if !strings.HasPrefix(raw.raw, `{"nextToken":"`) || !strings.HasSuffix(raw.raw, `","permissions":[{"role":"ADMIN","user":{"id":"00000001-1111-2222-3333-444455556666","type":"SSO_USER"}}]}`) {
		t.Fatalf("wire shape %s", raw.raw)
	}

	before := g.snapshot()
	// Adding the role a user already has changes nothing and reports nothing.
	if problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", grafanaUser(1), grafanaUser(1))); len(problems) != 0 || g.snapshot() != before {
		t.Fatalf("a repeated add %v", problems)
	}
	// A second role, and a revoke of a role that is not held, are reported per instruction with HTTP 200.
	problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "EDITOR", grafanaUser(4), grafanaUser(1)), grafanaInstruction("REVOKE", "ADMIN", grafanaUser(2)),
		grafanaInstruction("REVOKE", "EDITOR", grafanaUser(9)), grafanaInstruction("REVOKE", "VIEWER", grafanaUser(3), grafanaUser(9)))
	if len(problems) != 4 || g.snapshot() != before {
		t.Fatalf("failed instructions change nothing, not even for their valid users: %v\n%s", problems, g.snapshot())
	}
	for i, code := range []string{"409", "404", "404", "404"} {
		problem := problems[i].(map[string]any)
		number, isNumber := problem["code"].(json.Number)
		caused := problem["causedBy"].(map[string]any)
		if !isNumber || number.String() != code || str(problem["message"]) == "" || caused["action"] == nil || caused["role"] == nil || caused["users"] == nil {
			t.Fatalf("error %d: %v", i, problem)
		}
	}
	first := problems[0].(map[string]any)
	if caused, _ := json.Marshal(first["causedBy"]); string(caused) != `{"action":"ADD","role":"EDITOR","users":[{"id":"00000004-1111-2222-3333-444455556666","type":"SSO_USER"},{"id":"00000001-1111-2222-3333-444455556666","type":"SSO_USER"}]}` ||
		!strings.Contains(str(first["message"]), "already has the ADMIN role") {
		t.Fatalf("causedBy echoes the instruction: %s %v", caused, first["message"])
	}
	// Instructions run in order inside one request: a revoke frees the user for another role.
	if problems := g.grant("us-east-1", id, grafanaInstruction("REVOKE", "ADMIN", grafanaUser(1)), grafanaInstruction("ADD", "VIEWER", grafanaUser(1)),
		grafanaInstruction("REVOKE", "EDITOR", grafanaGroup(1))); len(problems) != 0 {
		t.Fatalf("revoke then add %v", problems)
	}
	want = []string{"EDITOR SSO_USER " + str(grafanaUser(2)["id"]), "VIEWER SSO_USER " + str(grafanaUser(3)["id"]), "VIEWER SSO_USER " + str(grafanaUser(1)["id"])}
	if got := g.permissions("us-east-1", id, ""); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("permissions after revoke %v", got)
	}
	// The same identifier may be a user and a group: they are separate entries.
	shared := str(grafanaUser(2)["id"])
	if problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", map[string]any{"id": shared, "type": "SSO_GROUP"})); len(problems) != 0 {
		t.Fatalf("a group with a user's identifier %v", problems)
	}
	if got := g.permissions("us-east-1", id, "groupId="+shared); len(got) != 1 || got[0] != "ADMIN SSO_GROUP "+shared {
		t.Fatalf("group entry %v", got)
	}
	// A user named twice in one revoke is revoked once, as a repeated add adds once.
	if problems := g.grant("us-east-1", id, grafanaInstruction("REVOKE", "VIEWER", grafanaUser(3), grafanaUser(3))); len(problems) != 0 {
		t.Fatalf("a repeated revoke %v", problems)
	}
	if got := g.permissions("us-east-1", id, "userId="+str(grafanaUser(3)["id"])); len(got) != 0 {
		t.Fatalf("user 3 after a repeated revoke %v", got)
	}
}

func TestGrafanaListPermissionsFiltersAndPagination(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	other := g.workspace("us-east-1", nil)
	g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", grafanaUser(1), grafanaGroup(1)), grafanaInstruction("ADD", "EDITOR", grafanaUser(2), grafanaGroup(2)), grafanaInstruction("ADD", "VIEWER", grafanaUser(3)))
	g.grant("us-east-1", other, grafanaInstruction("ADD", "VIEWER", grafanaUser(7)))
	user1, group1 := str(grafanaUser(1)["id"]), str(grafanaGroup(1)["id"])
	for query, want := range map[string]int{"": 5, "userType=SSO_USER": 3, "userType=SSO_GROUP": 2, "userId=" + user1: 1, "groupId=" + group1: 1,
		"userId=" + group1: 0, "groupId=" + user1: 0, "userId=" + user1 + "&userType=SSO_GROUP": 0, "userId=" + user1 + "&userType=SSO_USER": 1,
		"userId=" + str(grafanaUser(7)["id"]): 0, "userId=not-an-identifier": 0} {
		if got := g.permissions("us-east-1", id, query); len(got) != want {
			t.Fatalf("filter %q: %v", query, got)
		}
	}
	if got := g.permissions("us-east-1", other, ""); len(got) != 1 || !strings.HasSuffix(got[0], str(grafanaUser(7)["id"])) {
		t.Fatalf("another workspace keeps its own permissions: %v", got)
	}
	base := "/workspaces/" + id + "/permissions"
	expect(t, g.call("us-east-1", "GET", base+"?userId="+user1+"&groupId="+group1, nil), 400, "ValidationException")
	expect(t, g.call("us-east-1", "GET", base+"?userType=SAML", nil), 400, "ValidationException")
	expect(t, g.call("us-east-1", "GET", base+"?maxResults=0", nil), 400, "ValidationException")
	expect(t, g.call("us-east-1", "GET", base+"?maxResults=101", nil), 400, "ValidationException")
	expect(t, g.call("us-east-1", "GET", base+"?nextToken=not-a-token", nil), 400, "ValidationException")

	var seen []string
	pages, token := 0, ""
	for {
		path := base + "?maxResults=2"
		if token != "" {
			path += "&nextToken=" + token
		}
		page := g.call("us-east-1", "GET", path, nil)
		expect(t, page, 200, "")
		for _, item := range page.body["permissions"].([]any) {
			seen = append(seen, str(item.(map[string]any)["user"].(map[string]any)["id"]))
		}
		pages++
		next := str(page.body["nextToken"])
		if next == "" {
			break
		}
		// A token is bound to its workspace, filters and operation.
		expect(t, g.call("us-east-1", "GET", "/workspaces/"+other+"/permissions?nextToken="+next, nil), 400, "ValidationException")
		expect(t, g.call("us-east-1", "GET", base+"?userType=SSO_USER&nextToken="+next, nil), 400, "ValidationException")
		expect(t, g.call("us-east-1", "GET", "/versions?nextToken="+next, nil), 400, "ValidationException")
		expect(t, g.call("ap-northeast-1", "GET", base+"?nextToken="+next, nil), 400, "ValidationException")
		token = next
	}
	if pages != 3 || len(seen) != 5 || seen[0] != user1 || seen[4] != str(grafanaUser(3)["id"]) {
		t.Fatalf("pages %d seen %v", pages, seen)
	}
	// A filtered listing pages over the matching entries only.
	filtered := g.call("us-east-1", "GET", base+"?userType=SSO_GROUP&maxResults=1", nil)
	if items := filtered.body["permissions"].([]any); len(items) != 1 || str(filtered.body["nextToken"]) == "" {
		t.Fatalf("filtered page %s", filtered.raw)
	}
	last := g.call("us-east-1", "GET", base+"?userType=SSO_GROUP&maxResults=1&nextToken="+str(filtered.body["nextToken"]), nil)
	if items := last.body["permissions"].([]any); len(items) != 1 || last.body["nextToken"] != nil || str(items[0].(map[string]any)["user"].(map[string]any)["id"]) != str(grafanaGroup(2)["id"]) {
		t.Fatalf("last filtered page %s", last.raw)
	}
}

func TestGrafanaListPermissionsDefaultPageNeverDropsEntries(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	for start := 0; start < 101; start += 20 {
		var users []map[string]any
		for n := start; n < start+20 && n < 101; n++ {
			users = append(users, grafanaUser(n))
		}
		if problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "VIEWER", users...)); len(problems) != 0 {
			t.Fatal(problems)
		}
	}
	first := g.call("us-east-1", "GET", "/workspaces/"+id+"/permissions", nil)
	if len(first.body["permissions"].([]any)) != 100 || str(first.body["nextToken"]) == "" {
		t.Fatalf("the default page holds 100 entries and a token: %s", first.raw)
	}
	if all := g.permissions("us-east-1", id, ""); len(all) != 101 {
		t.Fatalf("every entry is reachable: %d", len(all))
	}
	exact := g.call("us-east-1", "GET", "/workspaces/"+id+"/permissions?maxResults=100&nextToken="+str(first.body["nextToken"]), nil)
	if len(exact.body["permissions"].([]any)) != 1 || exact.body["nextToken"] != nil {
		t.Fatalf("the last page has no token: %s", exact.raw)
	}
}

func TestGrafanaUpdatePermissionsRefusesInvalidInputWithoutSideEffects(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", grafanaUser(1)))
	before := g.snapshot()
	path := "/workspaces/" + id + "/permissions"
	send := func(instructions ...any) reply {
		return g.call("us-east-1", "PATCH", path, map[string]any{"updateInstructionBatch": instructions})
	}
	valid := grafanaInstruction("ADD", "VIEWER", grafanaUser(5))
	for name, id := range map[string]string{"a space": "has space", "a symbol": "k@x", "a short identifier": "0000000-1111-2222-3333-444455556666", "a non-hex letter": "g0000001-1111-2222-3333-444455556666",
		"a nine digit prefix": "012345678-00000001-1111-2222-3333-444455556666", "a trailing character": "00000001-1111-2222-3333-4444555566667", "an empty identifier": ""} {
		g.refused(name, before, send(valid, grafanaInstruction("ADD", "VIEWER", map[string]any{"id": id, "type": "SSO_USER"})), 400, "ValidationException")
	}
	if problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "VIEWER", map[string]any{"id": "ABCDEF0123-ABCDEF01-AAAA-BBBB-CCCC-DDDDEEEEFFFF", "type": "SSO_GROUP"})); len(problems) != 0 {
		t.Fatalf("upper-case hexadecimal identifiers match the documented pattern: %v", problems)
	}
	before = g.snapshot()
	g.refused("an unknown role", before, send(map[string]any{"action": "ADD", "role": "OWNER", "users": []any{grafanaUser(5)}}), 400, "ValidationException")
	g.refused("an unknown action", before, send(map[string]any{"action": "REPLACE", "role": "ADMIN", "users": []any{grafanaUser(5)}}), 400, "ValidationException")
	g.refused("an unknown user type", before, send(grafanaInstruction("ADD", "ADMIN", map[string]any{"id": grafanaUser(5)["id"], "type": "SAML_USER"})), 400, "ValidationException")
	g.refused("a user without a type", before, send(grafanaInstruction("ADD", "ADMIN", map[string]any{"id": grafanaUser(5)["id"]})), 400, "ValidationException")
	g.refused("an instruction without users", before, send(map[string]any{"action": "ADD", "role": "ADMIN"}), 400, "ValidationException")
	g.refused("a missing batch", before, g.call("us-east-1", "PATCH", path, map[string]any{}), 400, "ValidationException")
	g.refused("an unknown member", before, g.call("us-east-1", "PATCH", path, map[string]any{"updateInstructionBatch": []any{}, "dryRun": true}), 400, "ValidationException")
	many := []any{}
	for n := 0; n < 21; n++ {
		many = append(many, grafanaInstruction("ADD", "VIEWER", grafanaUser(100+n)))
	}
	g.refused("21 instructions", before, send(many...), 400, "ValidationException")
	if r := send(many[:20]...); r.status != 200 || len(r.body["errors"].([]any)) != 0 {
		t.Fatalf("20 instructions are the documented maximum: %s", r.raw)
	}
	before = g.snapshot()
	g.refused("a missing workspace", before, g.call("us-east-1", "PATCH", "/workspaces/g-0123456789/permissions", map[string]any{"updateInstructionBatch": []any{valid}}), 404, "ResourceNotFoundException")
	g.refused("a missing workspace list", before, g.call("us-east-1", "GET", "/workspaces/g-0123456789/permissions", nil), 404, "ResourceNotFoundException")
	g.refused("a malformed workspace identifier", before, g.call("us-east-1", "GET", "/workspaces/G-0123456789/permissions", nil), 400, "ValidationException")
}

func TestGrafanaPermissionLimitCountsStoredEntriesInsideTheTransaction(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	other := g.workspace("us-east-1", nil)
	arn := "arn:aws:grafana:us-east-1:000000000000:/workspaces/" + id
	inject(t, g.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<9998)
		INSERT INTO aws_grafana_permissions(workspace_arn,user_type,user_id,role) SELECT '`+arn+`','SSO_USER',printf('%08x-9999-2222-3333-444455556666',i),'VIEWER' FROM n`)
	before := g.snapshot()
	// Three users do not fit into the two free places: the instruction adds none of them.
	problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "EDITOR", grafanaUser(1), grafanaUser(2), grafanaUser(3)))
	if len(problems) != 1 || problems[0].(map[string]any)["code"].(json.Number).String() != "400" || g.snapshot() != before {
		t.Fatalf("an instruction over the limit: %v", problems)
	}
	// One request fills the workspace; a later instruction of the same request is refused.
	problems = g.grant("us-east-1", id, grafanaInstruction("ADD", "EDITOR", grafanaUser(1), grafanaUser(2)), grafanaInstruction("ADD", "EDITOR", grafanaUser(3)))
	if len(problems) != 1 || !strings.Contains(str(problems[0].(map[string]any)["message"]), "10000") {
		t.Fatalf("the 10001st entry: %v", problems)
	}
	if n := g.rows("SELECT count(*) FROM aws_grafana_permissions WHERE workspace_arn=?", arn); n != 10000 {
		t.Fatalf("stored entries %d", n)
	}
	// An existing role can be repeated at the limit, another workspace is unaffected and a revoke frees a place.
	if problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "EDITOR", grafanaUser(1))); len(problems) != 0 {
		t.Fatalf("a repeated add at the limit %v", problems)
	}
	if problems := g.grant("us-east-1", other, grafanaInstruction("ADD", "EDITOR", grafanaUser(3))); len(problems) != 0 {
		t.Fatalf("another workspace %v", problems)
	}
	if problems := g.grant("us-east-1", id, grafanaInstruction("REVOKE", "EDITOR", grafanaUser(2)), grafanaInstruction("ADD", "ADMIN", grafanaUser(3))); len(problems) != 0 {
		t.Fatalf("revoke then add at the limit %v", problems)
	}
	if problems := g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", grafanaUser(4))); len(problems) != 1 {
		t.Fatalf("the workspace is full again %v", problems)
	}
}

func TestGrafanaConfigurationIsStoredAsSentAndValidated(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	path := "/workspaces/" + id + "/configuration"
	if r := g.call("us-east-1", "GET", path, nil); r.status != 200 || r.raw != `{"configuration":"{}","grafanaVersion":"12.4"}` {
		t.Fatalf("default configuration %d %s", r.status, r.raw)
	}
	created := g.describe("us-east-1", id)
	g.now = g.now.Add(90 * time.Minute)
	sent := `{ "unifiedAlerting": {"enabled": true},  "plugins": {"pluginAdminEnabled": false} }`
	r := g.call("us-east-1", "PUT", path, map[string]any{"configuration": sent})
	if r.status != 202 || r.raw != "{}" {
		t.Fatalf("update answers 202 with an empty object: %d %q", r.status, r.raw)
	}
	if got := g.call("us-east-1", "GET", path, nil); str(got.body["configuration"]) != sent || got.body["grafanaVersion"] != "12.4" {
		t.Fatalf("configuration is returned as sent: %s", got.raw)
	}
	after := g.describe("us-east-1", id)
	modified, isNumber := after["modified"].(json.Number)
	if !isNumber || modified.String() != "1793971800.123" || after["created"].(json.Number) != created["created"].(json.Number) || created["created"].(json.Number).String() != "1793966400.123" {
		t.Fatalf("modified is epoch seconds at the engine clock: created %v modified %v", after["created"], after["modified"])
	}
	if _, leaked := after["configuration"]; leaked {
		t.Fatal("DescribeWorkspace has no configuration member")
	}
	// UpdateWorkspace keeps the configuration, and a second update replaces it whole.
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+id, map[string]any{"workspaceName": "renamed"}), 202, "")
	if got := g.call("us-east-1", "GET", path, nil); str(got.body["configuration"]) != sent {
		t.Fatalf("UpdateWorkspace must not drop the configuration: %s", got.raw)
	}
	expect(t, g.call("us-east-1", "PUT", path, map[string]any{"configuration": `{"plugins":{}}`}), 202, "")
	if got := g.call("us-east-1", "GET", path, nil); str(got.body["configuration"]) != `{"plugins":{}}` {
		t.Fatalf("replaced configuration %s", got.raw)
	}
	before := g.snapshot()
	for name, text := range map[string]string{"text": "enabled", "an array": `[]`, "a string": `"{}"`, "null": `null`, "a number": `12`, "text after the object": `{}]`, "two objects": `{}{}`,
		"a duplicate section": `{"plugins":{"pluginAdminEnabled":true},"plugins":{"pluginAdminEnabled":false}}`, "a duplicate option": `{"plugins":{"pluginAdminEnabled":true,"pluginAdminEnabled":false}}`,
		"an unknown section": `{"auth":{"enabled":true}}`, "an empty unknown section": `{"auth":{}}`, "an unknown option": `{"plugins":{"enabled":true}}`, "an option of the other section": `{"unifiedAlerting":{"pluginAdminEnabled":true}}`,
		"a number option": `{"unifiedAlerting":{"enabled":1}}`, "a text option": `{"plugins":{"pluginAdminEnabled":"true"}}`, "a null option": `{"plugins":{"pluginAdminEnabled":null}}`,
		"a null section": `{"plugins":null}`, "a boolean section": `{"unifiedAlerting":true}`, "an unterminated object": `{"plugins":{}`, "one character": `{`} {
		g.refused(name, before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": text}), 400, "ValidationException")
		g.refused(name+" on create", before, g.call("us-east-1", "POST", "/workspaces", grafanaWorkspaceBody(map[string]any{"configuration": text})), 400, "ValidationException")
	}
	g.refused("a missing configuration", before, g.call("us-east-1", "PUT", path, map[string]any{"grafanaVersion": "12.4"}), 400, "ValidationException")
	g.refused("an oversized configuration", before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": `{"plugins":{}` + strings.Repeat(" ", 65536) + `}`}), 400, "ValidationException")
	// The model allows 65536 characters, but the workspace record holding the
	// configuration must fit the simulator's 64 KiB metadata limit.
	g.refused("a configuration of the model's maximum length", before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": `{"plugins":{}` + strings.Repeat(" ", 65536-15) + `}`}), 400, "ValidationException")
	g.refused("a missing workspace", before, g.call("us-east-1", "PUT", "/workspaces/g-0123456789/configuration", map[string]any{"configuration": "{}"}), 404, "ResourceNotFoundException")
	g.refused("a missing workspace read", before, g.call("us-east-1", "GET", "/workspaces/g-0123456789/configuration", nil), 404, "ResourceNotFoundException")
	// CreateWorkspace stores a configuration the same way.
	withConfiguration := g.workspace("us-east-1", map[string]any{"configuration": `{"unifiedAlerting":{"enabled":false}}`, "grafanaVersion": "10.4"})
	if got := g.call("us-east-1", "GET", "/workspaces/"+withConfiguration+"/configuration", nil); got.raw != `{"configuration":"{\"unifiedAlerting\":{\"enabled\":false}}","grafanaVersion":"10.4"}` {
		t.Fatalf("created configuration %s", got.raw)
	}
}

func TestGrafanaVersionsListAndUpgradeOnly(t *testing.T) {
	g := newGrafanaTest(t)
	versions := func(query string) string {
		t.Helper()
		r := g.call("us-east-1", "GET", "/versions"+query, nil)
		expect(t, r, 200, "")
		return fmt.Sprint(r.body["grafanaVersions"]) + " " + str(r.body["nextToken"])
	}
	if got := versions(""); got != "[9.4 10.4 12.4] " {
		t.Fatalf("supported versions %s", got)
	}
	id := g.workspace("us-east-1", map[string]any{"grafanaVersion": "9.4"})
	if got := versions("?workspace-id=" + id); got != "[10.4 12.4] " {
		t.Fatalf("upgrades of 9.4 %s", got)
	}
	first := g.call("us-east-1", "GET", "/versions?maxResults=2", nil)
	if fmt.Sprint(first.body["grafanaVersions"]) != "[9.4 10.4]" || str(first.body["nextToken"]) == "" {
		t.Fatalf("first page %s", first.raw)
	}
	token := str(first.body["nextToken"])
	if got := versions("?maxResults=2&nextToken=" + token); got != "[12.4] " {
		t.Fatalf("second page %s", got)
	}
	expect(t, g.call("us-east-1", "GET", "/versions?workspace-id="+id+"&nextToken="+token, nil), 400, "ValidationException")
	expect(t, g.call("us-east-1", "GET", "/versions?nextToken=zz", nil), 400, "ValidationException")
	expect(t, g.call("us-east-1", "GET", "/versions?maxResults=101", nil), 400, "ValidationException")
	expect(t, g.call("us-east-1", "GET", "/versions?workspace-id=g-0123456789", nil), 404, "ResourceNotFoundException")
	if got := versions("?maxResults=3"); got != "[9.4 10.4 12.4] " {
		t.Fatalf("an exact page has no token: %s", got)
	}

	path := "/workspaces/" + id + "/configuration"
	before := g.snapshot()
	g.refused("a version AWS does not list", before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": "{}", "grafanaVersion": "11.0"}), 400, "ValidationException")
	g.refused("the discontinued version 8.4", before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": "{}", "grafanaVersion": "8.4"}), 400, "ValidationException")
	g.refused("a patch version", before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": "{}", "grafanaVersion": "10.4.1"}), 400, "ValidationException")
	g.refused("an empty version", before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": "{}", "grafanaVersion": ""}), 400, "ValidationException")
	// The same version keeps the version and stores the configuration.
	expect(t, g.call("us-east-1", "PUT", path, map[string]any{"configuration": `{"plugins":{"pluginAdminEnabled":true}}`, "grafanaVersion": "9.4"}), 202, "")
	if got := g.call("us-east-1", "GET", path, nil); got.raw != `{"configuration":"{\"plugins\":{\"pluginAdminEnabled\":true}}","grafanaVersion":"9.4"}` {
		t.Fatalf("same version %s", got.raw)
	}
	expect(t, g.call("us-east-1", "PUT", path, map[string]any{"configuration": "{}", "grafanaVersion": "10.4"}), 202, "")
	if got := g.describe("us-east-1", id)["grafanaVersion"]; got != "10.4" {
		t.Fatalf("upgraded workspace reports %v", got)
	}
	if got := versions("?workspace-id=" + id); got != "[12.4] " {
		t.Fatalf("upgrades of 10.4 %s", got)
	}
	before = g.snapshot()
	g.refused("a downgrade", before, g.call("us-east-1", "PUT", path, map[string]any{"configuration": `{"plugins":{}}`, "grafanaVersion": "9.4"}), 400, "ValidationException")
	// A version can be skipped, and the newest version has no upgrade.
	fresh := g.workspace("us-east-1", map[string]any{"grafanaVersion": "9.4"})
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+fresh+"/configuration", map[string]any{"configuration": "{}", "grafanaVersion": "12.4"}), 202, "")
	if got := versions("?workspace-id=" + fresh); got != "[] " {
		t.Fatalf("upgrades of 12.4 %s", got)
	}
	before = g.snapshot()
	g.refused("a downgrade from the newest version", before, g.call("us-east-1", "PUT", "/workspaces/"+fresh+"/configuration", map[string]any{"configuration": "{}", "grafanaVersion": "10.4"}), 400, "ValidationException")
	g.refused("UpdateWorkspace cannot change the version", before, g.call("us-east-1", "PUT", "/workspaces/"+fresh, map[string]any{"grafanaVersion": "12.4"}), 400, "ValidationException")
}

func TestGrafanaStateIsIsolatedByRegionSurvivesRestartAndLeavesWithItsWorkspace(t *testing.T) {
	g := newGrafanaTest(t)
	virginia := g.workspace("us-east-1", map[string]any{"grafanaVersion": "9.4"})
	second := g.workspace("us-east-1", nil)
	tokyo := g.workspace("ap-northeast-1", map[string]any{"grafanaVersion": "10.4"})
	g.grant("us-east-1", virginia, grafanaInstruction("ADD", "ADMIN", grafanaUser(1)), grafanaInstruction("ADD", "EDITOR", grafanaGroup(1)))
	g.grant("us-east-1", second, grafanaInstruction("ADD", "VIEWER", grafanaUser(2)))
	g.grant("ap-northeast-1", tokyo, grafanaInstruction("ADD", "VIEWER", grafanaUser(1)))
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+virginia+"/configuration", map[string]any{"configuration": `{"plugins":{"pluginAdminEnabled":true}}`, "grafanaVersion": "10.4"}), 202, "")
	check := func(when string) {
		t.Helper()
		before := g.snapshot()
		// A workspace of one Region does not exist in the other, for every native operation.
		for _, pair := range [][2]string{{"ap-northeast-1", virginia}, {"us-east-1", tokyo}} {
			region, id := pair[0], pair[1]
			g.refused(when+" list permissions", before, g.call(region, "GET", "/workspaces/"+id+"/permissions", nil), 404, "ResourceNotFoundException")
			g.refused(when+" update permissions", before, g.call(region, "PATCH", "/workspaces/"+id+"/permissions", map[string]any{"updateInstructionBatch": []any{grafanaInstruction("ADD", "ADMIN", grafanaUser(8))}}), 404, "ResourceNotFoundException")
			g.refused(when+" describe configuration", before, g.call(region, "GET", "/workspaces/"+id+"/configuration", nil), 404, "ResourceNotFoundException")
			g.refused(when+" update configuration", before, g.call(region, "PUT", "/workspaces/"+id+"/configuration", map[string]any{"configuration": "{}"}), 404, "ResourceNotFoundException")
			g.refused(when+" list versions", before, g.call(region, "GET", "/versions?workspace-id="+id, nil), 404, "ResourceNotFoundException")
		}
		if got := g.permissions("us-east-1", virginia, ""); len(got) != 2 || !strings.HasPrefix(got[0], "ADMIN SSO_USER") {
			t.Fatalf("%s: virginia %v", when, got)
		}
		if got := g.permissions("ap-northeast-1", tokyo, ""); len(got) != 1 || !strings.HasPrefix(got[0], "VIEWER SSO_USER") {
			t.Fatalf("%s: tokyo %v", when, got)
		}
		if got := g.call("us-east-1", "GET", "/workspaces/"+virginia+"/configuration", nil); got.raw != `{"configuration":"{\"plugins\":{\"pluginAdminEnabled\":true}}","grafanaVersion":"10.4"}` {
			t.Fatalf("%s: virginia configuration %s", when, got.raw)
		}
		if got := g.call("ap-northeast-1", "GET", "/workspaces/"+tokyo+"/configuration", nil); got.raw != `{"configuration":"{}","grafanaVersion":"10.4"}` {
			t.Fatalf("%s: tokyo configuration %s", when, got.raw)
		}
	}
	check("before restart")
	g.restart(g.engine.cfg)
	check("after restart")

	expect(t, g.call("us-east-1", "DELETE", "/workspaces/"+virginia, nil), 202, "")
	if n := g.rows("SELECT count(*) FROM aws_grafana_permissions WHERE workspace_arn LIKE ?", "%"+virginia); n != 0 {
		t.Fatalf("a deleted workspace keeps %d permissions", n)
	}
	expect(t, g.call("us-east-1", "GET", "/workspaces/"+virginia+"/permissions", nil), 404, "ResourceNotFoundException")
	expect(t, g.call("us-east-1", "GET", "/workspaces/"+virginia+"/configuration", nil), 404, "ResourceNotFoundException")
	if got := g.permissions("us-east-1", second, ""); len(got) != 1 {
		t.Fatalf("the other workspace of the Region keeps its permissions: %v", got)
	}
	if got := g.permissions("ap-northeast-1", tokyo, ""); len(got) != 1 {
		t.Fatalf("the other Region keeps its permissions: %v", got)
	}
}

func TestGrafanaAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", grafanaUser(1)))
	arn := "arn:aws:grafana:us-east-1:000000000000:/workspaces/" + id
	missing := "arn:aws:grafana:us-east-1:000000000000:/workspaces/g-0123456789"
	add := map[string]any{"updateInstructionBatch": []any{grafanaInstruction("ADD", "VIEWER", grafanaUser(2))}}
	type operation struct {
		action, method, path string
		body                 any
	}
	operations := func(id string) []operation {
		return []operation{
			{"ListPermissions", "GET", "/workspaces/" + id + "/permissions", nil},
			{"UpdatePermissions", "PATCH", "/workspaces/" + id + "/permissions", add},
			{"DescribeWorkspaceConfiguration", "GET", "/workspaces/" + id + "/configuration", nil},
			{"UpdateWorkspaceConfiguration", "PUT", "/workspaces/" + id + "/configuration", map[string]any{"configuration": `{"plugins":{}}`, "grafanaVersion": "12.4"}},
			{"ListVersions", "GET", "/versions?workspace-id=" + id, nil},
			{"DescribeWorkspace", "GET", "/versions?workspace-id=" + id, nil},
		}
	}
	// Each allowed call evaluates exactly the documented actions on the workspace ARN.
	for _, op := range operations(id)[:5] {
		g.policy.calls = nil
		expect(t, g.call("us-east-1", op.method, op.path, op.body), map[string]int{"PUT": 202}[op.method]+map[bool]int{true: 200}[op.method != "PUT"], "")
		want := []string{"simulator-admin grafana:" + op.action + " " + arn}
		if op.action == "ListVersions" {
			want = []string{"simulator-admin grafana:DescribeWorkspace " + arn, "simulator-admin grafana:ListVersions " + arn}
		}
		if fmt.Sprint(g.policy.calls) != fmt.Sprint(want) {
			t.Fatalf("%s evaluated %v, want %v", op.action, g.policy.calls, want)
		}
	}
	g.policy.calls = nil
	expect(t, g.call("us-east-1", "GET", "/versions", nil), 200, "")
	if fmt.Sprint(g.policy.calls) != "[simulator-admin grafana:ListVersions *]" {
		t.Fatalf("ListVersions without a workspace evaluated %v", g.policy.calls)
	}
	expect(t, g.call("us-east-1", "PATCH", "/workspaces/"+id+"/permissions", map[string]any{"updateInstructionBatch": []any{grafanaInstruction("REVOKE", "VIEWER", grafanaUser(2))}}), 200, "")

	before := g.snapshot()
	for _, target := range []struct{ id, arn string }{{id, arn}, {"g-0123456789", missing}} {
		for _, op := range operations(target.id) {
			// An explicit deny on the action, and one on this workspace only, are refused the same for a live and a missing workspace.
			for _, key := range []string{"grafana:" + op.action, "grafana:" + op.action + " " + target.arn} {
				g.policy.deny = map[string]bool{key: true}
				g.refused("explicit deny of "+key, before, g.call("us-east-1", op.method, op.path, op.body), 403, "AccessDeniedException")
			}
		}
	}
	g.policy.deny = map[string]bool{"grafana:ListVersions": true}
	g.refused("explicit deny of ListVersions without a workspace", before, g.call("us-east-1", "GET", "/versions", nil), 403, "AccessDeniedException")
	// A denied caller learns nothing from an invalid request either.
	g.policy.deny = map[string]bool{"grafana:UpdateWorkspaceConfiguration": true, "grafana:UpdatePermissions": true, "grafana:ListPermissions": true}
	g.refused("denied invalid configuration", before, g.call("us-east-1", "PUT", "/workspaces/"+id+"/configuration", map[string]any{"configuration": "[]"}), 403, "AccessDeniedException")
	g.refused("denied invalid identifier", before, g.call("us-east-1", "PATCH", "/workspaces/"+id+"/permissions", map[string]any{"updateInstructionBatch": []any{grafanaInstruction("ADD", "ADMIN", map[string]any{"id": "k@x", "type": "SSO_USER"})}}), 403, "AccessDeniedException")
	g.refused("denied filter pair", before, g.call("us-east-1", "GET", "/workspaces/"+id+"/permissions?userId=a&groupId=b", nil), 403, "AccessDeniedException")
	// A deny on another workspace does not apply.
	g.policy.deny = map[string]bool{"grafana:ListPermissions " + missing: true}
	expect(t, g.call("us-east-1", "GET", "/workspaces/"+id+"/permissions", nil), 200, "")

	// An implicit deny is refused the same way.
	g.policy.deny = map[string]bool{}
	cfg := g.engine.cfg
	cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	g.restart(cfg)
	for _, op := range append(operations(id)[:5], operation{"ListVersions", "GET", "/versions", nil}) {
		g.refused("implicit deny of "+op.action, before, g.call("us-east-1", op.method, op.path, op.body), 403, "AccessDeniedException")
	}
	// Only the second documented action of ListVersions is missing.
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "grafana:ListVersions" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	g.restart(cfg)
	g.refused("ListVersions needs both actions", before, g.call("us-east-1", "GET", "/versions?workspace-id="+id, nil), 403, "AccessDeniedException")
}

func TestGrafanaWorkspaceWritesEvaluatePassRoleAndTagResource(t *testing.T) {
	g := newGrafanaTest(t)
	g.policy.calls = nil
	plain := g.workspace("us-east-1", nil)
	if fmt.Sprint(g.policy.calls) != "[simulator-admin grafana:CreateWorkspace * simulator-admin iam:PassRole "+grafanaRole+"]" {
		t.Fatalf("a create without tags evaluated %v", g.policy.calls)
	}
	g.policy.calls = nil
	tagged := g.workspace("us-east-1", map[string]any{"tags": map[string]any{"team": "a"}})
	taggedARN := "arn:aws:grafana:us-east-1:000000000000:/workspaces/" + tagged
	if fmt.Sprint(g.policy.calls) != "[simulator-admin grafana:CreateWorkspace * simulator-admin grafana:TagResource "+taggedARN+" simulator-admin iam:PassRole "+grafanaRole+"]" {
		t.Fatalf("a create with tags evaluated %v", g.policy.calls)
	}
	before := g.snapshot()
	withTags := grafanaWorkspaceBody(map[string]any{"tags": map[string]any{"team": "a"}})
	for _, key := range []string{"grafana:CreateWorkspace", "grafana:CreateWorkspace *", "iam:PassRole", "iam:PassRole " + grafanaRole, "grafana:TagResource"} {
		g.policy.deny = map[string]bool{key: true}
		g.refused("create with explicit deny of "+key, before, g.call("us-east-1", "POST", "/workspaces", withTags), 403, "AccessDeniedException")
	}
	// TagResource is not needed without tags, and a deny on another role does not apply.
	g.policy.deny = map[string]bool{"grafana:TagResource": true, "iam:PassRole arn:aws:iam::000000000000:role/other": true}
	expect(t, g.call("us-east-1", "POST", "/workspaces", grafanaWorkspaceBody(nil)), 202, "")

	// UpdateWorkspace passes a role only when the request supplies one.
	g.policy.deny = map[string]bool{}
	g.policy.calls = nil
	plainARN := "arn:aws:grafana:us-east-1:000000000000:/workspaces/" + plain
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+plain, map[string]any{"workspaceName": "renamed"}), 202, "")
	if fmt.Sprint(g.policy.calls) != "[simulator-admin grafana:UpdateWorkspace "+plainARN+"]" {
		t.Fatalf("an update without a role evaluated %v", g.policy.calls)
	}
	other := "arn:aws:iam::000000000000:role/other"
	g.policy.calls = nil
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+plain, map[string]any{"workspaceRoleArn": other}), 202, "")
	if fmt.Sprint(g.policy.calls) != "[simulator-admin grafana:UpdateWorkspace "+plainARN+" simulator-admin iam:PassRole "+other+"]" {
		t.Fatalf("an update with a role evaluated %v", g.policy.calls)
	}
	before = g.snapshot()
	for _, key := range []string{"iam:PassRole", "iam:PassRole " + grafanaRole, "grafana:UpdateWorkspace"} {
		g.policy.deny = map[string]bool{key: true}
		g.refused("update with explicit deny of "+key, before, g.call("us-east-1", "PUT", "/workspaces/"+plain, map[string]any{"workspaceRoleArn": grafanaRole}), 403, "AccessDeniedException")
	}
	g.policy.deny = map[string]bool{"iam:PassRole": true}
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+plain, map[string]any{"workspaceName": "no-role-passed"}), 202, "")
	before = g.snapshot()
	g.policy.deny = map[string]bool{}
	cfg := g.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "iam:PassRole" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	g.restart(cfg)
	g.refused("create with implicit deny of iam:PassRole", before, g.call("us-east-1", "POST", "/workspaces", grafanaWorkspaceBody(nil)), 403, "AccessDeniedException")
	g.refused("update with implicit deny of iam:PassRole", before, g.call("us-east-1", "PUT", "/workspaces/"+plain, map[string]any{"workspaceRoleArn": grafanaRole}), 403, "AccessDeniedException")
}

func TestGrafanaUnboundOperationsAnswerNotImplemented(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	before := g.snapshot()
	base := "/workspaces/" + id
	for _, op := range []struct{ method, path string }{
		{"POST", base + "/licenses/ENTERPRISE"}, {"DELETE", base + "/licenses/ENTERPRISE"},
		{"POST", base + "/apikeys"}, {"DELETE", base + "/apikeys/key"},
		{"POST", base + "/serviceaccounts"}, {"GET", base + "/serviceaccounts"}, {"DELETE", base + "/serviceaccounts/1"},
		{"POST", base + "/serviceaccounts/1/tokens"}, {"GET", base + "/serviceaccounts/1/tokens"}, {"DELETE", base + "/serviceaccounts/1/tokens/2"},
		{"GET", base + "/authentication"}, {"POST", base + "/authentication"},
	} {
		var body any
		if op.method == "POST" {
			body = map[string]any{}
		}
		g.refused(op.method+" "+op.path, before, g.call("us-east-1", op.method, op.path, body), 501, "UnknownOperationException")
	}
	if got := g.describe("us-east-1", id); got["endpoint"] != nil {
		t.Fatalf("no workspace URL exists: %v", got["endpoint"])
	}
}

func TestGrafanaRowsOfTheEarlierReleaseStayUsable(t *testing.T) {
	g := newGrafanaTest(t)
	ids := []string{}
	for i := 0; i < 5; i++ {
		ids = append(ids, g.workspace("us-east-1", map[string]any{"configuration": `{"plugins":{}}`}))
	}
	// The earlier release stored no configuration, accepted any dotted version and allowed ten workspaces.
	inject(t, g.db, `UPDATE aws_catalog_resources SET document=json_remove(document,'$.configuration') WHERE service='grafana'`,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.grafanaVersion','9.4.7') WHERE id='`+ids[0]+`'`,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.grafanaVersion','8.4') WHERE id='`+ids[1]+`'`,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.grafanaVersion','10.4') WHERE id='`+ids[2]+`'`,
		`UPDATE aws_catalog_resources SET document=json_set(document,'$.grafanaVersion','99.10') WHERE id='`+ids[3]+`'`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			SELECT service,region,kind,parent,'g-00000000aa',name,replace(arn,id,'g-00000000aa'),json_set(document,'$.id','g-00000000aa','$.grafanaVersion','10.4'),tags,(SELECT next FROM aws_catalog_sequence),1 FROM aws_catalog_resources WHERE id='`+ids[4]+`'`,
		`UPDATE aws_catalog_sequence SET next=next+1`)
	g.restart(g.engine.cfg)
	ids = append(ids, "g-00000000aa")
	if list := g.call("us-east-1", "GET", "/workspaces", nil); len(list.body["workspaces"].([]any)) != 6 {
		t.Fatalf("every stored workspace is listed: %s", list.raw)
	}
	for i, want := range []string{"9.4.7", "8.4", "10.4", "99.10", "12.4", "10.4"} {
		if got := g.describe("us-east-1", ids[i])["grafanaVersion"]; got != want {
			t.Fatalf("workspace %d reports version %v, want %s", i, got, want)
		}
		if got := g.call("us-east-1", "GET", "/workspaces/"+ids[i]+"/configuration", nil); got.raw != `{"configuration":"{}","grafanaVersion":"`+want+`"}` {
			t.Fatalf("workspace %d configuration %s", i, got.raw)
		}
	}
	for i, want := range []string{"[10.4 12.4]", "[9.4 10.4 12.4]", "[12.4]", "[]"} {
		if got := g.call("us-east-1", "GET", "/versions?workspace-id="+ids[i], nil); fmt.Sprint(got.body["grafanaVersions"]) != want {
			t.Fatalf("upgrades of workspace %d: %s", i, got.raw)
		}
	}
	// An old row is not promoted: a version between two supported ones cannot go down to 9.4.
	before := g.snapshot()
	g.refused("9.4.7 to 9.4", before, g.call("us-east-1", "PUT", "/workspaces/"+ids[0]+"/configuration", map[string]any{"configuration": "{}", "grafanaVersion": "9.4"}), 400, "ValidationException")
	g.refused("99.10 to 12.4", before, g.call("us-east-1", "PUT", "/workspaces/"+ids[3]+"/configuration", map[string]any{"configuration": "{}", "grafanaVersion": "12.4"}), 400, "ValidationException")
	g.refused("a seventh workspace", before, g.call("us-east-1", "POST", "/workspaces", grafanaWorkspaceBody(nil)), 402, "ServiceQuotaExceededException")
	// The stored unsupported version may be named again, and old rows take every new operation.
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+ids[0]+"/configuration", map[string]any{"configuration": `{"plugins":{}}`, "grafanaVersion": "9.4.7"}), 202, "")
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+ids[1]+"/configuration", map[string]any{"configuration": "{}", "grafanaVersion": "9.4"}), 202, "")
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+ids[0]+"/configuration", map[string]any{"configuration": "{}", "grafanaVersion": "10.4"}), 202, "")
	if problems := g.grant("us-east-1", ids[5], grafanaInstruction("ADD", "ADMIN", grafanaUser(1))); len(problems) != 0 {
		t.Fatalf("permissions on an old row %v", problems)
	}
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+ids[5], map[string]any{"workspaceName": "old-row"}), 202, "")
	expect(t, g.call("us-east-1", "DELETE", "/workspaces/"+ids[5], nil), 202, "")
	g.refused("the sixth workspace while five remain", g.snapshot(), g.call("us-east-1", "POST", "/workspaces", grafanaWorkspaceBody(nil)), 402, "ServiceQuotaExceededException")
}

func TestGrafanaDamagedStoredVersionIsReportedAndLeftAlone(t *testing.T) {
	g := newGrafanaTest(t)
	g.faults = nil // The test damages the stored state.
	id := g.workspace("us-east-1", nil)
	for _, damage := range []string{`json_set(document,'$.grafanaVersion','latest')`, `json_remove(document,'$.grafanaVersion')`, `json_set(document,'$.grafanaVersion',12)`} {
		inject(t, g.db, `UPDATE aws_catalog_resources SET document=`+damage+` WHERE id='`+id+`'`)
		g.restart(g.engine.cfg)
		before := g.snapshot()
		g.refused("upgrade list", before, g.call("us-east-1", "GET", "/versions?workspace-id="+id, nil), 500, "InternalServerException")
		g.refused("upgrade", before, g.call("us-east-1", "PUT", "/workspaces/"+id+"/configuration", map[string]any{"configuration": "{}", "grafanaVersion": "12.4"}), 500, "InternalServerException")
	}
	// The other workspaces and the version list stay served.
	expect(t, g.call("us-east-1", "GET", "/versions", nil), 200, "")
	expect(t, g.call("us-east-1", "PUT", "/workspaces/"+id+"/configuration", map[string]any{"configuration": "{}"}), 202, "")
}

func TestGrafanaWorkspaceIsFoundByItsIdentifierOnly(t *testing.T) {
	g := newGrafanaTest(t)
	// A workspace name may look like an identifier; it never selects the workspace.
	named := g.workspace("us-east-1", map[string]any{"workspaceName": "g-0123456789"})
	if named == "g-0123456789" {
		t.Fatal("the generated identifier collides with the test name")
	}
	before := g.snapshot()
	g.refused("describe by name", before, g.call("us-east-1", "GET", "/workspaces/g-0123456789", nil), 404, "ResourceNotFoundException")
	g.refused("update by name", before, g.call("us-east-1", "PUT", "/workspaces/g-0123456789", map[string]any{"workspaceName": "x"}), 404, "ResourceNotFoundException")
	g.refused("delete by name", before, g.call("us-east-1", "DELETE", "/workspaces/g-0123456789", nil), 404, "ResourceNotFoundException")
	g.refused("permissions by name", before, g.call("us-east-1", "GET", "/workspaces/g-0123456789/permissions", nil), 404, "ResourceNotFoundException")
	g.refused("configuration by name", before, g.call("us-east-1", "GET", "/workspaces/g-0123456789/configuration", nil), 404, "ResourceNotFoundException")
	g.refused("versions by name", before, g.call("us-east-1", "GET", "/versions?workspace-id=g-0123456789", nil), 404, "ResourceNotFoundException")
	if got := g.describe("us-east-1", named)["name"]; got != "g-0123456789" {
		t.Fatalf("name %v", got)
	}
}

func TestGrafanaWorkspaceRulesFromTheModelAndQuotas(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	before := g.snapshot()
	lists := func(prefix string, n int) []any {
		out := []any{}
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("%s%08x", prefix, i))
		}
		return out
	}
	for name, extra := range map[string]map[string]any{
		"six prefix lists":         {"networkAccessControl": map[string]any{"prefixListIds": lists("pl-", 6), "vpceIds": lists("vpce-", 1)}},
		"six VPC endpoints":        {"networkAccessControl": map[string]any{"prefixListIds": lists("pl-", 1), "vpceIds": lists("vpce-", 6)}},
		"a symbol in description":  {"workspaceDescription": "cost < budget"},
		"a control in description": {"workspaceDescription": "line\nbreak"},
	} {
		g.refused(name+" on create", before, g.call("us-east-1", "POST", "/workspaces", grafanaWorkspaceBody(extra)), 400, "ValidationException")
		g.refused(name+" on update", before, g.call("us-east-1", "PUT", "/workspaces/"+id, extra), 400, "ValidationException")
	}
	for _, version := range []string{"8.4", "9.4.7", "13.0", "11.0", "latest"} {
		g.refused("create with version "+version, before, g.call("us-east-1", "POST", "/workspaces", grafanaWorkspaceBody(map[string]any{"grafanaVersion": version})), 400, "ValidationException")
	}
	full := g.call("us-east-1", "PUT", "/workspaces/"+id, map[string]any{"workspaceDescription": "Équipe 運用 dashboards, v2 (prod).",
		"networkAccessControl": map[string]any{"prefixListIds": lists("pl-", 5), "vpceIds": lists("vpce-", 5)}})
	expect(t, full, 202, "")
	if got := full.body["workspace"].(map[string]any); got["description"] != "Équipe 運用 dashboards, v2 (prod)." || len(got["networkAccessControl"].(map[string]any)["vpceIds"].([]any)) != 5 {
		t.Fatalf("documented maximums are accepted: %v", got)
	}
}

func TestGrafanaConcurrentWritesNeverFailInternally(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", nil)
	contested := grafanaUser(999)
	roles := []string{"ADMIN", "EDITOR", "VIEWER"}
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[int]int{}
	conflicts := 0
	record := func(r reply) {
		mu.Lock()
		defer mu.Unlock()
		statuses[r.status]++
		if problems, _ := r.body["errors"].([]any); len(problems) > 0 {
			conflicts += len(problems)
		}
	}
	for n := 0; n < 24; n++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			record(g.call("us-east-1", "PATCH", "/workspaces/"+id+"/permissions", map[string]any{"updateInstructionBatch": []any{
				grafanaInstruction("ADD", "VIEWER", grafanaUser(n)), grafanaInstruction("ADD", roles[n%3], contested)}}))
		}()
		go func() {
			defer wg.Done()
			record(g.call("us-east-1", "PUT", "/workspaces/"+id+"/configuration", map[string]any{"configuration": fmt.Sprintf(`{"plugins":{"pluginAdminEnabled":%t}}`, n%2 == 0)}))
		}()
		go func() {
			defer wg.Done()
			record(g.call("us-east-1", "GET", "/workspaces/"+id+"/permissions?maxResults=5", nil))
		}()
	}
	wg.Wait()
	if statuses[200] != 48 || statuses[202] != 24 || len(statuses) != 2 {
		t.Fatalf("concurrent requests answered %v", statuses)
	}
	entries := g.permissions("us-east-1", id, "")
	sort.Strings(entries)
	held := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry, str(contested["id"])) {
			held++
		}
	}
	// The contested user ends with exactly one role; 16 of the 24 adds named another role.
	if len(entries) != 25 || held != 1 || conflicts != 16 {
		t.Fatalf("entries %d, roles of the contested user %d, reported conflicts %d", len(entries), held, conflicts)
	}
}

func TestGrafanaNativeWritesAreAtomicUnderStorageFaults(t *testing.T) {
	requests := map[string]func(id string) (string, string, string){
		"permissions": func(id string) (string, string, string) {
			return "PATCH", "/workspaces/" + id + "/permissions", `{"updateInstructionBatch":[{"action":"REVOKE","role":"ADMIN","users":[{"id":"00000001-1111-2222-3333-444455556666","type":"SSO_USER"}]},
				{"action":"ADD","role":"EDITOR","users":[{"id":"00000001-1111-2222-3333-444455556666","type":"SSO_USER"},{"id":"00000002-1111-2222-3333-444455556666","type":"SSO_USER"}]}]}`
		},
		"configuration": func(id string) (string, string, string) {
			return "PUT", "/workspaces/" + id + "/configuration", `{"configuration":"{\"plugins\":{}}","grafanaVersion":"12.4"}`
		},
	}
	for name, request := range requests {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{grafana})
			if err != nil {
				t.Fatal(err)
			}
			send := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
				sign(req, "grafana", "us-east-1")
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, req)
				return recorder
			}
			created := send(context.Background(), "POST", "/workspaces", `{"accountAccessType":"CURRENT_ACCOUNT","authenticationProviders":["AWS_SSO"],"permissionType":"CUSTOMER_MANAGED","workspaceRoleArn":"`+grafanaRole+`","grafanaVersion":"9.4"}`)
			var body struct{ Workspace struct{ ID string } }
			if err := json.Unmarshal(created.Body.Bytes(), &body); err != nil || body.Workspace.ID == "" {
				t.Fatalf("create %d %s", created.Code, created.Body)
			}
			if seeded := send(context.Background(), "PATCH", "/workspaces/"+body.Workspace.ID+"/permissions", `{"updateInstructionBatch":[{"action":"ADD","role":"ADMIN","users":[{"id":"00000001-1111-2222-3333-444455556666","type":"SSO_USER"}]}]}`); seeded.Code != 200 {
				t.Fatalf("seed %d %s", seeded.Code, seeded.Body)
			}
			method, path, payload := request(body.Workspace.ID)
			return func(ctx context.Context) error {
				if r := send(ctx, method, path, payload); r.Code != 200 && r.Code != 202 || strings.Contains(r.Body.String(), `"code"`) {
					return fmt.Errorf("status %d: %s", r.Code, r.Body.String())
				}
				return nil
			}
		}
		t.Run(name+" leaves no partial write", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	}
}

func TestGrafanaVersionOrderHandlesLongAndPaddedNumbers(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"9.4", "10.4", -1}, {"10.4", "9.4", 1}, {"10.4", "10.4", 0}, {"10.4", "10.4.0", 0}, {"10.4.1", "10.4", 1}, {"10.04", "10.4", 0}, {"10.10", "10.9", 1},
		{"99999999999999999999999.1", "12.4", 1}, {"12.4", "99999999999999999999999.1", -1}, {"12.5", "12.4", 1}, {"12.3", "12.4", -1}} {
		got, ok := grafanaCompare(c.a, c.b)
		if sign := map[bool]int{true: 1}[got > 0] - map[bool]int{true: 1}[got < 0]; !ok || sign != c.want {
			t.Fatalf("compare %s %s = %d %t, want %d", c.a, c.b, got, ok, c.want)
		}
	}
	for _, bad := range []string{"", "latest", "10", "10.", ".4", "10.4.1.2", "v10.4", "10.4 "} {
		if _, ok := grafanaCompare(bad, "10.4"); ok {
			t.Fatalf("%q is not a dotted version", bad)
		}
		if _, ok := grafanaCompare("10.4", bad); ok {
			t.Fatalf("%q is not a dotted version on the right", bad)
		}
	}
}

func TestGrafanaTagPathAcceptsOnlyTheWorkspaceARN(t *testing.T) {
	g := newGrafanaTest(t)
	id := g.workspace("us-east-1", map[string]any{"workspaceName": "ops"})
	g.grant("us-east-1", id, grafanaInstruction("ADD", "ADMIN", grafanaUser(1)))
	arn := "arn:aws:grafana:us-east-1:000000000000:/workspaces/" + id
	expect(t, g.call("us-east-1", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"stage": "dev"}}), 200, "")
	// Tagging rewrites the workspace row; its permissions stay attached.
	if got := g.permissions("us-east-1", id, ""); len(got) != 1 {
		t.Fatalf("permissions after tagging %v", got)
	}
	expect(t, g.call("ap-northeast-1", "GET", "/tags/"+url.PathEscape(arn), nil), 404, "ResourceNotFoundException")
}
