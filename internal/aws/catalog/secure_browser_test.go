package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// sbHarness serves WorkSpaces Secure Browser with a network validator that
// knows only vpc-good with subnet-0a1b2c3d, subnet-1a2b3c4d and sg-good.
type sbHarness struct {
	*harness
	checked []SecureBrowserNetwork
}

func newSBHarness(t *testing.T) *sbHarness {
	h := &sbHarness{harness: newHarness(t, secureBrowser)}
	h.engine.cfg.SecureBrowserNetwork = func(_ context.Context, _ *sql.Tx, refs SecureBrowserNetwork) error {
		h.checked = append(h.checked, refs)
		known := map[string]bool{"vpc-good": true, "subnet-0a1b2c3d": true, "subnet-1a2b3c4d": true, "sg-good": true}
		for _, id := range append(append([]string{refs.VPCID}, refs.SubnetIDs...), refs.SecurityGroupIDs...) {
			if !known[id] {
				return Failure("ValidationException", id+" does not exist")
			}
		}
		return nil
	}
	return h
}

func (h *sbHarness) in(region, method, path string, input any) reply {
	h.t.Helper()
	b := h.binding(sbModel)
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *sbHarness) create(path, member string, input map[string]any) string {
	h.t.Helper()
	r := h.rest(sbModel, "POST", path, input)
	expect(h.t, r, 200, "")
	return str(r.body[member])
}

func (h *sbHarness) portal() string {
	return h.create("/portals", "portalArn", map[string]any{"displayName": "Kiosk"})
}

func (h *sbHarness) userSettings() string {
	return h.create("/userSettings", "userSettingsArn", map[string]any{"copyAllowed": "Enabled", "pasteAllowed": "Enabled",
		"downloadAllowed": "Disabled", "uploadAllowed": "Disabled", "printAllowed": "Disabled"})
}

func (h *sbHarness) networkSettings() string {
	return h.create("/networkSettings", "networkSettingsArn", map[string]any{"vpcId": "vpc-good",
		"subnetIds": []any{"subnet-0a1b2c3d", "subnet-1a2b3c4d"}, "securityGroupIds": []any{"sg-good"}})
}

func (h *sbHarness) associate(portal, kind, settings string) reply {
	h.t.Helper()
	return h.rest(sbModel, "PUT", "/portals/"+portal+"/"+kind+"?"+kind+"Arn="+url.QueryEscape(settings), nil)
}

func (h *sbHarness) disassociate(portal, kind string) reply {
	h.t.Helper()
	return h.rest(sbModel, "DELETE", "/portals/"+portal+"/"+kind, nil)
}

func (h *sbHarness) portals(kind, settings string) []string {
	h.t.Helper()
	r := h.rest(sbModel, "GET", "/"+kind+"/"+settings, nil)
	expect(h.t, r, 200, "")
	var out []string
	items, _ := r.body[kind].(map[string]any)["associatedPortalArns"].([]any)
	for _, item := range items {
		out = append(out, str(item))
	}
	return out
}

func (h *sbHarness) portalMember(portal, member string) any {
	h.t.Helper()
	r := h.rest(sbModel, "GET", "/portals/"+portal, nil)
	expect(h.t, r, 200, "")
	return r.body["portal"].(map[string]any)[member]
}

