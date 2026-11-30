package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const (
	ecrHTTPFixtureAccount  = "000000000000"
	ecrHTTPFixtureName     = "test/tag-settings"
	ecrHTTPFixtureRegion   = "us-east-1"
	ecrHTTPFixtureOther    = "us-west-2"
	ecrHTTPFixtureOperator = "local-fixture-operator-ecr-tag-settings-0000"
)

type ecrHTTPFixture struct {
	t       *testing.T
	server  *httptest.Server
	client  *http.Client
	handler *ecrTagMutabilityHTTP
}

func ecrHTTPFixtureBinding(t *testing.T, remote, bare bool) *ecrHTTPFixture {
	t.Helper()
	disk, err := core.New(filepath.Join(t.TempDir(), "ecr.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := disk.Close(); err != nil {
			t.Error(err)
		}
	})
	var ecr []*catalog.Service
	for _, service := range catalog.Services() {
		if service.Model == "ecr" {
			ecr = append(ecr, service)
		}
	}
	identities := core.NewIdentities(disk)
	engine, err := catalog.New(disk.Database(), catalog.Config{
		Regions: []string{ecrHTTPFixtureRegion, ecrHTTPFixtureOther}, Account: ecrHTTPFixtureAccount,
		DefaultPrincipal: core.Administrator, Authorize: identities.DecisionContext, AuthorizeSnapshot: identities.DecisionSnapshot,
	}, ecr)
	if err != nil {
		t.Fatal(err)
	}
	editor, err := engine.NewECRTagMutabilityEditor()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	adapter, err := newECRTagMutabilityHTTP(editor, server.Listener.Addr().(*net.TCPAddr).AddrPort())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(ecrTagMutabilityPath, adapter)
	mux.Handle("/", engine)
	if bare {
		server.Config.Handler = mux
	} else {
		secured, err := NewAccess(mux, ecrHTTPFixtureOperator, remote)
		if err != nil {
			t.Fatal(err)
		}
		server.Config.Handler = secured
	}
	server.Start()
	fixture := &ecrHTTPFixture{t: t, server: server, handler: adapter}
	fixture.client = fixture.newClient()
	if !bare {
		fixture.login(fixture.client, ecrHTTPFixtureOperator)
	}
	return fixture
}

func (f *ecrHTTPFixture) newClient() *http.Client {
	f.t.Helper()
	client := *f.server.Client()
	client.Timeout = 8 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	jar, err := cookiejar.New(nil)
	if err != nil {
		f.t.Fatal(err)
	}
	client.Jar = jar
	return &client
}

func (f *ecrHTTPFixture) login(client *http.Client, token string) {
	f.t.Helper()
	form := url.Values{"token": {token}}.Encode()
	reply := f.call(client, http.MethodPost, "/_simulator/login", form, http.Header{
		"Content-Type": {"application/x-www-form-urlencoded"}, "Origin": {f.server.URL},
	})
	if reply.status != http.StatusSeeOther || len(reply.header.Values("Set-Cookie")) != 1 {
		f.t.Fatalf("ordinary browser sign-in failed: status %d", reply.status)
	}
}

type ecrHTTPReply struct {
	status int
	header http.Header
	body   map[string]any
}

func (f *ecrHTTPFixture) call(client *http.Client, method, path, body string, headers http.Header) ecrHTTPReply {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.server.URL+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header = headers.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	response, err := client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer response.Body.Close()
	var result map[string]any
	_ = json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&result)
	return ecrHTTPReply{status: response.StatusCode, header: response.Header, body: result}
}

func ecrHTTPFixturePath(region string) string {
	return ecrTagMutabilityPath + "?" + (url.Values{
		"region": {region}, "registryId": {ecrHTTPFixtureAccount}, "repositoryName": {ecrHTTPFixtureName},
		"repositoryArn": {"arn:aws:ecr:" + region + ":" + ecrHTTPFixtureAccount + ":repository/" + ecrHTTPFixtureName},
	}).Encode()
}

