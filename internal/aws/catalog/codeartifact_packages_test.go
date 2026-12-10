package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type caClient struct {
	*harness
	region string
}

func caEast(t *testing.T) caClient {
	t.Helper()
	c := caClient{newHarness(t, codeArtifact), "us-east-1"}
	c.setup("d1", "r1")
	return c
}

func (c caClient) send(method, path string, query url.Values, body []byte) reply {
	c.t.Helper()
	target := path
	if query != nil {
		target += "?" + query.Encode()
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	sign(req, "codeartifact", c.region)
	return c.do(req)
}

func (c caClient) setup(domain, repository string) {
	c.t.Helper()
	if r := c.send("POST", "/v1/domain", url.Values{"domain": {domain}}, nil); r.status != 200 && r.code() != "ConflictException" && r.status != 409 {
		c.t.Fatalf("domain: %d %s", r.status, r.raw)
	}
	expect(c.t, c.send("POST", "/v1/repository", url.Values{"domain": {domain}, "repository": {repository}}, nil), 200, "")
}

func caSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// caWire maps an input member to its query parameter name.
func caWire(member string) string {
	if wire, ok := map[string]string{"packageVersion": "version", "assetName": "asset", "packageVersionRevision": "revision",
		"maxResults": "max-results", "nextToken": "next-token", "packagePrefix": "package-prefix"}[member]; ok {
		return wire
	}
	return member
}

func caQ(extra ...string) url.Values {
	q := url.Values{"domain": {"d1"}, "repository": {"r1"}, "format": {"generic"}, "namespace": {"ns"}, "package": {"pkg"}}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(caWire(extra[i]), extra[i+1])
	}
	return q
}

// publish sends a PublishPackageVersion call. The extra pairs are query
// parameters, except digest, which replaces the correct SHA-256 header.
func (c caClient) publish(version, asset string, body []byte, extra ...string) reply {
	c.t.Helper()
	digest := caSum(body)
	var query []string
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i] == "digest" {
			digest = extra[i+1]
		} else {
			query = append(query, extra[i], extra[i+1])
		}
	}
	q := caQ(append([]string{"packageVersion", version, "assetName", asset}, query...)...)
	req := httptest.NewRequest("POST", "/v1/package/version/publish?"+q.Encode(), bytes.NewReader(body))
	sign(req, "codeartifact", c.region)
	req.Header.Set("x-amz-content-sha256", digest)
	return c.do(req)
}

func (c caClient) status(version string) string {
	c.t.Helper()
	r := c.send("GET", "/v1/package/version", caQ("packageVersion", version), nil)
	expect(c.t, r, 200, "")
	return str(r.body["packageVersion"].(map[string]any)["status"])
}

func (c caClient) rows(query string, args ...any) int {
	c.t.Helper()
	var n int
	if err := c.db.QueryRow(query, args...).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}

