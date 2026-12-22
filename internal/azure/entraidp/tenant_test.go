package entraidp

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewjam/saml"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entrasigning"
)

const (
	tenantTestID     = "11111111-2222-4333-8444-555555555555"
	tenantTestUser   = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	tenantTestOrigin = "https://127.0.0.1:9000"
	tenantTestACS    = "https://127.0.0.1:9443/bakery/saml2/acs"
)

// tenantTestApp is one application of a directory that a test controls.
type tenantTestApp struct {
	id, name, entity string
	replies          []string
	assigned         bool
	mapping          entraclaims.Mapping
	key              crypto.Signer
	der              []byte
}

func (a *tenantTestApp) Subject() (string, string) { return tenantTestID, tenantTestUser }
func (a *tenantTestApp) AssertionMapping(tenant, user string) (entraclaims.Mapping, bool) {
	return a.mapping, a.assigned && tenant == tenantTestID && user == tenantTestUser
}
func (a *tenantTestApp) SigningCertificate() (crypto.Signer, []byte, error) {
	if a.key == nil {
		return nil, nil, errors.New("no certificate")
	}
	return a.key, a.der, nil
}

// RSA keys are slow to make. The tests take turns with three.
var tenantTestKeys = sync.OnceValue(func() (keys []tenantTestApp) {
	for range 3 {
		key, der, err := entrasigning.New("test", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
		if err != nil {
			panic(err)
		}
		keys = append(keys, tenantTestApp{key: key, der: der})
	}
	return keys
})
var tenantTestTurn int

func (a *tenantTestApp) rekey() {
	keys := tenantTestKeys()
	next := keys[tenantTestTurn%len(keys)]
	tenantTestTurn++
	a.key, a.der = next.key, next.der
}

type tenantTestDirectory []*tenantTestApp

func (d tenantTestDirectory) Subject() (string, string) { return tenantTestID, tenantTestUser }
func (d tenantTestDirectory) find(match func(*tenantTestApp) bool) (Application, bool) {
	for _, a := range d {
		if match(a) {
			return Application{a.id, a.name, a.replies, a}, true
		}
	}
	return Application{}, false
}
func (d tenantTestDirectory) ByClient(id string) (Application, bool) {
	return d.find(func(a *tenantTestApp) bool { return a.id == id })
}
func (d tenantTestDirectory) ByIdentifier(entity string) (Application, bool) {
	return d.find(func(a *tenantTestApp) bool { return a.entity == entity })
}

type tenantTest struct {
	*testing.T
	tenant *Tenant
	code   string // the content of the private file
	broken bool   // the private file cannot be written
	bakery *tenantTestApp
	dairy  *tenantTestApp
}

func newTenantTest(t *testing.T, local ...string) *tenantTest {
	t.Helper()
	x := &tenantTest{T: t,
		bakery: &tenantTestApp{id: "app-bakery", name: "Bakery", entity: "urn:bakery", replies: []string{tenantTestACS}, assigned: true},
		dairy:  &tenantTestApp{id: "app-dairy", name: "Dairy", entity: "urn:dairy", replies: []string{"https://127.0.0.1:9444/dairy/acs"}, assigned: true}}
	x.bakery.rekey()
	x.dairy.rekey()
	var replies []LocalReply
	for _, text := range local {
		reply, err := ParseLocalReply(text)
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, reply)
	}
	var err error
	x.tenant, err = NewTenant(TenantConfig{Applications: tenantTestDirectory{x.bakery, x.dairy}, Origin: tenantTestOrigin,
		LocalReplies: replies, Until: time.Now().Add(time.Hour), Publish: func(code string) error {
			if x.broken {
				return errors.New("disk full")
			}
			x.code = code
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *tenantTest) send(method, target, form string, cookies []*http.Cookie, edit ...func(*http.Request)) *http.Response {
	r := httptest.NewRequest(method, target, strings.NewReader(form))
	r.TLS, r.Host, r.RemoteAddr = &tls.ConnectionState{}, strings.TrimPrefix(tenantTestOrigin, "https://"), "127.0.0.1:50000"
	r.URL.Scheme, r.URL.Host = "", ""
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", tenantTestOrigin)
	} else {
		r.Body, r.ContentLength = http.NoBody, 0
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	for _, f := range edit {
		f(r)
	}
	w := httptest.NewRecorder()
	x.tenant.ServeHTTP(w, r)
	return w.Result()
}

func body(t *testing.T, r *http.Response, status int) string {
	t.Helper()
	var b bytes.Buffer
	_, _ = b.ReadFrom(r.Body)
	if r.StatusCode != status {
		t.Fatalf("got %d, want %d: %s", r.StatusCode, status, b.String())
	}
	if status != http.StatusOK && strings.Contains(b.String(), "SAMLResponse") {
		t.Fatal("a refusal carries a response")
	}
	return b.String()
}

func hiddenField(page, name string) (string, bool) {
	m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(page)
	if m == nil {
		return "", false
	}
	return html.UnescapeString(m[1]), true
}

const plainRequest = `<samlp:AuthnRequest xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns="urn:oasis:names:tc:SAML:2.0:assertion" ID="_one" Version="2.0" IssueInstant="2001-02-03T04:05:06Z" AssertionConsumerServiceURL="` + tenantTestACS + `"><Issuer>urn:bakery</Issuer></samlp:AuthnRequest>`

func redirectTo(document, extra string) string {
	var packed bytes.Buffer
	w, _ := flate.NewWriter(&packed, 9)
	_, _ = w.Write([]byte(document))
	_ = w.Close()
	return tenantTestOrigin + "/" + tenantTestID + "/saml2?" + url.Values{"SAMLRequest": {base64.StdEncoding.EncodeToString(packed.Bytes())}}.Encode() + extra
}

type openForm struct {
	flow    string
	cookies []*http.Cookie
}

func (x *tenantTest) open(document, extra string) openForm {
	x.Helper()
	r := x.send("GET", redirectTo(document, extra), "", nil)
	flow, ok := hiddenField(body(x.T, r, 200), "flow")
	if !ok || len(r.Cookies()) != 1 {
		x.Fatal("no sign-in form")
	}
	return openForm{flow, r.Cookies()}
}

func (x *tenantTest) submit(f openForm, code string) *http.Response {
	return x.send("POST", x.tenant.Public().SignInURL, url.Values{"flow": {f.flow}, "code": {code}}.Encode(), f.cookies)
}

func (x *tenantTest) assertion(page string) *saml.Assertion {
	x.Helper()
	encoded, _ := hiddenField(page, "SAMLResponse")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	var response saml.Response
	if err != nil || xml.Unmarshal(raw, &response) != nil || response.Assertion == nil {
		x.Fatal("no assertion")
	}
	return response.Assertion
}

func TestTenantRequestRules(t *testing.T) {
	x := newTenantTest(t)
	replace := func(old, new string) string {
		if !strings.Contains(plainRequest, old) {
			t.Fatal("bad test input", old)
		}
		return strings.Replace(plainRequest, old, new, 1)
	}
	attribute := func(text string) string { return replace(` Version="2.0"`, ` Version="2.0" `+text) }
	child := func(text string) string { return replace(`</Issuer>`, `</Issuer>`+text) }
	policy := func(format string) string { return child(`<samlp:NameIDPolicy Format="` + format + `"/>`) }
	for name, tc := range map[string]struct {
		document, extra string
		status          int
	}{
		"plain":                    {plainRequest, "", 200},
		"no ACS":                   {replace(`AssertionConsumerServiceURL="`+tenantTestACS+`"`, ""), "", 200},
		"ignored attributes":       {attribute(`Consent="x" Destination="https://elsewhere.example/" ProviderName="p" ProtocolBinding="urn:x" ForceAuthn="true" IsPassive="false"`), "", 200},
		"ignored conditions":       {child(`<Conditions NotOnOrAfter="2001-02-03T04:05:06Z"/>`), "", 200},
		"other query members":      {plainRequest, "&login_hint=someone", 200},
		"wrong signature":          {plainRequest, "&SigAlg=http%3A%2F%2Fwww.w3.org%2F2001%2F04%2Fxmldsig-more%23rsa-sha256&Signature=AAAA", 200},
		"persistent":               {policy(string(saml.PersistentNameIDFormat)), "", 200},
		"email":                    {policy(string(saml.EmailAddressNameIDFormat)), "", 200},
		"unspecified":              {policy(string(saml.UnspecifiedNameIDFormat)), "", 200},
		"transient":                {policy(string(saml.TransientNameIDFormat)), "", 200},
		"other name format":        {policy("urn:oasis:names:tc:SAML:2.0:nameid-format:kerberos"), "", 400},
		"unknown issuer":           {replace("urn:bakery", "urn:bakery2"), "", 400},
		"issuer case":              {replace("urn:bakery", "urn:Bakery"), "", 400},
		"client ID as issuer":      {replace("urn:bakery", "app-bakery"), "", 400},
		"no issuer":                {replace("<Issuer>urn:bakery</Issuer>", ""), "", 400},
		"unregistered ACS":         {replace(tenantTestACS, tenantTestACS+"2"), "", 400},
		"ACS of another app":       {replace(tenantTestACS, "https://127.0.0.1:9444/dairy/acs"), "", 400},
		"version":                  {replace(`Version="2.0"`, `Version="1.1"`), "", 400},
		"ID with a number":         {replace(`ID="_one"`, `ID="1one"`), "", 400},
		"no ID":                    {replace(`ID="_one"`, ``), "", 400},
		"no time":                  {replace(`IssueInstant="2001-02-03T04:05:06Z"`, ``), "", 400},
		"passive":                  {attribute(`IsPassive="true"`), "", 400},
		"subject":                  {child(`<Subject><NameID>someone</NameID></Subject>`), "", 400},
		"authentication context":   {child(`<samlp:RequestedAuthnContext Comparison="exact"><AuthnContextClassRef>urn:x</AuthnContextClassRef></samlp:RequestedAuthnContext>`), "", 400},
		"scoping":                  {child(`<samlp:Scoping ProxyCount="1"/>`), "", 400},
		"response":                 {strings.ReplaceAll(plainRequest, "AuthnRequest", "Response"), "", 400},
		"not XML":                  {"hello", "", 400},
		"too large":                {child("<!--" + strings.Repeat("x", maxTenantMessage) + "-->"), "", 400},
		"too large, padding":       {plainRequest + strings.Repeat("\n", maxTenantMessage), "", 400},
		"two relay states":         {plainRequest, "&RelayState=a&RelayState=b", 400},
		"relay state line break":   {plainRequest, "&RelayState=a%0Ab", 400},
		"relay state not UTF-8":    {plainRequest, "&RelayState=%ff", 400},
		"two requests":             {plainRequest, "&SAMLRequest=AAAA", 400},
		"logout":                   {strings.ReplaceAll(plainRequest, "AuthnRequest", "LogoutRequest"), "&RelayState=a", 200},
		"logout, unknown issuer":   {strings.ReplaceAll(replace("urn:bakery", "urn:other"), "AuthnRequest", "LogoutRequest"), "", 400},
		"logout, version":          {strings.ReplaceAll(replace(`Version="2.0"`, `Version="1.1"`), "AuthnRequest", "LogoutRequest"), "", 400},
		"logout, no ID":            {strings.ReplaceAll(replace(`ID="_one"`, ``), "AuthnRequest", "LogoutRequest"), "", 400},
		"logout, no issuer":        {strings.ReplaceAll(replace("<Issuer>urn:bakery</Issuer>", ""), "AuthnRequest", "LogoutRequest"), "", 400},
		"logout of another schema": {strings.ReplaceAll(strings.ReplaceAll(plainRequest, "AuthnRequest", "LogoutRequest"), "SAML:2.0:protocol", "SAML:1.0:protocol"), "", 400},
	} {
		t.Run(name, func(t *testing.T) {
			r := x.send("GET", redirectTo(tc.document, tc.extra), "", nil)
			page := body(t, r, tc.status)
			_, form := hiddenField(page, "flow")
			if want := tc.status == 200 && !strings.HasPrefix(name, "logout"); form != want || len(r.Cookies()) != 0 != want {
				t.Fatal("sign-in form", form)
			}
			if strings.HasPrefix(name, "logout") && tc.status == 200 && !strings.Contains(page, "サインアウトしました") {
				t.Fatal("no sign-out page")
			}
			if strings.Contains(page, x.code) {
				t.Fatal("the page shows the login code")
			}
		})
	}
	x.bakery.key = nil
	body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil), 400)
}

func TestTenantAssertion(t *testing.T) {
	x := newTenantTest(t)
	email := x.tenant.Public().Email()
	for name, tc := range map[string]struct {
		format        string
		mapping       entraclaims.Mapping
		wantFormat    string
		wantName      string
		relay, expect string
		hasRelay      bool
	}{
		"default":         {wantFormat: string(saml.PersistentNameIDFormat), wantName: tenantTestUser},
		"email":           {format: string(saml.EmailAddressNameIDFormat), wantFormat: string(saml.EmailAddressNameIDFormat), wantName: email, relay: "&RelayState=", hasRelay: true},
		"email, objectid": {format: string(saml.EmailAddressNameIDFormat), mapping: entraclaims.Mapping{ObjectIDAsSubject: true}, wantFormat: string(saml.EmailAddressNameIDFormat), wantName: tenantTestUser, relay: "&RelayState=%22%3C%26+%2B%e3%81%82%20", expect: "\"<& +あ ", hasRelay: true},
		"unspecified":     {format: string(saml.UnspecifiedNameIDFormat), mapping: entraclaims.Mapping{ObjectIDAsSubject: true}, wantFormat: string(saml.PersistentNameIDFormat), wantName: tenantTestUser, relay: "&RelayState=" + strings.Repeat("r", 3000), expect: strings.Repeat("r", 3000), hasRelay: true},
		"transient":       {format: string(saml.TransientNameIDFormat), wantFormat: string(saml.TransientNameIDFormat)},
	} {
		t.Run(name, func(t *testing.T) {
			x.bakery.mapping = tc.mapping
			document := plainRequest
			if tc.format != "" {
				document = strings.Replace(document, "</Issuer>", `</Issuer><samlp:NameIDPolicy Format="`+tc.format+`"/>`, 1)
			}
			r := x.submit(x.open(document, tc.relay), x.code)
			page := body(t, r, 200)
			a := x.assertion(page)
			if a.Subject.NameID.Format != tc.wantFormat || tc.wantName != "" && a.Subject.NameID.Value != tc.wantName || a.Subject.NameID.Value == "" {
				t.Fatal("NameID", a.Subject.NameID)
			}
			if tc.wantName == "" && (a.Subject.NameID.Value == tenantTestUser || a.Subject.NameID.Value == email) {
				t.Fatal("a transient name identifies the user")
			}
			relay, has := hiddenField(page, "RelayState")
			if has != tc.hasRelay || relay != tc.expect {
				t.Fatalf("relay state %q %v", relay, has)
			}
			if a.Issuer.Value != tenantTestOrigin+"/"+tenantTestID+"/" || a.Conditions.AudienceRestrictions[0].Audience.Value != "urn:bakery" ||
				a.Subject.SubjectConfirmations[0].SubjectConfirmationData.InResponseTo != "_one" ||
				a.Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient != tenantTestACS || a.AuthnStatements[0].SessionNotOnOrAfter != nil {
				t.Fatal("assertion", a)
			}
			got := map[string]string{}
			for _, attribute := range a.AttributeStatements[0].Attributes {
				got[attribute.Name] = attribute.Values[0].Value
			}
			if len(got) != 4 || got[oidClaim] != tenantTestUser || got[tenantClaim] != tenantTestID || got[EmailClaimURI] != email || got[NameClaimURI] != email {
				t.Fatal("claims", got)
			}
			if csp := r.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action https://127.0.0.1:9443;") {
				t.Fatal(csp)
			}
		})
	}
}

