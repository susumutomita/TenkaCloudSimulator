package cognitoidp

import (
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
)

const (
	libraryPool    = "us-east-1_library"
	libraryClient  = "0123456789abcdefghijklmnop"
	libraryBack    = "https://127.0.0.1:18447/callback"
	libraryHome    = "https://127.0.0.1:18447/signed-out"
	libraryReader  = "OperatorDirectory_reader-1"
	libraryTrigger = "arn:aws:lambda:us-east-1:000000000000:function:"
	readerIdentity = `[{"providerName":"OperatorDirectory","userId":"reader-1"}]`
)

// library is a pool owner without SAML: it refuses a password sign-in while
// its pool requires MFA, like the page of the AWS Emulator.
type library struct {
	t         *testing.T
	mu        sync.Mutex                   // a repair runs in the background
	during    func(operation string) error // runs when an operation starts
	neighbour string                       // another provider of the pool
	asked     url.Values                   // the query of the last sign-in page
	created   int
	pool      map[string]any
	client    poolClient
	provider  poolProvider
	mfa       string
	tags      map[string]string
	users     map[string]map[string]string
	disabled  map[string]bool
	passwords map[string]string
	groups    []string
	events    []map[string]any
	answers   map[string]string // trigger source to the function's answer
	broken    map[string]error  // operation to its failure
	reserved  bool
	imports   int
	modes     []string
	home      string          // the pool that answers for the domain
	forgets   map[string]bool // operations that report success and change nothing
	resolves  bool            // finds a linked user by the name of the identity
	edits     func(operation string, answer map[string]any)
	asks      func() // runs before somebody reserves the pool
	leaves    func() // runs when the pool is reserved
	page      func(target *url.URL) *url.URL
	triggered func(source string)                       // runs with a trigger
	imported  func(name string) (added bool, err error) // answers an import after it added the user
	ended     func() (added bool, err error)            // answers the end of an uncertain import
}

// reservedLibrary is the library for the one who has reserved it.
type reservedLibrary struct{ *library }

// Import adds the user of file as the AWS Emulator does: it knows neither
// required attributes nor triggers.
func (l *library) Import(ctx context.Context, pool string, file []byte) (bool, error) {
	records, err := csv.NewReader(bytes.NewReader(file)).ReadAll()
	if err != nil || len(records) != 2 || pool != libraryPool {
		l.t.Fatalf("import into %s: %v %v", pool, records, err)
	}
	user := l.newUser()
	for i, name := range records[0] {
		user[name] = records[1][i]
	}
	name := user["cognito:username"]
	if name == "" || user["cognito:mfa_enabled"] != "false" {
		l.t.Errorf("incomplete import: %v", user)
	}
	delete(user, "cognito:username")
	delete(user, "cognito:mfa_enabled")
	l.mu.Lock()
	defer l.mu.Unlock()
	l.imports++
	l.users[name] = user
	if l.imported != nil {
		return l.imported(name)
	}
	return true, nil
}

func (l *library) EndImport(_ context.Context, pool, job string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if pool != libraryPool || job != "import-1" {
		l.t.Errorf("ended the import %s of %s", job, pool)
	}
	return l.ended()
}

func (l *library) newUser() map[string]string {
	l.created++
	return map[string]string{"sub": fmt.Sprint("sub-", l.created)}
}

// enter waits until nobody has reserved the pool. The caller then holds the lock.
func (l *library) enter(ctx context.Context) error {
	for ctx.Err() == nil {
		if l.mu.Lock(); !l.reserved {
			return nil
		}
		l.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	return errors.Join(ErrPoolsReserved, ctx.Err())
}

func (l *library) Reserve(ctx context.Context) (ReservedPools, func(), error) {
	if l.asks != nil {
		l.asks()
	}
	if err := l.enter(ctx); err != nil {
		return nil, nil, err
	}
	l.reserved = true
	l.mu.Unlock()
	if l.leaves != nil {
		l.leaves()
	}
	return reservedLibrary{l}, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.reserved = false
	}, nil
}

func (l *library) Pool(ctx context.Context, operation string, input, output any) error {
	if err := l.enter(ctx); err != nil {
		return err
	}
	defer l.mu.Unlock()
	return l.perform(ctx, operation, input, output)
}

func (l reservedLibrary) Pool(ctx context.Context, operation string, input, output any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.perform(ctx, operation, input, output)
}

func (l *library) perform(ctx context.Context, operation string, input, output any) error {
	raw, err := json.Marshal(input)
	if err != nil {
		l.t.Fatal(err)
	}
	var in struct {
		UserPoolId, Domain, ClientId, ProviderName, Username, GroupName, Password, MfaConfiguration, ResourceArn, NextToken, PaginationToken string
		SoftwareTokenMfaConfiguration                                                                                                        map[string]any
		UserAttributes                                                                                                                       []poolAttribute
		UserAttributeNames, TagKeys                                                                                                          []string
		Tags                                                                                                                                 map[string]string
		DestinationUser, SourceUser                                                                                                          map[string]string
		MessageAction                                                                                                                        string
		Permanent                                                                                                                            bool
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		l.t.Fatal(err)
	}
	if l.during != nil {
		if err := l.during(operation); err != nil {
			return err
		}
	}
	if err := l.broken[operation]; err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if l.forgets[operation] {
		return nil
	}
	user := l.users[cmp.Or(in.Username, in.DestinationUser["ProviderAttributeValue"])]
	switch operation {
	case "AdminAddUserToGroup", "AdminLinkProviderForUser", "AdminUpdateUserAttributes", "AdminDeleteUserAttributes", "AdminSetUserPassword", "AdminDeleteUser":
		if !l.reserved {
			l.t.Errorf("%s ran while somebody else could replace the user", operation)
		}
		if user == nil {
			return OwnerFailure{"UserNotFoundException", "no user"}
		}
	}
	var answer any = map[string]any{}
	switch operation {
	case "DescribeUserPoolDomain":
		if in.Domain == "library" {
			answer = map[string]any{"DomainDescription": map[string]any{"Domain": in.Domain, "UserPoolId": l.home}}
		}
	case "DescribeUserPool":
		described := maps.Clone(l.pool)
		described["MfaConfiguration"] = l.mfa
		if len(l.tags) != 0 {
			described["UserPoolTags"] = l.tags
		}
		answer = map[string]any{"UserPool": described}
	case "DescribeUserPoolClient":
		if strings.Contains(in.ClientId, "/") {
			l.t.Error("a malformed client ID reached the owner")
		}
		if in.ClientId != libraryClient {
			return OwnerFailure{"ResourceNotFoundException", "no client"}
		}
		client := l.client
		client.UserPoolId = in.UserPoolId
		answer = map[string]any{"UserPoolClient": client}
	case "DescribeIdentityProvider":
		if in.ProviderName != l.provider.ProviderName {
			return OwnerFailure{"ResourceNotFoundException", "no provider"}
		}
		provider := l.provider
		provider.UserPoolId = in.UserPoolId
		answer = map[string]any{"IdentityProvider": provider}
	case "ListIdentityProviders":
		page := map[string]any{"Providers": []map[string]string{{"ProviderName": cmp.Or(l.neighbour, l.provider.ProviderName)}}}
		if l.neighbour != "" {
			page["NextToken"] = "2"
		}
		answer = page
	case "AdminGetUser":
		for name, linked := range l.users {
			if user == nil && l.resolves && linked["identities"] == readerIdentity && in.Username == libraryReader {
				in.Username, user = name, linked
			}
		}
		if user == nil {
			return OwnerFailure{"UserNotFoundException", "no user"}
		}
		answer = map[string]any{"Username": in.Username, "UserAttributes": attributeList(user), "Enabled": !l.disabled[in.Username]}
	case "ListUsers":
		// One user on each page.
		names, users := slices.Sorted(maps.Keys(l.users)), []map[string]any{}
		at, _ := strconv.Atoi(in.PaginationToken)
		page := map[string]any{}
		if at < len(names) {
			listed := l.users[names[at]]
			created, _ := strconv.ParseFloat(listed["test:created"], 64)
			users = append(users, map[string]any{"Username": names[at], "Attributes": attributeList(listed), "Enabled": !l.disabled[names[at]],
				"UserStatus": cmp.Or(listed["test:status"], "CONFIRMED"), "UserCreateDate": created})
			page["PaginationToken"] = strconv.Itoa(at + 1)
		}
		page["Users"] = users
		answer = page
	case "AdminCreateUser":
		if triggers, _ := l.pool["LambdaConfig"].(map[string]any); triggers["PreSignUp"] != nil {
			l.t.Error("the owner would run the PreSignUp trigger again")
		}
		if in.MessageAction != "SUPPRESS" {
			l.t.Error("a federated user would get an invitation")
		}
		user = l.newUser()
		for _, a := range in.UserAttributes {
			user[a.Name] = a.Value
		}
		l.users[in.Username] = user
		answer = map[string]any{"User": map[string]any{"Username": in.Username, "Attributes": attributeList(user)}}
	case "AdminDeleteUser":
		delete(l.users, in.Username)
	case "AdminUpdateUserAttributes":
		for _, a := range in.UserAttributes {
			user[a.Name] = a.Value
		}
	case "AdminDeleteUserAttributes":
		for _, name := range in.UserAttributeNames {
			delete(user, name)
		}
	case "AdminLinkProviderForUser":
		identities, _ := json.Marshal([]map[string]string{{"userId": in.SourceUser["ProviderAttributeValue"], "providerName": in.SourceUser["ProviderName"]}})
		user["identities"] = string(identities)
	case "CreateGroup":
		if slices.Contains(l.groups, in.GroupName) {
			return OwnerFailure{"GroupExistsException", "exists"}
		}
		l.groups = append(l.groups, in.GroupName)
	case "AdminListGroupsForUser":
		// One group on each page.
		page := map[string]any{"Groups": []map[string]string{{"GroupName": user["test:group"]}}, "NextToken": "2"}
		if in.NextToken == "2" {
			page = map[string]any{"Groups": []map[string]string{{"GroupName": "curators", "RoleArn": "arn:aws:iam::000000000000:role/curator"}}}
		}
		answer = page
	case "AdminAddUserToGroup":
		user["test:group"] = in.GroupName
	case "AdminSetUserPassword":
		if !in.Permanent {
			l.t.Error("the page would ask for a new password")
		}
		l.passwords[in.Username] = in.Password
	case "GetUserPoolMfaConfig":
		answer = map[string]any{"MfaConfiguration": l.mfa, "SoftwareTokenMfaConfiguration": map[string]bool{"Enabled": true}}
	case "SetUserPoolMfaConfig":
		if in.SoftwareTokenMfaConfiguration["Enabled"] != true || in.MfaConfiguration == "OPTIONAL" && l.tags[PoolMFATag] == "" {
			l.t.Error("a changed pool lost its MFA settings or the mark that restores them")
		}
		l.mfa = in.MfaConfiguration
		l.modes = append(l.modes, l.mfa)
	case "TagResource":
		maps.Copy(l.tags, in.Tags)
	case "UntagResource":
		for _, key := range in.TagKeys {
			delete(l.tags, key)
		}
	default:
		l.t.Errorf("unexpected operation %s", operation)
	}
	if output == nil {
		return nil
	}
	raw, _ = json.Marshal(answer)
	if l.edits != nil {
		var fields map[string]any
		_ = json.Unmarshal(raw, &fields)
		l.edits(operation, fields)
		raw, _ = json.Marshal(fields)
	}
	return json.Unmarshal(raw, output)
}

func (l *library) Trigger(_ context.Context, function string, event []byte) ([]byte, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reserved {
		l.t.Error("a trigger ran while it could not reach the pool")
	}
	var e map[string]any
	if err := json.Unmarshal(event, &e); err != nil {
		l.t.Fatal(err)
	}
	e["function"] = strings.TrimPrefix(function, libraryTrigger)
	l.events = append(l.events, e)
	if l.triggered != nil {
		l.triggered(e["triggerSource"].(string))
	}
	if answer, ok := l.answers[e["triggerSource"].(string)]; ok {
		return []byte(answer), strings.Contains(answer, "errorMessage"), nil
	}
	return event, false, nil
}

func (l reservedLibrary) SignIn(_ context.Context, domain string, query, form url.Values) (*url.URL, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	name := form.Get("username")
	l.asked = query
	if domain != "library" || query.Has("identity_provider") || l.mfa == "ON" || form.Get("password") == "" || l.passwords[name] != form.Get("password") {
		return nil, errors.New("the page asked again")
	}
	target, err := url.Parse(query.Get("redirect_uri"))
	if err != nil {
		return nil, err
	}
	values := target.Query()
	values.Set("code", "code-for-"+name)
	values["state"] = query["state"]
	target.RawQuery = values.Encode()
	if l.page != nil {
		target = l.page(target)
	}
	return target, nil
}

func (l *library) sources() (list []string) {
	for _, e := range l.events {
		list = append(list, e["function"].(string)+" "+e["triggerSource"].(string))
	}
	return list
}

type readingDesk struct {
	*library
	idp    hostedSignedIDP
	signIn *FederatedSignIn
}

// Every desk uses the same keys, because creating them is slow.
var (
	readingSigner = sync.OnceValues(func() (samlSigner, error) {
		key, certificate, err := newSAMLSigner()
		return samlSigner{key, certificate}, err
	})
	readingProvider struct {
		once sync.Once
		idp  hostedSignedIDP
	}
)

type samlSigner struct {
	key         *rsa.PrivateKey
	certificate *x509.Certificate
}

