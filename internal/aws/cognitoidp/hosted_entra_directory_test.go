package cognitoidp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entragraph"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The Graph client uses loopback TLS. The existing hosted harness drives
// signed browser requests through the actual IdP and Cognito handlers.
func TestHostedAssignedDirectorySAML(t *testing.T) {
	file := filepath.Join(t.TempDir(), "directory.sqlite")
	var d *entragraph.Directory
	var operator string
	var server *httptest.Server
	var db *core.Store
	open := func() {
		var err error
		db, err = core.New(file)
		if err != nil {
			t.Fatal(err)
		}
		d, operator, err = entragraph.Open(db.Database())
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		server = httptest.NewTLSServer(d)
	}
	closeDirectory := func() {
		server.Close()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	open()
	defer closeDirectory()
	call := func(method, path, auth string, body any, status int) map[string]any {
		t.Helper()
		var data []byte
		media := "application/json"
		if form, ok := body.(url.Values); ok {
			data = []byte(form.Encode())
			media = "application/x-www-form-urlencoded"
		} else if body != nil {
			var err error
			data, err = json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
		}
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		if body != nil {
			req.Header.Set("Content-Type", media)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatal(method, resp.StatusCode)
		}
		var result map[string]any
		if status != 204 && json.NewDecoder(resp.Body).Decode(&result) != nil {
			t.Fatal("invalid Graph response")
		}
		return result
	}
	const principal = "/v1.0/servicePrincipals"
	const apps = "/v1.0/applications"
	register := func() string {
		client := call("POST", apps, operator, map[string]string{"displayName": "Provisioner"}, 201)
		owner := call("POST", principal, operator, map[string]any{"appId": client["appId"]}, 201)["id"].(string)
		for _, permission := range []string{"1bfefb4e-e0b5-418b-a88f-73c46d2cc8e9", "06b708a9-e830-4db3-a914-8e69da51d44f"} {
			call("POST", principal+"/"+owner+"/appRoleAssignments", operator, map[string]string{"principalId": owner, "resourceId": d.GraphID, "appRoleId": permission}, 201)
		}
		credential := call("POST", apps+"/"+client["id"].(string)+"/addPassword", operator, map[string]any{"passwordCredential": map[string]string{"displayName": "Test"}}, 200)
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {"https://graph.microsoft.com/.default"}, "client_id": {client["appId"].(string)}, "client_secret": {credential["secretText"].(string)}}
		return call("POST", "/"+d.TenantID+"/oauth2/v2.0/token", "", form, 200)["access_token"].(string)
	}
	token := register()
	created := call("POST", "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate", token, map[string]string{"displayName": "Museum guide"}, 201)
	sp := created["servicePrincipal"].(map[string]any)
	spID := sp["id"].(string)
	path := principal + "/" + spID
	call("PATCH", path, token, map[string]any{"preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true}, 204)
	access, err := d.BindSAML(spID)
	if err != nil {
		t.Fatal(err)
	}
	tenant, user := access.Subject()
	issue := func() []byte {
		t.Helper()
		const projection = "?$select=preferredTokenSigningKeyThumbprint,keyCredentials"
		empty := call("GET", path+projection, token, nil, 200)
		if empty["preferredTokenSigningKeyThumbprint"] != nil || len(empty["keyCredentials"].([]any)) != 0 {
			t.Fatal("unexpected ambient signing key")
		}
		if _, _, err := access.SigningCertificate(); err == nil {
			t.Fatal("accepted missing selection")
		}
		cert := call("POST", path+"/addTokenSigningCertificate", token, map[string]string{"displayName": "CN=Museum guide", "endDateTime": time.Now().UTC().AddDate(3, 0, 0).Format("2006-01-02T15:04:05.000Z")}, 200)
		if _, _, err := access.SigningCertificate(); err == nil {
			t.Fatal("implicit signing key selection")
		}
		call("PATCH", path, token, map[string]any{"preferredTokenSigningKeyThumbprint": cert["thumbprint"]}, 204)
		view := call("GET", path+projection, token, nil, 200)
		credentials := view["keyCredentials"].([]any)
		if view["preferredTokenSigningKeyThumbprint"] != cert["thumbprint"] || len(credentials) != 2 {
			t.Fatal("bad selection readback")
		}
		der, err := base64.StdEncoding.DecodeString(cert["key"].(string))
		if err != nil || len(der) == 0 {
			t.Fatal("invalid public certificate")
		}
		return der
	}
	pin := issue()
	check := func(denied bool, before func()) {
		t.Helper()
		claims, email := hostedDirectorySignIn(t, "Entra", "openid email", map[string]string{"email": entraidp.EmailClaimURI}, 200, nil, directoryLogin{access: access, beforeSubmit: before, denied: denied, pin: pin})
		if !strings.HasSuffix(email, "@"+entraclaims.SyntheticDomain(tenant)) || !strings.Contains(email, user) || (!denied && claims["email"] != email) || (denied && claims != nil) {
			t.Fatal("directory identity mismatch")
		}
	}
	check(true, nil)
	incoming := path + "/appRoleAssignedTo"
	role := sp["appRoles"].([]any)[0].(map[string]any)["id"]
	assignment := call("POST", incoming, token, map[string]any{"principalId": user, "resourceId": spID, "appRoleId": role}, 201)["id"].(string)
	closeDirectory()
	open()
	access, err = d.BindSAML(spID)
	if err != nil {
		t.Fatal(err)
	}
	token = register()
	previous := pin
	pin = issue()
	if bytes.Equal(previous, pin) {
		t.Fatal("prior generation signing authority restored")
	}
	check(false, nil)
	check(true, func() { call("DELETE", incoming+"/"+assignment, operator, nil, 204) })
}
