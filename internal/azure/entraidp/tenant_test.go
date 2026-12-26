package entraidp

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"html"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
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

type tenantTestDirectory struct {
	apps  []*tenantTestApp
	found func() // runs after each successful lookup
}

func (d *tenantTestDirectory) Subject() (string, string) { return tenantTestID, tenantTestUser }
func (d *tenantTestDirectory) find(match func(*tenantTestApp) bool) (Application, bool) {
	for _, a := range d.apps {
		if match(a) {
			if d.found != nil {
				defer d.found()
			}
			return Application{AppID: a.id, Name: a.name, ReplyURLs: a.replies, Assigned: a.assigned, Mapping: a.mapping, Signer: a.key, Certificate: a.der}, true
		}
	}
	return Application{}, false
}
func (d *tenantTestDirectory) ByClient(id string) (Application, bool) {
	return d.find(func(a *tenantTestApp) bool { return a.id == id })
}
func (d *tenantTestDirectory) ByIdentifier(entity string) (Application, bool) {
	return d.find(func(a *tenantTestApp) bool { return a.entity == entity })
}

type tenantTest struct {
	*testing.T
	tenant    *Tenant
	directory *tenantTestDirectory
	code      string // the content of the private file
	broken    bool   // the private file cannot be written
	received  func() // runs when the issuer has read the content of a request
	bakery    *tenantTestApp
	dairy     *tenantTestApp
}

// tenantTestClient is one end of a connection. The issuer must not hold its
// mutex there, because a slow client would then stop every other one.
type tenantTestClient struct {
	*httptest.ResponseRecorder
	x       *tenantTest
	content *strings.Reader
}