func TestCodeArtifactPublishReadAndListWhatWasStored(t *testing.T) {
	c := caEast(t)
	data := []byte("first\x00\xffbytes")
	r := c.publish("1.0.0", "a.bin", data)
	expect(t, r, 200, "")
	if r.body["status"] != "Published" || r.body["version"] != "1.0.0" || str(r.body["versionRevision"]) == "" {
		t.Fatalf("publish %s", r.raw)
	}
	asset := r.body["asset"].(map[string]any)
	if asset["name"] != "a.bin" || asset["hashes"].(map[string]any)["SHA-256"] != caSum(data) || len(asset["hashes"].(map[string]any)) != 4 {
		t.Fatalf("asset %v", asset)
	}
	got := c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1.0.0", "asset", "a.bin"), nil)
	expect(t, got, 200, "")
	if got.raw != string(data) || got.header.Get("X-AssetName") != "a.bin" || got.header.Get("X-PackageVersion") != "1.0.0" || got.header.Get("X-PackageVersionRevision") != str(r.body["versionRevision"]) {
		t.Fatalf("asset bytes or headers differ: %q %v", got.raw, got.header)
	}
	if r := c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1.0.0", "asset", "a.bin", "packageVersionRevision", "other"), nil); r.status != 404 {
		t.Fatalf("stale revision %d", r.status)
	}
	expect(t, c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1.0.0", "asset", "missing"), nil), 404, "ResourceNotFoundException")
	list := c.send("POST", "/v1/packages", url.Values{"domain": {"d1"}, "repository": {"r1"}, "namespace": {"n"}, "package-prefix": {"pk"}}, nil)
	expect(t, list, 200, "")
	if p := list.body["packages"].([]any); len(p) != 1 || p[0].(map[string]any)["package"] != "pkg" {
		t.Fatalf("packages %s", list.raw)
	}
	for _, filter := range []url.Values{{"package-prefix": {"zz"}}, {"namespace": {"x"}}, {"format": {"npm"}}} {
		filter.Set("domain", "d1")
		filter.Set("repository", "r1")
		if l := c.send("POST", "/v1/packages", filter, nil); len(l.body["packages"].([]any)) != 0 {
			t.Fatalf("filter %v matched %s", filter, l.raw)
		}
	}
	d := c.send("GET", "/v1/package", caQ(), nil)
	if d.status != 200 || d.body["package"].(map[string]any)["name"] != "pkg" {
		t.Fatalf("describe %s", d.raw)
	}
	v := c.send("GET", "/v1/package/version", caQ("packageVersion", "1.0.0"), nil).body["packageVersion"].(map[string]any)
	if v["packageName"] != "pkg" || v["revision"] != r.body["versionRevision"] || v["origin"].(map[string]any)["originType"] != "INTERNAL" {
		t.Fatalf("version %v", v)
	}
	for _, member := range []string{"displayName", "summary", "licenses", "homePage"} {
		if _, ok := v[member]; ok {
			t.Fatalf("%s is invented", member)
		}
	}
	assets := c.send("POST", "/v1/package/version/assets", caQ("packageVersion", "1.0.0"), nil)
	if a := assets.body["assets"].([]any); len(a) != 1 || a[0].(map[string]any)["size"] != float64(len(data)) && fmt.Sprint(a[0].(map[string]any)["size"]) != fmt.Sprint(len(data)) {
		t.Fatalf("assets %s", assets.raw)
	}
	dom := c.send("GET", "/v1/domain", url.Values{"domain": {"d1"}}, nil).body["domain"].(map[string]any)
	if fmt.Sprint(dom["assetSizeBytes"]) != fmt.Sprint(len(data)) || fmt.Sprint(dom["repositoryCount"]) != "1" {
		t.Fatalf("domain %v", dom)
	}
	// Another Region sees nothing.
	other := caClient{c.harness, "ap-northeast-1"}
	other.setup("d1", "r1")
	expect(t, other.send("GET", "/v1/package", caQ(), nil), 404, "ResourceNotFoundException")
	if d := other.send("GET", "/v1/domain", url.Values{"domain": {"d1"}}, nil).body["domain"].(map[string]any); fmt.Sprint(d["assetSizeBytes"]) != "0" {
		t.Fatalf("other Region domain %v", d)
	}
}

func TestCodeArtifactPublishRefusesInputItCannotHonor(t *testing.T) {
	c := caEast(t)
	data := []byte("x")
	expect(t, c.publish("1", "a", data, "digest", caSum([]byte("other"))), 400, "ValidationException")
	expect(t, c.publish("1", "a", data, "digest", strings.ToUpper(caSum(data))), 400, "ValidationException")
	expect(t, c.publish("1", "a", data, "format", "npm"), 400, "ValidationException")
	q := caQ("packageVersion", "1", "assetName", "a")
	q.Del("namespace")
	req := httptest.NewRequest("POST", "/v1/package/version/publish?"+q.Encode(), bytes.NewReader(data))
	sign(req, "codeartifact", "us-east-1")
	req.Header.Set("x-amz-content-sha256", caSum(data))
	expect(t, c.do(req), 400, "ValidationException")
	expect(t, c.publish("1", "a", bytes.Repeat([]byte{1}, caAssetBytes+1)), 400, "ValidationException")
	expect(t, c.publish("1", "a", bytes.Repeat([]byte{1}, caAssetBytes)), 200, "")
	missing := caQ("packageVersion", "1", "assetName", "a", "repository", "nope")
	req = httptest.NewRequest("POST", "/v1/package/version/publish?"+missing.Encode(), bytes.NewReader(data))
	sign(req, "codeartifact", "us-east-1")
	req.Header.Set("x-amz-content-sha256", caSum(data))
	expect(t, c.do(req), 404, "ResourceNotFoundException")
	if c.rows("SELECT count(*) FROM aws_codeartifact_packages") != 1 {
		t.Fatal("a refused call stored a package")
	}
	for _, op := range []struct{ method, path string }{{"GET", "/v1/repository/endpoint"}, {"POST", "/v1/authorization-token"}, {"POST", "/v1/package/versions/copy"},
		{"GET", "/v1/repository/permissions/policy"}, {"POST", "/v1/repository/external-connection"}, {"POST", "/v1/package/version/dependencies"}, {"GET", "/v1/package/version/readme"}} {
		if r := c.send(op.method, op.path, caQ("format", "generic"), nil); r.status != 501 {
			t.Fatalf("%s %s: %d %s", op.method, op.path, r.status, r.raw)
		}
	}
	expect(t, c.send("POST", "/v1/packages", url.Values{"domain": {"d1"}, "repository": {"r1"}, "publish": {"ALLOW"}}, nil), 400, "ValidationException")
	expect(t, c.send("POST", "/v1/package/versions", caQ("status", "Deleted"), nil), 400, "ValidationException")
}

