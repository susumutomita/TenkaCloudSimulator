package browserroute

import (
	"crypto/tls"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// No transport is configured. Each of these must stop before any network I/O.
func TestPublicClientBoundary(t *testing.T) {
	const pool = "books.auth.us-east-1.amazoncognito.com"
	const api = "books123.execute-api.us-east-1.amazonaws.com"
	const origin = "https://127.0.0.1:18447"
	h := Handler{Host: "127.0.0.1:23456", Domains: map[string]string{pool: "books"}, Pools: map[string]string{pool: "pool1"}, Origins: map[string]string{"127.0.0.1:18447": "viewer1"}, APIs: map[string]string{api: "books123"}, Receipts: new(Receipts)}
	fields := url.Values{"grant_type": {"authorization_code"}, "client_id": {"book-client"}, "code": {"invalid"}, "redirect_uri": {origin + "/callback"}, "code_verifier": {strings.Repeat("v", 43)}}
	for _, tc := range []struct {
		name, host, payload, header, value string
		want                               int
	}{
		{"missing PKCE", pool, "code=invalid", "", "", 400},
		{"duplicate client", pool, fields.Encode() + "&client_id=two", "", "", 400},
		{"confidential", pool, fields.Encode() + "&client_secret=unsupported", "", "", 400},
		{"different viewer", pool, fields.Encode(), "Origin", "https://127.0.0.1:18448", 403},
		{"missing origin", pool, fields.Encode(), "Origin", "", 400},
		{"different return", pool, strings.Replace(fields.Encode(), "18447", "18448", 1), "", "", 400},
		{"cookies", pool, fields.Encode(), "Cookie", "synthetic", 400},
		{"management header", pool, fields.Encode(), "X-Amz-Target", "unsupported", 400},
		{"authorization on token", pool, fields.Encode(), "Authorization", "Basic unsupported", 400},
		{"oversized", pool, strings.Repeat("x", 8193), "", "", 400},
		{"no bearer", api, "{}", "", "", 400},
		{"foreign bearer", api, "{}", "Authorization", "Bearer unregistered.local.value", 403},
		{"unrecognized API", "unknown.invalid", "{}", "Authorization", "Bearer unregistered.local.value", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/oauth2/token", strings.NewReader(tc.payload))
			r.Host = tc.host
			r.TLS = &tls.ConnectionState{ServerName: tc.host}
			r.Header.Set("Origin", origin)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tc.header != "" {
				r.Header.Set(tc.header, tc.value)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatal(w.Code)
			}
		})
	}
	r := httptest.NewRequest("GET", "/oauth2/authorize?redirect_uri="+url.QueryEscape(origin+"/callback"), nil)
	r.Host = pool
	r.TLS = &tls.ConnectionState{ServerName: pool}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 307 || w.Header().Get("Location") != "https://"+h.Host+"/books"+r.RequestURI {
		t.Fatal("navigation changed")
	}
}