func (f *ecrHTTPFixture) native(region, op, body string) ecrHTTPReply {
	f.t.Helper()
	return f.call(f.client, http.MethodPost, "/", body, http.Header{
		"Content-Type": {"application/x-amz-json-1.1"}, "X-Amz-Target": {"AmazonEC2ContainerRegistry_V20150921." + op},
		"X-Simulator-Region": {region},
	})
}

func (f *ecrHTTPFixture) create(region string) {
	f.t.Helper()
	out := f.native(region, "CreateRepository", `{"repositoryName":"test/tag-settings","imageScanningConfiguration":{"scanOnPush":true}}`)
	if out.status != http.StatusOK {
		f.t.Fatalf("native CreateRepository status %d: %v", out.status, out.body)
	}
}

func (f *ecrHTTPFixture) nativeDescribe(region string) ecrHTTPReply {
	f.t.Helper()
	return f.native(region, "DescribeRepositories", `{"repositoryNames":["test/tag-settings"]}`)
}

func (f *ecrHTTPFixture) delete(region string) {
	f.t.Helper()
	out := f.native(region, "DeleteRepository", `{"repositoryName":"test/tag-settings"}`)
	if out.status != http.StatusOK {
		f.t.Fatalf("native DeleteRepository status %d: %v", out.status, out.body)
	}
	if got := f.nativeDescribe(region); got.status != http.StatusBadRequest || got.body["__type"] != "RepositoryNotFoundException" {
		f.t.Fatalf("native repository was not absent after cleanup: %v", got.body)
	}
}

func (f *ecrHTTPFixture) saveHeaders(revision string) http.Header {
	h := http.Header{"Content-Type": {"application/json"}, "Origin": {f.server.URL}}
	if revision != "" {
		h["If-Match"] = []string{revision}
	}
	return h
}

func ecrHTTPError(t *testing.T, reply ecrHTTPReply, status int, code string) {
	t.Helper()
	if reply.status != status || reply.body["code"] != code || reply.body["message"] == "" ||
		reply.header.Get("ETag") != "" || reply.header.Get("Access-Control-Allow-Origin") != "" ||
		reply.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("wanted %d %s without receipt; got %d %v", status, code, reply.status, reply.body)
	}
}

func ecrHTTPSettings(t *testing.T, reply ecrHTTPReply, region, mode string) string {
	t.Helper()
	want := map[string]any{
		"region": region, "registryId": ecrHTTPFixtureAccount, "repositoryName": ecrHTTPFixtureName,
		"repositoryArn":      "arn:aws:ecr:" + region + ":" + ecrHTTPFixtureAccount + ":repository/" + ecrHTTPFixtureName,
		"imageTagMutability": mode,
	}
	revision := reply.header.Get("ETag")
	if reply.status != http.StatusOK || !reflect.DeepEqual(reply.body, want) ||
		!strings.HasPrefix(revision, `"ecr-tm-v1.`) || !strings.HasSuffix(revision, `"`) ||
		reply.header.Get("Content-Type") != "application/json" || reply.header.Get("X-Content-Type-Options") != "nosniff" ||
		reply.header.Get("Cache-Control") != "no-store" || reply.header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("wrong local settings receipt: %d %v", reply.status, reply.body)
	}
	return revision
}