// One user settings or network settings resource serves several portals;
// each side records the other, and both are released one portal at a time.
func TestSecureBrowserSharesSettingsAcrossPortals(t *testing.T) {
	for _, kind := range []string{"userSettings", "networkSettings"} {
		t.Run(kind, func(t *testing.T) {
			h := newSBHarness(t)
			member := kind + "Arn"
			first, second := h.portal(), h.portal()
			settings, other := h.userSettings(), h.userSettings()
			if kind == "networkSettings" {
				settings, other = h.networkSettings(), h.networkSettings()
			}
			if got := h.portals(kind, settings); len(got) != 0 {
				t.Fatalf("fresh settings name portals %v", got)
			}
			r := h.associate(first, kind, settings)
			expect(t, r, 200, "")
			if r.body["portalArn"] != first || r.body[member] != settings {
				t.Fatalf("associate answered %v", r.body)
			}
			expect(t, h.associate(second, kind, settings), 200, "")
			// Associating the same settings again changes nothing.
			expect(t, h.associate(first, kind, settings), 200, "")
			if got := h.portals(kind, settings); !slices.Equal(got, []string{first, second}) {
				t.Fatalf("settings name %v", got)
			}
			if h.portalMember(first, member) != settings || h.portalMember(second, member) != settings {
				t.Fatal("portals do not name their settings")
			}
			list := h.rest(sbModel, "GET", "/portals", nil)
			expect(t, list, 200, "")
			for _, summary := range list.body["portals"].([]any) {
				if summary.(map[string]any)[member] != settings {
					t.Fatalf("portal summary %v", summary)
				}
			}
			// A portal holds one settings resource of a kind; replacing is refused.
			conflict := h.associate(first, kind, other)
			expect(t, conflict, 409, "ConflictException")
			if conflict.body["resourceId"] != first || conflict.body["resourceType"] != "portal" {
				t.Fatalf("conflict members %v", conflict.body)
			}
			if got := h.portals(kind, other); len(got) != 0 || h.portalMember(first, member) != settings {
				t.Fatal("a refused association changed state")
			}
			// Settings in use cannot be deleted.
			inUse := h.rest(sbModel, "DELETE", "/"+kind+"/"+settings, nil)
			expect(t, inUse, 409, "ConflictException")
			if inUse.body["resourceId"] != settings || inUse.body["resourceType"] != kind {
				t.Fatalf("in-use members %v", inUse.body)
			}
			expect(t, h.disassociate(first, kind), 200, "")
			if got := h.portals(kind, settings); !slices.Equal(got, []string{second}) {
				t.Fatalf("after disassociation settings name %v", got)
			}
			if h.portalMember(first, member) != nil {
				t.Fatal("disassociated portal still names settings")
			}
			missing := h.disassociate(first, kind)
			expect(t, missing, 404, "ResourceNotFoundException")
			if missing.body["resourceId"] != first || missing.body["resourceType"] != kind {
				t.Fatalf("not-found members %v", missing.body)
			}
			// Deleting a portal releases its settings.
			expect(t, h.rest(sbModel, "DELETE", "/portals/"+second, nil), 200, "")
			if got := h.portals(kind, settings); len(got) != 0 {
				t.Fatalf("deleted portal still listed: %v", got)
			}
			expect(t, h.rest(sbModel, "DELETE", "/"+kind+"/"+settings, nil), 200, "")
			// The freed portal accepts other settings.
			expect(t, h.associate(first, kind, other), 200, "")
			expect(t, h.rest(sbModel, "DELETE", "/portals/"+first, nil), 200, "")
			expect(t, h.rest(sbModel, "DELETE", "/"+kind+"/"+other, nil), 200, "")
		})
	}
}

