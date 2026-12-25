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
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const tcDesktop = "arn:aws:workspaces:us-east-1:000000000000:directory/d-1234567890"

// tcHarness serves Thin Client in two of its Regions and in ap-northeast-1,
// which has no Thin Client endpoint. Decisions per action+resource can be
// set to "implicitDeny" or "explicitDeny".
type tcHarness struct {
	*harness
	mu        sync.Mutex
	decisions map[string]string
	calls     []string
}

func newTCHarness(t *testing.T) *tcHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &tcHarness{harness: &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}},
		now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}, decisions: map[string]string{}}
	h.start()
	return h
}

// start builds an engine on the harness database, as a restarted process would.
func (h *tcHarness) start() {
	h.t.Helper()
	authorize := func(_ context.Context, _, action, resource string) (string, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.calls = append(h.calls, action+" "+resource)
		if d, ok := h.decisions[action+" "+resource]; ok {
			return d, nil
		}
		if d, ok := h.decisions[action]; ok {
			return d, nil
		}
		return "allowed", nil
	}
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "us-west-2", "ap-northeast-1"}, Account: "000000000000",
		DefaultPrincipal: "simulator-admin", Authorize: authorize, Now: func() time.Time { return h.now }}, []*Service{thinClient})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
}

func (h *tcHarness) call(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if m, ok := input.(map[string]any); input != nil && (!ok || m != nil) {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "thinclient", region)
	return h.do(req)
}

func (h *tcHarness) create(region string, input map[string]any) reply {
	h.t.Helper()
	if _, ok := input["desktopArn"]; !ok {
		input["desktopArn"] = tcDesktop
	}
	return h.call(region, "POST", "/environments", input)
}

func (h *tcHarness) mustCreate(input map[string]any) map[string]any {
	h.t.Helper()
	r := h.create("us-east-1", input)
	if r.status != 201 {
		h.t.Fatalf("create: %d %s", r.status, r.raw)
	}
	return r.body["environment"].(map[string]any)
}

func (h *tcHarness) state() string {
	h.t.Helper()
	var out strings.Builder
	rows, err := h.db.Query("SELECT region, kind, id, generation, document, tags FROM aws_catalog_resources ORDER BY seq")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var region, kind, id, document, tags string
		var generation int
		if err := rows.Scan(&region, &kind, &id, &generation, &document, &tags); err != nil {
			h.t.Fatal(err)
		}
		fmt.Fprintln(&out, region, kind, id, generation, document, tags)
	}
	var tokens int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&tokens); err != nil {
		h.t.Fatal(err)
	}
	fmt.Fprintln(&out, "tokens", tokens)
	return out.String()
}

var tcActivation = regexp.MustCompile(`^[a-z]{2}[a-z0-9]{6}$`)

func TestThinClientEnvironmentsIssueActivationCodes(t *testing.T) {
	h := newTCHarness(t)
	first := h.create("us-east-1", map[string]any{"name": "Front desk", "clientToken": "c1"})
	if first.status != 201 {
		t.Fatalf("create: %d %s", first.status, first.raw)
	}
	env := first.body["environment"].(map[string]any)
	code, _ := env["activationCode"].(string)
	if !tcActivation.MatchString(code) {
		t.Fatalf("activationCode %q does not match the documented pattern: %s", code, first.raw)
	}
	// rest-json timestamps are epoch seconds on the wire.
	if _, ok := env["createdAt"].(json.Number); !ok {
		t.Fatalf("createdAt must be a number: %s", first.raw)
	}
	id := env["id"].(string)
	got := h.call("us-east-1", "GET", "/environments/"+id, nil)
	g := got.body["environment"].(map[string]any)
	if got.status != 200 || g["activationCode"] != code || g["registeredDevicesCount"] != json.Number("0") || g["softwareSetComplianceStatus"] != "NO_REGISTERED_DEVICES" {
		t.Fatalf("get: %d %s", got.status, got.raw)
	}
	second := h.mustCreate(map[string]any{"name": "Back office"})
	if second["activationCode"] == code {
		t.Fatal("two environments received the same activation code")
	}
	listed := h.call("us-east-1", "GET", "/environments", nil)
	summaries := listed.body["environments"].([]any)
	if len(summaries) != 2 || summaries[0].(map[string]any)["activationCode"] == nil {
		t.Fatalf("list: %s", listed.raw)
	}
	// An update keeps the code; a token retry answers the first environment.
	updated := h.call("us-east-1", "PATCH", "/environments/"+id, map[string]any{"name": "Lobby"})
	if updated.status != 200 || updated.body["environment"].(map[string]any)["activationCode"] != code {
		t.Fatalf("update: %d %s", updated.status, updated.raw)
	}
	again := h.create("us-east-1", map[string]any{"name": "Front desk", "clientToken": "c1"})
	if again.status != 201 || again.body["environment"].(map[string]any)["id"] != id {
		t.Fatalf("token retry: %d %s", again.status, again.raw)
	}
	other := h.create("us-east-1", map[string]any{"name": "Other", "clientToken": "c1"})
	if other.status != 409 || other.code() != "ConflictException" {
		t.Fatalf("token mismatch: %d %s", other.status, other.raw)
	}
}

