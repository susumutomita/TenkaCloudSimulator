package entraidp

import (
	"encoding/xml"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
)

const logoutACS = "https://127.0.0.1:17442/fixture/sp/logout"

func newLogoutFixture(t *testing.T) (*Fixture, string, *saml.ServiceProvider) {
	t.Helper()
	key, cert := temporarySP(t)
	f, code, err := New(Config{Origin: origin, ServiceProvider: ServiceProvider{
		EntityID: entity, ACS: acs, SigningCertificateDER: cert.Raw, LogoutACS: logoutACS,
	}})
	if err != nil {
		t.Fatal("could not configure the exact logout fixture", err)
	}
	t.Cleanup(f.Close)
	p := f.Public()
	out := serve(f, incoming(t, http.MethodGet, p.MetadataURL, nil))
	var md saml.EntityDescriptor
	if out.Code != http.StatusOK || xml.Unmarshal(out.Body.Bytes(), &md) != nil || len(md.IDPSSODescriptors) != 1 {
		t.Fatal("could not read exact fixture registration")
	}
	endpoints := md.IDPSSODescriptors[0].SingleLogoutServices
	if len(endpoints) != 1 || endpoints[0].Location != p.SSOURL+"/logout" || endpoints[0].Location != p.LogoutURL ||
		endpoints[0].Binding != saml.HTTPRedirectBinding || endpoints[0].ResponseLocation != "" || strings.Contains(out.Body.String(), logoutACS) {
		t.Fatal("unexpected logout registration surface")
	}
	a, _ := url.Parse(acs)
	l, _ := url.Parse(logoutACS)
	return f, code, &saml.ServiceProvider{Key: key, Certificate: cert, EntityID: entity, AcsURL: *a, SloURL: *l,
		IDPMetadata: &md, SignatureMethod: dsig.RSASHA256SignatureMethod, AuthnNameIDFormat: saml.PersistentNameIDFormat}
}

func signInForLogout(t *testing.T, f *Fixture, code string, sp *saml.ServiceProvider) *saml.Assertion {
	t.Helper()
	request, target := signed(t, f, sp, "synthetic-login-relay")
	ticket := beginLogin(t, f, target)
	out := serve(f, complete(t, f, ticket, code))
	if out.Code != http.StatusOK {
		t.Fatal("real signed test sign-in did not issue a response", out.Code)
	}
	post := incoming(t, http.MethodPost, acs, url.Values{"SAMLResponse": {hidden(t, out.Body.String(), "SAMLResponse")}})
	if err := post.ParseForm(); err != nil {
		t.Fatal("could not parse the synthetic sign-in response form")
	}
	post.URL, _ = url.Parse(acs)
	a, err := sp.ParseResponse(post, []string{request.ID})
	if err != nil || a.Subject == nil || a.Subject.NameID == nil || len(a.AuthnStatements) != 1 ||
		a.Conditions == nil || len(a.Subject.SubjectConfirmations) != 1 || a.Subject.SubjectConfirmations[0].SubjectConfirmationData == nil {
		t.Fatal("the approved relying party did not verify the signed synthetic assertion")
	}
	s := a.AuthnStatements[0]
	if s.SessionNotOnOrAfter == nil || !s.SessionNotOnOrAfter.After(a.Conditions.NotOnOrAfter) ||
		s.SessionNotOnOrAfter.After(s.AuthnInstant.Add(logoutSessionLife)) || a.Conditions.NotOnOrAfter.After(s.AuthnInstant.Add(assertionLife)) ||
		a.Subject.SubjectConfirmations[0].SubjectConfirmationData.NotOnOrAfter.After(s.AuthnInstant.Add(assertionLife)) {
		t.Fatal("synthetic session lifetime must not extend assertion or recipient validity")
	}
	return a
}

func localTestLogoutRequest(f *Fixture, a *saml.Assertion) saml.LogoutRequest {
	nameID := *a.Subject.NameID
	return saml.LogoutRequest{ID: "_" + randomOpaque(), Version: "2.0", Destination: f.Public().LogoutURL,
		IssueInstant: time.Now().UTC(), Issuer: &saml.Issuer{Value: entity}, NameID: &nameID,
		SessionIndex: &saml.SessionIndex{Value: a.AuthnStatements[0].SessionIndex}}
}

