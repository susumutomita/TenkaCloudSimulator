package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	state := &emulatorRoleGrants{until: make(map[[32]byte]time.Time)}
	role := func(expires time.Time) []byte {
		return fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>", key, token, expires.Format(time.RFC3339))
	}
	if state.remember(nil, now) || state.remember(role(now), now) || state.remember(role(now.Add(13*time.Hour)), now) {
		t.Fatal("accepted invalid grant")
	}
	invalidGrant := bytes.Replace(role(now.Add(time.Minute)), []byte("<Expiration>"), []byte("<Expiration>invalid</Expiration><Expiration>"), 1)
	if state.remember(invalidGrant, now) || !state.remember(role(now.Add(time.Minute)), now) ||
		state.remember(role(now.Add(time.Hour)), now) || state.issued(key, token, now.Add(time.Minute)) {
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
	for _, invalid := range []func(r *http.Request){
		func(r *http.Request) { r.Header.Set("X-Amz-Security-Token", "unissued") },
		func(r *http.Request) { r.Header.Set("Cookie", "browser=yes") },
		func(r *http.Request) { r.Header.Set("X-Simulator-Principal", "operator") },
		func(r *http.Request) { r.TLS = nil },
		func(r *http.Request) { r.Host = "unrelated.invalid" },
		func(r *http.Request) { r.Host = "127.0.0.1:invalid" },
		func(r *http.Request) { r.Host = "127.0.0.1:0" },
	} {
		check := original.Clone(t.Context())
		invalid(check)
		w := httptest.NewRecorder()
		if !router.ForwardEmulatorRole(w, check) || w.Code != 403 || count.Load() != 0 {
			t.Fatal("unbound or mixed identity reached the delegated issuer")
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
		release, err := routes.stacks.mu.write(t.Context()) // Another stack is changing.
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
	routes := provisioningRoutes(t, newFakeEmulator(t))
	if err := routes.channel.expect(ended, "us-east-1", url.Values{"Action": {"DescribeStacks"}}, nil); !errors.Is(err, context.Canceled) || routes.channel.reads() {
		t.Errorf("a look for the queue after the end: %v", err)
	}
}

func TestOnlyS3KeepsSignedMetadataInHeaders(t *testing.T) {
	const key, secret, token = "ExampleRole01", "synthetic-role-secret", "synthetic-only-session"
	metadata := map[string]string{"Cache-Control": "no-cache", "Content-Disposition": "inline;  filename=a", "Content-Language": "en", "Expires": "Thu, 01 Jan 2099 00:00:00 GMT"}
	var got http.Header
	var unsigned error
	signedBy := signer{}
	backend := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got = r.Header
		body, _ := io.ReadAll(r.Body)
		if unsigned = checkSignature(r, body, signedBy.secret); !strings.Contains(got.Get("Authorization"), "Credential="+signedBy.key+"/") {
			unsigned = fmt.Errorf("another signer: %s", got.Get("Authorization"))
		}
	}))
	defer backend.Close()
	routes := &ServiceRoutes{external: map[string]bool{"s3": true, "sqs": true}, roles: &emulatorRoleGrants{until: map[[32]byte]time.Time{}},
		emulator: &localEmulator{host: backend.Listener.Addr().String(), key: "EmulatorOperator", secret: "s", transport: backend.Client().Transport.(*http.Transport)}}
	grantRole(t, routes, signer{key, secret, token}, time.Now().Add(time.Hour))
	const metadataNames, otherNames = "cache-control;content-disposition;content-language;content-type;expires;", "host;x-amz-content-sha256;x-amz-date;x-amz-security-token"
	for _, test := range []struct{ service, method, path, query, names string }{
		{"s3", http.MethodPut, "/bucket/dir/key", "x-id=PutObject", metadataNames}, {"sqs", http.MethodPost, "/", "", metadataNames},
		// Somebody on the way could have added what the client did not sign.
		{"s3", http.MethodPut, "/bucket/dir/key", "x-id=PutObject", "content-type;"},
	} {
		now := time.Now().UTC()
		s := sdkSignature{service: test.service, region: "us-east-1", date: now.Format("20060102"), headers: test.names + otherNames}
		s.scope = s.date + "/us-east-1/" + test.service + "/aws4_request"
		r := httptest.NewRequest(test.method, "https://127.0.0.1:443"+test.path, strings.NewReader("{}"))
		r.URL, r.TLS = &url.URL{Path: test.path, RawQuery: test.query}, &tls.ConnectionState{}
		digest := sha256.Sum256([]byte("{}"))
		r.Header = http.Header{"Content-Type": {"application/x-amz-json-1.0"}, "X-Amz-Date": {now.Format("20060102T150405Z")}, "X-Amz-Security-Token": {token}, "X-Amz-Content-Sha256": {hex.EncodeToString(digest[:])}}
		if test.service == "sqs" {
			r.Header.Set("X-Amz-Target", "AmazonSQS.ListQueues")
		}
		for name, value := range metadata {
			r.Header.Set(name, value)
		}
		role := signer{key, secret, token}
		signLikeSDK(r, role, s, []byte("{}"))
		operator := s
		operator.headers = strings.Replace(s.headers, ";x-amz-security-token", "", 1)
		for identity, forward := range map[string]func(){
			"role": func() {
				signedBy = role
				w := httptest.NewRecorder()
				if !routes.ForwardEmulatorRole(w, r) || w.Code != http.StatusOK {
					t.Errorf("%s: HTTP %d %s", test.service, w.Code, w.Body)
				}
			},
			"operator": func() {
				signedBy = signer{key: "EmulatorOperator", secret: "s"}
				response, err := routes.emulator.send(t.Context(), operator, test.method, test.path, test.query, r.Header, []byte("{}"))
				if err != nil {
					t.Fatal(err)
				}
				_ = response.Body.Close()
			},
		} {
			got = nil
			forward()
			for name, value := range metadata {
				if want := map[bool]string{true: value}[test.service == "s3" && test.names == metadataNames]; got.Get(name) != want {
					t.Errorf("%s as the %s, signed %s: %s is %q, want %q", test.service, identity, test.names, name, got.Get(name), want)
				}
			}
			if got.Get("Content-Type") != "application/x-amz-json-1.0" {
				t.Errorf("%s as the %s lost its content type", test.service, identity)
			}
			// No SDK signs these headers for the other service.
			if test.service == "s3" && unsigned != nil {
				t.Errorf("%s as the %s: %v", test.service, identity, unsigned)
			}
		}
	}
}