func openReadingDesk(t *testing.T) readingDesk {
	t.Helper()
	readingProvider.once.Do(func() { readingProvider.idp = newHostedSignedIDP(t) })
	sign := *readingProvider.idp.sign // A test can replace the key.
	idp := hostedSignedIDP{&sign, readingProvider.idp.meta}
	metadata := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/broken" {
			w.WriteHeader(http.StatusInternalServerError)
		} else if r.URL.Path != "/metadata.xml" || r.URL.RawQuery != "appid=reading%20desk" {
			http.Redirect(w, r, "/metadata.xml?appid=reading%20desk", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, withFixtureLogoutMetadata(idp.meta, fixtureSAMLLogoutBinding(federationSAMLRedirect, fixtureSignedSLO)))
	}))
	t.Cleanup(metadata.Close)
	l := &library{t: t, home: libraryPool, mfa: "ON", tags: map[string]string{}, users: map[string]map[string]string{}, disabled: map[string]bool{},
		passwords: map[string]string{}, answers: map[string]string{}, broken: map[string]error{},
		pool: map[string]any{"Id": libraryPool, "SchemaAttributes": schema(), "Arn": "arn:aws:cognito-idp:us-east-1:000000000000:userpool/" + libraryPool, "LambdaConfig": map[string]any{
			"PreSignUp": libraryTrigger + "guard", "PostConfirmation": libraryTrigger + "welcome", "PreAuthentication": libraryTrigger + "guard", "PostAuthentication": libraryTrigger + "log"}},
		client: poolClient{ClientId: libraryClient, CallbackURLs: []string{libraryBack}, LogoutURLs: []string{libraryHome}, AllowedOAuthFlows: []string{"code"},
			AllowedOAuthScopes: []string{"openid", "library/read"}, SupportedIdentityProviders: []string{"OperatorDirectory"}, AllowedOAuthFlowsUserPoolClient: true},
		provider: poolProvider{ProviderName: "OperatorDirectory", ProviderType: "SAML", AttributeMapping: map[string]string{"email": "urn:mail"},
			ProviderDetails: map[string]string{"MetadataURL": metadata.URL + "/metadata.xml?appid=reading%20desk", "IDPSignout": "true"}},
	}
	roots := x509.NewCertPool()
	roots.AddCert(metadata.Certificate())
	return readingDesk{l, idp, nil}.reopen(func() (*x509.CertPool, error) { return roots, nil })
}

// reopen returns the desk with a new process in front of the same library.
func (d readingDesk) reopen(roots func() (*x509.CertPool, error)) readingDesk {
	d.t.Helper()
	signIn, err := newFederatedSignIn(d.library, hostedFixtureOrigin, roots, func() (*rsa.PrivateKey, *x509.Certificate, error) {
		signer, err := readingSigner()
		return signer.key, signer.certificate, err
	})
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(signIn.Close)
	d.signIn = signIn
	return d
}

// soon returns the next value of a channel. A test ends here if there is none.
func soon[T any](t *testing.T, what string, values <-chan T) (value T) {
	t.Helper()
	select {
	case value = <-values:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: nothing after ten seconds", what)
	}
	return value
}

// briefly bounds a call that would wait without end if a turn got lost.
func briefly(t *testing.T) context.Context {
	ctx, done := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(done)
	return ctx
}

// repaired waits until nothing is left to put back.
func (d readingDesk) repaired() {
	d.t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.signIn.repair.Wait()
	}()
	soon(d.t, "the end of the repairs", done)
}

// asksForCode reports whether the triggers of a sign-in have run. Its next
// reservation is the one for the code. One more precedes the page.
func (d readingDesk) asksForCode() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	ran := d.sources()
	return len(ran) != 0 && strings.Contains(ran[len(ran)-1], " Post")
}

func (d readingDesk) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	d.signIn.ServeHTTP(w, r)
	return w
}

func visit(path string) *http.Request {
	r := hostedFixtureRequest(http.MethodGet, path, nil)
	r.URL.Scheme, r.URL.Host = "", ""
	return r
}

func libraryQuery(changes ...string) url.Values {
	q := url.Values{"response_type": {"code"}, "client_id": {libraryClient}, "redirect_uri": {libraryBack}, "scope": {"openid library/read"},
		"state": {fixtureHostedState}, "nonce": {"n-0 S6_WzA2Mj"}, "code_challenge": {hostedDigest(strings.Repeat("v", 43))}, "code_challenge_method": {"S256"}, "identity_provider": {"OperatorDirectory"}}
	for i := 0; i < len(changes); i += 2 {
		q.Set(changes[i], changes[i+1])
	}
	return q
}

func without(names ...string) url.Values {
	q := libraryQuery()
	for _, name := range names {
		q.Del(name)
	}
	return q
}

func decodeRedirect(t *testing.T, location, field string, message any) *url.URL {
	t.Helper()
	u, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := base64.StdEncoding.DecodeString(u.Query().Get(field))
	if err != nil {
		t.Fatal(err)
	}
	if err := xml.NewDecoder(flate.NewReader(bytes.NewReader(compressed))).Decode(message); err != nil {
		t.Fatal(err)
	}
	return u
}

func (d readingDesk) begin(query url.Values) hostedLogin {
	d.t.Helper()
	w := d.serve(visit("/library/oauth2/authorize?" + query.Encode()))
	if w.Code != http.StatusFound {
		d.t.Fatalf("sign-in did not start: %d %s", w.Code, w.Body)
	}
	login := hostedLogin{cookie: w.Result().Cookies()[0]}
	u := decodeRedirect(d.t, w.Header().Get("Location"), "SAMLRequest", &login.auth)
	if hostedOrigin(u) != fixtureHostedIDP || u.Query().Get("Signature") == "" || login.auth.Issuer.Value != "urn:amazon:cognito:sp:"+libraryPool ||
		login.auth.AssertionConsumerServiceURL != hostedFixtureOrigin+"/library/saml2/idpresponse" {
		d.t.Fatal("the request does not come from this pool's service provider")
	}
	login.relay = u.Query().Get("RelayState")
	return login
}

func mailbox(values ...string) saml.Attribute {
	a := saml.Attribute{Name: "urn:mail"}
	for _, v := range values {
		a.Values = append(a.Values, saml.AttributeValue{Value: v})
	}
	return a
}

func (d readingDesk) answer(login hostedLogin, configure func(*saml.Assertion), attributes ...saml.Attribute) *httptest.ResponseRecorder {
	d.t.Helper()
	return d.serve(hostedACSRequest(login, d.idp.signedAssertionForm(d.t, login, "", saml.NameID{Value: "reader-1"}, configure, attributes...)))
}

// returned is the address that the page gives to the browser.
func returned(t *testing.T, w *httptest.ResponseRecorder) url.Values {
	t.Helper()
	page := etree.NewDocument()
	if err := page.ReadFromString(strings.Replace(w.Body.String(), "<!doctype html>", "", 1)); err != nil || w.Code != http.StatusOK {
		t.Fatalf("no page returns the browser to the application: %d %s", w.Code, w.Body)
	}
	u, err := url.Parse(page.FindElement("//a[@id='callback']").SelectAttrValue("href", ""))
	if err != nil || hostedOrigin(u)+u.Path != libraryBack || u.Query().Get("state") != fixtureHostedState {
		t.Fatalf("the browser returns to another address: %v", u)
	}
	return u.Query()
}

func TestFederatedSignInRecordsTheUserAndReturnsTheOwnersCode(t *testing.T) {
	d := openReadingDesk(t)
	d.client.WriteAttributes = []string{"email"}
	first := returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")))
	if first.Get("code") != "code-for-"+libraryReader {
		t.Fatalf("no code of the owner: %v", first)
	}
	// The owner binds the code to the application's own request.
	want := libraryQuery()
	want.Del("identity_provider")
	if !reflect.DeepEqual(d.asked, want) {
		t.Fatalf("the owner's page received %v, not %v", d.asked, want)
	}
	user := d.users[libraryReader]
	if user["email"] != "one@example.invalid" || user["identities"] != readerIdentity || user["test:group"] != libraryPool+"_OperatorDirectory" {
		t.Fatalf("federated user: %v", user)
	}
	if want := []string{"guard PreSignUp_ExternalProvider", "welcome PostConfirmation_ConfirmSignUp"}; !slices.Equal(d.sources(), want) {
		t.Fatalf("first sign-in ran %v", d.sources())
	}
	known := d.passwords[libraryReader]
	d.events = nil
	if returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("two@example.invalid"))).Get("code") == "" || d.users[libraryReader]["email"] != "two@example.invalid" {
		t.Fatal("a later sign-in did not bring the attributes up to date")
	}
	if want := []string{"guard PreAuthentication_Authentication", "log PostAuthentication_Authentication"}; !slices.Equal(d.sources(), want) {
		t.Fatalf("later sign-in ran %v", d.sources())
	}
	event := d.events[0]
	attributes := event["request"].(map[string]any)["userAttributes"].(map[string]any)
	if event["userName"] != libraryReader || event["userPoolId"] != libraryPool || event["region"] != "us-east-1" || event["callerContext"].(map[string]any)["clientId"] != libraryClient ||
		attributes["cognito:user_status"] != "EXTERNAL_PROVIDER" || attributes["email"] != "two@example.invalid" || attributes["identities"] != user["identities"] || attributes["sub"] != "sub-1" {
		t.Fatalf("trigger event: %v", event)
	}
	if d.mfa != "ON" || len(d.tags) != 0 || d.reserved || !slices.Equal(d.modes, []string{"OPTIONAL", "ON", "OPTIONAL", "ON"}) || d.passwords[libraryReader] == known {
		t.Fatalf("pool after the sign-ins: mfa %s, tags %v, changes %v", d.mfa, d.tags, d.modes)
	}
}

func TestFederatedSignInFollowsThePoolsUsernameCase(t *testing.T) {
	for _, sensitive := range []bool{true, false} {
		d := openReadingDesk(t)
		d.mfa, d.broken["TagResource"] = "OFF", errors.New("this pool needs no mark")
		d.pool["UsernameConfiguration"] = map[string]bool{"CaseSensitive": sensitive}
		returned(t, d.answer(d.begin(libraryQuery()), nil))
		if want := map[bool]string{true: libraryReader, false: strings.ToLower(libraryReader)}[sensitive]; d.users[want] == nil || len(d.users) != 1 {
			t.Errorf("case sensitive %v: users %v", sensitive, d.users)
		}
		if len(d.modes) != 0 || d.mfa != "OFF" {
			t.Error("a pool without required MFA was changed")
		}
	}
}

type refusedRequest struct {
	query  url.Values
	domain string
	change func(readingDesk)
	text   string
}