func TestSecureBrowserAssociationRefusesWrongOrMissingResources(t *testing.T) {
	h := newSBHarness(t)
	portal, user, network := h.portal(), h.userSettings(), h.networkSettings()
	const id = "0f1e2d3c-aaaa-bbbb-cccc-111122223333"
	ghostPortal := "arn:aws:workspaces-web:us-east-1:000000000000:portal/" + id
	ghostUser := "arn:aws:workspaces-web:us-east-1:000000000000:userSettings/" + id
	expect(t, h.associate(portal, "userSettings", network), 400, "ValidationException")
	expect(t, h.associate(portal, "networkSettings", user), 400, "ValidationException")
	expect(t, h.associate(user, "userSettings", user), 400, "ValidationException")
	expect(t, h.disassociate(user, "userSettings"), 400, "ValidationException")
	r := h.associate(ghostPortal, "userSettings", user)
	expect(t, r, 404, "ResourceNotFoundException")
	if r.body["resourceId"] != ghostPortal || r.body["resourceType"] != "portal" {
		t.Fatalf("members %v", r.body)
	}
	r = h.associate(portal, "userSettings", ghostUser)
	expect(t, r, 404, "ResourceNotFoundException")
	if r.body["resourceType"] != "userSettings" {
		t.Fatalf("members %v", r.body)
	}
	expect(t, h.disassociate(ghostPortal, "userSettings"), 404, "ResourceNotFoundException")
	// Resources of another Region are not found from this one, and stay unchanged.
	expect(t, h.in("ap-northeast-1", "PUT", "/portals/"+portal+"/userSettings?userSettingsArn="+url.QueryEscape(user), nil), 404, "ResourceNotFoundException")
	tokyo := h.in("ap-northeast-1", "POST", "/portals", map[string]any{})
	expect(t, tokyo, 200, "")
	tokyoPortal := str(tokyo.body["portalArn"])
	expect(t, h.associate(tokyoPortal, "userSettings", user), 404, "ResourceNotFoundException")
	expect(t, h.disassociate(tokyoPortal, "userSettings"), 404, "ResourceNotFoundException")
	if got := h.portals("userSettings", user); len(got) != 0 {
		t.Fatalf("refused associations changed state: %v", got)
	}
}

// Associate authorizes the portal and the settings, both before reading
// either; Disassociate authorizes the portal alone.
func TestSecureBrowserAssociationAuthorization(t *testing.T) {
	h := newSBHarness(t)
	portal, user := h.portal(), h.userSettings()
	h.policy.calls = nil
	expect(t, h.associate(portal, "userSettings", user), 200, "")
	want := []string{"simulator-admin workspaces-web:AssociateUserSettings " + portal, "simulator-admin workspaces-web:AssociateUserSettings " + user}
	if !slices.Equal(h.policy.calls, want) {
		t.Fatalf("associate authorized %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, h.disassociate(portal, "userSettings"), 200, "")
	if !slices.Equal(h.policy.calls, []string{"simulator-admin workspaces-web:DisassociateUserSettings " + portal}) {
		t.Fatalf("disassociate authorized %v", h.policy.calls)
	}
	for _, denied := range []string{portal, user} {
		h.policy.deny = map[string]bool{"workspaces-web:AssociateUserSettings " + denied: true}
		expect(t, h.associate(portal, "userSettings", user), 403, "AccessDeniedException")
		if h.portalMember(portal, "userSettingsArn") != nil {
			t.Fatal("a denied association changed state")
		}
	}
	// A denied caller learns nothing about a missing resource.
	ghost := "arn:aws:workspaces-web:us-east-1:000000000000:userSettings/0f1e2d3c-aaaa-bbbb-cccc-111122223333"
	h.policy.deny = map[string]bool{"workspaces-web:AssociateUserSettings " + ghost: true}
	expect(t, h.associate(portal, "userSettings", ghost), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	expect(t, h.associate(portal, "userSettings", user), 200, "")
	h.policy.deny = map[string]bool{"workspaces-web:DisassociateUserSettings": true}
	expect(t, h.disassociate(portal, "userSettings"), 403, "AccessDeniedException")
	if h.portalMember(portal, "userSettingsArn") != user {
		t.Fatal("a denied disassociation changed state")
	}

	// Policy text: allow, implicit deny and explicit deny.
	use := func(document string) {
		parsed, err := core.ParsePolicy([]byte(document))
		if err != nil {
			t.Fatal(err)
		}
		h.engine.cfg.Authorize = func(_ context.Context, _ string, action, resource string) (string, error) {
			return core.Evaluate(parsed, action, resource), nil
		}
	}
	network := h.networkSettings()
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"workspaces-web:AssociateNetworkSettings","Resource":"` + portal + `"}]}`)
	expect(t, h.associate(portal, "networkSettings", network), 403, "AccessDeniedException")
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"workspaces-web:*","Resource":"*"},{"Effect":"Deny","Action":"workspaces-web:AssociateNetworkSettings","Resource":"` + network + `"}]}`)
	expect(t, h.associate(portal, "networkSettings", network), 403, "AccessDeniedException")
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"workspaces-web:AssociateNetworkSettings","Resource":["` + portal + `","` + network + `"]},{"Effect":"Allow","Action":"workspaces-web:GetPortal","Resource":"*"}]}`)
	expect(t, h.associate(portal, "networkSettings", network), 200, "")
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"workspaces-web:DisassociateNetworkSettings","Resource":"*"},{"Effect":"Deny","Action":"workspaces-web:DisassociateNetworkSettings","Resource":"` + portal + `"},{"Effect":"Allow","Action":"workspaces-web:GetPortal","Resource":"*"}]}`)
	expect(t, h.disassociate(portal, "networkSettings"), 403, "AccessDeniedException")
	if h.portalMember(portal, "networkSettingsArn") != network {
		t.Fatal("an explicitly denied disassociation changed state")
	}
}

