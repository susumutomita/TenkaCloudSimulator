package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLocalSAMLSetupExactResaveThroughProtectedRelyingParty(t *testing.T) {
	testLocalSAMLSetupExactResaveProtected(t, nil, false)
}

func TestLocalSAMLSetupRealSingleLogout(t *testing.T) {
	testLocalSAMLSetupExactResaveProtected(t, nil, true)
}

func testLocalSAMLSetupExactResaveProtected(t *testing.T, chromium *localSAMLSetupChromium, logoutEnabled bool) {
	t.Helper()
	deadline := 38 * time.Second
	if chromium != nil {
		deadline = 105 * time.Second
	}
	ctx, cancel := context.WithTimeout(t.Context(), deadline)
	defer cancel()
	rpListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal("could not reserve the isolated relying-party endpoint", err)
	}
	rp := &localSSOListener{Listener: rpListener}
	t.Cleanup(func() {
		if err := rp.close(); err != nil {
			t.Error("relying-party fixture did not close")
		}
	})
	var root string
	if chromium == nil {
		root = localSAMLSetupTestRoot(t)
	} else {
		root = localSAMLSetupChromiumTestRoot(t)
	}
	callback := rp.origin() + "/callback"
	args := localSAMLSetupTestArgs(root, callback)
	logoutURL := ""
	if logoutEnabled {
		logoutURL = rp.origin() + "/signed-out"
		args = append(args, "--logout-url", logoutURL)
	}
	secret := localSSOEntropy()
	if err := os.WriteFile(args[1], []byte(secret), 0600); err != nil {
		t.Fatal("could not provision private fixture authority")
	}
	ready, done := make(chan string, 1), make(chan error, 1)
	argv := append([]string{localSAMLSetupCommand}, args...)
	if chromium == nil {
		go func() { done <- run(ctx, argv, localSSODescriptorWriter{ready}) }()
	} else {
		chromium.startSimulator(t, ctx, root, argv, ready, done)
	}
	wait := func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error("managed SAML fixture shutdown failed", err)
			}
		case <-time.After(8 * time.Second):
			t.Error("managed SAML fixture did not stop")
		}
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			wait()
		}
	})
	var setup localSAMLSetupReady
	var readiness string
	select {
	case line := <-ready:
		readiness = line
		if chromium != nil {
			// Standalone output is a single known public frame, not diagnostic
			// text or an extensible channel for fixture credentials.
			decoder := json.NewDecoder(strings.NewReader(line))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&setup) != nil || decoder.Decode(&struct{}{}) != io.EOF {
				t.Fatal("standalone readiness was not one known public descriptor")
			}
		}
		if json.Unmarshal([]byte(line), &setup) != nil || setup.Provider != "Entra" || setup.CallbackURL != callback || setup.LogoutURL != logoutURL ||
			!localSSOPoolID.MatchString(setup.UserPoolID) || !localSSOClientID.MatchString(setup.ClientID) {
			t.Fatal("launcher did not confirm the isolated managed setup")
		}
	case err := <-done:
		stopped = true
		t.Fatal("launcher stopped before readiness", err)
	case <-ctx.Done():
		t.Fatal("launcher did not become ready")
	}
	launcherCA, err := os.ReadFile(filepath.Join(args[3], "local-ca.pem"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(launcherCA) {
		t.Fatal("launcher CA must be explicitly trusted")
	}
	rpCA, _, leaves, err := localSSOTLS(1, time.Now())
	if err != nil || !roots.AppendCertsFromPEM(rpCA) {
		t.Fatal("could not establish a separate relying-party trust root")
	}
	rawCode, err := os.ReadFile(filepath.Join(args[3], "login-code"))
	loginCode := strings.TrimSpace(string(rawCode))
	if err != nil || !localSSOOpaque(loginCode) || loginCode == secret {
		t.Fatal("synthetic identity did not use distinct one-time authority")
	}
	if chromium != nil && (strings.Contains(readiness, secret) || strings.Contains(readiness, loginCode) ||
		strings.Contains(readiness, root)) {
		t.Fatal("standalone readiness included private fixture details")
	}
	cognitoURL, cognitoErr := url.Parse(setup.Issuer)
	idpURL, idpErr := url.Parse(setup.EntraMetadataURL)
	if cognitoErr != nil || idpErr != nil || cognitoURL.Scheme != "https" || idpURL.Scheme != "https" ||
		cognitoURL.Host == idpURL.Host || cognitoURL.Host == rp.Addr().String() || idpURL.Host == rp.Addr().String() {
		t.Fatal("invalid separate runtime origins")
	}
	idpOrigin := "https://" + idpURL.Host
	browser := localSAMLSetupNativeClient(t, roots, setup.Issuer, setup.EntraMetadataURL, rp.origin())
	browser.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal("could not isolate browser cookies")
	}
	call := func(method, address string, values url.Values, origin string, status int) (string, http.Header) {
		t.Helper()
		return localSAMLSetupAcceptanceHTTP(t, ctx, browser, method, address, values, origin, status)
	}
	requireDormant := func() {
		t.Helper()
		q := url.Values{
			"response_type": {"code"}, "client_id": {setup.ClientID}, "redirect_uri": {callback},
			"scope": {"openid"}, "state": {localSSOEntropy()}, "nonce": {localSSOEntropy()},
			"code_challenge": {localSSOEntropy()}, "code_challenge_method": {"S256"}, "identity_provider": {setup.Provider},
		}
		_, h := call(http.MethodGet, setup.Issuer+"/oauth2/authorize?"+q.Encode(), nil, "", http.StatusBadRequest)
		if h.Get("Location") != "" || h.Get("Set-Cookie") != "" {
			t.Fatal("dormant client obtained an authorization redirect or pending session")
		}
	}
	management := localSAMLSetupNativeClient(t, roots, setup.ManagementURL, setup.EntraMetadataURL)
	callNative := func(op string, input any, status int, errorType string) []byte {
		t.Helper()
		code, h, body := localSAMLSetupNativeRequest(t, ctx, management, setup.ManagementURL, secret, op, input, "")
		if code != status || h.Get("X-Amzn-ErrorType") != errorType {
			t.Fatalf("%s returned %d/%s, want %d/%s", op, code, h.Get("X-Amzn-ErrorType"), status, errorType)
		}
		return body
	}
	initialSelector := map[string]any{"UserPoolId": setup.UserPoolID, "ClientId": setup.ClientID}
	clientReply := func(op string, input any, want localSAMLSetupClient) localSAMLSetupClient {
		t.Helper()
		return localSAMLSetupWitnessRequireClient(t, op, callNative(op, input, 200, ""), want)
	}
	saved := clientReply("DescribeUserPoolClient", initialSelector, localSAMLSetupWitnessDormant(setup))
	providerSelector := map[string]any{"UserPoolId": setup.UserPoolID, "ProviderName": setup.Provider}
	callNative("DescribeIdentityProvider", providerSelector, 400, "ResourceNotFoundException")
	requireDormant()
	inline, err := localSSOGet(ctx, management, setup.EntraMetadataURL)
	if err != nil || len(inline) == 0 {
		t.Fatal("the actual owned Entra metadata was unavailable")
	}
	details := map[string]string{"MetadataFile": string(inline), "IDPInit": "false"}
	if logoutEnabled {
		details["IDPSignout"] = "true"
	}
	profile := map[string]any{"UserPoolId": setup.UserPoolID, "ProviderName": setup.Provider,
		"AttributeMapping": setup.AttributeMapping, "ProviderDetails": details, "ProviderType": "SAML"}
	created := callNative("CreateIdentityProvider", profile, 200, "")
	if described := callNative("DescribeIdentityProvider", providerSelector, 200, ""); !bytes.Equal(described, created) {
		t.Fatal("a real native provider save did not read back")
	}
	var provider struct {
		IdentityProvider struct {
			ProviderName    string
			ProviderDetails map[string]string
		}
	}
	if json.Unmarshal(created, &provider) != nil || provider.IdentityProvider.ProviderName != setup.Provider ||
		provider.IdentityProvider.ProviderDetails["IDPInit"] != "false" {
		t.Fatal("the operator save did not select the exact SP-initiated fixture")
	}
	authnEndpoint, err := url.Parse(provider.IdentityProvider.ProviderDetails["SSORedirectBindingURI"])
	if err != nil || authnEndpoint.Scheme+"://"+authnEndpoint.Host != idpOrigin || !strings.HasSuffix(authnEndpoint.Path, "/saml2") {
		t.Fatal("the stored native provider did not point to the actual local Entra sign-in")
	}
	var signoutEndpoint *url.URL
	if logoutEnabled {
		details := provider.IdentityProvider.ProviderDetails
		var err error
		signoutEndpoint, err = url.Parse(details["SLORedirectBindingURI"])
		if err != nil || details["IDPSignout"] != "true" || signoutEndpoint.Scheme+"://"+signoutEndpoint.Host != idpOrigin ||
			signoutEndpoint.Path != authnEndpoint.Path+"/logout" {
			t.Fatal("signed startup profile did not publish the Entra sign-out binding")
		}
	}
	requireDormant()
	delete(profile, "ProviderType")
	if chromium == nil {
		// Keep the existing native authority regression in its own ordinary
		// test. The Chromium witness uses only the genuine signed operator.
		for _, refusal := range []struct{ secret, origin string }{{"", ""}, {loginCode, ""}, {secret, rp.origin()}} {
			status, _, _ := localSAMLSetupNativeRequest(t, ctx, management, setup.ManagementURL, refusal.secret, "UpdateIdentityProvider", profile, refusal.origin)
			if status != http.StatusForbidden {
				t.Fatal("the new operation admitted non-management authority")
			}
		}
	}
	for _, name := range []string{"Keycloak", setup.Provider} {
		if resaved := callNative("UpdateIdentityProvider", profile, 200, ""); !bytes.Equal(resaved, created) {
			t.Fatal("authorized identical provider resave changed its projection")
		}
		clientReply("DescribeUserPoolClient", initialSelector, saved)
		attach := map[string]any{"UserPoolId": setup.UserPoolID, "ClientId": setup.ClientID, "ClientName": saved.Name,
			"AllowedOAuthFlowsUserPoolClient": saved.OAuth, "AllowedOAuthFlows": saved.Flows,
			"AllowedOAuthScopes": saved.Scopes, "CallbackURLs": saved.Callbacks, "SupportedIdentityProviders": []string{name}}
		if logoutEnabled {
			attach["LogoutURLs"] = saved.LogoutURLs
		}
		if name != setup.Provider {
			callNative("UpdateUserPoolClient", attach, 400, "ResourceNotFoundException")
			continue
		}
		attached := saved
		attached.Providers = []string{setup.Provider}
		clientReply("UpdateUserPoolClient", attach, attached)
		clientReply("DescribeUserPoolClient", initialSelector, attached)
	}

	// The existing sample callback performs the actual PKCE exchange and
	// verifies RS256/issuer/audience/nonce against the served JWKS. Only this
	// test's independent relying party adds a short-lived protected page.
	tokenClient := localSAMLSetupNativeClient(t, roots, setup.Issuer)
	sample := newLocalSSORelyingParty(tokenClient, setup.Issuer, setup.ClientID, rp.origin())
	const proofCookie = "synthetic-protected-rp"
	testSession := localSSOEntropy()
	rp.serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/protected":
			w.Header().Set("Cache-Control", "no-store")
			cookies := r.CookiesNamed(proofCookie)
			if r.Method != http.MethodGet || r.TLS == nil || r.Host != rp.Addr().String() || r.URL.RawQuery != "" ||
				len(cookies) != 1 || subtle.ConstantTimeCompare([]byte(cookies[0].Value), []byte(testSession)) != 1 {
				http.Error(w, "Sign-in required.", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, "Protected synthetic fixture")
		case "/signed-out":
			if !logoutEnabled || r.Method != http.MethodGet || r.Host != rp.Addr().String() || r.URL.RawQuery != "" ||
				r.URL.RawPath != "" || r.TLS == nil {
				http.NotFound(w, r)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: proofCookie, Path: "/protected", Secure: true,
				HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
			_, _ = io.WriteString(w, "Signed out of the synthetic app")
		case "/callback":
			rec := httptest.NewRecorder()
			sample.ServeHTTP(rec, r)
			for key, values := range rec.Header() {
				w.Header()[key] = slices.Clone(values)
			}
			if rec.Code == http.StatusOK && bytes.Contains(rec.Body.Bytes(), []byte("Local sign-in verified")) {
				lifetime := 20
				if logoutEnabled {
					lifetime = 120 // The scoped test proves logout, not cookie expiry.
				}
				http.SetCookie(w, &http.Cookie{Name: proofCookie, Value: testSession, Path: "/protected", MaxAge: lifetime,
					HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		default:
			sample.ServeHTTP(w, r)
		}
	}), leaves[0])
	if chromium == nil {
		localSAMLSetupProtectedHTTP(t, ctx, call, roots, rp.origin(), cognitoURL, authnEndpoint, loginCode)
		if logoutEnabled {
			localSAMLSetupLogoutHTTP(t, call, rp.origin(), cognitoURL, signoutEndpoint, setup.ClientID)
			t.Log("actual local signed native IDPSignout and SAML logout from the attached app passed")
		}
	} else {
		chromium.exercise(t, ctx, root, rpCA, setup, authnEndpoint.String(), rp.origin(), signoutEndpoint)
	}

	wait()
	stopped = true
	if _, err := os.Stat(args[3]); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("managed fixture state was not cleaned after sign-in")
	}
	if preserved, err := os.ReadFile(args[1]); err != nil || string(preserved) != secret {
		t.Fatal("shutdown did not preserve the caller-owned token file")
	}
	if chromium != nil {
		chromium.requireReleased(t, setup.ManagementURL, setup.Issuer, setup.EntraMetadataURL)
		t.Log("standalone managed SAML: clean compiled revision, signed create and resave, same-client native readback, actual Chromium protected-app proof and graceful cleanup")
	} else {
		t.Log("native managed SAML: create and exact resave, retry after refused attachment, same-client attach, real Entra + ACS + PKCE/JWKS + protected HTTPS relying party, one-use and cleanup passed")
	}
}