func TestTenantCodes(t *testing.T) {
	x := newTenantTest(t)
	early, late := x.open(plainRequest, "&RelayState=early"), x.open(plainRequest, "&RelayState=late")
	first := x.code
	if early.cookies[0].Name == late.cookies[0].Name || !strings.HasPrefix(early.cookies[0].Name, "__Host-") || !early.cookies[0].HttpOnly || !early.cookies[0].Secure || early.cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatal("cookies", early.cookies, late.cookies)
	}
	body(t, x.submit(openForm{early.flow, late.cookies}, first), 400)
	body(t, x.submit(openForm{early.flow, []*http.Cookie{{Name: early.cookies[0].Name, Value: late.cookies[0].Value}}}, first), 400)
	page := body(t, x.submit(early, first), 200)
	if relay, _ := hiddenField(page, "RelayState"); relay != "early" {
		t.Fatal("relay state of another form")
	}
	second := x.code
	if second == first {
		t.Fatal("the code was not replaced")
	}
	body(t, x.submit(early, second), 400) // A form is used once.
	// The code that a form was opened with stays usable for that form only.
	body(t, x.submit(late, first), 200)
	fresh := x.open(plainRequest, "")
	page = body(t, x.submit(fresh, first), 400)
	if flow, _ := hiddenField(page, "flow"); flow != fresh.flow || !strings.Contains(page, "コードが違います") {
		t.Fatal("no second try")
	}
	body(t, x.submit(fresh, x.code), 200)

	// A form also takes the codes that replaced its first one.
	waiting := x.open(plainRequest, "")
	body(t, x.submit(x.open(plainRequest, ""), x.code), 200)
	body(t, x.submit(waiting, x.code), 200)

	guess := x.open(plainRequest, "")
	for range maxCodeAttempts {
		body(t, x.submit(guess, "wrong"), 400)
	}
	body(t, x.submit(guess, x.code), 400)

	broken := x.open(plainRequest, "")
	x.broken = true
	body(t, x.submit(broken, x.code), 500)
	x.broken = false
	body(t, x.submit(broken, x.code), 400)
}

