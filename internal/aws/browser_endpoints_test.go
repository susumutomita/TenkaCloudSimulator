package aws

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBrowserEndpointBoundaries(t *testing.T) {
	const host = "books.auth.us-east-1.amazoncognito.com"
	b := BrowserEndpoints{emulator: &localEmulator{host: "127.0.0.1:23456"}, domains: map[string]string{host: "books"}, origins: map[string]string{"127.0.0.1:4321": "A1"}}
	const dest = "/oauth2/authorize?redirect_uri=https://127.0.0.1:4321/return"
	for _, tc := range []struct {
		path, host, method, header string
		want                       int
	}{
		{dest, host, "GET", "", 307},
		{dest, "other.invalid", "GET", "", 400},
		{dest, host, "GET", "Cookie", 400},
		{dest, host, "GET", "Authorization", 400},
		{dest, host, "POST", "", 405},
		{"/oauth2/authorize?redirect_uri=https://other.invalid/", host, "GET", "", 400},
		{dest + "&redirect_uri=https://other.invalid/", host, "GET", "", 400},
		{"/../__admin", host, "GET", "", 400},
		{"/__admin", host, "GET", "", 404},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = tc.host
		req.TLS = &tls.ConnectionState{ServerName: host}
		if tc.header != "" {
			req.Header.Set(tc.header, "synthetic")
		}
		w := httptest.NewRecorder()
		b.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("got status %d, want %d", w.Code, tc.want)
		}
		if w.Code == http.StatusTemporaryRedirect && w.Header().Get("Location") != "https://127.0.0.1:23456/books"+dest {
			t.Fatal("redirect did not use inventory")
		}
	}
}
