package githubapp

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestInstallationBoundary(t *testing.T) {
	const user = "ghu_local_test_user"
	const mint = "/app/installations/1/access_tokens"
	const repo = "/repos/reader/books"
	var replaced atomic.Bool
	f := testForgejo(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/users/reader":
			fmt.Fprint(w, `{"id":10,"login":"reader","visibility":"public"}`)
		case "/api/v1/repos/reader/books":
			id := 11
			if replaced.Load() {
				id = 12
			}
			fmt.Fprintf(w, `{"id":%d,"name":"books","full_name":"reader/books","private":false,"owner":{"login":"reader","id":10,"visibility":"public"}}`, id)
		default:
			t.Errorf("unexpected Forgejo read %s", r.URL.Path)
		}
	})
	now := time.Unix(1800000000, 999_000_000)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a := &installation{ID: 1, Account: account{Login: "reader", ID: 10, Type: "User"}}
	a.Repos = []repository{{ID: 11, Owner: a.Account, Name: "books", FullName: "reader/books"}}
	b := &installation{ID: 2, Account: account{Login: "publisher", ID: 20, Type: "User"}}
	b.Repos = []repository{{ID: 21, Owner: b.Account, Name: "books", FullName: "publisher/books"}}
	s := &service{forge: f, id: 99, client: "client", key: &key.PublicKey, installations: []*installation{a, b},
		user: a, userDigest: sha256.Sum256([]byte(user)), now: func() time.Time { return now }, ttl: time.Second, tokens: map[[32]byte]*grant{}}
	sign := func(issuer any, offset int64) string {
		t.Helper()
		raw, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": issuer, "iat": now.Unix() - 60, "exp": now.Unix() + offset}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	call := func(raw, method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, w.Code, status)
		}
		return w.Body.String()
	}
	for _, invalid := range []string{sign(100, 60), sign(99, 0), sign("client", 601), user} {
		call(invalid, "POST", mint, "{}", 401)
	}
	app := sign(99, 600)
	call(app, "GET", "/app/installations/2", "", 200)
	call(user, "GET", "/user/installations/2/repositories", "", 404)
	page := call(app, "GET", "/app/installations?page=2&per_page=1", "", 200)
	if !strings.Contains(page, "publisher") || strings.Contains(page, "reader") {
		t.Fatal("wrong installation page")
	}
	for _, bad := range []string{
		`{"repositories":[]}`, `{"repositories":null}`, `{"Repositories":["books"]}`,
		`{"repository_ids":[21]}`, `{"repositories":["books","books"]}`, `{"permissions":{"contents":"write"}}`,
		`{"repository_ids":[11],"repositories":["books"]}`, `{"repositories":["none"],"repositories":["books"]}`,
		`{"unknown":true}`, strings.Repeat(" ", 16<<10) + "{}",
	} {
		call(app, "POST", mint, bad, 422)
	}
	if len(s.tokens) != 0 {
		t.Fatal("invalid selection issued a token")
	}
	mintToken := func() string {
		var result struct{ Token string }
		if json.Unmarshal([]byte(call(app, "POST", mint, `{"repository_ids":[11]}`, 201)), &result) != nil || result.Token == "" {
			t.Fatal("no installation token")
		}
		return result.Token
	}
	first, second := mintToken(), mintToken()
	call(first, "GET", "/repos/publisher/books", "", 404)
	call(first, "GET", repo, "", 200)
	var revoked atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if s.lookup(first, true) != nil {
				revoked.Add(1)
			}
		})
	}
	wg.Wait()
	if revoked.Load() != 1 {
		t.Fatal("expected exactly one successful revocation")
	}
	call(first, "GET", repo, "", 401)
	now = now.Add(time.Second - time.Nanosecond)
	call(second, "GET", repo, "", 200)
	replaced.Store(true)
	call(second, "GET", repo, "", 502)
	now = now.Add(time.Nanosecond)
	call(second, "GET", repo, "", 401)
}
