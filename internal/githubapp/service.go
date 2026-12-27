package githubapp

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type object map[string]any

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int) {
	reply(w, status, object{"message": http.StatusText(status), "status": strconv.Itoa(status)})
}

func permissions(contents bool) object {
	p := object{"metadata": "read"}
	if contents {
		p["contents"] = "read"
	}
	return p
}

func (s *service) describe(in *installation) object {
	return object{"id": in.ID, "app_id": s.id, "app_slug": s.slug, "client_id": s.client,
		"account": in.Account, "target_id": in.Account.ID, "target_type": in.Account.Type,
		"repository_selection": "selected", "permissions": permissions(true),
		"repositories_url": "https://api.github.com/installation/repositories", "suspended_at": nil}
}

func (s *service) installation(id string) *installation {
	for _, in := range s.installations {
		if id == strconv.FormatInt(in.ID, 10) {
			return in
		}
	}
	return nil
}

func (s *service) mint(w http.ResponseWriter, r *http.Request, in *installation) {
	g := selectGrant(in, r.Body)
	if g == nil {
		fail(w, 422)
		return
	}
	list, err := s.live(r.Context(), g.repos)
	if err != nil {
		fail(w, 502)
		return
	}
	raw := s.issue(g)
	if raw == "" {
		fail(w, 429)
		return
	}
	reply(w, 201, object{"token": raw, "expires_at": g.expires, "permissions": permissions(g.contents),
		"repository_selection": "selected", "repositories": list})
}

type pagination struct{ page, size int }

func pages(raw string) (pagination, bool) {
	p := pagination{1, 30}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return p, false
	}
	for k, values := range q {
		if len(values) != 1 {
			return p, false
		}
		n, err := strconv.Atoi(values[0])
		if err != nil || n < 1 || n > 10000 {
			return p, false
		}
		switch k {
		case "page":
			p.page = n
		case "per_page":
			if n > 100 {
				return p, false
			}
			p.size = n
		default:
			return p, false
		}
	}
	return p, true
}

func pageOf[T any](list []T, p pagination) []T {
	i := min(len(list), (p.page-1)*p.size)
	return list[i:min(len(list), i+p.size)]
}

func (s *service) list(w http.ResponseWriter, r *http.Request, repos []repository, p pagination) {
	rows, err := s.live(r.Context(), pageOf(repos, p))
	if err != nil {
		fail(w, 502)
		return
	}
	reply(w, 200, object{"total_count": len(repos), "repository_selection": "selected", "repositories": rows})
}

