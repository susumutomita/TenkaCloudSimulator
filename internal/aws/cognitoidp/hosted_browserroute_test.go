package cognitoidp

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/browserroute"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

const (
	viewer    = "https://127.0.0.1:18447"
	booksPool = "books.auth.us-east-1.amazoncognito.com"
	booksAPI  = "books123.execute-api.us-east-1.amazonaws.com"
)

// A protected resource for the component test. Trust only the configured pool,
// its published keys and client. Membership uses the signed directory subject.
func readingRoom(t *testing.T, b *hostedBrowser, flow hostedLogin, member, tenant string) http.Handler {
	keys := hostedFixturePublicKeys(t, b, flow.id)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.WriteHeader(401)
			return
		}
		claims := jwt.MapClaims{}
		token, err := jwt.ParseWithClaims(raw, claims, func(tok *jwt.Token) (any, error) {
			kid, _ := tok.Header["kid"].(string)
			if keys[kid] == nil {
				return nil, errors.New("unknown key")
			}
			return keys[kid], nil
		}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithExpirationRequired(), jwt.WithIssuer(b.root(flow.id)))
		if err != nil || !token.Valid {
			w.WriteHeader(401)
			return
		}
		const prefix = "/_aws/execute-api/books123/v1/"
		if claims["token_use"] == "access" && claims["client_id"] == flow.client && r.URL.Path == prefix+"profile" && r.Method == "GET" {
			json.NewEncoder(w).Encode(claims["sub"])
			return
		}
		identities, _ := claims["identities"].([]any)
		if claims["token_use"] != "id" || claims["aud"] != flow.client || len(identities) != 1 {
			w.WriteHeader(403)
			return
		}
		link, _ := identities[0].(map[string]any)
		if link["userId"] != member || r.URL.Path != prefix+tenant+"/loans" {
			w.WriteHeader(403)
			return
		}
		switch r.Method {
		case "GET":
			json.NewEncoder(w).Encode([]string{"book"})
		case "POST":
			var loan struct{ Book string }
			if json.NewDecoder(r.Body).Decode(&loan) != nil || loan.Book != "atlas" {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(201)
		default:
			w.WriteHeader(405)
		}
	})
}

// Only the path adapter substitutes for the unavailable delegated runtime.
// The signed SAML response, PKCE exchange, JWTs and verification are real.
func TestBrowserRouteFederatedClient(t *testing.T) {
	for _, tc := range []struct{ tenant, other string }{{"north", "south"}, {"south", "north"}} {
		t.Run(tc.tenant, func(t *testing.T) {
			exerciseViewer(t, tc.tenant, tc.other)
		})
	}
}

func exerciseViewer(t *testing.T, tenant, other string) {
	exchange := func(b *hostedBrowser, flow hostedLogin, code, member string) *httptest.ResponseRecorder {
		api := readingRoom(t, b, flow, member, tenant)
		var tokenCalls, apiCalls atomic.Int32
		upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/books/oauth2/token" {
				tokenCalls.Add(1)
				r.Host = b.origin.Host
				r.URL.Path = hostedPrefix + flow.id + "/" + hostedToken
				r.RequestURI = r.URL.RequestURI()
				b.ServeHTTP(w, r)
				return
			}
			apiCalls.Add(1)
			api.ServeHTTP(w, r)
		}))
		defer upstream.Close()
		h := browserroute.Handler{
			Pools: map[string]string{booksPool: flow.id}, Receipts: new(browserroute.Receipts),
			Host: upstream.Listener.Addr().String(), Transport: upstream.Client().Transport.(*http.Transport), ResponseLimit: 16 << 20,
			Origins: map[string]string{"127.0.0.1:18447": "viewer1", "127.0.0.1:18000": "viewer2"},
			Domains: map[string]string{booksPool: "books"}, APIs: map[string]string{booksAPI: "books123"},
		}
		send := func(host string, r *http.Request) *httptest.ResponseRecorder {
			r.Host = host
			r.TLS = &tls.ConnectionState{ServerName: host}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w
		}
		redeem := func(c, v string) *httptest.ResponseRecorder {
			form := url.Values{"grant_type": {"authorization_code"}, "client_id": {flow.client}, "code": {c}, "redirect_uri": {flow.callback}, "code_verifier": {v}}
			r := hostedFixtureRequest("POST", "/oauth2/token", form)
			r.Header.Set("Origin", viewer)
			before := tokenCalls.Load()
			w := send(booksPool, r)
			if tokenCalls.Load() != before+1 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != viewer {
				t.Fatal("expected a single no-store delegated exchange for this viewer", w.Code)
			}
			return w
		}
		invoke := func(method, path, token, origin string, want int) {
			t.Helper()
			body := ""
			if method == "POST" {
				body = `{"book":"atlas"}`
			}
			r := httptest.NewRequestWithContext(t.Context(), method, "/v1/"+path, strings.NewReader(body))
			r.Header.Set("Origin", origin)
			r.Header.Set("Content-Type", "application/json")
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			if w := send(booksAPI, r); w.Code != want {
				t.Errorf("protected %s %s: got %d want %d", method, path, w.Code, want)
			}
		}
		if w := redeem(strings.Repeat("a", 43), flow.verifier); w.Code != 400 {
			t.Fatal("invalid code", w.Code)
		}
		if w := redeem(code, strings.Repeat("w", 43)); w.Code != 400 {
			t.Fatal("PKCE mismatch", w.Code)
		}
		w := redeem(code, flow.verifier)
		if w.Code != 200 {
			t.Fatal("valid signed login: token POST", w.Code)
		}
		var pair struct {
			ID     string `json:"id_token"`
			Access string `json:"access_token"`
		}
		if json.Unmarshal(w.Body.Bytes(), &pair) != nil || pair.ID == "" || pair.Access == "" {
			t.Fatal("missing tokens")
		}
		invoke("GET", tenant+"/loans", pair.ID, viewer, 200)
		invoke("POST", tenant+"/loans", pair.ID, viewer, 201)
		invoke("GET", "profile", pair.Access, viewer, 200)
		invoke("GET", tenant+"/loans", "", viewer, 401)
		invoke("GET", other+"/loans", pair.ID, viewer, 403)
		if apiCalls.Load() != 5 {
			t.Fatal("expected protected resource to evaluate the requests")
		}
		invoke("GET", tenant+"/loans", pair.ID, "https://127.0.0.1:18000", 403)
		h.Origins["127.0.0.1:18447"] = "different"
		invoke("GET", tenant+"/loans", pair.ID, viewer, 403)
		h.Origins["127.0.0.1:18447"] = "viewer1"
		h.Pools[booksPool] = "replaced"
		invoke("GET", tenant+"/loans", pair.ID, viewer, 403)
		h.Pools[booksPool] = flow.id
		h.Receipts = new(browserroute.Receipts)
		invoke("GET", tenant+"/loans", pair.ID, viewer, 403)
		if apiCalls.Load() != 5 {
			t.Fatal("mismatched binding reached upstream")
		}
		if w := redeem(code, flow.verifier); w.Code != 400 {
			t.Fatal("spent code", w.Code)
		}
		return w
	}
	hostedDirectorySignIn(t, "Entra", "openid email", map[string]string{"email": entraidp.EmailClaimURI}, 200, nil, directoryLogin{exchange: exchange})
}
