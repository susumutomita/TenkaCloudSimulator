package aws

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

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

// briefly bounds a call that would wait without end if a turn got lost.
func briefly(t *testing.T) context.Context {
	ctx, done := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(done)
	return ctx
}

// left waits in a handler until its caller has gone.
func left(t *testing.T, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
		t.Errorf("%s %s: the caller has not left after five seconds", r.Method, r.URL.Path)
	}
}

// report gives a value of a handler to the test. A handler that waited for a
// place would keep its server from closing.
func report[T any](t *testing.T, what string, values chan<- T, value T) {
	select {
	case values <- value:
	default:
		t.Errorf("%s: one more than expected, %v", what, value)
	}
}

// enterPools waits for a turn at the pools, but not without end.
func enterPools(t *testing.T, emulator *localEmulator) (release func(), err error) {
	return emulator.pools.read(briefly(t))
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
	calls := 0
	routes.emulator = signInEmulator(t, func(w http.ResponseWriter, _ *http.Request, _, body string) {
		if calls++; !strings.Contains(body, "us-east-1_Archive") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"ResourceNotFoundException"}`)
			return
		}
		_, _ = io.WriteString(w, `{"Certificate":"emulator"}`)
	})
	const key, token = "ExampleRole01", "synthetic-only-session"
	routes.roles = &emulatorRoleGrants{grants: map[[32]byte]roleGrant{roleGrantID(key, token): {until: time.Now().Add(time.Hour)}}}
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
	// The emulator checks the permissions of a role. Its answer changes too.
	now := time.Now().UTC()
	r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:443/", nil)
	r.URL, r.TLS = &url.URL{Path: "/"}, &tls.ConnectionState{}
	r.Header = http.Header{"Content-Type": {cognitoMedia}, "X-Amz-Date": {now.Format("20060102T150405Z")}, "X-Amz-Security-Token": {token}, "X-Amz-Target": {routeTargets["cognito-idp"] + "GetSigningCertificate"}}
	input := `{"UserPoolId":"us-east-1_Archive"}`
	r.Body = io.NopCloser(strings.NewReader(input))
	signature := sdkSignature{service: "cognito-idp", region: "us-east-1", date: now.Format("20060102"), headers: "content-type;host;x-amz-date;x-amz-security-token;x-amz-target"}
	signature.scope = signature.date + "/us-east-1/cognito-idp/aws4_request"
	signLikeSDK(r, signer{key, "synthetic-role-secret", token}, signature, []byte(input))
	calls = 0
	w := httptest.NewRecorder()
	if !routes.ForwardEmulatorRole(w, r) || w.Code != http.StatusOK || w.Body.String() != body || calls != 1 {
		t.Fatalf("role: %d %s after %d calls", w.Code, w.Body, calls)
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
		report(t, "a call", called, target)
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
		_, release, err := emulatorPools{emulator}.Reserve(briefly(t))
		if err != nil {
			t.Fatal(err)
		}
		release = sync.OnceFunc(release)
		t.Cleanup(release)
		done := make(chan string, 1)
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
		if answer := soon(t, name, done); answer != "true 200" || soon(t, name, called) != "ListUserPools" {
			t.Fatalf("the waiting call of the %s was lost: %s", name, answer)
		}
	}
}

// interrupted is an emulator with pools that a stopped process left behind.
type interrupted struct {
	mu     sync.Mutex
	modes  map[string]string // pool to MFA mode
	marks  map[string]string // pool to the value of the mark
	calls  []string
	broken map[string]int    // operation to the number of calls that fail
	answer map[string]string // operation, or operation and pool, to the next answer
	cycle  int               // how often the page 9 names itself as the next one
	delay  time.Duration     // before each answer
	fails  map[string]int    // token of a page to the number of its reads that fail
}

func (i *interrupted) open(t *testing.T) *localEmulator {
	return signInEmulator(t, func(w http.ResponseWriter, _ *http.Request, target, body string) {
		i.mu.Lock()
		defer i.mu.Unlock()
		var input struct{ UserPoolId, NextToken, ResourceArn, MfaConfiguration string }
		_ = json.Unmarshal([]byte(body), &input)
		time.Sleep(i.delay)
		id := input.UserPoolId + strings.TrimPrefix(input.ResourceArn, "arn:")
		i.calls = append(i.calls, target+" "+id)
		fail := func(code string) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"`+code+`"}`)
		}
		if i.broken[target] > 0 {
			i.broken[target]--
			fail("InternalErrorException")
			return
		}
		for _, asked := range []string{target, target + " " + id} {
			if answer := i.answer[asked]; answer != "" {
				delete(i.answer, asked)
				_, _ = io.WriteString(w, answer)
				return
			}
		}
		if _, ok := i.modes[id]; !ok && target != "ListUserPools" {
			fail("ResourceNotFoundException")
			return
		}
		switch target {
		case "ListUserPools":
			if i.fails[input.NextToken] > 0 {
				i.fails[input.NextToken]--
				fail("InternalErrorException")
				return
			}
			if input.NextToken == "9" && i.cycle > 0 {
				i.cycle--
				_, _ = io.WriteString(w, `{"UserPools":[],"NextToken":"9"}`)
				return
			}
			page := map[string]string{"": `{"UserPools":[{"Id":"us-east-1_Gone"},{"Id":"us-east-1_Plain"}],"NextToken":"2"}`, "2": `{"UserPools":[{"Id":"us-east-1_Archive"},{"Id":"us-east-1_Other"}]}`}
			_, _ = io.WriteString(w, page[input.NextToken])
		case "DescribeUserPool":
			tags := ""
			if mark := i.marks[id]; mark != "" {
				tags = `,"UserPoolTags":{"` + cognitoidp.PoolMFATag + `":"` + mark + `"}`
			}
			_, _ = io.WriteString(w, `{"UserPool":{"Id":"`+id+`","Arn":"arn:`+id+`","MfaConfiguration":"`+i.modes[id]+`"`+tags+`}}`)
		case "GetUserPoolMfaConfig":
			_, _ = io.WriteString(w, `{"MfaConfiguration":"`+i.modes[id]+`"}`)
		case "SetUserPoolMfaConfig":
			i.modes[id] = input.MfaConfiguration
			_, _ = io.WriteString(w, `{}`)
		case "UntagResource":
			delete(i.marks, id)
			_, _ = io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected %s", target)
		}
	})
}