func localSAMLSetupProtectedHTTP(t *testing.T, ctx context.Context,
	call func(string, string, url.Values, string, int) (string, http.Header), roots *x509.CertPool,
	rpOrigin string, cognitoURL, authnEndpoint *url.URL, loginCode string,
) {
	t.Helper()
	cognitoOrigin, idpOrigin := "https://"+cognitoURL.Host, "https://"+authnEndpoint.Host
	checkedTarget := func(raw, origin, path string) string {
		t.Helper()
		u, err := url.Parse(html.UnescapeString(raw))
		if err != nil || u.User != nil || u.Scheme+"://"+u.Host != origin || u.Fragment != "" || u.RawPath != "" ||
			u.Path != path {
			t.Fatal("native authorization returned an unexpected target")
		}
		return u.String()
	}

	call(http.MethodGet, rpOrigin+"/protected", nil, "", http.StatusUnauthorized)
	_, hdr := call(http.MethodGet, rpOrigin+"/start", nil, "", http.StatusSeeOther)
	authorize := checkedTarget(hdr.Get("Location"), cognitoOrigin, cognitoURL.Path+"/oauth2/authorize")
	_, hdr = call(http.MethodGet, authorize, nil, "", http.StatusFound)
	signIn := checkedTarget(hdr.Get("Location"), idpOrigin, authnEndpoint.Path)
	body, _ := call(http.MethodGet, signIn, nil, "", http.StatusOK)
	form := checkedTarget(localSAMLSetupMarkup(t, body, localSSOTestForm), idpOrigin, authnEndpoint.Path)
	login := localSAMLSetupFormFields(t, body, "flow")
	login.Set("code", loginCode)
	body, _ = call(http.MethodPost, form, login, idpOrigin, http.StatusOK)
	consume := checkedTarget(localSAMLSetupMarkup(t, body, localSSOTestForm), cognitoOrigin, cognitoURL.Path+"/saml2/idpresponse")
	body, _ = call(http.MethodPost, consume, localSAMLSetupFormFields(t, body, "SAMLResponse", "RelayState"), idpOrigin, http.StatusOK)
	next := checkedTarget(localSAMLSetupMarkup(t, body, localSSOTestContinue), rpOrigin, "/callback")
	body, _ = call(http.MethodGet, next, nil, "", http.StatusOK)
	if !strings.Contains(body, "Local sign-in verified") {
		t.Fatal("the relying party did not confirm the actual signed token")
	}
	body, _ = call(http.MethodGet, rpOrigin+"/protected", nil, "", http.StatusOK)
	if body != "Protected synthetic fixture" {
		t.Fatal("the verified same client could not open the protected relying party")
	}
	call(http.MethodGet, next, nil, "", http.StatusBadRequest) // One-use callback.
	unbound := localSAMLSetupNativeClient(t, roots, rpOrigin)
	localSAMLSetupAcceptanceHTTP(t, ctx, unbound, http.MethodGet, rpOrigin+"/protected", nil, "", http.StatusUnauthorized)
}