func signedLogoutTarget(t *testing.T, f *Fixture, sp *saml.ServiceProvider, req saml.LogoutRequest, relay string) string {
	t.Helper()
	target, err := sp.RedirectLogoutRequestURL(&req, relay)
	if err != nil {
		t.Fatal("could not sign the local logout fixture request", err)
	}
	return f.Public().LogoutURL + "?" + target.RawQuery
}

func TestLocalSAMLLogoutOptInAndExactCallback(t *testing.T) {
	_, pin := temporarySP(t)
	for _, candidate := range []string{acs, origin + "/logout", "https://127.0.0.1:17445/logout", "https://localhost:17442/logout",
		"http://127.0.0.1:17442/logout", "https://127.0.0.1:17442/logout?return=other", "https://127.0.0.1:17442/logout#other"} {
		if f, _, err := New(Config{Origin: origin, ServiceProvider: ServiceProvider{
			EntityID: entity, ACS: acs, SigningCertificateDER: pin.Raw, LogoutACS: candidate,
		}}); err == nil {
			f.Close()
			t.Fatal("accepted a logout callback outside the exact local ACS path scope")
		}
	}
	f, _, _ := newSPFixture(t)
	p := f.Public()
	metadata := serve(f, incoming(t, http.MethodGet, p.MetadataURL, nil))
	if p.LogoutURL != "" || metadata.Code != http.StatusOK || strings.Contains(metadata.Body.String(), "SingleLogoutService") ||
		serve(f, incoming(t, http.MethodGet, p.SSOURL+"/logout", nil)).Code != http.StatusNotFound {
		t.Fatal("default login fixture announced or opened a logout route")
	}
}

func TestLocalSAMLLogoutSignedRoundTrip(t *testing.T) {
	f, code, sp := newLogoutFixture(t)
	const relay = "synthetic-logout&relay"
	a := signInForLogout(t, f, code, sp)
	req := localTestLogoutRequest(f, a)
	target := signedLogoutTarget(t, f, sp, req, relay)
	wrongRequestMethod := serve(f, incoming(t, http.MethodPost, f.Public().LogoutURL, nil))
	if wrongRequestMethod.Code != http.StatusMethodNotAllowed {
		t.Fatal("the synthetic broker should only accept signed Redirect initiation")
	}
	out := serve(f, incoming(t, http.MethodGet, target, nil))
	if out.Code != http.StatusOK || out.Header().Get("Location") != "" || out.Header().Get("Cache-Control") != "no-store" ||
		out.Header().Get("Referrer-Policy") != "origin" || !strings.Contains(out.Header().Get("Content-Security-Policy"), "form-action https://127.0.0.1:17442") ||
		!strings.Contains(out.Body.String(), `method="post" action="`+logoutACS+`"`) || strings.Contains(out.Body.String(), code) ||
		hidden(t, out.Body.String(), "RelayState") != relay {
		t.Fatal("logout did not return a private form to the one approved SP callback", out.Code)
	}
	post := incoming(t, http.MethodPost, logoutACS, url.Values{"SAMLResponse": {hidden(t, out.Body.String(), "SAMLResponse")}, "RelayState": {relay}})
	post.URL, _ = url.Parse(logoutACS)
	response, err := sp.ParseLogoutResponse(post, []string{req.ID})
	if err != nil || response.Issuer == nil || response.Issuer.Value != f.Public().Issuer || response.InResponseTo != req.ID ||
		response.Destination != logoutACS || response.Status.StatusCode.Value != saml.StatusSuccess {
		t.Fatal("independent SP verification of the pinned signed logout response failed")
	}
	if out := serve(f, incoming(t, http.MethodGet, target, nil)); out.Code != http.StatusBadRequest || strings.Contains(out.Body.String(), "SAMLResponse") {
		t.Fatal("a repeated logout issued another response")
	}
}