// Creating a portal, user settings or network settings with tags also needs
// workspaces-web:TagResource on the new resource; without tags it does not.
func TestSecureBrowserTaggedCreatesNeedTagResource(t *testing.T) {
	h := newSBHarness(t)
	tags := []any{map[string]any{"Key": "team", "Value": "a"}}
	for _, c := range []struct {
		path   string
		create map[string]any
	}{
		{"/portals", map[string]any{"displayName": "Kiosk"}},
		{"/userSettings", map[string]any{"copyAllowed": "Enabled", "pasteAllowed": "Enabled", "downloadAllowed": "Disabled", "uploadAllowed": "Disabled", "printAllowed": "Disabled"}},
		{"/networkSettings", map[string]any{"vpcId": "vpc-good", "subnetIds": []any{"subnet-0a1b2c3d", "subnet-1a2b3c4d"}, "securityGroupIds": []any{"sg-good"}}},
	} {
		h.policy.deny = map[string]bool{"workspaces-web:TagResource": true}
		tagged := map[string]any{"tags": tags}
		for k, v := range c.create {
			tagged[k] = v
		}
		expect(t, h.rest(sbModel, "POST", c.path, tagged), 403, "AccessDeniedException")
		expect(t, h.rest(sbModel, "POST", c.path, c.create), 200, "")
		h.policy.deny = map[string]bool{}
		expect(t, h.rest(sbModel, "POST", c.path, tagged), 200, "")
	}
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=?", sbModel).Scan(&count); err != nil || count != 6 {
		t.Fatalf("stored %d resources, %v", count, err)
	}
}

func TestSecureBrowserRefusesCustomerManagedKeys(t *testing.T) {
	h := newSBHarness(t)
	key := "arn:aws:kms:us-east-1:000000000000:key/0f1e2d3c-aaaa-bbbb-cccc-111122223333"
	expect(t, h.rest(sbModel, "POST", "/portals", map[string]any{"customerManagedKey": key}), 400, "ValidationException")
	expect(t, h.rest(sbModel, "POST", "/portals", map[string]any{"additionalEncryptionContext": map[string]any{"a": "b"}}), 400, "ValidationException")
	expect(t, h.rest(sbModel, "POST", "/userSettings", map[string]any{"copyAllowed": "Enabled", "pasteAllowed": "Enabled",
		"downloadAllowed": "Disabled", "uploadAllowed": "Disabled", "printAllowed": "Disabled", "customerManagedKey": key}), 400, "ValidationException")
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=?", sbModel).Scan(&count); err != nil || count != 0 {
		t.Fatalf("refused creates stored %d, %v", count, err)
	}
}

