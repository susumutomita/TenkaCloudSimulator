package aws

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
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
		"another address": {func(r *http.Request) { r.Host = "127.0.0.2:443" }, 403},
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
	// Until a stack is complete, each such ID can belong to it. This also withholds
	// the resources and the operations of other stacks.
	for _, query := range []string{"Action=DescribeStackResources&PhysicalResourceId=groupA", "Action=DescribeStackResources&PhysicalResourceId=groupB", "Action=DescribeEvents&OperationId=one"} {
		if !denied(query) {
			t.Fatal("a part of an unfinished stack was shown", query)
		}
	}
	if denied("Action=DescribeStackResources&StackName=stackB") || denied("Action=DescribeEvents&StackName=stackB") {
		t.Fatal("a named stack was withheld")
	}
	p.created = "2026-01-01T00:00:00Z"
	if denied("Action=ListStacks") || denied("Action=DescribeStackResources&PhysicalResourceId=groupB") || denied("Action=DescribeEvents&OperationId=one") {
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
	release, err := routes.stacks.mu.write(briefly(t)) // A stack is changing.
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

// The queue stamps and holds messages of a limited session after its end.
func TestTheEndOfALimitedSessionIsRemembered(t *testing.T) {
	now, grants := time.Now(), &emulatorRoleGrants{}
	grant := func(key, session string, at time.Time) {
		t.Helper()
		if !grants.remember([]byte("Action=AssumeRole&Policy=p"), issuedSession(key, session, at.Add(time.Minute)), false, at) {
			t.Fatal("no grant")
		}
	}
	grant("ASIALIMITED00001", "AROATESTROLE0001:tides", now)
	end := now.Add(time.Minute)
	grant("ASIALIMITED00002", "AROATESTROLE0001:other", end.Add(5*egressPatience))
	if !grants.limits("AROATESTROLE0001:tides", end) {
		t.Error("the session was forgotten while its messages can wait")
	}
	grant("ASIALIMITED00003", "AROATESTROLE0001:third", end.Add(11*egressPatience))
	if grants.limits("AROATESTROLE0001:tides", end) {
		t.Error("the session was never forgotten")
	}
}

// lateBody is a request body whose end arrives after a time.
type lateBody struct {
	io.Reader
	until time.Time
}

func (b lateBody) Read(data []byte) (int, error) {
	time.Sleep(time.Until(b.until))
	return b.Reader.Read(data)
}

func TestAGrantThatEndsBeforeTheBodyIsRefused(t *testing.T) {
	as := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	f := newFakeEmulator(t)
	routes := provisioningRoutes(t, f)
	end := time.Now().Add(300 * time.Millisecond)
	grantRole(t, routes, as, end)
	r := roleRequest(t.Context(), as, "cloudformation", "", "Action=DeleteStack&StackName=s", time.Now())
	r.Body = io.NopCloser(lateBody{r.Body, end.Add(50 * time.Millisecond)})
	w := httptest.NewRecorder()
	if !routes.ForwardEmulatorRole(w, r) || w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Invalid local role request.") || len(f.calls) != 0 {
		t.Errorf("HTTP %d %s, calls %v", w.Code, w.Body, f.calls)
	}
}

// A composite stack can hold a request until the grant of its role has ended.
func TestAGrantThatEndsDuringAWaitSignsNothing(t *testing.T) {
	as := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	for name, form := range map[string]url.Values{
		"a question":           {"Action": {"DescribeStacks"}, "StackName": {"s"}},
		"an unchanged request": {"Action": {"DeleteStack"}, "StackName": {"s"}},
		"a prepared request":   createStack(testTemplate(testPool)),
		"a template read":      {"Action": {"CreateStack"}, "StackName": {"s"}, "TemplateURL": {"https://s3.us-east-1.amazonaws.com/templates/t.json"}},
	} {
		f := newFakeEmulator(t)
		f.objects["/templates/t.json"] = testTemplate(testPool)
		routes := compositeRoutes(t, f, provision.Types)
		end := time.Now().Add(300 * time.Millisecond)
		grantRole(t, routes, as, end)
		release, err := routes.stacks.mu.write(briefly(t)) // Another stack is changing.
		if err != nil {
			t.Fatal(err)
		}
		answered := make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			routes.ForwardEmulatorRole(w, roleRequest(t.Context(), as, "cloudformation", "", form.Encode(), time.Now()))
			answered <- w.Code
		}()
		time.Sleep(time.Until(end.Add(50 * time.Millisecond)))
		release()
		if code := soon(t, name, answered); code < 400 || len(f.calls) != 0 || routes.channel.reads() {
			t.Errorf("%s: HTTP %d, calls %v", name, code, f.calls)
		}
	}
	// Nothing is signed for a caller whose time is over. There is no transport
	// here that could stop a signed request.
	ended, stop := context.WithCancel(t.Context())
	stop()
	if _, err := (&localEmulator{host: "127.0.0.1:1"}).signed(ended, as, "us-east-1", "cloudformation", http.MethodPost, "/", nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a request after the end: %v", err)
	}
	relayed := httptest.NewRequest(http.MethodPost, "/", nil)
	if _, err := (&localEmulator{host: "127.0.0.1:1"}).relay(ended, relayed, sdkSignature{service: "cloudformation"}, &as, "", nil, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("a relayed request after the end: %v", err)
	}
	routes := provisioningRoutes(t, newFakeEmulator(t))
	if err := routes.channel.expect(ended, "us-east-1", url.Values{"Action": {"DescribeStacks"}}, nil); !errors.Is(err, context.Canceled) || routes.channel.reads() {
		t.Errorf("a look for the queue after the end: %v", err)
	}
}