func localSAMLSetupLogoutHTTP(t *testing.T, call func(string, string, url.Values, string, int) (string, http.Header),
	rpOrigin string, issuer, entra *url.URL, client string,
) {
	t.Helper()
	target := func(raw, origin, path string) string {
		u, err := url.Parse(html.UnescapeString(raw))
		if err != nil || u.User != nil || u.Scheme+"://"+u.Host != origin || u.Path != path || u.Fragment != "" || u.RawPath != "" {
			t.Fatal("the bounded SAML logout flow returned an unexpected destination")
		}
		return u.String()
	}
	q := url.Values{"client_id": {client}, "logout_uri": {rpOrigin + "/signed-out"}}
	start := issuer.String() + "/logout?" + q.Encode()
	_, hdr := call(http.MethodGet, start, nil, "", http.StatusFound)
	entraOrigin, issuerOrigin := "https://"+entra.Host, "https://"+issuer.Host
	destination := target(hdr.Get("Location"), entraOrigin, entra.Path)
	body, _ := call(http.MethodGet, destination, nil, "", http.StatusOK)
	consume := target(localSAMLSetupMarkup(t, body, localSSOTestForm), issuerOrigin, issuer.Path+"/saml2/logout")
	body, _ = call(http.MethodPost, consume, localSAMLSetupFormFields(t, body, "SAMLResponse", "RelayState"), entraOrigin, http.StatusOK)
	finish := target(localSAMLSetupMarkup(t, body, localSSOTestContinue), rpOrigin, "/signed-out")
	call(http.MethodGet, finish, nil, "", http.StatusOK)
	call(http.MethodGet, rpOrigin+"/protected", nil, "", http.StatusUnauthorized)
	call(http.MethodGet, start, nil, "", http.StatusBadRequest) // The managed session is no longer active.
}