func TestThinClientActivationCodeAlphabet(t *testing.T) {
	seen := map[byte]bool{}
	for range 2000 {
		code := thinClientActivationCode()
		if !tcActivation.MatchString(code) {
			t.Fatalf("code %q", code)
		}
		for i := 2; i < len(code); i++ {
			seen[code[i]] = true
		}
	}
	// Digits occur after the two leading letters.
	if !seen['0'] && !seen['5'] && !seen['9'] {
		t.Fatal("no digit was drawn in 2000 codes")
	}
}

// Every hand-written rule refuses what the official pattern refuses, accepts
// what it accepts, and a refused request changes nothing.
func TestThinClientValidationMatchesTheOfficialPatterns(t *testing.T) {
	h := newTCHarness(t)
	env := h.mustCreate(map[string]any{"name": "base"})
	id := env["id"].(string)
	before := h.state()
	refused := []struct {
		name, method, path string
		input              map[string]any
	}{
		{"pipe in name", "POST", "/environments", map[string]any{"name": "bad|name", "desktopArn": tcDesktop}},
		{"equals first", "POST", "/environments", map[string]any{"name": "=x", "desktopArn": tcDesktop}},
		{"control in name", "POST", "/environments", map[string]any{"name": "a\tb", "desktopArn": tcDesktop}},
		{"nul in name", "POST", "/environments", map[string]any{"name": "a\x00b", "desktopArn": tcDesktop}},
		{"update pipe", "PATCH", "/environments/" + id, map[string]any{"name": "x|y"}},
		{"aws tag key", "POST", "/environments", map[string]any{"desktopArn": tcDesktop, "deviceCreationTags": map[string]any{"aws:team": "a"}}},
		{"hash tag key", "POST", "/environments", map[string]any{"desktopArn": tcDesktop, "deviceCreationTags": map[string]any{"k#x": "a"}}},
		{"star below range", "POST", "/environments", map[string]any{"desktopArn": tcDesktop, "deviceCreationTags": map[string]any{"k*x": "a"}}},
		{"semicolon key", "PATCH", "/environments/" + id, map[string]any{"deviceCreationTags": map[string]any{"k;x": "a"}}},
		{"nul endpoint", "POST", "/environments", map[string]any{"desktopArn": "arn:aws:appstream:us-east-1:000000000000:stack/kiosk", "desktopEndpoint": "https://idp.example.com/a\x00"}},
		{"nul tag value", "POST", "/tags/" + url.PathEscape(env["arn"].(string)), map[string]any{"tags": map[string]any{"k": "a\x00"}}},
		{"nul tag key to remove", "DELETE", "/tags/" + url.PathEscape(env["arn"].(string)) + "?tagKeys=a%00", nil},
		{"nul resource tag on create", "POST", "/environments", map[string]any{"desktopArn": tcDesktop, "tags": map[string]any{"k\x00": "v"}}},
	}
	for _, c := range refused {
		r := h.call("us-east-1", c.method, c.path, c.input)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: want 400 ValidationException, got %d %s", c.name, r.status, r.raw)
		}
		if h.state() != before {
			t.Fatalf("%s changed state", c.name)
		}
	}
	accepted := []map[string]any{
		{"name": ""},
		{"name": "a=b"},
		{"name": "Büro 東京 Ⅻ"},
		{"name": `x+:,.@'" -y`},
		{"deviceCreationTags": map[string]any{"has space": "v", "k@x": "v", "a,b-c.d/e+f": "v", "u_=:": "v"}},
	}
	for i, in := range accepted {
		in["clientToken"] = fmt.Sprint("ok", i)
		if r := h.create("us-east-1", in); r.status != 201 {
			t.Fatalf("accepted case %d: %d %s", i, r.status, r.raw)
		}
	}
}