func (c *tenantTestClient) check() {
	c.x.Helper()
	if !c.x.tenant.mu.TryLock() {
		c.x.Fatal("the issuer waits for a client with its mutex held")
	}
	c.x.tenant.mu.Unlock()
}
func (c *tenantTestClient) Close() error { return nil }
func (c *tenantTestClient) Read(b []byte) (int, error) {
	c.check()
	n, err := c.content.Read(b)
	if done := c.x.received; err == io.EOF && done != nil {
		c.x.received = nil
		done()
	}
	return n, err
}
func (c *tenantTestClient) Write(b []byte) (int, error) {
	c.check()
	return c.ResponseRecorder.Write(b)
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
	x.directory = &tenantTestDirectory{apps: []*tenantTestApp{x.bakery, x.dairy}}
	var err error
	x.tenant, err = NewTenant(TenantConfig{Applications: x.directory, Origin: tenantTestOrigin,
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
	client := &tenantTestClient{httptest.NewRecorder(), x, strings.NewReader(form)}
	r := httptest.NewRequest(method, target, strings.NewReader(form))
	r.Body = client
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
	x.tenant.ServeHTTP(client, r)
	return client.Result()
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

const plainLogout = `<samlp:LogoutRequest xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" xmlns="urn:oasis:names:tc:SAML:2.0:assertion" ID="_two" Version="2.0" IssueInstant="2001-02-03T04:05:06Z"><Issuer>urn:bakery</Issuer><NameID>someone</NameID></samlp:LogoutRequest>`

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
	return x.answer(f, "code", code)
}

func (x *tenantTest) answer(f openForm, field, value string) *http.Response {
	return x.send("POST", x.tenant.Public().SignInURL, url.Values{"flow": {f.flow}, field: {value}}.Encode(), f.cookies)
}

func (x *tenantTest) response(page string) saml.Response {
	x.Helper()
	encoded, _ := hiddenField(page, "SAMLResponse")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	var response saml.Response
	if err != nil || xml.Unmarshal(raw, &response) != nil || response.Assertion == nil {
		x.Fatal("no assertion")
	}
	return response
}

func (x *tenantTest) assertion(page string) *saml.Assertion {
	x.Helper()
	return x.response(page).Assertion
}

func TestTenantRequestRules(t *testing.T) {
	x := newTenantTest(t)
	change := func(document, old, new string) string {
		if !strings.Contains(document, old) {
			t.Fatal("bad test input", old)
		}
		return strings.Replace(document, old, new, 1)
	}
	replace := func(old, new string) string { return change(plainRequest, old, new) }
	logout := func(old, new string) string { return change(plainLogout, old, new) }
	attribute := func(text string) string { return replace(` Version="2.0"`, ` Version="2.0" `+text) }
	child := func(text string) string { return replace(`</Issuer>`, `</Issuer>`+text) }
	policy := func(format string) string { return child(`<samlp:NameIDPolicy Format="` + format + `"/>`) }
	for name, tc := range map[string]struct {
		document, extra string
		status          int
	}{
		"plain":                     {plainRequest, "", 200},
		"no ACS":                    {replace(`AssertionConsumerServiceURL="`+tenantTestACS+`"`, ""), "", 200},
		"ignored attributes":        {attribute(`Consent="x" Destination="https://elsewhere.example/" ProviderName="p" ProtocolBinding="urn:x" ForceAuthn="true" IsPassive="false"`), "", 200},
		"ignored conditions":        {child(`<Conditions NotOnOrAfter="2001-02-03T04:05:06Z"/>`), "", 200},
		"other query members":       {plainRequest, "&login_hint=someone", 200},
		"wrong signature":           {plainRequest, "&SigAlg=http%3A%2F%2Fwww.w3.org%2F2001%2F04%2Fxmldsig-more%23rsa-sha256&Signature=AAAA", 200},
		"persistent":                {policy(string(saml.PersistentNameIDFormat)), "", 200},
		"email":                     {policy(string(saml.EmailAddressNameIDFormat)), "", 200},
		"unspecified":               {policy(string(saml.UnspecifiedNameIDFormat)), "", 200},
		"transient":                 {policy(string(saml.TransientNameIDFormat)), "", 200},
		"other name format":         {policy("urn:oasis:names:tc:SAML:2.0:nameid-format:kerberos"), "", 400},
		"unknown issuer":            {replace("urn:bakery", "urn:bakery2"), "", 400},
		"issuer case":               {replace("urn:bakery", "urn:Bakery"), "", 400},
		"client ID as issuer":       {replace("urn:bakery", "app-bakery"), "", 400},
		"no issuer":                 {replace("<Issuer>urn:bakery</Issuer>", ""), "", 400},
		"unregistered ACS":          {replace(tenantTestACS, tenantTestACS+"2"), "", 400},
		"ACS of another app":        {replace(tenantTestACS, "https://127.0.0.1:9444/dairy/acs"), "", 400},
		"version":                   {replace(`Version="2.0"`, `Version="1.1"`), "", 400},
		"ID with a number":          {replace(`ID="_one"`, `ID="1one"`), "", 400},
		"no ID":                     {replace(`ID="_one"`, ``), "", 400},
		"no time":                   {replace(`IssueInstant="2001-02-03T04:05:06Z"`, ``), "", 400},
		"passive":                   {attribute(`IsPassive="true"`), "", 400},
		"subject":                   {child(`<Subject><NameID>someone</NameID></Subject>`), "", 400},
		"authentication context":    {child(`<samlp:RequestedAuthnContext Comparison="exact"><AuthnContextClassRef>urn:x</AuthnContextClassRef></samlp:RequestedAuthnContext>`), "", 400},
		"scoping":                   {child(`<samlp:Scoping ProxyCount="1"/>`), "", 400},
		"response":                  {strings.ReplaceAll(plainRequest, "AuthnRequest", "Response"), "", 400},
		"not XML":                   {"hello", "", 400},
		"largest":                   {plainRequest + strings.Repeat("\n", 12288-len(plainRequest)), "", 200},
		"too large":                 {plainRequest + strings.Repeat("\n", 12289-len(plainRequest)), "", 400},
		"longest ID":                {replace(`"_one"`, `"`+strings.Repeat("a", 128)+`"`), "", 200},
		"ID too long":               {replace(`"_one"`, `"`+strings.Repeat("a", 129)+`"`), "", 400},
		"two relay states":          {plainRequest, "&RelayState=a&RelayState=b", 400},
		"relay state line break":    {plainRequest, "&RelayState=a%0Ab", 400},
		"relay state not UTF-8":     {plainRequest, "&RelayState=%ff", 400},
		"two requests":              {plainRequest, "&SAMLRequest=AAAA", 400},
		"empty name format":         {policy(""), "", 400},
		"name qualifier":            {child(`<samlp:NameIDPolicy SPNameQualifier="urn:group"/>`), "", 200},
		"empty name qualifier":      {child(`<samlp:NameIDPolicy SPNameQualifier=""/>`), "", 400},
		"qualifier, return":         {child(`<samlp:NameIDPolicy SPNameQualifier="team&#xD;A"/>`), "", 400},
		"qualifier, line feed":      {child(`<samlp:NameIDPolicy SPNameQualifier="team&#xA;A"/>`), "", 400},
		"qualifier, tab":            {child(`<samlp:NameIDPolicy SPNameQualifier="team&#x9;A"/>`), "", 400},
		"qualifier, line break":     {child("<samlp:NameIDPolicy SPNameQualifier=\"team\nA\"/>"), "", 400},
		"empty ACS":                 {replace(tenantTestACS, ""), "", 400},
		"ID with a colon":           {replace(`ID="_one"`, `ID="_one:1"`), "", 400},
		"time of another zone":      {replace(`04:05:06Z`, `04:05:06+09:00`), "", 400},
		"time without a zone":       {replace(`04:05:06Z`, `04:05:06`), "", 400},
		"time with a comma":         {replace(`04:05:06Z`, `04:05:06,123Z`), "", 400},
		"no such time":              {replace(`T04:`, `T94:`), "", 400},
		"two documents":             {plainRequest + plainRequest, "", 400},
		"empty second document":     {plainRequest + `<AuthnRequest ID="_two" Version="2.0" IssueInstant="2026-01-02T04:05:06Z"/>`, "", 400},
		"two kinds":                 {plainRequest + plainLogout, "", 400},
		"text after the end":        {plainRequest + "x", "", 400},
		"text between members":      {child("x"), "", 400},
		"no such day":               {replace(`2001-02-03T`, `2001-02-30T`), "", 400},
		"space after the end":       {plainRequest + "\n", "", 200},
		"document type":             {"<!DOCTYPE x>" + plainRequest, "", 400},
		"declaration, comment":      {`<?xml version="1.0"?><!-- x -->` + plainRequest, "", 200},
		"two issuers":               {child("<Issuer>urn:bakery</Issuer>"), "", 400},
		"two name rules":            {child("<samlp:NameIDPolicy/><samlp:NameIDPolicy/>"), "", 400},
		"two IDs":                   {replace(`ID="_one"`, `ID="_one" ID="_one"`), "", 400},
		"prefix called ID":          {replace(`ID="_one"`, `ID="_one" xmlns:ID="urn:a"`), "", 200},
		"declared, no ID":           {replace(` ID=`, ` xmlns:ID=`), "", 400},
		"declared, no version":      {replace(` Version=`, ` xmlns:Version=`), "", 400},
		"declared, no time":         {replace(` IssueInstant=`, ` xmlns:IssueInstant=`), "", 400},
		"declared passive":          {attribute(`xmlns:IsPassive="true"`), "", 200},
		"nested issuer":             {replace(`urn:bakery`, `urn:<Issuer>urn:dairy</Issuer>bakery`), "", 400},
		"unknown member":            {child(`<x/>`), "", 400},
		"foreign member":            {child(`<x:Conditions xmlns:x="urn:x"/>`), "", 400},
		"issuer not first":          {replace(`<Issuer>`, `<samlp:Extensions/><Issuer>`), "", 400},
		"rule after conditions":     {child(`<Conditions/><samlp:NameIDPolicy/>`), "", 400},
		"all members":               {child(`<ds:Signature xmlns:ds="http://www.w3.org/2000/09/xmldsig#"/><samlp:Extensions/><samlp:NameIDPolicy> </samlp:NameIDPolicy><Conditions/>`), "", 200},
		"rule of another schema":    {child(`<NameIDPolicy Format="urn:x"/>`), "", 400},
		"rule with text":            {child(`<samlp:NameIDPolicy>x</samlp:NameIDPolicy>`), "", 400},
		"rule with a member":        {child(`<samlp:NameIDPolicy><x/></samlp:NameIDPolicy>`), "", 400},
		"session of a sign-in":      {child(`<samlp:SessionIndex>a</samlp:SessionIndex>`), "", 400},
		"byte-order mark":           {"\ufeff" + `<?xml version="1.0" encoding="utf-8"?>` + plainRequest, "", 200},
		"two byte-order marks":      {"\ufeff\ufeff" + plainRequest, "", 400},
		"other space at the end":    {plainRequest + "\u00a0", "", 400},
		"reference at the end":      {plainRequest + "&#32;", "", 400},
		"section at the end":        {plainRequest + "<![CDATA[ ]]>", "", 400},
		"declaration at the end":    {plainRequest + `<?xml version="1.0"?>`, "", 400},
		"comment at the end":        {plainRequest + "<!-- x --><?x y?>\n", "", 200},
		"repeated in extensions":    {child(`<samlp:Extensions><x a="1" a="2"/></samlp:Extensions>`), "", 400},
		"same name, two schemas":    {child(`<samlp:Extensions><x xmlns:b="urn:b" xmlns:c="urn:c" a="1" b:a="2" c:a="3" xml:lang="ja"/></samlp:Extensions>`), "", 200},
		"two prefixes, one schema":  {child(`<samlp:Extensions><x xmlns:b="urn:b" xmlns:c="urn:b" b:a="2" c:a="3"/></samlp:Extensions>`), "", 400},
		"prefix not declared":       {child(`<samlp:Extensions><q:x/></samlp:Extensions>`), "", 400},
		"attribute not declared":    {child(`<samlp:Extensions><x q:a="1"/></samlp:Extensions>`), "", 400},
		"broken query":              {plainRequest, "&%zz", 400},
		"one of two not declared":   {child(`<samlp:Extensions><x q:a="1" b="2"/></samlp:Extensions>`), "", 400},
		"logout, optional members":  {logout("<NameID>", `<ds:Signature xmlns:ds="http://www.w3.org/2000/09/xmldsig#"/><samlp:Extensions/><NameID>`), "", 200},
		"year zero":                 {replace(`2001-02-03T`, `0000-02-03T`), "", 400},
		"short true":                {attribute(`IsPassive="t"`), "", 400},
		"short false":               {attribute(`IsPassive="f"`), "", 400},
		"capital false":             {attribute(`IsPassive="False"`), "", 400},
		"passive number":            {attribute(`IsPassive="1"`), "", 400},
		"not passive number":        {attribute(`IsPassive=" 0 " ForceAuthn="1"`), "", 200},
		"short force":               {attribute(`ForceAuthn="T"`), "", 400},
		"short create":              {child(`<samlp:NameIDPolicy AllowCreate="f"/>`), "", 400},
		"create":                    {child(`<samlp:NameIDPolicy AllowCreate="true"/>`), "", 200},
		"encoding":                  {plainRequest, "&SAMLEncoding=urn%3Aoasis%3Anames%3Atc%3ASAML%3A2.0%3Abindings%3AURL-Encoding%3ADEFLATE", 200},
		"other encoding":            {plainRequest, "&SAMLEncoding=urn%3Ax", 400},
		"response beside it":        {plainRequest, "&SAMLResponse=x", 400},
		"foreign ID":                {replace(`ID="_one"`, `xmlns:a="urn:a" a:ID="_one"`), "", 400},
		"two formats":               {child(`<samlp:NameIDPolicy Format="` + string(saml.TransientNameIDFormat) + `" Format="` + string(saml.PersistentNameIDFormat) + `"/>`), "", 400},
		"schema location":           {replace(`ID="_one"`, `xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="a b" ID="_one"`), "", 200},
		"repeated below a member":   {child("<samlp:Extensions><a/><a/></samlp:Extensions>"), "", 200},
		"time in long form":         {replace(`04:05:06Z`, `04:05:06.1839884Z`), "", 200},
		"logout":                    {plainLogout, "&RelayState=a", 200},
		"logout, no time":           {logout(` IssueInstant="2001-02-03T04:05:06Z"`, ""), "", 400},
		"logout, time, no zone":     {logout(`04:05:06Z`, `04:05:06`), "", 400},
		"logout, time, comma":       {logout(`04:05:06Z`, `04:05:06,123Z`), "", 400},
		"logout, two documents":     {plainLogout + plainLogout, "", 400},
		"logout, two issuers":       {logout("<Issuer>", "<Issuer>urn:bakery</Issuer><Issuer>"), "", 400},
		"logout, two names":         {logout("<NameID>", "<NameID>someone</NameID><NameID>"), "", 400},
		"logout, two sessions":      {logout("</samlp:LogoutRequest>", "<samlp:SessionIndex>a</samlp:SessionIndex><samlp:SessionIndex>b</samlp:SessionIndex></samlp:LogoutRequest>"), "", 200},
		"logout, other zone":        {logout(`04:05:06Z`, `04:05:06+09:00`), "", 400},
		"logout, year zero":         {logout(`2001-02-03T`, `0000-02-03T`), "", 400},
		"logout, declared, no ID":   {logout(` ID=`, ` xmlns:ID=`), "", 400},
		"logout, two identifiers":   {logout("<NameID>", "<BaseID/><NameID>"), "", 400},
		"logout, nested name":       {logout("someone", "<x/>someone"), "", 400},
		"logout, name not in order": {logout("<NameID>someone</NameID>", "<samlp:SessionIndex>a</samlp:SessionIndex><NameID>someone</NameID>"), "", 400},
		"logout, name rule":         {logout("<NameID>", "<samlp:NameIDPolicy/><NameID>"), "", 400},
		"logout, no name":           {logout("<NameID>someone</NameID>", ""), "", 400},
		"logout, empty name":        {logout("someone", ""), "", 400},
		"logout, unknown issuer":    {logout("urn:bakery", "urn:other"), "", 400},
		"logout, version":           {logout(`Version="2.0"`, `Version="1.1"`), "", 400},
		"logout, no ID":             {logout(` ID="_two"`, ""), "", 400},
		"logout, ID with a colon":   {logout(`ID="_two"`, `ID="_two:1"`), "", 400},
		"logout, cut off":           {logout("</samlp:LogoutRequest>", ""), "", 400},
		"request, cut off":          {replace("</samlp:AuthnRequest>", ""), "", 400},
		"logout, no issuer":         {logout("<Issuer>urn:bakery</Issuer>", ""), "", 400},
		"logout of another schema":  {logout("SAML:2.0:protocol", "SAML:1.0:protocol"), "", 400},
		"rule, other case":          {child(`<samlp:NameIDPolicy format="` + string(saml.TransientNameIDFormat) + `"/>`), "", 400},
		"rule, foreign format":      {child(`<samlp:NameIDPolicy xmlns:p="urn:p" p:Format="` + string(saml.TransientNameIDFormat) + `"/>`), "", 400},
		"rule, other qualifier":     {child(`<samlp:NameIDPolicy NameQualifier="urn:a"/>`), "", 400},
		"rule, declarations":        {child(`<samlp:NameIDPolicy xmlns="urn:a" xmlns:Format="urn:b" xmlns:format="urn:c"/>`), "", 200},
		"end of a sign-in":          {attribute(`NotOnOrAfter="yesterday"`), "", 200}, // Entra ignores it.
		"logout, all attributes":    {logout("<NameID>", `<NameID NameQualifier="a" SPNameQualifier="b" SPProvidedID="c" Format="`+string(saml.PersistentNameIDFormat)+`">`), "", 200},
		"logout, rule on the name":  {logout("<NameID>", `<NameID AllowCreate="true">`), "", 400},
		"logout, session format":    {logout("</samlp:LogoutRequest>", `<samlp:SessionIndex Format="urn:group">a</samlp:SessionIndex></samlp:LogoutRequest>`), "", 400},
		"logout, end":               {logout(` Version=`, ` NotOnOrAfter="2001-02-03T04:10:06Z" Version=`), "", 200},
		"logout, end not a time":    {logout(` Version=`, ` NotOnOrAfter="yesterday" Version=`), "", 400},
		"logout, empty end":         {logout(` Version=`, ` NotOnOrAfter="" Version=`), "", 400},
		"logout, end, no zone":      {logout(` Version=`, ` NotOnOrAfter="2001-02-03T04:10:06" Version=`), "", 400},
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
	// The pairwise identifier of the synthetic user for the client ID app-bakery.
	const bakery = "h+ytZEB3Z9+azU03AFpqpKxFH7tPGbh/DGBR+13+Rts="
	for name, tc := range map[string]struct {
		format        string
		mapping       entraclaims.Mapping
		wantFormat    string
		wantName      string
		relay, expect string
		hasRelay      bool
	}{
		"default":     {wantFormat: string(saml.PersistentNameIDFormat), wantName: bakery},
		"persistent":  {format: string(saml.PersistentNameIDFormat), wantFormat: string(saml.PersistentNameIDFormat), wantName: bakery},
		"unmapped":    {format: string(saml.UnspecifiedNameIDFormat), wantFormat: string(saml.PersistentNameIDFormat), wantName: bakery},
		"object ID":   {mapping: entraclaims.Mapping{ObjectIDAsSubject: true}, wantFormat: string(saml.PersistentNameIDFormat), wantName: tenantTestUser},
		"email":       {format: string(saml.EmailAddressNameIDFormat), wantFormat: string(saml.EmailAddressNameIDFormat), wantName: email, relay: "&RelayState=", hasRelay: true},
		"relay state": {mapping: entraclaims.Mapping{UPNAsEmail: true}, wantFormat: string(saml.PersistentNameIDFormat), wantName: bakery, relay: "&RelayState=%22%3C%26+%2B%e3%81%82%20", expect: "\"<& +あ ", hasRelay: true},
		"unspecified": {format: string(saml.UnspecifiedNameIDFormat), mapping: entraclaims.Mapping{ObjectIDAsSubject: true}, wantFormat: string(saml.PersistentNameIDFormat), wantName: tenantTestUser, relay: "&RelayState=" + strings.Repeat("r", 3000), expect: strings.Repeat("r", 3000), hasRelay: true},
		"transient":   {format: string(saml.TransientNameIDFormat), wantFormat: string(saml.TransientNameIDFormat)},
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
			if a.Subject.NameID.NameQualifier != a.Issuer.Value || a.Subject.NameID.SPNameQualifier != "urn:bakery" {
				t.Fatal("name qualifiers", a.Subject.NameID)
			}
			if tc.wantName == "" && (a.Subject.NameID.Value == tenantTestUser || a.Subject.NameID.Value == email || a.Subject.NameID.Value == bakery) {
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
			if response := x.response(page); response.InResponseTo != "_one" || response.Destination != tenantTestACS || !response.IssueInstant.Equal(a.IssueInstant) {
				t.Fatal("response", response.InResponseTo, response.Destination, response.IssueInstant)
			}
			signIn := a.AuthnStatements[0]
			if a.Version != "2.0" || !strings.HasPrefix(a.ID, "_") || !strings.HasPrefix(signIn.SessionIndex, "_") || !signIn.AuthnInstant.Equal(a.IssueInstant) ||
				signIn.AuthnContext.AuthnContextClassRef == nil || signIn.AuthnContext.AuthnContextClassRef.Value != "urn:oasis:names:tc:SAML:2.0:ac:classes:unspecified" {
				t.Fatal("authentication statement", a.Version, a.ID, signIn)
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

// Settings and requests can hold any character. Pages and assertions
// carry them as text, and the headers do not carry them at all.
func TestTenantOutputIsEncoded(t *testing.T) {
	x := newTenantTest(t)
	const markup = `"'><script>x</script>&]]>`
	x.bakery.name, x.bakery.entity = "Name"+markup, "urn:entity"+markup
	relay := "relay" + markup
	document := strings.Replace(plainRequest, "urn:bakery", html.EscapeString(x.bakery.entity), 1)
	pages := map[string]string{}
	read := func(name string, r *http.Response, status int) string {
		t.Helper()
		for key, values := range r.Header {
			if strings.Contains(strings.Join(values, " "), "script>") {
				t.Fatal("header", name, key)
			}
		}
		pages[name] = body(t, r, status)
		return pages[name]
	}
	opened := x.send("GET", redirectTo(document, "&RelayState="+url.QueryEscape(relay)), "", nil)
	cookies := opened.Cookies()
	flow, _ := hiddenField(read("sign-in", opened, 200), "flow")
	f := openForm{flow, cookies}
	read("wrong code", x.submit(f, "wrong"+markup), 400)
	answer := read("answer", x.submit(f, x.code), 200)
	if got, _ := hiddenField(answer, "RelayState"); got != relay {
		t.Fatal("relay state", got)
	}
	a := x.assertion(answer)
	if a.Conditions.AudienceRestrictions[0].Audience.Value != x.bakery.entity {
		t.Fatal("audience", a.Conditions.AudienceRestrictions[0].Audience.Value)
	}
	x.bakery.assigned = false
	read("denied", x.submit(x.open(document, ""), x.code), 403)
	read("signed out", x.send("GET", redirectTo(strings.Replace(plainLogout, "urn:bakery", html.EscapeString(x.bakery.entity), 1), ""), "", nil), 200)
	for name, page := range pages {
		if strings.Contains(page, "<script>x") || name != "answer" && !strings.Contains(page, html.EscapeString("<script>x")) {
			t.Fatal("page", name)
		}
	}
}

// A persistent identifier is of use to one application only, and the qualifier
// of the request comes back.
func TestTenantNameIDs(t *testing.T) {
	x := newTenantTest(t)
	name := func(document string) saml.NameID {
		t.Helper()
		return *x.assertion(body(t, x.submit(x.open(document, ""), x.code), 200)).Subject.NameID
	}
	dairy := strings.NewReplacer("urn:bakery", "urn:dairy", tenantTestACS, x.dairy.replies[0]).Replace(plainRequest)
	bakery := name(plainRequest)
	if again := name(plainRequest); again != bakery {
		t.Fatal("the identifier changed", bakery, again)
	}
	transient := strings.Replace(plainRequest, "</Issuer>", `</Issuer><samlp:NameIDPolicy Format="`+string(saml.TransientNameIDFormat)+`"/>`, 1)
	if a, b := name(transient), name(transient); a.Value == b.Value || !strings.HasPrefix(a.Value, "_") {
		t.Fatal("two sign-ins share a transient identifier", a)
	}
	if other := name(dairy); other.Value == bakery.Value || other.SPNameQualifier != "urn:dairy" {
		t.Fatal("two applications share an identifier", other)
	}
	x.bakery.mapping.ObjectIDAsSubject, x.dairy.mapping.ObjectIDAsSubject = true, true
	if a, b := name(plainRequest), name(dairy); a.Value != tenantTestUser || b.Value != tenantTestUser {
		t.Fatal("the policy selects the object ID", a, b)
	}
	for written, qualifier := range map[string]string{"urn:~group": "urn:~group", "team &amp; &lt;A&gt; &quot;\u3042&apos;": "team & <A> \"\u3042'"} {
		if got := name(strings.Replace(plainRequest, "</Issuer>", `</Issuer><samlp:NameIDPolicy SPNameQualifier="`+written+`"/>`, 1)); got.SPNameQualifier != qualifier {
			t.Fatal("qualifier", got)
		}
	}
	// The policy of the moment when the code is entered decides.
	x.bakery.mapping.ObjectIDAsSubject = false
	persistent := x.open(strings.Replace(plainRequest, "</Issuer>", `</Issuer><samlp:NameIDPolicy Format="`+string(saml.PersistentNameIDFormat)+`"/>`, 1), "")
	x.bakery.mapping.ObjectIDAsSubject = true
	if got := x.assertion(body(t, x.submit(persistent, x.code), 200)).Subject.NameID; got.Format != string(saml.PersistentNameIDFormat) || got.Value != tenantTestUser {
		t.Fatal("persistent identifier with the policy", got)
	}
	// A namespace declaration is not a format.
	declared := strings.Replace(plainRequest, "</Issuer>", `</Issuer><samlp:NameIDPolicy xmlns:Format="`+string(saml.TransientNameIDFormat)+`"/>`, 1)
	if got := name(declared); got.Format != string(saml.PersistentNameIDFormat) {
		t.Fatal("format", got)
	}
	// The value of an email address for the object ID is not documented.
	email := strings.Replace(plainRequest, "</Issuer>", `</Issuer><samlp:NameIDPolicy Format="`+string(saml.EmailAddressNameIDFormat)+`"/>`, 1)
	body(t, x.send("GET", redirectTo(email, ""), "", nil), 400)
	x.bakery.assigned = false
	body(t, x.send("GET", redirectTo(email, ""), "", nil), 400)
	x.bakery.assigned = true
	// The policy does not change a transient identifier.
	if a, b := name(transient), name(transient); a.Format != string(saml.TransientNameIDFormat) || a.Value == b.Value || a.Value == tenantTestUser || b.Value == tenantTestUser {
		t.Fatal("transient identifier with the policy", a, b)
	}
	x.bakery.mapping.ObjectIDAsSubject = false
	open := x.open(email, "")
	x.bakery.mapping.ObjectIDAsSubject = true
	body(t, x.submit(open, x.code), 403)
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
	// The code that a form was opened with stays usable for that form only. Its
	// use replaces the current code, not only the one that was entered.
	body(t, x.submit(late, first), 200)
	if x.code == second || x.code == first {
		t.Fatal("the current code was not replaced")
	}
	fresh := x.open(plainRequest, "")
	page = body(t, x.submit(fresh, first), 400)
	if flow, _ := hiddenField(page, "flow"); flow != fresh.flow || !strings.Contains(page, "コードが違います") {
		t.Fatal("no second try")
	}
	body(t, x.submit(fresh, x.code), 200)

	// A form takes each code that was current while it was open: the first one,
	// the last one and those between them.
	for name, pick := range map[string]int{"first": 0, "between": 1, "last": 2} {
		before := x.code
		waiting, seen := x.open(plainRequest, ""), []string{x.code}
		for range 2 {
			body(t, x.submit(x.open(plainRequest, ""), x.code), 200)
			seen = append(seen, x.code)
		}
		if young := x.open(plainRequest, ""); x.submit(young, before).StatusCode != 400 {
			t.Fatal("a form took a code from before it was open")
		}
		if body(t, x.submit(waiting, seen[pick]), 200); x.code == seen[2] {
			t.Fatal("the current code was not replaced", name)
		}
	}
	// Codes that no open form accepts are not kept.
	x.tenant.mu.Lock()
	clear(x.tenant.flows)
	x.tenant.mu.Unlock()
	x.open(plainRequest, "")
	if len(x.tenant.codes) != 1 {
		t.Fatal("codes in memory", len(x.tenant.codes))
	}

	for wrong, status := range map[int]int{5: 200, 6: 400} {
		guess := x.open(plainRequest, "")
		for range wrong {
			body(t, x.submit(guess, "wrong"), 400)
		}
		body(t, x.submit(guess, x.code), status)
	}

	// A code is used up even if the next one cannot be published. Until that
	// works there is no new form, because nobody could complete it.
	broken, parallel, used := x.open(plainRequest, ""), x.open(plainRequest, ""), x.code
	x.broken = true
	body(t, x.submit(broken, used), 500)
	body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil), 500)
	x.broken = false
	body(t, x.submit(broken, used), 400)
	next := x.open(plainRequest, "")
	if x.code == used {
		t.Fatal("a new form without a new code")
	}
	body(t, x.submit(next, used), 400)
	body(t, x.submit(parallel, used), 200)
	body(t, x.submit(next, x.code), 200)
}

// The form and the code are gone before the settings are read, whatever the
// decision is.
func TestTenantUsesUpBeforeItDecides(t *testing.T) {
	for name, tc := range map[string]struct {
		assigned bool
		status   int
	}{"sign-in": {true, 200}, "denial": {false, 403}} {
		t.Run(name, func(t *testing.T) {
			x := newTenantTest(t)
			f, code, seen := x.open(plainRequest, ""), x.code, false
			x.bakery.assigned = tc.assigned
			x.directory.found = func() { seen = x.tenant.flows[f.flow] == nil && x.code != code }
			body(t, x.submit(f, code), tc.status)
			x.directory.found = nil
			if !seen {
				t.Fatal("the decision came first")
			}
			x.bakery.assigned = true
			body(t, x.submit(f, x.code), 400)
			body(t, x.submit(f, code), 400)
		})
	}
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
		"signer refuses": func(x *tenantTest) { x.bakery.key = refusingSigner{x.bakery.key} },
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

// refusingSigner is a certificate that the directory withdrew after the lookup.
type refusingSigner struct{ crypto.Signer }

func (refusingSigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, entrasigning.ErrAuthorityUnavailable
}

// A change right after the lookup belongs to the next decision. The answer has
// the address, the name and the certificate of one state.
func TestTenantDecidesFromOneLookup(t *testing.T) {
	x := newTenantTest(t)
	f := x.open(plainRequest, "")
	der, lookups := x.bakery.der, 0
	x.directory.found = func() {
		lookups++
		x.bakery.assigned, x.bakery.replies = false, []string{tenantTestACS + "2"}
		x.bakery.mapping.ObjectIDAsSubject = true
		x.bakery.rekey()
	}
	page := body(t, x.submit(f, x.code), 200)
	x.directory.found = nil
	encoded, _ := hiddenField(page, "SAMLResponse")
	raw, _ := base64.StdEncoding.DecodeString(encoded)
	if a := x.assertion(page); lookups != 1 || a.Subject.NameID.Value == tenantTestUser || !strings.Contains(page, `action="`+tenantTestACS+`"`) ||
		!bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(der))) {
		t.Fatal("mixed settings", lookups, a.Subject.NameID)
	}
	body(t, x.submit(x.open(strings.Replace(plainRequest, tenantTestACS, tenantTestACS+"2", 1), ""), x.code), 403)
}

// The issuer of a request is an application. An application is an entity, and
// the name of an entity has no qualifier.
func TestTenantReadsTheIssuerAsAnEntity(t *testing.T) {
	x := newTenantTest(t)
	for attribute, status := range map[string]int{
		"": 200, ` Format="` + entityIssuer + `"`: 200, ` xmlns:Format="urn:a"`: 200,
		` Format="` + string(saml.EmailAddressNameIDFormat) + `"`: 400, ` Format="` + string(saml.UnspecifiedNameIDFormat) + `"`: 400, ` Format=""`: 400,
		` NameQualifier="a"`: 400, ` SPNameQualifier="a"`: 400, ` SPProvidedID="a"`: 400, ` AllowCreate="true"`: 400, ` format="` + entityIssuer + `"`: 400,
	} {
		for name, document := range map[string]string{"sign-in": plainRequest, "sign-out": plainLogout} {
			t.Run(name+attribute, func(t *testing.T) {
				body(t, x.send("GET", redirectTo(strings.Replace(document, "<Issuer>", "<Issuer"+attribute+">", 1), ""), "", nil), status)
			})
		}
	}
}

// A request without an address gets the first registered one. The answer does
// not go to that address after it changed, and not to its replacement either.
// The signed address counts too, not only the one that the browser goes to.
func TestTenantRefusesAChangedDefaultReply(t *testing.T) {
	for before, after := range map[string]string{tenantTestACS: tenantTestACS + "2", "https://bakery.login.example/saml2/acs": tenantTestACS} {
		x := newTenantTest(t, "https://*.login.example=https://127.0.0.1:9443/*")
		x.bakery.replies = []string{before}
		f := x.open(strings.Replace(plainRequest, `AssertionConsumerServiceURL="`+tenantTestACS+`"`, "", 1), "")
		x.bakery.replies = []string{after}
		body(t, x.submit(f, x.code), 403)
	}
}

// The binding has one compressed document and no line breaks.
func TestTenantReadsOneCompressedMessage(t *testing.T) {
	x := newTenantTest(t)
	for name, document := range map[string]string{"sign-in": plainRequest, "sign-out": plainLogout} {
		u, _ := url.Parse(redirectTo(document, ""))
		encoded := u.Query().Get("SAMLRequest")
		packed, _ := base64.StdEncoding.DecodeString(encoded)
		for variant, tc := range map[string]struct {
			value  string
			status int
		}{
			"plain":      {encoded, 200},
			"twice":      {base64.StdEncoding.EncodeToString(append(slices.Clone(packed), packed...)), 400},
			"extra byte": {base64.StdEncoding.EncodeToString(append(slices.Clone(packed), 0)), 400},
			"line break": {encoded + "\r\n", 400},
			"open end":   {encoded + "!", 400},
			"cut off":    {base64.StdEncoding.EncodeToString(packed[:len(packed)-4]), 400},
		} {
			u.RawQuery = url.Values{"SAMLRequest": {tc.value}}.Encode()
			if r := x.send("GET", u.String(), "", nil); r.StatusCode != tc.status {
				t.Error(name, variant, r.StatusCode)
			}
		}
	}
}

// A browser keeps the cookies of open forms only. Other directories on this
// computer share the cookie jar, and their cookies stay.
func TestTenantDropsCookies(t *testing.T) {
	x := newTenantTest(t)
	other := "__Host-tcsim-saml-" + tenantTestID[:len(tenantTestID)-1] + "f-x"
	jar := map[string]*http.Cookie{"other": {Name: "other", Value: "x"}, other: {Name: other, Value: "x"}}
	keep := func(r *http.Response) *http.Response {
		for _, c := range r.Cookies() {
			if c.MaxAge < 0 {
				delete(jar, c.Name)
			} else {
				jar[c.Name] = c
			}
		}
		return r
	}
	send := func(method, target, form string) *http.Response {
		return keep(x.send(method, target, form, slices.Collect(maps.Values(jar))))
	}
	open := func() string {
		flow, _ := hiddenField(body(t, send("GET", redirectTo(plainRequest, ""), ""), 200), "flow")
		return flow
	}
	submit := func(flow, code string, status int) {
		t.Helper()
		body(t, send("POST", x.tenant.Public().SignInURL, url.Values{"flow": {flow}, "code": {code}}.Encode()), status)
	}
	flows := make([]string, 64+5)
	for i := range flows {
		flows[i] = open()
	}
	if len(jar) != 64+2 {
		t.Fatal("cookies after many forms", len(jar))
	}
	for range 6 {
		submit(flows[6], "wrong", 400)
	}
	submit(flows[7], x.code, 200)
	code := x.code
	x.broken = true
	submit(flows[8], code, 500)
	x.broken = false
	if len(jar) != 64+2-3 || jar["other"] == nil || jar[other] == nil {
		t.Fatal("cookies after three forms ended", len(jar))
	}
	submit(flows[9], code, 200)
}

func TestTenantFlowLimits(t *testing.T) {
	x := newTenantTest(t)
	first := x.open(plainRequest, "")
	last := first
	for range 64 {
		x.tenant.flows[first.flow].expires = time.Now().Add(time.Hour)
		last = x.open(plainRequest, "")
	}
	if len(x.tenant.flows) != 64 || x.tenant.flows[first.flow] != nil {
		t.Fatal("open forms", len(x.tenant.flows))
	}
	x.tenant.flows[last.flow].expires = time.Now().Add(-time.Second)
	body(t, x.submit(last, x.code), 400)

	// The oldest form goes first, also when all of them expire together.
	clear(x.tenant.flows)
	forms := make([]openForm, 0, 64+3)
	end := time.Now().Add(time.Minute)
	for range cap(forms) {
		f := x.open(plainRequest, "")
		x.tenant.flows[f.flow].expires = end
		forms = append(forms, f)
	}
	for i, f := range forms {
		if open := x.tenant.flows[f.flow] != nil; open != (i >= 3) {
			t.Fatal("form", i, "open:", open)
		}
	}

	// A form that expires while its content arrives is not usable.
	slow := forms[len(forms)-1]
	x.received = func() { x.tenant.flows[slow.flow].expires = time.Now() }
	body(t, x.submit(slow, x.code), 400)

	// The wait for another request counts too.
	slow = forms[len(forms)-2]
	x.received = func() {
		x.tenant.mu.Lock()
		x.tenant.flows[slow.flow].expires = time.Now().Add(20 * time.Millisecond)
		time.AfterFunc(100*time.Millisecond, x.tenant.mu.Unlock)
	}
	body(t, x.submit(slow, x.code), 400)

	// The life of a form starts when it opens, not before a slow lookup.
	x.tenant.until = time.Now().Add(time.Hour)
	var found time.Time
	x.directory.found = func() { time.Sleep(20 * time.Millisecond); found = time.Now() }
	young := x.open(plainRequest, "")
	x.directory.found = nil
	if end := x.tenant.flows[young.flow].expires; end.Before(found.Add(5*time.Minute)) || end.After(time.Now().Add(5*time.Minute)) || young.cookies[0].MaxAge != 300 {
		t.Fatal("the life of the form", end, young.cookies[0])
	}

	x.tenant.until = time.Now().Add(-time.Second)
	body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil), 410)
	x.tenant.until = time.Now().Add(time.Hour)
	// The run can end while a request looks up its application.
	x.directory.found = x.tenant.Close
	body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil), 410)
	x.directory.found, x.tenant.closed = nil, false
	if x.tenant.rotate() != nil {
		t.Fatal("no login code")
	}
	late := x.open(plainRequest, "")
	x.received = x.tenant.Close
	body(t, x.submit(late, x.code), 410)
	x.received = nil
	if len(x.tenant.flows) != 0 {
		t.Fatal("open forms after the end of the run", len(x.tenant.flows))
	}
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
	if kind := x.send("GET", base+"?appid=app-bakery", "", nil).Header.Get("Content-Type"); kind != "application/samlmetadata+xml" {
		t.Fatal(kind)
	}
	d := read(base + "?appid=app-bakery")
	role := d.IDPSSODescriptors[0]
	if d.EntityID != x.tenant.Public().Issuer || certificate(d) != base64.StdEncoding.EncodeToString(x.bakery.der) || role.WantAuthnRequestsSigned != nil {
		t.Fatal("metadata", d)
	}
	if !slices.Equal(role.NameIDFormats, []saml.NameIDFormat{saml.PersistentNameIDFormat, saml.EmailAddressNameIDFormat, saml.UnspecifiedNameIDFormat, saml.TransientNameIDFormat}) {
		t.Fatal("name formats", role.NameIDFormats)
	}
	for _, endpoints := range [][]saml.Endpoint{role.SingleSignOnServices, role.SingleLogoutServices} {
		if len(endpoints) != 1 || endpoints[0].Binding != saml.HTTPRedirectBinding || endpoints[0].Location != x.tenant.Public().SignInURL {
			t.Fatal("endpoints", endpoints)
		}
	}
	// Metadata and assertions expire with the certificate or with the run. The
	// text of a time has milliseconds.
	soon := time.Now().Truncate(time.Second).Add(25 * time.Second)
	short := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: soon.Add(-time.Hour), NotAfter: soon}
	der, err := x509.CreateCertificate(rand.Reader, short, short, x.bakery.key.Public(), x.bakery.key)
	if err != nil {
		t.Fatal(err)
	}
	long, end := x.bakery.der, x.tenant.until
	before := time.Now().Truncate(time.Millisecond)
	usual := x.assertion(body(t, x.submit(x.open(plainRequest, ""), x.code), 200))
	issued := usual.IssueInstant
	if issued.Before(before) || issued.After(time.Now()) || !usual.Conditions.NotBefore.Equal(issued.Add(-3*time.Second)) || !usual.Conditions.NotOnOrAfter.Equal(issued.Add(time.Minute)) ||
		!usual.Subject.SubjectConfirmations[0].SubjectConfirmationData.NotOnOrAfter.Equal(issued.Add(time.Minute)) {
		t.Fatal("the life of an assertion", issued, usual.Conditions, usual.Subject.SubjectConfirmations[0].SubjectConfirmationData)
	}
	for name, tc := range map[string]struct {
		der   []byte
		until time.Time
		limit time.Time
	}{"certificate": {der, soon.Add(time.Hour), soon}, "run": {long, soon.Add(750 * time.Microsecond), soon.Add(750 * time.Microsecond)}} {
		x.bakery.der, x.tenant.until = tc.der, tc.until
		a := x.assertion(body(t, x.submit(x.open(plainRequest, ""), x.code), 200))
		for _, until := range []time.Time{read(base + "?appid=app-bakery").ValidUntil, a.Conditions.NotOnOrAfter, a.Subject.SubjectConfirmations[0].SubjectConfirmationData.NotOnOrAfter} {
			if until.After(tc.limit) || until.Before(soon) {
				t.Fatal(name, "ends at", until, "and not at", tc.limit)
			}
		}
	}
	x.bakery.der, x.tenant.until = long, end
	official := strings.Replace(base, "/federationmetadata/2007-06/federationmetadata.xml", "/FederationMetadata/2007-06/FederationMetadata.xml", 1)
	if certificate(read(official+"?appid=app-dairy")) != base64.StdEncoding.EncodeToString(x.dairy.der) {
		t.Fatal("metadata of another application")
	}
	x.bakery.rekey()
	if certificate(read(base+"?appid=app-bakery")) != base64.StdEncoding.EncodeToString(x.bakery.der) {
		t.Fatal("metadata kept the previous certificate")
	}
	// Neither address of a GET request takes a body or more than 8,192 bytes of query.
	for _, address := range []struct {
		target  string
		refused int
	}{{base + "?appid=app-dairy", 404}, {redirectTo(plainRequest, ""), 400}} {
		_, query, _ := strings.Cut(address.target, "?")
		full := address.target + strings.Repeat("&", 8192-len(query))
		body(t, x.send("GET", full, "", nil), 200)
		body(t, x.send("GET", full+"&", "", nil), address.refused)
		body(t, x.send("GET", address.target, "", nil, func(r *http.Request) { r.ContentLength = 1 }), address.refused)
		body(t, x.send("GET", address.target, "", nil, func(r *http.Request) { r.TransferEncoding = []string{"chunked"} }), address.refused)
	}
	x.bakery.key = nil
	for query, status := range map[string]int{"?appid=app-bakery": 404, "?appid=other": 404, "": 400, "?appid=app-dairy&appid=app-dairy": 400, "?appid=app-dairy&x=1": 400} {
		body(t, x.send("GET", base+query, "", nil), status)
	}
	body(t, x.send("GET", base+"?appid=app-dairy&%zz", "", nil), 400)
	body(t, x.send("POST", base+"?appid=app-dairy", "", nil), 404)
	body(t, x.send("GET", x.tenant.Public().SignInURL+"/logout", "", nil), 404)
	for _, method := range []string{"PUT", "HEAD"} {
		body(t, x.send(method, redirectTo(strings.NewReplacer("urn:bakery", "urn:dairy", tenantTestACS, x.dairy.replies[0]).Replace(plainRequest), ""), "", nil), 400)
	}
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
		"whole URL":    func(r *http.Request) { r.URL.Scheme = "https" },
		"escaped path": func(r *http.Request) { r.URL.RawPath = "/%2e" },
		"open query":   func(r *http.Request) { r.URL.ForceQuery = true },
		"fragment":     func(r *http.Request) { r.URL.Fragment = "a" },
		"two origins":  func(r *http.Request) { r.Header["Origin"] = []string{tenantTestOrigin, tenantTestOrigin} },
	} {
		t.Run(name, func(t *testing.T) { body(t, x.send("GET", redirectTo(plainRequest, ""), "", nil, edit), 403) })
	}
	f := x.open(plainRequest, "")
	form := url.Values{"flow": {f.flow}, "code": {x.code}}.Encode()
	target := x.tenant.Public().SignInURL
	body(t, x.send("POST", target, form, f.cookies, func(r *http.Request) { r.Header.Del("Origin") }), 400)
	body(t, x.send("POST", target+"?code="+x.code, form, f.cookies), 400)
	body(t, x.send("POST", target, form, append(f.cookies, f.cookies...)), 400)
	for name, edit := range map[string]func(*http.Request){
		"other type":    func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		"no type":       func(r *http.Request) { r.Header.Del("Content-Type") },
		"broken type":   func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded; a") },
		"two types":     func(r *http.Request) { r.Header.Add("Content-Type", "application/x-www-form-urlencoded") },
		"open query":    func(r *http.Request) { r.URL.RawQuery = "a" },
		"another field": nil, "two codes": nil, "two flows": nil, "no code": nil, "no flow": nil, "1,025 bytes": nil,
	} {
		sent := map[string]string{"another field": form + "&a=1", "two codes": form + "&code=" + x.code, "two flows": form + "&flow=" + f.flow, "no code": "a=1&flow=" + f.flow, "no flow": "a=1&code=" + x.code,
			"1,025 bytes": form + strings.Repeat("&", 1025-len(form))}[name]
		if edit == nil {
			edit = func(*http.Request) {}
		} else {
			sent = form
		}
		t.Run(name, func(t *testing.T) { body(t, x.send("POST", target, sent, f.cookies, edit), 400) })
	}
	body(t, x.send("POST", target, form+strings.Repeat("&", 1024-len(form)), f.cookies, func(r *http.Request) {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	}), 200)
}