func TestOnlyS3KeepsSignedMetadataInHeaders(t *testing.T) {
	role := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	metadata := map[string]string{"Cache-Control": "no-cache", "Content-Disposition": "inline;  filename=a", "Content-Language": "en", "Expires": "Thu, 01 Jan 2099 00:00:00 GMT"}
	front, routes, secret, seen := relayFront(t, []string{"s3", "sqs"}, nil)
	grantRole(t, routes, role, time.Now().Add(time.Hour))
	body := []byte("{}")
	for _, test := range []struct {
		service, method, path, query string
		signed                       bool
	}{
		{"s3", http.MethodPut, "/bucket/dir/key", "x-id=PutObject", true}, {"sqs", http.MethodPost, "/", "", true},
		// Somebody on the way could have added what the client did not sign.
		{"s3", http.MethodPut, "/bucket/dir/key", "x-id=PutObject", false},
	} {
		for identity, as := range map[string]struct{ caller, sender signer }{
			"role":     {role, role},
			"operator": {signer{key: "TCSIMOPERATOR", secret: secret}, signer{key: routes.emulator.key, secret: routes.emulator.secret}},
		} {
			headers := map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Content-Sha256": payloadHash(body)}
			if as.caller.token != "" {
				headers["X-Amz-Security-Token"] = as.caller.token
			}
			if test.service == "sqs" {
				headers["X-Amz-Target"] = "AmazonSQS.ListQueues"
			}
			if test.signed {
				maps.Copy(headers, metadata)
			}
			r := signedAs(as.caller.key, as.caller.secret, test.service, test.method, test.path+"?"+test.query, test.path, test.query, headers, body)
			for name, value := range metadata {
				r.Header.Set(name, value)
			}
			if status, _, answer := deliver(t, front, r); status != http.StatusOK {
				t.Fatalf("%s as the %s: HTTP %d %s", test.service, identity, status, answer)
			}
			got := seen()[len(seen())-1]
			for name, value := range metadata {
				if want := map[bool]string{true: value}[test.service == "s3" && test.signed]; got.header.Get(name) != want {
					t.Errorf("%s as the %s, signed %v: %s is %q, want %q", test.service, identity, test.signed, name, got.header.Get(name), want)
				}
			}
			if got.header.Get("Content-Type") != "application/x-amz-json-1.0" {
				t.Errorf("%s as the %s lost its content type", test.service, identity)
			}
			received := httptest.NewRequest(got.method, got.uri, nil)
			received.Host, received.Header = got.host, got.header
			if !strings.Contains(got.header.Get("Authorization"), "Credential="+as.sender.key+"/") {
				t.Errorf("%s as the %s: another signer: %s", test.service, identity, got.header.Get("Authorization"))
			}
			// No SDK signs these headers for the other service.
			if err := checkSignature(received, body, as.sender.secret); test.service == "s3" && err != nil {
				t.Errorf("%s as the %s, signed %v: %v", test.service, identity, test.signed, err)
			}
		}
	}
}

// A signature names a Region of the simulator. Another one is no signature.
func TestTheRegionOfASignature(t *testing.T) {
	read := func(region string) (string, error) {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMOPERATOR/20261128/"+region+"/ssm/aws4_request, SignedHeaders=host, Signature="+strings.Repeat("0", 64))
		signature, err := parseSDKSignature(r)
		return signature.region, err
	}
	for _, region := range Regions {
		if got, err := read(region); got != region || err != nil {
			t.Errorf("%s: %q, %v", region, got, err)
		}
	}
	for _, region := range []string{"eu-north-1", "", "US-EAST-1"} {
		if got, err := read(region); err == nil {
			t.Errorf("%q is accepted as %q", region, got)
		}
	}
}