func TestThinClientDeleteRecordsClientTokens(t *testing.T) {
	h := newTCHarness(t)
	a := h.mustCreate(map[string]any{"name": "a"})["id"].(string)
	b := h.mustCreate(map[string]any{"name": "b"})["id"].(string)
	if r := h.call("us-east-1", "DELETE", "/environments/"+a+"?clientToken=d1", nil); r.status != 204 {
		t.Fatalf("delete: %d %s", r.status, r.raw)
	}
	// A retry of the delete that succeeded succeeds again.
	if r := h.call("us-east-1", "DELETE", "/environments/"+a+"?clientToken=d1", nil); r.status != 204 {
		t.Fatalf("retried delete: %d %s", r.status, r.raw)
	}
	before := h.state()
	if r := h.call("us-east-1", "DELETE", "/environments/"+b+"?clientToken=d1", nil); r.status != 409 || r.code() != "ConflictException" {
		t.Fatalf("token reused for another environment: %d %s", r.status, r.raw)
	}
	if h.state() != before {
		t.Fatal("a refused delete changed state")
	}
	// Without the token the deleted environment is not found, and a new token does not hide that.
	for _, path := range []string{"/environments/" + a, "/environments/" + a + "?clientToken=d2"} {
		if r := h.call("us-east-1", "DELETE", path, nil); r.status != 404 || r.code() != "ResourceNotFoundException" {
			t.Fatalf("%s: %d %s", path, r.status, r.raw)
		}
	}
	if h.state() != before {
		t.Fatal("a delete of a missing environment changed state")
	}
	// The token is kept for the documented lifetime only.
	h.now = h.now.Add(25 * time.Hour)
	if r := h.call("us-east-1", "DELETE", "/environments/"+a+"?clientToken=d1", nil); r.status != 404 {
		t.Fatalf("an expired token must not replay: %d %s", r.status, r.raw)
	}
	if r := h.call("us-east-1", "DELETE", "/environments/"+b+"?clientToken=d1", nil); r.status != 204 {
		t.Fatalf("an expired token may be used again: %d %s", r.status, r.raw)
	}
}

func TestThinClientAuthorization(t *testing.T) {
	h := newTCHarness(t)
	env := h.mustCreate(map[string]any{"name": "a"})
	id, arn := env["id"].(string), env["arn"].(string)
	missing := "arn:aws:thinclient:us-east-1:000000000000:environment/zzzzzzzzz"
	cases := []struct {
		action, resource, method, path string
		input                          map[string]any
	}{
		{"thinclient:CreateEnvironment", "*", "POST", "/environments", map[string]any{"desktopArn": tcDesktop}},
		{"thinclient:GetEnvironment", arn, "GET", "/environments/" + id, nil},
		{"thinclient:GetEnvironment", missing, "GET", "/environments/zzzzzzzzz", nil},
		{"thinclient:UpdateEnvironment", arn, "PATCH", "/environments/" + id, map[string]any{"name": "b"}},
		{"thinclient:DeleteEnvironment", arn, "DELETE", "/environments/" + id + "?clientToken=x", nil},
		{"thinclient:DeleteEnvironment", missing, "DELETE", "/environments/zzzzzzzzz", nil},
		{"thinclient:ListEnvironments", "*", "GET", "/environments", nil},
		{"thinclient:TagResource", arn, "POST", "/tags/" + url.PathEscape(arn), map[string]any{"tags": map[string]any{"k": "v"}}},
	}
	before := h.state()
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		for _, c := range cases {
			key := c.action
			if c.resource != "" {
				key += " " + c.resource
			}
			h.decisions[key] = decision
			h.calls = nil
			r := h.call("us-east-1", c.method, c.path, c.input)
			delete(h.decisions, key)
			if r.status != 403 || r.code() != "AccessDeniedException" {
				t.Fatalf("%s %s %s: want 403 AccessDeniedException, got %d %s", decision, c.action, c.resource, r.status, r.raw)
			}
			if h.state() != before {
				t.Fatalf("%s %s changed state", decision, c.action)
			}
			// Exactly the operation's own action is checked, once.
			if len(h.calls) != 1 || !strings.HasPrefix(h.calls[0], c.action+" ") {
				t.Fatalf("%s: checked %v", c.action, h.calls)
			}
		}
	}
	// With everything allowed the same calls succeed or report the missing resource.
	if r := h.call("us-east-1", "DELETE", "/environments/"+id+"?clientToken=x", nil); r.status != 204 {
		t.Fatalf("allowed delete: %d %s", r.status, r.raw)
	}
}