func TestTenantDecidesWithCurrentSettings(t *testing.T) {
	for name, change := range map[string]func(*tenantTest){
		"unassigned":    func(x *tenantTest) { x.bakery.assigned = false },
		"reply removed": func(x *tenantTest) { x.bakery.replies = []string{tenantTestACS + "2"} },
		"identifier moved": func(x *tenantTest) {
			x.bakery.entity, x.dairy.entity = "urn:old", "urn:bakery"
			x.dairy.replies = x.bakery.replies
		},
		"no certificate": func(x *tenantTest) { x.bakery.key = nil },
		"removed":        func(x *tenantTest) { x.bakery.entity = "" },
	} {
		t.Run(name, func(t *testing.T) {
			x := newTenantTest(t)
			f, code := x.open(plainRequest, ""), x.code
			change(x)
			if page := body(t, x.submit(f, code), 403); !strings.Contains(page, "Bakery") {
				t.Fatal("the page does not name the application")
			}
			if x.code == code {
				t.Fatal("a refused sign-in left its code usable")
			}
		})
	}
}

// A request without an address gets the first registered one. The answer does
// not go to that address after it changed, and not to its replacement either.
func TestTenantRefusesAChangedDefaultReply(t *testing.T) {
	x := newTenantTest(t)
	f := x.open(strings.Replace(plainRequest, `AssertionConsumerServiceURL="`+tenantTestACS+`"`, "", 1), "")
	x.bakery.replies = []string{tenantTestACS + "2"}
	body(t, x.submit(f, x.code), 403)
}

