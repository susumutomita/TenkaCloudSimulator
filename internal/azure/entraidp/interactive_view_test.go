package entraidp

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
)

const localTestApplication = "https://127.0.0.1:19008"

// Whoever opens the form learns where the code is, and only the form tells it.
func TestTheFormNamesTheFileWithTheCode(t *testing.T) {
	var code string
	f, sp := interactiveOptionsFixture(t, func(s string) error { code = s; return nil }, InteractiveOptions{ApplicationOrigin: localTestApplication})
	form := func() string {
		_, target := signed(t, f, sp, "test-relay")
		return serve(f, incoming(t, http.MethodGet, target.String(), nil)).Body.String()
	}
	if page := form(); strings.Contains(page, "<code>cat ") {
		t.Error("the form names a file that nobody told")
	}
	f.ShowCodeFile("/runs/<it's>/login-code")
	if page := form(); !strings.Contains(page, `<code>cat &#39;/runs/&lt;it&#39;\&#39;&#39;s&gt;/login-code&#39;</code>`) || strings.Contains(page, code) {
		t.Error(page)
	}
	if page := serve(f, incoming(t, http.MethodGet, f.Public().SSOURL+"/settings", nil)).Body.String(); strings.Contains(page, "login-code") {
		t.Error("the settings name the file, too")
	}
}

func TestInteractiveSettingsMatchOnlyTheEnrolledPair(t *testing.T) {
	var code string
	f, sp := interactiveOptionsFixture(t, func(s string) error { code = s; return nil }, InteractiveOptions{ApplicationOrigin: localTestApplication})
	p := f.Public()
	endpoint := p.SSOURL + "/settings"
	_, target := signed(t, f, sp, "test-relay")
	login := serve(f, incoming(t, http.MethodGet, target.String(), nil))
	body := login.Body.String()
	if login.Code != 200 || !strings.Contains(body, endpoint) || !strings.Contains(body, "合成 Entra") ||
		!strings.Contains(body, "One-time synthetic login code") || strings.Contains(body, code) || strings.Contains(body, "test-relay") {
		t.Fatal("interactive login must identify the simulation and link to its settings without echoing a credential")
	}
	for _, text := range []string{"<title>Entra サインイン · " + localTestApplication + " · ", "接続先　<code>" + localTestApplication + "</code>", "最長 2 分間"} {
		if !strings.Contains(body, text) || strings.Contains(body, `role="alert"`) {
			t.Fatal("the form of the enrolled fixture changed", text)
		}
	}
	flow := hidden(t, body, "flow")
	w := serve(f, incoming(t, http.MethodGet, endpoint, nil))
	body = w.Body.String()
	if w.Code != 200 || len(w.Result().Cookies()) != 0 || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Referrer-Policy") != "no-referrer" || len(f.pending) != 1 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "form-action 'none'") ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "style-src 'nonce-") {
		t.Fatal("settings must be read-only, never cached and isolated from an active form")
	}
	for _, want := range []string{entity, acs, logoutACS, localTestApplication, p.SSOURL, p.MetadataURL, p.LogoutURL, fmt.Sprintf("%X", sha256.Sum256(p.SigningCertificateDER)), EmailClaimURI, tenantClaim, oidClaim} {
		if !strings.Contains(body, want) {
			t.Fatal("missing configured SAML setting")
		}
	}
	for _, unexpected := range []string{code, flow, p.ObjectID, p.Email(), NameClaimURI, "test-relay", "SAMLRequest", "<script", "<input", "<form", "SAMLResponse", "PRIVATE KEY"} {
		if strings.Contains(body, unexpected) {
			t.Fatal("settings exposed private sign-in data or active content")
		}
	}
	for _, req := range []*http.Request{incoming(t, http.MethodPost, endpoint, nil), incoming(t, http.MethodGet, endpoint+"?foo=1", nil)} {
		assertRefused(t, f, req, http.StatusBadRequest)
	}
	foreign := incoming(t, http.MethodGet, endpoint, nil)
	foreign.Header.Set("Origin", "https://127.0.0.1:18444")
	assertRefused(t, f, foreign, http.StatusForbidden)
	again := serve(f, incoming(t, http.MethodGet, target.String(), nil))
	if again.Code != 400 || !strings.Contains(again.Body.String(), localTestApplication+"/") || !strings.Contains(again.Body.String(), "やり直して") ||
		strings.Contains(again.Body.String(), code) || strings.Contains(again.Body.String(), flow) || again.Header().Get("Location") != "" || len(again.Result().Cookies()) != 0 {
		t.Fatal("a duplicate form must return a safe local retry page, never an automatic redirect")
	}
	f.Close()
	assertRefused(t, f, incoming(t, http.MethodGet, endpoint, nil), http.StatusGone)
	ordinary, _, _ := newLogoutFixture(t)
	assertRefused(t, ordinary, incoming(t, http.MethodGet, ordinary.Public().SSOURL+"/settings", nil), http.StatusNotFound)
}