func TestThinClientRegions(t *testing.T) {
	h := newTCHarness(t)
	east := h.mustCreate(map[string]any{"name": "east"})
	id := east["id"].(string)
	for _, c := range []struct{ method, path string }{{"GET", "/environments"}, {"POST", "/environments"}, {"GET", "/environments/" + id}} {
		r := h.call("ap-northeast-1", c.method, c.path, map[string]any{"desktopArn": tcDesktop})
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "no endpoint in ap-northeast-1") {
			t.Fatalf("ap-northeast-1 %s %s: %d %s", c.method, c.path, r.status, r.raw)
		}
	}
	west := h.create("us-west-2", map[string]any{"name": "west", "clientToken": "same"})
	if west.status != 201 {
		t.Fatalf("west: %d %s", west.status, west.raw)
	}
	// The same client token in another Region is a different request.
	if r := h.create("us-east-1", map[string]any{"name": "other", "clientToken": "same"}); r.status != 201 {
		t.Fatalf("token in the other Region: %d %s", r.status, r.raw)
	}
	before := h.state()
	if r := h.call("us-west-2", "GET", "/environments/"+id, nil); r.status != 404 {
		t.Fatalf("an east environment is not visible in the west: %d %s", r.status, r.raw)
	}
	if r := h.call("us-west-2", "DELETE", "/environments/"+id+"?clientToken=w", nil); r.status != 404 {
		t.Fatalf("an east environment cannot be deleted in the west: %d %s", r.status, r.raw)
	}
	tags := "/tags/" + url.PathEscape(east["arn"].(string))
	for _, c := range []struct {
		method, path string
		input        map[string]any
	}{{"POST", tags, map[string]any{"tags": map[string]any{"k": "v"}}}, {"GET", tags, nil}, {"DELETE", tags + "?tagKeys=k", nil}} {
		if r := h.call("us-west-2", c.method, c.path, c.input); r.status != 404 || r.code() != "ResourceNotFoundException" {
			t.Fatalf("tags of an east ARN in the west %s: %d %s", c.method, r.status, r.raw)
		}
	}
	if h.state() != before {
		t.Fatal("a request in the west changed the east")
	}
	if l := h.call("us-west-2", "GET", "/environments", nil); len(l.body["environments"].([]any)) != 1 {
		t.Fatalf("west list: %s", l.raw)
	}
}

func TestThinClientPaginationAndRestart(t *testing.T) {
	h := newTCHarness(t)
	for i := range 3 {
		h.mustCreate(map[string]any{"name": fmt.Sprint("env ", i)})
	}
	var ids []string
	token := ""
	for page := 0; page < 5; page++ {
		path := "/environments?maxResults=2"
		if token != "" {
			path += "&nextToken=" + url.QueryEscape(token)
		}
		r := h.call("us-east-1", "GET", path, nil)
		if r.status != 200 {
			t.Fatalf("page %d: %d %s", page, r.status, r.raw)
		}
		for _, e := range r.body["environments"].([]any) {
			ids = append(ids, e.(map[string]any)["id"].(string))
		}
		token, _ = r.body["nextToken"].(string)
		if token == "" {
			break
		}
	}
	if len(ids) != 3 {
		t.Fatalf("pages returned %v", ids)
	}
	if r := h.call("us-east-1", "GET", "/environments?maxResults=51", nil); r.status != 400 {
		t.Fatalf("maxResults above the model maximum: %d %s", r.status, r.raw)
	}
	before := h.call("us-east-1", "GET", "/environments/"+ids[0], nil).raw
	h.start()
	if after := h.call("us-east-1", "GET", "/environments/"+ids[0], nil).raw; after != before {
		t.Fatalf("restart changed the environment: %s vs %s", before, after)
	}
}

// Rows the previous release stored have no activation code. They still load,
// are not given one silently, and can be updated and deleted.
func TestThinClientRowsFromThePreviousRelease(t *testing.T) {
	h := newTCHarness(t)
	id := h.mustCreate(map[string]any{"name": "old"})["id"].(string)
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document=json_remove(document, '$.activationCode') WHERE kind='environment'"); err != nil {
		t.Fatal(err)
	}
	h.start()
	got := h.call("us-east-1", "GET", "/environments/"+id, nil)
	if got.status != 200 || got.body["environment"].(map[string]any)["activationCode"] != nil {
		t.Fatalf("old row: %d %s", got.status, got.raw)
	}
	if r := h.call("us-east-1", "PATCH", "/environments/"+id, map[string]any{"name": "renamed"}); r.status != 200 {
		t.Fatalf("update old row: %d %s", r.status, r.raw)
	}
	if r := h.call("us-east-1", "DELETE", "/environments/"+id, nil); r.status != 204 {
		t.Fatalf("delete old row: %d %s", r.status, r.raw)
	}
}

