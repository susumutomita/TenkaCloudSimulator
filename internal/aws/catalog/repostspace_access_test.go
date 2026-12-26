package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func rpCall(h *harness, region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "repostspace", region)
	return h.do(req)
}

func rpSpace(t *testing.T, h *harness, region, name string) (space, channel string) {
	t.Helper()
	created := rpCall(h, region, "POST", "/spaces", map[string]any{"name": name, "subdomain": name, "tier": "BASIC"})
	okay(t, created)
	space = str(created.body["spaceId"])
	ch := rpCall(h, region, "POST", "/spaces/"+space+"/channels", map[string]any{"channelName": "general"})
	okay(t, ch)
	return space, str(ch.body["channelId"])
}

func rpRolesOf(t *testing.T, h *harness, region, path, member string) map[string]any {
	t.Helper()
	got := rpCall(h, region, "GET", path, nil)
	okay(t, got)
	roles, _ := got.body[member].(map[string]any)
	return roles
}

func TestRePostAccessRecordsAdministratorsAndRolesOverHTTP(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	base := "/spaces/" + space

	if got := rpCall(h, "us-east-1", "GET", base, nil); got.body["userAdmins"] != nil || got.body["roles"] != nil || got.body["groupAdmins"] != nil {
		t.Fatalf("fresh space reports access records: %v", got.body)
	}
	okay(t, rpCall(h, "us-east-1", "POST", base+"/admins/alice", nil))
	okay(t, rpCall(h, "us-east-1", "POST", base+"/admins/alice", nil))
	okay(t, rpCall(h, "us-east-1", "POST", base+"/admins/bob", nil))
	got := rpCall(h, "us-east-1", "GET", base, nil)
	if admins := items(t, got, "userAdmins"); len(admins) != 2 || admins[0] != "alice" || admins[1] != "bob" || got.body["groupAdmins"] != nil {
		t.Fatalf("admins %v", got.body)
	}
	okay(t, rpCall(h, "us-east-1", "DELETE", base+"/admins/alice", nil))
	okay(t, rpCall(h, "us-east-1", "DELETE", base+"/admins/alice", nil))
	if admins := items(t, rpCall(h, "us-east-1", "GET", base, nil), "userAdmins"); len(admins) != 1 || admins[0] != "bob" {
		t.Fatalf("admins after removal %v", admins)
	}
	okay(t, rpCall(h, "us-east-1", "DELETE", base+"/admins/bob", nil))
	if got := rpCall(h, "us-east-1", "GET", base, nil); got.body["userAdmins"] != nil {
		t.Fatalf("empty admin list reported: %v", got.body)
	}

	added := rpCall(h, "us-east-1", "POST", base+"/roles", map[string]any{"accessorIds": []any{"u1", "u2", "u1"}, "role": "MODERATOR"})
	okay(t, added)
	if ids := items(t, added, "addedAccessorIds"); len(ids) != 2 || len(items(t, added, "errors")) != 0 || added.body["errors"] == nil {
		t.Fatalf("add %v", added.body)
	}
	okay(t, rpCall(h, "us-east-1", "POST", base+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}))
	roles := rpRolesOf(t, h, "us-east-1", base, "roles")
	if fmt.Sprint(roles["u1"]) != "[EXPERT MODERATOR]" || fmt.Sprint(roles["u2"]) != "[MODERATOR]" {
		t.Fatalf("roles %v", roles)
	}
	removed := rpCall(h, "us-east-1", "PATCH", base+"/roles", map[string]any{"accessorIds": []any{"u1", "nobody"}, "role": "MODERATOR"})
	okay(t, removed)
	if ids := items(t, removed, "removedAccessorIds"); len(ids) != 2 || removed.body["errors"] == nil {
		t.Fatalf("remove %v", removed.body)
	}
	if roles := rpRolesOf(t, h, "us-east-1", base, "roles"); fmt.Sprint(roles["u1"]) != "[EXPERT]" || fmt.Sprint(roles["u2"]) != "[MODERATOR]" || roles["nobody"] != nil {
		t.Fatalf("roles after removal %v", roles)
	}
	okay(t, rpCall(h, "us-east-1", "PATCH", base+"/roles", map[string]any{"accessorIds": []any{}, "role": "EXPERT"}))

	chPath := base + "/channels/" + channel
	okay(t, rpCall(h, "us-east-1", "POST", chPath+"/roles", map[string]any{"accessorIds": []any{"u1", "u3"}, "channelRole": "ASKER"}))
	okay(t, rpCall(h, "us-east-1", "POST", chPath+"/roles", map[string]any{"accessorIds": []any{"u1"}, "channelRole": "EXPERT"}))
	croles := rpRolesOf(t, h, "us-east-1", chPath, "channelRoles")
	if fmt.Sprint(croles["u1"]) != "[ASKER EXPERT]" || fmt.Sprint(croles["u3"]) != "[ASKER]" {
		t.Fatalf("channel roles %v", croles)
	}
	okay(t, rpCall(h, "us-east-1", "PATCH", chPath+"/roles", map[string]any{"accessorIds": []any{"u1", "u3"}, "channelRole": "ASKER"}))
	if croles := rpRolesOf(t, h, "us-east-1", chPath, "channelRoles"); len(croles) != 1 || fmt.Sprint(croles["u1"]) != "[EXPERT]" {
		t.Fatalf("channel roles after removal %v", croles)
	}
	// Space roles and channel roles are separate records.
	if roles := rpRolesOf(t, h, "us-east-1", base, "roles"); roles["u3"] != nil {
		t.Fatalf("channel role leaked into space roles %v", roles)
	}
	// Updating the space keeps its access records.
	okay(t, rpCall(h, "us-east-1", "PUT", base, map[string]any{"description": "changed"}))
	okay(t, rpCall(h, "us-east-1", "PUT", chPath, map[string]any{"channelName": "renamed"}))
	if roles := rpRolesOf(t, h, "us-east-1", base, "roles"); roles["u2"] == nil {
		t.Fatalf("UpdateSpace dropped roles %v", roles)
	}
	if croles := rpRolesOf(t, h, "us-east-1", chPath, "channelRoles"); croles["u1"] == nil {
		t.Fatalf("UpdateChannel dropped roles %v", croles)
	}
	// Listings carry no access records.
	if list := items(t, rpCall(h, "us-east-1", "GET", "/spaces", nil), "spaces"); list[0].(map[string]any)["roles"] != nil {
		t.Fatalf("summary %v", list)
	}
}