func TestFederatedSignInRefusesUnregisteredRequests(t *testing.T) {
	const elsewhere = "must be HTTPS addresses of 127.0.0.1."
	registered := func(callback string) refusedRequest {
		return refusedRequest{query: libraryQuery("redirect_uri", callback), text: "has a query or a fragment",
			change: func(d readingDesk) { d.client.CallbackURLs = append(d.client.CallbackURLs, callback) }}
	}
	answers := func(operation, part, field, value string) refusedRequest {
		return refusedRequest{change: func(d readingDesk) {
			d.edits = func(now string, answer map[string]any) {
				if now == operation {
					answer[part].(map[string]any)[field] = value
				}
			}
		}}
	}
	signOutAt := func(address string) func(readingDesk) {
		return func(d readingDesk) {
			d.provider.ProviderDetails = map[string]string{"IDPSignout": "true", "MetadataFile": withFixtureLogoutMetadata(d.idp.meta, fixtureSAMLLogoutBinding(federationSAMLRedirect, address))}
		}
	}
	for name, tc := range map[string]refusedRequest{
		"another domain":             {domain: "archive"},
		"unknown client":             {query: libraryQuery("client_id", "abcdefghijklmnop0123456789")},
		"malformed client":           {query: libraryQuery("client_id", "../clients")},
		"unregistered callback":      {query: libraryQuery("redirect_uri", libraryBack+"/other"), text: "not a callback URL"},
		"callback with a query":      registered(libraryBack + "?app=one"),
		"callback with a code":       registered(libraryBack + "?code=own"),
		"callback with a fragment":   registered(libraryBack + "#top"),
		"unreadable callback":        {query: libraryQuery("redirect_uri", libraryBack+"/%zz"), change: registered(libraryBack + "/%zz").change, text: "not an HTTP or HTTPS address"},
		"callback of another scheme": {query: libraryQuery("redirect_uri", "bookapp://back"), change: registered("bookapp://back").change, text: "not an HTTP or HTTPS address"},
		"empty state":                {query: libraryQuery("state", ""), text: "state parameter is empty"},
		"scope of another client":    {query: libraryQuery("scope", "openid library/write")},
		"unknown provider":           {query: libraryQuery("identity_provider", "Other")},
		"implicit flow":              {query: libraryQuery("response_type", "token")},
		"unsupported parameter":      {query: libraryQuery("prompt", "none")},
		"repeated hint":              {query: url.Values{"login_hint": {"ada@example.com", "bob@example.com"}}},
		"repeated parameter":         {query: url.Values{"client_id": {libraryClient, libraryClient}}},
		"challenge without method":   {query: without("code_challenge_method"), text: "PKCE"},
		"method without challenge":   {query: without("code_challenge"), text: "PKCE"},
		"empty challenge":            {query: libraryQuery("code_challenge", ""), text: "PKCE"},
		"plain challenge":            {query: libraryQuery("code_challenge_method", "plain", "code_challenge", strings.Repeat("v", 43)), text: "PKCE"},
		"short challenge":            {query: libraryQuery("code_challenge", hostedDigest("v")[:42]), text: "PKCE"},
		"padded challenge":           {query: libraryQuery("code_challenge", hostedDigest("v")+"="), text: "PKCE"},
		"challenge with stray bits":  {query: libraryQuery("code_challenge", strings.Repeat("A", 42)+"B"), text: "PKCE"},
		"provider for no client":     {change: func(d readingDesk) { d.client.SupportedIdentityProviders = []string{"COGNITO"} }},
		"client without OAuth":       {change: func(d readingDesk) { d.client.AllowedOAuthFlowsUserPoolClient = false }},
		"client without code flow":   {change: func(d readingDesk) { d.client.AllowedOAuthFlows = []string{"implicit"} }},
		"provider of another type":   {change: func(d readingDesk) { d.provider.ProviderType = "OIDC" }},
		"encrypted responses":        {change: func(d readingDesk) { d.provider.ProviderDetails["EncryptedResponses"] = "true" }},
		"later token trigger": {change: func(d readingDesk) {
			d.pool["LambdaConfig"].(map[string]any)["PreTokenGenerationConfig"] = map[string]string{"LambdaArn": "f", "LambdaVersion": "V2_0"}
		}, text: "Only version V1_0"},
		"token trigger without a version": {change: func(d readingDesk) {
			d.pool["LambdaConfig"].(map[string]any)["PreTokenGenerationConfig"] = map[string]string{"LambdaArn": "f"}
		}, text: "Only version V1_0"},
		"token trigger without a function": {change: func(d readingDesk) {
			d.pool["LambdaConfig"].(map[string]any)["PreTokenGenerationConfig"] = map[string]string{"LambdaVersion": "V1_0"}
		}, text: "Only version V1_0"},
		"two token triggers": {change: func(d readingDesk) {
			d.pool["LambdaConfig"].(map[string]any)["PreTokenGeneration"] = "f"
			d.pool["LambdaConfig"].(map[string]any)["PreTokenGenerationConfig"] = map[string]string{"LambdaArn": "g", "LambdaVersion": "V1_0"}
		}, text: "Only version V1_0"},
		"import without a mark": {change: func(d readingDesk) { d.pool["SchemaAttributes"] = nil }, text: "attribute zoneinfo cannot be changed"},
		"import with a mark that stays": {change: func(d readingDesk) {
			d.pool["SchemaAttributes"] = []map[string]any{{"Name": "zoneinfo", "Mutable": false}, {"Name": "locale", "Mutable": true}}
		}, text: "attribute zoneinfo cannot be changed"},
		"email user names": {change: func(d readingDesk) { d.pool["UsernameAttributes"] = []string{"email"} }},
		"inbound trigger": {change: func(d readingDesk) {
			d.pool["LambdaConfig"].(map[string]any)["InboundFederation"] = map[string]string{}
		}},
		"metadata elsewhere": {change: func(d readingDesk) {
			d.provider.ProviderDetails["MetadataURL"] = "https://idp.example.invalid/metadata.xml"
		}},
		"another pool":                  {change: func(d readingDesk) { d.pool["Id"] = "us-east-1_Archive" }},
		"answer about another domain":   answers("DescribeUserPoolDomain", "DomainDescription", "Domain", "archive"),
		"answer about another client":   answers("DescribeUserPoolClient", "UserPoolClient", "ClientId", "abcdefghijklmnop0123456789"),
		"answer about another provider": answers("DescribeIdentityProvider", "IdentityProvider", "ProviderName", "Other"),
		"client of another pool":        answers("DescribeUserPoolClient", "UserPoolClient", "UserPoolId", "us-east-1_Archive"),
		"provider of another pool":      answers("DescribeIdentityProvider", "IdentityProvider", "UserPoolId", "us-east-1_Archive"),
		"metadata with a fragment":      {change: func(d readingDesk) { d.provider.ProviderDetails["MetadataURL"] += "#desk" }, text: "must be an HTTPS address"},
		"metadata without TLS":          {change: func(d readingDesk) { d.provider.ProviderDetails["MetadataURL"] = "http://127.0.0.1:9/metadata.xml" }, text: "must be an HTTPS address"},
		"metadata with an error": {change: func(d readingDesk) {
			d.provider.ProviderDetails["MetadataURL"] = strings.Replace(d.provider.ProviderDetails["MetadataURL"], "/metadata.xml", "/broken", 1)
		}},
		"metadata without a key": {change: func(d readingDesk) {
			d.provider.ProviderDetails = map[string]string{"MetadataFile": regexp.MustCompile(`(?s)<([a-z]*:?)KeyDescriptor.*</[a-z]*:?KeyDescriptor>`).ReplaceAllString(d.idp.meta, "")}
		}},
		"sign-in page without TLS": {change: func(d readingDesk) {
			d.provider.ProviderDetails = map[string]string{"MetadataFile": strings.ReplaceAll(d.idp.meta, `Location="https://`, `Location="http://`)}
		}, text: elsewhere},
		"sign-in page of another host": {change: func(d readingDesk) {
			d.idp.meta = strings.ReplaceAll(d.idp.meta, `Location="https://127.0.0.1:`, `Location="https://127.0.0.2:`)
			signOutAt(fixtureSignedSLO)(d)
		}, text: elsewhere},
		"sign-out page without TLS":     {change: signOutAt("http://127.0.0.1:18081/saml2/logout"), text: elsewhere},
		"sign-out page of another host": {change: signOutAt("https://[::1]:18081/saml2/logout"), text: elsewhere},
		"metadata behind a move":        {change: func(d readingDesk) { d.provider.ProviderDetails["MetadataURL"] += "/moved" }},
		"metadata of no provider":       {change: func(d readingDesk) { d.provider.ProviderDetails = map[string]string{"MetadataFile": "<html/>"} }},
		"metadata not trusted": {change: func(d readingDesk) {
			d.signIn.roots = func() (*x509.CertPool, error) { return x509.NewCertPool(), nil }
		}},
		"no trusted authority": {change: func(d readingDesk) {
			d.signIn.roots = func() (*x509.CertPool, error) { return nil, errors.New("none") }
		}},
		"owner unavailable": {change: func(d readingDesk) { d.broken["DescribeUserPoolClient"] = errors.New("secret detail") }},
	} {
		t.Run(name, func(t *testing.T) {
			d := openReadingDesk(t)
			if tc.change != nil {
				tc.change(d)
			}
			if tc.query == nil {
				tc.query = libraryQuery()
			}
			if tc.domain == "" {
				tc.domain = "library"
			}
			w := d.serve(visit("/" + tc.domain + "/oauth2/authorize?" + tc.query.Encode()))
			if w.Code != http.StatusBadRequest && w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 || len(d.signIn.requests) != 0 {
				t.Fatalf("status %d, location %q", w.Code, w.Header().Get("Location"))
			}
			if !strings.Contains(w.Body.String(), tc.text) {
				t.Fatalf("answered %s", w.Body)
			}
			if strings.Contains(w.Body.String(), "secret") {
				t.Fatal("the browser saw a detail of the owner")
			}
		})
	}
}

func TestFederatedSignInAcceptsOnlyItsOwnBrowserAddress(t *testing.T) {
	d := openReadingDesk(t)
	path := "/library/oauth2/authorize?" + libraryQuery().Encode()
	for name, change := range map[string]func(*http.Request){
		"another host":    func(r *http.Request) { r.Host = "127.0.0.1:1" },
		"remote peer":     func(r *http.Request) { r.RemoteAddr = "192.0.2.1:4000" },
		"no TLS":          func(r *http.Request) { r.TLS = nil },
		"credentials":     func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") },
		"proxy":           func(r *http.Request) { r.Header.Set("X-Forwarded-For", "127.0.0.1") },
		"another method":  func(r *http.Request) { r.Method = http.MethodPost },
		"encoded path":    func(r *http.Request) { r.URL.RawPath = "/library/oauth2%2Fauthorize" },
		"malformed name":  func(r *http.Request) { r.URL.Path = "/Library/oauth2/authorize" },
		"other operation": func(r *http.Request) { r.URL.Path = "/library/oauth2/token" },
	} {
		r := visit(path)
		change(r)
		if w := d.serve(r); w.Code != http.StatusForbidden && w.Code != http.StatusNotFound || len(d.signIn.requests) != 0 {
			t.Errorf("%s: status %d", name, w.Code)
		}
	}
}

func TestFederatedSignInAcceptsOneValidAnswer(t *testing.T) {
	later := func(a *saml.Assertion, by time.Duration) {
		at := time.Now().UTC().Add(by)
		a.Conditions.NotOnOrAfter, a.Subject.SubjectConfirmations[0].SubjectConfirmationData.NotOnOrAfter = at, at
	}
	for name, tc := range map[string]struct {
		assertion func(*saml.Assertion)
		form      func(url.Values)
		request   func(*http.Request)
		change    func(readingDesk)
		reusable  bool
	}{
		"another browser":       {request: func(r *http.Request) { r.Header.Del("Cookie") }, reusable: true},
		"cookie of another tab": {request: func(r *http.Request) { r.Header.Set("Cookie", r.Header.Get("Cookie")+"x") }, reusable: true},
		"two cookies":           {request: func(r *http.Request) { r.Header.Set("Cookie", r.Header.Get("Cookie")+"; "+r.Header.Get("Cookie")) }, reusable: true},
		"another relay state":   {form: func(v url.Values) { v.Set("RelayState", hostedRandom()) }, reusable: true},
		"extra field":           {form: func(v url.Values) { v.Set("code", "x") }, reusable: true},
		"not base64":            {form: func(v url.Values) { v.Set("SAMLResponse", "%%%") }},
		"answer to another sign-in": {assertion: func(a *saml.Assertion) {
			a.Subject.SubjectConfirmations[0].SubjectConfirmationData.InResponseTo = "id-other"
		}},
		"another audience": {assertion: func(a *saml.Assertion) { a.Conditions.AudienceRestrictions[0].Audience.Value = "urn:other" }},
		"another recipient": {assertion: func(a *saml.Assertion) {
			a.Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient = "https://127.0.0.1:1/"
		}},
		"another issuer":           {assertion: func(a *saml.Assertion) { a.Issuer.Value = "urn:other" }},
		"expired":                  {assertion: func(a *saml.Assertion) { later(a, -10*time.Minute) }},
		"valid for too long":       {assertion: func(a *saml.Assertion) { later(a, time.Hour) }},
		"no usable name":           {assertion: func(a *saml.Assertion) { a.Subject.NameID.Value = "two words" }},
		"name with an alias":       {assertion: func(a *saml.Assertion) { a.Subject.NameID.SPProvidedID = "reader-2" }},
		"name of another provider": {assertion: func(a *saml.Assertion) { a.Subject.NameID.NameQualifier = "urn:other" }},
		"name for another service": {assertion: func(a *saml.Assertion) { a.Subject.NameID.SPNameQualifier = "urn:other" }},
		"changed after signing": {form: func(v url.Values) {
			raw, _ := base64.StdEncoding.DecodeString(v.Get("SAMLResponse"))
			v.Set("SAMLResponse", base64.StdEncoding.EncodeToString(bytes.Replace(raw, []byte("reader-1"), []byte("reader-2"), 1)))
		}},
		"key of another provider": {change: func(d readingDesk) { *d.idp.sign = *newHostedSignedIDP(t).sign }},
		"late":                    {change: func(d readingDesk) { d.expire() }},
		"client withdrawn":        {change: func(d readingDesk) { d.client.SupportedIdentityProviders = nil }},
		"provider replaced":       {change: func(d readingDesk) { d.provider.ProviderDetails["MetadataURL"] += "?" }},
		"metadata document added": {change: func(d readingDesk) { d.provider.ProviderDetails["MetadataFile"] = "<EntityDescriptor/>" }},
		"domain moved to another pool": {
			change: func(d readingDesk) { d.home, d.pool["Id"] = "us-east-1_archive", "us-east-1_archive" },
			assertion: func(a *saml.Assertion) {
				a.Conditions.AudienceRestrictions[0].Audience.Value = "urn:amazon:cognito:sp:us-east-1_archive"
			},
		},
		"trigger added": {change: func(d readingDesk) { d.pool["LambdaConfig"].(map[string]any)["InboundFederation"] = "f" }},
	} {
		t.Run(name, func(t *testing.T) {
			d := openReadingDesk(t)
			login := d.begin(libraryQuery())
			valid := *d.idp.sign
			if tc.change != nil {
				tc.change(d)
			}
			form := d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, tc.assertion, mailbox("one@example.invalid"))
			if tc.form != nil {
				tc.form(form)
			}
			r := hostedACSRequest(login, form)
			if tc.request != nil {
				tc.request(r)
			}
			if w := d.serve(r); w.Code != http.StatusBadRequest || len(d.users) != 0 || len(d.passwords) != 0 || len(d.events) != 0 {
				t.Fatalf("status %d %s, users %v", w.Code, w.Body, d.users)
			}
			// An answer that belongs to this browser is used up. Another one
			// cannot end somebody else's sign-in.
			*d.idp.sign = valid
			if w := d.answer(login, nil, mailbox("one@example.invalid")); (w.Code == http.StatusOK) != tc.reusable {
				t.Fatalf("the same sign-in then answered %d", w.Code)
			}
		})
	}
	d := openReadingDesk(t)
	login := d.begin(libraryQuery())
	returned(t, d.answer(login, nil))
	if w := d.answer(login, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("a repeated answer got %d", w.Code)
	}
}

func (d readingDesk) expire() {
	for key, pending := range d.signIn.requests {
		pending.until = time.Now()
		d.signIn.requests[key] = pending
	}
}

func TestFederatedSignInLimitsWaitingRequests(t *testing.T) {
	d := openReadingDesk(t)
	for range federatedLimit {
		d.begin(libraryQuery())
	}
	path := "/library/oauth2/authorize?" + libraryQuery().Encode()
	if w := d.serve(visit(path)); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d", w.Code)
	}
	d.expire()
	d.begin(libraryQuery())
	if len(d.signIn.requests) != 1 {
		t.Fatalf("%d requests wait", len(d.signIn.requests))
	}
}

func TestFederatedSignInReportsATriggersRefusal(t *testing.T) {
	for source, trigger := range map[string]string{
		"PreSignUp_ExternalProvider": "PreSignUp", "PostConfirmation_ConfirmSignUp": "PostConfirmation",
		"PreAuthentication_Authentication": "PreAuthentication", "PostAuthentication_Authentication": "PostAuthentication",
	} {
		for answer, message := range map[string]string{`{"errorMessage":"not on the list"}`: "not on the list", `null`: "Unrecognizable lambda output"} {
			d := openReadingDesk(t)
			if strings.HasSuffix(source, "_Authentication") {
				returned(t, d.answer(d.begin(libraryQuery()), nil))
			}
			d.passwords, d.answers[source] = map[string]string{}, answer
			w := d.answer(d.begin(libraryQuery()), withSession, mailbox("two@example.invalid"))
			q := returned(t, w)
			if q.Has("code") || q.Get("error") != "invalid_request" || q.Get("error_description") != trigger+" failed with error "+message+"." || len(d.passwords) != 0 {
				t.Errorf("%s: %v", source, q)
			}
			if len(w.Result().Cookies()) != 1 || len(d.signIn.sessions) != 0 {
				t.Errorf("%s: a refused sign-in started a session", source)
			}
			if trigger == "PreSignUp" && len(d.users) != 0 || trigger == "PreAuthentication" && d.users[libraryReader]["email"] != "" {
				t.Errorf("%s: a refused sign-in changed the user", source)
			}
		}
	}
}

