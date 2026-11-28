package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

func TestCognitoGroupsSignedUnicodeWriteLimit(t *testing.T) {
	access := localFederationFixture(t, filepath.Join(t.TempDir(), "unicode.sqlite"), false)
	call := func(op, body string, status int, code string) *httptest.ResponseRecorder {
		t.Helper()
		req := federationSignedRequest(op, body, "", federationRegion, federationService, "127.0.0.1:44002", nil)
		return federationAssertResponse(t, access, req, status, code)
	}
	response := call("CreateUserPool", `{"PoolName":"groups-unicode"}`, 200, "")
	var pool struct{ UserPool struct{ Id string } }
	if err := json.Unmarshal(response.Body.Bytes(), &pool); err != nil || pool.UserPool.Id == "" {
		t.Fatal("missing test pool", err)
	}
	id := pool.UserPool.Id
	name := strings.Repeat(`\ud83c\udf3f`, 128)
	description := strings.Repeat(`\ud83c\udf31`, 2048)
	selector := fmt.Sprintf(`"UserPoolId":%q,"GroupName":"%s"`, id, name)
	body := fmt.Sprintf(`{%s,"Description":"%s"}`, selector, description)
	if len(body) <= 4096 || len(body) > 32<<10 {
		t.Fatal("incorrect test envelope")
	}
	call("CreateGroup", body, 200, "")
	call("UpdateGroup", body, 200, "")
	call("UpdateGroup", fmt.Sprintf(`{%s,"Description":"%sa"}`, selector, description), 400, "InvalidParameterException")
	w := call("GetGroup", "{"+selector+"}", 200, "")
	var actual struct {
		Group struct{ GroupName, Description string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &actual); err != nil || actual.Group.GroupName != strings.Repeat("🌿", 128) || actual.Group.Description != strings.Repeat("🌱", 2048) {
		t.Fatal("group changed after oversized field refusal", err)
	}
	for _, op := range []string{"CreateUserPool", "DescribeUserPool", "GetGroup", "ListGroups", "DeleteGroup"} {
		call(op, strings.Repeat(" ", 4096)+"{}", 403, "UnrecognizedClientException")
	}
	call("UpdateGroup", strings.Repeat(" ", 32<<10)+"{}", 403, "UnrecognizedClientException")
}