func TestRePostAccessRefusalsChangeNothing(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	other, otherChannel := rpSpace(t, h, "us-east-1", "other")
	base := "/spaces/" + space
	okay(t, rpCall(h, "us-east-1", "POST", base+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}))
	var before string
	snapshot := func() string {
		var out strings.Builder
		rows, err := h.db.Query("SELECT arn,generation,document FROM aws_catalog_resources ORDER BY seq")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var arn, doc string
			var gen int
			_ = rows.Scan(&arn, &gen, &doc)
			fmt.Fprintln(&out, arn, gen, doc)
		}
		return out.String()
	}
	before = snapshot()
	tooLong := strings.Repeat("x", rePostAccessorMax+1)
	many := make([]any, rePostAccessorsPerCall+1)
	for i := range many {
		many[i] = fmt.Sprint("a", i)
	}
	cases := []struct {
		name, method, path string
		body               any
		status             int
		code               string
	}{
		{"unknown role", "POST", base + "/roles", map[string]any{"accessorIds": []any{"u"}, "role": "OWNER"}, 400, "ValidationException"},
		{"channel role on space", "POST", base + "/roles", map[string]any{"accessorIds": []any{"u"}, "role": "ASKER"}, 400, "ValidationException"},
		{"space role on channel", "POST", base + "/channels/" + channel + "/roles", map[string]any{"accessorIds": []any{"u"}, "channelRole": "ADMINISTRATOR"}, 400, "ValidationException"},
		{"missing accessors", "POST", base + "/roles", map[string]any{"role": "EXPERT"}, 400, "ValidationException"},
		{"blank accessor", "POST", base + "/roles", map[string]any{"accessorIds": []any{""}, "role": "EXPERT"}, 400, "ValidationException"},
		{"spaced accessor", "POST", base + "/roles", map[string]any{"accessorIds": []any{"a b"}, "role": "EXPERT"}, 400, "ValidationException"},
		{"long accessor", "PATCH", base + "/roles", map[string]any{"accessorIds": []any{tooLong}, "role": "EXPERT"}, 400, "ValidationException"},
		{"too many accessors", "POST", base + "/roles", map[string]any{"accessorIds": many, "role": "EXPERT"}, 400, "ValidationException"},
		{"long admin", "POST", base + "/admins/" + tooLong, nil, 400, "ValidationException"},
		{"unknown space admin", "POST", "/spaces/missing/admins/a", nil, 404, "ResourceNotFoundException"},
		{"unknown space role", "POST", "/spaces/missing/roles", map[string]any{"accessorIds": []any{"u"}, "role": "EXPERT"}, 404, "ResourceNotFoundException"},
		{"unknown channel", "POST", base + "/channels/aaaaaaaaaaaaaaaaaaaaaaaa/roles", map[string]any{"accessorIds": []any{"u"}, "channelRole": "ASKER"}, 404, "ResourceNotFoundException"},
		{"channel of another space", "POST", base + "/channels/" + otherChannel + "/roles", map[string]any{"accessorIds": []any{"u"}, "channelRole": "ASKER"}, 404, "ResourceNotFoundException"},
		{"channel in unknown space", "PATCH", "/spaces/missing/channels/" + channel + "/roles", map[string]any{"accessorIds": []any{"u"}, "channelRole": "ASKER"}, 404, "ResourceNotFoundException"},
		{"deregister in other region", "DELETE", base + "/admins/a", nil, 404, "ResourceNotFoundException"},
	}
	for _, c := range cases {
		region := "us-east-1"
		if c.name == "deregister in other region" {
			region = "ap-northeast-1"
		}
		if got := rpCall(h, region, c.method, c.path, c.body); got.status != c.status || got.code() != c.code {
			t.Errorf("%s: %d %s %s", c.name, got.status, got.code(), got.raw)
		}
	}
	if after := snapshot(); after != before {
		t.Fatalf("refused calls changed state:\n%s\n%s", before, after)
	}
	_ = other
}