// Network settings are checked against the native EC2 store on create and on
// an update that names a network member, in the Region of the request.
func TestSecureBrowserNetworkSettingsAreCheckedAgainstEC2(t *testing.T) {
	h := newSBHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	network := h.networkSettings()
	if len(h.checked) != 1 || h.checked[0].Region != "us-east-1" || h.checked[0].VPCID != "vpc-good" || len(h.checked[0].SubnetIDs) != 2 || h.checked[0].SecurityGroupIDs[0] != "sg-good" {
		t.Fatalf("checked %+v", h.checked)
	}
	expect(t, h.rest(sbModel, "POST", "/networkSettings", map[string]any{"vpcId": "vpc-gone",
		"subnetIds": []any{"subnet-0a1b2c3d", "subnet-1a2b3c4d"}, "securityGroupIds": []any{"sg-good"}}), 400, "ValidationException")
	expect(t, h.rest(sbModel, "PATCH", "/networkSettings/"+network, map[string]any{"securityGroupIds": []any{"sg-gone"}}), 400, "ValidationException")
	r := h.rest(sbModel, "GET", "/networkSettings/"+network, nil)
	if got := r.body["networkSettings"].(map[string]any)["securityGroupIds"].([]any); len(got) != 1 || got[0] != "sg-good" {
		t.Fatalf("refused update changed state: %v", got)
	}
	h.checked = nil
	expect(t, h.rest(sbModel, "PATCH", "/networkSettings/"+network, map[string]any{"subnetIds": []any{"subnet-1a2b3c4d", "subnet-0a1b2c3d"}}), 200, "")
	if len(h.checked) != 1 || h.checked[0].VPCID != "vpc-good" || h.checked[0].SubnetIDs[0] != "subnet-1a2b3c4d" {
		t.Fatalf("update checked %+v", h.checked)
	}
	h.checked = nil
	expect(t, h.rest(sbModel, "PATCH", "/networkSettings/"+network, map[string]any{}), 200, "")
	if len(h.checked) != 0 {
		t.Fatalf("an update without network members was checked: %+v", h.checked)
	}
	h.engine.cfg.SecureBrowserNetwork = nil
	expect(t, h.rest(sbModel, "POST", "/networkSettings", map[string]any{"vpcId": "vpc-good",
		"subnetIds": []any{"subnet-0a1b2c3d", "subnet-1a2b3c4d"}, "securityGroupIds": []any{"sg-good"}}), 400, "ValidationException")
}

// An update client token replays its first result for 24 hours; the purge
// uses the same age, so a token is forgotten exactly when it may be reused.
func TestSecureBrowserUpdateTokensShareOneLifetime(t *testing.T) {
	h := newSBHarness(t)
	user := h.userSettings()
	update := func(token, print string) reply {
		body := map[string]any{"printAllowed": print}
		if token != "" {
			body["clientToken"] = token
		}
		return h.rest(sbModel, "PATCH", "/userSettings/"+user, body)
	}
	printing := func() any {
		return h.rest(sbModel, "GET", "/userSettings/"+user, nil).body["userSettings"].(map[string]any)["printAllowed"]
	}
	expect(t, update("t1", "Enabled"), 200, "")
	expect(t, update("", "Disabled"), 200, "")
	// Without a token the update applies again; with the recorded token it
	// is a replay that answers the current resource without writing.
	replay := update("t1", "Enabled")
	expect(t, replay, 200, "")
	if replay.body["userSettings"].(map[string]any)["printAllowed"] != "Disabled" || printing() != "Disabled" {
		t.Fatal("a replayed token applied its update again")
	}
	expect(t, update("t1", "Disabled"), 400, "ValidationException")
	h.now = h.now.Add(24*time.Hour - time.Second)
	expect(t, update("t1", "Disabled"), 400, "ValidationException")
	h.now = h.now.Add(time.Second)
	expect(t, update("t1", "Disabled"), 200, "")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service=? AND token='t1'", sbModel).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("token rows %d, %v", rows, err)
	}
	network := h.networkSettings()
	expect(t, h.rest(sbModel, "PATCH", "/networkSettings/"+network, map[string]any{"clientToken": "n1", "securityGroupIds": []any{"sg-good"}}), 200, "")
	expect(t, h.rest(sbModel, "PATCH", "/networkSettings/"+network, map[string]any{"clientToken": "n1", "subnetIds": []any{"subnet-1a2b3c4d", "subnet-0a1b2c3d"}}), 400, "ValidationException")
	inject(t, h.db, fmt.Sprintf("INSERT INTO aws_catalog_idempotency WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d) SELECT 'filler', 'us-east-1', 'x', 'f'||i, '', '', %d FROM n", maxIdempotencyRows, h.now.Unix()))
	expect(t, update("t2", "Enabled"), 400, "ValidationException")
}