func TestThinClientSoftwareSetsAnswer501(t *testing.T) {
	h := newTCHarness(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/softwaresets"}, {"GET", "/softwaresets/1"}, {"PATCH", "/softwaresets/1"},
	} {
		r := h.call("us-east-1", c.method, c.path, map[string]any{"validationStatus": "VALIDATED"})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s %s: %d %s", c.method, c.path, r.status, r.raw)
		}
	}
}

// The operator registers a synthetic device with the activation code; the
// official operations then take it through every documented status.
func TestThinClientDeviceLifecycle(t *testing.T) {
	h := newTCHarness(t)
	env := h.mustCreate(map[string]any{"name": "lobby", "deviceCreationTags": map[string]any{"fleet": "lobby"}})
	environment, code := "/environments/"+env["id"].(string), env["activationCode"].(string)
	register := func(code, serial string, want int) ThinClientDevice {
		t.Helper()
		device, err := h.engine.ThinClientRegister(t.Context(), ThinClientRegistration{ActivationCode: code, SerialNumber: serial, Model: "TC-1"})
		return tcControl(t, device, err, want)
	}
	reset := func(id string, want int) ThinClientDevice {
		t.Helper()
		device, err := h.engine.ThinClientCompleteReset(t.Context(), ThinClientReset{DeviceID: id})
		return tcControl(t, device, err, want)
	}
	// call sends a request, requires its status and that a refusal changes nothing.
	call := func(method, path string, input map[string]any, want int) map[string]any {
		t.Helper()
		before := h.state()
		r := h.call("us-east-1", method, path, input)
		if r.status != want || want >= 400 && h.state() != before {
			t.Fatalf("%s %s: %d, want %d: %s", method, path, r.status, want, r.raw)
		}
		return r.body
	}
	register("aa000000", "SYN-1", 404)
	register(code, "no|pipe", 400)
	device := register(code, "SYN-1", 0)
	register(code, "SYN-1", 409)
	path, tail := "/devices/"+device.ID, "?clientToken=drop"

	h.calls = nil
	got := call("GET", path, nil, 200)["device"].(map[string]any)
	if device.Status != "REGISTERED" || got["status"] != "REGISTERED" || got["arn"] != device.ARN || got["environmentId"] != env["id"] || got["serialNumber"] != "SYN-1" ||
		got["model"] != "TC-1" || got["softwareSetComplianceStatus"] != "NONE" || got["lastConnectedAt"] != nil || got["currentSoftwareSetId"] != nil {
		t.Fatalf("registered device %+v %v", device, got)
	}
	if devices := call("GET", "/devices", nil, 200)["devices"].([]any); len(devices) != 1 || strings.Join(h.calls, ",") != "thinclient:GetDevice "+device.ARN+",thinclient:ListDevices *" {
		t.Fatalf("list %v, checked %v", devices, h.calls)
	}
	if tags := call("GET", "/tags/"+url.PathEscape(device.ARN), nil, 200)["tags"].(map[string]any); tags["fleet"] != "lobby" {
		t.Fatalf("device creation tags %v", tags)
	}
	counted := func(count, compliance any) {
		t.Helper()
		if e := call("GET", environment, nil, 200)["environment"].(map[string]any); fmt.Sprint(e["registeredDevicesCount"]) != count || e["softwareSetComplianceStatus"] != compliance {
			t.Fatalf("environment %v", e)
		}
	}
	counted("1", nil)

	if d := call("PATCH", path, map[string]any{"name": "Desk 1", "softwareSetUpdateSchedule": "APPLY_IMMEDIATELY"}, 200)["device"].(map[string]any); d["name"] != "Desk 1" {
		t.Fatalf("updated %v", d)
	}
	call("PATCH", path, map[string]any{"name": "a=b"}, 400)
	call("PATCH", path, map[string]any{"desiredSoftwareSetId": "1"}, 404)
	call("DELETE", path, nil, 409)
	call("DELETE", environment, nil, 409)
	reset(device.ID, 409)

	deregister := "/deregister-device/" + device.ID
	archive := map[string]any{"targetDeviceStatus": "ARCHIVED", "clientToken": "archive"}
	h.decisions["thinclient:DeregisterDevice "+device.ARN] = "explicitDeny"
	call("POST", deregister, archive, 403)
	h.decisions = map[string]string{}
	call("POST", deregister, archive, 202)
	call("POST", deregister, archive, 202)
	call("POST", deregister, map[string]any{"clientToken": "archive"}, 409)
	call("POST", deregister, nil, 409)
	if d := call("GET", path, nil, 200)["device"].(map[string]any); d["status"] != "DEREGISTERING" || d["targetDeviceStatus"] != nil {
		t.Fatalf("deregistering %v", d)
	}
	counted("0", "NO_REGISTERED_DEVICES")
	if d := reset(device.ID, 0); d.Status != "ARCHIVED" {
		t.Fatalf("reset %+v", d)
	}
	call("DELETE", path+tail, nil, 204)
	call("DELETE", path+tail, nil, 204)
	reset(device.ID, 404)
	call("DELETE", environment, nil, 204)
}