// The browser is away for long: at the provider, in the queue behind another
// sign-in, or during a trigger. It returns only to an address that the client
// still has.
func TestASignInReturnsOnlyToAnAddressThatIsStillRegistered(t *testing.T) {
	withdraw := func(d readingDesk) { d.client.CallbackURLs = []string{libraryBack + "/other"} }
	move := func(d readingDesk) { d.home, d.pool["Id"] = "us-east-1_archive", "us-east-1_archive" }
	for name, tc := range map[string]struct {
		source, answer string // the trigger during which it happens, and its answer
		change         func(readingDesk)
	}{
		"withdrawn before the code":    {"PostConfirmation_ConfirmSignUp", "", withdraw},
		"withdrawn before the refusal": {"PreSignUp_ExternalProvider", `{"errorMessage":"not on the list"}`, withdraw},
		"the domain moved":             {"PreSignUp_ExternalProvider", `{"errorMessage":"not on the list"}`, move},
	} {
		d := openReadingDesk(t)
		if tc.answer != "" {
			d.answers[tc.source] = tc.answer
		}
		d.triggered = func(source string) {
			if source == tc.source {
				tc.change(d)
			}
		}
		w := d.answer(d.begin(libraryQuery()), withSession)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), libraryBack) || len(d.signIn.sessions) != 0 {
			t.Errorf("%s: status %d %s, %d sessions", name, w.Code, w.Body, len(d.signIn.sessions))
		}
	}
}

// The pool, the client and the provider are read one after another. An address
// that was registered only before a change does not count together with a
// provider that is there only after it.
func TestTheBrowserReturnsOnlyIfItsRegistrationsWereValidTogether(t *testing.T) {
	signIn := func(answer string) func(d readingDesk, begin func()) *httptest.ResponseRecorder {
		return func(d readingDesk, begin func()) *httptest.ResponseRecorder {
			d.answers["PostConfirmation_ConfirmSignUp"] = answer
			d.triggered = func(source string) {
				if source == "PostConfirmation_ConfirmSignUp" {
					d.provider.ProviderDetails["MetadataFile"] = "<EntityDescriptor/>"
					begin()
				}
			}
			return d.answer(d.begin(libraryQuery()), withSession)
		}
	}
	restore := func(d readingDesk) {
		d.client.CallbackURLs = nil
		delete(d.provider.ProviderDetails, "MetadataFile")
	}
	for name, tc := range map[string]struct {
		leave  func(d readingDesk, begin func()) *httptest.ResponseRecorder
		change func(readingDesk)
	}{
		"a code":    {signIn("{}"), restore},
		"a refusal": {signIn(`{"errorMessage":"not yet"}`), restore},
		"a sign-out without the provider": {func(d readingDesk, begin func()) *httptest.ResponseRecorder {
			session := d.session()
			begin()
			return d.signOut(session)
		}, func(d readingDesk) { d.client.LogoutURLs, d.provider.ProviderName = nil, "Other" }},
		"a sign-out at the provider": {func(d readingDesk, begin func()) *httptest.ResponseRecorder {
			out := d.signOutAtProvider(d.session())
			d.client.LogoutURLs = nil
			begin()
			return d.serve(d.confirmation(out, out.request.ID, saml.StatusSuccess, out.browser))
		}, func(d readingDesk) {
			d.client.LogoutURLs, d.home, d.pool["Id"] = []string{libraryHome}, "us-east-1_archive", "us-east-1_archive"
		}},
	} {
		for moment := 1; ; moment++ {
			d := openReadingDesk(t)
			watched, seen := false, 0
			act := func() { // The caller holds the lock.
				if watched && !d.reserved {
					if seen++; seen == moment {
						tc.change(d)
					}
				}
			}
			d.asks = func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				act()
			}
			d.during = func(string) error {
				act()
				return nil
			}
			w := tc.leave(d, func() { watched = true })
			if seen < moment {
				if moment == 1 {
					t.Errorf("%s: nobody else could change the pool", name)
				}
				break
			}
			if w.Code != http.StatusBadRequest || strings.Contains(w.Header().Get("Location")+w.Body.String(), "https://127.0.0.1:18447/") {
				t.Errorf("%s, changed at moment %d: status %d to %s %s", name, moment, w.Code, w.Header().Get("Location"), w.Body)
			}
		}
	}
}

func TestFederatedSignInShortensATriggersMessage(t *testing.T) {
	d := openReadingDesk(t)
	d.answers["PreSignUp_ExternalProvider"] = `{"errorMessage":"` + strings.Repeat("あ", 300) + `"}`
	q := returned(t, d.answer(d.begin(libraryQuery()), nil))
	if want := "PreSignUp failed with error " + strings.Repeat("あ", 170) + "."; q.Get("error_description") != want {
		t.Fatalf("%d bytes: %s", len(q.Get("error_description")), q.Get("error_description"))
	}
}

// Cognito does not require PKCE of a client. The owner sees that it is absent.
func TestFederatedSignInAcceptsARequestWithoutPKCE(t *testing.T) {
	d := openReadingDesk(t)
	query := without("code_challenge", "code_challenge_method")
	if returned(t, d.answer(d.begin(query), nil)).Get("code") == "" || d.asked.Has("code_challenge") || d.asked.Has("code_challenge_method") {
		t.Fatalf("the owner's page received %v", d.asked)
	}
}

// The owner's page writes the scopes of a request with one space between them, and
// the ones of the client if there are none. Its form is read only if the request
// names the same.
func TestFederatedSignInNamesTheScopesThatTheOwnersPageNames(t *testing.T) {
	for name, c := range map[string]struct {
		query url.Values
		want  string
	}{
		"none":         {without("scope"), "openid library/read"},
		"empty":        {libraryQuery("scope", ""), "openid library/read"},
		"only spaces":  {libraryQuery("scope", "  "), "openid library/read"},
		"one":          {libraryQuery("scope", "openid"), "openid"},
		"with a hint":  {libraryQuery("scope", "openid", "login_hint", "ada@example.com"), "openid"},
		"other order":  {libraryQuery("scope", "library/read openid"), "library/read openid"},
		"extra spaces": {libraryQuery("scope", " openid  library/read "), "openid library/read"},
	} {
		t.Run(name, func(t *testing.T) {
			d := openReadingDesk(t)
			if returned(t, d.answer(d.begin(c.query), nil)).Get("code") == "" || !slices.Equal(d.asked["scope"], []string{c.want}) {
				t.Fatalf("the owner's page received %q", d.asked["scope"])
			}
		})
	}
}