func TestCodeArtifactAuthorizationPrecedesLookupAndWrite(t *testing.T) {
	c := caEast(t)
	body := []byte("x")
	for _, tc := range []struct {
		action string
		call   func() reply
	}{
		{"codeartifact:PublishPackageVersion", func() reply { return c.publish("9", "a", body) }},
		{"codeartifact:GetPackageVersionAsset", func() reply {
			return c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "9", "asset", "a"), nil)
		}},
		{"codeartifact:ListPackages", func() reply {
			return c.send("POST", "/v1/packages", url.Values{"domain": {"d1"}, "repository": {"zz"}}, nil)
		}},
		{"codeartifact:DescribePackage", func() reply { return c.send("GET", "/v1/package", caQ(), nil) }},
		{"codeartifact:ListPackageVersions", func() reply { return c.send("POST", "/v1/package/versions", caQ(), nil) }},
		{"codeartifact:DescribePackageVersion", func() reply { return c.send("GET", "/v1/package/version", caQ("packageVersion", "9"), nil) }},
		{"codeartifact:ListPackageVersionAssets", func() reply { return c.send("POST", "/v1/package/version/assets", caQ("packageVersion", "9"), nil) }},
		{"codeartifact:DeletePackage", func() reply { return c.send("DELETE", "/v1/package", caQ(), nil) }},
		{"codeartifact:DeletePackageVersions", func() reply {
			return c.send("POST", "/v1/package/versions/delete", caQ(), []byte(`{"versions":["9"]}`))
		}},
		{"codeartifact:DisposePackageVersions", func() reply {
			return c.send("POST", "/v1/package/versions/dispose", caQ(), []byte(`{"versions":["9"]}`))
		}},
		{"codeartifact:UpdatePackageVersionsStatus", func() reply {
			return c.send("POST", "/v1/package/versions/update_status", caQ(), []byte(`{"versions":["9"],"targetStatus":"Archived"}`))
		}},
	} {
		c.policy.deny[tc.action] = true
		c.policy.calls = nil
		r := tc.call()
		delete(c.policy.deny, tc.action)
		if r.status != 403 || r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
			t.Fatalf("%s: %d %s", tc.action, r.status, r.raw)
		}
	}
	if c.rows("SELECT count(*) FROM aws_codeartifact_packages") != 0 {
		t.Fatal("a denied call changed state")
	}
	// The package ARN is the IAM resource.
	c.policy.calls = nil
	expect(t, c.publish("1", "a", body), 200, "")
}

