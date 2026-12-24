package browserroute

import (
	"crypto/sha256"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Receipts restrict credential transport, never authorize a resource. The
// API's authorizer still owns signature, audience, expiry and tenant checks.
// One bounded set per delegated emulator survives inventory refreshes.
type Receipts struct {
	mu     sync.Mutex
	issued map[[32]byte]receipt
}
type receipt struct {
	origin, viewer, host, pool string
	until                      time.Time
}

func (b *Handler) record(host, origin string, data []byte) bool {
	var pair struct {
		Access  string `json:"access_token"`
		ID      string `json:"id_token"`
		Kind    string `json:"token_type"`
		Seconds int    `json:"expires_in"`
	}
	if json.Unmarshal(data, &pair) != nil || !strings.EqualFold(pair.Kind, "Bearer") || pair.Seconds <= 0 ||
		len(pair.Access) > 16384 || len(pair.ID) > 16384 || !compactToken.MatchString(pair.Access) || pair.ID != "" && !compactToken.MatchString(pair.ID) {
		return false
	}
	now := time.Now()
	binding := receipt{origin, b.Origins[strings.TrimPrefix(origin, "https://")], host, b.Pools[host], now.Add(time.Duration(min(pair.Seconds, 3600)) * time.Second)}
	s := b.Receipts
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.issued == nil {
		s.issued = make(map[[32]byte]receipt)
	}
	for digest, r := range s.issued {
		if !now.Before(r.until) {
			delete(s.issued, digest)
		}
	}
	const maxDigests = 1024
	if len(s.issued)+2 > maxDigests {
		return false
	}
	s.issued[sha256.Sum256([]byte(pair.Access))] = binding
	if pair.ID != "" {
		s.issued[sha256.Sum256([]byte(pair.ID))] = binding
	}
	return true
}

func (b *Handler) issuedHere(origin, auth string) bool {
	raw, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || len(raw) > 16384 || !compactToken.MatchString(raw) || origin == "" || b.Receipts == nil {
		return false
	}
	s := b.Receipts
	s.mu.Lock()
	r, found := s.issued[sha256.Sum256([]byte(raw))]
	s.mu.Unlock()
	return found && time.Now().Before(r.until) && r.origin == origin &&
		r.viewer == b.Origins[strings.TrimPrefix(origin, "https://")] && r.pool != "" && b.Pools[r.host] == r.pool
}

var compactToken = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
var verifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func mediaType(r *http.Request, want string) bool {
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && len(r.Header.Values("Content-Type")) == 1 && media == want &&
		(len(params) == 0 || len(params) == 1 && strings.EqualFold(params["charset"], "utf-8"))
}

func readPayload(r *http.Request, max int64) ([]byte, bool) {
	if r.ContentLength <= 0 || r.ContentLength > max || len(r.TransferEncoding) > 0 || r.Header.Get("Content-Encoding") != "" {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	return data, err == nil && int64(len(data)) == r.ContentLength
}

// Only public-client authorization_code with PKCE. No client secrets,
// refresh flows, duplicate fields or cross-viewer return locations.
func exchangeBody(r *http.Request, origin string) ([]byte, bool) {
	if origin == "" || r.URL.RawQuery != "" || r.URL.ForceQuery || !mediaType(r, "application/x-www-form-urlencoded") {
		return nil, false
	}
	body, ok := readPayload(r, 8<<10)
	if !ok {
		return nil, false
	}
	fields, err := url.ParseQuery(string(body))
	if err != nil || len(fields) != 5 || fields.Get("grant_type") != "authorization_code" || !verifier.MatchString(fields.Get("code_verifier")) {
		return nil, false
	}
	for _, name := range []string{"client_id", "redirect_uri", "code", "grant_type", "code_verifier"} {
		if len(fields[name]) != 1 || fields.Get(name) == "" {
			return nil, false
		}
	}
	redirect, err := url.Parse(fields.Get("redirect_uri"))
	if err != nil || redirect.User != nil || redirect.Fragment != "" || redirect.Scheme != "https" || "https://"+redirect.Host != origin {
		return nil, false
	}
	return []byte(fields.Encode()), true
}

func (b *Handler) credentials(w http.ResponseWriter, r *http.Request, dest url.URL, origin string) {
	w.Header().Set("Cache-Control", "no-store")
	domain := b.Domains[r.Host]
	auth := r.Header.Values("Authorization")
	var bearer string
	var body []byte
	var valid bool
	switch {
	case domain != "" && r.URL.Path == "/oauth2/token" && r.Method == "POST" && len(auth) == 0 && b.Pools[r.Host] != "" && b.Receipts != nil:
		body, valid = exchangeBody(r, origin)
		dest.Path = "/" + domain + "/oauth2/token"
	case b.APIs[r.Host] != "" && len(auth) <= 1 && slices.Contains([]string{"GET", "DELETE", "POST", "PUT", "PATCH"}, r.Method):
		// Without a token, the API's own authorizer decides, as for a route that
		// is open to everybody. ServeHTTP has matched the origin with a viewer.
		if len(auth) == 0 && origin == "" || len(auth) == 1 && !b.issuedHere(origin, auth[0]) {
			w.WriteHeader(403)
			return
		}
		if len(auth) == 1 {
			bearer = auth[0]
		}
		dest.Path = "/_aws/execute-api/" + b.APIs[r.Host] + r.URL.Path
		valid = r.ContentLength == 0
		if !valid && r.Method != "GET" && r.Method != "DELETE" && mediaType(r, "application/json") {
			body, valid = readPayload(r, 1<<20)
			valid = valid && json.Valid(body)
		}
	}
	if !valid {
		w.WriteHeader(400)
		return
	}
	b.forward(w, r, dest, body, domain != "", bearer)
}