// Cognito lets an application on this computer do without TLS.
func TestFederatedSignInReturnsToAnHTTPAddress(t *testing.T) {
	const back = "http://localhost:18447/callback"
	d := openReadingDesk(t)
	d.client.CallbackURLs = []string{back}
	w := d.answer(d.begin(libraryQuery("redirect_uri", back)), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="`+back+"?code=code-for-"+libraryReader) {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
}

func TestFederatedSignInAcceptsARequestWithoutAState(t *testing.T) {
	d := openReadingDesk(t)
	w := d.answer(d.begin(without("state")), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"`+libraryBack+"?code=code-for-"+libraryReader+`"`) || d.asked.Has("state") {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
}

func TestASignInReturnsOnlyTheCompleteCallback(t *testing.T) {
	const callback = "https://127.0.0.1:18447/a%2Fb"
	query := url.Values{"redirect_uri": {callback}, "state": {"s 1"}}
	for answer, want := range map[string]bool{
		callback + "?code=c&state=s+1":                     true,
		callback + "?state=s%201&code=c":                   true,
		"https://127.0.0.1:18447/a/b?code=c&state=s+1":     false,
		"http://127.0.0.1:18447/a%2Fb?code=c&state=s+1":    false,
		"https://127.0.0.1:18448/a%2Fb?code=c&state=s+1":   false,
		"https://u@127.0.0.1:18447/a%2Fb?code=c&state=s+1": false,
		callback + "?code=c&code=d&state=s+1":              false,
		callback + "?code=&code=c&state=s+1":               false,
		callback + "?code=&state=s+1":                      false,
		callback + "?state=s+1":                            false,
		callback + "?code=c&state=s+1&state=s+1":           false,
		callback + "?code=c&state=s+2":                     false,
		callback + "?code=c":                               false,
		callback + "?code=c&state=s+1&next=x":              false,
		callback + "?code=c&state=s+1&next=%zz":            false,
		callback + "?code=c&state=s+1&a=1;b=2":             false,
		callback + "?code=c&state=s+1#code=d":              false,
		callback + "?app=one?code=c&state=s+1":             false,
	} {
		target, err := url.Parse(answer)
		if err != nil || answersSignIn(target, query) != want {
			t.Errorf("%s: %v, not %v", answer, err, want)
		}
	}
	// Without a state in the request, neither answer has one.
	stateless := url.Values{"redirect_uri": {callback}}
	for answer, want := range map[string]bool{callback + "?code=c": true, callback + "?code=c&state=": false} {
		if target, err := url.Parse(answer); err != nil || answersSignIn(target, stateless) != want {
			t.Errorf("%s without a state: %v, not %v", answer, err, want)
		}
	}
	for state, end := range map[string]string{"": "", "s 1": "&state=s+1"} {
		var states []string
		if state != "" {
			states = []string{state}
		}
		const refused = callback + "?error=invalid_request&error_description=PreSignUp+failed+with+error+no."
		if target, err := (triggerRefusal{"PreSignUp", "no"}).callback(callback, states); err != nil || target.String() != refused+end {
			t.Errorf("state %q: refused at %v %v", state, target, err)
		}
	}
}

func TestFederatedSignInAcceptsAnEmptyTriggerSetting(t *testing.T) {
	d := openReadingDesk(t)
	d.pool["LambdaConfig"].(map[string]any)["PreTokenGeneration"] = ""
	if returned(t, d.answer(d.begin(libraryQuery()), nil)).Get("code") == "" {
		t.Fatal("no code")
	}
}

func TestFederatedSignInKeepsOtherUsersApart(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(readingDesk)
		reason string
	}{
		"user of the pool itself": {func(d readingDesk) { delete(d.users[libraryReader], "identities") }, "without its identity"},
		"user of another provider": {func(d readingDesk) {
			d.users[libraryReader]["identities"] = `[{"userId":"reader-1","providerName":"Other"}]`
		}, "another user with the name"},
		"disabled user": {func(d readingDesk) { d.disabled[libraryReader] = true }, "is disabled"},
		"immutable attribute": {func(d readingDesk) {
			d.broken["AdminUpdateUserAttributes"] = OwnerFailure{"InvalidParameterException", ""}
		}, "did not accept a mapped attribute"},
	} {
		d := openReadingDesk(t)
		returned(t, d.answer(d.begin(libraryQuery()), nil))
		tc.change(d)
		d.passwords = map[string]string{}
		if w := d.answer(d.begin(libraryQuery()), nil, mailbox("two@example.invalid")); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.reason) || len(d.passwords) != 0 {
			t.Errorf("%s: status %d %s, passwords %d", name, w.Code, w.Body, len(d.passwords))
		}
	}
	// The mapped value takes the place of the mark of an import.
	d := openReadingDesk(t)
	d.broken["AdminDeleteUserAttributes"] = OwnerFailure{"InvalidParameterException", ""}
	if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "did not accept a mapped attribute") || len(d.users) != 0 {
		t.Errorf("a mark that stays: status %d %s, users %v", w.Code, w.Body, d.users)
	}
}

func TestFederatedSignInUpdatesOnlyWhatChanged(t *testing.T) {
	d := openReadingDesk(t)
	d.client.WriteAttributes = []string{"email"}
	returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")))
	// Another user of the provider finds the provider's group.
	login := d.begin(libraryQuery())
	returned(t, d.serve(hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-2"}, nil))))
	if len(d.users) != 2 || len(d.groups) != 1 || d.users["OperatorDirectory_reader-2"]["test:group"] != d.groups[0] {
		t.Fatalf("users %v, groups %v", d.users, d.groups)
	}
	// An unchanged attribute may be one that the pool never lets change.
	d.broken["AdminUpdateUserAttributes"] = OwnerFailure{"InvalidParameterException", ""}
	returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")))
	// The provider withdraws the value.
	d.events = nil
	returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("")))
	if _, kept := d.users[libraryReader]["email"]; kept {
		t.Error("the user kept a withdrawn attribute")
	}
	if _, seen := d.events[0]["request"].(map[string]any)["userAttributes"].(map[string]any)["email"]; seen {
		t.Error("the trigger saw a withdrawn attribute")
	}
}

// Others can change a user while a trigger decides about the sign-in. What the
// sign-in changes, and what the last trigger sees, comes from the user as they
// are after that.
func TestAChangeOfTheUserDuringATriggerCounts(t *testing.T) {
	set := func(name, value string) func(readingDesk) {
		return func(d readingDesk) { d.users[libraryReader][name] = value }
	}
	for name, tc := range map[string]struct {
		mail   string // that the pool has and the provider sends
		change func(readingDesk)
		want   map[string]string
	}{
		"a mapped value is replaced":              {"one@example.invalid", set("email", "theirs@example.invalid"), map[string]string{"email": "one@example.invalid"}},
		"a mapped value is removed":               {"one@example.invalid", func(d readingDesk) { delete(d.users[libraryReader], "email") }, map[string]string{"email": "one@example.invalid"}},
		"a value that the provider has withdrawn": {"", set("email", "theirs@example.invalid"), nil},
		"an attribute without a mapping":          {"one@example.invalid", set("nickname", "Reader"), map[string]string{"email": "one@example.invalid", "nickname": "Reader"}},
	} {
		d := openReadingDesk(t)
		returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(tc.mail)))
		d.triggered = func(source string) {
			if source == "PreAuthentication_Authentication" {
				tc.change(d)
			}
		}
		if returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(tc.mail))).Get("code") == "" {
			t.Errorf("%s: no code", name)
		}
		seen := d.events[len(d.events)-1]
		attributes := seen["request"].(map[string]any)["userAttributes"].(map[string]any)
		for _, attribute := range []string{"email", "nickname"} {
			value, _ := attributes[attribute].(string)
			if got := d.users[libraryReader][attribute]; got != tc.want[attribute] || value != got || seen["triggerSource"] != "PostAuthentication_Authentication" {
				t.Errorf("%s: the pool has the %s %q and %s saw %q", name, attribute, got, seen["triggerSource"], value)
			}
		}
	}
	for name, change := range map[string]func(readingDesk){
		"disabled":         func(d readingDesk) { d.disabled[libraryReader] = true },
		"without the link": func(d readingDesk) { delete(d.users[libraryReader], "identities") },
	} {
		d := openReadingDesk(t)
		returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")))
		clear(d.passwords)
		d.triggered = func(string) { change(d) }
		if w := d.answer(d.begin(libraryQuery()), nil, mailbox("two@example.invalid")); w.Code != http.StatusBadRequest || d.users[libraryReader]["email"] != "one@example.invalid" || len(d.passwords) != 0 {
			t.Errorf("%s: status %d %s, user %v", name, w.Code, w.Body, d.users[libraryReader])
		}
	}
}

func TestFederatedSignInEndsWhenTheBrowserLeaves(t *testing.T) {
	d := openReadingDesk(t)
	login := d.begin(libraryQuery())
	ctx, leave := context.WithCancel(t.Context())
	d.leaves = func() {
		if d.asksForCode() {
			leave()
		}
	}
	r := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
	// The page has given its code, but nobody is there to take it.
	if w := d.serve(r.WithContext(ctx)); w.Code == http.StatusOK || d.asked == nil || d.mfa != "ON" || len(d.tags) != 0 || len(d.passwords) != 1 {
		t.Fatalf("status %d, asked %v, mfa %s, tags %v", w.Code, d.asked, d.mfa, d.tags)
	}
}

// The writes to a user belong together. A browser that leaves during the first
// one does not cancel the rest.
func TestFederatedSignInLinksItsUserAlsoWhenTheBrowserLeaves(t *testing.T) {
	d := openReadingDesk(t)
	login := d.begin(libraryQuery())
	ctx, leave := context.WithCancel(t.Context())
	d.leaves = leave
	r := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
	if w := d.serve(r.WithContext(ctx)); w.Code == http.StatusOK || d.users[libraryReader]["identities"] != readerIdentity || d.reserved || len(d.passwords) != 0 {
		t.Fatalf("status %d, users %v", w.Code, d.users)
	}
}

func TestFederatedSignInLeavesNoUserWithoutItsIdentity(t *testing.T) {
	for _, operation := range []string{"AdminLinkProviderForUser", "CreateGroup", "AdminAddUserToGroup"} {
		d := openReadingDesk(t)
		d.broken[operation] = OwnerFailure{"InternalErrorException", "secret detail"}
		w := d.answer(d.begin(libraryQuery()), nil)
		if w.Code != http.StatusBadGateway || strings.Contains(w.Body.String(), "secret") || len(d.users) != 0 || len(d.passwords) != 0 {
			t.Errorf("%s: status %d, users %v", operation, w.Code, d.users)
		}
	}
	d := openReadingDesk(t)
	d.forgets = map[string]bool{"AdminLinkProviderForUser": true}
	if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.passwords) != 0 || len(d.users) != 0 {
		t.Errorf("an owner that did not record the identity: status %d, users %v", w.Code, d.users)
	}
	d.forgets = nil
	if returned(t, d.answer(d.begin(libraryQuery()), nil)).Get("code") == "" {
		t.Error("the next sign-in found an obstacle")
	}
	d = openReadingDesk(t)
	d.pool["LambdaConfig"] = map[string]any{}
	d.broken["AdminCreateUser"] = OwnerFailure{"InvalidParameterException", "email is required"}
	if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "required attributes") {
		t.Errorf("status %d %s", w.Code, w.Body)
	}
}

// A first sign-in is done once the pool shows the user with the link, which is
// recorded last. A failure after that keeps the user, and the retry is that of
// a known user.
func TestAFailureAfterTheLinkKeepsTheUser(t *testing.T) {
	for name, tc := range map[string]struct {
		fail, mend func(d readingDesk)
		status     int
	}{
		"the PostConfirmation trigger": {
			fail:   func(d readingDesk) { d.answers["PostConfirmation_ConfirmSignUp"] = `{"errorMessage":"not yet"}` },
			mend:   func(d readingDesk) { delete(d.answers, "PostConfirmation_ConfirmSignUp") },
			status: http.StatusOK, // the refusal goes to the application
		},
		"the code": {
			fail:   func(d readingDesk) { d.broken["AdminSetUserPassword"] = errors.New("down") },
			mend:   func(d readingDesk) { delete(d.broken, "AdminSetUserPassword") },
			status: http.StatusBadGateway,
		},
	} {
		d := openReadingDesk(t)
		tc.fail(d)
		w := d.answer(d.begin(libraryQuery()), nil)
		if w.Code != tc.status || d.users[libraryReader] == nil {
			t.Fatalf("%s: status %d, users %v", name, w.Code, d.users)
		}
		tc.mend(d)
		d.events = nil
		want := []string{"guard PreAuthentication_Authentication", "log PostAuthentication_Authentication"}
		if q := returned(t, d.answer(d.begin(libraryQuery()), nil)); q.Get("code") == "" || !slices.Equal(d.sources(), want) {
			t.Errorf("%s: the retry returned %v and ran %v", name, q, d.sources())
		}
	}
}

// Whatever call was the last one of a process that stopped, a linked user is
// complete, and an unlinked one gets no code.
func TestAStoppedSignUpLeavesNoIncompleteUserThatCanSignIn(t *testing.T) {
	for last, linked := range map[string]bool{"AdminCreateUser": false, "CreateGroup": false, "AdminAddUserToGroup": false, "AdminLinkProviderForUser": true, "AdminSetUserPassword": true} {
		d := openReadingDesk(t)
		delete(d.pool["LambdaConfig"].(map[string]any), "PreSignUp")
		stopped := false
		d.during = func(operation string) error {
			if stopped {
				return errors.New("the simulator has stopped")
			}
			stopped = operation == last
			return nil
		}
		d.answer(d.begin(libraryQuery()), nil)
		d.signIn.Close()
		if user := d.users[libraryReader]; !stopped || user == nil || (user["identities"] != "") != linked || linked && user["test:group"] == "" {
			t.Fatalf("after %s: user %v", last, user)
		}
		d.during, d.events = nil, nil
		d = d.reopen(d.signIn.roots)
		w := d.answer(d.begin(libraryQuery()), nil)
		if !linked {
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Delete that user if an interrupted first sign-in has left it") {
				t.Errorf("after %s: status %d %s", last, w.Code, w.Body)
			}
			continue
		}
		if want := []string{"guard PreAuthentication_Authentication", "log PostAuthentication_Authentication"}; returned(t, w).Get("code") == "" || !slices.Equal(d.sources(), want) {
			t.Errorf("after %s: ran %v", last, d.sources())
		}
	}
}

// Somebody can replace the user whenever an attempt does not hold the pools:
// during its triggers and its import, and before each of its reservations. The
// other user has the same name and keeps everything.
func TestAUserWhoReplacesTheOneOfASignInKeepsEverything(t *testing.T) {
	simple := func(d readingDesk) { delete(d.pool["LambdaConfig"].(map[string]any), "PreSignUp") }
	known := func(d readingDesk) {
		returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")))
		clear(d.passwords)
	}
	unlinked := func(d readingDesk) { d.broken["AdminLinkProviderForUser"] = errors.New("down") }
	claims := func(d readingDesk) { d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"north"}}`) }
	for name, tc := range map[string]struct {
		prepare func(d readingDesk)
		mail    string
		moments int // at which others can act once the user exists
	}{
		"created":                    {simple, "two@example.invalid", 3},
		"imported":                   {func(readingDesk) {}, "two@example.invalid", 4},
		"returning":                  {known, "two@example.invalid", 4},
		"returning without a change": {known, "one@example.invalid", 4},
		"losing an attribute":        {known, "", 4},
		"created with a claim":       {func(d readingDesk) { simple(d); claims(d) }, "two@example.invalid", 5},
		"returning with a claim":     {func(d readingDesk) { known(d); claims(d) }, "two@example.invalid", 6},
		"losing a claim": {func(d readingDesk) {
			claims(d)
			known(d)
			d.pool["LambdaConfig"].(map[string]any)["PreTokenGeneration"] = ""
		}, "two@example.invalid", 5},
		"created, but not linked":  {func(d readingDesk) { simple(d); unlinked(d) }, "two@example.invalid", 2},
		"imported, but not linked": {unlinked, "two@example.invalid", 3},
	} {
		for moment := range tc.moments + 1 { // At 0, nobody replaces the user.
			d := openReadingDesk(t)
			tc.prepare(d)
			d.events = nil
			other := map[string]string{"sub": "other", "email": "other@example.invalid", "identities": readerIdentity}
			seen := 0
			act := func() { // The caller holds the lock.
				if d.users[libraryReader] == nil {
					return
				}
				if seen++; seen == moment {
					d.users[libraryReader] = maps.Clone(other)
				}
			}
			d.triggered = func(string) { act() }
			d.imported = func(string) (bool, error) {
				act()
				return true, nil
			}
			d.asks = func() {
				d.mu.Lock()
				defer d.mu.Unlock()
				act()
			}
			w := d.answer(d.begin(libraryQuery()), nil, mailbox(tc.mail))
			if moment == 0 {
				if w.Code == http.StatusOK {
					seen-- // The last one is after the code, before the last look at the client.
				}
				if seen != tc.moments {
					t.Errorf("%s: %d moments, want %d", name, seen, tc.moments)
				}
				continue
			}
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "replaced or removed this user") || !maps.Equal(d.users[libraryReader], other) || len(d.passwords) != 0 || seen < moment {
				t.Errorf("%s, replaced at moment %d of %d: status %d %s, user %v, %d passwords", name, moment, seen, w.Code, w.Body, d.users[libraryReader], len(d.passwords))
			}
		}
	}
}

// Another program can use the owner directly while a sign-in runs. The name of
// a user never proves who made it.
func TestAFailedSignUpRemovesOnlyItsOwnUser(t *testing.T) {
	failed := errors.New("no answer")
	on := func(operation string, change func(l *library) error) func(l *library, now string) error {
		return func(l *library, now string) error {
			if now != operation {
				return nil
			}
			return change(l)
		}
	}
	appears := func(user map[string]string, answer error) func(l *library) error {
		return func(l *library) error {
			l.users[libraryReader] = user
			return answer
		}
	}
	const unlinked, foreign = "Delete that user if an interrupted first sign-in has left it", "another user with the name of this federated user"
	for name, tc := range map[string]struct {
		during func(l *library, operation string) error
		status int
		kept   string // the sub of the user who stays, if any
		next   string // what the next sign-in says; empty for a code
	}{
		"replaced before the link": {on("AdminLinkProviderForUser", appears(map[string]string{"sub": "other"}, failed)), http.StatusConflict, "other", unlinked},
		"removed before the link": {on("AdminLinkProviderForUser", func(l *library) error {
			delete(l.users, libraryReader)
			return failed
		}), http.StatusConflict, "", ""},
		"no answer to the link": {on("AdminLinkProviderForUser", func(l *library) error {
			l.users[libraryReader]["identities"] = readerIdentity
			return failed
		}), http.StatusBadGateway, "", ""},
		"no answer to the look at the user": {func(l *library, operation string) error {
			if user := l.users[libraryReader]; operation == "AdminGetUser" && user["identities"] != "" {
				delete(user, "identities")
				return failed
			}
			return nil
		}, http.StatusBadGateway, "", ""},
		"replaced after the link": {func(l *library, operation string) error {
			if user := l.users[libraryReader]; operation == "AdminGetUser" && user["identities"] != "" {
				user["sub"] = "other"
			}
			return nil
		}, http.StatusConflict, "other", ""},
		// Somebody else can have made each of these users.
		"no answer to the creation":         {on("AdminCreateUser", appears(map[string]string{"sub": "other"}, failed)), http.StatusBadGateway, "other", unlinked},
		"an internal error of the creation": {on("AdminCreateUser", appears(map[string]string{"sub": "other"}, OwnerFailure{"InternalErrorException", ""})), http.StatusBadGateway, "other", unlinked},
		"a linked user after no answer":     {on("AdminCreateUser", appears(map[string]string{"sub": "other", "identities": readerIdentity}, failed)), http.StatusBadGateway, "other", ""},
		"an empty list after no answer":     {on("AdminCreateUser", appears(map[string]string{"sub": "other", "identities": "[]"}, failed)), http.StatusBadGateway, "other", foreign},
		"a user that exists":                {on("AdminCreateUser", appears(map[string]string{"sub": "other"}, OwnerFailure{"UsernameExistsException", ""})), http.StatusBadGateway, "other", unlinked},
	} {
		d := openReadingDesk(t)
		d.pool["LambdaConfig"] = map[string]any{}
		d.during = func(operation string) error { return tc.during(d.library, operation) }
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != tc.status || d.users[libraryReader]["sub"] != tc.kept || (d.users[libraryReader] != nil) != (tc.kept != "") || len(d.passwords) != 0 {
			t.Errorf("%s: status %d %s, users %v", name, w.Code, w.Body, d.users)
		}
		// The next sign-in works, or says what to do about the user.
		d.during = nil
		w := d.answer(d.begin(libraryQuery()), nil)
		if sub := d.users[libraryReader]["sub"]; sub != cmp.Or(tc.kept, "sub-2") {
			t.Errorf("%s: the next sign-in left the user %q", name, sub)
		}
		if tc.next == "" {
			if returned(t, w).Get("code") == "" {
				t.Errorf("%s: the next sign-in got no code", name)
			}
		} else if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.next) || len(d.passwords) != 0 {
			t.Errorf("%s: the next sign-in got %d %s", name, w.Code, w.Body)
		}
	}
	// An answer without the sub does not say which user it means.
	d := openReadingDesk(t)
	d.pool["LambdaConfig"] = map[string]any{}
	d.forgets = map[string]bool{"AdminCreateUser": true}
	if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.groups) != 0 {
		t.Errorf("a user without a sub: status %d, groups %v", w.Code, d.groups)
	}
}

