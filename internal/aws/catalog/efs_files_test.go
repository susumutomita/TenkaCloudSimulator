package catalog

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

// A client reaches file contents through a mount target and an access point:
// the access point's directory and user, the mode bits, the caller's identity
// policy and the file system policy decide, and SizeInBytes follows.
func TestEFSFilesThroughAnAccessPoint(t *testing.T) {
	h, _ := efsHarness(t)
	fs := efsCreateFS(t, h, "files", nil)
	id, arn := str(fs["FileSystemId"]), str(fs["FileSystemArn"])
	mt := str(efsCreateMT(h, id, subnetA, nil).body["MountTargetId"])
	point := func(token string, input map[string]any) string {
		input["ClientToken"], input["FileSystemId"] = token, id
		return str(efsDo(h, "POST", "/2015-02-01/access-points", input).body["AccessPointId"])
	}
	posix := func(uid, gid int) map[string]any { return map[string]any{"Uid": uid, "Gid": gid} }
	root := map[string]any{"Path": "/app/data", "CreationInfo": map[string]any{"OwnerUid": 1000, "OwnerGid": 1000, "Permissions": "750"}}
	app := point("app", map[string]any{"PosixUser": posix(1000, 1000), "RootDirectory": root})
	other := point("other", map[string]any{"PosixUser": posix(2000, 2000), "RootDirectory": root})
	admin := point("admin", map[string]any{"PosixUser": posix(0, 0)})
	open := point("open", map[string]any{})
	unmade := point("unmade", map[string]any{"RootDirectory": map[string]any{"Path": "/none"}})
	principal := "worker"
	call := func(method, ap, path, body string) reply {
		t.Helper()
		req := httptest.NewRequest(method, "/_efs/"+mt+"/"+ap+path, strings.NewReader(body))
		sign(req, "elasticfilesystem", "us-east-1")
		req.Header.Set("X-Simulator-Principal", principal)
		return h.do(req)
	}
	want := func(r reply, status int, text string) {
		t.Helper()
		if r.status != status || !strings.Contains(r.raw, text) {
			t.Fatalf("want %d %q, got %d %s", status, text, r.status, r.raw)
		}
	}
	size := func(want string) {
		t.Helper()
		r := efsDo(h, "GET", "/2015-02-01/file-systems?FileSystemId="+id, nil)
		if !strings.Contains(r.raw, `"Value":`+want+`,`) || !strings.Contains(r.raw, `"ValueInStandard":`+want) {
			t.Fatalf("size is not %s: %s", want, r.raw)
		}
	}
	size("6144")
	want(call("GET", app, "/a.txt", ""), 404, "ENOENT")
	size("6144") // the refused request left no directory
	want(call("GET", app, "/exactly%20one", ""), 404, "ENOENT")
	want(call("PUT", app, "/a.txt", "hello"), 201, "")
	want(call("PUT", app, "/sub/", ""), 201, "")
	want(call("PUT", app, "/sub/empty", ""), 201, "")
	want(call("PUT", app, "/sub/empty", strings.Repeat("x", 4097)), 204, "")
	want(call("GET", app, "/a.txt", ""), 200, "hello")
	size("40960") // five objects of 6 KiB and one file with a second 4 KiB block
	want(call("GET", app, "/", ""), 200, `{"entries":[{"gid":1000,"mode":"0644","modified":"2026-11-06T12:00:00.123Z","name":"a.txt","size":5,"type":"file","uid":1000},{"gid":1000,`)
	want(call("GET", admin, "/app/data/a.txt", ""), 200, "hello")
	for _, c := range []struct{ method, ap, path, body, errno string }{
		{"GET", other, "/a.txt", "", "EACCES"}, // 0750 keeps other users out
		{"PUT", open, "/x?uid=1000&gid=1000", "x", "EACCES"},
		{"GET", open, "/", "", "EINVAL"},
		{"GET", unmade, "/?uid=1&gid=1", "", "ENOENT"},
		{"GET", app, "/%2e%2e/", "", "EINVAL"},
		{"GET", app, "/sub", "", "EISDIR"},
		{"PUT", app, "/a.txt/b", "x", "ENOTDIR"},
		{"PUT", app, "/sub/", "", "EEXIST"},
		{"DELETE", app, "/sub/", "", "ENOTEMPTY"},
		{"DELETE", app, "/", "", "EBUSY"},
		{"PUT", app, "/big", strings.Repeat("x", efsMaxFileBytes+1), "EFBIG"},
	} {
		want(call(c.method, c.ap, c.path, c.body), efsRefusalStatus[c.errno], `"error":"`+c.errno+`"`)
	}

	// The policy: everyone reads, only the application's access point writes,
	// nobody is root.
	policyPath := "/2015-02-01/file-systems/" + id + "/policy"
	put := func(text string) reply { return efsDo(h, "PUT", policyPath, map[string]any{"Policy": text}) }
	policy := func(effect, principal, resource string) string {
		return `{"Statement":{"Effect":"` + effect + `","Principal":{"AWS":"` + principal + `"},"Action":"elasticfilesystem:ClientMount","Resource":"` + resource + `"}}`
	}
	denied := func(principal, resource string) string { return policy("Deny", principal, resource) }
	expect(t, efsDo(h, "GET", policyPath, nil), 404, "PolicyNotFound")
	for _, refused := range []string{
		`{"Statement":[{"Effect":"Deny","Principal":"*","Action":"*"}]}`,
		`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"elasticfilesystem:Client*","Condition":{"IpAddress":{"aws:SourceIp":"10.0.0.0/8"}}}]}`,
		denied("*", arn+"0"),
		denied("arn:aws:iam::"+efsAccount+":rol/worker", arn),
		denied("arn:aws:iam::111122223333:role/worker", arn),
		denied("arn:aws:sts::"+efsAccount+":assumed-role/worker/one", arn),
	} {
		expect(t, put(refused), 400, "InvalidPolicyException")
	}
	text := `{"Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"elasticfilesystem:ClientMount","Resource":"` + arn + `"},
		{"Effect":"Allow","Principal":"*","Action":["elasticfilesystem:ClientWrite"],"Condition":{"StringEquals":{"elasticfilesystem:AccessPointArn":"` + strings.Replace(arn, "file-system/"+id, "access-point/"+app, 1) + `"},"Bool":{"aws:SecureTransport":"false"}}}]}`
	expect(t, put(text), 200, "")
	if got := efsDo(h, "GET", policyPath, nil); got.body["Policy"] != text || got.body["FileSystemId"] != id {
		t.Fatalf("policy %s", got.raw)
	}
	identity := "implicitDeny"
	allowAll := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = efsClientDecision(&identity)
	want(call("PUT", app, "/a.txt", "again"), 204, "")
	want(call("PUT", admin, "/x", "x"), 403, "ClientWrite")
	want(call("GET", admin, "/app/data/a.txt", ""), 403, "User 65534") // root is squashed
	identity = "allowed"                                               // the identity policy alone is enough
	want(call("GET", admin, "/app/data/a.txt", ""), 200, "again")
	identity = "explicitDeny"
	want(call("GET", app, "/a.txt", ""), 403, "ClientMount")
	// Allowing the account is no grant to its roles; denying it is a denial.
	for _, account := range []string{efsAccount, "arn:aws:iam::" + efsAccount + ":root"} {
		for _, c := range []struct {
			effect, principal, identity string
			status                      int
		}{
			{"Allow", account, "implicitDeny", 403}, {"Allow", account, "allowed", 200}, {"Deny", account, "allowed", 403},
			{"Allow", "arn:aws:iam::" + efsAccount + ":role/worker", "implicitDeny", 200},
		} {
			identity = "allowed"
			expect(t, put(policy(c.effect, c.principal, arn)), 200, "")
			identity = c.identity
			want(call("GET", app, "/a.txt", ""), c.status, "")
		}
	}
	h.engine.cfg.Authorize = allowAll

	expect(t, efsDo(h, "DELETE", policyPath, nil), 200, "")
	want(call("DELETE", app, "/sub/empty", ""), 204, "")
	want(call("DELETE", app, "/sub/", ""), 204, "")
	size("24576") // the root, /app, /app/data and a.txt

	for _, ap := range []string{app, other, admin, open, unmade} {
		expect(t, efsDo(h, "DELETE", "/2015-02-01/access-points/"+ap, nil), 204, "")
	}
	expect(t, efsDo(h, "DELETE", "/2015-02-01/mount-targets/"+mt, nil), 204, "")
	expect(t, efsDo(h, "DELETE", "/2015-02-01/file-systems/"+id, nil), 204, "")
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_efs_files").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d files outlive their file system: %v", left, err)
	}
}

