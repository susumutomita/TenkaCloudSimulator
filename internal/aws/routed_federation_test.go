package aws

import (
	"compress/flate"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

const (
	readersPool   = "us-east-1_Readers"
	readersClient = "0123456789abcdefghijklmnop"
	readersOrigin = "https://127.0.0.1:18447"
	readersViewer = "https://127.0.0.1:43210" // of inventoryFixture
	readersHost   = "readers.auth.us-east-1.amazoncognito.com"
	repairCalls   = " DescribeUserPool GetUserPoolMfaConfig SetUserPoolMfaConfig TagResource UntagResource ListUserPools "
)

// readersEmulator is an emulator with one pool, which requires MFA and has a
// provider and a PreSignUp trigger. It keeps what the simulator does to it.
type readersEmulator struct {
	t         *testing.T
	mu        sync.Mutex
	mode      string
	trust     string // the trust policy of the import role
	tags      map[string]string
	users     map[string]map[string]string
	passwords map[string]string
	created   int
	waiting   map[string]string // the user of the import job, until it starts
	job       string            // its state, without a user
	calls     []string
	fails     map[string]bool   // operations that fail, "Restore" for the one that requires MFA
	running   map[string]string // the user of the import job that has started
	looked    func()            // runs at each look at a job that has not ended
	provider  map[string]any
}

func (e *readersEmulator) add(user map[string]string) {
	e.created++
	user["sub"] = fmt.Sprint("sub-", e.created)
	name := user["cognito:username"]
	delete(user, "cognito:username")
	delete(user, "cognito:mfa_enabled")
	e.users[name] = user
}

func (e *readersEmulator) serve(w http.ResponseWriter, r *http.Request, operation, body string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	form, _ := url.ParseQuery(body)
	switch path := r.URL.Path; {
	case r.Method == http.MethodPut:
		rows, err := csv.NewReader(strings.NewReader(body)).ReadAll()
		if err != nil || len(rows) != 2 {
			e.t.Errorf("import %q", body)
			return
		}
		e.waiting = map[string]string{}
		for i, name := range rows[0] {
			e.waiting[name] = rows[1][i]
		}
		return
	case strings.HasPrefix(path, "/2015-03-31/functions/"):
		_, _ = io.WriteString(w, body)
		return
	case path == "/readers/login" && r.Method == http.MethodGet:
		named := r.URL.Query() // The emulator's form does not name every parameter.
		maps.DeleteFunc(named, func(name string, _ []string) bool { return name == "lang" || name == "nonce" })
		_, _ = io.WriteString(w, loginPage("https://"+r.Host+path, named, `<input type="hidden" name="_csrf" value="once">`))
		return
	case path == "/readers/login" && (form.Get("_csrf") != "once" || r.URL.Query().Get("nonce") != "n1"):
		_, _ = io.WriteString(w, "This sign-in form has expired.")
		return
	case path == "/readers/login":
		e.calls = append(e.calls, "page")
		target := r.URL.Query().Get("redirect_uri") + "?" + url.Values{"code": {"code-of-" + form.Get("username")}, "state": {r.URL.Query().Get("state")}}.Encode()
		if e.mode == "ON" || form.Get("password") != e.passwords[form.Get("username")] {
			target = "/readers/login?again"
		}
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusFound)
		return
	case path == viewerListPath:
		_, _ = io.WriteString(w, inventoryFixture)
		return
	case path == "/restapis":
		_, _ = io.WriteString(w, `{"item":[]}`)
		return
	case path == "/v2/apis":
		_, _ = io.WriteString(w, `{"items":[]}`)
		return
	case operation == "" && path != "/":
		e.calls = append(e.calls, path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"a.b.c","token_type":"Bearer","expires_in":60}`)
		return
	case operation == "":
		action := form.Get("Action")
		_, _ = fmt.Fprintf(w, "<%[1]sResponse><%[1]sResult><Role><RoleName>%[2]s</RoleName><Arn>arn:aws:iam::000000000000:role/%[2]s</Arn><AssumeRolePolicyDocument>%[3]s</AssumeRolePolicyDocument><Description>%[4]s</Description></Role><PolicyNames/><AttachedPolicies/><IsTruncated>false</IsTruncated></%[1]sResult></%[1]sResponse>", action, importRole, url.PathEscape(e.trust), importPurpose)
		return
	}
	e.calls = append(e.calls, operation)
	var in struct {
		UserPoolId, Username, Password, MfaConfiguration, Domain string
		Tags, SourceUser                                         map[string]string
		TagKeys, UserAttributeNames                              []string
	}
	_ = json.Unmarshal([]byte(body), &in)
	refuse := func(code string) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"__type":"`+code+`"}`)
	}
	if e.fails[operation] || e.fails["Restore"] && in.MfaConfiguration == "ON" {
		refuse("InternalErrorException")
		return
	}
	user := e.users[in.Username]
	answer := map[string]any{}
	switch operation {
	case "ListUserPools":
		answer["UserPools"] = []map[string]string{{"Id": readersPool}}
	case "DescribeUserPool":
		answer["UserPool"] = map[string]any{"Id": readersPool, "Arn": "arn:readers", "Domain": "readers", "MfaConfiguration": e.mode, "UserPoolTags": e.tags, "SchemaAttributes": []map[string]any{{"Name": "zoneinfo", "Mutable": true}},
			"LambdaConfig": map[string]string{"PreSignUp": "arn:aws:lambda:us-east-1:000000000000:function:guard"}}
	case "DescribeUserPoolDomain":
		answer["DomainDescription"] = map[string]string{"Domain": in.Domain, "UserPoolId": readersPool}
	case "DescribeUserPoolClient":
		answer["UserPoolClient"] = map[string]any{"ClientId": readersClient, "UserPoolId": readersPool, "CallbackURLs": []string{readersViewer + "/back"}, "LogoutURLs": []string{readersViewer + "/bye"},
			"AllowedOAuthFlows": []string{"code"}, "AllowedOAuthScopes": []string{"openid"}, "SupportedIdentityProviders": []string{"Directory"}, "AllowedOAuthFlowsUserPoolClient": true}
	case "DescribeIdentityProvider":
		answer["IdentityProvider"] = e.provider
	case "AdminGetUser":
		if user == nil {
			refuse("UserNotFoundException")
			return
		}
		answer["Username"], answer["UserAttributes"], answer["Enabled"] = in.Username, attributePairs(user), true
	case "ListUsers":
		users := []map[string]any{}
		for name, user := range e.users {
			users = append(users, map[string]any{"Username": name, "Attributes": attributePairs(user), "Enabled": true, "UserStatus": "CONFIRMED"})
		}
		answer["Users"] = users
	case "AdminDeleteUser":
		delete(e.users, in.Username)
	case "AdminLinkProviderForUser":
		identity, _ := json.Marshal([]map[string]string{{"userId": in.SourceUser["ProviderAttributeValue"], "providerName": "Directory"}})
		e.users["Directory_"+in.SourceUser["ProviderAttributeValue"]]["identities"] = string(identity)
	case "AdminDeleteUserAttributes":
		for _, name := range in.UserAttributeNames {
			delete(user, name)
		}
	case "CreateGroup", "AdminAddUserToGroup", "StopUserImportJob":
	case "AdminSetUserPassword":
		e.passwords[in.Username] = in.Password
	case "CreateUserImportJob":
		answer["UserImportJob"] = map[string]string{"JobId": "import-1", "UserPoolId": readersPool, "PreSignedUrl": "https://" + r.Host + "/file"}
	case "StartUserImportJob":
		if e.waiting == nil {
			refuse("PreconditionNotMetException")
			return
		}
		if e.job == "" {
			e.add(e.waiting)
		}
		e.running, e.waiting = e.waiting, nil
	case "DescribeUserImportJob":
		job := map[string]any{"JobId": "import-1", "UserPoolId": readersPool, "Status": "Succeeded", "ImportedUsers": 1, "SkippedUsers": 0, "FailedUsers": 0}
		if e.job != "" {
			job["Status"], job["ImportedUsers"] = e.job, 0
			e.looked()
		}
		answer["UserImportJob"] = job
	case "GetUserPoolMfaConfig":
		answer["MfaConfiguration"] = e.mode
	case "SetUserPoolMfaConfig":
		e.mode = in.MfaConfiguration
	case "TagResource":
		maps.Copy(e.tags, in.Tags)
	case "UntagResource":
		for _, key := range in.TagKeys {
			delete(e.tags, key)
		}
	default:
		e.t.Errorf("unexpected operation %s", operation)
	}
	_ = json.NewEncoder(w).Encode(answer)
}

