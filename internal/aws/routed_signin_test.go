package aws

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

const archivePool = `{"UserPool":{"Id":"us-east-1_Archive","Arn":"arn:archive","Domain":"archive","UserPoolTags":{"` + cognitoidp.PoolMFATag + `":"true"}}}`

// signInEmulator records the calls of one emulator that owns the pools.
func signInEmulator(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, target, body string)) *localEmulator {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		answer(w, r, strings.TrimPrefix(r.Header.Get("X-Amz-Target"), routeTargets["cognito-idp"]), string(body))
	}))
	t.Cleanup(server.Close)
	return &localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)}
}

func TestFederationRouteNeedsItsNeighbours(t *testing.T) {
	complete := []string{"*=aws-emulator", "browser.endpoints=aws-emulator", "cloudfront.viewers=aws-emulator"}
	for name, tc := range map[string]struct {
		flags   []string
		message string
	}{
		"owned by aws":    {append(complete, "cognito.federation=aws-emulator"), "expected one cognito.federation=tenka"},
		"twice":           {append(complete, "cognito.federation=tenka", "cognito.federation=tenka"), "expected one cognito.federation=tenka"},
		"without browser": {[]string{"*=aws-emulator", "cognito.federation=tenka"}, "requires browser endpoints"},
		"without lambda":  {append(complete, "lambda=tenka", "cognito.federation=tenka"), "requires browser endpoints and Lambda"},
		// The remaining failure is the missing emulator, not the combination.
		"complete": {append(complete, "cognito.federation=tenka"), "--aws-emulator-dir"},
	} {
		if _, err := NewServiceRoutes(tc.flags, ""); err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var none *ServiceRoutes
	if err := none.ConfigureFederation(nil); err != nil {
		t.Fatal(err)
	}
	if none.ConfigureFederation([]string{"ca.pem"}) == nil {
		t.Fatal("accepted an authority without a sign-in that uses it")
	}
	if _, err := (&ServiceRoutes{browser: true}).OpenFederatedSignIn("https://127.0.0.1:4000"); err == nil {
		t.Fatal("opened a sign-in that the delegation leaves to the emulator")
	}
}

func TestDelegationPolicyExposesTheFederatedSignIn(t *testing.T) {
	expose := `permit (principal == Emulator::"aws", action == Action::"expose", resource) when { [Feature::"browser.endpoints", Feature::"cloudfront.viewers"].contains(resource) };`
	for document, want := range map[string]bool{
		delegateAll + expose: false,
		delegateAll + expose + `permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"cognito.federation");`: true,
	} {
		routes, err := policyRoutes(t, document)
		if err != nil || strings.Contains(strings.Join(routes, " "), "cognito.federation=tenka") != want {
			t.Errorf("routes %v, error %v", routes, err)
		}
	}
}

func TestBrowserEndpointsMoveAFederatedSignInToItsOrigin(t *testing.T) {
	const host = "books.auth.us-east-1.amazoncognito.com"
	const callback = "redirect_uri=https%3A%2F%2F127.0.0.1%3A4321%2Freturn"
	const emulator, tenka = "https://127.0.0.1:23456/books", "https://127.0.0.1:24567/books"
	for _, tc := range []struct{ signIn, path, want string }{
		{"https://127.0.0.1:24567", "/oauth2/authorize?identity_provider=Dir&" + callback, tenka},
		{"https://127.0.0.1:24567", "/oauth2/authorize?" + callback, emulator},
		{"", "/oauth2/authorize?identity_provider=Dir&" + callback, emulator},
		{"https://127.0.0.1:24567", "/logout?client_id=c&logout_uri=u", tenka},
		{"", "/logout?client_id=c&logout_uri=u", ""},
		{"https://127.0.0.1:24567", "/oauth2/authorize?identity_provider=Dir&redirect_uri=https://other.invalid/", ""},
	} {
		b := BrowserEndpoints{emulator: &localEmulator{host: "127.0.0.1:23456"}, signIn: tc.signIn, domains: map[string]string{host: "books"}, origins: map[string]string{"127.0.0.1:4321": "A1"}}
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r.Host, r.TLS = host, &tls.ConnectionState{ServerName: host}
		w := httptest.NewRecorder()
		b.ServeHTTP(w, r)
		location := w.Header().Get("Location")
		if tc.want == "" && (location != "" || w.Code < 400) || tc.want != "" && (location != tc.want+tc.path || w.Code/100 != 3) {
			t.Errorf("%s with %q: %d %s", tc.path, tc.signIn, w.Code, location)
		}
	}
}

func TestSigningCertificateComesFromTheSignIn(t *testing.T) {
	routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, browser: true, federation: true}
	routes.emulator = signInEmulator(t, func(w http.ResponseWriter, _ *http.Request, target, body string) {
		switch {
		case !strings.Contains(body, "us-east-1_Archive"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"ResourceNotFoundException"}`)
		case target == "DescribeUserPool":
			_, _ = io.WriteString(w, archivePool)
		default:
			_, _ = io.WriteString(w, `{"Certificate":"emulator"}`)
		}
	})
	ask := func(operation, pool string) (string, string) {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"UserPoolId":"`+pool+`"}`))
		r.Header.Set("Content-Type", cognitoMedia)
		r.Header.Set("X-Amz-Target", routeTargets["cognito-idp"]+operation)
		signature := sdkSignature{key: "TCSIMOPERATOR", service: "cognito-idp", region: "us-east-1", date: "20261222", scope: "20261222/us-east-1/cognito-idp/aws4_request", headers: "content-type;x-amz-target"}
		w := httptest.NewRecorder()
		if !routes.Forward(w, r.WithContext(context.WithValue(r.Context(), routedSignatureKey{}, signature))) {
			t.Fatal("the request was not routed")
		}
		return w.Body.String(), w.Header().Get("X-Simulator-AWS-Backend")
	}
	if body, owner := ask("GetSigningCertificate", "us-east-1_Archive"); !strings.Contains(body, "emulator") || owner != "aws-emulator" {
		t.Fatalf("before the sign-in: %s %s", owner, body)
	}
	if _, err := routes.OpenFederatedSignIn("https://127.0.0.1:4000"); err != nil {
		t.Fatal(err)
	}
	body, owner := ask("GetSigningCertificate", "us-east-1_Archive")
	var answer struct{ Certificate string }
	if err := json.Unmarshal([]byte(body), &answer); err != nil || owner != "tenka" || answer.Certificate != routes.signIn.SigningCertificate() {
		t.Fatalf("%s %s", owner, body)
	}
	if der, err := base64.StdEncoding.DecodeString(answer.Certificate); err != nil || len(der) == 0 {
		t.Fatal(err)
	}
	if body, owner := ask("GetSigningCertificate", "us-east-1_Missing"); !strings.Contains(body, "ResourceNotFoundException") || owner != "aws-emulator" {
		t.Fatalf("unknown pool: %s %s", owner, body)
	}
	if body, owner := ask("ListIdentityProviders", "us-east-1_Archive"); !strings.Contains(body, "emulator") || owner != "aws-emulator" {
		t.Fatalf("another operation: %s %s", owner, body)
	}
}

