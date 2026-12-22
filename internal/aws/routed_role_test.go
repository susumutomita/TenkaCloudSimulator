package aws

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRoutedRoleIssuer(t *testing.T) {
	const key, token = "ExampleRole01", "synthetic-only-session"
	now := time.Now().UTC().Truncate(time.Second)
	state := &emulatorRoleGrants{}
	role := func(expires time.Time) []byte {
		return fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>", key, token, expires.Format(time.RFC3339))
	}
	live := func(at time.Time) bool { _, live := state.find(key, token, at); return live }
	if state.remember(nil, nil, false, now) || state.remember(nil, role(now), false, now) || state.remember(nil, role(now.Add(13*time.Hour)), false, now) {
		t.Fatal("accepted invalid grant")
	}
	invalidGrant := bytes.Replace(role(now.Add(time.Minute)), []byte("<Expiration>"), []byte("<Expiration>invalid</Expiration><Expiration>"), 1)
	if state.remember(nil, invalidGrant, false, now) || !state.remember(nil, role(now.Add(time.Minute)), false, now) ||
		state.remember(nil, role(now.Add(time.Hour)), false, now) || live(now.Add(time.Minute)) {
		t.Fatal("incorrect grant lifetime")
	}
	original := signedSTSRequest(key, "synthetic signing input", token, now)
	original.URL = &url.URL{Path: "/"}
	original.TLS = &tls.ConnectionState{}
	var count atomic.Int32
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.Header.Get("Authorization") != original.Header.Get("Authorization") || r.Host != original.Host || r.Header.Get("X-Amz-Security-Token") != token {
			t.Error("caller signature or role was replaced")
		}
		http.Error(w, "issuer denied", 403)
	}))
	defer issuer.Close()
	router := &ServiceRoutes{roles: state, external: map[string]bool{"sts": true}, emulator: &localEmulator{host: issuer.Listener.Addr().String(), transport: issuer.Client().Transport.(*http.Transport)}}
	defer router.Close()
	for name, tc := range map[string]struct {
		change func(r *http.Request)
		status int
	}{
		"unissued token":  {func(r *http.Request) { r.Header.Set("X-Amz-Security-Token", "unissued") }, 403},
		"second token":    {func(r *http.Request) { r.Header.Add("X-Amz-Security-Token", token) }, 400},
		"cookie":          {func(r *http.Request) { r.Header.Set("Cookie", "browser=yes") }, 400},
		"local identity":  {func(r *http.Request) { r.Header.Set("X-Simulator-Principal", "operator") }, 400},
		"another service": {func(r *http.Request) { moveScope(r, "sts", "sns") }, 400},
		"a Tenka service": {func(r *http.Request) { moveScope(r, "sts", "iam") }, 400},
		"unsigned token":  {func(r *http.Request) { moveScope(r, ";x-amz-security-token", "") }, 403},
		"no TLS":          {func(r *http.Request) { r.TLS = nil }, 403},
		"another host":    {func(r *http.Request) { r.Host = "unrelated.invalid" }, 403},
		"invalid port":    {func(r *http.Request) { r.Host = "127.0.0.1:invalid" }, 403},
		"no port":         {func(r *http.Request) { r.Host = "127.0.0.1:0" }, 403},
	} {
		check := original.Clone(t.Context())
		tc.change(check)
		w := httptest.NewRecorder()
		if !router.ForwardEmulatorRole(w, check) || w.Code != tc.status || count.Load() != 0 {
			t.Errorf("%s: %d after %d issuer requests", name, w.Code, count.Load())
		}
	}
	if _, err := parseRequestSignature(original, router); err == nil {
		t.Fatal("emulator-issued role admitted as native")
	}
	w := httptest.NewRecorder()
	if !router.ForwardEmulatorRole(w, original) || w.Code != 403 || w.Body.String() != "issuer denied\n" || count.Load() != 1 {
		t.Fatal("issuer refusal not preserved")
	}
	native := signedSTSRequest("TCSIMOPERATOR", "synthetic", token, now)
	if router.ForwardEmulatorRole(httptest.NewRecorder(), native) {
		t.Fatal("native role sent to external owner")
	}
}

func moveScope(r *http.Request, old, replacement string) {
	r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), old, replacement, 1))
}