// Neither the default access of a file system without a policy nor an Allow of
// its policy overrides a Deny of the caller's own policy.
func TestEFSFileSystemNeverOverridesAnIdentityDeny(t *testing.T) {
	h, _ := efsHarness(t)
	id := str(efsCreateFS(t, h, "files", nil)["FileSystemId"])
	mt := str(efsCreateMT(h, id, subnetA, nil).body["MountTargetId"])
	ap := str(efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "a", "FileSystemId": id, "PosixUser": map[string]any{"Uid": 0, "Gid": 0}}).body["AccessPointId"])
	for _, policy := range []string{"", `{"Statement":{"Effect":"Allow","Principal":"*","Action":"elasticfilesystem:Client*"}}`} {
		if policy != "" {
			expect(t, efsDo(h, "PUT", "/2015-02-01/file-systems/"+id+"/policy", map[string]any{"Policy": policy}), 200, "")
		}
		for statements, status := range map[string]int{
			ownSession: 200,
			ownSession + `,{"Effect":"Deny","Action":"elasticfilesystem:*","Resource":"*"}`:                                   403,
			`{"Effect":"Deny","Action":"elasticfilesystem:*","Resource":"*","Condition":{"StringEquals":{"aws:userid":"a"}}}`: 403,
		} {
			allowAll := h.engine.cfg.Authorize
			h.engine.cfg.Authorize = identityStatements(t, statements)
			req := httptest.NewRequest("GET", "/_efs/"+mt+"/"+ap+"/", nil)
			sign(req, "elasticfilesystem", "us-east-1")
			req.Header.Set("X-Simulator-Principal", "worker")
			if r := h.do(req); r.status != status {
				t.Errorf("file system policy %q, identity policy %s: %d %s", policy, statements, r.status, r.raw)
			}
			h.engine.cfg.Authorize = allowAll
		}
	}
}

// efsClientDecision is an identity policy with one answer for everything.
func efsClientDecision(decision *string) Authorizer {
	return func(context.Context, string, string, string) (string, error) { return *decision, nil }
}