func TestECRTagMutabilityHTTPNativeRoundTrip(t *testing.T) {
	f := ecrHTTPFixtureBinding(t, false, false)
	region, other := ecrHTTPFixtureRegion, ecrHTTPFixtureOther
	path := ecrHTTPFixturePath(region)
	f.create(region)
	f.create(other)
	nativeBefore := f.nativeDescribe(region)
	nativeOther := f.nativeDescribe(other)
	if nativeBefore.status != http.StatusOK || nativeOther.status != http.StatusOK {
		t.Fatal("ordinary descriptions did not succeed")
	}
	rev := ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE")
	save := f.call(f.client, http.MethodPut, path, `{"imageTagMutability":"IMMUTABLE"}`, f.saveHeaders(rev))
	updated := ecrHTTPSettings(t, save, region, "IMMUTABLE")
	if updated == rev || ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "IMMUTABLE") != updated {
		t.Fatal("received private revision did not match the committed state")
	}
	nativeBefore.body["repositories"].([]any)[0].(map[string]any)["imageTagMutability"] = "IMMUTABLE"
	native := f.nativeDescribe(region)
	if native.status != http.StatusOK || native.header.Get("ETag") != "" || !reflect.DeepEqual(native.body, nativeBefore.body) ||
		!reflect.DeepEqual(f.nativeDescribe(other).body, nativeOther.body) {
		t.Fatalf("ordinary named Describe did not see the isolated field change: %v", native.body)
	}
	stale := f.call(f.client, http.MethodPut, path, `{"imageTagMutability":"MUTABLE"}`, f.saveHeaders(rev))
	ecrHTTPError(t, stale, http.StatusPreconditionFailed, "StaleRevision")
	wrongRegion := f.call(f.client, http.MethodPut, ecrHTTPFixturePath(other), `{"imageTagMutability":"IMMUTABLE"}`, f.saveHeaders(updated))
	ecrHTTPError(t, wrongRegion, http.StatusPreconditionFailed, "StaleRevision")
	ordinary := f.native(region, "PutImageTagMutability", `{"repositoryName":"test/tag-settings","imageTagMutability":"MUTABLE"}`)
	if ordinary.status != http.StatusOK || ordinary.header.Get("ETag") != "" || len(ordinary.body) != 3 {
		t.Fatalf("ordinary AWS update began requiring/returning a private precondition: %v", ordinary.body)
	}
	ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE")
	f.delete(region)
	f.delete(other)
	ecrHTTPError(t, f.call(f.client, http.MethodGet, path, "", nil), http.StatusNotFound, "RepositoryNotFound")
	ecrHTTPError(t, f.call(f.client, http.MethodPut, path, `{"imageTagMutability":"MUTABLE"}`, f.saveHeaders(updated)),
		http.StatusPreconditionFailed, "StaleRevision")
}