func TestTenantFlowLimits(t *testing.T) {
	x := newTenantTest(t)
	first := x.open(plainRequest, "")
	x.tenant.flows[first.flow].expires = time.Now().Add(time.Minute)
	last := first
	for range maxTenantFlows {
		last = x.open(plainRequest, "")
	}
	if len(x.tenant.flows) != maxTenantFlows || x.tenant.flows[first.flow] != nil {
		t.Fatal("open forms", len(x.tenant.flows))
	}
	x.tenant.flows[last.flow].expires = time.Now().Add(-time.Second)
	body(t, x.submit(last, x.code), 400)

	x.tenant.until = time.Now().Add(-time.Second)
	body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil), 410)
	x.tenant.until = time.Now().Add(time.Hour)
	x.tenant.Close()
	body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil), 410)
}

func TestTenantMetadata(t *testing.T) {
	x := newTenantTest(t)
	base := x.tenant.Public().MetadataURL
	read := func(target string) saml.EntityDescriptor {
		t.Helper()
		var d saml.EntityDescriptor
		if err := xml.Unmarshal([]byte(body(t, x.send("GET", target, "", nil), 200)), &d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	certificate := func(d saml.EntityDescriptor) string {
		t.Helper()
		if len(d.IDPSSODescriptors[0].KeyDescriptors) != 1 {
			t.Fatal("one signing key expected")
		}
		return d.IDPSSODescriptors[0].KeyDescriptors[0].KeyInfo.X509Data.X509Certificates[0].Data
	}
	d := read(base + "?appid=app-bakery")
	role := d.IDPSSODescriptors[0]
	if d.EntityID != x.tenant.Public().Issuer || certificate(d) != base64.StdEncoding.EncodeToString(x.bakery.der) || role.WantAuthnRequestsSigned != nil {
		t.Fatal("metadata", d)
	}
	for _, endpoints := range [][]saml.Endpoint{role.SingleSignOnServices, role.SingleLogoutServices} {
		if len(endpoints) != 1 || endpoints[0].Binding != saml.HTTPRedirectBinding || endpoints[0].Location != x.tenant.Public().SignInURL {
			t.Fatal("endpoints", endpoints)
		}
	}
	// The metadata expires with the certificate or with the run.
	x.tenant.until = time.Now().Add(8 * time.Hour)
	if c, err := x509.ParseCertificate(x.bakery.der); err != nil || read(base+"?appid=app-bakery").ValidUntil.After(c.NotAfter) {
		t.Fatal("the metadata outlives the certificate", err)
	}
	official := strings.Replace(base, "/federationmetadata/2007-06/federationmetadata.xml", "/FederationMetadata/2007-06/FederationMetadata.xml", 1)
	if certificate(read(official+"?appid=app-dairy")) != base64.StdEncoding.EncodeToString(x.dairy.der) {
		t.Fatal("metadata of another application")
	}
	x.bakery.rekey()
	if certificate(read(base+"?appid=app-bakery")) != base64.StdEncoding.EncodeToString(x.bakery.der) {
		t.Fatal("metadata kept the previous certificate")
	}
	x.bakery.key = nil
	for query, status := range map[string]int{"?appid=app-bakery": 404, "?appid=other": 404, "": 400, "?appid=app-dairy&appid=app-dairy": 400, "?appid=app-dairy&x=1": 400} {
		body(t, x.send("GET", base+query, "", nil), status)
	}
	body(t, x.send("POST", base+"?appid=app-dairy", "", nil), 404)
	body(t, x.send("GET", x.tenant.Public().SignInURL+"/logout", "", nil), 404)
	body(t, x.send("PUT", x.tenant.Public().SignInURL, "", nil), 400)
	for path, want := range map[string]bool{"/" + tenantTestID + "/saml2": true, "/" + tenantTestID + "/oauth2/v2.0/token": false, "/v1.0/users": false, "/common/saml2": false,
		"/" + tenantTestID + "/FederationMetadata/2007-06/FederationMetadata.xml": true} {
		if x.tenant.Handles(path) != want {
			t.Fatal(path)
		}
	}
}

func TestTenantAdmission(t *testing.T) {
	x := newTenantTest(t)
	for name, edit := range map[string]func(*http.Request){
		"plain HTTP":   func(r *http.Request) { r.TLS = nil },
		"other host":   func(r *http.Request) { r.Host = "login.example" },
		"other peer":   func(r *http.Request) { r.RemoteAddr = "192.0.2.1:9" },
		"other origin": func(r *http.Request) { r.Header.Set("Origin", "https://127.0.0.1:9443") },
		"forwarded":    func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "login.example") },
		"bearer":       func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") },
	} {
		t.Run(name, func(t *testing.T) { body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil, edit), 403) })
	}
	f := x.open(plainRequest, "")
	form := url.Values{"flow": {f.flow}, "code": {x.code}}.Encode()
	target := x.tenant.Public().SignInURL
	body(t, x.send("POST", target, form, f.cookies, func(r *http.Request) { r.Header.Del("Origin") }), 400)
	body(t, x.send("POST", target+"?code="+x.code, form, f.cookies), 400)
	body(t, x.send("POST", target, form, append(f.cookies, f.cookies...)), 400)
	body(t, x.send("POST", target, form, f.cookies), 200)
}