// A portal whose stored association is one-sided is reported, never repaired by guessing.
func TestSecureBrowserOneSidedAssociationIsReported(t *testing.T) {
	h := newSBHarness(t)
	portal, user := h.portal(), h.userSettings()
	expect(t, h.associate(portal, "userSettings", user), 200, "")
	inject(t, h.db, "UPDATE aws_catalog_resources SET document=json_set(document, '$.associatedPortalArns', json('[]')) WHERE arn='"+user+"'")
	expect(t, h.associate(portal, "userSettings", user), 500, "")
	expect(t, h.disassociate(portal, "userSettings"), 500, "")
	expect(t, h.rest(sbModel, "DELETE", "/portals/"+portal, nil), 500, "")
	inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE arn='"+user+"'")
	expect(t, h.disassociate(portal, "userSettings"), 500, "")
	if h.portalMember(portal, "userSettingsArn") != user {
		t.Fatal("a reported inconsistency changed state")
	}
}

func TestSecureBrowserAssociationsSurviveStorageFaults(t *testing.T) {
	for _, step := range []string{"associate", "disassociate", "delete portal", "update with token"} {
		t.Run(step, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize:            func(context.Context, string, string, string) (string, error) { return "allowed", nil },
					SecureBrowserNetwork: func(context.Context, *sql.Tx, SecureBrowserNetwork) error { return nil }}
				e, err := New(db, cfg, []*Service{secureBrowser})
				if err != nil {
					t.Fatal(err)
				}
				call := func(ctx context.Context, name string, input map[string]any) (map[string]any, error) {
					b := e.bindings[0]
					return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
				}
				portal, err := call(t.Context(), "CreatePortal", map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				network, err := call(t.Context(), "CreateNetworkSettings", map[string]any{"vpcId": "vpc-good", "subnetIds": []any{"subnet-0a1b2c3d", "subnet-1a2b3c4d"}, "securityGroupIds": []any{"sg-good"}})
				if err != nil {
					t.Fatal(err)
				}
				input := map[string]any{"portalArn": portal["portalArn"], "networkSettingsArn": network["networkSettingsArn"]}
				if step != "associate" {
					if _, err := call(t.Context(), "AssociateNetworkSettings", input); err != nil {
						t.Fatal(err)
					}
				}
				return func(ctx context.Context) error {
					var err error
					switch step {
					case "associate":
						_, err = call(ctx, "AssociateNetworkSettings", input)
					case "update with token":
						_, err = call(ctx, "UpdateNetworkSettings", map[string]any{"networkSettingsArn": input["networkSettingsArn"], "clientToken": "u1", "securityGroupIds": []any{"sg-other"}})
					case "disassociate":
						_, err = call(ctx, "DisassociateNetworkSettings", map[string]any{"portalArn": input["portalArn"]})
					default:
						_, err = call(ctx, "DeletePortal", map[string]any{"portalArn": input["portalArn"]})
					}
					return err
				}
			}
			sweepFaultsMode(t, faultAtomic, setup)
			sweepFaultsMode(t, faultRecover, setup)
		})
	}
}

// A request canceled before it commits leaves the association unchanged.
func TestSecureBrowserCanceledAssociationChangesNothing(t *testing.T) {
	h := newSBHarness(t)
	portal, user := h.portal(), h.userSettings()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	b := h.binding(sbModel)
	q := &request{e: h.engine, b: b, op: b.ops["AssociateUserSettings"], official: b.model.Operations["AssociateUserSettings"], principal: "simulator-admin",
		ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: map[string]any{"portalArn": portal, "userSettingsArn": user}}
	if _, err := q.execute(); err == nil {
		t.Fatal("a canceled association succeeded")
	}
	if h.portalMember(portal, "userSettingsArn") != nil || len(h.portals("userSettings", user)) != 0 {
		t.Fatal("a canceled association changed state")
	}
}

