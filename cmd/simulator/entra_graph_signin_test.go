package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

// signInRun is one entra-graph serve --saml-applications with a client that
// has the permissions of a provisioning service.
type signInRun struct {
	*testing.T
	dir     string
	record  signInRecord
	reg     *graphRegistration
	token   string
	reader  string
	browser *http.Client
}

type signInApp struct {
	object, client, principal, role, entity string
	certificate                             string // selected through Graph, in base64
	name                                    string // the NameID of the first sign-in
	sp                                      *saml.ServiceProvider
}

func startSignInRun(t *testing.T, args ...string) *signInRun {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(parent, 0700) != nil {
		t.Fatal("private parent")
	}
	dir := filepath.Join(parent, "Verzeichnis für Anmeldung")
	ctx, cancel := context.WithCancel(t.Context())
	reader, output := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := runEntraGraph(ctx, append([]string{"serve", "--directory", dir, "--saml-applications"}, args...), output)
		output.Close()
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Error("the run directory remains")
		}
	})
	x := &signInRun{T: t, dir: dir}
	lines := bufio.NewReader(reader)
	address, _ := lines.ReadString('\n')
	line, err := lines.ReadString('\n')
	if err != nil {
		t.Fatal("no startup record", err)
	}
	saved, err := os.ReadFile(filepath.Join(dir, "saml.json"))
	var members map[string]string
	if err != nil || string(saved) != line || json.Unmarshal(saved, &x.record) != nil || json.Unmarshal(saved, &members) != nil {
		t.Fatal("the startup record is not the content of saml.json")
	}
	keys := slices.Sorted(maps.Keys(members))
	if want := []string{"email", "issuer", "loginCodeFile", "memberFile", "metadataUrl", "signInUrl", "subject", "tenantId", "tlsPin"}; !slices.Equal(keys, want) {
		t.Fatal("members of the startup record", keys)
	}
	// The code is in the private file only, not on standard output or in a URL.
	code := x.code()
	for name, text := range map[string]string{"first line": address, "startup record": line, "decoded record": strings.Join(slices.Collect(maps.Values(members)), " ")} {
		if strings.Contains(text, code) {
			t.Fatal("the login code is in the ", name)
		}
	}
	if x.reg, err = openGraphRegistration(dir); err != nil {
		t.Fatal(err)
	}
	if address != "Local directory "+x.reg.endpoint+"\n" {
		t.Fatal("first line")
	}
	ca, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	jar, _ := cookiejar.New(nil)
	pin := x.record.TLSPin
	x.browser = &http.Client{Jar: jar, Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13,
		VerifyConnection: func(s tls.ConnectionState) error {
			if served, err := browserPin(s.PeerCertificates[0].Raw); err != nil || served != pin {
				return errors.New("the listener does not have the key of the startup record")
			}
			return nil
		}}}}
	t.Cleanup(func() { x.browser.CloseIdleConnections(); x.reg.client.CloseIdleConnections() })
	register := func(name string, options ...string) string {
		file := filepath.Join(parent, name+".json")
		if err := runEntraGraph(t.Context(), append([]string{"register-application", "--directory", dir, "--display-name", name, "--output", file}, options...), io.Discard); err != nil {
			t.Fatal(err)
		}
		var client struct{ ClientID, ClientSecret string }
		raw, _ := os.ReadFile(file)
		if json.Unmarshal(raw, &client) != nil {
			t.Fatal("registration")
		}
		return x.graph("POST", "/"+x.reg.tenant+"/oauth2/v2.0/token", "", url.Values{"client_id": {client.ClientID}, "client_secret": {client.ClientSecret},
			"scope": {"https://graph.microsoft.com/.default"}, "grant_type": {"client_credentials"}}, 200)["access_token"].(string)
	}
	x.token = register("Provisioner", "--permission", "Application.ReadWrite.All", "--tenant-id", x.reg.tenant, "--assignment-permission", "AppRoleAssignment.ReadWrite.All",
		"--user-permission", "User.Read.All", "--organization-permission", "Organization.Read.All")
	x.reader = register("Reader", "--permission", "Application.Read.All")
	return x
}