func TestRoutedRoleConfiguration(t *testing.T) {
	for _, flags := range [][]string{{"sts.assumed-roles=tenka"}, {"sts.assumed-roles=aws-emulator", "iam=tenka"}, {"sts.assumed-roles=aws-emulator", "sts.assumed-roles=aws-emulator"}} {
		if _, err := NewServiceRoutes(flags, ""); err == nil {
			t.Fatal("unbound issuer")
		}
	}
	s := &routedStacks{edge: true, plans: map[string]*routedPlan{"key": {region: "us-east-1", id: "idA", name: "stackA", changeID: "changeA"}}}
	reserved := func(service, body string) bool {
		held, err := s.reserved(t.Context(), service, "us-east-1", []byte(body))
		return held && err == nil
	}
	if !reserved("wafv2", "") || !reserved("cloudformation", "StackName=stackA") || reserved("cloudformation", "StackName=stackB") {
		t.Fatal("resource owner mismatch")
	}
}

func TestRoutedRoleCompositeReads(t *testing.T) {
	p := &routedPlan{region: "us-east-1", id: "idA", name: "stackA", changeID: "changeA", physical: map[string]string{"Dataset": "groupA"}}
	s := &routedStacks{plans: map[string]*routedPlan{"idA": p}}
	deniedIn := func(region, query string) bool {
		held, err := s.reserved(t.Context(), "cloudformation", region, []byte(query))
		return held && err == nil
	}
	denied := func(query string) bool { return deniedIn(p.region, query) }
	if denied("Action=ListStacks") || denied("Action=DescribeStackResources&PhysicalResourceId=groupB") {
		t.Fatal("unrelated reads blocked")
	}
	p.failed = true
	for _, query := range []string{
		"Action=DescribeStacks", "Action=ListStacks", "Action=DescribeStackResources&PhysicalResourceId=groupA",
		"Action=DescribeChangeSet&ChangeSetName=changeA", "Action=ListStacks&Action=DeleteStack",
	} {
		if !denied(query) || deniedIn("us-west-2", "Action=ListStacks") {
			t.Fatal("composite read scope", query)
		}
	}
}

// A caller who cannot sign for the role learns nothing about composite stacks
// and waits for none of them.
func TestASignatureIsCheckedBeforeCompositeStacks(t *testing.T) {
	const key, secret, token = "ExampleRole01", "synthetic-role-secret", "synthetic-only-session"
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	routes.stacks = &routedStacks{plans: map[string]*routedPlan{"key": {region: "us-east-1", id: "idA", name: "stackA", changeID: "changeA"}}}
	grantRole(t, routes, signer{key, secret, token}, time.Now().Add(time.Hour))
	release, err := routes.stacks.mu.write(t.Context()) // A stack is changing.
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	answered := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		routes.ForwardEmulatorRole(w, roleRequest(t.Context(), signer{key, "another secret", token}, "cloudformation", "", "Action=DescribeStacks&StackName=stackA", time.Now()))
		answered <- w.Code
	}()
	select {
	case code := <-answered:
		if code != http.StatusForbidden || len(f.calls) != 0 {
			t.Errorf("HTTP %d, calls %v", code, f.calls)
		}
	case <-time.After(5 * time.Second):
		t.Error("a wrong signature waited for a composite stack")
	}
}

func TestAnExpiredGrantSignsNothing(t *testing.T) {
	const key, secret, token = "ExampleRole01", "synthetic-role-secret", "synthetic-only-session"
	for name, form := range map[string]url.Values{
		"a slow template":    {"Action": {"CreateStack"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/app/t.json"}},
		"a slow preparation": {"Action": {"CreateStack"}, "StackName": {"s"}, "TemplateBody": {testTemplate(testPool)}},
	} {
		f := newFakeEmulator(t)
		f.secrets[key] = secret
		f.objects["/templates/app/t.json"] = testTemplate(testPool)
		routes := provisioningRoutes(t, f)
		end := time.Now().Add(300 * time.Millisecond)
		f.more = func(_ http.ResponseWriter, _ *http.Request, operation string, _ url.Values, _ []byte) bool {
			if operation == "GET /templates/app/t.json" || operation == "Subscribe" {
				time.Sleep(time.Until(end.Add(50 * time.Millisecond)))
			}
			return false
		}
		grantRole(t, routes, signer{key, secret, token}, end)
		w := httptest.NewRecorder()
		if !routes.ForwardEmulatorRole(w, roleRequest(t.Context(), signer{key, secret, token}, "cloudformation", "", form.Encode(), time.Now())) || w.Code == http.StatusOK || f.called("CreateStack") != 0 {
			t.Errorf("%s: HTTP %d %s, calls %v", name, w.Code, w.Body, f.calls)
		}
	}
}