// A removal that fails goes on in the background, and only then the next
// sign-in of the user begins.
func TestAnUnfinishedUserIsRemovedBeforeTheNextSignIn(t *testing.T) {
	for name, trigger := range map[string]bool{"created": false, "imported": true} {
		d := openReadingDesk(t)
		if !trigger {
			d.pool["LambdaConfig"] = map[string]any{}
		}
		d.broken["AdminLinkProviderForUser"], d.broken["AdminDeleteUser"] = errors.New("down"), errors.New("down")
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.users) != 1 {
			t.Fatalf("%s: status %d, users %v", name, w.Code, d.users)
		}
		login := d.begin(libraryQuery())
		request := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- d.serve(request) }()
		select {
		case w := <-done:
			t.Fatalf("%s: the next sign-in did not wait: %d %s", name, w.Code, w.Body)
		case <-time.After(50 * time.Millisecond):
		}
		d.mu.Lock()
		clear(d.broken)
		d.mu.Unlock()
		if returned(t, soon(t, "the next sign-in", done)).Get("code") == "" || d.users[libraryReader]["sub"] != "sub-2" {
			t.Errorf("%s: users %v", name, d.users)
		}
	}
	// A pool that is gone has no user to remove.
	d := openReadingDesk(t)
	gone := false
	d.during = func(operation string) error {
		if gone = gone || operation == "AdminLinkProviderForUser"; gone {
			return OwnerFailure{"ResourceNotFoundException", "no pool"}
		}
		return nil
	}
	if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.signIn.busy) != 0 {
		t.Errorf("without its pool: status %d, busy %v", w.Code, d.signIn.busy)
	}
	// The end of the simulator ends the attempts, and nobody waits longer than
	// the browser.
	d = openReadingDesk(t)
	d.broken["AdminLinkProviderForUser"], d.broken["AdminDeleteUser"] = errors.New("down"), errors.New("down")
	d.answer(d.begin(libraryQuery()), nil)
	login := d.begin(libraryQuery())
	brief, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	r := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
	if w := d.serve(r.WithContext(brief)); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "earlier sign-in of this user") {
		t.Errorf("status %d %s", w.Code, w.Body)
	}
	if d.signIn.Close(); len(d.signIn.busy) != 0 || len(d.users) != 1 {
		t.Errorf("after the end: busy %v, users %v", d.signIn.busy, d.users)
	}
}

// An answer that does not describe the user says neither that they are gone
// nor who they are.
func TestOnlyACompleteDescriptionOfTheUserCounts(t *testing.T) {
	for name, edit := range map[string]func(answer map[string]any){
		"nothing": func(answer map[string]any) { clear(answer) },
		"no sub": func(answer map[string]any) {
			answer["UserAttributes"] = []poolAttribute{{"identities", readerIdentity}}
		},
		"another user": func(answer map[string]any) {
			answer["Username"], answer["UserAttributes"] = "OperatorDirectory_reader-2", []poolAttribute{{"sub", "sub-2"}}
		},
		"no state": func(answer map[string]any) { delete(answer, "Enabled") },
	} {
		d := openReadingDesk(t)
		d.pool["LambdaConfig"] = map[string]any{}
		incomplete := func(operation string, answer map[string]any) {
			if operation == "AdminGetUser" {
				edit(answer)
			}
		}
		// It does not end the removal of a user who could not be linked.
		d.broken["AdminLinkProviderForUser"], d.edits = errors.New("down"), incomplete
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.users) != 1 || len(d.signIn.busy) != 1 {
			t.Fatalf("%s: status %d, users %v, busy %v", name, w.Code, d.users, d.signIn.busy)
		}
		d.mu.Lock()
		clear(d.broken)
		d.edits = nil
		d.mu.Unlock()
		if returned(t, d.answer(d.begin(libraryQuery()), nil)).Get("code") == "" || d.users[libraryReader]["sub"] != "sub-2" {
			t.Errorf("%s: users %v", name, d.users)
		}
		// It decides nothing about a returning user either.
		d.edits, d.passwords = incomplete, map[string]string{}
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.users) != 1 || len(d.passwords) != 0 {
			t.Errorf("%s: a returning user got %d %s", name, w.Code, w.Body)
		}
	}
}

// The second sign-in of a user must not change the user, or run a trigger,
// before the first one has its code.
func TestASignInHoldsItsUserUntilItHasTheCode(t *testing.T) {
	t.Run("one identity", func(t *testing.T) { testHeldUser(t, libraryReader, "reader-1") })
	t.Run("two identities of a linked user", func(t *testing.T) { testHeldUser(t, "curator", "reader-2") })
}

func testHeldUser(t *testing.T, name, subject string) {
	d := openReadingDesk(t)
	d.client.WriteAttributes = []string{"email"}
	want := []string{"guard PreSignUp_ExternalProvider", "welcome PostConfirmation_ConfirmSignUp"}
	if name != libraryReader {
		want = []string{"guard PreAuthentication_Authentication", "log PostAuthentication_Authentication"}
		d.invite(name, "zero@example.invalid", "identities", `[{"providerName":"OperatorDirectory","userId":"reader-1"},{"providerName":"OperatorDirectory","userId":"`+subject+`"}]`)
	}
	// Each sign-in reserves the pools twice after its triggers.
	reached, held := make(chan struct{}, 4), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	d.asks = func() {
		if d.asksForCode() {
			reached <- struct{}{}
			<-held
		}
	}
	begin := func(subject, address string) chan *httptest.ResponseRecorder {
		login := d.begin(libraryQuery())
		request := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: subject}, nil, mailbox(address)))
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- d.serve(request) }()
		return done
	}
	first := begin("reader-1", "one@example.invalid")
	soon(t, "the first sign-in", reached)
	second := begin(subject, "two@example.invalid")
	select {
	case <-reached:
		t.Error("the second sign-in asked for its code")
	case <-time.After(100 * time.Millisecond):
	}
	d.mu.Lock()
	if !slices.Equal(d.sources(), want) || d.users[name]["email"] != "one@example.invalid" {
		t.Errorf("during the first sign-in: ran %v, user %v", d.sources(), d.users[name])
	}
	d.mu.Unlock()
	release()
	if returned(t, soon(t, "the first code", first)).Get("code") == "" || returned(t, soon(t, "the second code", second)).Get("code") == "" || d.users[name]["email"] != "two@example.invalid" || len(d.signIn.busy) != 0 {
		t.Errorf("users %v, busy %v", d.users, d.signIn.busy)
	}
}

// Without this order, the sign-in that fails would remove the user of the one
// that succeeded.
func TestSignInsOfOneUserRunAfterEachOther(t *testing.T) {
	d := openReadingDesk(t)
	user := libraryPool + " " + libraryReader
	release, err := d.signIn.hold(briefly(t), user)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(release)
	defer release()
	login := d.begin(libraryQuery())
	request := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- d.serve(request) }()
	select {
	case w := <-done:
		t.Fatalf("the second sign-in did not wait: %d", w.Code)
	case <-time.After(50 * time.Millisecond):
	}
	other, err := d.signIn.hold(briefly(t), user+"2")
	if err != nil {
		t.Fatal(err)
	}
	other()
	d.mu.Lock()
	d.users[libraryReader] = map[string]string{"sub": "first", "identities": `[{"userId":"reader-1","providerName":"OperatorDirectory"}]`}
	d.mu.Unlock()
	release()
	if returned(t, soon(t, "the second sign-in", done)).Get("code") == "" || d.imports != 0 || d.sources()[0] != "guard PreAuthentication_Authentication" || len(d.signIn.busy) != 0 {
		t.Fatalf("%d imports, ran %v", d.imports, d.sources())
	}
	again, err := d.signIn.hold(briefly(t), user)
	if err != nil {
		t.Fatal(err)
	}
	defer again()
	gone, leave := context.WithCancel(t.Context())
	leave()
	if _, err := d.signIn.hold(gone, user); !errors.Is(err, context.Canceled) {
		t.Fatalf("a wait outlived its browser: %v", err)
	}
}

func TestFederatedSignInAlwaysRestoresMFA(t *testing.T) {
	for name, change := range map[string]func(readingDesk){
		"page fails":            func(d readingDesk) { d.page = func(*url.URL) *url.URL { return nil } },
		"page goes astray":      func(d readingDesk) { d.page = func(u *url.URL) *url.URL { u.Host = "127.0.0.1:1"; return u } },
		"page changes the path": func(d readingDesk) { d.page = func(u *url.URL) *url.URL { u.Path += "/x"; return u } },
		"page adds a field":     func(d readingDesk) { d.page = func(u *url.URL) *url.URL { u.RawQuery += "&next=x"; return u } },
		"page drops state": func(d readingDesk) {
			d.page = func(u *url.URL) *url.URL { u.RawQuery = "code=c"; return u }
		},
		"page gives no code": func(d readingDesk) {
			d.page = func(u *url.URL) *url.URL { u.RawQuery = "state=" + fixtureHostedState; return u }
		},
		"mark fails":     func(d readingDesk) { d.broken["TagResource"] = errors.New("down") },
		"password fails": func(d readingDesk) { d.broken["AdminSetUserPassword"] = errors.New("down") },
	} {
		d := openReadingDesk(t)
		change(d)
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || d.mfa != "ON" || len(d.tags) != 0 || d.reserved {
			t.Errorf("%s: status %d, mfa %s, tags %v", name, w.Code, d.mfa, d.tags)
		}
	}
	// Nobody reaches a pool whose requirement is still lifted.
	for name, change := range map[string]func(*library){
		"the owner refuses":            func(l *library) { l.broken["SetUserPoolMfaConfig"] = errors.New("down") },
		"the owner forgets the change": func(l *library) { l.forgets = map[string]bool{"SetUserPoolMfaConfig": true} },
	} {
		d := openReadingDesk(t)
		d.page = func(u *url.URL) *url.URL { change(d.library); return u }
		state := func() (string, string, bool) {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.mfa, d.tags[PoolMFATag], d.reserved
		}
		w := d.answer(d.begin(libraryQuery()), nil)
		if mode, mark, reserved := state(); w.Code != http.StatusBadGateway || mode != "OPTIONAL" || mark == "" || !reserved {
			t.Fatalf("%s: status %d, mfa %s, mark %q, reserved %v", name, w.Code, mode, mark, reserved)
		}
		d.mu.Lock()
		d.broken, d.forgets = map[string]error{}, nil
		d.mu.Unlock()
		d.repaired()
		if mode, mark, reserved := state(); mode != "ON" || mark != "" || reserved {
			t.Fatalf("%s: not repaired: mfa %s, mark %q, reserved %v", name, mode, mark, reserved)
		}
	}
	d := openReadingDesk(t)
	d.page = func(u *url.URL) *url.URL { d.broken["SetUserPoolMfaConfig"] = errors.New("down"); return u }
	d.answer(d.begin(libraryQuery()), nil)
	if d.signIn.Close(); d.tags[PoolMFATag] == "" || d.reserved {
		t.Fatalf("after the end: tags %v, reserved %v", d.tags, d.reserved)
	}
	// The next process finds the mark.
	d.broken = map[string]error{}
	for _, mode := range []string{"OPTIONAL", "OFF"} {
		d.mfa, d.tags = mode, map[string]string{PoolMFATag: "true"}
		if err := RestoreMFA(t.Context(), reservedLibrary{d.library}, libraryPool); err != nil || len(d.tags) != 0 {
			t.Fatal(err, d.tags)
		}
		if want := map[string]string{"OPTIONAL": "ON", "OFF": "OFF"}[mode]; d.mfa != want {
			t.Errorf("%s became %s", mode, d.mfa)
		}
	}
}

// Somebody else can change the pool directly at its owner. The mark decides, at
// every attempt, whether the requirement is still the sign-in's to restore.
func TestOnlyAMarkedPoolGetsItsRequirementBack(t *testing.T) {
	take := func(l *library, value string) {
		if delete(l.tags, PoolMFATag); value != "" {
			l.tags[PoolMFATag] = value
		}
	}
	for name, tc := range map[string]struct {
		value string // of the mark, after somebody else has changed it
		retry bool   // whether that is after a failed restoration
	}{
		"removed during the page":       {},
		"replaced during the page":      {value: "theirs"},
		"removed between two attempts":  {retry: true},
		"replaced between two attempts": {value: "theirs", retry: true},
	} {
		d := openReadingDesk(t)
		d.page = func(u *url.URL) *url.URL {
			if tc.retry {
				d.broken["SetUserPoolMfaConfig"] = errors.New("down")
			} else {
				take(d.library, tc.value)
			}
			return u
		}
		w := d.answer(d.begin(libraryQuery()), nil)
		if want := map[bool]int{true: http.StatusBadGateway, false: http.StatusOK}[tc.retry]; w.Code != want {
			t.Fatalf("%s: status %d", name, w.Code)
		}
		d.mu.Lock()
		if tc.retry {
			take(d.library, tc.value)
			clear(d.broken)
		}
		d.mu.Unlock()
		d.repaired()
		if d.mfa != "OPTIONAL" || d.tags[PoolMFATag] != tc.value || d.reserved {
			t.Errorf("%s: mfa %s, tags %v, reserved %v", name, d.mfa, d.tags, d.reserved)
		}
	}
	// The requirement is not lifted without a mark that another process finds.
	for name, tc := range map[string]struct {
		change func(d readingDesk)
		status int
		value  string
	}{
		"the tag has another meaning": {func(d readingDesk) { d.tags[PoolMFATag] = "theirs" }, http.StatusConflict, "theirs"},
		"the tag is empty":            {func(d readingDesk) { d.tags[PoolMFATag] = "" }, http.StatusConflict, ""},
		"the owner forgets the mark":  {func(d readingDesk) { d.forgets = map[string]bool{"TagResource": true} }, http.StatusBadGateway, ""},
		"no answer, but a mark": {func(d readingDesk) {
			d.during = func(operation string) error {
				if operation == "TagResource" {
					d.tags[PoolMFATag] = PoolMFAMark
					return errors.New("no answer")
				}
				return nil
			}
		}, http.StatusBadGateway, ""},
	} {
		d := openReadingDesk(t)
		tc.change(d)
		before := len(d.tags)
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != tc.status || d.mfa != "ON" || len(d.modes) != 0 || d.tags[PoolMFATag] != tc.value || len(d.tags) != before || d.reserved {
			t.Errorf("%s: status %d %s, changes %v, tags %v", name, w.Code, w.Body, d.modes, d.tags)
		}
	}
	// An uncertain mark that cannot be read again keeps the pool closed.
	d := openReadingDesk(t)
	d.during = func(operation string) error {
		if operation == "TagResource" {
			d.tags[PoolMFATag] = PoolMFAMark
			d.broken["DescribeUserPool"] = errors.New("down")
			return errors.New("no answer")
		}
		return nil
	}
	d.answer(d.begin(libraryQuery()), nil)
	d.mu.Lock()
	if !d.reserved || d.tags[PoolMFATag] == "" {
		t.Errorf("tags %v, reserved %v", d.tags, d.reserved)
	}
	d.during = nil
	clear(d.broken)
	d.mu.Unlock()
	if d.repaired(); d.reserved || len(d.tags) != 0 || d.mfa != "ON" {
		t.Errorf("after the repair: mfa %s, tags %v, reserved %v", d.mfa, d.tags, d.reserved)
	}
}

