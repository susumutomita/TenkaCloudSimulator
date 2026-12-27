// Package githubapp runs one synthetic GitHub App against a local Forgejo.
// The configuration pins the account and repository IDs for this run.
package githubapp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

type config struct {
	Forgejo       string `json:"forgejo"`
	ID            int64  `json:"app_id"`
	ClientID      string `json:"client_id"`
	Slug          string `json:"slug"`
	PublicKey     string `json:"public_key"`
	Seconds       *int   `json:"installation_token_seconds"`
	Installations []struct {
		ID      int64    `json:"id"`
		Account string   `json:"account"`
		Names   []string `json:"repositories"`
	} `json:"installations"`
	User *struct {
		Login  string `json:"login"`
		Digest string `json:"token_sha256"`
	} `json:"user"`
}

type installation struct {
	ID      int64
	Account account
	Repos   []repository
}

type grant struct {
	owner    *installation
	repos    []repository
	contents bool
	expires  time.Time
}

type service struct {
	forge         *forgejo
	id            int64
	client, slug  string
	key           *rsa.PublicKey
	installations []*installation
	user          *installation
	userDigest    [32]byte
	ttl           time.Duration
	now           func() time.Time
	mu            sync.Mutex
	tokens        map[[32]byte]*grant
}

// Only exact, unique field names are accepted. A null, duplicate or
// misspelled repository selector must never silently request all repositories.
func decode(data []byte, target any) bool {
	if !utf8.Valid(data) || !json.Valid(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		v, err := d.Token()
		if err != nil || v == nil || depth > 5 {
			return false
		}
		if v != json.Delim('{') && v != json.Delim('[') {
			return true
		}
		keys := make(map[string]bool)
		for d.More() {
			if v == json.Delim('{') {
				key, _ := d.Token()
				name := key.(string)
				if keys[name] || strings.ToLower(name) != name {
					return false
				}
				keys[name] = true
			}
			if !value(depth + 1) {
				return false
			}
		}
		_, err = d.Token()
		return err == nil
	}
	if !value(0) {
		return false
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(target) == nil
}

// New binds a public fixture definition to the actual local repositories.
// A deleted repository cannot transfer its grants to another with the same name.
func New(ctx context.Context, data []byte) (http.Handler, error) {
	var cfg config
	bad := errors.New("invalid local GitHub App configuration")
	if len(data) > 64<<10 || !decode(data, &cfg) || cfg.ID < 1 || !validName(cfg.Slug) || !validName(cfg.ClientID) ||
		len(cfg.Installations) == 0 || len(cfg.Installations) > 16 {
		return nil, bad
	}
	block, rest := pem.Decode([]byte(cfg.PublicKey))
	if block == nil || block.Type != "PUBLIC KEY" || len(rest) > 0 {
		return nil, bad
	}
	public, err := x509.ParsePKIXPublicKey(block.Bytes)
	key, ok := public.(*rsa.PublicKey)
	if err != nil || !ok || key.N.BitLen() < 2048 || key.N.BitLen() > 4096 {
		return nil, bad
	}
	f, err := newForgejo(cfg.Forgejo)
	if err != nil {
		return nil, err
	}
	s := &service{forge: f, id: cfg.ID, client: cfg.ClientID, slug: cfg.Slug, key: key,
		ttl: time.Hour, now: time.Now, tokens: make(map[[32]byte]*grant)}
	if cfg.Seconds != nil {
		if *cfg.Seconds < 1 || *cfg.Seconds > 3600 {
			return nil, bad
		}
		s.ttl = time.Duration(*cfg.Seconds) * time.Second
	}
	if cfg.User != nil {
		digest, err := hex.DecodeString(cfg.User.Digest)
		if err != nil || len(digest) != len(s.userDigest) {
			return nil, bad
		}
		copy(s.userDigest[:], digest)
	}
	seen := map[int64]bool{}
	for _, item := range cfg.Installations {
		if item.ID < 1 || !validName(item.Account) || len(item.Names) == 0 || len(item.Names) > 100 {
			return nil, bad
		}
		a, err := f.user(ctx, item.Account)
		if err != nil {
			return nil, errors.New("cannot load public Forgejo account")
		}
		for _, other := range s.installations {
			if other.ID == item.ID || other.Account.ID == a.ID {
				return nil, bad
			}
		}
		in := &installation{ID: item.ID, Account: a}
		for _, name := range item.Names {
			if !validName(name) {
				return nil, bad
			}
			repo, err := f.repo(ctx, a.Login, name)
			if err != nil || repo.Owner.ID != a.ID || seen[repo.ID] {
				return nil, errors.New("expected distinct public Forgejo repositories owned by the installation account")
			}
			seen[repo.ID] = true
			in.Repos = append(in.Repos, repo)
		}
		s.installations = append(s.installations, in)
		if cfg.User != nil && cfg.User.Login == a.Login {
			s.user = in
		}
	}
	if cfg.User != nil && s.user == nil {
		return nil, bad
	}
	return s, nil
}

func (s *service) appJWT(raw string) bool {
	token, err := jwt.Parse(raw, func(t *jwt.Token) (any, error) { return s.key, nil },
		jwt.WithValidMethods([]string{"RS256"}), jwt.WithExpirationRequired(), jwt.WithIssuedAt(),
		jwt.WithJSONNumber(), jwt.WithStrictDecoding(), jwt.WithTimeFunc(s.now))
	if err != nil || !token.Valid {
		return false
	}
	claims := token.Claims.(jwt.MapClaims)
	exp, _ := claims.GetExpirationTime()
	iat, _ := claims.GetIssuedAt()
	if exp == nil || iat == nil || !iat.Before(exp.Time) || exp.After(s.now().Add(10*time.Minute)) {
		return false
	}
	switch issuer := claims["iss"].(type) {
	case string:
		return issuer == s.client || issuer == strconv.FormatInt(s.id, 10)
	case json.Number:
		return issuer.String() == strconv.FormatInt(s.id, 10)
	}
	return false
}

func (s *service) live(ctx context.Context, repos []repository) ([]repository, error) {
	out := make([]repository, 0, len(repos))
	for _, pin := range repos {
		r, err := s.forge.repo(ctx, pin.Owner.Login, pin.Name)
		if err != nil || r.ID != pin.ID || r.Owner.ID != pin.Owner.ID {
			return nil, errors.New("repository is no longer available")
		}
		out = append(out, r)
	}
	return out, nil
}

type selection struct {
	Names       []string          `json:"repositories"`
	IDs         []int64           `json:"repository_ids"`
	Permissions map[string]string `json:"permissions"`
}

func selectGrant(in *installation, r io.Reader) *grant {
	var q selection
	data, err := io.ReadAll(io.LimitReader(r, 16<<10+1))
	if err != nil || len(data) > 16<<10 || len(data) > 0 && !decode(data, &q) ||
		q.Names != nil && q.IDs != nil || q.IDs != nil && len(q.IDs) == 0 || q.Names != nil && len(q.Names) == 0 {
		return nil
	}
	for key, value := range q.Permissions {
		if (key != "contents" && key != "metadata") || value != "read" {
			return nil
		}
	}
	g := &grant{owner: in, contents: q.Permissions == nil || q.Permissions["contents"] == "read"}
	for _, repo := range in.Repos {
		if q.Names == nil && q.IDs == nil || slices.Contains(q.Names, repo.Name) || slices.Contains(q.IDs, repo.ID) {
			g.repos = append(g.repos, repo)
		}
	}
	if len(g.repos) == 0 || q.Names != nil && len(g.repos) != len(q.Names) || q.IDs != nil && len(g.repos) != len(q.IDs) {
		return nil
	}
	return g
}

func (s *service) issue(g *grant) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC().Truncate(time.Second)
	for k, v := range s.tokens {
		if !now.Before(v.expires) {
			delete(s.tokens, k)
		}
	}
	if len(s.tokens) >= 1024 {
		return ""
	}
	var random [32]byte
	rand.Read(random[:])
	raw := "ghs_local_" + base64.RawURLEncoding.EncodeToString(random[:])
	g.expires = now.Add(s.ttl)
	s.tokens[sha256.Sum256([]byte(raw))] = g
	return raw
}

// Removing a token and admitting a request both take the same lock.
func (s *service) lookup(raw string, revoke bool) *grant {
	k := sha256.Sum256([]byte(raw))
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.tokens[k]
	if g == nil || !s.now().Before(g.expires) {
		delete(s.tokens, k)
		return nil
	}
	if revoke {
		delete(s.tokens, k)
	}
	return g
}