// Only an exact repository from the presented grant can reach Forgejo.
// Check the pinned ID again for each request, including both halves of clone.
func (s *service) one(w http.ResponseWriter, r *http.Request, g *grant, full, action string, p pagination) {
	for _, pin := range g.repos {
		if pin.FullName != full {
			continue
		}
		if !g.contents && (action == "branches" || action == "git") {
			fail(w, 403)
			return
		}
		repos, err := s.live(r.Context(), []repository{pin})
		if err != nil {
			fail(w, 502)
			return
		}
		switch action {
		case "git":
			s.forge.git(w, r, repos[0])
		case "branches":
			branches, err := s.forge.branches(r.Context(), repos[0], p.page, p.size)
			if err != nil {
				fail(w, 502)
				return
			}
			reply(w, 200, branches)
		case "installation":
			reply(w, 200, s.describe(g.owner))
		case "":
			reply(w, 200, repos[0])
		default:
			fail(w, 404)
		}
		return
	}
	fail(w, 404)
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if len(r.Header.Values("Authorization")) > 1 || r.URL.IsAbs() || r.URL.RawPath != "" || !strings.HasPrefix(r.URL.Path, "/") {
		fail(w, 400)
		return
	}
	path := r.URL.Path
	part := strings.Split(path[1:], "/")
	if len(part) >= 3 && strings.HasSuffix(part[1], ".git") && (part[2] == "git-upload-pack" || part[2] == "info") {
		login, secret, ok := r.BasicAuth()
		g := s.lookup(secret, false)
		if !ok || login != "x-access-token" || g == nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="Local GitHub App"`)
			fail(w, 401)
			return
		}
		s.one(w, r, g, part[0]+"/"+strings.TrimSuffix(part[1], ".git"), "git", pagination{})
		return
	}

	kind, raw, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || raw == "" || len(raw) > 8192 || (!strings.EqualFold(kind, "bearer") && !strings.EqualFold(kind, "token")) {
		fail(w, 401)
		return
	}
	p, ok := pages(r.URL.RawQuery)
	if !ok || r.Method != "GET" && r.URL.RawQuery != "" {
		fail(w, 400)
		return
	}
	if r.Method == "DELETE" && path == "/installation/token" {
		if s.lookup(raw, true) == nil {
			fail(w, 401)
			return
		}
		w.WriteHeader(204)
		return
	}
	repoPath := part[0] == "repos" && (len(part) == 3 || len(part) == 4)
	if part[0] == "app" || repoPath && len(part) == 4 && part[3] == "installation" {
		if !strings.EqualFold(kind, "bearer") || !s.appJWT(raw) {
			fail(w, 401)
			return
		}
		switch {
		case r.Method == "GET" && path == "/app":
			reply(w, 200, object{"id": s.id, "slug": s.slug, "name": s.slug, "client_id": s.client, "permissions": permissions(true)})
		case r.Method == "GET" && path == "/app/installations":
			rows := []object{}
			for _, in := range pageOf(s.installations, p) {
				rows = append(rows, s.describe(in))
			}
			reply(w, 200, rows)
		case r.Method == "GET" && repoPath:
			for _, in := range s.installations {
				if in.Account.Login == part[1] {
					s.one(w, r, &grant{owner: in, repos: in.Repos}, part[1]+"/"+part[2], "installation", p)
					return
				}
			}
			fail(w, 404)
		case len(part) >= 3 && part[1] == "installations":
			in := s.installation(part[2])
			switch {
			case in == nil:
				fail(w, 404)
			case r.Method == "GET" && len(part) == 3:
				reply(w, 200, s.describe(in))
			case r.Method == "POST" && len(part) == 4 && part[3] == "access_tokens":
				s.mint(w, r, in)
			default:
				fail(w, 404)
			}
		default:
			fail(w, 404)
		}
		return
	}
	if r.Method != "GET" {
		fail(w, 404)
		return
	}

	var g *grant
	digest := sha256.Sum256([]byte(raw))
	asUser := s.user != nil && strings.HasPrefix(raw, "ghu_local_") && subtle.ConstantTimeCompare(digest[:], s.userDigest[:]) == 1
	if part[0] == "user" && !asUser || part[0] == "installation" && asUser {
		fail(w, 401)
		return
	}
	if asUser {
		in := s.user
		a, err := s.forge.user(r.Context(), in.Account.Login)
		if err != nil || a.ID != in.Account.ID {
			fail(w, 502)
			return
		}
		switch {
		case path == "/user":
			reply(w, 200, a)
			return
		case path == "/user/installations":
			reply(w, 200, object{"total_count": 1, "installations": pageOf([]object{s.describe(in)}, p)})
			return
		case len(part) == 4 && part[0] == "user" && part[1] == "installations" && part[3] == "repositories" && s.installation(part[2]) == in:
			s.list(w, r, in.Repos, p)
			return
		}
		g = &grant{owner: in, repos: in.Repos, contents: true}
	} else {
		g = s.lookup(raw, false)
		if g == nil {
			fail(w, 401)
			return
		}
		if path == "/installation/repositories" {
			s.list(w, r, g.repos, p)
			return
		}
	}
	if repoPath && (len(part) == 3 || part[3] == "branches") {
		action := ""
		if len(part) == 4 {
			action = part[3]
		}
		s.one(w, r, g, part[1]+"/"+part[2], action, p)
		return
	}
	fail(w, 404)
}
