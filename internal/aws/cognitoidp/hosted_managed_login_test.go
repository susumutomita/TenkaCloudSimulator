package cognitoidp

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestHostedManagedProviderSelection(t *testing.T) {
	b, pub, _, pool, client := newHostedFixture(t, hostedFederationUpdateProvider(t, "Entra"), hostedFederationUpdateProvider(t, "Keycloak"))
	root := hostedPrefix + pool + "/"
	q := url.Values{
		"response_type": {"code"}, "client_id": {client}, "redirect_uri": {hostedFixtureCallback},
		"scope": {"openid email"}, "state": {"check-<state>&data"}, "lang": {"ja"},
		"code_challenge": {hostedDigest(strings.Repeat("q", 43))}, "code_challenge_method": {"S256"},
	}
	get := func(h http.Handler, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, hostedFixtureRequest(http.MethodGet, path, nil))
		return w
	}
	start := root + hostedAuthorize + "?" + q.Encode()
	requireNoHostedResult(t, get(b, start))
	if get(b, root+"login?"+q.Encode()).Code != 404 {
		t.Fatal("direct-only listener exposed login")
	}
	ui, err := WithManagedLogin(b)
	if err != nil {
		t.Fatal(err)
	}
	w := get(ui, start)
	login := w.Header().Get("Location")
	if w.Code != 302 || login != root+"login?"+q.Encode() || len(w.Result().Cookies()) != 0 {
		t.Fatal("missing local login redirect", w.Code)
	}
	w = get(ui, login)
	if w.Code != 200 || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") != hostedBrowserCSP || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), "<state>") || !strings.Contains(w.Body.String(), "サインイン") {
		t.Fatal("login response", w.Code)
	}
	links := func(w *httptest.ResponseRecorder) map[string]string {
		choices := map[string]string{}
		for _, a := range regexp.MustCompile(`href="([^"]+)"`).FindAllStringSubmatch(w.Body.String(), -1) {
			path := html.UnescapeString(a[1])
			u, err := url.ParseRequestURI(path)
			if err != nil || u.Path != root+hostedAuthorize || u.Host != "" || u.IsAbs() {
				t.Fatal("nonlocal selection")
			}
			p := u.Query()
			name := p.Get("identity_provider")
			p.Del("identity_provider")
			if name == "" || choices[name] != "" || p.Encode() != q.Encode() {
				t.Fatal("selection changed requested grant")
			}
			choices[name] = path
		}
		return choices
	}
	choices := links(w)
	if len(choices) != 2 || choices["Keycloak"] == "" || choices["Entra"] == "" {
		t.Fatal("client choices missing")
	}
	if _, err := pub.updateClient(t.Context(), pool, client, federationClientInput{Name: "limited fixture", Callbacks: []string{hostedFixtureCallback}, Providers: []string{"Keycloak"}, Scopes: []string{"openid", "email"}}); err != nil {
		t.Fatal(err)
	}
	requireNoHostedResult(t, get(ui, choices["Entra"]))
	current := links(get(ui, login))
	if len(current) != 1 || current["Keycloak"] == "" {
		t.Fatal("detached provider was visible")
	}
	selected := get(ui, current["Keycloak"])
	loc, err := url.Parse(selected.Header().Get("Location"))
	if err != nil || selected.Code != 302 || loc.Query().Get("SAMLRequest") == "" || loc.Query().Get("Signature") == "" || len(selected.Result().Cookies()) != 1 {
		t.Fatal("did not enter signed login")
	}
	for key, vals := range map[string][]string{"state": {"x", "y"}, "client_id": {"unregistered"}, "scope": {"openid email admin"}, "redirect_uri": {"https://127.0.0.1:18448/cb"}, "code_challenge_method": {"plain"}, "identity_provider": {""}, "idp_identifier": {"other"}} {
		old := q[key]
		q[key] = vals
		for _, op := range []string{hostedAuthorize, "login"} {
			requireNoHostedResult(t, get(ui, root+op+"?"+q.Encode()))
		}
		if old == nil {
			q.Del(key)
		} else {
			q[key] = old
		}
	}
	requireNoHostedResult(t, get(ui, login+"&identity_provider=Keycloak"))
	for _, path := range []string{start, login} {
		r := hostedFixtureRequest(http.MethodGet, path, nil)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		w := httptest.NewRecorder()
		ui.ServeHTTP(w, r)
		requireNoHostedResult(t, w)
	}
}