func TestECRTagMutabilityHTTPCheckedInputs(t *testing.T) {
	f := ecrHTTPFixtureBinding(t, false, false)
	region := ecrHTTPFixtureRegion
	path := ecrHTTPFixturePath(region)
	f.create(region)
	revision := ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE")
	const plain = `{"imageTagMutability":"IMMUTABLE"}`
	for _, tc := range []struct {
		name, method, path, body string
		headers                  http.Header
		status                   int
		code                     string
	}{
		{"missing conditional revision", http.MethodPut, path, plain, f.saveHeaders(""), 428, "RevisionRequired"},
		{"weak revision", http.MethodPut, path, plain, f.saveHeaders("W/" + revision), 400, "InvalidSelection"},
		{"duplicate revision", http.MethodPut, path, plain, http.Header{"Origin": {f.server.URL}, "Content-Type": {"application/json"}, "If-Match": {revision, revision}}, 400, "InvalidSelection"},
		{"unknown selection member", http.MethodGet, path + "&extra=1", "", nil, 400, "InvalidSelection"},
		{"duplicate selection member", http.MethodGet, path + "&region=" + region, "", nil, 400, "InvalidSelection"},
		{"unbounded selection", http.MethodGet, path + "&extra=" + strings.Repeat("a", ecrTagMutabilityQuery), "", nil, 400, "InvalidSelection"},
		{"non JSON", http.MethodPut, path, plain, http.Header{"Origin": {f.server.URL}, "Content-Type": {"text/plain"}, "If-Match": {revision}}, 415, "UnsupportedMediaType"},
		{"duplicate mode", http.MethodPut, path, `{"imageTagMutability":"MUTABLE","imageTagMutability":"IMMUTABLE"}`, f.saveHeaders(revision), 400, "InvalidSelection"},
		{"unrelated field", http.MethodPut, path, `{"imageTagMutability":"IMMUTABLE","scanOnPush":false}`, f.saveHeaders(revision), 400, "InvalidSelection"},
		{"oversized body", http.MethodPut, path, plain + strings.Repeat(" ", ecrTagMutabilityBody), f.saveHeaders(revision), 413, "RequestTooLarge"},
		{"non plain mode", http.MethodPut, path, `{"imageTagMutability":"IMMUTABLE_WITH_EXCLUSION"}`, f.saveHeaders(revision), 400, "InvalidSelection"},
		{"missing mutation origin", http.MethodPut, path, plain, http.Header{"Content-Type": {"application/json"}, "If-Match": {revision}}, 403, "AccessDenied"},
		{"GET with body", http.MethodGet, path, "body", nil, 400, "InvalidSelection"},
		{"different method", http.MethodPost, path, "", nil, 405, "MethodNotAllowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := f.call(f.client, tc.method, tc.path, tc.body, tc.headers)
			ecrHTTPError(t, got, tc.status, tc.code)
			if tc.method == http.MethodPost && got.header.Get("Allow") != "GET, PUT" {
				t.Fatal("missing exact allowed methods")
			}
		})
	}
	if after := ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE"); after != revision {
		t.Fatal("refused requests changed the selected revision")
	}
	native := f.native(region, "PutImageTagMutability",
		`{"repositoryName":"test/tag-settings","imageTagMutability":"IMMUTABLE_WITH_EXCLUSION","imageTagMutabilityExclusionFilters":[{"filterType":"WILDCARD","filter":"preview*"}]}`)
	if native.status != http.StatusOK {
		t.Fatalf("ordinary native exclusion mode did not remain available: %v", native.body)
	}
	ecrHTTPError(t, f.call(f.client, http.MethodGet, path, "", nil), http.StatusConflict, "ReadOnlySetting")
	f.delete(region)
}

func TestECRTagMutabilityHTTPRealAccessRoles(t *testing.T) {
	f := ecrHTTPFixtureBinding(t, false, false)
	region := ecrHTTPFixtureRegion
	path := ecrHTTPFixturePath(region)
	f.create(region)
	revision := ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE")
	anonymous := f.newClient()
	if got := f.call(anonymous, http.MethodGet, path, "", nil); got.status != http.StatusUnauthorized || got.header.Get("ETag") != "" {
		t.Fatalf("ordinary Access did not intercept anonymous request: %d", got.status)
	}
	issued := f.call(f.client, http.MethodPost, "/_simulator/v1/access", `{"Principal":"learner"}`,
		http.Header{"Content-Type": {"application/json"}, "Origin": {f.server.URL}})
	token, ok := issued.body["AccessToken"].(string)
	if issued.status != http.StatusOK || !ok || token == "" {
		t.Fatalf("participant fixture issuance failed: %d", issued.status)
	}
	participant := f.newClient()
	f.login(participant, token)
	ecrHTTPError(t, f.call(participant, http.MethodGet, path, "", nil), http.StatusForbidden, "AccessDenied")
	write := f.saveHeaders(revision)
	ecrHTTPError(t, f.call(participant, http.MethodPut, path, `{"imageTagMutability":"IMMUTABLE"}`, write), http.StatusForbidden, "AccessDenied")
	write["X-Simulator-Principal"] = []string{"learner"}
	ecrHTTPError(t, f.call(f.client, http.MethodPut, path, `{"imageTagMutability":"IMMUTABLE"}`, write), http.StatusForbidden, "AccessDenied")
	if after := ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE"); after != revision {
		t.Fatal("wrong role or selected identity changed the repository")
	}
	f.delete(region)
}