func TestCodeArtifactRepublishingFollowsTheDocumentedRules(t *testing.T) {
	c := caEast(t)
	one, two := []byte("one"), []byte("two")
	first := c.publish("1", "a", one, "unfinished", "true")
	expect(t, first, 200, "")
	if first.body["status"] != "Unfinished" {
		t.Fatal(first.raw)
	}
	// An Unfinished version is not downloadable here and accepts more assets.
	expect(t, c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1", "asset", "a"), nil), 409, "ConflictException")
	again := c.publish("1", "a", one, "unfinished", "true")
	if again.body["versionRevision"] != first.body["versionRevision"] {
		t.Fatal("an identical republish changed the revision")
	}
	expect(t, c.publish("1", "a", two, "unfinished", "true"), 409, "ConflictException")
	second := c.publish("1", "b", two, "unfinished", "true")
	expect(t, second, 200, "")
	if second.body["versionRevision"] == first.body["versionRevision"] {
		t.Fatal("adding an asset kept the revision")
	}
	last := c.publish("1", "c", two)
	if last.body["status"] != "Published" || c.status("1") != "Published" {
		t.Fatalf("final publish %s", last.raw)
	}
	expect(t, c.publish("1", "d", two), 409, "ConflictException")
	if idem := c.publish("1", "c", two, "unfinished", "true"); idem.status != 200 || idem.body["status"] != "Published" || idem.body["versionRevision"] != last.body["versionRevision"] {
		t.Fatalf("idempotent republish %s", idem.raw)
	}
	if n := c.rows("SELECT count(*) FROM aws_codeartifact_assets"); n != 3 {
		t.Fatalf("assets %d", n)
	}
	// An Unfinished version publishes with an identical asset and no unfinished flag.
	expect(t, c.publish("2", "a", one, "unfinished", "true"), 200, "")
	if r := c.publish("2", "a", one); r.body["status"] != "Published" {
		t.Fatal(r.raw)
	}
}

func caChange(c caClient, op, body string) reply {
	path := map[string]string{"update": "/v1/package/versions/update_status", "delete": "/v1/package/versions/delete", "dispose": "/v1/package/versions/dispose"}[op]
	return c.send("POST", path, caQ(), []byte(body))
}

func TestCodeArtifactStatusDisposeAndDeleteWorkOnStoredVersions(t *testing.T) {
	c := caEast(t)
	body := []byte("0123456789")
	for _, v := range []string{"1", "2", "3"} {
		expect(t, c.publish(v, "a", body), 200, "")
	}
	expect(t, c.publish("u", "a", body, "unfinished", "true"), 200, "")
	revision := str(c.send("GET", "/v1/package/version", caQ("packageVersion", "1"), nil).body["packageVersion"].(map[string]any)["revision"])
	// A batch is all or nothing: one failure leaves every version unchanged
	// and reports the others as SKIPPED.
	r := caChange(c, "update", `{"versions":["1","nope","u","2"],"targetStatus":"Archived","versionRevisions":{"2":"stale"}}`)
	expect(t, r, 200, "")
	ok, bad := r.body["successfulVersions"].(map[string]any), r.body["failedVersions"].(map[string]any)
	if len(ok) != 0 {
		t.Fatalf("successful %v", ok)
	}
	for version, code := range map[string]string{"nope": "NOT_FOUND", "u": "NOT_ALLOWED", "2": "MISMATCHED_REVISION", "1": "SKIPPED"} {
		if bad[version].(map[string]any)["errorCode"] != code {
			t.Fatalf("%s: %v", version, bad)
		}
	}
	if c.status("1") != "Published" || c.status("2") != "Published" || c.status("u") != "Unfinished" {
		t.Fatal("a refused batch changed a version")
	}
	// A status change keeps the revision, which names the assets.
	r = caChange(c, "update", `{"versions":["1"],"targetStatus":"Archived","versionRevisions":{"1":"`+revision+`"}}`)
	if ok := r.body["successfulVersions"].(map[string]any); len(ok) != 1 || ok["1"].(map[string]any)["status"] != "Archived" || ok["1"].(map[string]any)["revision"] != revision {
		t.Fatalf("archive %s", r.raw)
	}
	expect(t, c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1", "asset", "a"), nil), 409, "ConflictException")
	expect(t, caChange(c, "update", `{"versions":["1"],"targetStatus":"Unlisted"}`), 200, "")
	got := c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1", "asset", "a"), nil)
	if got.status != 200 || got.raw != string(body) {
		t.Fatalf("Unlisted must download: %d", got.status)
	}
	// expectedStatus
	r = caChange(c, "update", `{"versions":["1","2"],"expectedStatus":"Published","targetStatus":"Unlisted"}`)
	if r.body["failedVersions"].(map[string]any)["1"].(map[string]any)["errorCode"] != "MISMATCHED_STATUS" || r.body["failedVersions"].(map[string]any)["2"].(map[string]any)["errorCode"] != "SKIPPED" || c.status("2") != "Published" {
		t.Fatal(r.raw)
	}
	// Same status is a no-op that keeps the revision.
	before := c.send("GET", "/v1/package/version", caQ("packageVersion", "2"), nil).raw
	expect(t, caChange(c, "update", `{"versions":["2"],"targetStatus":"Published"}`), 200, "")
	if c.send("GET", "/v1/package/version", caQ("packageVersion", "2"), nil).raw != before {
		t.Fatal("a no-op status change altered the version")
	}
	expect(t, caChange(c, "update", `{"versions":["u"],"targetStatus":"Published"}`), 200, "")
	for _, bodyText := range []string{`{"versions":["1"],"targetStatus":"Disposed"}`, `{"versions":["1"],"targetStatus":"Deleted"}`, `{"versions":["1"],"targetStatus":"Archived","expectedStatus":"Disposed"}`,
		`{"versions":["1"],"targetStatus":"Archived","versionRevisions":{"2":"x"}}`} {
		expect(t, caChange(c, "update", bodyText), 400, "ValidationException")
	}
	expect(t, caChange(c, "dispose", `{"versions":["1"],"versionRevisions":{"9":"x"}}`), 400, "ValidationException")
	published := str(c.send("GET", "/v1/package/version", caQ("packageVersion", "3"), nil).body["packageVersion"].(map[string]any)["revision"])
	r = caChange(c, "dispose", `{"versions":["3","1","3"],"expectedStatus":"Published"}`)
	if len(r.body["successfulVersions"].(map[string]any)) != 0 || r.body["failedVersions"].(map[string]any)["3"].(map[string]any)["errorCode"] != "SKIPPED" || c.status("3") != "Published" {
		t.Fatal(r.raw)
	}
	// Dispose deletes the bytes and keeps the version.
	r = caChange(c, "dispose", `{"versions":["3","3"],"expectedStatus":"Published"}`)
	if ok := r.body["successfulVersions"].(map[string]any); len(ok) != 1 || ok["3"].(map[string]any)["status"] != "Disposed" || ok["3"].(map[string]any)["revision"] == published {
		t.Fatal(r.raw)
	}
	if c.status("3") != "Disposed" || c.rows("SELECT count(*) FROM aws_codeartifact_assets a JOIN aws_codeartifact_versions v ON v.id=a.version WHERE v.version='3'") != 0 {
		t.Fatal("dispose kept the assets")
	}
	expect(t, c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "3", "asset", "a"), nil), 404, "ResourceNotFoundException")
	if a := c.send("POST", "/v1/package/version/assets", caQ("packageVersion", "3"), nil); len(a.body["assets"].([]any)) != 0 {
		t.Fatal(a.raw)
	}
	if bad := caChange(c, "dispose", `{"versions":["3"]}`).body["failedVersions"].(map[string]any); bad["3"].(map[string]any)["errorCode"] != "NOT_ALLOWED" {
		t.Fatal(bad)
	}
	if bad := caChange(c, "update", `{"versions":["3"],"targetStatus":"Published"}`).body["failedVersions"].(map[string]any); bad["3"].(map[string]any)["errorCode"] != "NOT_ALLOWED" {
		t.Fatal(bad)
	}
	expect(t, c.publish("3", "a", body), 409, "ConflictException")
	// A disposed version no longer counts toward the domain total.
	if d := c.send("GET", "/v1/domain", url.Values{"domain": {"d1"}}, nil).body["domain"].(map[string]any); fmt.Sprint(d["assetSizeBytes"]) != "30" {
		t.Fatalf("domain %v", d)
	}
	// Delete removes versions, which can be published again.
	r = caChange(c, "delete", `{"versions":["3","2","zz"],"expectedStatus":"Disposed"}`)
	if bad := r.body["failedVersions"].(map[string]any); len(r.body["successfulVersions"].(map[string]any)) != 0 || bad["2"].(map[string]any)["errorCode"] != "MISMATCHED_STATUS" || bad["zz"].(map[string]any)["errorCode"] != "NOT_FOUND" || bad["3"].(map[string]any)["errorCode"] != "SKIPPED" || c.status("3") != "Disposed" {
		t.Fatal(r.raw)
	}
	r = caChange(c, "delete", `{"versions":["3"],"expectedStatus":"Disposed"}`)
	if ok := r.body["successfulVersions"].(map[string]any); len(ok) != 1 || ok["3"].(map[string]any)["status"] != "Deleted" {
		t.Fatal(r.raw)
	}
	expect(t, c.send("GET", "/v1/package/version", caQ("packageVersion", "3"), nil), 404, "ResourceNotFoundException")
	expect(t, c.publish("3", "a", body), 200, "")
	expect(t, caChange(c, "delete", `{"versions":["1","2","3","u"]}`), 200, "")
	// A package without versions no longer exists.
	expect(t, c.send("GET", "/v1/package", caQ(), nil), 404, "ResourceNotFoundException")
	expect(t, caChange(c, "delete", `{"versions":["1"]}`), 404, "ResourceNotFoundException")
	if c.rows("SELECT count(*) FROM aws_codeartifact_packages")+c.rows("SELECT count(*) FROM aws_codeartifact_assets") != 0 {
		t.Fatal("rows remain")
	}
}