// A writer can act between two calls of the sign-in. The description that
// precedes each change shows the mark and the mode of the same moment.
func TestAChangeDuringAConfigurationReadIsKept(t *testing.T) {
	replace := func(l *library) { l.tags[PoolMFATag] = "theirs" }
	turn := func(mode string) func(*library) { return func(l *library) { l.mfa = mode } }
	const lift, restoration = 1, 2
	for name, tc := range map[string]struct {
		read          int // the configuration read that the changes surround
		before, after func(*library)
		status        int
		mode, mark    string
		changes       []string // of the sign-in
	}{
		"a tag before the lift":            {lift, nil, replace, http.StatusBadGateway, "ON", "theirs", nil},
		"a tag before the restoration":     {restoration, nil, replace, http.StatusOK, "OPTIONAL", "theirs", []string{"OPTIONAL"}},
		"off before the lift":              {lift, nil, turn("OFF"), http.StatusOK, "OFF", "", nil},
		"off before the restoration":       {restoration, nil, turn("OFF"), http.StatusOK, "OFF", "", []string{"OPTIONAL"}},
		"required before the restoration":  {restoration, nil, turn("ON"), http.StatusOK, "ON", "", []string{"OPTIONAL"}},
		"other settings before the lift":   {lift, turn("OFF"), turn("ON"), http.StatusBadGateway, "ON", "", nil},
		"other settings before the return": {restoration, turn("OFF"), turn("OPTIONAL"), http.StatusBadGateway, "ON", "", []string{"OPTIONAL", "ON"}},
	} {
		d := openReadingDesk(t)
		reads := 0
		d.during = func(operation string) error {
			if operation == "GetUserPoolMfaConfig" {
				if reads++; reads == tc.read && tc.before != nil {
					tc.before(d.library)
				}
			} else if reads == tc.read && tc.after != nil {
				tc.after(d.library)
				tc.after = nil
			}
			return nil
		}
		w := d.answer(d.begin(libraryQuery()), nil)
		d.repaired()
		if w.Code != tc.status || d.mfa != tc.mode || d.tags[PoolMFATag] != tc.mark || !slices.Equal(d.modes, tc.changes) || d.reserved {
			t.Errorf("%s: status %d, mfa %s, tags %v, changes %v, reserved %v", name, w.Code, d.mfa, d.tags, d.modes, d.reserved)
		}
	}
}

// A call that fails between a description and the change that follows ends the
// attempt with its own error.
func TestAFailedLookAtAPoolChangesNothing(t *testing.T) {
	down := errors.New("down")
	lift := func(ctx context.Context, pools ReservedPools, pool string) error {
		_, err := liftMFA(ctx, pools, pool)
		return err
	}
	for name, tc := range map[string]struct {
		mode      string
		run       func(context.Context, ReservedPools, string) error
		operation string
		call      int // the one that fails
	}{
		"the description before the mark":   {"ON", lift, "DescribeUserPool", 1},
		"the settings before the lift":      {"ON", lift, "GetUserPoolMfaConfig", 1},
		"the description before the lift":   {"ON", lift, "DescribeUserPool", 2},
		"the description of a marked pool":  {"OPTIONAL", RestoreMFA, "DescribeUserPool", 1},
		"the settings before the return":    {"OPTIONAL", RestoreMFA, "GetUserPoolMfaConfig", 1},
		"the description before the return": {"OPTIONAL", RestoreMFA, "DescribeUserPool", 2},
	} {
		d := openReadingDesk(t)
		d.mfa, d.tags = tc.mode, map[string]string{PoolMFATag: PoolMFAMark}
		calls := 0
		d.during = func(operation string) error {
			if operation == tc.operation {
				if calls++; calls == tc.call {
					return down
				}
			}
			return nil
		}
		if err := tc.run(t.Context(), reservedLibrary{d.library}, libraryPool); !errors.Is(err, down) || calls != tc.call || len(d.modes) != 0 || d.tags[PoolMFATag] == "" {
			t.Errorf("%s: %v after %d calls, changes %v, tags %v", name, err, calls, d.modes, d.tags)
		}
	}
}

// A mode that somebody sets while the sign-in marks the pool stays.
func TestAModeSetDuringTheMarkingIsKept(t *testing.T) {
	for name, tc := range map[string]struct {
		mode string
		fail string // an operation that fails once after the marking
	}{
		"optional":                           {mode: "OPTIONAL"},
		"off":                                {mode: "OFF"},
		"optional, and a read that fails":    {mode: "OPTIONAL", fail: "GetUserPoolMfaConfig"},
		"optional, and a removal that fails": {mode: "OPTIONAL", fail: "UntagResource"},
	} {
		d := openReadingDesk(t)
		marked, failed := false, false
		d.during = func(operation string) error {
			switch {
			case operation == "TagResource":
				d.mfa, marked = tc.mode, true
			case marked && !failed && operation == tc.fail:
				failed = true
				return errors.New("down")
			}
			return nil
		}
		d.answer(d.begin(libraryQuery()), nil)
		d.repaired()
		if d.mfa != tc.mode || len(d.tags) != 0 || len(d.modes) != 0 || d.reserved || failed != (tc.fail != "") {
			t.Errorf("%s: mfa %s, tags %v, changes %v, reserved %v", name, d.mfa, d.tags, d.modes, d.reserved)
		}
	}
}

// blockedBrowser takes no answer until it is released.
type blockedBrowser struct {
	*httptest.ResponseRecorder
	writing, release chan struct{}
}

func (b blockedBrowser) WriteHeader(status int) {
	close(b.writing)
	<-b.release
	b.ResponseRecorder.WriteHeader(status)
}

func (b blockedBrowser) Write(page []byte) (int, error) {
	select {
	case <-b.writing:
	default:
		b.WriteHeader(http.StatusOK)
	}
	return b.ResponseRecorder.Write(page)
}

// A browser that does not read its answer holds up no other sign-in and no
// other caller of the pools.
func TestABlockedAnswerHoldsNoLock(t *testing.T) {
	signOut := func(session ...*http.Cookie) *http.Request {
		r := visit(signOutPath)
		for _, c := range session {
			r.AddCookie(c)
		}
		return r
	}
	provider := func(d readingDesk) *http.Request {
		login := d.begin(libraryQuery())
		return hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
	}
	for name, request := range map[string]func(d readingDesk) *http.Request{
		"sign-in": func(readingDesk) *http.Request { return visit("/library/oauth2/authorize?" + libraryQuery().Encode()) },
		"code":    provider,
		"refusal of a trigger": func(d readingDesk) *http.Request {
			d.answers["PreSignUp_ExternalProvider"] = `{"errorMessage":"not on the list"}`
			return provider(d)
		},
		"sign-out without one":     func(readingDesk) *http.Request { return signOut() },
		"sign-out at the provider": func(d readingDesk) *http.Request { return signOut(d.session()) },
		"end of a sign-out": func(d readingDesk) *http.Request {
			out := d.signOutAtProvider(d.session())
			return d.confirmation(out, out.request.ID, saml.StatusSuccess, out.browser)
		},
		"sign-out of a second tab": func(d readingDesk) *http.Request {
			r := signOut(d.session())
			d.during = func(operation string) error {
				if operation == "DescribeIdentityProvider" {
					d.signIn.mu.Lock()
					defer d.signIn.mu.Unlock()
					clear(d.signIn.sessions)
				}
				return nil
			}
			return r
		},
	} {
		d := openReadingDesk(t)
		r := request(d)
		browser := blockedBrowser{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
		release := sync.OnceFunc(func() { close(browser.release) })
		t.Cleanup(release)
		served := make(chan struct{})
		go func() {
			defer close(served)
			d.signIn.ServeHTTP(browser, r)
		}()
		soon(t, name, browser.writing)
		waited := make(chan struct{})
		go func() {
			defer close(waited)
			gone, leave := context.WithCancel(context.Background())
			leave()
			if release, err := d.signIn.hold(gone, "another user"); err == nil {
				release()
			}
		}()
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: another user waits for this browser", name)
		}
		d.mu.Lock()
		if d.reserved {
			t.Errorf("%s: the pools wait for this browser", name)
		}
		d.mu.Unlock()
		release()
		soon(t, "the end of the answer", served)
		soon(t, "the other user", waited)
		if want := map[string]int{http.MethodGet: http.StatusFound, http.MethodPost: http.StatusOK}[r.Method]; browser.Code != want {
			t.Errorf("%s: status %d %s", name, browser.Code, browser.Body)
		}
	}
}

// Without a known mode the mark is the only record of the requirement.
func TestAnIncompleteAnswerKeepsTheMark(t *testing.T) {
	for name, change := range map[string]func(readingDesk){
		"no mode":              func(d readingDesk) { d.forgets = map[string]bool{"GetUserPoolMfaConfig": true} },
		"an unknown mode":      func(d readingDesk) { d.mfa = "SOMETIMES" },
		"no description":       func(d readingDesk) { d.forgets = map[string]bool{"DescribeUserPool": true} },
		"another pool":         func(d readingDesk) { d.pool["Id"] = "us-east-1_Archive" },
		"no name of the pool":  func(d readingDesk) { delete(d.pool, "Arn") },
		"the mark stays there": func(d readingDesk) { d.mfa, d.forgets = "ON", map[string]bool{"UntagResource": true} },
	} {
		d := openReadingDesk(t)
		d.mfa, d.tags = "OPTIONAL", map[string]string{PoolMFATag: PoolMFAMark}
		change(d)
		if err := RestoreMFA(t.Context(), reservedLibrary{d.library}, libraryPool); err == nil || d.tags[PoolMFATag] == "" || len(d.modes) != 0 {
			t.Errorf("%s: %v, tags %v, changes %v", name, err, d.tags, d.modes)
		}
	}
}

func TestADeletedPoolNeedsNoRepair(t *testing.T) {
	d := openReadingDesk(t)
	d.broken["DescribeUserPool"] = OwnerFailure{"ResourceNotFoundException", "no pool"}
	if err := RestoreMFA(t.Context(), reservedLibrary{d.library}, libraryPool); err != nil {
		t.Fatal(err)
	}
}