// A browser sends the form only if the policy of the page permits it. The other
// pages of the directory have no form.
func TestTenantPagesPermitOnlyTheirForm(t *testing.T) {
	x := newTenantTest(t)
	const signIn, retry = "<h1>サインイン</h1>", `role="alert"`
	// The first page has a form for the code and one for the address.
	check := func(r *http.Response, status int, title string, forms int) string {
		t.Helper()
		page := body(t, r, status)
		action, referrer := "'none'", "no-referrer"
		if forms > 0 {
			action, referrer = tenantTestOrigin, "origin"
		}
		policy := r.Header.Get("Content-Security-Policy")
		if !strings.HasPrefix(policy, "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action "+action+"; style-src 'nonce-") || r.Header.Get("Referrer-Policy") != referrer ||
			r.Header.Get("Cache-Control") != "no-store" || r.Header.Get("X-Content-Type-Options") != "nosniff" || r.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatal(r.Header)
		}
		if strings.Count(page, "<form") != forms || strings.Count(page, `<form method="post" action="`+x.tenant.Public().SignInURL+`"`) != forms || !strings.Contains(page, title) || strings.Contains(page, "<a ") {
			t.Fatal("content of the page", page)
		}
		return page
	}
	page := check(x.send("GET", redirectTo(plainRequest, ""), "", nil), 200, signIn, 2)
	for _, text := range []string{"<title>Entra サインイン · Bakery · ", entraclaims.SyntheticDomain(tenantTestID), `data-setting="name">Bakery<`, "最長 5 分間"} {
		if !strings.Contains(page, text) || strings.Contains(page, retry) {
			t.Fatal(text, page)
		}
	}
	if page := check(x.submit(x.open(plainRequest, ""), "wrong"), 400, signIn, 2); !strings.Contains(page, retry) {
		t.Fatal("the page does not say that the code is wrong", page)
	}
	member, open := x.tenant.Member(), x.open(plainRequest, "")
	for _, step := range []struct{ field, value, title string }{
		{"loginfmt", member.Email, "<h1>パスワードの入力</h1>"},
		{"passwd", member.Password, "<h1>コードの入力</h1>"},
	} {
		if page := check(x.answer(open, step.field, step.value), 200, step.title, 1); !strings.Contains(page, member.Email) || strings.Contains(page, member.Password) || strings.Contains(page, member.TOTPSecret) {
			t.Fatal("the page does not name the user, or it holds a secret", page)
		}
	}
	check(x.send("GET", redirectTo("hello", ""), "", nil), 400, "<h1>この要求は使用できません</h1>", 0)
	check(x.send("GET", redirectTo(plainLogout, ""), "", nil), 200, "<h1>サインアウトしました</h1>", 0)
	x.bakery.assigned = false
	if page := check(x.submit(x.open(plainRequest, ""), x.code), 403, "<h1>このアプリにはサインインできません</h1>", 0); !strings.Contains(page, "<code>Bakery</code>") {
		t.Fatal("the page does not name the application", page)
	}
}