// others lists the calls that no repair of a pool makes.
func (e *readersEmulator) others() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(e.calls), func(call string) bool { return strings.Contains(repairCalls, " "+call+" ") })
}

func (e *readersEmulator) set(change func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
}

// readersDirectory is the pool's identity provider.
var readersDirectory = sync.OnceValues(func() (*dsig.SigningContext, string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	certificate := &x509.Certificate{SerialNumber: big.NewInt(7), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	sign, err := dsig.NewSigningContext(key, [][]byte{der})
	if err != nil {
		panic(err)
	}
	sign.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	return sign, `<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" xmlns:ds="http://www.w3.org/2000/09/xmldsig#" entityID="urn:directory">` +
		`<md:IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><md:KeyDescriptor use="signing"><ds:KeyInfo><ds:X509Data><ds:X509Certificate>` +
		base64.StdEncoding.EncodeToString(der) + `</ds:X509Certificate></ds:X509Data></ds:KeyInfo></md:KeyDescriptor>` +
		`<md:SingleSignOnService Binding="` + saml.HTTPRedirectBinding + `" Location="https://127.0.0.1:9443/login"/></md:IDPSSODescriptor></md:EntityDescriptor>`
})

// readersDesk is the simulator in front of that emulator.
type readersDesk struct {
	*readersEmulator
	routes *ServiceRoutes
	signIn http.Handler
}

func openReadersDesk(t *testing.T) readersDesk {
	t.Helper()
	_, metadata := readersDirectory()
	e := &readersEmulator{t: t, mode: "ON", trust: importTrust, tags: map[string]string{}, users: map[string]map[string]string{}, passwords: map[string]string{}, fails: map[string]bool{},
		provider: map[string]any{"UserPoolId": readersPool, "ProviderName": "Directory", "ProviderType": "SAML", "ProviderDetails": map[string]string{"MetadataFile": metadata}}}
	routes := &ServiceRoutes{external: map[string]bool{"cognito-idp": true}, browser: true, viewers: true, federation: true, emulator: signInEmulator(t, e.serve)}
	signIn, err := routes.OpenFederatedSignIn(readersOrigin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(routes.Close)
	return readersDesk{e, routes, signIn}
}

func (d readersDesk) visit(ctx context.Context, method, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(form.Encode())).WithContext(ctx)
	r.Host, r.TLS, r.RemoteAddr = strings.TrimPrefix(readersOrigin, "https://"), &tls.ConnectionState{}, "127.0.0.1:18448"
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, cookie := range cookies {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	d.signIn.ServeHTTP(w, r)
	return w
}

const readersStart = "/readers/oauth2/authorize?response_type=code&scope=openid&state=s1&nonce=n1&lang=ja&identity_provider=Directory&client_id=" + readersClient + "&redirect_uri=https%3A%2F%2F127.0.0.1%3A43210%2Fback"

// begin starts a sign-in and returns what brings the provider's answer back.
func (d readersDesk) begin(reader string) func(ctx context.Context) *httptest.ResponseRecorder {
	d.t.Helper()
	w := d.visit(d.t.Context(), http.MethodGet, readersStart, nil)
	location, err := url.Parse(w.Header().Get("Location"))
	if err != nil || w.Code != http.StatusFound {
		d.t.Fatalf("no sign-in: %d %s", w.Code, w.Body)
	}
	var request saml.AuthnRequest
	raw, _ := base64.StdEncoding.DecodeString(location.Query().Get("SAMLRequest"))
	if err := xml.NewDecoder(flate.NewReader(strings.NewReader(string(raw)))).Decode(&request); err != nil {
		d.t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	end, issuer := now.Add(2*time.Minute), saml.Issuer{Value: "urn:directory"}
	assertion := saml.Assertion{ID: "a-" + request.ID, IssueInstant: now, Issuer: issuer,
		Subject: &saml.Subject{NameID: &saml.NameID{Value: reader}, SubjectConfirmations: []saml.SubjectConfirmation{{Method: "urn:oasis:names:tc:SAML:2.0:cm:bearer",
			SubjectConfirmationData: &saml.SubjectConfirmationData{Recipient: request.AssertionConsumerServiceURL, InResponseTo: request.ID, NotOnOrAfter: end}}}},
		Conditions:      &saml.Conditions{NotBefore: now.Add(-time.Minute), NotOnOrAfter: end, AudienceRestrictions: []saml.AudienceRestriction{{Audience: saml.Audience{Value: request.Issuer.Value}}}},
		AuthnStatements: []saml.AuthnStatement{{AuthnInstant: now, AuthnContext: saml.AuthnContext{AuthnContextClassRef: &saml.AuthnContextClassRef{Value: "urn:oasis:names:tc:SAML:2.0:ac:classes:Password"}}}}}
	sign, _ := readersDirectory()
	signed, err := sign.SignEnveloped(assertion.Element())
	if err != nil {
		d.t.Fatal(err)
	}
	response := (&saml.Response{ID: "r-" + request.ID, Version: "2.0", InResponseTo: request.ID, IssueInstant: now, Destination: request.AssertionConsumerServiceURL, Issuer: &issuer,
		Status: saml.Status{StatusCode: saml.StatusCode{Value: saml.StatusSuccess}}}).Element()
	response.AddChild(signed)
	document := etree.NewDocument()
	document.SetRoot(response)
	answer, err := document.WriteToBytes()
	if err != nil {
		d.t.Fatal(err)
	}
	form := url.Values{"SAMLResponse": {base64.StdEncoding.EncodeToString(answer)}, "RelayState": {location.Query().Get("RelayState")}}
	return func(ctx context.Context) *httptest.ResponseRecorder {
		return d.visit(ctx, http.MethodPost, "/readers/saml2/idpresponse", form, w.Result().Cookies()...)
	}
}

// browse sends a request to the browser endpoints.
func (d readersDesk) browse(ctx context.Context, endpoints *BrowserEndpoints, method, host, path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(form.Encode())).WithContext(ctx)
	r.Host, r.TLS = host, &tls.ConnectionState{ServerName: host}
	if form != nil {
		r.Header.Set("Origin", readersViewer)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	w := httptest.NewRecorder()
	endpoints.ServeHTTP(w, r)
	return w
}

// sign sends a request for a token with a signature for a service without pools.
func (d readersDesk) sign(ctx context.Context, path, key string, headers map[string]string, forward func(http.ResponseWriter, *http.Request) bool) *httptest.ResponseRecorder {
	r := signedAs(key, "synthetic", "synthetics", http.MethodPost, path, path, "", headers, []byte("grant_type=refresh_token"))
	r.TLS = &tls.ConnectionState{}
	s, err := parseScopedSignature(r, d.routes, key != "TCSIMOPERATOR")
	if err != nil {
		d.t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if !forward(w, r.WithContext(context.WithValue(ctx, routedSignatureKey{}, s))) {
		d.t.Errorf("the request of %s was not forwarded", key)
	}
	return w
}

func TestARoutedSignInReturnsTheEmulatorsCode(t *testing.T) {
	d := openReadersDesk(t)
	for range 2 { // a new user, then a known one
		w := d.begin("ann")(t.Context())
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "code=code-of-Directory_ann") {
			t.Fatalf("status %d %s, calls %q", w.Code, w.Body, d.calls)
		}
	}
	if d.mode != "ON" || len(d.tags) != 0 || len(d.users) != 1 || d.created != 1 {
		t.Errorf("mode %s, tags %v, users %v", d.mode, d.tags, d.users)
	}
}

// Nobody sees a pool without its MFA requirement, on whatever way they come.
func TestEveryPathToThePoolsWaitsForARepair(t *testing.T) {
	for name, interrupt := range map[string]func(d readersDesk, first func(context.Context) *httptest.ResponseRecorder){
		"at the start": func(d readersDesk, _ func(context.Context) *httptest.ResponseRecorder) {
			d.set(func() { d.mode, d.tags[cognitoidp.PoolMFATag] = "OPTIONAL", cognitoidp.PoolMFAMark })
			if err := d.routes.RestorePools(); err != nil {
				t.Fatal(err)
			}
		},
		"after a sign-in": func(d readersDesk, first func(context.Context) *httptest.ResponseRecorder) {
			if w := first(briefly(t)); w.Code != http.StatusBadGateway {
				t.Fatalf("a sign-in without a restored pool: %d %s", w.Code, w.Body)
			}
		},
	} {
		d := openReadersDesk(t)
		endpoints, err := d.routes.BrowserInventory(briefly(t))
		if err != nil {
			t.Fatal(err)
		}
		first := d.begin("ann")
		ways := map[string]func(ctx context.Context) *httptest.ResponseRecorder{
			"another sign-in": func(ctx context.Context) *httptest.ResponseRecorder {
				return d.visit(ctx, http.MethodGet, readersStart, nil)
			},
			"sign-out": func(ctx context.Context) *httptest.ResponseRecorder {
				return d.visit(ctx, http.MethodGet, "/readers/logout?client_id="+readersClient+"&logout_uri=https%3A%2F%2F127.0.0.1%3A43210%2Fbye", nil)
			},
			"discovery": func(ctx context.Context) *httptest.ResponseRecorder {
				return d.browse(ctx, endpoints, http.MethodGet, discoveryHost, "/"+readersPool+"/.well-known/openid-configuration", nil)
			},
			"token exchange": func(ctx context.Context) *httptest.ResponseRecorder {
				return d.browse(ctx, endpoints, http.MethodPost, readersHost, "/oauth2/token", url.Values{"grant_type": {"authorization_code"}, "client_id": {readersClient}, "code": {"one"}, "redirect_uri": {readersViewer + "/back"}, "code_verifier": {strings.Repeat("v", 43)}})
			},
			"program of a build": func(ctx context.Context) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "/oauth2/token", strings.NewReader("grant_type=refresh_token")).WithContext(ctx)
				r.Host = readersHost
				endpoints.buildEntries()[readersHost].ServeHTTP(w, r)
				return w
			},
		}
		// The emulator reads both paths as the first one, and gives the request to
		// the pool if it does not know the service.
		for _, path := range []string{"/readers/oauth2/token", "/x://y/readers/oauth2/token"} {
			ways["operator who signs for another service at "+path] = func(ctx context.Context) *httptest.ResponseRecorder {
				return d.sign(ctx, path, "TCSIMOPERATOR", nil, d.routes.Forward)
			}
			ways["role that signs for another service at "+path] = func(ctx context.Context) *httptest.ResponseRecorder {
				return d.sign(ctx, path, "ASIAREADER", map[string]string{"X-Amz-Security-Token": "synthetic-token"}, d.routes.ForwardEmulatorRole)
			}
		}
		d.routes.external["synthetics"] = true
		d.routes.roles = &emulatorRoleGrants{keep: true, grants: map[[32]byte]roleGrant{roleGrantID("ASIAREADER", "synthetic-token"): {until: time.Now().Add(time.Hour)}}}
		callback, late := d.begin("bob"), d.begin("bob")
		d.set(func() { d.fails["Restore"] = true })
		interrupt(d, first)
		d.set(func() { d.calls = nil })
		for way, call := range ways {
			brief, done := context.WithTimeout(t.Context(), 50*time.Millisecond)
			if w := call(brief); w.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: the %s got %d %s", name, way, w.Code, w.Body)
			}
			done()
		}
		brief, done := context.WithTimeout(t.Context(), 50*time.Millisecond)
		if w := late(brief); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: the answer of a provider got %d %s", name, w.Code, w.Body)
		}
		done()
		if _, err := d.routes.BrowserInventory(briefly(t)); err != nil {
			t.Errorf("%s: the names of the endpoints got lost: %v", name, err)
		}
		waiting := make(chan *httptest.ResponseRecorder, 1)
		go func() { waiting <- callback(briefly(t)) }()
		time.Sleep(50 * time.Millisecond)
		if others := d.others(); len(others) != 0 {
			t.Errorf("%s: %q reached the emulator", name, others)
		}
		// The next attempt succeeds, and whoever waits goes on.
		d.set(func() { d.fails["Restore"] = false })
		if w := soon(t, name, waiting); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "code-of-Directory_bob") {
			t.Errorf("%s: the waiting sign-in got %d %s", name, w.Code, w.Body)
		}
		for way, call := range ways {
			if w := call(briefly(t)); w.Code != http.StatusOK && w.Code != http.StatusFound {
				t.Errorf("%s: afterwards the %s got %d %s", name, way, w.Code, w.Body)
			}
		}
		if d.mode != "ON" || len(d.tags) != 0 {
			t.Errorf("%s: mode %s, tags %v", name, d.mode, d.tags)
		}
	}
}

