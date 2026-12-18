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
				case "/v2/apis":
					io.WriteString(w, `{"items":[]}`)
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

func TestBrowserHTTPAPIInventory(t *testing.T) {
	const httpAPI = `{"apiId":"http123","protocolType":"HTTP"}`
	for _, tc := range []struct {
		name, v2      string
		valid, mapped bool
	}{
		{"mixed", `{"items":[` + httpAPI + `]}`, true, true},
		{"disabled", `{"items":[{"apiId":"http123","protocolType":"HTTP","disableExecuteApiEndpoint":true}]}`, true, false},
		{"websocket", `{"items":[{"apiId":"http123","protocolType":"WEBSOCKET"}]}`, true, false},
		{"missing", `{}`, false, false},
		{"paged", `{"items":[],"nextToken":"more"}`, false, false},
		{"collision", `{"items":[{"apiId":"rest123","protocolType":"HTTP"}]}`, false, false},
		{"unknown protocol", `{"items":[{"apiId":"http123","protocolType":"other"}]}`, false, false},
		{"invalid id", `{"items":[{"apiId":"other.example","protocolType":"HTTP"}]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case viewerListPath:
					io.WriteString(w, inventoryFixture)
				case "/restapis":
					io.WriteString(w, `{"item":[{"id":"rest123"}]}`)
				case "/v2/apis":
					if r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Authorization"), "/apigateway/") {
						t.Error("expected signed API Gateway read")
					}
					io.WriteString(w, tc.v2)
				case "/":
					io.WriteString(w, `{"UserPools":[]}`)
				case "/_aws/execute-api/http123/books":
					w.WriteHeader(401)
				default:
					t.Error("unexpected API request")
					w.WriteHeader(404)
				}
			}))
			defer backend.Close()
			emu := &localEmulator{host: backend.Listener.Addr().String(), key: "example", secret: "synthetic", transport: backend.Client().Transport.(*http.Transport)}
			routes := &ServiceRoutes{emulator: emu, viewers: true, browser: true}
			inv, err := routes.BrowserInventory(t.Context())
			if !tc.valid {
				if err != errInventory || inv != nil {
					t.Fatal("accepted ambiguous inventory")
				}
				return
			}
			if err != nil || inv.apis["rest123.execute-api.us-east-1.amazonaws.com"] != "rest123" {
				t.Fatal("lost REST mapping")
			}
			const host = "http123.execute-api.us-east-1.amazonaws.com"
			if (inv.apis[host] != "") != tc.mapped {
				t.Fatal("wrong HTTP API visibility")
			}
			if tc.mapped {
				req := httptest.NewRequest("GET", "/books", nil)
				req.Host = host
				req.TLS = &tls.ConnectionState{ServerName: host}
				w := httptest.NewRecorder()
				inv.ServeHTTP(w, req)
				if w.Code != 401 {
					t.Fatalf("lost delegated status %d", w.Code)
				}
			}
		})
	}
}
