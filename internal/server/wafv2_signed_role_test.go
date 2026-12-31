package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A signed role session uses the web ACL of its policy, and nothing else of
// WAF. Its target is part of the signature.
func TestSignedWAFRoleIsBoundToTheWebACLOfItsPolicy(t *testing.T) {
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = aws.NewAPIGatewayStore(db.Database()); err != nil {
		t.Fatal(err)
	}
	store, err := aws.NewWAFStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	create := func(name string) aws.WAFSummary {
		t.Helper()
		acl, err := store.Create(context.Background(), "us-east-1", aws.WAFWebACL{Name: name, DefaultAction: aws.WAFAction{Allow: &aws.WAFEmpty{}},
			VisibilityConfig: aws.WAFVisibility{SampledRequestsEnabled: true, CloudWatchMetricsEnabled: true, MetricName: name}, Rules: []aws.WAFRule{}})
		if err != nil {
			t.Fatal(err)
		}
		return acl
	}
	own, other := create("own"), create("other")
	a, err := NewAccess(&aws.Gateway{Store: db, Identities: core.NewIdentities(db), WAF: store}, strings.Repeat("o", 64), false)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := a.sdk.Issue(aws.STSSessionRequest{Principal: "participant", RoleARN: "arn:aws:iam::000000000000:role/participant", RoleID: "AROA-participant", SessionName: "player", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil }, Snapshot: func(context.Context) (core.Policy, error) {
			return core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"wafv2:GetWebACL"}, Resource: core.StringList{own.ARN}}}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	request := func(operation string, acl aws.WAFSummary) *http.Request {
		input := map[string]string{"Name": acl.Name, "Scope": "REGIONAL", "Id": acl.ID}
		if operation == "DeleteWebACL" {
			input["LockToken"] = acl.LockToken
		}
		body, _ := json.Marshal(input)
		return signedJSON11Session(credentials, "wafv2", "AWSWAF_20190729."+operation, string(body))
	}
	retargeted := request("GetWebACL", own)
	retargeted.Header.Set("X-Amz-Target", "AWSWAF_20190729.DeleteWebACL")
	for _, c := range []struct {
		name    string
		request *http.Request
		status  int
		text    string
	}{
		{"own ACL", request("GetWebACL", own), 200, `"LockToken"`},
		{"other ACL", request("GetWebACL", other), 403, "AccessDeniedException"},
		{"operation outside the policy", request("DeleteWebACL", own), 403, "AccessDeniedException"},
		{"target changed after signing", retargeted, 403, "UnrecognizedClientException"},
		{"target of another service", signedJSON11Session(credentials, "wafv2", "AmazonSSM.GetParameter", `{"Name":"/x"}`), 403, "UnrecognizedClientException"},
	} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, c.request)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.text) {
			t.Fatalf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
	}
}
