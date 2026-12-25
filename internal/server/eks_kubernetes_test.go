package server

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Only a token that a local role signed for the cluster opens its Kubernetes
// API, and that token opens nothing else.
func TestEKSTokenOpensOneCluster(t *testing.T) {
	native, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeState() }()
	operator := strings.Repeat("k", 64)
	access, err := NewAccess(native, operator, false)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(access)
	defer srv.Close()
	role, err := access.sdk.Issue(aws.STSSessionRequest{Principal: "dev", RoleARN: "arn:aws:iam::000000000000:role/dev", RoleID: "AROA-dev", SessionName: "drill", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil }, Snapshot: func(context.Context) (core.Policy, error) { return core.Policy{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	// token signs what `aws eks get-token` signs, with the query that change makes of it.
	token := func(id, secret, session, cluster, host string, age time.Duration, change func(string) string) string {
		now := time.Now().UTC().Add(-age).Format("20060102T150405Z")
		scope := now[:8] + "/us-east-1/sts/aws4_request"
		query := "Action=GetCallerIdentity&Version=2011-06-15&X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + url.QueryEscape(id+"/"+scope) + "&X-Amz-Date=" + now + "&X-Amz-Expires=60"
		if session != "" {
			query += "&X-Amz-Security-Token=" + session
		}
		query += "&X-Amz-SignedHeaders=host%3Bx-k8s-aws-id"
		if change != nil {
			query = change(query)
		}
		signature := signCanonical(secret, now, scope, "GET\n/\n"+query+"\nhost:"+host+"\nx-k8s-aws-id:"+cluster+"\n\nhost;x-k8s-aws-id\n")
		return "Bearer k8s-aws-v1." + base64.RawURLEncoding.EncodeToString([]byte("https://"+host+"/?"+query+"&X-Amz-Signature="+signature))
	}
	const host = "sts.us-east-1.amazonaws.com"
	valid := token(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "c", host, 14*time.Minute, nil)
	for name, c := range map[string]struct {
		header string
		opens  bool
	}{
		"valid":           {valid, true},
		"host of request": {token(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "c", "example.com", 0, nil), true},
		"other cluster":   {token(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "d", host, 0, nil), false},
		"other host":      {token(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "c", "sts.example.com", 0, nil), false},
		"too old":         {token(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "c", host, 16*time.Minute, nil), false},
		"no session":      {token(role.AccessKeyID, role.SecretAccessKey, "", "c", host, 0, nil), false},
		"other action":    {token(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "c", host, 0, func(q string) string { return strings.Replace(q, "GetCallerIdentity", "GetSessionToken", 1) }), false},
		"added parameter": {token(role.AccessKeyID, role.SecretAccessKey, role.SessionToken, "c", host, 0, func(q string) string { return strings.Replace(q, "&Version", "&Extra=1&Version", 1) }), false},
		"unknown key":     {token("TCSIMASIA0", role.SecretAccessKey, role.SessionToken, "c", host, 0, nil), false},
		"none":            {"", false},
	} {
		r := httptest.NewRequest("GET", "/_eks/us-east-1/c/version", nil)
		r.Header.Set("Authorization", c.header)
		if _, _, err := access.sdk.AuthenticateKubernetes(r); (err == nil) != c.opens {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The simulator token, a token for a cluster that is not there and a request
	// that names another service all end at the Kubernetes API.
	for _, headers := range []map[string]string{nil, {"X-Simulator-Token": operator}, {"Authorization": "Bearer " + operator},
		{"Authorization": valid}, {"Authorization": valid, "X-Amz-Target": "AmazonSSM.DescribeParameters"}, {"Authorization": valid, "X-Simulator-Service": "sts"}} {
		if answer := string(status(t, srv, "POST", "/_eks/us-east-1/c/api/v1/namespaces", "{}", 401, headers)); !strings.Contains(answer, `"kind":"Status"`) {
			t.Fatal(headers, answer)
		}
	}
	status(t, srv, "GET", "/", "", 401, map[string]string{"Authorization": valid})
}