// A directory without a usable tenant ID.
type namelessDirectory struct{ *tenantTestDirectory }

func (namelessDirectory) Subject() (string, string) { return "tenant", tenantTestUser }

func TestNewTenantRefuses(t *testing.T) {
	good := func() TenantConfig {
		return TenantConfig{Applications: &tenantTestDirectory{}, Origin: tenantTestOrigin, Until: time.Now().Add(time.Hour), Publish: func(string) error { return nil }}
	}
	if _, err := NewTenant(good()); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*TenantConfig){
		"directory": func(c *TenantConfig) { c.Applications = nil },
		"tenant ID": func(c *TenantConfig) { c.Applications = namelessDirectory{} },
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
		"https://a.example=https://127.0.0.1:1/", "https://a.example=https://127.0.0.1:1?x", "https://localhost=https://127.0.0.1:1", "https://127.0.0.1:1=https://127.0.0.1:2",
		// No reply URL can have these hosts.
		"https://a.123=https://127.0.0.1:1", "https://1.2.3=https://127.0.0.1:1", "https://1.2.3.256=https://127.0.0.1:1", "https://*.2.3.4=https://127.0.0.1:1/*", "https://b.\u212a.example=https://127.0.0.1:1",
		"https://\u017fhop.example=https://127.0.0.1:1", "https://xn--bcher-kva.example=https://127.0.0.1:1", "https://*.XN--p1ai=https://127.0.0.1:1/*", "https://[::1]=https://127.0.0.1:1", "https://::1=https://127.0.0.1:1",
		"https://" + strings.Repeat("a.", 124) + "a=https://127.0.0.1:1/b",
		"https://" + strings.Repeat("a.", 123) + "a=https://127.0.0.1:1", "https://" + strings.Repeat("a.", 123) + "a=https://127.0.0.1", // No room for the path of a reply URL.
		"https://-a.example=https://127.0.0.1:1", "https://a-.example=https://127.0.0.1:1", "https://a..example=https://127.0.0.1:1",
		"https://" + strings.Repeat("a", 64) + ".example=https://127.0.0.1:1", "https://a.example=https://127.0.0.1:65536", "https://a.example=https://127.0.0.1:1/..", "https://a.example=https://127.0.0.1/./x"} {
		if _, err := ParseLocalReply(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
	for _, good := range []string{"https://a.example=https://127.0.0.1:65535", "https://a.example=https://127.0.0.1", "https://*.example=https://127.0.0.1:1/x.y/*",
		"https://192.0.2.1=https://127.0.0.1:1", "https://1.a2=https://127.0.0.1:1", "https://" + strings.Repeat("a.", 122) + "ab=https://127.0.0.1:1", "https://" + strings.Repeat("a.", 123) + "ab=https://127.0.0.1:1/b", "https://axn--b.example=https://127.0.0.1:1"} {
		if _, err := ParseLocalReply(good); err != nil {
			t.Error("refused", good)
		}
	}
	// The shortest reply URL decides whether a local address is too long.
	for _, tc := range []struct{ public, local, reply, shortest string }{
		{"https://app.example", "https://127.0.0.1:9443/", "https://app.example", "https://127.0.0.1:9443/"},
		{"https://*.example", "https://127.0.0.1:9443/*", "https://b.example", "https://127.0.0.1:9443/b"},
		{"https://app.example", "https://127.0.0.1/", "https://app.example", "https://127.0.0.1:9/"}, // The request has the port.
	} {
		fill := strings.Repeat("a", 384-len(tc.shortest))
		if _, err := ParseLocalReply(tc.public + "=" + tc.local + fill + "a"); err == nil {
			t.Error("accepted 385 characters", tc)
		}
		longest, err := ParseLocalReply(tc.public + "=" + tc.local + fill)
		tenant := &Tenant{origin: tenantTestOrigin, local: []LocalReply{longest}}
		if to, ok := tenant.destination([]string{tc.reply}, tc.shortest+fill); err != nil || !ok || len(to.address) != 384 {
			t.Error("refused 384 characters", tc, err)
		}
		if _, ok := tenant.destination([]string{tc.reply + "/"}, tc.shortest+fill+"/"); ok {
			t.Error("a longer reply URL", tc)
		}
	}
	// A host name has no case. The path has.
	for mapping, address := range map[string]string{"https://*.LOGIN.example=https://127.0.0.1:1/*/In": "https://127.0.0.1:1/bakery/In/Acs", "https://Bakery.login.example=https://127.0.0.1:1": "https://127.0.0.1:1/Acs"} {
		local, err := ParseLocalReply(mapping)
		if err != nil {
			t.Fatal(mapping, err)
		}
		const registered = "https://bakerY.Login.Example/Acs"
		tenant := &Tenant{origin: tenantTestOrigin, local: []LocalReply{local}}
		for _, requested := range []string{"", registered, address} {
			if to, ok := tenant.destination([]string{registered}, requested); !ok || to.address != address || requested != "" && to.recipient != requested {
				t.Error(mapping, requested, to, ok)
			}
		}
		for _, host := range []string{"-bakery.login.example", "bakery-.login.example"} {
			if to, ok := tenant.destination([]string{"https://" + host + "/Acs"}, ""); ok {
				t.Error("not a host name", mapping, to)
			}
		}
		if _, ok := tenant.destination([]string{registered}, strings.ToLower(registered)); ok {
			t.Error("another spelling of the registered address", mapping)
		}
	}
	const wildcard, exact, openPort = "https://*.login.example=https://127.0.0.1:9443/*", "https://shop.example=https://127.0.0.1:9445/shop", "https://*.id.example=https://127.0.0.1/*"
	const public, lastLabel = "https://bakery.login.example/saml2/acs", "https://192.0.2.*=https://127.0.0.1:9443/*"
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
		"any port":                    {[]string{"https://bakery.id.example/acs"}, "https://127.0.0.1:50123/bakery/acs", []string{openPort}, "https://127.0.0.1:50123/bakery/acs", "https://127.0.0.1:50123/bakery/acs"},
		"any port, other application": {[]string{"https://bakery.id.example/acs"}, "https://127.0.0.1:50123/dairy/acs", []string{openPort}, "", ""},
		"any port, public name":       {[]string{"https://bakery.id.example/acs"}, "https://bakery.id.example/acs", []string{openPort}, "", ""},
		"first label is a number":     {[]string{"https://7.login.example/acs"}, "", []string{wildcard}, "https://7.login.example/acs", "https://127.0.0.1:9443/7/acs"},
		"last label":                  {[]string{"https://192.0.2.example/acs"}, "", []string{lastLabel}, "https://192.0.2.example/acs", "https://127.0.0.1:9443/example/acs"},
		"IPv4 is not a name":          {[]string{"https://192.0.2.10/acs"}, "", []string{lastLabel}, "", ""},
		"IPv4 has its own mapping":    {[]string{"https://192.0.2.10/acs"}, "", []string{lastLabel, "https://192.0.2.10=https://127.0.0.1:9445/ten"}, "https://192.0.2.10/acs", "https://127.0.0.1:9445/ten/acs"},
		"public port":                 {[]string{"https://bakery.login.example:8443/acs"}, "https://bakery.login.example:8443/acs", []string{wildcard}, "", ""},
		"public query":                {[]string{public + "?a=1"}, public + "?a=1", []string{wildcard}, "", ""},
		"public, open query":          {[]string{public + "?"}, public + "?", []string{wildcard}, "", ""},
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
	// The response and its assertion name the address that the request used. The
	// browser goes to the local one.
	x := newTenantTest(t, wildcard)
	const second = "https://127.0.0.1:9443/second/acs"
	x.bakery.replies = []string{public, second}
	named := ` AssertionConsumerServiceURL="` + tenantTestACS + `"`
	for name, tc := range map[string]struct{ request, recipient, address string }{
		"public":  {strings.Replace(plainRequest, tenantTestACS, public, 1), public, tenantTestACS},
		"omitted": {strings.Replace(plainRequest, named, "", 1), public, tenantTestACS},
		"local":   {plainRequest, tenantTestACS, tenantTestACS},
		"second":  {strings.Replace(plainRequest, tenantTestACS, second, 1), second, second},
	} {
		answer := x.submit(x.open(tc.request, ""), x.code)
		page := body(t, answer, 200)
		// The browser needs the permission for the address that it really uses.
		address, _ := url.Parse(tc.address)
		if policy := answer.Header.Get("Content-Security-Policy"); !strings.Contains(policy, "form-action https://"+address.Host+";") {
			t.Fatal(name, policy)
		}
		r := x.response(page)
		if recipient := r.Assertion.Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient; r.Destination != tc.recipient || recipient != tc.recipient || !strings.Contains(page, `action="`+tc.address+`"`) {
			t.Fatal(name, r.Destination, recipient, page)
		}
	}
}
