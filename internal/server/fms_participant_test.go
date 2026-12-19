package server

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// fmsTarget sends one AWS JSON 1.1 operation through the token boundary.
func (c sesDomainClient) fmsTarget(target, body string, status int) map[string]any {
	c.t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
	r.Header.Set("X-Simulator-Token", c.token)
	r.Header.Set("X-Simulator-Region", c.region)
	r.Header.Set("X-Amz-Target", target)
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	if w.Code != status {
		c.t.Fatalf("%s expected %d got %d: %s", target, status, w.Code, w.Body.String())
	}
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

// A participant with a real identity policy drives Firewall Manager through
// the server: every handler takes its IAM decision before its transaction, so
// no request waits on the store's single connection.
func TestFirewallManagerServesAParticipantIdentityAcrossARestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "fms.db")
	owner, closeStore := openSESDomainClient(t, file, "f")
	owner.fmsTarget("AWSOrganizationsV20161128.CreateOrganization", `{}`, 200)
	owner.fmsTarget("AWSShield_20160616.CreateSubscription", `{}`, 200)
	owner.fmsTarget("AWSFMS_20180101.AssociateAdminAccount", `{"AdminAccount":"000000000000"}`, 200)
	owner.call("", "PUT", "/_simulator/v1/iam/principals/auditor/policy", `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":["fms:PutPolicy","fms:GetPolicy","fms:ListPolicies","fms:ListComplianceStatus","fms:GetComplianceDetail","fms:GetAdminAccount"],"Resource":"*"},
		{"Effect":"Deny","Action":"fms:DeletePolicy","Resource":"*"}]}`, 200)
	var session struct{ AccessToken string }
	if err := json.Unmarshal(owner.call("", "POST", "/_simulator/v1/access", `{"Principal":"auditor"}`, 200), &session); err != nil || session.AccessToken == "" {
		t.Fatal("no participant token")
	}
	participant := owner
	participant.token = session.AccessToken
	const policy = `{"Policy":{"PolicyName":"edge","SecurityServicePolicyData":{"Type":"SHIELD_ADVANCED"},"ResourceType":"AWS::ElasticLoadBalancingV2::LoadBalancer","ExcludeResourceTags":false,"RemediationEnabled":true}`
	created := participant.fmsTarget("AWSFMS_20180101.PutPolicy", policy+`}`, 200)
	id := created["Policy"].(map[string]any)["PolicyId"].(string)
	// Tags need fms:TagResource, which this identity was not given.
	if got := participant.fmsTarget("AWSFMS_20180101.PutPolicy", policy+`,"TagList":[{"Key":"k","Value":"v"}]}`, 403); got["__type"] != "AccessDeniedException" {
		t.Fatalf("tagged create %v", got)
	}
	participant.fmsTarget("AWSFMS_20180101.DeletePolicy", `{"PolicyId":"`+id+`"}`, 403)
	participant.fmsTarget("AWSFMS_20180101.DisassociateAdminAccount", `{}`, 403)
	status := participant.fmsTarget("AWSFMS_20180101.ListComplianceStatus", `{"PolicyId":"`+id+`"}`, 200)["PolicyComplianceStatusList"].([]any)
	if len(status) != 1 || status[0].(map[string]any)["MemberAccount"] != "000000000000" {
		t.Fatalf("status %v", status)
	}
	participant.fmsTarget("AWSFMS_20180101.GetComplianceDetail", `{"PolicyId":"`+id+`","MemberAccount":"000000000000"}`, 200)
	if err := closeStore(); err != nil {
		t.Fatal(err)
	}
	owner, closeStore = openSESDomainClient(t, file, "f")
	defer closeStore()
	if got := owner.fmsTarget("AWSFMS_20180101.GetAdminAccount", `{}`, 200); got["AdminAccount"] != "000000000000" {
		t.Fatalf("administrator after restart %v", got)
	}
	if got := owner.fmsTarget("AWSFMS_20180101.ListPolicies", `{}`, 200)["PolicyList"].([]any); len(got) != 1 || got[0].(map[string]any)["PolicyId"] != id {
		t.Fatalf("policies after restart %v", got)
	}
	owner.fmsTarget("AWSFMS_20180101.DeletePolicy", `{"PolicyId":"`+id+`"}`, 200)
}