func TestRoutedPoolCallsWaitForASignIn(t *testing.T) {
	const key, token = "ExampleRole01", "synthetic-only-session"
	called := make(chan string, 1)
	emulator := signInEmulator(t, func(w http.ResponseWriter, _ *http.Request, target, _ string) {
		called <- target
		_, _ = io.WriteString(w, `{}`)
	})
	roles := &emulatorRoleGrants{grants: map[[32]byte]roleGrant{roleGrantID(key, token): {until: time.Now().Add(time.Hour)}}}
	routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, emulator: emulator, roles: roles}
	now := time.Now().UTC()
	signature := sdkSignature{service: "cognito-idp", region: "us-east-1", date: now.Format("20060102"), headers: "content-type;host;x-amz-date;x-amz-security-token;x-amz-target"}
	signature.scope = signature.date + "/us-east-1/cognito-idp/aws4_request"
	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:443/", strings.NewReader(`{}`))
		r.URL, r.TLS = &url.URL{Path: "/"}, &tls.ConnectionState{}
		r.Header = http.Header{"Content-Type": {cognitoMedia}, "X-Amz-Date": {now.Format("20060102T150405Z")}, "X-Amz-Target": {routeTargets["cognito-idp"] + "ListUserPools"}}
		return r
	}
	operator := func(w http.ResponseWriter) bool {
		s := signature
		s.key = "TCSIMOPERATOR"
		r := request()
		return routes.Forward(w, r.WithContext(context.WithValue(r.Context(), routedSignatureKey{}, s)))
	}
	role := func(w http.ResponseWriter) bool {
		r := request()
		r.Header.Set("X-Amz-Security-Token", token)
		signLikeSDK(r, signer{key, "synthetic-role-secret", token}, signature, []byte(`{}`))
		return routes.ForwardEmulatorRole(w, r)
	}
	for name, call := range map[string]func(http.ResponseWriter) bool{"operator": operator, "role": role} {
		release := emulatorPools{emulator}.Reserve()
		done := make(chan string)
		go func() {
			w := httptest.NewRecorder()
			done <- fmt.Sprint(call(w), w.Code)
		}()
		select {
		case <-called:
			t.Fatalf("a call of the %s reached the pools during a sign-in", name)
		case answer := <-done:
			t.Fatalf("the call of the %s ended early: %s", name, answer)
		case <-time.After(50 * time.Millisecond):
		}
		release()
		if answer := <-done; answer != "true 200" || <-called != "ListUserPools" {
			t.Fatalf("the waiting call of the %s was lost: %s", name, answer)
		}
	}
}