func TestCodeArtifactListsPageInAStableOrder(t *testing.T) {
	c := caEast(t)
	for _, v := range []string{"1", "2", "3"} {
		expect(t, c.publish(v, "a", []byte(v)), 200, "")
		expect(t, c.publish(v, "b", []byte(v), "unfinished", "true"), 409, "")
	}
	versions := func(q url.Values) ([]string, string) {
		r := c.send("POST", "/v1/package/versions", q, nil)
		expect(t, r, 200, "")
		var out []string
		for _, v := range r.body["versions"].([]any) {
			out = append(out, str(v.(map[string]any)["version"]))
		}
		return out, str(r.body["nextToken"])
	}
	page, token := versions(caQ("maxResults", "2"))
	if strings.Join(page, "") != "32" || token == "" {
		t.Fatalf("page %v %q", page, token)
	}
	if page, token = versions(caQ("maxResults", "2", "nextToken", token)); strings.Join(page, "") != "1" || token != "" {
		t.Fatalf("second page %v %q", page, token)
	}
	if page, _ = versions(caQ("status", "Archived")); len(page) != 0 {
		t.Fatal(page)
	}
	if page, _ = versions(caQ("originType", "EXTERNAL")); len(page) != 0 {
		t.Fatal(page)
	}
	_, token = versions(caQ("maxResults", "1"))
	for _, bad := range []url.Values{caQ("maxResults", "1", "nextToken", "x"), caQ("maxResults", "1", "nextToken", token, "status", "Published")} {
		expect(t, c.send("POST", "/v1/package/versions", bad, nil), 400, "")
	}
	// Assets and packages page too.
	expect(t, c.publish("1", "z", []byte("z"), "unfinished", "true"), 409, "")
	for _, name := range []string{"p1", "p2", "p3"} {
		q := caQ("package", name, "packageVersion", "1", "assetName", "a")
		req := httptest.NewRequest("POST", "/v1/package/version/publish?"+q.Encode(), strings.NewReader("a"))
		sign(req, "codeartifact", "us-east-1")
		req.Header.Set("x-amz-content-sha256", caSum([]byte("a")))
		expect(t, c.do(req), 200, "")
	}
	var seen []string
	token = ""
	for i := 0; i < 5; i++ {
		q := url.Values{"domain": {"d1"}, "repository": {"r1"}, "max-results": {"2"}}
		if token != "" {
			q.Set("next-token", token)
		}
		r := c.send("POST", "/v1/packages", q, nil)
		expect(t, r, 200, "")
		for _, p := range r.body["packages"].([]any) {
			seen = append(seen, str(p.(map[string]any)["package"]))
		}
		if token = str(r.body["nextToken"]); token == "" {
			break
		}
	}
	if strings.Join(seen, ",") != "pkg,p1,p2,p3" {
		t.Fatalf("packages %v", seen)
	}
	for _, name := range []string{"x", "y", "z"} {
		expect(t, c.publish("pg", name, []byte(name), "unfinished", "true"), 200, "")
	}
	r := c.send("POST", "/v1/package/version/assets", caQ("packageVersion", "pg", "maxResults", "2"), nil)
	if len(r.body["assets"].([]any)) != 2 || str(r.body["nextToken"]) == "" {
		t.Fatal(r.raw)
	}
	r = c.send("POST", "/v1/package/version/assets", caQ("packageVersion", "pg", "maxResults", "2", "nextToken", str(r.body["nextToken"])), nil)
	if a := r.body["assets"].([]any); len(a) != 1 || a[0].(map[string]any)["name"] != "z" || r.body["nextToken"] != nil {
		t.Fatal(r.raw)
	}
}

