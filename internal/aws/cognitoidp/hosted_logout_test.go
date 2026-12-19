package cognitoidp

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
)

func TestHostedFullLogoutSuccess(t *testing.T) {
	complete := saml.StatusCode{Value: saml.StatusSuccess}
	if !hostedFullLogoutSuccess(complete) {
		t.Fatal("plain Success did not report full logout")
	}
	complete.StatusCode = &saml.StatusCode{Value: "urn:oasis:names:tc:SAML:2.0:status:PartialLogout"}
	if hostedFullLogoutSuccess(complete) {
		t.Fatal("PartialLogout reported full logout")
	}
}

func TestHostedLogoutBindingAdmitsOnlyTheSignedInApplicationOrigin(t *testing.T) {
	now := time.Now().UTC()
	metadata := withFixtureLogoutMetadata(hostedFederationUpdateProvider(t, "Entra").MetadataFile,
		fixtureSAMLLogoutBinding(federationSAMLRedirect, fixtureSignedSLO))
	v, err := compileFederationProvider(federationProviderInput{Name: "Entra", MetadataFile: metadata, SignoutEnabled: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse(hostedFixtureOrigin)
	if err != nil {
		t.Fatal(err)
	}
	b := &hostedBrowser{origin: origin}
	const here = "https://127.0.0.1:18447"
	const there = "https://127.0.0.1:18448"
	client := federationClient{ID: "fixture", federationClientInput: federationClientInput{
		Name: "shared synthetic client", Callbacks: []string{here + "/callback", there + "/callback"},
		Providers: []string{"Entra"}, Scopes: []string{"openid"}, LogoutURLs: []string{here + "/signed-out", there + "/signed-out", here + "/"},
	}}
	if !client.federationClientInput.valid() {
		t.Fatal("each configured sign-out URL must correspond to an enrolled callback origin")
	}
	cfg := federationConfig{Providers: []federationProvider{v}, Clients: []federationClient{client}}
	scope, pool := Scope{"012345678901", "us-east-1"}, "us-east-1_fixture"
	session := hostedSAMLSession{Client: client.ID, Provider: v.Name, Trust: hostedIdentityNamespace(scope, pool, v), AppOrigin: here, Until: now.Add(time.Minute)}
	if _, _, err := b.logoutBinding(cfg, session, scope, pool, here+"/", now); err != nil {
		t.Fatal("registered root not accepted", err)
	}
	for _, path := range []string{here, here + "//", here + "/?next=other", there + "/"} {
		if _, _, err := b.logoutBinding(cfg, session, scope, pool, path, now); !errors.Is(err, errInvalid) {
			t.Fatal("accepted an unregistered root variant")
		}
	}
	registered, endpoint, err := b.logoutBinding(cfg, session, scope, pool, here+"/signed-out", now)
	if err != nil || endpoint == nil || endpoint.String() != fixtureSignedSLO || registered.Name != v.Name {
		t.Fatal("login origin did not retain its signed logout binding", err)
	}
	_, endpoint, err = b.logoutBinding(cfg, session, scope, pool, there+"/signed-out", now)
	if !errors.Is(err, errInvalid) || endpoint != nil {
		t.Fatal("an independently enrolled app's origin is not this browser session's return", err)
	}
}

func TestHostedLogoutSessionLifetimesAndCapacity(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	scope, pool := Scope{"012345678901", "us-east-1"}, "us-east-1_fixture"
	origin, _ := url.Parse(hostedFixtureOrigin)
	b := &hostedBrowser{origin: origin}
	provider := federationProvider{Name: "Entra", SignoutURL: fixtureSignedSLO}
	const callback = "https://127.0.0.1:18447/callback"
	profile := federationClient{ID: "fixture", federationClientInput: federationClientInput{LogoutURLs: []string{"https://127.0.0.1:18447/signed-out"}}}
	p := hostedPending{Client: profile.ID, Provider: provider.Name, Redirect: callback}
	cfg := federationConfig{Clients: []federationClient{profile}}
	expires := now.Add(2 * time.Minute)
	a := &saml.Assertion{Subject: &saml.Subject{NameID: &saml.NameID{Value: "user"}},
		AuthnStatements: []saml.AuthnStatement{{SessionIndex: "session", SessionNotOnOrAfter: &expires}}}
	var st hostedState
	if key, deadline, err := b.startSession(&st, federationConfig{}, provider, p, a, scope, pool, now); err != nil || key != "" || !deadline.IsZero() || st.Sessions != nil {
		t.Fatal("nonparticipating client acquired a logout session", err)
	}
	for _, ttl := range []time.Duration{2 * time.Minute, 30 * time.Minute} {
		expires = now.Add(ttl)
		key, deadline, err := b.startSession(&st, cfg, provider, p, a, scope, pool, now)
		if err != nil || !hostedCanonicalNonce(key) || deadline != now.Add(min(ttl, hostedSessionTTL)) {
			t.Fatal("session deadline did not respect the smaller IdP and fixture lifetime", err)
		}
		s := st.Sessions[hostedDigest(key)]
		if s.SessionIndex != "session" || s.AppOrigin != "https://127.0.0.1:18447" || s.Until != deadline {
			t.Fatal("session did not retain required assertion and application binding")
		}
	}
	expired := now.Add(-time.Second)
	a.AuthnStatements[0].SessionNotOnOrAfter = &expired
	if _, _, err := b.startSession(&st, cfg, provider, p, a, scope, pool, now); !errors.Is(err, errInvalid) {
		t.Fatal("an expired IdP session was admitted", err)
	}
	a.AuthnStatements[0].SessionNotOnOrAfter = &expires
	badCallback := p
	badCallback.Redirect = "https://localhost:18447/callback"
	if _, _, err := b.startSession(&st, cfg, provider, badCallback, a, scope, pool, now); !errors.Is(err, errInvalid) {
		t.Fatal("non-local callback was retained", err)
	}
	for len(st.Sessions) < hostedSessionLimit {
		st.Sessions[hostedRandom()] = hostedSAMLSession{Until: now.Add(time.Minute)}
	}
	if _, _, err := b.startSession(&st, cfg, provider, p, a, scope, pool, now); !errors.Is(err, errFederationLimit) {
		t.Fatal("logout-session capacity was not enforced", err)
	}
}

func TestHostedLogoutStateRetiresExpiredAndDetachedTransactions(t *testing.T) {
	now := time.Now().UTC()
	st := hostedState{
		Sessions: map[string]hostedSAMLSession{"active": {Until: now.Add(time.Minute)}, "elapsed": {Until: now}},
		Logouts: map[string]hostedPendingLogout{
			"kept": {Session: "active", Until: now.Add(time.Minute)}, "elapsed": {Session: "active", Until: now},
			"detached": {Session: "missing", Until: now.Add(time.Minute)}, "expired-session": {Session: "elapsed", Until: now.Add(time.Minute)},
		},
	}
	st.clean(now)
	if len(st.Sessions) != 1 || len(st.Logouts) != 1 || st.Logouts["kept"].Session != "active" {
		t.Fatal("cleanup must retain only an unexpired transaction with a live hosted session")
	}
}

func TestHostedManagedLogoutWithoutBrowserState(t *testing.T) {
	b, _, scope, id, client := newHostedFixture(t)
	r := hostedFixtureRequest(http.MethodGet, hostedPrefix+id+"/"+hostedLogoutStart, nil)
	r.URL.RawQuery = url.Values{"client_id": {client}, "logout_uri": {fixtureLogoutLanding}}.Encode()
	w := httptest.NewRecorder()
	if err := b.logout(w, r, scope, id); !errors.Is(err, errInvalid) || w.Header().Get("Location") != "" {
		t.Fatal("logout started without a browser session", err)
	}
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if err := b.logout(w, r, scope, id); !errors.Is(err, errInvalid) {
		t.Fatal("cross-site logout initiation not refused", err)
	}
	r.Header.Del("Sec-Fetch-Site")
	r.AddCookie(&http.Cookie{Name: hostedSessionCookieName(id), Value: hostedRandom()})
	if err := b.logout(w, r, scope, id); !errors.Is(err, errInvalid) || w.Header().Get("Location") != "" {
		t.Fatal("logout started without a current session row", err)
	}
	post := hostedFixtureRequest(http.MethodPost, hostedPrefix+id+"/"+hostedLogoutACS,
		url.Values{"SAMLResponse": {strings.Repeat("a", 3)}, "RelayState": {hostedRandom()}})
	post.AddCookie(&http.Cookie{Name: hostedSessionCookieName(id), Value: hostedRandom()})
	post.Header.Set("Origin", "https://127.0.0.1:18081")
	if err := b.logoutACS(httptest.NewRecorder(), post, scope, id); !errors.Is(err, errInvalid) {
		t.Fatal("a POST without a pending browser transaction reached completion", err)
	}
}