// The repair does not need browser endpoints or a policy with a sign-in.
func TestTheNextProcessRestoresEveryInterruptedPool(t *testing.T) {
	i := &interrupted{
		modes:  map[string]string{"us-east-1_Archive": "OPTIONAL", "us-east-1_Other": "OPTIONAL", "us-east-1_Plain": "OPTIONAL"},
		marks:  map[string]string{"us-east-1_Archive": "true", "us-east-1_Other": "a value of somebody else"},
		broken: map[string]int{"ListUserPools": 1, "SetUserPoolMfaConfig": 1},
	}
	routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, emulator: i.open(t)}
	if err := routes.RestorePools(); err != nil {
		t.Fatal(err)
	}
	defer routes.Close()
	// Nobody uses a pool before its requirement is back.
	release, err := enterPools(t, routes.emulator)
	if err != nil {
		t.Fatal(err)
	}
	release()
	routes.Close()
	want := map[string]string{"us-east-1_Archive": "ON", "us-east-1_Other": "OPTIONAL", "us-east-1_Plain": "OPTIONAL"}
	if !maps.Equal(i.modes, want) || i.marks["us-east-1_Archive"] != "" || i.marks["us-east-1_Other"] == "" {
		t.Fatalf("modes %v, marks %v, calls %q", i.modes, i.marks, i.calls)
	}
}

