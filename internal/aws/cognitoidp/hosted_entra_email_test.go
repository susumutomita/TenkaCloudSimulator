package cognitoidp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

var entraEmailFormField = regexp.MustCompile(`name="(flow|SAMLResponse|RelayState)" value="([^"]+)"`)

// Both handlers, SQLite federation state, SAML pin and JWT signing are real.
// HTTP recorders model exact loopback request metadata; this is not a browser.
func hostedFirstPartyEntraEmail(t *testing.T, scopes string, mapping map[string]string, wantACS int) (jwt.MapClaims, string) {
	t.Helper()
	return hostedEntraSignIn(t, "Entra", scopes, mapping, wantACS, nil)
}

func hostedEntraSignIn(t *testing.T, provider, scopes string, mapping map[string]string, wantACS int, trigger PreTokenTrigger) (jwt.MapClaims, string) {
	t.Helper()
	return hostedDirectorySignIn(t, provider, scopes, mapping, wantACS, trigger, directoryLogin{})
}

type directoryLogin struct {
	exchange     func(*hostedBrowser, hostedLogin, string, string) *httptest.ResponseRecorder
	pin          []byte
	access       entraidp.DirectoryAccess
	beforeSubmit func()
	denied       bool
}

func hostedDirectorySignIn(t *testing.T, provider, scopes string, mapping map[string]string, wantACS int, trigger PreTokenTrigger, login directoryLogin) (jwt.MapClaims, string) {
	t.Helper()
	_, db := federationTestPool(t, filepath.Join(t.TempDir(), "entra-email.sqlite"))
	s, err := NewStoreWithLocalFederationConfig(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{"012345678901", "us-east-1"}
	p, err := s.create(t.Context(), scope, "first-party Entra email")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHostedBrowser(s, scope.Account, hostedFixtureOrigin)
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{"openid", "email"}
	includeName := mapping["name"] == entraidp.NameClaimURI
	if includeName {
		allowed = append(allowed, "profile")
		if strings.Contains(scopes, "files/read") {
			allowed = append(allowed, "files/read")
		}
	}
	if includeName || trigger != nil {
		if err := ConfigureLocalEntraProvider(handler, provider, allowed...); err != nil {
			t.Fatal(err)
		}
	}
	if trigger != nil {
		handler, err = WithPreTokenTrigger(handler, trigger)
		if err != nil {
			t.Fatal(err)
		}
	}
	b := handler.(*hostedBrowser)
	sp, err := b.ServiceProvider(t.Context(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	f, code, err := entraidp.New(entraidp.Config{Access: login.access, IncludeName: includeName, Origin: fixtureHostedIDP, ServiceProvider: entraidp.ServiceProvider{
		EntityID: sp.EntityID, ACS: sp.ACS, SigningCertificateDER: sp.SigningCertificateDER,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	public := f.Public()
	if login.access != nil && !bytes.Equal(public.SigningCertificateDER, login.pin) {
		t.Fatal("IdP did not enroll the selected Graph certificate")
	}
	idp := func(method, target string, values url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		u, err := url.Parse(target)
		if err != nil || hostedOrigin(u) != fixtureHostedIDP {
			t.Fatal("IdP request escaped the exact enrolled origin")
		}
		r := httptest.NewRequestWithContext(t.Context(), method, u.RequestURI(), strings.NewReader(values.Encode()))
		r.Host, r.RemoteAddr, r.TLS = u.Host, "127.0.0.1:18082", &tls.ConnectionState{}
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", fixtureHostedIDP)
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		if method == http.MethodPost && login.denied {
			if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "SAMLResponse") || w.Header().Get("Location") != "" {
				t.Fatal("unassigned user received an assertion or redirect", w.Code)
			}
			return w
		}
		if w.Code != http.StatusOK {
			t.Fatal("first-party IdP exact signed flow failed", w.Code)
		}
		return w
	}
	fields := func(w *httptest.ResponseRecorder, want ...string) url.Values {
		t.Helper()
		out := url.Values{}
		for _, m := range entraEmailFormField.FindAllStringSubmatch(w.Body.String(), -1) {
			out.Add(m[1], html.UnescapeString(m[2]))
		}
		if len(out) != len(want) {
			t.Fatal("unexpected IdP form shape")
		}
		for _, name := range want {
			if len(out[name]) != 1 {
				t.Fatal("missing or duplicate IdP form member", name)
			}
		}
		return out
	}
	pub := federationPublisherFor(t, s, scope, federationAllow)
	if _, err := pub.addProvider(t.Context(), p.ID, federationProviderInput{
		Name: provider, MetadataFile: idp(http.MethodGet, public.MetadataURL, nil, nil).Body.String(), Mapping: mapping,
	}); err != nil {
		t.Fatal("exact local SAML metadata and mapping refused", err)
	}
	client, err := pub.addClient(t.Context(), p.ID, federationClientInput{
		Name: "first-party local test client", Callbacks: []string{hostedFixtureCallback},
		Providers: []string{provider}, Scopes: allowed,
	})
	if err != nil {
		t.Fatal(err)
	}
	flow := hostedLogin{id: p.ID, client: client.ID, callback: hostedFixtureCallback, state: fixtureHostedState,
		verifier: strings.Repeat("v", 43)}
	challenge := sha256.Sum256([]byte(flow.verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {flow.client}, "redirect_uri": {flow.callback},
		"scope": {scopes}, "state": {flow.state}, "nonce": {fixtureHostedNonce},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
		"identity_provider": {provider}, "lang": {"ja"}}
	base := hostedPrefix + flow.id + "/"
	w := hostedServe(b, hostedFixtureRequest(http.MethodGet, base+hostedAuthorize+"?"+q.Encode(), nil))
	if w.Code != http.StatusFound || len(w.Result().Cookies()) != 1 {
		t.Fatal("registered scopes did not start the hosted SAML flow", w.Code)
	}
	flow.cookie = w.Result().Cookies()[0]
	signIn := idp(http.MethodGet, w.Header().Get("Location"), nil, nil)
	if len(signIn.Result().Cookies()) != 1 {
		t.Fatal("local Entra form missing its browser-bound cookie")
	}
	input := fields(signIn, "flow")
	input.Set("code", code)
	if login.beforeSubmit != nil {
		login.beforeSubmit()
	}
	signed := idp(http.MethodPost, public.SSOURL, input, signIn.Result().Cookies()[0])
	if login.denied {
		return nil, public.Email()
	}
	acs := hostedFixtureRequest(http.MethodPost, base+hostedACS, fields(signed, "SAMLResponse", "RelayState"))
	acs.Header.Set("Origin", fixtureHostedIDP)
	acs.AddCookie(flow.cookie)
	completion := hostedServe(b, acs)
	if wantACS != http.StatusOK {
		if completion.Code != wantACS || completion.Header().Get("Location") != "" ||
			strings.Contains(completion.Body.String(), "Continue to the application") {
			t.Fatal("missing required signed source did not fail closed", completion.Code)
		}
		return nil, public.Email()
	}
	callback, _ := assertHostedCompletion(t, flow, completion)
	if trigger != nil {
		wrong := flow
		wrong.verifier = strings.Repeat("w", 43)
		if hostedServe(b, hostedExchangeRequest(wrong, callback.Query().Get("code"), hostedOrigin(callback))).Code != http.StatusBadRequest {
			t.Fatal("triggered sign-in accepted a mismatched verifier")
		}
	}
	var token *httptest.ResponseRecorder
	if login.exchange != nil {
		token = login.exchange(b, flow, callback.Query().Get("code"), public.ObjectID)
	} else {
		token = hostedServe(b, hostedExchangeRequest(flow, callback.Query().Get("code"), hostedOrigin(callback)))
	}
	var pair struct {
		IDToken     string `json:"id_token"`
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	if token.Code != http.StatusOK || json.Unmarshal(token.Body.Bytes(), &pair) != nil || pair.Scope != scopes {
		t.Fatal("exact callback and PKCE did not yield scoped tokens", token.Code)
	}
	keys := hostedFixturePublicKeys(t, b, p.ID)
	parse := func(encoded string, extra ...jwt.ParserOption) jwt.MapClaims {
		t.Helper()
		opts := append([]jwt.ParserOption{jwt.WithIssuer(b.root(p.ID)), jwt.WithExpirationRequired(), jwt.WithValidMethods([]string{"RS256"})}, extra...)
		claims := jwt.MapClaims{}
		verified, err := jwt.ParseWithClaims(encoded, claims, func(token *jwt.Token) (any, error) {
			kid, _ := token.Header["kid"].(string)
			if key := keys[kid]; key != nil {
				return key, nil
			}
			return nil, errors.New("unexpected signing key")
		}, opts...)
		if err != nil || !verified.Valid {
			t.Fatal("consumer could not verify native JWT")
		}
		return claims
	}
	identity := parse(pair.IDToken, jwt.WithAudience(flow.client))
	access := parse(pair.AccessToken)
	links, ok := identity["identities"].([]any)
	if !ok || len(links) != 1 || access["identities"] != nil || access["custom:team"] != nil {
		t.Fatal("the federated link and optional override belong only in the signed ID token")
	}
	link, ok := links[0].(map[string]any)
	created, _ := link["dateCreated"].(string)
	millis, err := strconv.ParseInt(created, 10, 64)
	if !ok || err != nil || float64(millis/1000) != identity["auth_time"] ||
		link["userId"] != public.ObjectID || link["issuer"] != public.Issuer ||
		link["providerName"] != provider || link["providerType"] != "SAML" || link["primary"] != "true" {
		t.Fatal("federated link did not match the enrolled IdP and its signed persistent NameID")
	}
	if hostedServe(b, hostedExchangeRequest(flow, callback.Query().Get("code"), hostedOrigin(callback))).Code != http.StatusBadRequest {
		t.Fatal("authorization code was reusable")
	}
	sub, _ := identity["sub"].(string)
	if !hostedCanonicalNonce(sub) || sub == public.Email() || identity["token_use"] != "id" ||
		identity["nonce"] != fixtureHostedNonce || access["token_use"] != "access" ||
		access["sub"] != sub || access["client_id"] != flow.client || access["scope"] != scopes {
		t.Fatal("actual tokens did not preserve stable subject, audience or session binding")
	}
	for _, name := range []string{"email_verified", entraidp.EmailClaimURI, entraObjectIdentifier,
		"http://schemas.microsoft.com/identity/claims/tenantid"} {
		_, inID := identity[name]
		_, inAccess := access[name]
		if inID || inAccess {
			t.Fatal("unexpected raw identity or mailbox-verification claim")
		}
	}
	if _, exists := access["email"]; exists || access["name"] != nil {
		t.Fatal("email was disclosed in the access token")
	}
	return identity, public.Email()
}

func TestHostedEntraEmailMappingDoesNotInferCustomClaims(t *testing.T) {
	claims, email := hostedFirstPartyEntraEmail(t, "openid email", map[string]string{"email": entraidp.EmailClaimURI}, http.StatusOK)
	if claims["email"] != email {
		t.Fatal("expected the mapped email from the signed assertion")
	}
	for name := range claims {
		if strings.HasPrefix(name, "custom:") {
			t.Fatal("unmapped custom claim issued without a pre-token trigger")
		}
	}
}

func TestHostedNamedEntraPreTokenTriggerReceivesVerifiedLink(t *testing.T) {
	const provider = "team-entra"
	var received PreTokenEvent
	var calls int
	trigger := func(_ context.Context, event PreTokenEvent) (map[string]string, error) {
		calls++
		received = event
		return map[string]string{"custom:team": "training"}, nil
	}
	claims, email := hostedEntraSignIn(t, provider, "openid email", map[string]string{"email": entraidp.EmailClaimURI}, http.StatusOK, trigger)
	attrs := received.Request.Attributes
	var links []map[string]string
	if calls != 1 || received.Version != "1" || received.Source != "TokenGeneration_HostedAuth" ||
		received.Caller.Client != claims["aud"] || received.Region != "us-east-1" ||
		claims["iss"] != hostedFixtureOrigin+hostedPrefix+received.Pool || attrs["sub"] != claims["sub"] ||
		attrs["email"] != email || claims["custom:team"] != "training" ||
		json.Unmarshal([]byte(attrs["identities"]), &links) != nil || len(links) != 1 ||
		links[0]["providerName"] != provider || received.User != provider+"_"+links[0]["userId"] ||
		links[0]["userId"] != claims["identities"].([]any)[0].(map[string]any)["userId"] {
		t.Fatal("trigger did not run exactly once for the verified SAML link and successful PKCE exchange")
	}
}

func TestHostedFirstPartyEntraEmailIsExplicitlyScopedAndNotMailboxVerification(t *testing.T) {
	mapped := map[string]string{"email": entraidp.EmailClaimURI}
	member, memberEmail := hostedFirstPartyEntraEmail(t, "openid email", mapped, http.StatusOK)
	nonmember, nonmemberEmail := hostedFirstPartyEntraEmail(t, "openid email", mapped, http.StatusOK)
	// Each identity was actually authenticated under an independently enrolled
	// local fixture; the application applies the same one-address allowlist.
	allowlist := map[string]bool{memberEmail: true}
	memberClaim, memberOK := member["email"].(string)
	nonmemberClaim, nonmemberOK := nonmember["email"].(string)
	if !memberOK || !nonmemberOK || memberClaim != memberEmail || nonmemberClaim != nonmemberEmail ||
		!allowlist[memberClaim] || allowlist[nonmemberClaim] || member["sub"] == nonmember["sub"] {
		t.Fatal("authenticated local accounts must remain distinct at an exact allowlist")
	}
	t.Run("openid only does not disclose email", func(t *testing.T) {
		ordinary, _ := hostedFirstPartyEntraEmail(t, "openid", mapped, http.StatusOK)
		if _, exists := ordinary["email"]; exists {
			t.Fatal("signed IdP attribute escaped requested scope")
		}
	})
	t.Run("wrong source mapping still refused", func(t *testing.T) {
		hostedFirstPartyEntraEmail(t, "openid email", map[string]string{"email": "urn:fixture:unavailable"}, http.StatusBadRequest)
	})
	t.Run("no fabricated verification despite required mapping", func(t *testing.T) {
		hostedFirstPartyEntraEmail(t, "openid email", map[string]string{
			"email": entraidp.EmailClaimURI, "email_verified": "email_verified",
		}, http.StatusBadRequest)
	})
}

func TestHostedEntraExplicitResourceScope(t *testing.T) {
	mapping := map[string]string{"email": entraidp.EmailClaimURI, "name": entraidp.NameClaimURI}
	claims, _ := hostedEntraSignIn(t, "team-entra", "openid email profile files/read", mapping, http.StatusOK, nil)
	if claims["name"] != "Synthetic user" || claims["scope"] != nil {
		t.Fatal("unexpected identity or access claims")
	}
}

func TestHostedResourceScopeRequiresLaunchGrant(t *testing.T) {
	var store Store
	scopes := []string{"openid", "email", "files/read"}
	if store.acceptsFederationScopes(scopes) {
		t.Fatal("resource scope allowed by default")
	}
	browser := &hostedBrowser{store: &store}
	if err := ConfigureLocalEntraProvider(browser, "Entra", scopes...); err != nil {
		t.Fatal(err)
	}
	if !store.acceptsFederationScopes(scopes) {
		t.Fatal("registered resource scope missing")
	}
	scopes[2] = "files/write"
	if store.acceptsFederationScopes(scopes) || store.acceptsFederationScopes([]string{"openid", "profile"}) ||
		ConfigureLocalEntraProvider(browser, "Entra", scopes...) == nil {
		t.Fatal("launch scope allowlist changed")
	}
}

func TestHostedEntraProfileWithTrigger(t *testing.T) {
	mapping := map[string]string{"email": entraidp.EmailClaimURI, "name": entraidp.NameClaimURI}
	trigger := func(_ context.Context, _ PreTokenEvent) (map[string]string, error) {
		return map[string]string{"custom:team": "training"}, nil
	}
	claims, _ := hostedEntraSignIn(t, "team-entra", "openid email profile", mapping, http.StatusOK, trigger)
	if claims["name"] != "Synthetic user" || claims["custom:team"] != "training" {
		t.Fatal("profile and trigger claims missing")
	}
}