func TestPoolAttributesFollowsTheMapping(t *testing.T) {
	values := func(name string, list ...string) saml.Attribute {
		a := saml.Attribute{Name: name}
		for _, v := range list {
			a.Values = append(a.Values, saml.AttributeValue{Value: v})
		}
		return a
	}
	a := &saml.Assertion{AttributeStatements: []saml.AttributeStatement{{Attributes: []saml.Attribute{
		{Name: "person", Values: []saml.AttributeValue{{NameID: &saml.NameID{Value: "reader-1"}}}},
		values("mail", "a@example.invalid"), values("groups", "R&D ~", "b.c-d*e_f"), values("blank", ""), values("long", strings.Repeat("x", 2049)), values("long text", strings.Repeat("あ", 2049)), values("text", strings.Repeat("あ", 2048)), values("nested", "x"), values("ok", "true"),
	}}}}
	for name, tc := range map[string]struct {
		mapping, want map[string]string
		writable      []string
		refused       bool
	}{
		"one value":             {mapping: map[string]string{"email": "mail"}, want: map[string]string{"email": "a@example.invalid"}},
		"several values":        {mapping: map[string]string{"profile": "groups"}, want: map[string]string{"profile": "[R%26D+%7E,b.c-d*e_f]"}},
		"blank value":           {mapping: map[string]string{"name": "blank"}, want: map[string]string{"name": ""}},
		"value not sent":        {mapping: map[string]string{"name": "other"}, want: map[string]string{}},
		"custom not writable":   {mapping: map[string]string{"custom:team": "mail"}, want: map[string]string{}},
		"custom writable":       {mapping: map[string]string{"custom:team": "mail"}, writable: []string{"custom:team"}, want: map[string]string{"custom:team": "a@example.invalid"}},
		"standard not listed":   {mapping: map[string]string{"email": "mail"}, writable: []string{"name"}, want: map[string]string{}},
		"verified with email":   {mapping: map[string]string{"email_verified": "ok"}, writable: []string{"email"}, want: map[string]string{"email_verified": "true"}},
		"verified with phone":   {mapping: map[string]string{"phone_number_verified": "ok"}, writable: []string{"phone_number"}, want: map[string]string{"phone_number_verified": "true"}},
		"custom verified":       {mapping: map[string]string{"custom:status_verified": "ok"}, writable: []string{"custom:status_verified"}, want: map[string]string{"custom:status_verified": "true"}},
		"custom not verified":   {mapping: map[string]string{"custom:status_verified": "ok"}, writable: []string{"custom:status"}, want: map[string]string{}},
		"longest text":          {mapping: map[string]string{"name": "text"}, want: map[string]string{"name": strings.Repeat("あ", 2048)}},
		"too long a text":       {mapping: map[string]string{"name": "long text"}, refused: true},
		"too long":              {mapping: map[string]string{"name": "long"}, refused: true},
		"value with elements":   {mapping: map[string]string{"name": "nested"}, refused: true},
		"value naming a person": {mapping: map[string]string{"name": "person"}, refused: true},
		"name of the user":      {mapping: map[string]string{"username": "mail"}, refused: true},
		"subject of the user":   {mapping: map[string]string{"sub": "mail"}, writable: []string{"sub"}, refused: true},
		"identity of the user":  {mapping: map[string]string{"identities": "mail"}, refused: true},
	} {
		got, err := poolAttributes(a, tc.mapping, tc.writable, map[string]bool{"nested": true})
		if (err != nil) != tc.refused || !tc.refused && !maps.Equal(got, tc.want) {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
}

func withSession(a *saml.Assertion) { a.AuthnStatements[0].SessionIndex = "session-1" }

var signOutPath = "/library/logout?" + url.Values{"client_id": {libraryClient}, "logout_uri": {libraryHome}}.Encode()

// session signs the reader in and returns the browser's session.
func (d readingDesk) session() *http.Cookie {
	d.t.Helper()
	w := d.answer(d.begin(libraryQuery()), withSession)
	returned(d.t, w)
	for _, c := range w.Result().Cookies() {
		if c.Name == federatedSessionCookie("library") {
			return c
		}
	}
	d.t.Fatal("the sign-in started no session")
	return nil
}

func (d readingDesk) signOut(session *http.Cookie) *httptest.ResponseRecorder {
	r := visit(signOutPath)
	r.AddCookie(session)
	return d.serve(r)
}

// signedOut is a sign-out that waits for the answer of the provider.
type signedOut struct {
	request saml.LogoutRequest
	page    string // of the provider
	relay   string
	browser *http.Cookie
}

func (d readingDesk) signOutAtProvider(session *http.Cookie) (out signedOut) {
	d.t.Helper()
	w := d.signOut(session)
	u := decodeRedirect(d.t, w.Header().Get("Location"), "SAMLRequest", &out.request)
	out.page, out.relay = hostedOrigin(u)+u.Path, u.Query().Get("RelayState")
	for _, c := range w.Result().Cookies() {
		if strings.HasPrefix(c.Name, "tcs_saml_") {
			out.browser = c
		}
	}
	return out
}

// confirmation is the provider's answer to the sign-out with this id.
func (d readingDesk) confirmation(out signedOut, id, status string, cookie *http.Cookie) *http.Request {
	d.t.Helper()
	response := &saml.LogoutResponse{ID: "logout-1", Version: "2.0", InResponseTo: id, IssueInstant: time.Now().UTC(), Destination: hostedFixtureOrigin + "/library/saml2/logout",
		Issuer: &saml.Issuer{Value: fixtureEntity}, Status: saml.Status{StatusCode: saml.StatusCode{Value: status}}}
	signed, err := d.idp.sign.SignEnveloped(response.Element())
	if err != nil {
		d.t.Fatal(err)
	}
	doc := etree.NewDocument()
	doc.SetRoot(signed)
	raw, _ := doc.WriteToBytes()
	r := hostedFixtureRequest(http.MethodPost, hostedFixtureOrigin+"/library/saml2/logout", url.Values{"SAMLResponse": {base64.StdEncoding.EncodeToString(raw)}, "RelayState": {out.relay}})
	r.URL.Scheme, r.URL.Host = "", ""
	if cookie != nil {
		r.AddCookie(cookie)
	}
	return r
}

func TestFederatedLogoutEndsTheProvidersSession(t *testing.T) {
	path := signOutPath
	d := openReadingDesk(t)
	session := d.session()
	for _, other := range []string{"/library/logout?client_id=" + libraryClient, path + "&client_id=" + libraryClient, strings.Replace(path, "signed-out", "elsewhere", 1), strings.Replace(path, libraryClient, "abcdefghijklmnop0123456789", 1)} {
		r := visit(other)
		r.AddCookie(session)
		if w := d.serve(r); w.Code != http.StatusBadRequest || len(d.signIn.sessions) != 1 {
			t.Fatalf("%s: status %d", other, w.Code)
		}
	}
	// The completion page cannot link to an address of an application.
	d.client.LogoutURLs = append(d.client.LogoutURLs, "bookapp://out")
	r := visit(strings.Replace(path, url.QueryEscape(libraryHome), url.QueryEscape("bookapp://out"), 1))
	r.AddCookie(session)
	if w := d.serve(r); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not an HTTP or HTTPS address") || len(d.signIn.sessions) != 1 {
		t.Fatalf("another scheme: status %d %s", w.Code, w.Body)
	}
	// A browser without a session only leaves the application.
	if w := d.serve(visit(path)); w.Code != http.StatusFound || w.Header().Get("Location") != libraryHome || len(d.signIn.sessions) != 1 {
		t.Fatalf("status %d to %s", w.Code, w.Header().Get("Location"))
	}
	out := d.signOutAtProvider(session)
	request, pending := out.request, out.browser
	if out.page != fixtureSignedSLO || request.NameID.Value != "reader-1" || request.SessionIndex.Value != "session-1" || len(d.signIn.sessions) != 0 {
		t.Fatalf("the provider was asked to end %+v", request)
	}
	answer := func(id, status string, cookie *http.Cookie) *httptest.ResponseRecorder {
		return d.serve(d.confirmation(out, id, status, cookie))
	}
	if w := answer(request.ID, saml.StatusSuccess, nil); w.Code != http.StatusBadRequest || len(d.signIn.logouts) != 1 {
		t.Fatalf("another browser ended the sign-out: %d", w.Code)
	}
	held := maps.Clone(d.signIn.logouts)
	for name, refused := range map[string][2]string{"another request": {"id-other", saml.StatusSuccess}, "partial": {request.ID, "urn:oasis:names:tc:SAML:2.0:status:Responder"}} {
		d.signIn.logouts = maps.Clone(held)
		if w := answer(refused[0], refused[1], pending); w.Code != http.StatusBadRequest || len(d.signIn.logouts) != 0 {
			t.Errorf("%s: status %d", name, w.Code)
		}
	}
	for key, l := range held {
		l.until = time.Now()
		d.signIn.logouts = map[string]federatedLogout{key: l}
	}
	if w := answer(request.ID, saml.StatusSuccess, pending); w.Code != http.StatusBadRequest {
		t.Errorf("a late answer got %d", w.Code)
	}
	// The browser was away at the provider. It returns only to an address that
	// the client still has.
	for name, change := range map[string]func(){
		"address withdrawn": func() { d.client.LogoutURLs = []string{libraryHome + "/other"} },
		"domain moved":      func() { d.home, d.pool["Id"] = "us-east-1_archive", "us-east-1_archive" },
	} {
		client, home := d.client, d.home
		change()
		d.signIn.logouts = maps.Clone(held)
		if w := answer(request.ID, saml.StatusSuccess, pending); w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), libraryHome) || len(d.signIn.logouts) != 0 {
			t.Errorf("%s: status %d %s", name, w.Code, w.Body)
		}
		d.client, d.home, d.pool["Id"] = client, home, home
	}
	d.signIn.logouts = maps.Clone(held)
	if w := answer(request.ID, saml.StatusSuccess, pending); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="`+libraryHome+`"`) || !strings.Contains(w.Body.String(), "Sign-out complete") {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
	if w := answer(request.ID, saml.StatusSuccess, pending); w.Code != http.StatusBadRequest {
		t.Fatalf("a repeated answer got %d", w.Code)
	}
	other := openReadingDesk(t)
	other.provider.ProviderDetails["IDPSignout"] = "false"
	returned(t, other.answer(other.begin(libraryQuery()), withSession))
	if len(other.signIn.sessions) != 0 {
		t.Fatal("kept a session that no sign-out can use")
	}
	// Only a current session of this pool reaches the provider.
	for name, change := range map[string]func(readingDesk){
		"session over": func(d readingDesk) {
			for key, s := range d.signIn.sessions {
				s.until = time.Now()
				d.signIn.sessions[key] = s
			}
		},
		"domain moved to another pool": func(d readingDesk) { d.home, d.pool["Id"] = "us-east-1_archive", "us-east-1_archive" },
	} {
		d := openReadingDesk(t)
		session := d.session()
		change(d)
		if w := d.signOut(session); w.Header().Get("Location") != libraryHome || len(d.signIn.sessions) != 0 {
			t.Errorf("%s: went to %s", name, w.Header().Get("Location"))
		}
	}
	// A provider that left the pool or the profile is not asked. Neither is
	// another one that has its name now.
	for name, change := range map[string]func(*poolProvider){
		"no sign-out":         func(p *poolProvider) { p.ProviderDetails["IDPSignout"] = "false" },
		"removed":             func(p *poolProvider) { p.ProviderName = "Other" },
		"another address":     func(p *poolProvider) { p.ProviderDetails["MetadataURL"] = "https://127.0.0.1:9/metadata.xml" },
		"a document":          func(p *poolProvider) { p.ProviderDetails["MetadataFile"] = "<EntityDescriptor/>" },
		"of another protocol": func(p *poolProvider) { p.ProviderType = "OIDC" },
	} {
		d := openReadingDesk(t)
		session := d.session()
		change(&d.provider)
		if w := d.signOut(session); w.Header().Get("Location") != libraryHome || len(d.signIn.sessions) != 0 || len(d.signIn.logouts) != 0 {
			t.Errorf("%s: went to %s", name, w.Header().Get("Location"))
		}
	}
}

func TestFederatedLogoutLimitsWhatItKeeps(t *testing.T) {
	d := openReadingDesk(t)
	soon := time.Now().UTC().Add(time.Minute)
	w := d.answer(d.begin(libraryQuery()), func(a *saml.Assertion) {
		withSession(a)
		a.AuthnStatements[0].SessionNotOnOrAfter = &soon
	})
	returned(t, w)
	for _, s := range d.signIn.sessions {
		if s.until.After(soon) {
			t.Errorf("a session lasts until %s, past the provider's %s", s.until, soon)
		}
	}
	session := w.Result().Cookies()[slices.IndexFunc(w.Result().Cookies(), func(c *http.Cookie) bool { return c.Name == federatedSessionCookie("library") })]
	later := time.Now().Add(time.Hour)
	for i := range federatedLimit {
		d.signIn.sessions[fmt.Sprint(i)] = federatedSession{until: later}
	}
	count := len(d.signIn.sessions)
	if returned(t, d.answer(d.begin(libraryQuery()), withSession)).Get("code") == "" || len(d.signIn.sessions) != count {
		t.Errorf("%d sessions, limit %d", len(d.signIn.sessions), federatedLimit)
	}
	path := "/library/logout?" + url.Values{"client_id": {libraryClient}, "logout_uri": {libraryHome}}.Encode()
	for i := range federatedLimit {
		d.signIn.logouts[fmt.Sprint(i)] = federatedLogout{until: later}
	}
	leave := func() *httptest.ResponseRecorder {
		r := visit(path)
		r.AddCookie(session)
		return d.serve(r)
	}
	if w := leave(); w.Code != http.StatusServiceUnavailable || len(d.signIn.logouts) != federatedLimit || len(w.Result().Cookies()) != 0 {
		t.Errorf("status %d, %d sign-outs wait", w.Code, len(d.signIn.logouts))
	}
	// The browser can try again when the owner answers and a place is free.
	d.broken["DescribeIdentityProvider"] = errors.New("down")
	if w := leave(); w.Code != http.StatusBadGateway || len(w.Result().Cookies()) != 0 {
		t.Errorf("status %d", w.Code)
	}
	delete(d.broken, "DescribeIdentityProvider")
	clear(d.signIn.logouts)
	if w := leave(); w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), fixtureSignedSLO) {
		t.Errorf("status %d to %s", w.Code, w.Header().Get("Location"))
	}
	if w := leave(); w.Header().Get("Location") != libraryHome || len(d.signIn.logouts) != 1 {
		t.Errorf("the provider was asked twice: %s", w.Header().Get("Location"))
	}
}

func TestASignInReplacesTheBrowsersSession(t *testing.T) {
	later := time.Now().Add(time.Hour)
	for name, tc := range map[string]struct {
		prepare func(readingDesk)
		session func(*saml.Assertion)
		renewed bool
	}{
		"another session": {func(readingDesk) {}, withSession, true},
		"no session":      {func(readingDesk) {}, nil, false},
		"no sign-out":     {func(d readingDesk) { d.provider.ProviderDetails["IDPSignout"] = "false" }, withSession, false},
		"no sign-out since a trigger": {func(d readingDesk) {
			d.triggered = func(string) { d.provider.ProviderDetails["IDPSignout"] = "false" }
		}, withSession, false},
		"no place for others": {func(d readingDesk) { d.fill(federatedLimit, later) }, withSession, false},
		"the last place":      {func(d readingDesk) { d.fill(federatedLimit-1, later) }, withSession, true},
	} {
		d := openReadingDesk(t)
		w := d.answer(d.begin(libraryQuery()), withSession)
		returned(t, w)
		cookie := func(w *httptest.ResponseRecorder) (last *http.Cookie) {
			for _, c := range w.Result().Cookies() {
				if c.Name == federatedSessionCookie("library") {
					last = c
				}
			}
			return last
		}
		first := cookie(w)
		tc.prepare(d)
		login := d.begin(libraryQuery())
		r := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, tc.session))
		if !strings.HasPrefix(r.URL.Path, first.Path) {
			t.Fatalf("the browser does not send a cookie for %s to %s", first.Path, r.URL.Path)
		}
		r.AddCookie(first)
		w = d.serve(r)
		returned(t, w)
		second := cookie(w)
		if _, kept := d.signIn.sessions[hostedDigest(first.Value)]; kept || second == nil || (second.MaxAge >= 0) != tc.renewed {
			t.Errorf("%s: kept %v, cookie %v", name, kept, second)
		}
	}
}

// fill leaves no place for more than the given number of other sessions.
func (d readingDesk) fill(count int, until time.Time) {
	for i := range count {
		d.signIn.sessions[fmt.Sprint(i)] = federatedSession{until: until}
	}
}
