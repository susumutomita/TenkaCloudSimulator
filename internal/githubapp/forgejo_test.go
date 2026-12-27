package githubapp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testForgejo(t *testing.T, serve http.HandlerFunc) *forgejo {
	t.Helper()
	server := httptest.NewServer(serve)
	t.Cleanup(server.Close)
	f, err := newForgejo(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestForgejoPublicFixtures(t *testing.T) {
	for _, origin := range []string{"https://127.0.0.1:1", "http://localhost:80", "http://127.0.0.2:80",
		"http://127.0.0.1:0", "http://127.0.0.1:65536", "http://127.0.0.1:80/", "http://127.0.0.1:80@other"} {
		if _, err := newForgejo(origin); err == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
	const owner = `{"login":"reader","id":1,"visibility":"public","email":"local@example.invalid"}`
	const hash = "cafe1234cafe1234cafe1234cafe1234cafe1234"
	f := testForgejo(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch r.URL.Path {
		case "/api/v1/users/reader":
			fmt.Fprint(w, owner)
		case "/api/v1/users/hidden":
			fmt.Fprint(w, `{"login":"hidden","id":2,"visibility":"private"}`)
		case "/api/v1/users/large":
			w.(http.Flusher).Flush() // No Content-Length.
			fmt.Fprint(w, `{"login":"large","id":3,"visibility":"public"}`, strings.Repeat(" ", 2<<20))
		case "/api/v1/repos/reader/books/branches":
			if r.URL.Query().Get("page") != "2" || r.URL.Query().Get("limit") != "5" {
				t.Errorf("pagination: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `[{"name":"topic/a","commit":{"id":"`+hash+`","url":"local"},"protected":true}]`)
		case "/api/v1/repos/reader/old":
			http.Redirect(w, r, "/must-not-follow", http.StatusFound)
		case "/api/v1/repos/reader/books", "/api/v1/repos/reader/private", "/api/v1/repos/reader/internal", "/api/v1/repos/reader/changed":
			name := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/reader/")
			if name == "changed" {
				name = "books"
			}
			fmt.Fprintf(w, `{"id":42,"name":%q,"full_name":"reader/%s","owner":%s,"private":%t,"internal":%t,"default_branch":"main","clone_url":"local"}`,
				name, name, owner, name == "private", name == "internal")
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
	})
	ctx := t.Context()
	user, err := f.user(ctx, "reader")
	if err != nil || user != (account{"reader", 1, "User"}) {
		t.Fatalf("user: %+v, %v", user, err)
	}
	repo, err := f.repo(ctx, "reader", "books")
	if err != nil || repo.Owner != user || repo.ID != 42 || repo.DefaultBranch != "main" ||
		repo.HTMLURL != "https://github.com/reader/books" || repo.CloneURL != repo.HTMLURL+".git" {
		t.Fatalf("repository: %+v, %v", repo, err)
	}
	branches, err := f.branches(ctx, repo, 2, 5)
	got, _ := json.Marshal(branches)
	if err != nil || string(got) != `[{"name":"topic/a","commit":{"sha":"`+hash+`"},"protected":true}]` {
		t.Fatalf("branches: %s, %v", got, err)
	}
	for _, login := range []string{"hidden", "large"} {
		if _, err := f.user(ctx, login); err == nil {
			t.Errorf("returned %q account", login)
		}
	}
	for _, name := range []string{"private", "internal", "changed", "old", "", "..", "a/b", "a%2Fb", "a?b"} {
		if _, err := f.repo(ctx, "reader", name); err == nil {
			t.Errorf("returned %q", name)
		}
	}
}

func TestForgejoGitReads(t *testing.T) {
	const base = "/reader/books.git/"
	const refs = base + "info/refs?service=git-upload-pack"
	const pack = base + "git-upload-pack"
	const media = "application/x-git-upload-pack-"
	repo := repository{Owner: account{"reader", 1, "User"}, Name: "books", FullName: "reader/books", ID: 42}
	f := testForgejo(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/repos/reader/books" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":42,"name":"books","full_name":"reader/books","private":false,"owner":{"login":"reader","id":1,"visibility":"public"}}`)
			return
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Git-Protocol") != "version=2" {
			t.Error("unexpected credentials or protocol")
		}
		w.Header().Set("Set-Cookie", "id=unrelated")
		switch r.Method + " " + r.RequestURI {
		case "GET " + refs:
			w.Header().Set("Content-Type", media+"advertisement")
			fmt.Fprint(w, "000eversion 2\n0000")
		case "POST " + pack:
			body, err := io.ReadAll(r.Body)
			if err != nil || string(body) != "0000" || r.Header.Get("Content-Type") != media+"request" {
				t.Error("unexpected Git body or media type")
			}
			w.Header().Set("Content-Type", media+"result")
			fmt.Fprint(w, "PACK\x00\x01")
		default:
			t.Errorf("unexpected request: %s", r.RequestURI)
		}
	})
	for _, tc := range []struct{ method, path, body, reply string }{
		{"GET", refs, "", "000eversion 2\n0000"},
		{"POST", pack, "0000", "PACK\x00\x01"},
		{"GET", refs + "&other=1", "", ""},
		{"GET", base + "info/refs?service=git-receive-pack", "", ""},
		{"GET", strings.Replace(refs, "books", "other", 1), "", ""},
		{"POST", base + "git-receive-pack", "0000", ""},
		{"POST", pack + "?ignored", "0000", ""},
		{"POST", pack, strings.Repeat("a", 4<<20+1), ""},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", media+"request")
		r.Header.Set("Git-Protocol", "version=2")
		r.Header.Set("Cookie", "app=local")
		r.SetBasicAuth("x-access-token", "fixture")
		w := httptest.NewRecorder()
		f.git(w, r, repo)
		if tc.reply == "" {
			if w.Code/100 != 4 {
				t.Errorf("accepted %s %s", tc.method, tc.path)
			}
		} else if w.Code != 200 || w.Body.String() != tc.reply || w.Header().Get("Set-Cookie") != "" {
			t.Errorf("unexpected reply to %s %s", tc.method, tc.path)
		}
	}
}