func (x *signInRun) graph(method, path, token string, input any, status int) map[string]any {
	x.Helper()
	var data map[string]any
	var result any
	if status == 200 || status == 201 {
		result = &data
	}
	if !x.reg.request(x.Context(), method, path, token, input, status, result) {
		x.Fatalf("%s %s: wanted %d", method, path, status)
	}
	return data
}

// provision configures an application through Graph alone.
func (x *signInRun) provision(name, reply string, signs bool) *signInApp {
	x.Helper()
	created := x.graph("POST", "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate", x.token, map[string]string{"displayName": name}, 201)
	application, principal := created["application"].(map[string]any), created["servicePrincipal"].(map[string]any)
	a := &signInApp{object: application["id"].(string), client: application["appId"].(string), principal: principal["id"].(string),
		role: principal["appRoles"].([]any)[0].(map[string]any)["id"].(string), entity: "urn:example:sp:" + name}
	path := "/v1.0/servicePrincipals/" + a.principal
	x.graph("PATCH", path, x.token, map[string]any{"preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true}, 204)
	x.rekey(a)
	x.graph("PATCH", "/v1.0/applications/"+a.object, x.token, map[string]any{"identifierUris": []string{a.entity}, "groupMembershipClaims": "ApplicationGroup",
		"api": map[string]any{"requestedAccessTokenVersion": 2}, "web": map[string]any{"redirectUris": []string{reply}, "homePageUrl": "https://placeholder.invalid/"}}, 204)
	x.graph("PATCH", path, x.token, map[string]any{"replyUrls": []string{reply}, "loginUrl": reply}, 204)
	a.sp = directoryTestSP(x.T, x.metadata(a))
	a.sp.EntityID = a.entity
	acs, _ := url.Parse(reply)
	a.sp.AcsURL = *acs
	if !signs {
		a.sp.SignatureMethod = ""
	}
	return a
}

func (x *signInRun) rekey(a *signInApp) {
	x.Helper()
	path := "/v1.0/servicePrincipals/" + a.principal
	certificate := x.graph("POST", path+"/addTokenSigningCertificate", x.token, map[string]any{"displayName": "CN=" + a.entity, "endDateTime": time.Now().UTC().AddDate(1, 0, 0)}, 200)
	x.graph("PATCH", path, x.token, map[string]any{"preferredTokenSigningKeyThumbprint": certificate["thumbprint"]}, 204)
	if a.certificate = certificate["key"].(string); a.certificate == "" {
		x.Fatal("Graph returned no certificate")
	}
}

func (x *signInRun) assign(a *signInApp) string {
	x.Helper()
	return x.graph("POST", "/v1.0/servicePrincipals/"+a.principal+"/appRoleAssignments", x.token,
		map[string]string{"principalId": x.record.Subject, "principalType": "User", "resourceId": a.principal, "appRoleId": a.role}, 201)["id"].(string)
}

func (x *signInRun) fetch(method, target string, form url.Values, status int) string {
	x.Helper()
	r, err := http.NewRequestWithContext(x.Context(), method, target, strings.NewReader(form.Encode()))
	if err != nil {
		x.Fatal(err)
	}
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", x.reg.endpoint)
	}
	response, err := x.browser.Do(r)
	if err != nil {
		x.Fatal(err)
	}
	defer response.Body.Close()
	page, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != status {
		x.Fatalf("%s got %d, want %d", method, response.StatusCode, status)
	}
	if status != 200 && bytes.Contains(page, []byte("SAMLResponse")) {
		x.Fatal("a refusal carries a response")
	}
	return string(page)
}

func (x *signInRun) metadata(a *signInApp) *saml.EntityDescriptor {
	x.Helper()
	var d saml.EntityDescriptor
	if err := xml.Unmarshal([]byte(x.fetch("GET", x.record.MetadataURL+"?appid="+a.client, nil, 200)), &d); err != nil {
		x.Fatal(err)
	}
	if keys := d.IDPSSODescriptors[0].KeyDescriptors; len(keys) != 1 || keys[0].KeyInfo.X509Data.X509Certificates[0].Data != a.certificate {
		x.Fatal("the metadata does not have the certificate that Graph selected")
	}
	return &d
}

func (x *signInRun) field(page, name string) string {
	x.Helper()
	m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(page)
	if m == nil {
		x.Fatal("missing field ", name)
	}
	return html.UnescapeString(m[1])
}

type signInAttempt struct {
	app             *signInApp
	id, relay, flow string
}

func (x *signInRun) begin(a *signInApp, relay string) signInAttempt {
	x.Helper()
	attempt, target := x.request(a, relay)
	attempt.flow = x.field(x.fetch("GET", target.String(), nil, 200), "flow")
	return attempt
}

func (x *signInRun) request(a *signInApp, relay string) (signInAttempt, *url.URL) {
	x.Helper()
	request, err := a.sp.MakeAuthenticationRequest(a.sp.GetSSOBindingLocation(saml.HTTPRedirectBinding), saml.HTTPRedirectBinding, saml.HTTPPostBinding)
	if err != nil {
		x.Fatal(err)
	}
	target, err := request.Redirect(relay, a.sp)
	if err != nil || target.Query().Has("Signature") != (a.sp.SignatureMethod != "") {
		x.Fatal("request", target, err)
	}
	return signInAttempt{app: a, id: request.ID, relay: relay}, target
}

func (x *signInRun) code() string {
	x.Helper()
	info, err := os.Stat(x.record.LoginCodeFile)
	if err != nil || info.Mode().Perm() != 0600 {
		x.Fatal("login code file", err)
	}
	raw, _ := os.ReadFile(x.record.LoginCodeFile)
	code := strings.TrimSpace(string(raw))
	if len(code) < 20 {
		x.Fatal("no login code in its file")
	}
	return code
}

// password signs the member in with the private file, like a test program does.
func (x *signInRun) password(s signInAttempt) string {
	x.Helper()
	info, err := os.Stat(x.record.MemberFile)
	raw, readErr := os.ReadFile(x.record.MemberFile)
	var member entraidp.Member
	if err != nil || readErr != nil || info.Mode().Perm() != 0600 || json.Unmarshal(raw, &member) != nil || member.Email != x.record.Email {
		x.Fatal("member file", err, readErr)
	}
	secret, err := base32.StdEncoding.DecodeString(member.TOTPSecret)
	if err != nil {
		x.Fatal(err)
	}
	mac := hmac.New(sha1.New, secret)
	_ = binary.Write(mac, binary.BigEndian, time.Now().Unix()/30)
	sum := mac.Sum(nil)
	otp := fmt.Sprintf("%06d", binary.BigEndian.Uint32(sum[sum[19]&15:])&0x7fffffff%1_000_000)
	var page string
	for _, step := range [][2]string{{"loginfmt", member.Email}, {"passwd", member.Password}, {"otc", otp}} {
		page = x.fetch("POST", x.record.SignInURL, url.Values{"flow": {s.flow}, step[0]: {step[1]}}, 200)
	}
	return x.accept(s, page)
}

// complete enters the code and gives the answer to the application.
func (x *signInRun) complete(s signInAttempt, code string) string {
	x.Helper()
	return x.accept(s, x.fetch("POST", x.record.SignInURL, url.Values{"flow": {s.flow}, "code": {code}}, 200))
}

// together submits several forms at the same moment and returns the pages by
// their position. A page is empty after a refusal.
func (x *signInRun) together(code string, attempts ...signInAttempt) []string {
	x.Helper()
	type result struct {
		at, status int
		page       []byte
		err        error
	}
	start, results := make(chan struct{}), make(chan result, len(attempts))
	for at, s := range attempts {
		r, err := http.NewRequestWithContext(x.Context(), "POST", x.record.SignInURL, strings.NewReader(url.Values{"flow": {s.flow}, "code": {code}}.Encode()))
		if err != nil {
			x.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", x.reg.endpoint)
		go func() {
			<-start
			response, err := x.browser.Do(r)
			if err != nil {
				results <- result{at: at, err: err}
				return
			}
			defer response.Body.Close()
			page, err := io.ReadAll(response.Body)
			results <- result{at, response.StatusCode, page, err}
		}()
	}
	close(start)
	pages := make([]string, len(attempts))
	for range attempts {
		switch r := <-results; {
		case r.err != nil:
			x.Fatal(r.err)
		case r.status == 200:
			pages[r.at] = string(r.page)
		case r.status != 400 || bytes.Contains(r.page, []byte("SAMLResponse")):
			x.Fatal("refusal", r.status)
		}
	}
	return pages
}

// accept checks the answer as the application.
func (x *signInRun) accept(s signInAttempt, page string) string {
	x.Helper()
	if x.field(page, "RelayState") != s.relay {
		x.Fatal("relay state changed")
	}
	// The browser sends the answer to the address of this application only.
	if actions := regexp.MustCompile(`<form[^>]* action="([^"]*)"`).FindAllStringSubmatch(page, -1); len(actions) != 1 || html.UnescapeString(actions[0][1]) != s.app.sp.AcsURL.String() {
		x.Fatal("form action", actions)
	}
	response := x.field(page, "SAMLResponse")
	assertion, err := x.verify(s.app, s, response)
	if err != nil {
		x.Fatal(err)
	}
	// The persistent name belongs to one application and stays the same there.
	name := assertion.Subject.NameID.Value
	if s.app.name == "" {
		s.app.name = name
	}
	if name == "" || name != s.app.name || name == x.record.Subject || assertion.Issuer.Value != x.record.Issuer {
		x.Fatal("identity", assertion.Subject.NameID, assertion.Issuer)
	}
	claims := map[string]string{}
	for _, attribute := range assertion.AttributeStatements[0].Attributes {
		claims[attribute.Name] = attribute.Values[0].Value
	}
	if claims["http://schemas.microsoft.com/identity/claims/objectidentifier"] != x.record.Subject || claims[entraidp.EmailClaimURI] != x.record.Email || claims[entraidp.NameClaimURI] != x.record.Email {
		x.Fatal("claims", claims)
	}
	return response
}

func (x *signInRun) verify(a *signInApp, s signInAttempt, response string) (*saml.Assertion, error) {
	r, _ := http.NewRequest("POST", a.sp.AcsURL.String(), nil)
	r.PostForm = url.Values{"SAMLResponse": {response}}
	return a.sp.ParseResponse(r, []string{s.id})
}

func TestEveryEnterpriseApplicationSignsIn(t *testing.T) {
	x := startSignInRun(t, "--local-reply", "https://*.login.example=https://127.0.0.1:17500/*")
	bakery := x.provision("bakery", "https://127.0.0.1:17442/bakery/acs", true)
	// This application registers its public address and answers locally.
	dairy := x.provision("dairy", "https://dairy.login.example/acs", false)
	local, _ := url.Parse("https://127.0.0.1:17500/dairy/acs")
	dairy.sp.AcsURL = *local
	if x.record.TenantID != x.reg.tenant || !strings.HasPrefix(x.record.SignInURL, x.reg.endpoint+"/"+x.reg.tenant+"/") {
		t.Fatal("tenant or sign-in address in the startup record")
	}
	domains := x.graph("GET", "/v1.0/organization?$select=verifiedDomains", x.token, nil, 200)["value"].([]any)[0].(map[string]any)["verifiedDomains"].([]any)
	if len(domains) != 1 || !strings.HasSuffix(x.record.Email, "@"+domains[0].(map[string]any)["name"].(string)) {
		t.Fatal("verified domain", domains)
	}

	// Nobody is assigned yet.
	unassigned := x.begin(bakery, "none")
	x.fetch("POST", x.record.SignInURL, url.Values{"flow": {unassigned.flow}, "code": {x.code()}}, 403)
	grant := x.assign(bakery)
	x.assign(dairy)
	x.graph("POST", "/v1.0/servicePrincipals/"+bakery.principal+"/appRoleAssignments", x.reader,
		map[string]string{"principalId": x.record.Subject, "principalType": "User", "resourceId": bakery.principal, "appRoleId": bakery.role}, 403)
	x.graph("PATCH", "/v1.0/applications/"+bakery.object, x.reader, map[string]any{"identifierUris": []string{}}, 403)
	x.graph("PATCH", "/v1.0/servicePrincipals/"+bakery.principal, x.reader, map[string]any{"loginUrl": nil}, 403)

	// A browser sends the cookies of every local service to all ports.
	endpoint, _ := url.Parse(x.reg.endpoint)
	x.browser.Jar.SetCookies(endpoint, []*http.Cookie{{Name: "a", Value: strings.Repeat("a", 3500)}, {Name: "b", Value: strings.Repeat("b", 3500)}, {Name: "c", Value: strings.Repeat("c", 3500)}})
	// Both applications sign in at the same time in one browser.
	first, second := x.begin(bakery, "to=/bread?a=1&b=<2>"), x.begin(dairy, strings.Repeat("milk ", 1300)+".")
	code := x.code()
	toDairy := x.complete(second, code)
	toBakery := x.complete(first, code)
	if _, err := x.verify(dairy, first, toBakery); err == nil {
		t.Fatal("one application accepted the answer to another")
	}
	if _, err := x.verify(bakery, second, toDairy); err == nil {
		t.Fatal("one application accepted the answer to another")
	}
	if x.code() == code {
		t.Fatal("the code was not replaced")
	}
	if bakery.name == dairy.name {
		t.Fatal("two applications share the name of the user")
	}
	// Many forms leave the browser with the cookies of the open ones only.
	for range 110 {
		x.begin(bakery, "")
	}
	// A new connection has room for a query of 8,192 bytes, and no more.
	longest, wide := x.request(dairy, "r")
	spare := 8192 - len(wide.RawQuery)
	if !strings.HasSuffix(wide.RawQuery, "&RelayState=r") {
		t.Fatal("the relay state is not at the end", wide)
	}
	wide.RawQuery += strings.Repeat("r", spare)
	x.browser.CloseIdleConnections()
	x.fetch("GET", wide.String()+"r", nil, 400)
	x.browser.CloseIdleConnections()
	longest.relay += strings.Repeat("r", spare)
	longest.flow = x.field(x.fetch("GET", wide.String(), nil, 200), "flow")
	x.complete(longest, x.code())
	// The same user signs in with the password. The login code stays usable.
	unused := x.code()
	x.password(x.begin(bakery, "with a password"))
	if x.code() != unused {
		t.Fatal("a sign-in with the password replaced the login code")
	}
	// Two forms at the same moment both succeed. One form succeeds once.
	first, second = x.begin(bakery, "first"), x.begin(dairy, "second")
	x.browser.CloseIdleConnections() // Each request opens its own connection.
	pages := x.together(x.code(), first, second)
	x.accept(first, pages[0])
	x.accept(second, pages[1])
	once := x.begin(bakery, "once")
	if pages = x.together(x.code(), once, once); (pages[0] == "") == (pages[1] == "") {
		t.Fatal("one form gave two answers or none")
	}
	x.accept(once, pages[0]+pages[1])

	// The registered address of one application does not serve another.
	own := bakery.sp.AcsURL
	bakery.sp.AcsURL = dairy.sp.AcsURL
	request, _ := bakery.sp.MakeAuthenticationRequest(x.record.SignInURL, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
	target, _ := request.Redirect("x", bakery.sp)
	x.fetch("GET", target.String(), nil, 400)
	bakery.sp.AcsURL = own

	// A new certificate changes the metadata and the signature together.
	before := bakery.sp.IDPMetadata
	waiting := x.begin(bakery, "waiting")
	x.rekey(bakery)
	after := x.metadata(bakery)
	if after.IDPSSODescriptors[0].KeyDescriptors[0].KeyInfo.X509Data.X509Certificates[0].Data == before.IDPSSODescriptors[0].KeyDescriptors[0].KeyInfo.X509Data.X509Certificates[0].Data {
		t.Fatal("metadata kept the previous certificate")
	}
	x.metadata(dairy) // The other application keeps its certificate.
	bakery.sp.IDPMetadata = after
	// A form from before the change and one from after it get the new signature.
	for _, s := range []signInAttempt{waiting, x.begin(bakery, "rotated")} {
		response := x.complete(s, x.code())
		bakery.sp.IDPMetadata = before
		if _, err := x.verify(bakery, s, response); err == nil {
			t.Fatal("the previous certificate still signs", s.relay)
		}
		bakery.sp.IDPMetadata = after
	}

	// Sign-out ends at the directory's own page.
	logout, err := bakery.sp.MakeRedirectLogoutRequest(x.record.Subject, "bye")
	if err != nil {
		t.Fatal(err)
	}
	if page := x.fetch("GET", logout.String(), nil, 200); !strings.Contains(page, "サインアウトしました") {
		t.Fatal("sign-out page")
	}

	// The next sign-in fails as soon as the assignment is gone.
	open := x.begin(bakery, "open")
	x.graph("DELETE", "/v1.0/servicePrincipals/"+bakery.principal+"/appRoleAssignedTo/"+grant, x.token, nil, 204)
	if rows := x.graph("GET", "/v1.0/users/"+x.record.Subject+"/appRoleAssignments", x.token, nil, 200)["value"].([]any); len(rows) != 1 || rows[0].(map[string]any)["resourceId"] != dairy.principal {
		t.Fatal("assignments", rows)
	}
	x.fetch("POST", x.record.SignInURL, url.Values{"flow": {open.flow}, "code": {x.code()}}, 403)
	x.complete(x.begin(dairy, "still"), x.code())
	x.graph("DELETE", "/v1.0/applications/"+dairy.object, x.token, nil, 204)
	x.fetch("GET", x.record.MetadataURL+"?appid="+dairy.client, nil, 404)

	// Graph does not take browser requests on the shared listener.
	r, _ := http.NewRequest("GET", x.reg.endpoint+"/v1.0/applications", nil)
	r.Header.Set("Authorization", "Bearer "+x.reader)
	r.Header.Set("Cookie", "a=b")
	response, err := x.browser.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatal("Graph accepted a cookie", response.StatusCode)
	}
}

func TestDirectorySignInOptions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "directory")
	for _, args := range [][]string{
		{"--saml", "--saml-applications"},
		{"--local-reply", "https://a.example=https://127.0.0.1:1"},
		{"--saml", "--local-reply", "https://a.example=https://127.0.0.1:1"},
		{"--saml-applications", "--local-reply", "https://a.example=https://a.example"},
	} {
		if err := runEntraGraph(t.Context(), append([]string{"serve", "--directory", dir}, args...), io.Discard); err == nil || !strings.Contains(err.Error(), "entra-graph --help") {
			t.Error(args, err)
		}
	}
	for _, args := range [][]string{
		{}, {"run", "--directory", dir}, {"serve"}, {"serve", "--directory", dir, "more"}, {"serve", "--directory", dir, "--unknown"},
		{"serve", "--directory", "directory"}, {"serve", "--directory", dir + "/"}, {"serve", "--directory", dir + "\xff", "--saml-applications"},
	} {
		if err := runEntraGraph(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "entra-graph --help") {
			t.Error(args, err)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("a refused command left a directory", err)
	}
	var help strings.Builder
	if err := runEntraGraph(t.Context(), []string{"--help"}, &help); err != nil || !strings.Contains(help.String(), "--saml-applications") || !strings.Contains(help.String(), "--organization-permission") {
		t.Error("help", err)
	}
	register := []string{"register-application", "--directory", dir, "--display-name", "x", "--permission", "Application.Read.All", "--output", dir + ".json"}
	for want, args := range map[string][]string{
		"unsupported organization permission": {"--tenant-id", "11111111-2222-4333-8444-555555555555", "--organization-permission", "Organization.ReadWrite.All"},
		"unsupported group permission":        {"--tenant-id", "11111111-2222-4333-8444-555555555555", "--group-permission", "Group.Read.All"},
		"matching directory tenant ID":        {"--organization-permission", "Organization.Read.All"},
	} {
		if err := runEntraGraph(t.Context(), append(register[:len(register):len(register)], args...), io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Error(want, err)
		}
	}
}

const closedOutputChild = "SIMULATOR_TEST_CLOSED_OUTPUT"

// closedOutput starts this test again as the real command, because only the
// standard output of a process gets a signal for a closed pipe.
func closedOutput(t *testing.T, args ...string) (*exec.Cmd, *strings.Builder) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDirectoryEndsWithoutOutput$")
	command.Env = append(os.Environ(), closedOutputChild+"="+strings.Join(args, "\n"))
	var message strings.Builder
	command.Stderr = &message
	return command, &message
}