func TestInventoryRestoresAnInterruptedSignIn(t *testing.T) {
	mode, marked, calls := "OPTIONAL", true, []string{}
	emulator := signInEmulator(t, func(w http.ResponseWriter, r *http.Request, target, body string) {
		if target != "" {
			calls = append(calls, target)
		}
		switch {
		case r.URL.Path == viewerListPath:
			_, _ = io.WriteString(w, inventoryFixture)
		case r.URL.Path == "/restapis":
			_, _ = io.WriteString(w, `{"item":[]}`)
		case r.URL.Path == "/v2/apis":
			_, _ = io.WriteString(w, `{"items":[]}`)
		case target == "ListUserPools":
			_, _ = io.WriteString(w, `{"UserPools":[{"Id":"us-east-1_Archive"}]}`)
		case target == "DescribeUserPool" && marked:
			_, _ = io.WriteString(w, archivePool)
		case target == "DescribeUserPool":
			_, _ = io.WriteString(w, strings.Replace(archivePool, cognitoidp.PoolMFATag, "team", 1))
		case target == "SetUserPoolMfaConfig":
			mode = "ON"
			_, _ = io.WriteString(w, `{}`)
		case target == "GetUserPoolMfaConfig":
			_, _ = io.WriteString(w, `{"MfaConfiguration":"`+mode+`"}`)
		case target == "UntagResource" && strings.Contains(body, "arn:archive"):
			marked = false
		default:
			t.Errorf("unexpected %s %s", target, r.URL.Path)
		}
	})
	routes := &ServiceRoutes{emulator: emulator, viewers: true, browser: true}
	release := emulatorPools{emulator}.Reserve()
	if _, err := routes.BrowserInventory(t.Context()); err != nil || mode != "OPTIONAL" || !marked {
		t.Fatalf("the inventory disturbed a sign-in in progress: %v %s", err, mode)
	}
	release()
	if _, err := routes.BrowserInventory(t.Context()); err != nil || mode != "ON" || marked {
		t.Fatalf("not restored: %v %s", err, mode)
	}
	calls = nil
	if _, err := routes.BrowserInventory(t.Context()); err != nil || strings.Contains(strings.Join(calls, " "), "Mfa") {
		t.Fatalf("changed an unmarked pool: %v %v", err, calls)
	}
}

