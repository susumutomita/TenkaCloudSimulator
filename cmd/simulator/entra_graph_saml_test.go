package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/xml"
	"html"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

type directoryEvents chan string

func (e directoryEvents) Write(b []byte) (int, error) { e <- string(b); return len(b), nil }

func TestDirectorySAMLCommand(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(parent, 0700) != nil {
		t.Fatal("private parent")
	}
	dir := filepath.Join(parent, "directory")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	events := make(directoryEvents, 4)
	done := make(chan error, 1)
	go func() {
		done <- runEntraGraph(ctx, []string{"serve", "--directory", dir, "--saml"}, events)
		close(done)
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		for _, path := range []string{dir, dir + ".saml"} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Error("run directory retained")
			}
		}
	}()
	next := func() string {
		t.Helper()
		select {
		case line := <-events:
			return line
		case err := <-done:
			t.Fatal("unexpected shutdown", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return ""
	}
	if !strings.HasPrefix(next(), "Local directory https://127.0.0.1:") {
		t.Fatal("directory not ready")
	}
	reg, err := openGraphRegistration(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.client.CloseIdleConnections()
	call := func(method, path, token string, input any, status int) map[string]any {
		t.Helper()
		var data map[string]any
		var result any
		if status == 200 || status == 201 {
			result = &data
		}
		if !reg.request(ctx, method, path, token, input, status, result) {
			t.Fatalf("unexpected %s result, wanted %d", method, status)
		}
		return data
	}
	register := func(name, permission string, options ...string) (string, func() string) {
		t.Helper()
		dest := filepath.Join(parent, name+".json")
		if err := runEntraGraph(ctx, append([]string{"register-application", "--directory", dir, "--display-name", name, "--permission", permission, "--output", dest}, options...), io.Discard); err != nil {
			t.Fatal(err)
		}
		var cfg struct{ ClientID, ClientSecret string }
		raw, err := os.ReadFile(dest)
		if err != nil || json.Unmarshal(raw, &cfg) != nil {
			t.Fatal("registration")
		}
		return cfg.ClientID, func() string {
			form := url.Values{"client_id": {cfg.ClientID}, "client_secret": {cfg.ClientSecret}, "scope": {"https://graph.microsoft.com/.default"}, "grant_type": {"client_credentials"}}
			return call("POST", "/"+reg.tenant+"/oauth2/v2.0/token", "", form, 200)["access_token"].(string)
		}
	}
	_, writeToken := register("Editor", "Application.ReadWrite.All")
	client, readToken := register("Assignments", "Application.Read.All")
	writer, reader := writeToken(), readToken()
	const principals = "/v1.0/servicePrincipals"
	created := call("POST", "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate", writer, map[string]string{"displayName": "News"}, 201)
	resource := created["servicePrincipal"].(map[string]any)
	id := resource["id"].(string)
	path := principals + "/" + id
	config := map[string]any{"preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true}
	call("PATCH", path, reader, config, 403)
	call("PATCH", path, writer, config, 204)
	cert := call("POST", path+"/addTokenSigningCertificate", writer, map[string]string{"displayName": "CN=News", "endDateTime": time.Now().UTC().AddDate(2, 0, 0).Format("2006-01-02T15:04:05.000Z")}, 200)
	call("PATCH", path, writer, map[string]any{"preferredTokenSigningKeyThumbprint": cert["thumbprint"]}, 204)
	publish := func(name string, value []byte) {
		t.Helper()
		tmp := filepath.Join(parent, "handoff")
		if os.WriteFile(tmp, value, 0600) != nil || os.Rename(tmp, dir+"."+name) != nil {
			t.Fatal("handoff")
		}
	}
	t.Run("foreign directory", func(t *testing.T) {
		other := filepath.Join(parent, "other")
		lines := make(directoryEvents, 4)
		stopped := make(chan error, 1)
		otherCtx, stop := context.WithCancel(ctx)
		defer stop()
		go func() { stopped <- runEntraGraph(otherCtx, []string{"serve", "--directory", other, "--saml"}, lines) }()
		select {
		case <-lines:
		case err := <-stopped:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("timeout")
		}
		foreign, err := openGraphRegistration(other)
		if err != nil {
			t.Fatal(err)
		}
		defer foreign.client.CloseIdleConnections()
		if foreign.tenant == reg.tenant || !foreign.request(ctx, "GET", path, reader, nil, 401, nil) {
			t.Fatal("directory isolation")
		}
		if err := os.WriteFile(other+".saml-principal", []byte(id+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-stopped:
			if err == nil || !strings.Contains(err.Error(), "unknown synthetic SAML application") {
				t.Fatal("unexpected registration result", err)
			}
		case <-lines:
			t.Fatal("foreign binding produced metadata")
		case <-ctx.Done():
			t.Fatal("timeout")
		}
		if _, err := os.Stat(other); !os.IsNotExist(err) {
			t.Fatal("failed startup left directory")
		}
	})
	publish("saml-principal", []byte(id+"\n"))
	var info struct{ EntraMetadataURL, SignInURL, Subject, Email, TenantID, PrincipalID string }
	if json.Unmarshal([]byte(next()), &info) != nil || info.TenantID != reg.tenant || info.PrincipalID != id || !strings.Contains(info.EntraMetadataURL, "/"+reg.tenant+"/") || !strings.Contains(info.Email, info.Subject) || !graphRegisterID.MatchString(info.Subject) {
		t.Fatal("different directory")
	}
	ca, err := os.ReadFile(filepath.Join(dir+".saml", "local-ca.pem"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("SAML CA")
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Timeout: 4 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer browser.CloseIdleConnections()
	if resp, err := browser.Get(reg.endpoint); err == nil {
		resp.Body.Close()
		t.Fatal("SAML trust accepted Graph TLS")
	}
	fetch := func(req *http.Request, status int) []byte {
		t.Helper()
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal("HTTPS transport")
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s expected %d got %d", req.Method, status, resp.StatusCode)
		}
		return raw
	}
	get, _ := http.NewRequestWithContext(ctx, "GET", info.EntraMetadataURL, nil)
	var md saml.EntityDescriptor
	if xml.Unmarshal(fetch(get, 200), &md) != nil || md.EntityID != info.EntraMetadataURL || md.IDPSSODescriptors[0].KeyDescriptors[0].KeyInfo.X509Data.X509Certificates[0].Data != cert["key"] {
		t.Fatal("Graph certificate mismatch")
	}
	sp := directoryTestSP(t, &md)
	handoff, _ := json.Marshal(entraidp.ServiceProvider{EntityID: sp.EntityID, ACS: sp.AcsURL.String(), LogoutACS: sp.SloURL.String(), SigningCertificateDER: sp.Certificate.Raw})
	publish("saml.sp.json", handoff)
	if strings.TrimSpace(next()) != "{\"registered\":true}" {
		t.Fatal("SP registration")
	}

	if redirect, err := sp.MakeRedirectAuthenticationRequest("test-flow"); err != nil {
		t.Fatal(err)
	} else if form, _ := http.NewRequestWithContext(ctx, "GET", redirect.String(), nil); !bytes.Contains(fetch(form, 200), []byte("<code>cat &#39;"+filepath.Join(dir+".saml", signInCodeFile)+"&#39;</code>")) {
		t.Error("the form does not name the file with the code")
	}

	wantName := "Synthetic user"
	var signedIn *saml.Assertion
	login := func(status int, before func()) {
		t.Helper()
		auth, err := sp.MakeAuthenticationRequest(info.SignInURL, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
		if err != nil {
			t.Fatal(err)
		}
		target, err := auth.Redirect("test-flow", sp)
		if err != nil {
			t.Fatal(err)
		}
		hidden := func(raw []byte, name string) string {
			m := regexp.MustCompile("name=\"" + name + "\" value=\"([^\"]*)\"").FindSubmatch(raw)
			if m == nil {
				t.Fatal("missing field", name)
			}
			return html.UnescapeString(string(m[1]))
		}
		begin, _ := http.NewRequestWithContext(ctx, "GET", target.String(), nil)
		flow := hidden(fetch(begin, 200), "flow")
		code, err := os.ReadFile(filepath.Join(dir+".saml", "login-code"))
		if err != nil {
			t.Fatal("code")
		}
		if before != nil {
			before()
		}
		form := url.Values{"flow": {flow}, "code": {strings.TrimSpace(string(code))}}
		post, _ := http.NewRequestWithContext(ctx, "POST", info.SignInURL, strings.NewReader(form.Encode()))
		post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		post.Header.Set("Origin", "https://"+target.Host)
		raw := fetch(post, status)
		if status != 200 {
			if bytes.Contains(raw, []byte("SAMLResponse")) {
				t.Fatal("assertion after denial")
			}
			return
		}
		if hidden(raw, "RelayState") != "test-flow" {
			t.Fatal("relay")
		}
		posted, _ := http.NewRequest("POST", sp.AcsURL.String(), nil)
		posted.PostForm = url.Values{"SAMLResponse": {hidden(raw, "SAMLResponse")}}
		assertion, err := sp.ParseResponse(posted, []string{auth.ID})
		if err != nil || assertion.Subject.NameID.Value != info.Subject || assertion.Issuer.Value != md.EntityID {
			t.Fatal("signature, subject or request mismatch")
		}
		signedIn = assertion
		if assertion.Subject.NameID.Format != string(saml.PersistentNameIDFormat) {
			t.Fatal("unexpected subject format")
		}
		want := map[string]string{entraidp.EmailClaimURI: info.Email, entraidp.NameClaimURI: wantName, "http://schemas.microsoft.com/identity/claims/objectidentifier": info.Subject, "http://schemas.microsoft.com/identity/claims/tenantid": info.TenantID}
		for _, statement := range assertion.AttributeStatements {
			for _, attr := range statement.Attributes {
				v, ok := want[attr.Name]
				if !ok || len(attr.Values) != 1 || attr.Values[0].Value != v {
					t.Fatal("incorrect or duplicated signed attribute")
				}
				delete(want, attr.Name)
			}
		}
		if len(want) > 0 {
			t.Fatal("missing signed attributes")
		}
	}
	login(403, nil)
	incoming := path + "/appRoleAssignedTo"
	role := resource["appRoles"].([]any)[0].(map[string]any)["id"].(string)
	assignment := map[string]string{"principalId": info.Subject, "resourceId": id, "appRoleId": role}
	call("POST", incoming, writer, assignment, 403)
	query := url.Values{"$filter": {"appId eq '" + client + "'"}, "$select": {"id"}}
	owner := call("GET", principals+"?"+query.Encode(), reader, nil, 200)["value"].([]any)[0].(map[string]any)["id"].(string)
	call("POST", principals+"/"+owner+"/appRoleAssignments", reg.admin, map[string]string{"principalId": owner, "resourceId": reg.graphID, "appRoleId": "06b708a9-e830-4db3-a914-8e69da51d44f"}, 201)
	call("POST", incoming, reader, assignment, 403)
	assigner := readToken()
	// A grant for another enterprise application in the same directory
	// must never authorize this issuer, even with the same member.
	second := call("POST", "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate", writer, map[string]string{"displayName": "Events"}, 201)
	other := second["servicePrincipal"].(map[string]any)
	otherID := other["id"].(string)
	otherPath := principals + "/" + otherID
	otherRole := other["appRoles"].([]any)[0].(map[string]any)["id"].(string)
	if otherID == id {
		t.Fatal("enterprise applications share a principal")
	}
	application := created["application"].(map[string]any)
	object := application["id"].(string)
	rename := []string{"rename-saml-application", "--directory", dir, "--tenant-id", reg.tenant,
		"--application-object-id", object, "--app-id", application["appId"].(string), "--principal-id", id, "--display-name", "Today's news"}
	for index, replacement := range map[int]string{4: reg.graphID, 6: second["application"].(map[string]any)["id"].(string), 8: other["appId"].(string), 10: otherID, 12: "Events"} {
		wrong := append([]string{}, rename...)
		wrong[index] = replacement
		if runEntraGraph(ctx, wrong, io.Discard) == nil {
			t.Fatal("accepted ambiguous or mismatched rename", index)
		}
	}
	if call("GET", "/v1.0/applications/"+object, reader, nil, 200)["displayName"] != "News" {
		t.Fatal("wrong registration changed")
	}
	for range 2 {
		if err := runEntraGraph(ctx, rename, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if call("GET", "/v1.0/applications/"+object, reader, nil, 200)["displayName"] != "Today's news" {
		t.Fatal("rename missing")
	}
	call("PATCH", otherPath, writer, config, 204)
	call("POST", path+"/appRoleAssignments", writer, assignment, 403)
	call("POST", otherPath+"/appRoleAssignments", assigner, assignment, 400)
	call("POST", otherPath+"/appRoleAssignedTo", assigner, assignment, 400)
	otherAssignment := map[string]string{"principalId": info.Subject, "resourceId": otherID, "appRoleId": otherRole}
	otherGrant := call("POST", otherPath+"/appRoleAssignedTo", assigner, otherAssignment, 201)
	if otherGrant["resourceId"] != otherID || otherGrant["principalId"] != info.Subject {
		t.Fatal("assignment identity mismatch")
	}
	if len(call("GET", incoming, reader, nil, 200)["value"].([]any)) != 0 {
		t.Fatal("unrelated grant visible on the enrolled principal")
	}
	login(403, nil)
	grant := call("POST", incoming, assigner, assignment, 201)["id"].(string)
	login(200, nil)
	login(403, func() { call("DELETE", incoming+"/"+grant, assigner, nil, 204) })
	// A once-valid session cannot authorize a new signature after revocation.
	slo := info.SignInURL + "/logout"
	request := saml.LogoutRequest{ID: "_directoryLogout", Version: "2.0", Destination: slo,
		IssueInstant: time.Now().UTC(), Issuer: &saml.Issuer{Value: sp.EntityID},
		NameID: signedIn.Subject.NameID, SessionIndex: &saml.SessionIndex{Value: signedIn.AuthnStatements[0].SessionIndex}}
	redirect, err := sp.RedirectLogoutRequestURL(&request, "return")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{http.StatusForbidden, http.StatusBadRequest} {
		logout, err := http.NewRequestWithContext(ctx, "GET", slo+"?"+redirect.RawQuery, nil)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(fetch(logout, want), []byte("SAMLResponse")) {
			t.Fatal("unexpected signed sign-out")
		}
	}
	const consent = "AppRoleAssignment.ReadWrite.All"
	for _, extra := range [][]string{
		{"--assignment-permission", consent},
		{"--tenant-id", reg.tenant},
		{"--tenant-id", reg.graphID, "--assignment-permission", consent},
		{"--tenant-id", reg.tenant, "--assignment-permission", "Application.ReadWrite.All"},
		{"--tenant-id", reg.tenant, "--assignment-permission", consent, "--assignment-permission", consent},
	} {
		dest := filepath.Join(parent, "refused.json")
		args := []string{"register-application", "--directory", dir, "--display-name", "No grant", "--permission", "Application.ReadWrite.All", "--output", dest}
		if runEntraGraph(ctx, append(args, extra...), io.Discard) == nil {
			t.Fatal("accepted invalid grant")
		}
		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			t.Fatal("unexpected registration output")
		}
	}
	_, consented := register("Scheduler", "Application.ReadWrite.All", "--tenant-id", reg.tenant, "--assignment-permission", consent)
	limited := consented()
	call("POST", principals+"/"+owner+"/appRoleAssignments", limited, map[string]string{"principalId": owner, "resourceId": reg.graphID, "appRoleId": "06b708a9-e830-4db3-a914-8e69da51d44f"}, 403)
	call("POST", incoming, writeToken(), assignment, 403)
	link := call("POST", incoming, limited, assignment, 201)["id"].(string)
	login(200, nil)
	call("DELETE", incoming+"/"+link, limited, nil, 204)
	// The explicit CLI operations use the operator's existing trust root.
	// Selecting an application alone must not restore a revoked grant.
	create := []string{"create-saml-application", "--directory", dir, "--tenant-id", reg.tenant, "--display-name", "Forecast"}
	var receipt bytes.Buffer
	var app struct{ TenantID, ApplicationObjectID, AppID, PrincipalID, AppRoleID string }
	if err := runEntraGraph(ctx, create, &receipt); err != nil || json.Unmarshal(receipt.Bytes(), &app) != nil || app.TenantID != reg.tenant || !graphRegisterID.MatchString(app.ApplicationObjectID) || !graphRegisterID.MatchString(app.AppID) || app.PrincipalID == id || app.AppRoleID == role {
		t.Fatal("unexpected creation receipt", err)
	}
	check := call("GET", principals+"/"+app.PrincipalID+"/appRoleAssignedTo", reader, nil, 200)
	if len(check["value"].([]any)) != 0 {
		t.Fatal("implicit assignment")
	}
	assign := []string{"assign-saml-user", "--directory", dir, "--tenant-id", reg.tenant, "--principal-id", id, "--app-role-id", role, "--subject", info.Subject}
	for index, want := range map[int]string{4: reg.graphID, 6: app.PrincipalID, 8: app.AppRoleID, 10: reg.tenant} {
		wrong := append([]string{}, assign...)
		wrong[index] = want
		if runEntraGraph(ctx, wrong, io.Discard) == nil {
			t.Fatal("accepted mismatched binding", index)
		}
	}
	login(403, nil)
	if err := runEntraGraph(ctx, assign, io.Discard); err != nil {
		t.Fatal(err)
	}
	if runEntraGraph(ctx, assign, io.Discard) == nil {
		t.Fatal("silently accepted duplicate grant")
	}
	login(200, nil)
	// All values come from this directory. The changed name demonstrates
	// that the policy is applied to the signed assertion, not just stored.
	_, policyToken := register("Catalog", "Application.ReadWrite.All", "--tenant-id", reg.tenant, "--policy-permission", "Policy.ReadWrite.ApplicationConfiguration")
	pt := policyToken()
	const policies = "/v1.0/policies/claimsMappingPolicies"
	const def = `{"ClaimsMappingPolicy":{"Version":1,"IncludeBasicClaimSet":"true","ClaimsSchema":[
 {"Source":"user","ID":"userprincipalname","SamlClaimType":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"},
 {"Source":"user","ID":"objectid","SamlClaimType":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/nameidentifier"},
 {"Source":"user","ID":"userprincipalname","SamlClaimType":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name"}]}}`
	data := map[string]any{"displayName": "Library", "definition": []string{def}, "isOrganizationDefault": false}
	call("POST", policies, limited, data, 403)
	policy := call("POST", policies, pt, data, 201)["id"].(string)
	refs := path + "/claimsMappingPolicies"
	linkPolicy := map[string]string{"@odata.id": "https://graph.microsoft.com" + policies + "/" + policy}
	call("POST", refs+"/$ref", pt, linkPolicy, 204)
	wantName = info.Email
	login(200, nil)
	wantName = "Synthetic user"
	login(200, func() { call("DELETE", refs+"/"+policy+"/$ref", pt, nil, 204) })
	call("POST", refs+"/$ref", pt, linkPolicy, 204)
	current := call("GET", incoming, limited, nil, 200)["value"].([]any)[0].(map[string]any)["id"].(string)
	login(403, func() { call("DELETE", incoming+"/"+current, limited, nil, 204) })
}

func directoryTestSP(t *testing.T, md *saml.EntityDescriptor) *saml.ServiceProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	acs, _ := url.Parse("https://127.0.0.1:17442/fixture/sp/acs")
	logout, _ := url.Parse("https://127.0.0.1:17442/fixture/sp/logout")
	return &saml.ServiceProvider{EntityID: "urn:example:synthetic:sp", AcsURL: *acs, SloURL: *logout, Key: key, Certificate: cert, IDPMetadata: md, SignatureMethod: dsig.RSASHA256SignatureMethod, AuthnNameIDFormat: saml.PersistentNameIDFormat}
}

// A resource without an explicit signing certificate must not start the
// standalone issuer or leave a partial workspace behind.
func TestDirectorySAMLRequiresSelection(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(parent, 0700) != nil {
		t.Fatal("private parent")
	}
	dir := filepath.Join(parent, "directory")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	lines := make(directoryEvents, 4)
	stopped := make(chan error, 1)
	go func() { stopped <- runEntraGraph(ctx, []string{"serve", "--directory", dir, "--saml"}, lines) }()
	select {
	case <-lines:
	case err := <-stopped:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal("timeout")
	}
	reg, err := openGraphRegistration(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.client.CloseIdleConnections()
	// Only --saml-applications starts the sign-in for every application.
	for _, name := range []string{"saml.json", "login-code"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Error("unexpected file", name, err)
		}
	}
	var result struct{ ServicePrincipal struct{ ID string } }
	if !reg.request(ctx, "POST", "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate", reg.admin, map[string]string{"displayName": "Survey"}, 201, &result) {
		t.Fatal("template")
	}
	name := dir + ".saml-principal"
	if os.WriteFile(name+".tmp", []byte(result.ServicePrincipal.ID+"\n"), 0600) != nil || os.Rename(name+".tmp", name) != nil {
		t.Fatal("handoff")
	}
	select {
	case err := <-stopped:
		if err == nil || !strings.Contains(err.Error(), "no active directory signing certificate") {
			t.Fatal("unexpected outcome", err)
		}
	case <-lines:
		t.Fatal("unexpected standalone issuer")
	case <-ctx.Done():
		t.Fatal("timeout")
	}
	for _, p := range []string{dir, dir + ".saml"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Error("workspace retained")
		}
	}
	if err := runEntraGraph(ctx, []string{"serve", "--directory", dir, "--saml"}, io.Discard); err == nil || !strings.Contains(err.Error(), "handoffs must be new") {
		t.Error("stale selector")
	}
}