// Nobody can find a directory without its first line, so the run ends. It also
// ends when a later line has no reader.
func TestDirectoryEndsWithoutOutput(t *testing.T) {
	if args := os.Getenv(closedOutputChild); args != "" {
		os.Args = append([]string{"simulator", "entra-graph", "serve", "--directory"}, strings.Split(args, "\n")...)
		main()
		return
	}
	directory := func() string {
		parent, err := filepath.EvalSymlinks(localSAMLSetupTestRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(parent, "run")
	}
	check := func(dir string, command *exec.Cmd, err error, message *strings.Builder, reason string) {
		t.Helper()
		if command.ProcessState.ExitCode() != 1 || !strings.Contains(message.String(), reason) {
			t.Error(command.Args, err, message.String())
		}
		for _, path := range []string{dir, dir + ".saml"} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Error("the directory is still there", path, err)
			}
		}
	}
	for _, mode := range [][]string{nil, {"--saml"}, {"--saml-applications"}} {
		dir := directory()
		reader, output, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		reader.Close()
		command, message := closedOutput(t, append([]string{dir}, mode...)...)
		command.Stdout = output
		err = command.Run()
		output.Close()
		check(dir, command, err, message, "could not publish local directory address")
	}

	dir := directory()
	command, message := closedOutput(t, dir, "--saml")
	output, err := command.StdoutPipe()
	if err != nil || command.Start() != nil {
		t.Fatal("the command does not start", err)
	}
	if _, err := bufio.NewReader(output).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	output.Close()
	reg, err := openGraphRegistration(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.client.CloseIdleConnections()
	var made struct{ ServicePrincipal struct{ ID string } }
	var certificate struct{ Thumbprint string }
	if !reg.request(t.Context(), "POST", "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate", reg.admin, map[string]string{"displayName": "Quay"}, 201, &made) {
		t.Fatal("template")
	}
	path := "/v1.0/servicePrincipals/" + made.ServicePrincipal.ID
	if !reg.request(t.Context(), "POST", path+"/addTokenSigningCertificate", reg.admin, map[string]string{"displayName": "CN=Quay"}, 200, &certificate) ||
		!reg.request(t.Context(), "PATCH", path, reg.admin, map[string]any{"preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true, "preferredTokenSigningKeyThumbprint": certificate.Thumbprint}, 204, nil) {
		t.Fatal("configuration")
	}
	if err := os.WriteFile(dir+".saml-principal", []byte(made.ServicePrincipal.ID+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check(dir, command, command.Wait(), message, "could not publish local identity provider addresses")
}

// A new login code replaces only the file of this run.
func TestDirectoryLoginCodeKeepsForeignFiles(t *testing.T) {
	for name, change := range map[string]func(*os.Root, func(string) error) error{
		"already there": func(root *os.Root, _ func(string) error) error {
			return root.WriteFile(signInCodeFile, []byte("other"), 0600)
		},
		"replaced": func(root *os.Root, publish func(string) error) error {
			return errors.Join(publish("first"), root.Rename(signInCodeFile, "moved"), root.WriteFile(signInCodeFile, []byte("other"), 0600))
		},
		// The name of the target is as long as the contents.
		"linked": func(root *os.Root, publish func(string) error) error {
			return errors.Join(publish("first"), root.Rename(signInCodeFile, "target"), root.Symlink("target", signInCodeFile))
		},
		"deleted": func(root *os.Root, publish func(string) error) error {
			return errors.Join(publish("first"), root.Remove(signInCodeFile))
		},
		// The same file, size and time.
		"rewritten": func(root *os.Root, publish func(string) error) error {
			if err := publish("othe"); err != nil {
				return err
			}
			before, err := root.Stat(signInCodeFile)
			if err != nil {
				return err
			}
			return errors.Join(root.WriteFile(signInCodeFile, []byte("other"), 0600), root.Chtimes(signInCodeFile, before.ModTime(), before.ModTime()))
		},
	} {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		publish := newRunFiles(root).publishCode
		if err := change(root, publish); err != nil {
			t.Fatal(name, err)
		}
		if err := publish("second"); err == nil || !strings.Contains(err.Error(), "ownership changed") {
			t.Error(name, err)
		}
		left, err := root.ReadFile(signInCodeFile)
		want := map[string]string{"linked": "first\n"}[name]
		if want == "" {
			want = "other"
		}
		if name == "deleted" && !os.IsNotExist(err) || name != "deleted" && (err != nil || string(left) != want) {
			t.Error(name, string(left), err)
		}
		if entries, err := os.ReadDir(root.Name()); err != nil || slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), ".") }) {
			t.Error(name, "a refused code is still there", entries, err)
		}
	}
}

