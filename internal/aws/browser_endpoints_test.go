package aws

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestBrowserEndpointInventoryCompleteness(t *testing.T) {
	const emptyAPIs = `{"item":[]}`
	const emptyPools = `{"UserPools":[]}`
	pools := `{"UserPools":[` + strings.Repeat(`{"Id":"us-east-1_Test"},`, 32) + `{"Id":"us-east-1_Test"}]}`
	for _, tc := range []struct {
		name, rest, pools string
		valid             bool
	}{
		{"empty", emptyAPIs, emptyPools, true},
		{"missing APIs", `{}`, emptyPools, false},
		{"null APIs", `{"item":null}`, emptyPools, false},
		{"wrong API type", `{"item":{}}`, emptyPools, false},
		{"missing pools", emptyAPIs, `{}`, false},
		{"null pools", emptyAPIs, `{"UserPools":null}`, false},
		{"wrong pool type", emptyAPIs, `{"UserPools":{}}`, false},
		{"too many pools", emptyAPIs, pools, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case viewerListPath:
					io.WriteString(w, inventoryFixture)
				case "/restapis":
					io.WriteString(w, tc.rest)
				case "/":
					if !strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".ListUserPools") {
						t.Error("unexpected pool lookup")
					}
					io.WriteString(w, tc.pools)
				default:
					t.Error("unexpected inventory operation")
					w.WriteHeader(404)
				}
			}))
			defer backend.Close()
			emu := &localEmulator{host: backend.Listener.Addr().String(), key: "example", secret: "synthetic", transport: backend.Client().Transport.(*http.Transport)}
			routes := &ServiceRoutes{emulator: emu, viewers: true, browser: true}
			inv, err := routes.BrowserInventory(t.Context())
			if tc.valid && (err != nil || inv == nil) || !tc.valid && (err != errInventory || inv != nil) {
				t.Errorf("valid=%v, inventory present=%v, error=%v", tc.valid, inv != nil, err)
			}
		})
	}
}
