package aws

import (
	"context"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestIAMTrainingRevocationRoundTrip(t *testing.T) {
	const (
		user   = "training-operator"
		key    = "TRAINING-FIRST"
		second = "TRAINING-SECOND"
		other  = "TRAINING-OTHER"
	)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "training.db")
	open := func(path string) (*core.Store, *Gateway) {
		t.Helper()
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		roles, err := NewIAMRoleStore(store.Database())
		if err != nil {
			t.Fatal(err)
		}
		if err := roles.SeedTrainingKeys(ctx, nil); err != nil {
			t.Fatal(err)
		}
		return store, &Gateway{Store: store, Roles: roles, Identities: core.NewIdentities(store), IAMTrainingKeysEnabled: true}
	}
	call := func(g *Gateway, principal, auth, action string, args url.Values, status int, want string) string {
		t.Helper()
		args.Set("Action", action)
		args.Set("Version", "2010-05-08")
		r := httptest.NewRequest("POST", "/", strings.NewReader(args.Encode()))
		r.Header.Set("X-Simulator-Service", "iam")
		r.Header.Set("X-Simulator-Principal", principal)
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != status || !strings.Contains(body, want) || strings.Contains(body, "SecretAccessKey") {
			t.Fatalf("%s: got %d %s; want %d containing %q", action, w.Code, body, status, want)
		}
		return body
	}
	list := func(g *Gateway, name, want string) string {
		t.Helper()
		return call(g, "", "", "ListAccessKeys", url.Values{"UserName": {name}}, 200, want)
	}
	change := func(g *Gateway, name, id, state string, status int, want string) {
		t.Helper()
		call(g, "", "", "UpdateAccessKey", url.Values{"UserName": {name}, "AccessKeyId": {id}, "Status": {state}}, status, want)
	}

	first, g := open(path)
	g.IAMTrainingKeysEnabled = false
	call(g, "", "", "ListAccessKeys", url.Values{"UserName": {user}}, 501, "NotImplemented")
	g.IAMTrainingKeysEnabled = true
	seeds := []IAMTrainingKeySeed{{user, key}, {user, second}, {"another-user", other}}
	call(g, "", "", "ListAccessKeys", url.Values{"UserName": {user}}, 404, "NoSuchEntity")
	if err := g.Roles.SeedTrainingKeys(ctx, seeds); err != nil {
		t.Fatal(err)
	}
	call(g, "", "", "ListUsers", url.Values{"MaxItems": {"1"}}, 200, "<Marker>another-user</Marker>")
	call(g, "", "", "ListUsers", url.Values{"Marker": {"another-user"}}, 200, "<UserName>"+user+"</UserName>")
	call(g, "unprivileged", "", "ListUsers", url.Values{}, 403, "AccessDenied")
	body := list(g, user, "<Status>Active</Status>")
	if strings.Contains(body, other) {
		t.Fatal("another user's metadata was returned")
	}
	firstPage := call(g, "", "", "ListAccessKeys", url.Values{"UserName": {user}, "MaxItems": {"1"}}, 200, "<Marker>"+key+"</Marker>")
	if strings.Contains(firstPage, second) {
		t.Fatal("pagination ignored")
	}
	call(g, "", "", "ListAccessKeys", url.Values{"UserName": {user}, "Marker": {key}}, 200, second)
	call(g, "", "", "ListAccessKeys", url.Values{"UserName": {user}, "Marker": {other}}, 400, "ValidationError")
	call(g, "unprivileged", "", "ListAccessKeys", url.Values{"UserName": {user}}, 403, "AccessDenied")
	call(g, "unprivileged", "", "UpdateAccessKey", url.Values{"UserName": {user}, "AccessKeyId": {key}, "Status": {"Inactive"}}, 403, "AccessDenied")
	call(g, "", "AWS4-HMAC-SHA256 Credential="+key+"/20261215/us-east-1/iam/aws4_request", "ListAccessKeys", url.Values{"UserName": {user}}, 403, "AccessDenied")
	change(g, user, other, "Inactive", 404, "NoSuchEntity")
	change(g, user, key, "Active", 400, "ValidationError")
	change(g, user, key, "Inactive", 200, "UpdateAccessKeyResponse")
	change(g, user, key, "Inactive", 200, "UpdateAccessKeyResponse")
	list(g, user, "<AccessKeyId>"+key+"</AccessKeyId><Status>Inactive</Status>")
	list(g, user, "<AccessKeyId>"+second+"</AccessKeyId><Status>Active</Status>")
	list(g, "another-user", "<Status>Active</Status>")
	if err := g.Roles.SeedTrainingKeys(ctx, []IAMTrainingKeySeed{{"transient", "TRAINING-TRANSIENT"}, {"another-user", key}}); err == nil {
		t.Fatal("conflicting ID import succeeded")
	}
	call(g, "", "", "ListAccessKeys", url.Values{"UserName": {"transient"}}, 404, "NoSuchEntity")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, recovered := open(path)
	defer restarted.Close()
	if err := recovered.Roles.SeedTrainingKeys(ctx, seeds); err != nil {
		t.Fatal(err)
	}
	list(recovered, user, "<AccessKeyId>"+key+"</AccessKeyId><Status>Inactive</Status>")
	isolated, empty := open(filepath.Join(t.TempDir(), "separate.db"))
	defer isolated.Close()
	call(empty, "", "", "ListAccessKeys", url.Values{"UserName": {user}}, 404, "NoSuchEntity")
}