func TestEmulatorPoolsTranslatesItsAnswers(t *testing.T) {
	pools := emulatorPools{signInEmulator(t, func(w http.ResponseWriter, r *http.Request, target, body string) {
		switch {
		case target == "AdminGetUser":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"com.example#UserNotFoundException","message":"no user"}`)
		case r.URL.Path == "/2015-03-31/functions/guard/invocations" && strings.Contains(r.Header.Get("Authorization"), "/lambda/") && body == `{"v":1}`:
			if r.URL.Query().Get("Qualifier") == "live" {
				w.Header().Set("X-Amz-Function-Error", "Unhandled")
			}
			_, _ = io.WriteString(w, `{"errorMessage":"no"}`)
		case r.URL.Path == "/2015-03-31/functions/gone/invocations":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/books/login" && r.URL.RawQuery == "client_id=c" && body == "password=p&username=u" && r.Header.Get("Authorization") == "":
			http.Redirect(w, r, "https://127.0.0.1:1/cb?code=x", http.StatusFound)
		default:
			_, _ = io.WriteString(w, "the page again")
		}
	})}
	var failure cognitoidp.OwnerFailure
	if err := pools.Pool(t.Context(), "AdminGetUser", nil, nil); !errors.As(err, &failure) || failure.Code != "UserNotFoundException" || failure.Message != "no user" {
		t.Fatalf("%v", err)
	}
	const guard = "arn:aws:lambda:us-east-1:000000000000:function:guard"
	for function, wantFailed := range map[string]bool{guard: false, guard + ":live": true} {
		answer, failed, err := pools.Trigger(t.Context(), function, []byte(`{"v":1}`))
		if err != nil || failed != wantFailed || string(answer) != `{"errorMessage":"no"}` {
			t.Errorf("%s: %s %v %v", function, answer, failed, err)
		}
	}
	for _, function := range []string{"guard", "arn:aws:lambda:eu-west-1:000000000000:function:guard", "arn:aws:sns:us-east-1:000000000000:function:guard", "arn:aws:lambda:us-east-1:000000000000:function:gone"} {
		if _, _, err := pools.Trigger(t.Context(), function, []byte(`{"v":1}`)); err == nil {
			t.Errorf("ran %s", function)
		}
	}
	form := url.Values{"username": {"u"}, "password": {"p"}}
	if u, err := pools.SignIn(t.Context(), "books", url.Values{"client_id": {"c"}}, form); err != nil || u.Query().Get("code") != "x" {
		t.Fatalf("%v %v", u, err)
	}
	if u, err := pools.SignIn(t.Context(), "books", nil, form); err == nil {
		t.Fatalf("a page without a code gave %v", u)
	}
}

func TestMetadataAuthoritiesAppearLater(t *testing.T) {
	name := filepath.Join(t.TempDir(), "ca.pem")
	read := metadataAuthorities([]string{name})
	if _, err := read(); err == nil {
		t.Fatal("no authority exists yet")
	}
	if err := os.WriteFile(name, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(); err == nil {
		t.Fatal("accepted a file without a certificate")
	}
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	if err := os.WriteFile(name, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(); err != nil {
		t.Fatal(err)
	}
	if _, err := metadataAuthorities([]string{filepath.Join(t.TempDir(), "later.pem"), name})(); err != nil {
		t.Fatal("one provider that has not started hides the other: ", err)
	}
	if _, err := metadataAuthorities([]string{name, t.TempDir()})(); err == nil {
		t.Fatal("accepted a directory")
	}
}