func TestRePostAccessIsAuthorizedPerSpaceBeforeDisclosure(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	other, _ := rpSpace(t, h, "us-east-1", "other")
	arn := func(id string) string { return "arn:aws:repostspace:us-east-1:000000000000:space/" + id }
	roles := map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}

	// Denied on this space only: the other space is still administrable.
	h.policy.deny["repostspace:RegisterAdmin "+arn(space)] = true
	h.policy.deny["repostspace:BatchAddRole "+arn(space)] = true
	h.policy.deny["repostspace:BatchRemoveChannelRoleFromAccessors "+arn(space)] = true
	expect(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/admins/a", nil), 403, "AccessDeniedException")
	expect(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", roles), 403, "AccessDeniedException")
	expect(t, rpCall(h, "us-east-1", "PATCH", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": []any{"u1"}, "channelRole": "ASKER"}), 403, "AccessDeniedException")
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+other+"/admins/a", nil))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+other+"/roles", roles))
	// The channel add is not covered by the remove deny.
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": []any{"u1"}, "channelRole": "ASKER"}))
	// Nothing was written by the denied calls.
	if got := rpCall(h, "us-east-1", "GET", "/spaces/"+space, nil); got.body["userAdmins"] != nil || got.body["roles"] != nil {
		t.Fatalf("denied call wrote %v", got.body)
	}
	if croles := rpRolesOf(t, h, "us-east-1", "/spaces/"+space+"/channels/"+channel, "channelRoles"); croles["u1"] == nil {
		t.Fatalf("denied removal changed channel roles %v", croles)
	}
	// The space is the only resource AWS defines, so it decides about every channel operation.
	grant := map[string]any{"accessorIds": []any{"u2"}, "channelRole": "ASKER"}
	for _, c := range []struct {
		op, method, path string
		body             any
	}{
		{"CreateChannel", "POST", "/channels", map[string]any{"channelName": "second"}},
		{"ListChannels", "GET", "/channels", nil},
		{"GetChannel", "GET", "/channels/" + channel, nil},
		{"UpdateChannel", "PUT", "/channels/" + channel, map[string]any{"channelName": "renamed"}},
		{"BatchAddChannelRoleToAccessors", "POST", "/channels/" + channel + "/roles", grant},
		{"BatchRemoveChannelRoleFromAccessors", "PATCH", "/channels/" + channel + "/roles", grant},
	} {
		denied := "repostspace:" + c.op + " " + arn(space)
		h.policy.deny[denied] = true
		expect(t, rpCall(h, "us-east-1", c.method, "/spaces/"+space+c.path, c.body), 403, "AccessDeniedException")
		delete(h.policy.deny, denied)
		okay(t, rpCall(h, "us-east-1", c.method, "/spaces/"+space+c.path, c.body))
	}
	// Denial answers before existence: a denied caller cannot tell a missing space from a present one.
	h.policy.deny["repostspace:DeregisterAdmin"] = true
	expect(t, rpCall(h, "us-east-1", "DELETE", "/spaces/"+space+"/admins/a", nil), 403, "AccessDeniedException")
	expect(t, rpCall(h, "us-east-1", "DELETE", "/spaces/missing/admins/a", nil), 403, "AccessDeniedException")
	expect(t, rpCall(h, "us-east-1", "DELETE", "/spaces/"+other+"/admins/a", nil), 403, "AccessDeniedException")
	// Reading is a separate action: a caller who may only read sees the roles but cannot change them.
	h.policy.deny["repostspace:BatchRemoveRole"] = true
	expect(t, rpCall(h, "us-east-1", "PATCH", "/spaces/"+other+"/roles", roles), 403, "AccessDeniedException")
	if r := rpRolesOf(t, h, "us-east-1", "/spaces/"+other, "roles"); r["u1"] == nil {
		t.Fatalf("read after denied removal %v", r)
	}
}