func TestCodeArtifactSimulatorLimitsRefuseWithoutStoring(t *testing.T) {
	c := caEast(t)
	for i := 0; i < caVersionAssets; i++ {
		expect(t, c.publish("1", fmt.Sprint("a", i), []byte{byte(i)}, "unfinished", "true"), 200, "")
	}
	expect(t, c.publish("1", "extra", []byte("x"), "unfinished", "true"), 402, "ServiceQuotaExceededException")
	for i := 2; i <= caPackageVersions; i++ {
		expect(t, c.publish(fmt.Sprint(i), "a", []byte("v")), 200, "")
	}
	expect(t, c.publish("over", "a", []byte("v")), 402, "ServiceQuotaExceededException")
	for i := 1; i < caRepositoryPackages; i++ {
		q := caQ("package", fmt.Sprint("p", i), "packageVersion", "1", "assetName", "a")
		req := httptest.NewRequest("POST", "/v1/package/version/publish?"+q.Encode(), strings.NewReader("a"))
		sign(req, "codeartifact", "us-east-1")
		req.Header.Set("x-amz-content-sha256", caSum([]byte("a")))
		expect(t, c.do(req), 200, "")
	}
	q := caQ("package", "overflow", "packageVersion", "1", "assetName", "a")
	req := httptest.NewRequest("POST", "/v1/package/version/publish?"+q.Encode(), strings.NewReader("a"))
	sign(req, "codeartifact", "us-east-1")
	req.Header.Set("x-amz-content-sha256", caSum([]byte("a")))
	expect(t, c.do(req), 402, "ServiceQuotaExceededException")
	if c.rows("SELECT count(*) FROM aws_codeartifact_packages") != caRepositoryPackages {
		t.Fatal("a refused package was stored")
	}
	// The Region total.
	big := caClient{newHarness(t, codeArtifact), "us-east-1"}
	big.setup("d1", "r1")
	for i := 0; i < caRegionBytes/caAssetBytes; i++ {
		expect(t, big.publish(fmt.Sprint(i), "a", bytes.Repeat([]byte{byte(i)}, caAssetBytes)), 200, "")
	}
	expect(t, big.publish("last", "a", []byte("x")), 402, "ServiceQuotaExceededException")
	expect(t, caChange(big, "dispose", `{"versions":["0"]}`), 200, "")
	expect(t, big.publish("last", "a", []byte("x")), 200, "")
}