// An answer that can leave a pool out does not end the repair. The next complete
// one does, and until then nobody reaches the pools.
func TestTheNextProcessNeedsACompleteLookAtThePools(t *testing.T) {
	const pool = "us-east-1_Archive"
	for name, answers := range map[string]map[string]string{
		"a repeated page":        {"ListUserPools": `{"UserPools":[],"NextToken":"9"}`},
		"no list":                {"ListUserPools": `{}`},
		"no list, but a page":    {"ListUserPools": `{"NextToken":"2"}`},
		"a pool without a name":  {"ListUserPools": `{"UserPools":[{}]}`},
		"no description":         {"DescribeUserPool " + pool: `{}`},
		"another description":    {"DescribeUserPool " + pool: `{"UserPool":{"Id":"us-east-1_Other","Arn":"arn:us-east-1_Other","MfaConfiguration":"ON"}}`},
		"a pool without an ARN":  {"DescribeUserPool " + pool: `{"UserPool":{"Id":"` + pool + `","MfaConfiguration":"ON"}}`},
		"a pool without a mode":  {"DescribeUserPool " + pool: `{"UserPool":{"Id":"` + pool + `","Arn":"arn:` + pool + `","UserPoolTags":{"` + cognitoidp.PoolMFATag + `":"true"}}}`},
		"no mode":                {"GetUserPoolMfaConfig " + pool: `{}`},
		"an unknown mode":        {"GetUserPoolMfaConfig " + pool: `{"MfaConfiguration":"SOMETIMES"}`},
		"an answer without JSON": {"GetUserPoolMfaConfig " + pool: `null`},
	} {
		i := &interrupted{modes: map[string]string{pool: "OPTIONAL"}, marks: map[string]string{pool: "true"}, answer: answers}
		if name == "a repeated page" {
			// The page with the token 9 repeats itself until the next attempt.
			i.cycle = 1
		}
		routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, emulator: i.open(t)}
		if err := routes.RestorePools(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(routes.Close)
		release, err := enterPools(t, routes.emulator)
		if err != nil {
			t.Fatalf("%s: %v, calls %q", name, err, i.calls)
		}
		i.mu.Lock()
		if i.modes[pool] != "ON" || i.marks[pool] != "" {
			t.Errorf("%s: opened with modes %v, marks %v, calls %q", name, i.modes, i.marks, i.calls)
		}
		i.mu.Unlock()
		release()
		routes.Close()
	}
	// An emulator without a pool has nothing to repair.
	i := &interrupted{answer: map[string]string{"ListUserPools": `{"UserPools":[]}`}}
	if err := i.open(t).restorePools(t.Context(), map[string]bool{}); err != nil || len(i.calls) != 1 {
		t.Errorf("an empty list: %v, calls %q", err, i.calls)
	}
}

// The limit is for each page and each pool, not for all of them together, and
// a failed page does not send the repair through the finished pools again.
func TestASlowPoolInventoryIsRepairedToItsLastPool(t *testing.T) {
	defer func(limit time.Duration) { restoreStep = limit }(restoreStep)
	restoreStep = 2 * time.Second
	const last = "us-east-1_Other"
	i := &interrupted{
		// The last pool takes seven calls and all pools together thirteen.
		delay: 180 * time.Millisecond,
		modes: map[string]string{"us-east-1_Archive": "OPTIONAL", "us-east-1_Gone": "OPTIONAL", "us-east-1_Plain": "OPTIONAL", last: "OPTIONAL"},
		marks: map[string]string{last: "true"},
		fails: map[string]int{"2": 1},
	}
	routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, emulator: i.open(t)}
	if err := routes.RestorePools(); err != nil {
		t.Fatal(err)
	}
	defer routes.Close()
	release, err := enterPools(t, routes.emulator)
	i.mu.Lock()
	defer i.mu.Unlock()
	if err != nil {
		t.Fatalf("%v, calls %q", err, i.calls)
	}
	release()
	if i.modes[last] != "ON" || i.marks[last] != "" || count(i.calls, "DescribeUserPool us-east-1_Plain") != 1 {
		t.Errorf("modes %v, marks %v, calls %q", i.modes, i.marks, i.calls)
	}
}