func TestRePostAccessIsRegionIsolatedAndDeletedWithTheSpace(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	tokyo, _ := rpSpace(t, h, "ap-northeast-1", "team")
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/admins/a", nil))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}))
	expect(t, rpCall(h, "ap-northeast-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}), 404, "ResourceNotFoundException")
	expect(t, rpCall(h, "ap-northeast-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": []any{"u1"}, "channelRole": "ASKER"}), 404, "ResourceNotFoundException")
	if got := rpCall(h, "ap-northeast-1", "GET", "/spaces/"+tokyo, nil); got.body["userAdmins"] != nil || got.body["roles"] != nil {
		t.Fatalf("other Region's space changed %v", got.body)
	}
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": []any{"u1"}, "channelRole": "ASKER"}))
	okay(t, rpCall(h, "us-east-1", "DELETE", "/spaces/"+space, nil))
	expect(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}), 404, "ResourceNotFoundException")
	again := rpCall(h, "us-east-1", "POST", "/spaces", map[string]any{"name": "team", "subdomain": "team", "tier": "BASIC"})
	okay(t, again)
	if got := rpCall(h, "us-east-1", "GET", "/spaces/"+str(again.body["spaceId"]), nil); got.body["userAdmins"] != nil || got.body["roles"] != nil {
		t.Fatalf("recreated space inherited access %v", got.body)
	}
}