func TestCodeArtifactRepositoryAndDomainDeletionFollowTheirContents(t *testing.T) {
	c := caEast(t)
	expect(t, c.publish("1", "a", []byte("x")), 200, "")
	expect(t, c.send("DELETE", "/v1/domain", url.Values{"domain": {"d1"}}, nil), 409, "")
	expect(t, c.send("DELETE", "/v1/repository", url.Values{"domain": {"d1"}, "repository": {"r1"}}, nil), 200, "")
	if c.rows("SELECT (SELECT count(*) FROM aws_codeartifact_packages)+(SELECT count(*) FROM aws_codeartifact_versions)+(SELECT count(*) FROM aws_codeartifact_assets)") != 0 {
		t.Fatal("deleting the repository left package rows")
	}
	if d := c.send("GET", "/v1/domain", url.Values{"domain": {"d1"}}, nil).body["domain"].(map[string]any); fmt.Sprint(d["assetSizeBytes"]) != "0" || fmt.Sprint(d["repositoryCount"]) != "0" {
		t.Fatalf("domain %v", d)
	}
	expect(t, c.publish("1", "a", []byte("x")), 404, "ResourceNotFoundException")
	// A deleted package can be published again from nothing.
	c.setup("d1", "r1")
	expect(t, c.publish("1", "a", []byte("x")), 200, "")
	expect(t, c.send("DELETE", "/v1/package", caQ(), nil), 200, "")
	expect(t, c.send("DELETE", "/v1/package", caQ(), nil), 404, "ResourceNotFoundException")
	expect(t, c.publish("1", "a", []byte("y")), 200, "")
}

func TestCodeArtifactDeleteReportsTheDeletedPackage(t *testing.T) {
	c := caEast(t)
	expect(t, c.publish("1", "a", []byte("x")), 200, "")
	r := c.send("DELETE", "/v1/package", caQ(), nil)
	if p, _ := r.body["deletedPackage"].(map[string]any); p["package"] != "pkg" || p["namespace"] != "ns" || p["format"] != "generic" {
		t.Fatal(r.raw)
	}
}

func TestCodeArtifactDamagedStoredDataIsReportedNotHidden(t *testing.T) {
	c := caEast(t)
	expect(t, c.publish("1", "a", []byte("x")), 200, "")
	inject(t, c.db, "UPDATE aws_codeartifact_versions SET status='Published', revision='r'")
	inject(t, c.db, "DROP TABLE aws_codeartifact_assets")
	for _, r := range []reply{c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1", "asset", "a"), nil),
		c.send("POST", "/v1/package/version/assets", caQ("packageVersion", "1"), nil), c.send("GET", "/v1/domain", url.Values{"domain": {"d1"}}, nil),
		c.publish("1", "b", []byte("y"))} {
		if r.status != 500 {
			t.Fatalf("%d %s", r.status, r.raw)
		}
	}
}

