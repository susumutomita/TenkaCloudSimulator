package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// An application that lets people start with their own address invites first,
// takes the object ID from the refusal and then assigns that user.
func TestEntraGraphInvitationOfTheMemberLeadsToAnAssignment(t *testing.T) {
	x := startSignInRun(t)
	file := filepath.Join(filepath.Dir(x.dir), "inviter.json")
	if err := runEntraGraph(t.Context(), []string{"register-application", "--directory", x.dir, "--display-name", "Inviter", "--output", file,
		"--permission", "Application.ReadWrite.All", "--tenant-id", x.reg.tenant, "--assignment-permission", "AppRoleAssignment.ReadWrite.All",
		"--user-permission", "User.Invite.All", "--user-permission", "User.Read.All"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	var client struct{ ClientID, ClientSecret string }
	raw, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(raw, &client) != nil {
		t.Fatal("registration")
	}
	token := x.graph("POST", "/"+x.reg.tenant+"/oauth2/v2.0/token", "", url.Values{"client_id": {client.ClientID}, "client_secret": {client.ClientSecret},
		"scope": {"https://graph.microsoft.com/.default"}, "grant_type": {"client_credentials"}}, 200)["access_token"].(string)

	r, err := http.NewRequestWithContext(t.Context(), "POST", x.reg.endpoint+"/v1.0/invitations", strings.NewReader(
		`{"invitedUserEmailAddress":"`+x.record.Email+`","inviteRedirectUrl":"https://shop.example/","sendInvitationMessage":true}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	response, err := x.reg.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var refused struct {
		Error struct{ Code, Message string }
	}
	if response.StatusCode != 400 || json.NewDecoder(response.Body).Decode(&refused) != nil || refused.Error.Code != "BadRequest" {
		t.Fatal("invitation of the member", response.StatusCode, refused)
	}
	found := regexp.MustCompile(`object ID:\s*([0-9a-f-]{36})`).FindStringSubmatch(refused.Error.Message)
	if found == nil {
		t.Fatal("no object ID", refused.Error.Message)
	}
	user := x.graph("GET", "/v1.0/users/"+found[1], token, nil, 200)
	if user["mail"] != x.record.Email || user["id"] != x.record.Subject {
		t.Fatal("another user", user)
	}
	created := x.graph("POST", "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate", token, map[string]string{"displayName": "Shop"}, 201)
	principal := created["servicePrincipal"].(map[string]any)
	id, role := principal["id"].(string), principal["appRoles"].([]any)[0].(map[string]any)["id"].(string)
	x.graph("POST", "/v1.0/servicePrincipals/"+id+"/appRoleAssignedTo", token,
		map[string]string{"principalId": found[1], "resourceId": id, "appRoleId": role}, 201)
}

// The role IDs are those of the permission reference of Graph.
func TestEntraGraphRegisterGrantsExactlyTheNamedUserPermissions(t *testing.T) {
	const read, invite = "df021288-bdef-4463-88db-98f22de89214", "09850681-111b-4a89-9bed-3f2cae46d706"
	for _, test := range []struct{ names, roles []string }{
		{[]string{"User.Read.All"}, []string{read}}, {[]string{"User.Invite.All"}, []string{invite}},
		{[]string{"User.Read.All", "User.Invite.All"}, []string{read, invite}}, {[]string{"User.Invite.All", "User.Read.All"}, []string{invite, read}},
	} {
		base := registerTestPlan()
		plan, grants, options := base[:3:3], []any{base[2].input}, []string{"--tenant-id", registerTestTenant}
		for i, role := range test.roles {
			grant := base[2]
			grant.input = map[string]any{"principalId": registerTestSP, "resourceId": registerTestGraph, "appRoleId": role}
			plan, grants, options = append(plan, grant), append(grants, grant.input), append(options, "--user-permission", test.names[i])
		}
		plan = append(append(plan, base[3:]...), registerTestCall{"GET", base[2].path, registerTestToken, nil, 200, map[string]any{"value": grants}})
		_, _, args := registerTestFiles(t, plan)
		if err := registerTestRun(t, append(args, options...)); err != nil {
			t.Errorf("%v: %v", test.names, err)
		}
	}
}

func TestEntraGraphRegisterRefusesUnsupportedUserPermissions(t *testing.T) {
	_, out, args := registerTestFiles(t, nil)
	tenant := []string{"--tenant-id", registerTestTenant}
	for _, options := range [][]string{
		{"--user-permission", "User.ReadWrite.All"},
		{"--user-permission", "User.Read.All,User.Invite.All"},
		{"--user-permission", "User.Read.All", "--user-permission", ""},
		{"--user-permission", "User.Invite.All", "--user-permission", "User.Invite.All"},
	} {
		if registerTestRun(t, slices.Concat(args, tenant, options)) == nil {
			t.Fatal("accepted", options)
		}
	}
	if registerTestRun(t, append(args[:len(args):len(args)], "--user-permission", "User.Invite.All")) == nil {
		t.Fatal("accepted a permission without the tenant ID")
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatal("refused registration left an output")
	}
}