func TestRePostSpaceNeedsTheRightToPassItsRoleAndToTagIt(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	const role = "arn:aws:iam::000000000000:role/support"
	create := map[string]any{"name": "ops", "subdomain": "ops", "tier": "BASIC", "roleArn": role, "tags": map[string]any{"team": "a"}}
	for _, denied := range []string{"iam:PassRole " + role, "repostspace:TagResource"} {
		h.policy.deny[denied] = true
		expect(t, rpCall(h, "us-east-1", "POST", "/spaces", create), 403, "AccessDeniedException")
		delete(h.policy.deny, denied)
	}
	created := rpCall(h, "us-east-1", "POST", "/spaces", create)
	okay(t, created)
	path := "/spaces/" + str(created.body["spaceId"])
	h.policy.deny["iam:PassRole"] = true
	expect(t, rpCall(h, "us-east-1", "PUT", path, map[string]any{"roleArn": role}), 403, "AccessDeniedException")
	okay(t, rpCall(h, "us-east-1", "PUT", path, map[string]any{"description": "no role"}))
}

// The model requires members beside the message on these exceptions.
func TestRePostErrorsNameTheirResource(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	rpSpace(t, h, "us-east-1", "second")
	rpSpace(t, h, "us-east-1", "third")
	gone := strings.Repeat("x", 24) // the length that the model gives a channel ID
	create := func(name string) map[string]any {
		return map[string]any{"name": name, "subdomain": name, "tier": "BASIC"}
	}
	for _, c := range []struct {
		method, path string
		body         any
		status       int
		kind, id     string
	}{
		{"GET", "/spaces/missing", nil, 404, "space", "missing"},
		{"GET", "/spaces/missing/channels/" + channel, nil, 404, "space", "missing"},
		{"GET", "/spaces/" + space + "/channels/" + gone, nil, 404, "channel", gone},
		{"POST", "/spaces/" + space + "/channels", map[string]any{"channelName": "general"}, 409, "channel", "general"},
		{"POST", "/spaces", create("fourth"), 402, "space", "fourth"},
	} {
		got := rpCall(h, "us-east-1", c.method, c.path, c.body)
		if got.status != c.status || got.body["resourceType"] != c.kind || got.body["resourceId"] != c.id {
			t.Errorf("%s %s: %d %s", c.method, c.path, got.status, got.raw)
		}
	}
	// A browser could not send the path that removes such an administrator.
	if got := rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/admins/%2E%2E", nil); got.status != 400 || got.body["reason"] == nil {
		t.Errorf("dot segment: %d %s", got.status, got.raw)
	}
}

func TestRePostAccessLimitsAreEnforced(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	for i := 0; i < rePostAdminsPerSpace; i++ {
		okay(t, rpCall(h, "us-east-1", "POST", fmt.Sprintf("/spaces/%s/admins/a%d", space, i), nil))
	}
	expect(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/admins/extra", nil), 400, "ValidationException")
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/admins/a0", nil))
	batch := func(prefix string, n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprint(prefix, i)
		}
		return out
	}
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": batch("r", rePostAccessorsPerMap), "role": "EXPERT"}))
	over := rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"one-more"}, "role": "EXPERT"})
	if over.status != 400 || over.code() != "ValidationException" || !strings.Contains(over.raw, "1000") {
		t.Fatalf("limit not enforced: %d %s", over.status, over.raw)
	}
	// Longer identifiers reach the size of the record first.
	other, _ := rpSpace(t, h, "us-east-1", "other")
	long := map[string]any{"accessorIds": batch(strings.Repeat("x", 44), 1000), "role": "SUPPORTREQUESTOR"}
	if got := rpCall(h, "us-east-1", "POST", "/spaces/"+other+"/roles", long); got.status != 400 || !strings.Contains(got.raw, "64 KiB") || got.body["reason"] != "other" {
		t.Fatalf("record size not enforced: %d %s", got.status, got.raw)
	}
	long["accessorIds"] = long["accessorIds"].([]any)[:900]
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+other+"/roles", long))
	// An accessor already in the map can still receive another role.
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"r0"}, "role": "MODERATOR"}))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": batch("c", rePostAccessorsPerMap), "channelRole": "ASKER"}))
	if got := rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": []any{"one-more"}, "channelRole": "ASKER"}); got.status < 400 {
		t.Fatalf("channel limit not enforced %d", got.status)
	}
}