// The emulator neither stops the job nor ends it in time. Its user appears when
// nobody waits any more, and must not block the next sign-in.
func TestALateImportDoesNotBlockTheNextSignIn(t *testing.T) {
	for name, users := range map[string]map[string]map[string]string{
		"the import made the user": nil,
		"somebody else did":        {"Directory_ann": {"sub": "theirs"}},
	} {
		shorten(t, &importWait, 2*time.Second)
		d := openReadersDesk(t)
		d.job, d.fails["StopUserImportJob"] = "InProgress", true
		ctx, leave := context.WithCancel(t.Context())
		d.looked = leave // The browser leaves while the job runs.
		if w := d.begin("ann")(ctx); w.Code == http.StatusOK || len(d.users) != 0 {
			t.Fatalf("%s: status %d, users %v", name, w.Code, d.users)
		}
		leave()
		second := d.begin("ann")
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- second(briefly(t)) }()
		select {
		case w := <-done:
			t.Fatalf("%s: the next sign-in did not wait for the job: %d %s", name, w.Code, w.Body)
		case <-time.After(100 * time.Millisecond):
		}
		d.set(func() {
			d.job = ""
			if users == nil {
				d.add(d.running)
			} else {
				d.users, d.job = users, "Stopped"
			}
		})
		w := soon(t, name, done)
		if users == nil && (w.Code != http.StatusOK || d.users["Directory_ann"]["sub"] != "sub-2") ||
			users != nil && (w.Code != http.StatusBadRequest || d.users["Directory_ann"]["sub"] != "theirs" || !strings.Contains(w.Body.String(), "without its identity")) {
			t.Errorf("%s: status %d %s, users %v", name, w.Code, w.Body, d.users)
		}
	}
}

func TestASignInWithoutAUsableImportRoleSaysWhy(t *testing.T) {
	d := openReadersDesk(t)
	d.trust = "{}"
	if w := d.begin("ann")(t.Context()); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), importRole) || len(d.users) != 0 {
		t.Errorf("status %d %s", w.Code, w.Body)
	}
}

func TestAReservedPoolEndsAWaitWithItsOwnError(t *testing.T) {
	pools := emulatorPools{&localEmulator{}}
	_, release, err := pools.Reserve(briefly(t))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	gone, leave := context.WithCancel(t.Context())
	leave()
	_, _, second := pools.Reserve(gone)
	for name, err := range map[string]error{"call": pools.Pool(gone, "ListUserPools", nil, nil), "reservation": second} {
		if !errors.Is(err, cognitoidp.ErrPoolsReserved) || !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func attributePairs(user map[string]string) []map[string]string {
	attributes := []map[string]string{}
	for name, value := range user {
		attributes = append(attributes, map[string]string{"Name": name, "Value": value})
	}
	return attributes
}
