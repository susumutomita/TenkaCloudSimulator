package entragraph

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

const invitePermission = "09850681-111b-4a89-9bed-3f2cae46d706"

// inviter is a client that has User.Invite.All in addition to reading applications.
func inviter(c operator) (sp string, issue func() string) {
	sp, issue = c.newClient(readApplications)
	c.consent(sp, invitePermission, 201)
	return sp, issue
}

// invite sends an invitation that is refused, and returns the refusal.
func (c operator) invite(token string, input any) refusedInvitation {
	c.t.Helper()
	e := c.call(token, "POST", "/v1.0/invitations", input, 400)["error"].(map[string]any)
	return refusedInvitation{e["code"].(string), e["message"].(string)}
}

type refusedInvitation struct{ code, message string }

// The answers to a valid request, as the guide has them.
func (c operator) existing() refusedInvitation {
	return refusedInvitation{"BadRequest", "The invited user already exists in the directory as object ID: " + c.d.user + ". They can use that account to sign in to shared apps and resources."}
}

var (
	verifiedDomain = refusedInvitation{"BadRequest", "This user cannot be invited because the domain of the user's email address is a verified domain of this directory."}
	noGuest        = refusedInvitation{"Request_BadRequest", "This directory cannot create guest users or send invitation mail. No invitation was created."}
)