func TestLocalSAMLLogoutRejectsOtherRequestsWithoutConsumingSession(t *testing.T) {
	f, code, sp := newLogoutFixture(t)
	const relay = "fixture-logout"
	noSession := saml.LogoutRequest{ID: "_" + randomOpaque(), Version: "2.0", Destination: f.Public().LogoutURL, IssueInstant: time.Now().UTC(),
		Issuer: &saml.Issuer{Value: entity}, NameID: &saml.NameID{Value: f.Public().ObjectID, Format: string(saml.PersistentNameIDFormat),
			NameQualifier: f.Public().Issuer, SPNameQualifier: entity}, SessionIndex: &saml.SessionIndex{Value: "_" + randomOpaque()}}
	if out := serve(f, incoming(t, http.MethodGet, signedLogoutTarget(t, f, sp, noSession, relay), nil)); out.Code != http.StatusBadRequest {
		t.Fatal("signed logout without a previously issued session was admitted")
	}
	a := signInForLogout(t, f, code, sp)
	request := localTestLogoutRequest(f, a)
	for _, tc := range []struct {
		name   string
		change func(*saml.LogoutRequest)
	}{
		{"wrong session", func(q *saml.LogoutRequest) { q.SessionIndex = &saml.SessionIndex{Value: "_" + randomOpaque()} }},
		{"absent session", func(q *saml.LogoutRequest) { q.SessionIndex = nil }},
		{"multiple sessions", func(q *saml.LogoutRequest) { q.AdditionalSessionIndexes = []saml.SessionIndex{*q.SessionIndex} }},
		{"wrong qualifier", func(q *saml.LogoutRequest) {
			n := *q.NameID
			n.SPNameQualifier = "urn:example:another-local-app"
			q.NameID = &n
		}},
		{"wrong destination", func(q *saml.LogoutRequest) { q.Destination = f.Public().SSOURL }},
		{"stale issue instant", func(q *saml.LogoutRequest) { q.IssueInstant = time.Now().UTC().Add(-3 * time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := request
			tc.change(&copy)
			out := serve(f, incoming(t, http.MethodGet, signedLogoutTarget(t, f, sp, copy, relay), nil))
			if out.Code != http.StatusBadRequest || strings.Contains(out.Body.String(), "SAMLResponse") {
				t.Fatal("request outside the saved session contract was admitted")
			}
		})
	}
	foreignKey, foreignCert := temporarySP(t)
	foreign := &saml.ServiceProvider{Key: foreignKey, Certificate: foreignCert, EntityID: entity,
		IDPMetadata: sp.IDPMetadata, SignatureMethod: dsig.RSASHA256SignatureMethod}
	for _, target := range []string{
		request.Redirect(relay).String(),
		signedLogoutTarget(t, f, sp, request, ""),
		signedLogoutTarget(t, f, foreign, request, relay),
	} {
		if out := serve(f, incoming(t, http.MethodGet, target, nil)); out.Code != http.StatusBadRequest {
			t.Fatal("unsigned, uncorrelated or foreign-pin request was admitted")
		}
	}
	if out := serve(f, incoming(t, http.MethodGet, signedLogoutTarget(t, f, sp, request, relay), nil)); out.Code != http.StatusOK {
		t.Fatal("a refused request consumed the current legitimate session", out.Code)
	}
}

func TestLocalSAMLLogoutOneConcurrentSuccessAndExpiry(t *testing.T) {
	t.Run("concurrent", func(t *testing.T) {
		f, code, sp := newLogoutFixture(t)
		a := signInForLogout(t, f, code, sp)
		status := make(chan int, 2)
		for range 2 {
			r := incoming(t, http.MethodGet, signedLogoutTarget(t, f, sp, localTestLogoutRequest(f, a), "fixture-logout"), nil)
			go func() { status <- serve(f, r).Code }()
		}
		first, second := <-status, <-status
		if !(first == http.StatusOK && second == http.StatusBadRequest || first == http.StatusBadRequest && second == http.StatusOK) {
			t.Fatal("current fixture session did not produce exactly one logout response", first, second)
		}
	})
	t.Run("expiry", func(t *testing.T) {
		f, code, sp := newLogoutFixture(t)
		a := signInForLogout(t, f, code, sp)
		f.mu.Lock()
		f.logoutSession.until = time.Now().Add(-time.Second)
		f.mu.Unlock()
		target := signedLogoutTarget(t, f, sp, localTestLogoutRequest(f, a), "fixture-logout")
		if out := serve(f, incoming(t, http.MethodGet, target, nil)); out.Code != http.StatusBadRequest {
			t.Fatal("an already expired session returned a logout response")
		}
		f.Close()
		if f.logoutSession != nil || serve(f, incoming(t, http.MethodGet, target, nil)).Code != http.StatusGone {
			t.Fatal("fixture teardown did not clear the synthetic session")
		}
	})
}