func count(calls []string, call string) (n int) {
	for _, c := range calls {
		if c == call {
			n++
		}
	}
	return n
}

// The owner of a pool can remove the mark while the repair fails.
func TestTheNextProcessLeavesAPoolWithoutItsMark(t *testing.T) {
	const pool = "us-east-1_Archive"
	for name, mark := range map[string]string{"removed": "", "replaced": "a value of somebody else"} {
		i := &interrupted{modes: map[string]string{pool: "OPTIONAL"}, marks: map[string]string{pool: "true"}, broken: map[string]int{"SetUserPoolMfaConfig": 1 << 20}}
		routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, emulator: i.open(t)}
		if err := routes.RestorePools(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(routes.Close)
		started := time.Now()
		for failed := false; !failed; time.Sleep(time.Millisecond) {
			if time.Since(started) > 20*time.Second {
				t.Fatalf("%s: the repair does not try to restore the requirement", name)
			}
			i.mu.Lock()
			if failed = i.broken["SetUserPoolMfaConfig"] < 1<<20; failed {
				i.marks[pool], i.broken = mark, nil
			}
			i.mu.Unlock()
		}
		release, err := enterPools(t, routes.emulator)
		if err != nil {
			t.Fatal(err)
		}
		release()
		routes.Close()
		if i.modes[pool] != "OPTIONAL" || i.marks[pool] != mark {
			t.Errorf("%s: modes %v, marks %v", name, i.modes, i.marks)
		}
	}
}

func TestAnUnrestoredPoolStaysClosed(t *testing.T) {
	i := &interrupted{modes: map[string]string{"us-east-1_Archive": "OPTIONAL"}, marks: map[string]string{"us-east-1_Archive": "true"}, broken: map[string]int{"SetUserPoolMfaConfig": 1 << 20}}
	routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, emulator: i.open(t)}
	if err := routes.RestorePools(); err != nil {
		t.Fatal(err)
	}
	brief, done := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer done()
	if _, err := routes.emulator.pools.read(brief); err == nil {
		t.Error("a caller reached the pool")
	}
	// The end of the process ends the attempts and leaves the mark.
	routes.Close()
	if i.modes["us-east-1_Archive"] != "OPTIONAL" || i.marks["us-east-1_Archive"] != "true" {
		t.Errorf("modes %v, marks %v", i.modes, i.marks)
	}
	for _, none := range []*ServiceRoutes{nil, {}, {emulator: routes.emulator, external: map[string]bool{"s3": true}}} {
		calls := len(i.calls)
		if err := none.RestorePools(); err != nil || len(i.calls) != calls {
			t.Errorf("read pools that another owner has: %v", err)
		}
	}
}