func TestInteractiveSettingsLinkOnlyToEnrolledResources(t *testing.T) {
	for _, app := range []string{"", localTestApplication} {
		f, _ := interactiveOptionsFixture(t, func(string) error {
			t.Fatal("viewing settings must not start a sign-in")
			return nil
		}, InteractiveOptions{ApplicationOrigin: app})
		p := f.Public()
		w := serve(f, incoming(t, http.MethodGet, p.SSOURL+"/settings", nil))
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, `href="`+p.MetadataURL+`"`) || !strings.Contains(body, `download="entra-metadata.xml"`) {
			t.Fatal("missing metadata download for this tenant")
		}
		for _, section := range []string{"basic", "claims", "cert", "idp"} {
			if !strings.Contains(body, `href="#`+section+`"`) || !strings.Contains(body, `id="`+section+`"`) {
				t.Fatalf("missing settings navigation to %s", section)
			}
		}
		if app == "" {
			if strings.Contains(body, `href="#test"`) || strings.Contains(body, `target="_blank"`) {
				t.Fatal("cannot launch an application without a configured origin")
			}
		} else if !strings.Contains(body, `href="#test"`) || !strings.Contains(body, `id="test"`) ||
			!strings.Contains(body, `href="`+app+`/"`) || !strings.Contains(body, `rel="noopener noreferrer"`) {
			t.Fatal("missing link to the configured application")
		}
	}
}

func TestInteractiveRejectsNonApplicationOrigins(t *testing.T) {
	for _, value := range []string{"https://example.invalid", localTestApplication + "/home", origin, "https://localhost:18000", localTestApplication + "?next=other"} {
		if f, err := NewInteractiveWithOptions(Config{Origin: origin, ServiceProvider: ServiceProvider{LogoutACS: logoutACS}}, func(string) error { return nil }, InteractiveOptions{ApplicationOrigin: value}); f != nil || err == nil || !strings.Contains(err.Error(), "application") {
			t.Fatal("accepted a non-application URL")
		}
	}
}

func TestInteractiveParallelSignInsKeepTheirOwnSignedLogouts(t *testing.T) {
	var code string
	f, sp := interactiveOptionsFixture(t, func(s string) error { code = s; return nil }, InteractiveOptions{ParallelSignIns: true})
	login := func() *saml.Assertion {
		t.Helper()
		prev := code
		request, target := signed(t, f, sp, "repeat")
		ticket := beginLogin(t, f, target)
		if prev == code {
			t.Fatal("one-time code did not rotate")
		}
		if prev != "" {
			assertRefused(t, f, complete(t, f, ticket, prev), http.StatusBadRequest)
		}
		out := serve(f, complete(t, f, ticket, code))
		if out.Code != 200 {
			t.Fatal("could not complete independent sign-in")
		}
		post := incoming(t, http.MethodPost, acs, url.Values{"SAMLResponse": {hidden(t, out.Body.String(), "SAMLResponse")}})
		if err := post.ParseForm(); err != nil {
			t.Fatal(err)
		}
		post.URL, _ = url.Parse(acs)
		a, err := sp.ParseResponse(post, []string{request.ID})
		if err != nil || a.Subject.NameID.Value != f.Public().ObjectID {
			t.Fatal("assertion failed SP verification")
		}
		assertRefused(t, f, incoming(t, http.MethodGet, target.String(), nil), http.StatusBadRequest)
		return a
	}
	first, second := login(), login()
	one, two := localTestLogoutRequest(f, first), localTestLogoutRequest(f, second)
	if one.SessionIndex.Value == two.SessionIndex.Value {
		t.Fatal("sign-ins shared an index")
	}
	unrelated := one
	unrelated.SessionIndex = &saml.SessionIndex{Value: "_" + randomOpaque()}
	assertRefused(t, f, incoming(t, http.MethodGet, signedLogoutTarget(t, f, sp, unrelated, "no-match"), nil), http.StatusBadRequest)
	for _, req := range []saml.LogoutRequest{two, one} {
		target := signedLogoutTarget(t, f, sp, req, "valid")
		if serve(f, incoming(t, http.MethodGet, target, nil)).Code != 200 {
			t.Fatal("each verified session must allow one signed logout")
		}
		assertRefused(t, f, incoming(t, http.MethodGet, target, nil), http.StatusBadRequest)
	}
	if len(f.interactive.sessions) != 0 {
		t.Fatal("signed-out records remain")
	}
	for range maxInteractiveSessions {
		login()
	}
	_, next := signed(t, f, sp, "bounded")
	assertRefused(t, f, incoming(t, http.MethodGet, next.String(), nil), http.StatusBadRequest)
	for _, old := range f.interactive.sessions {
		old.until = time.Now().Add(-time.Second)
		break
	}
	login()
	if len(f.interactive.sessions) != maxInteractiveSessions {
		t.Fatal("expired session was not replaced within the limit")
	}
}

func TestInteractiveSettingsShowSignedProfileMapping(t *testing.T) {
	_, cert := temporarySP(t)
	cfg := Config{
		Origin: origin, IncludeName: true,
		ServiceProvider: ServiceProvider{EntityID: entity, ACS: acs, LogoutACS: logoutACS, SigningCertificateDER: cert.Raw},
	}
	f, err := NewInteractiveWithOptions(cfg, func(string) error { return nil }, InteractiveOptions{ApplicationOrigin: localTestApplication})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	w := serve(f, incoming(t, http.MethodGet, f.Public().SSOURL+"/settings", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `data-setting="name">`+NameClaimURI+`</code>`) {
		t.Fatal("the enrolled profile must show the display-name claim URI")
	}
}
