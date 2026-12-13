package entraidp

import (
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
)

func interactiveTestFixture(t *testing.T, publish func(string) error) (*Fixture, *saml.ServiceProvider) {
	t.Helper()
	return interactiveOptionsFixture(t, publish, InteractiveOptions{})
}

func interactiveOptionsFixture(t *testing.T, publish func(string) error, options InteractiveOptions) (*Fixture, *saml.ServiceProvider) {
	t.Helper()
	key, cert := temporarySP(t)
	cfg := Config{Origin: origin, ServiceProvider: ServiceProvider{EntityID: entity, ACS: acs, LogoutACS: logoutACS, SigningCertificateDER: cert.Raw}}
	f, err := NewInteractiveWithOptions(cfg, publish, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	p := f.Public()
	resp := serve(f, incoming(t, http.MethodGet, p.MetadataURL, nil))
	var md saml.EntityDescriptor
	if resp.Code != http.StatusOK || xml.Unmarshal(resp.Body.Bytes(), &md) != nil || time.Until(md.ValidUntil) < 7*time.Hour {
		t.Fatal("interactive metadata did not cover the development run")
	}
	a, _ := url.Parse(acs)
	l, _ := url.Parse(logoutACS)
	return f, &saml.ServiceProvider{Key: key, Certificate: cert, EntityID: entity, AcsURL: *a, SloURL: *l, IDPMetadata: &md, SignatureMethod: dsig.RSASHA256SignatureMethod, AuthnNameIDFormat: saml.PersistentNameIDFormat}
}

func TestInteractiveSignInAndSignedLogoutTwice(t *testing.T) {
	var code, prior, session string
	f, sp := interactiveTestFixture(t, func(next string) error { code = next; return nil })
	initial := f.Public()
	for range 2 {
		request, target := signed(t, f, sp, "interactive-login")
		ticket := beginLogin(t, f, target)
		if !canonicalOpaque(code) || code == prior {
			t.Fatal("a fresh private code is required")
		}
		if prior != "" && serve(f, complete(t, f, ticket, prior)).Code != http.StatusBadRequest {
			t.Fatal("previous code accepted")
		}
		out := serve(f, complete(t, f, ticket, code))
		if out.Code != http.StatusOK {
			t.Fatal("sign-in did not issue a signed response")
		}
		post := incoming(t, http.MethodPost, acs, url.Values{"SAMLResponse": {hidden(t, out.Body.String(), "SAMLResponse")}})
		if err := post.ParseForm(); err != nil {
			t.Fatal(err)
		}
		post.URL, _ = url.Parse(acs)
		assertion, err := sp.ParseResponse(post, []string{request.ID})
		if err != nil || assertion.Subject.NameID.Value != initial.ObjectID || len(assertion.AuthnStatements) != 1 || assertion.AuthnStatements[0].SessionIndex == session {
			t.Fatal("expected same identity and a new verified session")
		}
		session = assertion.AuthnStatements[0].SessionIndex
		_, other := signed(t, f, sp, "other")
		if serve(f, incoming(t, http.MethodGet, other.String(), nil)).Code != http.StatusBadRequest {
			t.Fatal("active session must be signed out first")
		}
		logout := signedLogoutTarget(t, f, sp, localTestLogoutRequest(f, assertion), "interactive-logout")
		if serve(f, incoming(t, http.MethodGet, logout, nil)).Code != http.StatusOK {
			t.Fatal("signed logout was refused")
		}
		if serve(f, incoming(t, http.MethodGet, target.String(), nil)).Code != http.StatusBadRequest {
			t.Fatal("consumed sign-in request was accepted twice")
		}
		prior = code
	}
}

func TestInteractiveRequiresLogoutAndPrivatePublication(t *testing.T) {
	if _, err := NewInteractive(Config{}, nil); err == nil {
		t.Fatal("missing enrollment accepted")
	}
	f, sp := interactiveTestFixture(t, func(string) error { return errors.New("not published") })
	_, target := signed(t, f, sp, "publish-failure")
	if out := serve(f, incoming(t, http.MethodGet, target.String(), nil)); out.Code != http.StatusBadRequest || len(f.pending) != 0 {
		t.Fatal("a login was offered without publishing a code")
	}
	f.Close()
	if f.interactive != nil || len(f.pending) != 0 {
		t.Fatal("closed fixture retained interactive authority")
	}
}

func TestInteractiveExpiredSessionAndInterruptedForm(t *testing.T) {
	var code string
	f, sp := interactiveTestFixture(t, func(next string) error { code = next; return nil })
	f.logoutSession = &logoutSession{until: time.Now().Add(-time.Second)}
	_, first := signed(t, f, sp, "expired")
	old := beginLogin(t, f, first)
	previous := code
	_, next := signed(t, f, sp, "fresh")
	current := beginLogin(t, f, next)
	if previous == code || serve(f, complete(t, f, old, previous)).Code != http.StatusBadRequest {
		t.Fatal("an abandoned form remained usable")
	}
	if serve(f, complete(t, f, current, code)).Code != http.StatusOK {
		t.Fatal("fresh sign-in unavailable after expiry")
	}
}

func TestOrdinaryFixtureRemainsSingleUseAfterLogout(t *testing.T) {
	f, code, sp := newLogoutFixture(t)
	a := signInForLogout(t, f, code, sp)
	logout := signedLogoutTarget(t, f, sp, localTestLogoutRequest(f, a), "one-shot")
	if serve(f, incoming(t, http.MethodGet, logout, nil)).Code != http.StatusOK {
		t.Fatal("ordinary logout was refused")
	}
	_, next := signed(t, f, sp, "another-login")
	if serve(f, incoming(t, http.MethodGet, next.String(), nil)).Code != http.StatusBadRequest {
		t.Fatal("ordinary fixture offered a second login")
	}
}