func localSAMLSetupAcceptanceHTTP(t *testing.T, ctx context.Context, client *http.Client, method, address string, values url.Values, origin string, status int) (string, http.Header) {
	t.Helper()
	var payload io.Reader
	if values != nil {
		payload = strings.NewReader(values.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, address, payload)
	if err != nil {
		t.Fatal("could not construct local HTTPS request")
	}
	if values != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("strict local HTTPS %s %s failed", method, req.URL.Path)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, (256<<10)+1))
	if err != nil || len(raw) > 256<<10 || res.StatusCode != status {
		t.Fatalf("local HTTPS %s %s returned %d, want %d", method, req.URL.Path, res.StatusCode, status)
	}
	return string(raw), res.Header
}

func localSAMLSetupMarkup(t *testing.T, body string, pattern *regexp.Regexp) string {
	t.Helper()
	match := pattern.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatal("expected signed-flow form or continuation link was absent")
	}
	return match[1]
}

func localSAMLSetupFormFields(t *testing.T, body string, fields ...string) url.Values {
	t.Helper()
	values := make(url.Values)
	for _, match := range localSSOTestInput.FindAllStringSubmatch(body, -1) {
		values.Add(match[1], html.UnescapeString(match[2]))
	}
	if len(values) != len(fields) {
		t.Fatal("signed flow presented unexpected form fields")
	}
	for _, field := range fields {
		if len(values[field]) != 1 || values.Get(field) == "" {
			t.Fatal("signed flow omitted or repeated a required form field")
		}
	}
	return values
}