func TestECRTagMutabilityHTTPRequiresBoundDirectAccess(t *testing.T) {
	path := ecrHTTPFixturePath(ecrHTTPFixtureRegion)
	for _, tc := range []struct {
		name         string
		remote, bare bool
	}{
		{"no auth embedding", false, true},
		{"remote allowed configuration still bound loopback", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := ecrHTTPFixtureBinding(t, tc.remote, tc.bare)
			f.create(ecrHTTPFixtureRegion)
			ecrHTTPError(t, f.call(f.client, http.MethodGet, path, "", nil), http.StatusForbidden, "AccessDenied")
			f.delete(ecrHTTPFixtureRegion)
		})
	}
	f := ecrHTTPFixtureBinding(t, false, false)
	for _, addr := range []string{"0.0.0.0:4566", "127.0.0.1:0", "127.0.0.1:80", "[::1]:443"} {
		if _, err := newECRTagMutabilityHTTP(f.handler.editor, netip.MustParseAddrPort(addr)); err == nil {
			t.Fatalf("address %s should not admit standalone ECR", addr)
		}
	}
	r := httptest.NewRequest(http.MethodGet, f.server.URL+path, nil)
	r.RemoteAddr = "127.0.0.1:30770"
	ctx := context.WithValue(r.Context(), http.ServerContextKey, f.server.Config)
	ctx = context.WithValue(ctx, http.LocalAddrContextKey, f.server.Listener.Addr())
	ctx = provider.WithActor(ctx, provider.Actor{
		CredentialIdentity: core.Administrator, ExerciseIdentity: core.Administrator, CredentialRole: provider.CredentialOperator,
	})
	if !f.handler.admitted(r.WithContext(ctx)) {
		t.Fatal("invalid guard fixture")
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"scoped handoff", context.WithValue(ctx, consoleScopeKey{}, consoleScope{ParameterName: "/test", Region: ecrHTTPFixtureRegion})},
		{"no server provenance", context.WithValue(ctx, http.ServerContextKey, &http.Server{})},
		{"wrong bound listener", context.WithValue(ctx, http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.2"), Port: 30771})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if f.handler.admitted(r.WithContext(tc.ctx)) {
				t.Fatal("guard admitted the wrong direct host context")
			}
		})
	}
}

func TestECRTagMutabilityHTTPRefusesDeclaredRelays(t *testing.T) {
	f := ecrHTTPFixtureBinding(t, false, false)
	region := ecrHTTPFixtureRegion
	path := ecrHTTPFixturePath(region)
	f.create(region)
	revision := ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE")
	for _, h := range []struct{ name, value string }{
		{"Forwarded", "for=127.0.0.1"},
		{"x-FoRwArDeD-pOrT", "4566"},
		{"X-Forwarded-Proto", ""},
		{"Via", "1.1 fixture"},
	} {
		t.Run(h.name, func(t *testing.T) {
			ecrHTTPError(t, f.call(f.client, http.MethodGet, path, "", http.Header{h.name: {h.value}}),
				http.StatusForbidden, "AccessDenied")
			headers := f.saveHeaders(revision)
			headers[h.name] = []string{h.value}
			ecrHTTPError(t, f.call(f.client, http.MethodPut, path, `{"imageTagMutability":"IMMUTABLE"}`, headers),
				http.StatusForbidden, "AccessDenied")
		})
	}
	if after := ecrHTTPSettings(t, f.call(f.client, http.MethodGet, path, "", nil), region, "MUTABLE"); after != revision {
		t.Fatal("a request marked as relayed changed the directly read revision")
	}
	ecrHTTPSettings(t, f.call(f.client, http.MethodPut, path, `{"imageTagMutability":"IMMUTABLE"}`, f.saveHeaders(revision)), region, "IMMUTABLE")
	f.delete(region)
}