func TestRePostSendInvitesAndUnmodeledOperationsStayRefused(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, _ := rpSpace(t, h, "us-east-1", "team")
	invite := map[string]any{"accessorIds": []any{"u1"}, "title": "Join", "body": "Please join"}
	expect(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/invite", invite), 501, "UnknownOperationException")
	expect(t, rpCall(h, "us-east-1", "POST", "/spaces/missing/invite", invite), 501, "UnknownOperationException")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("rows %d %v", rows, err)
	}
}

func rePostReopen(t *testing.T, h *harness) {
	t.Helper()
	var path string
	if err := h.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	cfg := h.engine.cfg
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h.db = store.Database()
	h.engine, err = New(h.db, cfg, []*Service{rePostPrivate})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRePostAccessSurvivesRestart(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/admins/a", nil))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": []any{"u1"}, "channelRole": "ASKER"}))
	rePostReopen(t, h)
	got := rpCall(h, "us-east-1", "GET", "/spaces/"+space, nil)
	if admins := items(t, got, "userAdmins"); len(admins) != 1 || fmt.Sprint(got.body["roles"]) != "map[u1:[EXPERT]]" {
		t.Fatalf("space after restart %v", got.body)
	}
	if croles := rpRolesOf(t, h, "us-east-1", "/spaces/"+space+"/channels/"+channel, "channelRoles"); fmt.Sprint(croles) != "map[u1:[ASKER]]" {
		t.Fatalf("channel after restart %v", croles)
	}
	okay(t, rpCall(h, "us-east-1", "PATCH", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}))
}

// The previous version stored a space and a channel without any access
// member. Plant rows in that exact shape, bypassing the new handlers.
func TestRePostAccessReadsRowsWrittenBeforeAccessRecordsExisted(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	const space, channel = "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f", "abcdefghijklmnopqrstuvwx"
	spaceARN := "arn:aws:repostspace:us-east-1:000000000000:space/" + space
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range []row{
		{Service: "repostspace", Region: "us-east-1", Kind: "space", ID: space, Name: "old", ARN: spaceARN, Tags: map[string]string{}, Seq: 1,
			Document: map[string]any{"spaceId": space, "arn": spaceARN, "name": "old", "status": "CREATING", "configurationStatus": "UNCONFIGURED", "tier": "BASIC", "userCount": json.Number("0"), "contentSize": json.Number("0"), "createDateTime": "2026-11-01T00:00:00Z"}},
		{Service: "repostspace", Region: "us-east-1", Kind: "channel", Parent: space, ID: channel, Name: "general", ARN: spaceARN + "/channel/" + channel, Tags: map[string]string{}, Seq: 2,
			Document: map[string]any{"spaceId": space, "channelId": channel, "channelName": "general", "channelStatus": "CREATED", "createDateTime": "2026-11-01T00:00:00Z", "userCount": json.Number("0"), "groupCount": json.Number("0")}},
	} {
		if err := insertRow(tx, r); err != nil {
			t.Fatal(i, err)
		}
	}
	if _, err := tx.Exec("UPDATE aws_catalog_sequence SET next=3 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := rpCall(h, "us-east-1", "GET", "/spaces/"+space, nil); got.status != 200 || got.body["roles"] != nil || got.body["userAdmins"] != nil {
		t.Fatalf("old space %d %v", got.status, got.body)
	}
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"}))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": []any{"u1"}, "channelRole": "ASKER"}))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/admins/a", nil))
	got := rpCall(h, "us-east-1", "GET", "/spaces/"+space, nil)
	if fmt.Sprint(got.body["roles"]) != "map[u1:[EXPERT]]" || len(items(t, got, "userAdmins")) != 1 || got.body["name"] != "old" {
		t.Fatalf("old space after grants %v", got.body)
	}
	if croles := rpRolesOf(t, h, "us-east-1", "/spaces/"+space+"/channels/"+channel, "channelRoles"); fmt.Sprint(croles) != "map[u1:[ASKER]]" {
		t.Fatalf("old channel after grant %v", croles)
	}
}

