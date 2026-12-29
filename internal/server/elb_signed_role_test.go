package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A signed role session and the operator use the load balancer API. The policy
// of the role decides each operation of its session.
func TestSignedELBRoleIsBoundToItsPolicy(t *testing.T) {
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := aws.NewELBStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	operator := strings.Repeat("o", 64)
	a, err := NewAccess(&aws.Gateway{Store: db, Identities: core.NewIdentities(db), ELB: store}, operator, false)
	if err != nil {
		t.Fatal(err)
	}
	role, err := a.sdk.Issue(aws.STSSessionRequest{Principal: "participant", RoleARN: "arn:aws:iam::000000000000:role/participant", RoleID: "AROA-participant", SessionName: "player", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil }, Snapshot: func(context.Context) (core.Policy, error) {
			return core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"elasticloadbalancing:DescribeLoadBalancers"}, Resource: core.StringList{"*"}}}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	request := func(key, secret, token, action string) *http.Request {
		body := "Action=" + action + "&Version=2015-12-01"
		r := httptest.NewRequest("POST", "http://127.0.0.1:4566/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		return signSDKRequest(r, body, key, secret, token, "elasticloadbalancing")
	}
	player := func(action string) *http.Request {
		return request(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, action)
	}
	changed := player("DescribeLoadBalancers")
	changed.Body = io.NopCloser(strings.NewReader("Action=DescribeTargetGroups&Version=2015-12-01"))
	for _, c := range []struct {
		name    string
		request *http.Request
		status  int
		text    string
	}{
		{"allowed", player("DescribeLoadBalancers"), 200, "DescribeLoadBalancersResult"},
		{"outside the policy", player("DescribeTargetGroups"), 403, "<Code>AccessDenied</Code>"},
		{"body changed after signing", changed, 403, "InvalidClientTokenId"},
		{"operator", request("TCSIMOPERATOR", operator, "", "DescribeTargetGroups"), 200, "DescribeTargetGroupsResult"},
	} {
		w := httptest.NewRecorder()
		a.ServeHTTP(w, c.request)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.text) {
			t.Fatalf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
	}
}
