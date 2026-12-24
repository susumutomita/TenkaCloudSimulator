// Package browserroute handles the isolated browser data plane. It is given
// only the pinned transport and resource inventory, never SDK credentials.
package browserroute

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

// Handler receives a single immutable snapshot. Transport uses the pinned
// emulator CA and Host is its numeric loopback address.
type Handler struct {
	Pools                             map[string]string
	Receipts                          *Receipts
	Host, DiscoveryHost               string
	Transport                         *http.Transport
	APIs, Domains, Discovery, Origins map[string]string
	ResponseLimit                     int64
	// SignIn is the origin of Tenka's SAML sign-in. It is empty when the
	// emulator serves every sign-in itself.
	SignIn string
	// Admit waits for a turn at the user pools, which a sign-in can reserve.
	Admit func(context.Context) (release func(), err error)
}

func (b *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u := r.URL
	if r.TLS == nil || r.TLS.ServerName != r.Host || u.IsAbs() || u.Host != "" || u.RawPath != "" ||
		!strings.HasPrefix(u.Path, "/") || strings.TrimSuffix(u.Path, "/") != strings.TrimSuffix(path.Clean(u.Path), "/") ||
		strings.ContainsAny(u.Path, "\\%\r\n\x00") || len(r.RequestURI) > 8192 || len(r.Header.Values("Cookie")) != 0 ||
		len(r.Header.Values("X-Amz-Target")) != 0 || len(r.Header.Values("Origin")) > 1 {
		w.WriteHeader(400)
		return
	}
	origin := r.Header.Get("Origin")
	if origin != "" && (!strings.HasPrefix(origin, "https://") || b.Origins[strings.TrimPrefix(origin, "https://")] == "") {
		w.WriteHeader(403)
		return
	}
	dest := url.URL{Scheme: "https", Host: b.Host, Path: u.Path, RawQuery: u.RawQuery}
	if len(r.Header.Values("Authorization")) != 0 || r.ContentLength != 0 || (r.Method == "POST" && u.Path == "/oauth2/token") || b.APIs[r.Host] != "" && slices.Contains(writes, r.Method) {
		b.credentials(w, r, dest, origin)
		return
	}
	if r.Method != "GET" && r.Method != "OPTIONS" {
		w.WriteHeader(405)
		return
	}

	switch {
	case b.APIs[r.Host] != "":
		dest.Path = "/_aws/execute-api/" + b.APIs[r.Host] + u.Path
	case r.Host == b.DiscoveryHost && b.Discovery[u.Path] != "" && u.RawQuery == "" && r.Method == "GET":
	case b.Domains[r.Host] != "" && u.Path == "/oauth2/authorize" && r.Method == "GET":
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(query["redirect_uri"]) != 1 {
			w.WriteHeader(400)
			return
		}
		redirect, err := url.Parse(query.Get("redirect_uri"))
		if err != nil || redirect.Scheme != "https" || redirect.User != nil || b.Origins[redirect.Host] == "" {
			w.WriteHeader(400)
			return
		}
		dest.Path = "/" + b.Domains[r.Host] + u.Path
		if b.SignIn != "" && query.Has("identity_provider") {
			b.enterSignIn(w, dest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", dest.String())
		w.WriteHeader(307)
		return
	case b.Domains[r.Host] != "" && u.Path == "/logout" && r.Method == "GET" && b.SignIn != "":
		dest.Path = "/" + b.Domains[r.Host] + u.Path
		b.enterSignIn(w, dest)
		return
	default:
		w.WriteHeader(404)
		return
	}
	b.forward(w, r, dest, nil, false, "")
}

// writes names the methods that a page of another site can send to an API only
// with an Origin header.
var writes = []string{"POST", "PUT", "PATCH", "DELETE"}

// enterSignIn moves the browser to the origin that an identity provider on
// this computer can answer. The service provider there checks the request.
func (b *Handler) enterSignIn(w http.ResponseWriter, dest url.URL) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", b.SignIn+dest.EscapedPath()+"?"+dest.RawQuery)
	w.WriteHeader(http.StatusFound)
}

func (b *Handler) forward(w http.ResponseWriter, r *http.Request, dest url.URL, body []byte, exchange bool, bearer string) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, dest.String(), bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(400)
		return
	}
	for _, k := range []string{"Origin", "Access-Control-Request-Headers", "Access-Control-Request-Method", "Accept"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	if exchange {
		// The emulator refuses a token request that names any origin. The
		// caller has already matched it with a viewer and the return location.
		req.Header.Del("Origin")
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	}
	if bearer != "" {
		req.Header.Set("Authorization", bearer)
	}
	limit := b.ResponseLimit
	if exchange {
		limit = min(limit, 64<<10)
	}
	release := func() {}
	if b.APIs[r.Host] == "" && b.Admit != nil { // discovery and the token exchange
		if release, err = b.Admit(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	resp, data, err := b.roundTrip(req, limit)
	if err == nil && req.Header.Get("Origin") != "" && refusedSite(resp, data) {
		// ServeHTTP has matched the origin with a viewer, and the API has not
		// seen the request. Its own CORS answer still binds the browser.
		again := req.Clone(ctx)
		again.Header.Del("Origin")
		if again.Body, err = req.GetBody(); err == nil { // An empty body stays http.NoBody.
			resp, data, err = b.roundTrip(again, limit)
		}
	}
	release()
	if err != nil || int64(len(data)) > limit || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		w.WriteHeader(502)
		return
	}
	if exchange && resp.StatusCode == 200 && (!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") || !b.record(r.Host, r.Header.Get("Origin"), data)) {
		w.WriteHeader(502)
		return
	}
	for _, k := range []string{"Content-Type", "Content-Encoding", "Cache-Control", "Access-Control-Allow-Origin", "Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Vary"} {
		for _, v := range resp.Header.Values(k) {
			w.Header().Add(k, v)
		}
	}
	if bearer != "" || slices.Contains(writes, r.Method) {
		w.Header().Set("Cache-Control", "no-store")
	}
	if exchange {
		w.Header().Set("Access-Control-Allow-Origin", r.Header.Get("Origin"))
		w.Header().Add("Vary", "Origin")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func (b *Handler) roundTrip(req *http.Request, limit int64) (*http.Response, []byte, error) {
	resp, err := b.Transport.RoundTrip(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	return resp, data, err
}

// refusedSite recognizes the AWS Emulator's refusal of a REST API request from
// another site. An answer of the API itself carries an API Gateway request ID.
func refusedSite(resp *http.Response, data []byte) bool {
	var refusal struct {
		Message string `json:"message"`
	}
	return resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-Amzn-Errortype") == "AccessDenied" &&
		len(resp.Header.Values("X-Amz-Apigw-Id")) == 0 && json.Unmarshal(data, &refusal) == nil &&
		refusal.Message == "Requests a browser sends from another site are refused"
}