// A batch that would pass the accessor limit is refused as a whole.
func TestRePostAccessRefusedBatchWritesNothing(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, channel := rpSpace(t, h, "us-east-1", "team")
	ids := func(prefix string, n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprint(prefix, i)
		}
		return out
	}
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": ids("r", rePostAccessorsPerMap-1), "role": "EXPERT"}))
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/channels/"+channel+"/roles", map[string]any{"accessorIds": ids("c", rePostAccessorsPerMap-1), "channelRole": "ASKER"}))
	before := func() string {
		var out string
		if err := h.db.QueryRow("SELECT group_concat(arn||generation||document) FROM aws_catalog_resources").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	snapshot := before()
	for _, c := range []struct{ path, member, role string }{
		{"/spaces/" + space + "/roles", "role", "EXPERT"},
		{"/spaces/" + space + "/channels/" + channel + "/roles", "channelRole", "ASKER"},
	} {
		got := rpCall(h, "us-east-1", "POST", c.path, map[string]any{"accessorIds": []any{"new-1", "new-2"}, c.member: c.role})
		if got.status != 400 || got.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", c.path, got.status, got.raw)
		}
		if after := before(); after != snapshot {
			t.Fatalf("%s: refused batch changed the record", c.path)
		}
	}
	// A batch that stays within the limit still succeeds.
	okay(t, rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"new-1"}, "role": "EXPERT"}))
}

// A change to the record between the read and the write refuses the call.
func TestRePostAccessConcurrentChangeRefusesTheCallAndWritesNothing(t *testing.T) {
	h := businessHarness(t, rePostPrivate)
	space, _ := rpSpace(t, h, "us-east-1", "team")
	inner := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "repostspace:BatchAddRole" {
			if _, err := h.db.Exec("UPDATE aws_catalog_resources SET generation=generation+1 WHERE kind='space'"); err != nil {
				t.Fatal(err)
			}
		}
		return inner(ctx, principal, action, resource)
	}
	got := rpCall(h, "us-east-1", "POST", "/spaces/"+space+"/roles", map[string]any{"accessorIds": []any{"u1"}, "role": "EXPERT"})
	if got.status != 400 || got.code() != "ValidationException" || !strings.Contains(got.raw, "changed concurrently") {
		t.Fatalf("concurrent change: %d %s", got.status, got.raw)
	}
	h.engine.cfg.Authorize = inner
	if got := rpCall(h, "us-east-1", "GET", "/spaces/"+space, nil); got.body["roles"] != nil {
		t.Fatalf("refused call wrote %v", got.body)
	}
}

func TestRePostAccessWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for _, op := range []string{"RegisterAdmin", "BatchAddRole", "BatchAddChannelRoleToAccessors"} {
		t.Run(op, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC) }, Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{rePostPrivate})
				if err != nil {
					t.Fatal(err)
				}
				b := e.bindings[0]
				run := func(ctx context.Context, name string, input map[string]any) error {
					r := &request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}
					_, err := r.execute()
					return err
				}
				var space, channel string
				created := &request{e: e, b: b, op: b.ops["CreateSpace"], official: b.model.Operations["CreateSpace"], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: map[string]any{"name": "s", "subdomain": "s", "tier": "BASIC"}}
				out, err := created.execute()
				if err != nil {
					t.Fatal(err)
				}
				space = out["spaceId"].(string)
				ch := &request{e: e, b: b, op: b.ops["CreateChannel"], official: b.model.Operations["CreateChannel"], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: map[string]any{"spaceId": space, "channelName": "c"}}
				out, err = ch.execute()
				if err != nil {
					t.Fatal(err)
				}
				channel = out["channelId"].(string)
				inputs := map[string]map[string]any{
					"RegisterAdmin":                  {"spaceId": space, "adminId": "a"},
					"BatchAddRole":                   {"spaceId": space, "accessorIds": []any{"u"}, "role": "EXPERT"},
					"BatchAddChannelRoleToAccessors": {"spaceId": space, "channelId": channel, "accessorIds": []any{"u"}, "channelRole": "ASKER"},
				}
				return func(ctx context.Context) error { return run(ctx, op, inputs[op]) }
			})
		})
	}
}