// grantIDs returns the role of each listed permission by its ID.
func grantIDs(t *testing.T, list any) map[string]string {
	t.Helper()
	roles := map[string]string{}
	for _, one := range list.([]any) {
		row := one.(map[string]any)
		id, _ := row["id"].(string)
		if _, twice := roles[id]; len(id) != 36 || twice {
			t.Fatalf("the ID %q in %v", id, list)
		}
		roles[id] = row["appRoleId"].(string)
	}
	return roles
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
	body := invitationBody("user-" + d.user + "@" + entraclaims.SyntheticDomain(d.TenantID))
	const path = "/v1.0/invitations"
	old := issue()
	c.call("", "POST", path, body, 401)
	c.call(old, "POST", path, body, 403)
	c.consent(sp, UserReadAll, 201)
	c.call(issue(), "POST", path, body, 403)
	_, write := c.newClient(writeApplications)
	c.call(write(), "POST", path, body, 403)
	created := c.consent(sp, invitePermission, 201)
	c.consent(sp, invitePermission, 409)
	c.call(old, "POST", path, body, 403)
	token := issue()
	if got := c.invite(token, body); got != c.existing() {
		t.Fatal("the member", got)
	}
	// The operator is not a client of this operation, as for user lookups.
	c.call(admin, "POST", path, body, 404)
	c.call(token, "GET", path, nil, 404)
	other, _ := New()
	operator{t, other, ""}.call(token, "POST", path, body, 401)
	grants := c.call(token, "GET", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", nil, 200)["value"].([]any)
	if len(grantIDs(t, grants)) != 3 || !reflect.DeepEqual(grants[2], any(created)) {
		t.Fatal("grants", grants, "created", created)
	}
	now = now.Add(tokenLifetime)
	c.call(token, "POST", path, body, 401)
}

func TestGraphListsEachPermissionOfAClientUnderItsOwnID(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	sp, _ := c.newClient(writeApplications)
	list := func() map[string]string {
		return grantIDs(t, c.call(admin, "GET", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", nil, 200)["value"])
	}
	want := list()
	for _, role := range []string{AppRoleAssignmentReadWriteAll, invitePermission, UserReadAll, OrganizationReadAll, PolicyReadAll} {
		want[c.consent(sp, role, 201)["id"].(string)] = role
		if got := list(); !maps.Equal(got, want) {
			t.Fatalf("listed %v, granted %v", got, want)
		}
	}
	if len(want) != 6 {
		t.Fatal("permissions", want)
	}
}

func TestGraphInviteGrantNeedsABasePermission(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	app := c.call(admin, "POST", "/v1.0/applications", map[string]string{"displayName": "Door"}, 201)
	bare := c.call(admin, "POST", "/v1.0/servicePrincipals", map[string]any{"appId": app["appId"]}, 201)["id"].(string)
	c.consent(bare, invitePermission, 409)
}

func TestGraphInvitePermissionAndTheOtherPermissionsDoNotReplaceEachOther(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	sp, issue := inviter(c)
	token, user := issue(), "/v1.0/users/"+d.user
	for _, path := range []string{"/v1.0/users", user, user + "/appRoleAssignments", "/v1.0/organization?$select=verifiedDomains", "/v1.0/organization/" + d.TenantID, "/v1.0/" + policiesPath} {
		c.call(token, "GET", path, nil, 403)
	}
	c.call(token, "POST", instantiatePath, map[string]string{"displayName": "Door"}, 403)
	body := invitationBody("user-" + d.user + "@" + entraclaims.SyntheticDomain(d.TenantID))
	for _, other := range []string{UserReadAll, OrganizationReadAll, AppRoleAssignmentReadWriteAll, PolicyReadAll, PolicyReadWriteApplicationConfiguration} {
		principal, issue := c.newClient(readApplications)
		c.consent(principal, other, 201)
		c.call(issue(), "POST", "/v1.0/invitations", body, 403)
	}
	if got := c.invite(token, body); got != c.existing() {
		t.Fatal("the member", got)
	}
	for object, app := range d.apps {
		if app.principal == sp {
			c.call(admin, "DELETE", "/v1.0/applications/"+object, nil, 204)
		}
	}
	c.call(token, "POST", "/v1.0/invitations", body, 401)
}

func TestGraphInviteRefusesEveryAddressInGraphFormAndChangesNothing(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	sp, issue := inviter(c)
	token := issue()
	address := "user-" + d.user + "@" + entraclaims.SyntheticDomain(d.TenantID)
	domain := entraclaims.SyntheticDomain(d.TenantID)
	reader, read := c.newClient(readApplications)
	c.consent(reader, UserReadAll, 201)
	watch := read()
	state := func() []any {
		var all []any
		for path, auth := range map[string]string{"/v1.0/users": watch, "/v1.0/applications": admin, "/v1.0/servicePrincipals/" + sp + "/appRoleAssignments": admin} {
			all = append(all, map[string]any{path: c.call(auth, "GET", path, nil, 200)})
		}
		slices.SortFunc(all, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		return all
	}
	before := state()
	unchanged := func(address string) {
		t.Helper()
		if after := state(); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s changed the directory\n from %v\n to %v", address, before, after)
		}
	}
	for want, addresses := range map[refusedInvitation][]string{
		c.existing():   {address, strings.ToUpper(address)},
		verifiedDomain: {"nobody@" + domain, "nobody@" + strings.ToUpper(domain), "no-bo.dy@" + domain},
		noGuest:        {"rose@example.com", "rose@sub." + domain, "user-" + d.user + "@example.com", "first.o'neil_@example.com", "_a@example.com", "a@example.com", "ab@" + longDomain(253), strings.Repeat("a", 244) + "@example.com"},
	} {
		for _, address := range addresses {
			if got := c.invite(token, invitationBody(address)); got != want {
				t.Fatalf("%s: %q, want %q", address, got, want)
			}
			unchanged(address)
		}
	}
}

// longDomain has labels of the greatest length and the given total length.
func longDomain(size int) string {
	return strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", size-3*64)
}

func TestGraphInviteBodyIsCheckedBeforeTheAddressIsAnswered(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	_, issue := inviter(c)
	token := issue()
	address := "user-" + d.user + "@" + entraclaims.SyntheticDomain(d.TenantID)
	const path = "/v1.0/invitations"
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
	for _, accepted := range []any{full, with("sendInvitationMessage", false), with("invitedUserType", "Member"),
		with("inviteRedirectUrl", "http://localhost:5173/?next=%2Fhome"), with("inviteRedirectUrl", "https://shop.example/"+strings.Repeat("a", 235)),
		with("invitedUserDisplayName", "庭"), with("invitedUserDisplayName", strings.Repeat("庭", 256)),
		with("invitedUserMessageInfo", map[string]any{}), with("invitedUserMessageInfo", map[string]any{"customizedMessageBody": nil}),
		with("invitedUserMessageInfo", map[string]any{"customizedMessageBody": ""}), with("invitedUserMessageInfo", map[string]any{"messageLanguage": "no such language"})} {
		if got := c.invite(token, accepted); got != c.existing() {
			t.Fatal("a documented body was refused", accepted, got)
		}
	}
	refused := func(input any, member string) {
		t.Helper()
		got := c.invite(token, input)
		if got.code != "Request_BadRequest" || !strings.Contains(got.message, member) || strings.Contains(got.message, d.user) {
			t.Fatalf("%v: %q", input, got)
		}
	}
	// Graph does not permit these characters anywhere in the name.
	for _, barred := range "~!#$%^&*()+=[]{}\\/|;:\"<>?, @" {
		for _, name := range []string{"%sa", "a%sa", "a%s"} {
			refused(invitationBody(fmt.Sprintf(name, string(barred))+"@"+entraclaims.SyntheticDomain(d.TenantID)), "invitedUserEmailAddress")
		}
	}
	for name, values := range map[string][]any{
		"invitedUserEmailAddress": {nil, 7, "", " ", "no-at-sign", "@example.com", "a@", "a@b@example.com", "a@localhost", "a@exa mple.com", "a b@example.com", ".a@example.com", "a.@example.com", "-a@example.com", "a-@example.com", "a+b@example.com", "a#b@example.com", `a"b@example.com`, "a\\b@example.com", "a\n@example.com", strings.Repeat("a", 245) + "@example.com", "a@" + longDomain(254), "a@" + strings.Repeat("a", 64) + ".example.com", "a@例え.example.com"},
		"inviteRedirectUrl":       {nil, 7, "", "/home", "ftp://shop.example/", "https://", "https://user@shop.example/", "https://shop.example/a b", "https://shop.example/" + strings.Repeat("a", 236)},
		"invitedUserDisplayName":  {nil, 7, "", " ", "Rose\tSmith", strings.Repeat("庭", 257)},
		"invitedUserType":         {"Owner", "guest", "", true, nil},
		"sendInvitationMessage":   {"true", 1, nil},
		"resetRedemption":         {true, "false", nil},
		"invitedUserMessageInfo":  {nil, "text", map[string]any{"ccRecipients": []any{}}, map[string]any{"subject": "Welcome"}, map[string]any{"messageLanguage": 7}, map[string]any{"customizedMessageBody": 7}},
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
	member := `"invitedUserEmailAddress":"` + address + `"`
	valid := member + `,"inviteRedirectUrl":"https://shop.example/"`
	long := func(size int) string {
		body := "{" + valid + `,"invitedUserMessageInfo":{"customizedMessageBody":"` + `"}}`
		return strings.Replace(body, `Body":"`, `Body":"`+strings.Repeat("a", size-len(body)), 1)
	}
	for _, input := range []string{"{" + valid + "}", "{" + valid + `,"invitedUserMessageInfo":{"messageLanguage":"en"}}`, long(16 << 10)} {
		if got := c.invite(token, input); got != c.existing() {
			t.Fatalf("%.200s: %q", input, got)
		}
	}
	// A decoder would replace the byte that is not UTF-8 without an error.
	for _, input := range []string{"", "[]", "null", "{" + member + "," + valid + "}", "{" + valid + "}{}", "{" + valid + `,"invitedUserDisplayName":"R` + "\xff" + `se"}`,
		"{" + valid + `,"invitedUserMessageInfo":{"messageLanguage":"en","messageLanguage":"en"}}`, long(16<<10 + 1)} {
		if got := c.invite(token, input); got.code != "Request_BadRequest" || strings.Contains(got.message, d.user) {
			t.Fatalf("%.200s: %q", input, got)
		}
	}
	// The same body is answered without a query only.
	e := c.call(token, "POST", path+"?$select=id", invitationBody(address), 400)["error"].(map[string]any)
	if e["code"] != "Request_BadRequest" || strings.Contains(e["message"].(string), d.user) {
		t.Fatal("a query was accepted", e)
	}
}

// Every operation accepts a body only with the expected media type.
func TestGraphBodyNeedsOneValidContentType(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	_, issue := inviter(c)
	token := issue()
	member, _ := json.Marshal(invitationBody("user-" + d.user + "@" + entraclaims.SyntheticDomain(d.TenantID)))
	unknown := "grant_type=client_credentials&client_secret=x&client_id=" + id() + "&scope=" + graphScope
	send := func(path, token, body string, media []string) (int, string) {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header["Content-Type"] = media
		w := httptest.NewRecorder()
		d.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	check := func(media []string, valid bool) {
		t.Helper()
		if status, body := send("/v1.0/invitations", token, string(member), media); status != 400 || strings.Contains(body, d.user) != valid {
			t.Errorf("an invitation declared as %q: %d %s", media, status, body)
		}
		want := 400
		if valid {
			want = 201
		}
		if status, body := send("/v1.0/applications", admin, `{"displayName":"Garden"}`, media); status != want {
			t.Errorf("an application declared as %q: %d %s", media, status, body)
		}
		form := slices.Clone(media)
		for i := range form {
			form[i] = strings.NewReplacer("application/json", "application/x-www-form-urlencoded", "application/x-www-form-urlencoded", "application/json",
				"Application/JSON", "Application/X-WWW-Form-URLencoded").Replace(form[i])
		}
		want = 400
		if valid {
			want = 401 // The client is unknown.
		}
		if status, body := send("/"+d.TenantID+"/oauth2/v2.0/token", "", unknown, form); status != want {
			t.Errorf("a token request declared as %q: %d %s", form, status, body)
		}
	}
	for _, parameters := range []string{"", ";", " ; ", ";;charset=utf-8", "; ;charset=utf-8;", "; charset=utf-8", ";charset=utf-8", " ;\tCharset=UTF-8", `; charset="utf-8"`, `; note="a;b=\"c\", {d}"`, "; a=1; b=1"} {
		check([]string{"application/json" + parameters}, true)
		check([]string{"Application/JSON" + parameters}, true)
	}
	// The first one is the type of the other operation, with a body that is right.
	for _, media := range [][]string{{"application/x-www-form-urlencoded"}, nil, {""}, {"text/plain"}, {"application/json", "application/json"}, {"application/json", "text/plain"}, {"text/plain", "application/json"},
		{"application/json, application/json"}, {"application/json,text/plain"}, {"application/jsonp"}, {"application /json"}, {"application/ json"}, {"json"},
		{"application/json; charset"}, {"application/json; charset="}, {"application/json; =utf-8"}, {"application/json; charset =utf-8"}, {"application/json; charset= utf-8"},
		{"application/json; foo={bar}"}, {"application/json; charset=utf 8"}, {`application/json; charset="utf-8`}, {`application/json; charset="utf-8"x`}, {`application/json; charset="\"`},
		{"application/json charset=utf-8"}, {"application/json; a=1; A=1"}, {`application/json; a="1";; a=1`}} {
		check(media, false)
	}
}

// The same JSON is accepted or refused by its declared type alone.
func TestGraphRejectsJSONDeclaredAsForm(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	app := c.enterprise(admin, "Garden")
	principal := "/v1.0/servicePrincipals/" + app.principal
	encoded, _ := json.Marshal(map[string]any{"displayName": "ID", "isOrganizationDefault": false, "definition": []string{
		`{"ClaimsMappingPolicy":{"Version":1,"IncludeBasicClaimSet":"true","ClaimsSchema":[{"Source":"user","ID":"objectid","SamlClaimType":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/nameidentifier"}]}}`}})
	policy := string(encoded)
	reference := `{"@odata.id":"` + policyURI + c.call(admin, "POST", "/v1.0/"+policiesPath, policy, 201)["id"].(string) + `"}`
	for _, request := range []struct {
		method, path, body string
		status             int
	}{
		{"POST", "/v1.0/applications", `{"displayName":"Shop"}`, 201},
		{"PATCH", "/v1.0/applications/" + app.object, `{"displayName":"Shop"}`, 204},
		{"POST", instantiatePath, `{"displayName":"Shop"}`, 201},
		{"PATCH", principal, `{"preferredSingleSignOnMode":"saml"}`, 204},
		{"POST", principal + "/addTokenSigningCertificate", `{"displayName":"CN=Garden"}`, 200},
		{"POST", principal + "/appRoleAssignedTo", `{"principalId":"` + d.user + `","resourceId":"` + app.principal + `","appRoleId":"` + app.role + `"}`, 201},
		{"POST", "/v1.0/" + policiesPath, policy, 201},
		{"POST", principal + "/claimsMappingPolicies/$ref", reference, 204},
	} {
		for _, declared := range []struct {
			media  string
			status int
		}{{"application/x-www-form-urlencoded", 400}, {"application/json", request.status}} {
			r := httptest.NewRequest(request.method, request.path, strings.NewReader(request.body))
			r.Header.Set("Authorization", "Bearer "+admin)
			r.Header.Set("Content-Type", declared.media)
			w := httptest.NewRecorder()
			d.ServeHTTP(w, r)
			if w.Code != declared.status {
				t.Errorf("%s %s declared as %s: %d %s", request.method, request.path, declared.media, w.Code, w.Body)
			}
		}
	}
}