// A composite stack reads and writes the MFA settings of its pools. It never
// sees the ones of a sign-in.
func TestACompositeStackWaitsForASignIn(t *testing.T) {
	const pool, identity = "us-east-1_Survey", "<StackId>" + testStack + "</StackId>"
	for name, call := range map[string]func(*routedPlan, *localEmulator) error{
		"retry": func(p *routedPlan, e *localEmulator) error {
			if !p.verifyPoolRetry(t.Context(), e) {
				return errors.New("refused the retry")
			}
			return nil
		},
		"creation": func(p *routedPlan, e *localEmulator) error { return p.configureMFA(t.Context(), e) },
	} {
		var mu sync.Mutex
		mode := "OPTIONAL"
		emulator := signInEmulator(t, func(w http.ResponseWriter, _ *http.Request, target, body string) {
			mu.Lock()
			defer mu.Unlock()
			form, _ := url.ParseQuery(body)
			switch operation := target + form.Get("Action"); operation {
			case "DescribeStacks":
				_, _ = io.WriteString(w, "<DescribeStacksResponse><DescribeStacksResult><Stacks><member>"+identity+"<StackName>s</StackName><StackStatus>CREATE_COMPLETE</StackStatus></member></Stacks></DescribeStacksResult></DescribeStacksResponse>")
			case "DescribeStackResources":
				_, _ = io.WriteString(w, "<DescribeStackResourcesResponse><DescribeStackResourcesResult><StackResources><member>"+identity+"<LogicalResourceId>Survey</LogicalResourceId><ResourceType>AWS::Cognito::UserPool</ResourceType><PhysicalResourceId>"+pool+"</PhysicalResourceId><ResourceStatus>CREATE_COMPLETE</ResourceStatus></member></StackResources></DescribeStackResourcesResult></DescribeStackResourcesResponse>")
			case "ListUserPoolClients":
				_, _ = io.WriteString(w, `{"UserPoolClients":[]}`)
			case "SetUserPoolMfaConfig", "GetUserPoolMfaConfig":
				_, _ = io.WriteString(w, `{"MfaConfiguration":"`+mode+`","SoftwareTokenMfaConfiguration":{"Enabled":true}}`)
			default:
				t.Errorf("%s: unexpected %s", name, operation)
			}
		})
		plan := &routedPlan{region: "us-east-1", name: "s", id: testStack, created: "before", poolMFA: map[string]string{"Survey": "ON"}, physical: map[string]string{"Survey": pool}, delegates: map[string]delegatedResource{"Survey": {kind: "AWS::Cognito::UserPool"}}}
		_, release, err := emulatorPools{emulator}.Reserve(briefly(t))
		if err != nil {
			t.Fatal(err)
		}
		release = sync.OnceFunc(release)
		t.Cleanup(release)
		done := make(chan error, 1)
		go func() { done <- call(plan, emulator) }()
		select {
		case err := <-done:
			t.Fatalf("%s: did not wait: %v", name, err)
		case <-time.After(100 * time.Millisecond):
		}
		mu.Lock()
		mode = "ON"
		mu.Unlock()
		release()
		if err := soon(t, name, done); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAGateLetsOneWriterIn(t *testing.T) {
	var g gate
	blocked := func(enter func(context.Context) (func(), error)) bool {
		brief, done := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer done()
		release, err := enter(brief)
		if err == nil {
			release()
		}
		return errors.Is(err, context.DeadlineExceeded)
	}
	first, err := g.read(briefly(t))
	if err != nil || blocked(g.read) || !blocked(g.write) {
		t.Fatalf("readers exclude each other or let a writer in: %v", err)
	}
	// A writer that gave up leaves no place taken.
	first()
	write, err := g.write(briefly(t))
	if err != nil || !blocked(g.read) || !blocked(g.write) {
		t.Fatalf("a writer is not alone: %v", err)
	}
	write()
	gone, leave := context.WithCancel(t.Context())
	leave()
	for range 100 {
		if _, err := g.read(gone); !errors.Is(err, context.Canceled) {
			t.Fatal("a caller that has left got in")
		}
	}
	if blocked(g.write) || blocked(g.read) {
		t.Fatal("the gate stays closed")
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
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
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
}

const (
	loginAddress = "https://127.0.0.1:9328/pool/login"
	loginInputs  = `<input id="username" name="username" type="text"><input id="password" name="password" type="password"><input name="signInSubmitButton" type="submit" value="Sign in">`
)

// loginQuery is the query of the tests' sign-in pages.
var loginQuery = url.Values{"client_id": {"c"}, "nonce": {"n 1"}, "state": {"a b"}}

// loginPage is a login form for address with these controls before its own.
func loginPage(address string, query url.Values, controls string) string {
	return `<form method="post" action="` + address + "?" + html.EscapeString(query.Encode()) + `">` + controls + loginInputs + `</form>`
}

func TestASignInNeedsACompletePageAndOneAddress(t *testing.T) {
	const back = "https://127.0.0.1:1/cb?code=x"
	const stage = `<input type="hidden" name="stage" value="login">`
	type reply struct {
		status    int
		page      func(login string) string
		locations []string
	}
	same := func(login string) string { return login }
	shown, moved := reply{http.StatusOK, same, nil}, reply{http.StatusFound, same, []string{back}}
	for name, tc := range map[string]struct {
		form, answer reply
		posts        int
		accepted     bool
	}{
		"complete":                     {shown, moved, 1, true},
		"a page with a failure":        {reply{http.StatusInternalServerError, same, nil}, moved, 0, false},
		"a page that is partial":       {reply{http.StatusPartialContent, same, nil}, moved, 0, false},
		"a page without a form":        {reply{http.StatusOK, func(string) string { return "<p>Try again later.</p>" }, nil}, moved, 0, false},
		"a page of the largest size":   {reply{http.StatusOK, func(login string) string { return login + strings.Repeat(" ", routeObjectLimit-len(login)) }, nil}, moved, 1, true},
		"a page that goes on":          {reply{http.StatusOK, func(login string) string { return login + strings.Repeat(" ", routeObjectLimit-len(login)) + login }, nil}, moved, 0, false},
		"the page again":               {shown, shown, 1, false},
		"an address with a success":    {shown, reply{http.StatusOK, same, []string{back}}, 1, false},
		"no address":                   {shown, reply{http.StatusFound, same, nil}, 1, false},
		"two addresses":                {shown, reply{http.StatusFound, same, []string{back, "https://127.0.0.1:1/cb?code=y"}}, 1, false},
		"the same address twice":       {shown, reply{http.StatusFound, same, []string{back, back}}, 1, false},
		"an answer that is incomplete": {shown, reply{http.StatusFound, func(string) string { return strings.Repeat(" ", routeObjectLimit+1) }, []string{back}}, 1, false},
	} {
		posts := 0
		pools := reservedPools{signInEmulator(t, func(w http.ResponseWriter, r *http.Request, _, body string) {
			next := tc.form
			if r.Method == http.MethodPost {
				posts++
				next = tc.answer
				if body != "password=p&signInSubmitButton=Sign+in&stage=login&username=u%26v" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					t.Errorf("%s: sent %q", name, body)
				}
			}
			if r.URL.Path != "/books/login" || r.URL.RawQuery != loginQuery.Encode() || r.Header.Get("Authorization") != "" {
				t.Errorf("%s: asked for %s", name, r.URL)
			}
			for _, location := range next.locations {
				w.Header().Add("Location", location)
			}
			w.WriteHeader(next.status)
			_, _ = io.WriteString(w, next.page(loginPage("https://"+r.Host+"/books/login", loginQuery, stage)))
		})}
		filled := url.Values{"username": {"u&v"}, "password": {"p"}}
		target, err := pools.SignIn(t.Context(), "books", loginQuery, filled)
		if (err == nil) != tc.accepted || tc.accepted && target.String() != back || !tc.accepted && target != nil || posts != tc.posts {
			t.Errorf("%s: %v %v after %d posts", name, target, err, posts)
		}
		if len(filled) != 2 {
			t.Errorf("%s: the caller's form changed: %v", name, filled)
		}
	}
}

func TestLoginFieldsAreTheHiddenOnesOfTheLoginForm(t *testing.T) {
	const stage = `<input type="hidden" name="stage" value="login">`
	for name, tc := range map[string]struct{ page, want string }{
		// The page of the AWS Emulator.
		"the emulator's page": {`<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>Sign in</title></head>
<body>
<h1>Sign in</h1>
<p id="notice">This sign-in form has expired. Sign in again.</p>
<form method="post" action="https://127.0.0.1:9328/pool/login?client_id=c&amp;state=a+b">
<input type="hidden" name="_csrf" value="ce13172207b14803">
<label for="username">Username</label>
<input id="username" name="username" type="text" autocomplete="username">
<label for="password">Password</label>
<input id="password" name="password" type="password" autocomplete="current-password">
<input name="signInSubmitButton" type="submit" value="Sign in">
</form>
</body>
</html>
`, "_csrf=ce13172207b14803&signInSubmitButton=Sign+in"},
		"no hidden field":             {loginPage(loginAddress, loginQuery, ""), "signInSubmitButton=Sign+in"},
		"another button text":         {strings.Replace(loginPage(loginAddress, loginQuery, ""), "Sign in", "Go &gt;", 1), "signInSubmitButton=Go+%3E"},
		"a query in another order":    {strings.Replace(loginPage(loginAddress, loginQuery, ""), "client_id=c&amp;nonce=n+1&amp;state=a+b", "state=a%20b&amp;nonce=n+1&amp;client_id=%63", 1), "signInSubmitButton=Sign+in"},
		"a query without the nonce":   {strings.Replace(loginPage(loginAddress, loginQuery, ""), "&amp;nonce=n+1", "", 1), "signInSubmitButton=Sign+in"},
		"controls in text":            {`<!-- <input type="hidden" name="a"> --><title><input type="hidden" name="b"></title><style><input type="hidden" name="c"></style><p>1 < 2</p>` + loginPage(loginAddress, loginQuery, stage), "signInSubmitButton=Sign+in&stage=login"},
		"plain values and references": {loginPage(loginAddress, loginQuery, "<INPUT TYPE=HIDDEN NAME=step><input type='hidden' name=\"_csrf\"\r\nvalue='a&amp;b&#33;&#x21;'/>"), "_csrf=a%26b%21%21&signInSubmitButton=Sign+in&step="},
	} {
		if got, err := loginFields([]byte(tc.page), loginAddress, loginQuery); err != nil || got.Encode() != tc.want {
			t.Errorf("%s: %q %v", name, got.Encode(), err)
		}
	}
}

// Only the known form is filled in. That refuses, on purpose, also pages that a
// browser could send without harm, such as one with a second form.
func TestLoginFieldsRefusesEveryOtherPage(t *testing.T) {
	login := loginPage(loginAddress, loginQuery, "")
	replace := func(old, new string) string {
		if !strings.Contains(login, old) {
			t.Fatalf("the login page has no %s", old)
		}
		return strings.Replace(login, old, new, 1)
	}
	for name, page := range map[string]string{
		"nothing":                       "",
		"no login form":                 `<form method="post" action="` + loginAddress + `"></form>`,
		"no user name":                  replace(`<input id="username" name="username" type="text">`, ""),
		"no password":                   replace(`<input id="password" name="password" type="password">`, ""),
		"no button":                     replace(`<input name="signInSubmitButton" type="submit" value="Sign in">`, ""),
		"only hidden login fields":      replace(loginInputs, `<input type="hidden" name="username"><input type="hidden" name="password"><input type="hidden" name="signInSubmitButton">`),
		"a hidden user name as well":    loginPage(loginAddress, loginQuery, `<input type="hidden" name="username" value="u">`),
		"a hidden password at the end":  replace(`</form>`, `<input type="hidden" name="password"></form>`),
		"a password that is shown":      replace(`type="password"`, `type="text"`),
		"a control without a type":      replace(` type="text"`, ""),
		"a disabled login field":        replace(`type="password"`, `type="password" disabled`),
		"a login field for reading":     replace(`type="text"`, `type="text" readonly`),
		"a button with its own address": replace(`type="submit"`, `type="submit" formaction="/other"`),
		"a hidden field twice":          loginPage(loginAddress, loginQuery, `<input type="hidden" name="a"><input type="hidden" name="a">`),
		"a hidden field without a name": loginPage(loginAddress, loginQuery, `<input type="hidden" value="a">`),
		"a disabled hidden field":       loginPage(loginAddress, loginQuery, `<input type="hidden" name="old" disabled>`),
		"one more field to fill in":     loginPage(loginAddress, loginQuery, `<input type="text" name="code">`),
		"another button":                loginPage(loginAddress, loginQuery, `<button name="cancel">Cancel</button>`),
		"a control before the form":     `<input type="hidden" name="a">` + login,
		"a control after the form":      login + `<input type="hidden" name="a">`,
		"two login forms":               login + login,
		"another form":                  login + `<form method="post" action="` + loginAddress + `"></form>`,
		"a form inside a form":          loginPage(loginAddress, loginQuery, login),
		"a form for another page":       loginPage("https://127.0.0.1:9328/other/login", loginQuery, ""),
		"a form for another request":    replace("state=a+b", "state=a+c"),
		"a form with an empty value":    replace("state=a+b", "state="),
		"a form with a query too many":  replace("state=a+b", "state=a+b&amp;next=x"),
		"a form with a repeated query":  replace("state=a+b", "state=a+b&amp;state=a+b"),
		"a form with an unclear query":  replace("state=a+b", "state=a+b&amp;%zz"),
		"a form without an address":     replace(` action="`+loginAddress+`?client_id=c&amp;nonce=n+1&amp;state=a+b"`, ""),
		"a form that is a query":        replace(`method="post"`, `method="get"`),
		"a form in another encoding":    replace(`method="post"`, `method="post" enctype="multipart/form-data"`),
		"an unclosed form":              replace(`</form>`, ""),
		"a stray end of a form":         `</form>` + login,
		"a script":                      `<script></script>` + login,
		"an unclosed style":             login + `<style>p {}`,
		"an unclosed comment":           login + `<!-- `,
		"a comment that ends at once":   `<!-->` + login + `-->`,
		"an unclosed tag":               login + `<p id="x"`,
		"an unclosed quote":             `<p class="x>` + login,
		"a template":                    `<template>` + login + `</template>`,
		"a disabled field set":          loginPage(loginAddress, loginQuery, `<fieldset disabled><input type="hidden" name="old"></fieldset>`),
		"a repeated attribute":          loginPage(loginAddress, loginQuery, `<input type="hidden" name="a" name="b">`),
		"a control of another form":     loginPage(loginAddress, loginQuery, `<input type="hidden" name="a" form="other">`),
		"a named reference":             loginPage(loginAddress, loginQuery, `<input type="hidden" name="a" value="&copy">`),
		"a page that moves the browser": `<meta http-equiv="refresh" content="0">` + login,
		"a processing instruction":      `<?xml version="1.0"?>` + login,
		"a NUL character":               login + "\x00",
	} {
		if got, err := loginFields([]byte(page), loginAddress, loginQuery); err == nil {
			t.Errorf("%s: %q", name, got.Encode())
		}
	}
}

func TestMetadataAuthoritiesAppearLater(t *testing.T) {
	name := filepath.Join(t.TempDir(), "ca.pem")
	read := metadataAuthorities(func() []string { return []string{name} })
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
	if _, err := metadataAuthorities(func() []string { return []string{filepath.Join(t.TempDir(), "later.pem"), name} })(); err != nil {
		t.Fatal("one provider that has not started hides the other: ", err)
	}
	if _, err := metadataAuthorities(func() []string { return []string{name, t.TempDir()} })(); err == nil {
		t.Fatal("accepted a directory")
	}
	// A file that is cut short could lose an authority without a sign of it.
	one, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	for size, accepted := range map[int]bool{authorityLimit: true, authorityLimit + 1: false} {
		padding := strings.Repeat("\n", size-2*len(one))
		if err := os.WriteFile(name, []byte(string(one)+padding+string(one)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := read(); (err == nil) != accepted {
			t.Errorf("%d bytes: %v", size, err)
		}
	}
}