// The end of the run removes the files of the run and its directory. It keeps
// and reports a file with other contents and another directory.
func TestDirectorySignInKeepsForeignFiles(t *testing.T) {
	const directory = "."
	for _, foreign := range []string{"", signInRecordFile, signInCodeFile, "endpoint", "rewritten endpoint", directory} {
		foreign, rewritten := strings.CutPrefix(foreign, "rewritten ")
		parent, err := filepath.EvalSymlinks(localSAMLSetupTestRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(parent, "run")
		ctx, cancel := context.WithCancel(t.Context())
		reader, output := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := runEntraGraph(ctx, []string{"serve", "--directory", dir, "--saml-applications"}, output)
			output.Close()
			done <- err
		}()
		lines := bufio.NewReader(reader)
		for range 2 {
			if _, err := lines.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
		}
		name, moved := filepath.Join(dir, foreign), filepath.Join(parent, "moved")
		var replacement os.FileInfo
		if foreign == "" {
			// A file that the user has deleted is no error.
			if err := os.Remove(filepath.Join(dir, "graph-id")); err != nil {
				t.Fatal(err)
			}
		} else if foreign == directory {
			if err := errors.Join(os.Rename(dir, moved), os.Mkdir(dir, 0700)); err != nil {
				t.Fatal(err)
			}
			if replacement, err = os.Stat(dir); err != nil {
				t.Fatal(err)
			}
		} else {
			if !rewritten {
				if err := os.Rename(name, moved); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(name, []byte("operator-owned"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cancel()
		err = <-done
		left, _ := os.ReadDir(dir)
		if foreign == "" {
			if _, gone := os.Stat(dir); err != nil || !os.IsNotExist(gone) {
				t.Fatal("clean end", err, gone, left)
			}
			continue
		}
		if foreign == directory {
			current, statErr := os.Stat(dir)
			own, readErr := os.ReadDir(moved)
			if err == nil || !strings.Contains(err.Error(), "directory path changed") || statErr != nil || !os.SameFile(replacement, current) || readErr != nil || len(own) != 0 {
				t.Fatal("replaced directory", err, statErr, own, readErr)
			}
			continue
		}
		content, _ := os.ReadFile(name)
		if err == nil || !strings.Contains(err.Error(), "could not remove "+foreign+" from") || len(left) != 1 || string(content) != "operator-owned" {
			t.Fatal(foreign, err, left, string(content))
		}
	}
}