// tcControl requires an operator control to be refused with status want, or
// to succeed when want is 0.
func tcControl(t *testing.T, device ThinClientDevice, err error, want int) ThinClientDevice {
	t.Helper()
	refused := &ControlError{}
	if err != nil && !errors.As(err, &refused) || refused.Status != want {
		t.Fatalf("control: %v, want %d", err, want)
	}
	return device
}

// Concurrent deletes and token retries never answer 500 and delete once.
func TestThinClientConcurrentDeletes(t *testing.T) {
	h := newTCHarness(t)
	h.faults = nil // Requests run at the same time.
	id := h.mustCreate(map[string]any{"name": "shared"})["id"].(string)
	var wg sync.WaitGroup
	statuses := make([]int, 24)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token := "same"
			if i%2 == 1 {
				token = fmt.Sprint("t", i)
			}
			req := httptest.NewRequest("DELETE", "/environments/"+id+"?clientToken="+token, nil)
			sign(req, "thinclient", "us-east-1")
			recorder := httptest.NewRecorder()
			h.engine.ServeHTTP(recorder, req)
			statuses[i] = recorder.Code
		}()
	}
	wg.Wait()
	deleted := 0
	for i, s := range statuses {
		switch s {
		case 204:
			deleted++
		case 404, 409:
		default:
			t.Fatalf("request %d answered %d", i, s)
		}
	}
	if deleted == 0 || len(h.call("us-east-1", "GET", "/environments", nil).body["environments"].([]any)) != 0 {
		t.Fatalf("statuses %v", statuses)
	}
}

