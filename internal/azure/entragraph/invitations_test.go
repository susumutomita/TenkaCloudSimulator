package entragraph

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

const invitePermission = "09850681-111b-4a89-9bed-3f2cae46d706"

// inviter is a client that has User.Invite.All in addition to reading applications.
func inviter(c operator) (sp string, issue func() string) {
	sp, issue = c.newClient(readApplications)
	c.consent(sp, invitePermission, 201)
	return sp, issue
}

func invitationBody(address string) map[string]any {
	return map[string]any{"invitedUserEmailAddress": address, "inviteRedirectUrl": "https://shop.example/welcome"}
}

// https://learn.microsoft.com/graph/api/invitation-post
func TestGraphInviteWithoutItsPermissionOrAValidTokenIsRefused(t *testing.T) {
	d, admin := New()
	now := time.Now()
	d.now = func() time.Time { return now }
	c := operator{t, d, admin}
	sp, issue := c.newClient(readApplications)
	body := invitationBody("user-" + d.user + "@tenant-" + d.TenantID + ".entra.invalid")
	const path = "/v1.0/invitations"
	old := issue()
	c.call("", "POST", path, body, 401)
	c.call(old, "POST", path, body, 403)
	c.consent(sp, UserReadAll, 201)
	c.call(issue(), "POST", path, body, 403)
	_, write := c.newClient(writeApplications)
	c.call(write(), "POST", path, body, 403)
	c.consent(sp, invitePermission, 201)
	c.consent(sp, invitePermission, 409)
	c.call(old, "POST", path, body, 403)
	token := issue()
	c.call(token, "POST", path, body, 400)
	// The operator is not a client of this operation, as for user lookups.
	c.call(admin, "POST", path, body, 404)
	c.call(token, "GET", path, nil, 404)
	other, _ := New()
	operator{t, other, ""}.call(token, "POST", path, body, 401)
	grants := c.call(token, "GET", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", nil, 200)["value"].([]any)
	if len(grants) != 3 {
		t.Fatal("grants", grants)
	}
	listed := grants[2].(map[string]any)
	if listed["appRoleId"] != invitePermission || listed["resourceId"] != d.GraphID || listed["principalId"] != sp {
		t.Fatal("the invite grant is not listed", listed)
	}
	now = now.Add(tokenLifetime)
	c.call(token, "POST", path, body, 401)
}

func TestGraphInviteGrantNeedsABasePermissionAndDoesNotAllowUserReads(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	app := c.call(admin, "POST", "/v1.0/applications", map[string]string{"displayName": "Door"}, 201)
	bare := c.call(admin, "POST", "/v1.0/servicePrincipals", map[string]any{"appId": app["appId"]}, 201)["id"].(string)
	c.consent(bare, invitePermission, 409)
	_, issue := inviter(c)
	c.call(issue(), "GET", "/v1.0/users", nil, 403)
}

func TestGraphInviteRefusesEveryAddressInGraphFormAndChangesNothing(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	_, issue := inviter(c)
	token := issue()
	address := "user-" + d.user + "@tenant-" + d.TenantID + ".entra.invalid"
	domain := "tenant-" + d.TenantID + ".entra.invalid"
	before := len(d.apps)
	// The forms that existing client programs match.
	objectID := regexp.MustCompile(`object ID:\s*([0-9a-f-]{36})`)
	const verified = "verified domain of this directory"
	refusal := func(address string) (string, string) {
		t.Helper()
		e := c.call(token, "POST", "/v1.0/invitations", invitationBody(address), 400)["error"].(map[string]any)
		return e["code"].(string), e["message"].(string)
	}
	for _, existing := range []string{address, strings.ToUpper(address)} {
		code, message := refusal(existing)
		if m := objectID.FindStringSubmatch(message); code != "BadRequest" || m == nil || m[1] != d.user || strings.Contains(message, verified) {
			t.Fatal("existing user", code, message)
		}
	}
	for _, unknown := range []string{"nobody@" + domain, "nobody@" + strings.ToUpper(domain)} {
		code, message := refusal(unknown)
		if code != "BadRequest" || !strings.Contains(message, verified) || objectID.MatchString(message) {
			t.Fatal("verified domain", code, message)
		}
	}
	for _, external := range []string{"rose@example.com", "rose@sub." + domain, "user-" + d.user + "@example.com", "first.o'neil_@example.com"} {
		code, message := refusal(external)
		if code != "Request_BadRequest" || !strings.Contains(message, "cannot create guest users or send invitation mail") || strings.Contains(message, verified) || objectID.MatchString(message) {
			t.Fatal("external address", code, message)
		}
	}
	listed := c.call(admin, "GET", "/v1.0/applications", nil, 200)["value"].([]any)
	if len(d.apps) != before || len(listed) != before {
		t.Fatal("a refused invitation changed the directory")
	}
}

func TestGraphInviteBodyIsCheckedBeforeTheAddressIsAnswered(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	_, issue := inviter(c)
	token := issue()
	address := "user-" + d.user + "@tenant-" + d.TenantID + ".entra.invalid"
	const path = "/v1.0/invitations"
	answer := func(input any) (string, string) {
		t.Helper()
		e := c.call(token, "POST", path, input, 400)["error"].(map[string]any)
		return e["code"].(string), e["message"].(string)
	}
	with := func(name string, value any) map[string]any {
		body := invitationBody(address)
		body[name] = value
		return body
	}
	// Every documented member that has no effect here is accepted.
	full := with("invitedUserDisplayName", "Rose")
	full["invitedUserType"] = "Guest"
	full["sendInvitationMessage"] = true
	full["resetRedemption"] = false
	full["invitedUserMessageInfo"] = map[string]any{"messageLanguage": nil, "customizedMessageBody": "Welcome.\nSee you soon."}
	for _, accepted := range []any{full, with("sendInvitationMessage", false), with("invitedUserType", "Member"), with("inviteRedirectUrl", "http://localhost:5173/?next=%2Fhome")} {
		if code, _ := answer(accepted); code != "BadRequest" {
			t.Fatal("a documented body was refused", accepted)
		}
	}
	refused := func(input any, member string) {
		t.Helper()
		code, message := answer(input)
		if code != "Request_BadRequest" || !strings.Contains(message, member) || strings.Contains(message, d.user) {
			t.Fatalf("%v: %s %s", input, code, message)
		}
	}
	for name, values := range map[string][]any{
		"invitedUserEmailAddress": {nil, 7, "", " ", "no-at-sign", "@example.com", "a@", "a@b@example.com", "a@localhost", "a@exa mple.com", "a b@example.com", ".a@example.com", "a.@example.com", "-a@example.com", "a-@example.com", "a+b@example.com", "a#b@example.com", `a"b@example.com`, "a\\b@example.com", "a\n@example.com", strings.Repeat("a", 250) + "@example.com"},
		"inviteRedirectUrl":       {nil, 7, "", "/home", "ftp://shop.example/", "https://", "https://user@shop.example/", "https://shop.example/a b", "https://shop.example/" + strings.Repeat("a", 250)},
		"invitedUserDisplayName":  {nil, 7, ""},
		"invitedUserType":         {"Owner", true},
		"sendInvitationMessage":   {"true", 1, nil},
		"resetRedemption":         {true, "false"},
		"invitedUserMessageInfo":  {nil, "text", map[string]any{"ccRecipients": []any{}}, map[string]any{"subject": "Welcome"}, map[string]any{"messageLanguage": 7}},
	} {
		for _, value := range values {
			refused(with(name, value), name)
		}
	}
	for _, name := range []string{"invitedUser", "status", "inviteRedeemUrl", "InvitedUserEmailAddress"} {
		refused(with(name, "x"), name)
	}
	for _, missing := range []string{"invitedUserEmailAddress", "inviteRedirectUrl"} {
		body := invitationBody(address)
		delete(body, missing)
		refused(body, missing)
	}
	for _, input := range []string{"", "[]", "null", `{"invitedUserEmailAddress":"a@example.com","invitedUserEmailAddress":"a@example.com"}`,
		`{"invitedUserEmailAddress":"a@example.com","inviteRedirectUrl":"https://shop.example/"}{}`,
		`{"invitedUserEmailAddress":"a@example.com","invitedUserMessageInfo":{"messageLanguage":"en","messageLanguage":"en"}}`} {
		if code, message := answer(input); code != "Request_BadRequest" || strings.Contains(message, d.user) {
			t.Fatal(input, code, message)
		}
	}
	large := invitationBody(address)
	large["invitedUserMessageInfo"] = map[string]any{"customizedMessageBody": strings.Repeat("a", 16<<10)}
	answer(large)
	// The same body is answered without a query and as JSON only.
	e := c.call(token, "POST", path+"?$select=id", invitationBody(address), 400)["error"].(map[string]any)
	if e["code"] != "Request_BadRequest" || strings.Contains(e["message"].(string), d.user) {
		t.Fatal("a query was accepted", e)
	}
	raw, _ := json.Marshal(invitationBody(address))
	for _, media := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
		r := httptest.NewRequest("POST", path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", media)
		w := httptest.NewRecorder()
		d.ServeHTTP(w, r)
		if w.Code != 400 || strings.Contains(w.Body.String(), d.user) {
			t.Fatal("a body that is not declared as JSON was accepted", media, w.Code)
		}
	}
}