// AWS reserves tag keys that start with aws: in any letter case; creates and
// TagResource refuse them, and a stored one stays removable.
func TestSecureBrowserRefusesReservedTagKeys(t *testing.T) {
	h := newSBHarness(t)
	for _, key := range []string{"aws:team", "AWS:team", "Aws:team"} {
		tags := []any{map[string]any{"Key": key, "Value": "a"}}
		for _, c := range []struct {
			path   string
			create map[string]any
		}{
			{"/portals", map[string]any{}},
			{"/userSettings", map[string]any{"copyAllowed": "Enabled", "pasteAllowed": "Enabled", "downloadAllowed": "Disabled", "uploadAllowed": "Disabled", "printAllowed": "Disabled"}},
			{"/networkSettings", map[string]any{"vpcId": "vpc-good", "subnetIds": []any{"subnet-0a1b2c3d", "subnet-1a2b3c4d"}, "securityGroupIds": []any{"sg-good"}}},
			{"/browserSettings", map[string]any{"browserPolicy": `{"chromePolicies":{}}`}},
			{"/ipAccessSettings", map[string]any{"ipRules": []any{map[string]any{"ipRange": "198.51.100.0/24"}}}},
		} {
			c.create["tags"] = tags
			r := h.rest(sbModel, "POST", c.path, c.create)
			expect(t, r, 400, "ValidationException")
			if !strings.Contains(r.raw, "reserved prefix aws:") {
				t.Fatalf("%s refused for another reason: %s", c.path, r.raw)
			}
		}
	}
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=?", sbModel).Scan(&count); err != nil || count != 0 {
		t.Fatalf("refused creates stored %d, %v", count, err)
	}
	portal := h.create("/portals", "portalArn", map[string]any{"tags": []any{map[string]any{"Key": "awsome", "Value": "ok"}}})
	expect(t, h.rest(sbModel, "POST", "/tags/"+portal, map[string]any{"tags": []any{map[string]any{"Key": "AWS:x", "Value": "a"}}}), 400, "ValidationException")
	inject(t, h.db, "UPDATE aws_catalog_resources SET tags=json_set(tags, '$.\"aws:legacy\"', 'v') WHERE arn='"+portal+"'")
	expect(t, h.rest(sbModel, "DELETE", "/tags/"+portal+"?tagKeys=aws%3Alegacy", nil), 200, "")
	listed := h.rest(sbModel, "GET", "/tags/"+portal, nil)
	expect(t, listed, 200, "")
	if tags := listed.body["tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["Key"] != "awsome" {
		t.Fatalf("tags %v", tags)
	}
}

// Model-valid ARNs with uppercase hexadecimal identifiers are looked up, and
// answer not found, rather than being refused as malformed.
func TestSecureBrowserUppercaseARNsAreNotFound(t *testing.T) {
	h := newSBHarness(t)
	portal, user := h.portal(), h.userSettings()
	upperPortal := portal[:strings.LastIndex(portal, "/")+1] + strings.ToUpper(portal[strings.LastIndex(portal, "/")+1:])
	upperUser := user[:strings.LastIndex(user, "/")+1] + strings.ToUpper(user[strings.LastIndex(user, "/")+1:])
	expect(t, h.associate(upperPortal, "userSettings", user), 404, "ResourceNotFoundException")
	expect(t, h.associate(portal, "userSettings", upperUser), 404, "ResourceNotFoundException")
	expect(t, h.disassociate(upperPortal, "userSettings"), 404, "ResourceNotFoundException")
	expect(t, h.rest(sbModel, "GET", "/portals/"+upperPortal, nil), 404, "ResourceNotFoundException")
}