func TestNewTenantRefuses(t *testing.T) {
	good := func() TenantConfig {
		return TenantConfig{Applications: tenantTestDirectory{}, Origin: tenantTestOrigin, Until: time.Now().Add(time.Hour), Publish: func(string) error { return nil }}
	}
	if _, err := NewTenant(good()); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*TenantConfig){
		"directory": func(c *TenantConfig) { c.Applications = nil },
		"publisher": func(c *TenantConfig) { c.Publish = nil },
		"origin":    func(c *TenantConfig) { c.Origin = "https://login.example" },
		"file":      func(c *TenantConfig) { c.Publish = func(string) error { return errors.New("no") } },
	} {
		c := good()
		edit(&c)
		if _, err := NewTenant(c); err == nil {
			t.Fatal(name)
		}
	}
}

func TestLocalReplies(t *testing.T) {
	for _, bad := range []string{"", "https://a.example", "a.example=https://127.0.0.1:1", "https://a.example=", "http://a.example=https://127.0.0.1:1", "https://a.example=http://127.0.0.1:1",
		"https://a.example=https://localhost:1", "https://a.example=https://192.0.2.1:1", "https://a.example=https://127.0.0.1:1/*", "https://*.example=https://127.0.0.1:1",
		"https://*.*.example=https://127.0.0.1:1/*/*", "https://a*.example=https://127.0.0.1:1/*", "https://a.example/x=https://127.0.0.1:1", "https://a.example:8443=https://127.0.0.1:1",
		"https://a.example=https://127.0.0.1:1/", "https://a.example=https://127.0.0.1:1?x", "https://localhost=https://127.0.0.1:1", "https://127.0.0.1:1=https://127.0.0.1:2"} {
		if _, err := ParseLocalReply(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
	const wildcard, exact, anyPort = "https://*.login.example=https://127.0.0.1:9443/*", "https://shop.example=https://127.0.0.1:9445/shop", "https://*.id.example=https://127.0.0.1/*"
	const public = "https://bakery.login.example/saml2/acs"
	for name, tc := range map[string]struct {
		registered         []string
		requested          string
		local              []string
		recipient, address string
	}{
		"registered loopback":         {[]string{"https://x.example/", tenantTestACS}, tenantTestACS, nil, tenantTestACS, tenantTestACS},
		"default is the first":        {[]string{tenantTestACS, "https://127.0.0.1:9443/other"}, "", nil, tenantTestACS, tenantTestACS},
		"default is public":           {[]string{public, tenantTestACS}, "", nil, "", ""},
		"nothing registered":          {nil, "", nil, "", ""},
		"unregistered":                {[]string{tenantTestACS}, tenantTestACS + "/", nil, "", ""},
		"public without a map":        {[]string{public}, public, nil, "", ""},
		"public":                      {[]string{public}, public, []string{wildcard}, public, tenantTestACS},
		"public by default":           {[]string{public}, "", []string{wildcard}, public, tenantTestACS},
		"local name":                  {[]string{public}, tenantTestACS, []string{exact, wildcard}, tenantTestACS, tenantTestACS},
		"local name of another host":  {[]string{public}, "https://127.0.0.1:9443/dairy/saml2/acs", []string{wildcard}, "", ""},
		"local name on another port":  {[]string{public}, "https://127.0.0.1:9444/bakery/saml2/acs", []string{wildcard}, "", ""},
		"local name, other path":      {[]string{public}, "https://127.0.0.1:9443/bakery/saml2/other", []string{wildcard}, "", ""},
		"two labels":                  {[]string{"https://a.b.login.example/acs"}, "https://a.b.login.example/acs", []string{wildcard}, "", ""},
		"exact host":                  {[]string{"https://shop.example/acs"}, "https://127.0.0.1:9445/shop/acs", []string{exact}, "https://127.0.0.1:9445/shop/acs", "https://127.0.0.1:9445/shop/acs"},
		"any port":                    {[]string{"https://bakery.id.example/acs"}, "https://127.0.0.1:50123/bakery/acs", []string{anyPort}, "https://127.0.0.1:50123/bakery/acs", "https://127.0.0.1:50123/bakery/acs"},
		"any port, other application": {[]string{"https://bakery.id.example/acs"}, "https://127.0.0.1:50123/dairy/acs", []string{anyPort}, "", ""},
		"any port, public name":       {[]string{"https://bakery.id.example/acs"}, "https://bakery.id.example/acs", []string{anyPort}, "", ""},
		"public port":                 {[]string{"https://bakery.login.example:8443/acs"}, "https://bakery.login.example:8443/acs", []string{wildcard}, "", ""},
		"public query":                {[]string{public + "?a=1"}, public + "?a=1", []string{wildcard}, "", ""},
		"the issuer itself":           {[]string{tenantTestOrigin + "/acs"}, tenantTestOrigin + "/acs", nil, "", ""},
		"public plain HTTP":           {[]string{"http://bakery.login.example/saml2/acs"}, "http://bakery.login.example/saml2/acs", []string{wildcard}, "", ""},
		"plain HTTP":                  {[]string{"http://127.0.0.1:9443/acs"}, "http://127.0.0.1:9443/acs", nil, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			x := newTenantTest(t, tc.local...)
			got, ok := x.tenant.destination(tc.registered, tc.requested)
			if ok != (tc.address != "") || got != (destination{tc.recipient, tc.address}) {
				t.Fatal(got, ok)
			}
		})
	}
	// The response names the public address and the browser goes to the local one.
	x := newTenantTest(t, wildcard)
	x.bakery.replies = []string{public}
	page := body(t, x.submit(x.open(strings.Replace(plainRequest, tenantTestACS, public, 1), ""), x.code), 200)
	if !strings.Contains(page, `action="`+tenantTestACS+`"`) || x.assertion(page).Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient != public {
		t.Fatal("public reply URL")
	}
}
