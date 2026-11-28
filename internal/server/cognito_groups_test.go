package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
)

func TestCognitoGroupsVerifiedSDKPoolPolicy(t *testing.T) {
	access := localFederationFixture(t, filepath.Join(t.TempDir(), "groups.sqlite"), false)
	call := func(op string, fields map[string]any, principal, signer string, status int, code string) map[string]any {
		t.Helper()
		body := federationWireBody(t, fields)
		req := federationSignedRequest(op, body, principal, federationRegion, signer, "127.0.0.1:44001", nil)
		rec := federationAssertResponse(t, access, req, status, code)
		if rec.Body.Len() == 0 {
			return nil
		}
		var result map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	pool := func(name string) (string, string) {
		r := call("CreateUserPool", map[string]any{"PoolName": name}, "", federationService, 200, "")["UserPool"].(map[string]any)
		return r["Id"].(string), r["Arn"].(string)
	}
	id, arn := pool("primary")
	other, _ := pool("other")
	group := map[string]any{"UserPoolId": id, "GroupName": "operators"}
	sibling := map[string]any{"UserPoolId": other, "GroupName": "operators"}
	call("CreateGroup", group, "", "", 403, "UnrecognizedClientException")
	call("CreateGroup", group, "", federationService, 200, "")
	call("CreateGroup", sibling, "", federationService, 200, "")
	federationFixtureIAM(t, access, "group-reader", []string{"cognito-idp:GetGroup", "cognito-idp:ListGroups"}, arn)
	call("GetGroup", group, "group-reader", federationService, 200, "")
	call("ListGroups", map[string]any{"UserPoolId": id}, "group-reader", federationService, 200, "")
	call("GetGroup", sibling, "group-reader", federationService, 403, "AccessDeniedException")
	call("DeleteGroup", group, "group-reader", federationService, 403, "AccessDeniedException")
	federationFixtureIAM(t, access, "group-reader", []string{"cognito-idp:DeleteGroup"}, arn)
	call("ListGroups", map[string]any{"UserPoolId": id}, "group-reader", federationService, 403, "AccessDeniedException")
	call("DeleteGroup", group, "group-reader", federationService, http.StatusOK, "")
	call("GetGroup", group, "", federationService, 400, "ResourceNotFoundException")
	call("GetGroup", sibling, "", federationService, 200, "")
}