func TestCodeArtifactStorageFailuresLeaveNoPartialWrite(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cases := map[string]func(c caClient) reply{
		"publish": func(c caClient) reply { return c.publish("2", "b", []byte("bb")) },
		"update":  func(c caClient) reply { return caChange(c, "update", `{"versions":["1"],"targetStatus":"Archived"}`) },
		"dispose": func(c caClient) reply { return caChange(c, "dispose", `{"versions":["1"]}`) },
		"delete":  func(c caClient) reply { return caChange(c, "delete", `{"versions":["1"]}`) },
		"package": func(c caClient) reply { return c.send("DELETE", "/v1/package", caQ(), nil) },
		"first":   func(c caClient) reply { return c.publish("1", "other", []byte("o"), "unfinished", "true") },
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: now}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{codeArtifact})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				c := caClient{h, "us-east-1"}
				c.setup("d1", "r1")
				expect(t, c.publish("1", "a", []byte("a"), "unfinished", "true"), 200, "")
				return func(context.Context) error {
					r := call(c)
					if r.status == 200 || r.status == 409 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
}

func TestCodeArtifactPublishedTimeIsEpochSecondsAndAssetsAreOctetStream(t *testing.T) {
	c := caEast(t)
	expect(t, c.publish("1", "a", []byte("x")), 200, "")
	r := c.send("GET", "/v1/package/version", caQ("packageVersion", "1"), nil)
	want := fmt.Sprint(c.now.Unix())
	if !strings.Contains(r.raw, `"publishedTime":`+want+`,`) && !strings.Contains(r.raw, `"publishedTime":`+want+`}`) {
		t.Fatalf("publishedTime must be epoch seconds %s: %s", want, r.raw)
	}
	got := c.send("GET", "/v1/package/version/asset", caQ("packageVersion", "1", "asset", "a"), nil)
	if got.header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("content type %q", got.header.Get("Content-Type"))
	}
}

func TestCodeArtifactNamespacesAreSeparatePackages(t *testing.T) {
	c := caEast(t)
	other := func(path string, method string, body []byte) reply {
		return c.send(method, path, caQ("namespace", "ns2"), body)
	}
	expect(t, c.publish("1", "a", []byte("one")), 200, "")
	q := caQ("namespace", "ns2", "packageVersion", "1", "assetName", "a")
	req := httptest.NewRequest("POST", "/v1/package/version/publish?"+q.Encode(), strings.NewReader("two"))
	sign(req, "codeartifact", "us-east-1")
	req.Header.Set("x-amz-content-sha256", caSum([]byte("two")))
	expect(t, c.do(req), 200, "")
	expect(t, caChange(c, "delete", `{"versions":["1"]}`), 200, "")
	if got := c.send("GET", "/v1/package/version/asset", caQ("namespace", "ns2", "packageVersion", "1", "asset", "a"), nil); got.raw != "two" {
		t.Fatalf("deleting a version of one namespace removed the other: %d %q", got.status, got.raw)
	}
	expect(t, c.send("GET", "/v1/package/version", caQ("packageVersion", "1"), nil), 404, "ResourceNotFoundException")
	expect(t, other("/v1/package", "DELETE", nil), 200, "")
	expect(t, other("/v1/package", "GET", nil), 404, "ResourceNotFoundException")
}

func TestCodeArtifactSortByPublishedTimeIsTheOnlyOrder(t *testing.T) {
	c := caEast(t)
	for _, v := range []string{"1", "2", "3"} {
		expect(t, c.publish(v, "a", []byte(v)), 200, "")
	}
	names := func(q url.Values) string {
		var out []string
		for _, v := range c.send("POST", "/v1/package/versions", q, nil).body["versions"].([]any) {
			out = append(out, str(v.(map[string]any)["version"]))
		}
		return strings.Join(out, "")
	}
	if names(caQ()) != "321" || names(caQ("sortBy", "PUBLISHED_TIME")) != "321" {
		t.Fatal("versions must be listed newest published first")
	}
	expect(t, c.send("POST", "/v1/package/versions", caQ("sortBy", "NAME"), nil), 400, "ValidationException")
}