// A storage failure at any point of a delete leaves every table as it was,
// and the delete succeeds when retried.
func TestThinClientDeleteIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		h := &tcHarness{harness: &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)},
			decisions: map[string]string{}}
		h.start()
		id := h.mustCreate(map[string]any{"name": "doomed"})["id"].(string)
		return func(context.Context) error {
			r := h.call("us-east-1", "DELETE", "/environments/"+id+"?clientToken=fault", nil)
			if r.status == 204 {
				return nil
			}
			if r.status != 500 {
				t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
			}
			return fmt.Errorf("%s", r.raw)
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

// The client-token budget is shared by the service; a full budget refuses
// the delete and keeps the environment.
func TestThinClientDeleteRefusesWhenTheTokenBudgetIsFull(t *testing.T) {
	h := newTCHarness(t)
	id := h.mustCreate(map[string]any{"name": "kept"})["id"].(string)
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxIdempotencyRows; i++ {
		if _, err := tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", "filler", "us-east-1", "Op", fmt.Sprint(i), "f", "a", h.now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if r := h.call("us-east-1", "DELETE", "/environments/"+id+"?clientToken=full", nil); r.status != 429 || r.code() != "ThrottlingException" {
		t.Fatalf("full budget: %d %s", r.status, r.raw)
	}
	if r := h.call("us-east-1", "GET", "/environments/"+id, nil); r.status != 200 {
		t.Fatalf("the environment must remain: %d %s", r.status, r.raw)
	}
}

// The 50 environments of a Region are a simulator limit; the 51st is refused
// with the quota error CreateEnvironment declares, and other Regions are not
// affected. Device creation tag values and counts follow the model.
func TestThinClientLimits(t *testing.T) {
	h := newTCHarness(t)
	for i := range 50 {
		h.mustCreate(map[string]any{"name": fmt.Sprint("env ", i)})
	}
	before := h.state()
	if r := h.create("us-east-1", map[string]any{"name": "one too many"}); r.status != 402 || r.code() != "ServiceQuotaExceededException" {
		t.Fatalf("51st environment: %d %s", r.status, r.raw)
	}
	if h.state() != before {
		t.Fatal("a refused create changed state")
	}
	if r := h.create("us-west-2", map[string]any{"name": "west"}); r.status != 201 {
		t.Fatalf("the west has its own limit: %d %s", r.status, r.raw)
	}
	tags := map[string]any{}
	for i := range 51 {
		tags[fmt.Sprint("k", i)] = "v"
	}
	for name, in := range map[string]map[string]any{
		"value outside the class": {"deviceCreationTags": map[string]any{"k": "v#"}},
		"51 entries":              {"deviceCreationTags": tags},
	} {
		if r := h.create("us-west-2", in); r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
}

// The service authorization reference lists thinclient:TagResource among the
// authorized actions of CreateEnvironment and UpdateEnvironment. It is
// checked on the environment when the request sets tags or device creation
// tags, and only then.
func TestThinClientTaggingNeedsTagResource(t *testing.T) {
	h := newTCHarness(t)
	envs := func() int {
		return len(h.call("us-east-1", "GET", "/environments", nil).body["environments"].([]any))
	}
	actions := func() []string {
		var out []string
		for _, c := range h.calls {
			out = append(out, strings.SplitN(c, " ", 2)[0])
		}
		return out
	}
	// Without tags only the operation's own action is checked, even when TagResource is denied.
	h.decisions["thinclient:TagResource"] = "explicitDeny"
	h.calls = nil
	plain := h.create("us-east-1", map[string]any{"name": "plain", "deviceCreationTags": map[string]any{}})
	if plain.status != 201 || strings.Join(actions(), ",") != "thinclient:CreateEnvironment" {
		t.Fatalf("untagged create: %d %v %s", plain.status, h.calls, plain.raw)
	}
	id := plain.body["environment"].(map[string]any)["id"].(string)
	arn := plain.body["environment"].(map[string]any)["arn"].(string)
	h.calls = nil
	if r := h.call("us-east-1", "PATCH", "/environments/"+id, map[string]any{"name": "renamed"}); r.status != 200 || strings.Join(actions(), ",") != "thinclient:UpdateEnvironment" {
		t.Fatalf("update without device creation tags: %d %v %s", r.status, h.calls, r.raw)
	}
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		h.decisions["thinclient:TagResource"] = decision
		before, count := h.state(), envs()
		for name, in := range map[string]map[string]any{
			"resource tags":        {"name": "tagged", "tags": map[string]any{"k": "v"}},
			"device creation tags": {"name": "tagged", "deviceCreationTags": map[string]any{"k": "v"}},
		} {
			if r := h.create("us-east-1", in); r.status != 403 || r.code() != "AccessDeniedException" {
				t.Fatalf("%s create with %s: %d %s", decision, name, r.status, r.raw)
			}
		}
		if r := h.call("us-east-1", "PATCH", "/environments/"+id, map[string]any{"deviceCreationTags": map[string]any{"k": "v"}}); r.status != 403 {
			t.Fatalf("%s update with device creation tags: %d %s", decision, r.status, r.raw)
		}
		if h.state() != before || envs() != count {
			t.Fatalf("%s: a denied tagging request changed state", decision)
		}
	}
	// Allowed, the tag check names the environment: the new one on create, the target on update.
	delete(h.decisions, "thinclient:TagResource")
	h.calls = nil
	tagged := h.create("us-east-1", map[string]any{"name": "tagged", "tags": map[string]any{"k": "v"}})
	if tagged.status != 201 {
		t.Fatalf("allowed tagged create: %d %s", tagged.status, tagged.raw)
	}
	newARN := tagged.body["environment"].(map[string]any)["arn"].(string)
	if strings.Join(h.calls, ",") != "thinclient:CreateEnvironment *,thinclient:TagResource "+newARN {
		t.Fatalf("checked %v", h.calls)
	}
	h.calls = nil
	if r := h.call("us-east-1", "PATCH", "/environments/"+id, map[string]any{"deviceCreationTags": map[string]any{"k": "v"}}); r.status != 200 ||
		strings.Join(h.calls, ",") != "thinclient:UpdateEnvironment "+arn+",thinclient:TagResource "+arn {
		t.Fatalf("allowed update: %d %v %s", r.status, h.calls, r.raw)
	}
}

// Tags that begin with aws: are reserved for AWS use; such a key is refused
// on create and TagResource, as written, and can still be removed.
func TestThinClientReservedTagPrefix(t *testing.T) {
	h := newTCHarness(t)
	env := h.mustCreate(map[string]any{"name": "base"})
	tags := "/tags/" + url.PathEscape(env["arn"].(string))
	before := h.state()
	if r := h.create("us-east-1", map[string]any{"tags": map[string]any{"aws:k": "v"}}); r.status != 400 || r.code() != "ValidationException" {
		t.Fatalf("create: %d %s", r.status, r.raw)
	}
	if r := h.call("us-east-1", "POST", tags, map[string]any{"tags": map[string]any{"aws:k": "v"}}); r.status != 400 || r.code() != "ValidationException" {
		t.Fatalf("tag: %d %s", r.status, r.raw)
	}
	if h.state() != before {
		t.Fatal("a refused tag changed state")
	}
	if r := h.call("us-east-1", "POST", tags, map[string]any{"tags": map[string]any{"AWS:k": "v", "team:aws": "v"}}); r.status != 200 {
		t.Fatalf("other spellings are accepted: %d %s", r.status, r.raw)
	}
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET tags=json_set(tags, '$."aws:old"', 'v') WHERE kind='environment'`); err != nil {
		t.Fatal(err)
	}
	if r := h.call("us-east-1", "DELETE", tags+"?tagKeys=aws%3Aold", nil); r.status != 200 {
		t.Fatalf("a stored aws: key can be removed: %d %s", r.status, r.raw)
	}
	if l := h.call("us-east-1", "GET", tags, nil); l.body["tags"].(map[string]any)["aws:old"] != nil {
		t.Fatalf("aws:old is still stored: %s", l.raw)
	}
}

func TestThinClientReplayAuthorizesStoredEnvironment(t *testing.T) {
	h := newTCHarness(t)
	input := map[string]any{"name": "tagged", "clientToken": "tagged-token", "tags": map[string]any{"key": "value"}}
	env := h.mustCreate(input)
	arn := env["arn"].(string)
	h.decisions["thinclient:TagResource "+arn] = "explicitDeny"
	before := h.state()
	if r := h.create("us-east-1", input); r.status != 403 || before != h.state() {
		t.Fatalf("denied replay: %d %s", r.status, r.raw)
	}
	delete(h.decisions, "thinclient:TagResource "+arn)
	h.decisions["thinclient:TagResource"] = "implicitDeny"
	h.decisions["thinclient:TagResource "+arn] = "allowed"
	if r := h.create("us-east-1", input); r.status != 201 || before != h.state() {
		t.Fatalf("allowed replay: %d %s", r.status, r.raw)
	}
}

func TestThinClientLegacyRegionCleanupPreservesEFSToken(t *testing.T) {
	h := newTCHarness(t)
	inject(t, h.db, "INSERT INTO aws_catalog_idempotency VALUES('efs','us-east-1','CreateFileSystem','legacy','f','a',1)")
	env := h.mustCreate(map[string]any{"name": "legacy", "clientToken": "saved"})
	id := env["id"].(string)
	inject(t, h.db, "UPDATE aws_catalog_resources SET region='ap-northeast-1', arn=replace(arn,'us-east-1','ap-northeast-1'), document=replace(document,'us-east-1','ap-northeast-1') WHERE service='workspaces-thin-client'")
	h.start()
	const region = "ap-northeast-1"
	if r := h.call(region, "GET", "/environments", nil); r.status != 200 || len(r.body["environments"].([]any)) != 1 {
		t.Fatalf("legacy list: %d %s", r.status, r.raw)
	}
	if r := h.call(region, "GET", "/environments/"+id, nil); r.status != 200 {
		t.Fatalf("legacy read: %d %s", r.status, r.raw)
	}
	if r := h.create(region, map[string]any{"name": "new"}); r.status != 400 {
		t.Fatalf("legacy create: %d %s", r.status, r.raw)
	}
	for range 2 {
		if r := h.call(region, "DELETE", "/environments/"+id+"?clientToken=cleanup", nil); r.status != 204 {
			t.Fatalf("legacy delete: %d %s", r.status, r.raw)
		}
	}
	var count int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service='efs' AND token='legacy'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("legacy EFS token count %d: %v", count, err)
	}
}

func TestThinClientConsoleOperations(t *testing.T) {
	ops := newTCHarness(t).engine.Describe()[0].Resources[0].Ops
	for kind, name := range map[string]string{string(List): "ListEnvironments", string(Read): "GetEnvironment", string(Update): "UpdateEnvironment"} {
		if ops[kind].Name != name {
			t.Errorf("console %s operation = %q, want %q", kind, ops[kind].Name, name)
		}
	}
}
