package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// The server composition keeps the CloudTrail event history: a catalog
// request of a local identity is recorded, and looking it up needs
// cloudtrail:LookupEvents in that identity's policy.
func TestCloudTrailEventHistoryThroughTheServerWithALocalIdentity(t *testing.T) {
	s := instance(t)
	trail := func(principal, op, body string) (int, map[string]any) {
		t.Helper()
		resp, data := call(t, s, "POST", "/", body, map[string]string{
			"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "com.amazonaws.cloudtrail.v20131101.CloudTrail_20131101." + op,
			"X-Simulator-Service": "cloudtrail", "X-Simulator-Principal": principal, "User-Agent": "server-test"})
		var out map[string]any
		_ = json.Unmarshal(data, &out)
		return resp.StatusCode, out
	}
	policy := func(statements string) {
		t.Helper()
		status(t, s, "PUT", "/_simulator/v1/iam/principals/auditor/policy", `{"Version":"2012-10-17","Statement":[`+statements+`]}`, 200, nil)
	}
	names := func(out map[string]any) string {
		list := []string{}
		for _, item := range out["Events"].([]any) {
			event := item.(map[string]any)
			list = append(list, event["Username"].(string)+":"+event["EventName"].(string))
		}
		return strings.Join(list, ",")
	}
	// Implicit deny: the identity has no CloudTrail statement.
	policy(`{"Effect":"Allow","Action":"s3:ListBucket","Resource":"*"}`)
	if code, out := trail("auditor", "LookupEvents", `{}`); code != 403 || out["__type"] != "AccessDeniedException" {
		t.Fatalf("implicit deny: %d %v", code, out)
	}
	policy(`{"Effect":"Allow","Action":["cloudtrail:LookupEvents","cloudtrail:CreateTrail","cloudtrail:StartLogging","cloudtrail:GetTrailStatus"],"Resource":"*"},
		{"Effect":"Deny","Action":"cloudtrail:StartLogging","Resource":"arn:aws:cloudtrail:us-east-1:000000000000:trail/locked"}`)
	for _, name := range []string{"open", "locked"} {
		if code, out := trail("auditor", "CreateTrail", `{"Name":"`+name+`","S3BucketName":"logs"}`); code != 200 {
			t.Fatalf("create %s: %d %v", name, code, out)
		}
	}
	if code, out := trail("auditor", "StartLogging", `{"Name":"open"}`); code != 200 {
		t.Fatalf("allowed start: %d %v", code, out)
	}
	// Explicit deny on one trail ARN.
	if code, out := trail("auditor", "StartLogging", `{"Name":"locked"}`); code != 403 || out["__type"] != "AccessDeniedException" {
		t.Fatalf("explicit deny: %d %v", code, out)
	}
	if _, out := trail("auditor", "GetTrailStatus", `{"Name":"locked"}`); out["IsLogging"] != false {
		t.Fatalf("denied start changed the trail: %v", out)
	}
	if _, out := trail("auditor", "GetTrailStatus", `{"Name":"open"}`); out["IsLogging"] != true {
		t.Fatalf("allowed start: %v", out)
	}
	code, out := trail("auditor", "LookupEvents", `{"LookupAttributes":[{"AttributeKey":"Username","AttributeValue":"auditor"}]}`)
	if code != 200 || names(out) != "auditor:GetTrailStatus,auditor:GetTrailStatus,auditor:StartLogging,auditor:StartLogging,auditor:CreateTrail,auditor:CreateTrail,auditor:LookupEvents" {
		t.Fatalf("history: %d %s", code, names(out))
	}
	denied := out["Events"].([]any)[2].(map[string]any)["CloudTrailEvent"].(string)
	if !strings.Contains(denied, `"errorCode":"AccessDeniedException"`) || !strings.Contains(denied, `"principalId":"auditor"`) {
		t.Fatalf("denied event %s", denied)
	}
	// The operator's own requests are recorded under the operator identity.
	if code, out = trail("", "LookupEvents", `{"LookupAttributes":[{"AttributeKey":"Username","AttributeValue":"simulator-admin"}]}`); code != 200 || names(out) != "" {
		t.Fatalf("operator history: %d %s", code, names(out))
	}
	if code, out = trail("", "LookupEvents", `{"LookupAttributes":[{"AttributeKey":"Username","AttributeValue":"simulator-admin"}]}`); code != 200 || names(out) != "simulator-admin:LookupEvents" {
		t.Fatalf("operator history: %d %s", code, names(out))
	}
}
