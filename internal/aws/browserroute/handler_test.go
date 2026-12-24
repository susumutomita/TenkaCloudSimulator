package browserroute

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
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
	for name, tc := range map[string]struct {
		host   string
		tokens []string
		want   int
	}{
		"a write that no API gets":       {pool, nil, 405},
		"a write with two tokens":        {api, []string{"Bearer a.b.c", "Bearer a.b.c"}, 400},
		"a write to an unregistered API": {"unknown.invalid", nil, 405},
	} {
		r := httptest.NewRequest("DELETE", "/", nil)
		r.Host, r.TLS = tc.host, &tls.ConnectionState{ServerName: tc.host}
		r.Header.Set("Origin", origin)
		r.Header["Authorization"] = tc.tokens
		w := httptest.NewRecorder()
		if h.ServeHTTP(w, r); w.Code != tc.want {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	// A query that a lenient reader would only read in part goes nowhere.
	for extra, want := range map[string]int{"": 307, "&state=a%2Fb": 307, "&state=%zz": 400, "&state=a;b": 400} {
		r := httptest.NewRequest("GET", "/oauth2/authorize?redirect_uri="+url.QueryEscape(origin+"/callback")+extra, nil)
		r.Host = pool
		r.TLS = &tls.ConnectionState{ServerName: pool}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if location := w.Header().Get("Location"); w.Code != want || want == 307 && location != "https://"+h.Host+"/books"+r.RequestURI || want != 307 && location != "" {
			t.Errorf("%q: %d to %q", extra, w.Code, location)
		}
	}
}

// An API can have routes for everybody, such as one that accepts an invitation.
func TestAViewerWritesToAnAPIWithoutAToken(t *testing.T) {
	const api, viewer = "books123.execute-api.us-east-1.amazonaws.com", "https://127.0.0.1:18447"
	for _, tc := range []struct {
		name, method, path, origin, media, payload string
		want                                       int
		sent                                       bool
	}{
		{"open route", "POST", "/open", viewer, "application/json", `{"title":"a"}`, 201, true},
		{"open route without a body", "POST", "/open", viewer, "", "", 201, true},
		{"open route with DELETE", "DELETE", "/open", viewer, "", "", 201, true},
		{"route with an authorizer", "POST", "/closed", viewer, "application/json", "{}", 401, true},
		{"no origin", "POST", "/open", "", "application/json", "{}", 403, false},
		{"origin of nobody", "POST", "/open", "https://127.0.0.1:18448", "application/json", "{}", 403, false},
		{"form", "POST", "/open", viewer, "application/x-www-form-urlencoded", "a=b", 400, false},
		{"broken JSON", "PUT", "/open", viewer, "application/json", "{", 400, false},
		{"DELETE with a body", "DELETE", "/open", viewer, "application/json", "{}", 400, false},
		{"GET with a body", "GET", "/open", viewer, "application/json", "{}", 400, false},
		{"other method", "TRACE", "/open", viewer, "", "", 405, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent := false
			emulator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent = true
				body, _ := io.ReadAll(r.Body)
				if r.Method != tc.method || r.URL.Path != "/_aws/execute-api/books123"+tc.path || r.Header.Get("Origin") != viewer || string(body) != tc.payload || len(r.Header.Values("Authorization")) != 0 {
					t.Errorf("%s %s %v %q", r.Method, r.URL.Path, r.Header, body)
				}
				w.Header().Set("Access-Control-Allow-Origin", viewer)
				w.Header().Set("Cache-Control", "max-age=60")
				w.WriteHeader(map[string]int{"/open": 201, "/closed": 401}[tc.path])
			}))
			defer emulator.Close()
			h := Handler{Host: emulator.Listener.Addr().String(), Transport: emulator.Client().Transport.(*http.Transport), ResponseLimit: 1 << 20,
				Origins: map[string]string{"127.0.0.1:18447": "viewer1"}, APIs: map[string]string{api: "books123"}, Receipts: new(Receipts)}
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.payload))
			r.Host, r.TLS = api, &tls.ConnectionState{ServerName: api}
			for name, value := range map[string]string{"Origin": tc.origin, "Content-Type": tc.media} {
				if value != "" {
					r.Header.Set(name, value)
				}
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want || sent != tc.sent {
				t.Fatalf("status %d, sent %v", w.Code, sent)
			}
			if tc.sent && (w.Header().Get("Access-Control-Allow-Origin") != viewer || fmt.Sprint(w.Header().Values("Cache-Control")) != "[no-store]") {
				t.Fatal(w.Header())
			}
		})
	}
}

// The AWS Emulator answers a token request only without an Origin header, and
// an API needs the header for its own cross-origin answer.
func TestTokenExchangeKeepsTheOriginLocal(t *testing.T) {
	const pool = "books.auth.us-east-1.amazoncognito.com"
	const api = "books123.execute-api.us-east-1.amazonaws.com"
	const origin = "https://127.0.0.1:18447"
	var paths, origins []string
	emulator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths, origins = append(paths, r.URL.Path), append(origins, strings.Join(r.Header.Values("Origin"), ","))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/books/oauth2/token" {
			if len(r.Header.Values("Origin")) != 0 {
				w.WriteHeader(http.StatusForbidden)
			}
			_, _ = io.WriteString(w, `{"access_token":"a.b.c","token_type":"Bearer","expires_in":60}`)
		}
	}))
	defer emulator.Close()
	h := Handler{Host: strings.TrimPrefix(emulator.URL, "https://"), Transport: emulator.Client().Transport.(*http.Transport), ResponseLimit: 1 << 20, Receipts: new(Receipts),
		Domains: map[string]string{pool: "books"}, Pools: map[string]string{pool: "pool1"}, Origins: map[string]string{"127.0.0.1:18447": "viewer1"}, APIs: map[string]string{api: "books123"}}
	fields := url.Values{"grant_type": {"authorization_code"}, "client_id": {"book-client"}, "code": {"one"}, "redirect_uri": {origin + "/callback"}, "code_verifier": {strings.Repeat("v", 43)}}
	send := func(host, path, media, body, bearer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Host, r.TLS = host, &tls.ConnectionState{ServerName: host}
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", media)
		if bearer != "" {
			r.Header.Set("Authorization", bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := send(pool, "/oauth2/token", "application/x-www-form-urlencoded", fields.Encode(), ""); w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != origin || !strings.Contains(w.Body.String(), "a.b.c") {
		t.Fatal(w.Code, w.Header(), w.Body)
	}
	if w := send(api, "/books", "application/json", "{}", "Bearer a.b.c"); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if got, want := strings.Join(paths, " ")+"|"+strings.Join(origins, " "), "/books/oauth2/token /_aws/execute-api/books123/books| "+origin; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

// The emulator's refusal of another site never reaches the API, so the request
// may be sent again. Any other answer must be final.
func TestRefusedSiteIsSentOnceMoreWithoutItsOrigin(t *testing.T) {
	const api = "books123.execute-api.us-east-1.amazonaws.com"
	const origin = "https://127.0.0.1:18447"
	const refusal = `{"__type":"AccessDenied","message":"Requests a browser sends from another site are refused"}`
	var seen []string
	var answer http.HandlerFunc
	emulator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, strings.Join([]string{r.Method, r.URL.Path, r.Header.Get("Origin"), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(body)}, "|"))
		answer(w, r)
	}))
	defer emulator.Close()
	// On a reused connection the transport itself repairs a missing body.
	transport := emulator.Client().Transport.(*http.Transport)
	transport.DisableKeepAlives = true
	h := Handler{Host: strings.TrimPrefix(emulator.URL, "https://"), Transport: transport, ResponseLimit: 1 << 20, Receipts: new(Receipts),
		Domains: map[string]string{}, Pools: map[string]string{"books": "pool1"}, Origins: map[string]string{"127.0.0.1:18447": "viewer1"}, APIs: map[string]string{api: "books123"}}
	if !h.record("books", origin, []byte(`{"access_token":"a.b.c","token_type":"Bearer","expires_in":60}`)) {
		t.Fatal("the token was not recorded")
	}
	send := func(method, media, body, bearer, from string) *httptest.ResponseRecorder {
		seen = nil
		r := httptest.NewRequest(method, "/books", strings.NewReader(body))
		r.Host, r.TLS = api, &tls.ConnectionState{ServerName: api}
		for name, value := range map[string]string{"Origin": from, "Content-Type": media, "Authorization": bearer} {
			if value != "" {
				r.Header.Set(name, value)
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	refuse := func(w http.ResponseWriter, status int, kind, id, body string) {
		w.Header().Set("X-Amzn-Errortype", kind)
		if id != "" {
			w.Header().Set("X-Amz-Apigw-Id", id)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	answer = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			refuse(w, 403, "AccessDenied", "", refusal)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "max-age=60")
		_, _ = io.WriteString(w, "served")
	}
	const path = "/_aws/execute-api/books123/books"
	for _, tc := range []struct{ method, media, body, bearer string }{
		{"GET", "", "", ""},
		{"GET", "", "", "Bearer a.b.c"},
		{"DELETE", "", "", "Bearer a.b.c"},
		{"POST", "application/json", `{"n":1}`, "Bearer a.b.c"},
		{"PUT", "application/json", `{"n":1}`, "Bearer a.b.c"},
		{"PATCH", "application/json", `{"n":1}`, "Bearer a.b.c"},
		{"POST", "", "", "Bearer a.b.c"},
		{"DELETE", "", "", ""},
		{"PUT", "application/json", `{"n":1}`, ""},
	} {
		w := send(tc.method, tc.media, tc.body, tc.bearer, origin)
		rest := "|" + tc.bearer + "|" + tc.media + "|" + tc.body
		want := tc.method + "|" + path + "|" + origin + rest + "\n" + tc.method + "|" + path + "|" + rest
		if got := strings.Join(seen, "\n"); w.Code != 200 || w.Body.String() != "served" || w.Header().Get("Access-Control-Allow-Origin") != "*" || got != want {
			t.Errorf("%v: %d %q, sent\n%s\nwant\n%s", tc, w.Code, w.Body, got, want)
		}
		// Nobody but the owner of a token may keep what it opened.
		kept := "[no-store]"
		if tc.method == "GET" && tc.bearer == "" {
			kept = "[max-age=60]"
		}
		if got := fmt.Sprint(w.Header().Values("Cache-Control")); got != kept {
			t.Errorf("%v: Cache-Control %s, want %s", tc, got, kept)
		}
	}
	for name, final := range map[string]http.HandlerFunc{
		"an answer of the API": func(w http.ResponseWriter, _ *http.Request) { refuse(w, 403, "AccessDenied", "id", refusal) },
		"another reason": func(w http.ResponseWriter, _ *http.Request) {
			refuse(w, 403, "AccessDenied", "", `{"message":"Forbidden"}`)
		},
		"another error type":    func(w http.ResponseWriter, _ *http.Request) { refuse(w, 403, "ForbiddenException", "", refusal) },
		"another status":        func(w http.ResponseWriter, _ *http.Request) { refuse(w, 401, "AccessDenied", "", refusal) },
		"a body without a form": func(w http.ResponseWriter, _ *http.Request) { refuse(w, 403, "AccessDenied", "", "refused") },
	} {
		answer = final
		if w := send("POST", "application/json", "{}", "Bearer a.b.c", origin); len(seen) != 1 || w.Code < 400 {
			t.Errorf("%s: %d after %d requests", name, w.Code, len(seen))
		}
	}
	answer = func(w http.ResponseWriter, _ *http.Request) { refuse(w, 403, "AccessDenied", "", refusal) }
	if w := send("GET", "", "", "", origin); w.Code != 403 || len(seen) != 2 {
		t.Errorf("a second refusal: %d after %d requests", w.Code, len(seen))
	}
	if w := send("GET", "", "", "", ""); w.Code != 403 || len(seen) != 1 {
		t.Errorf("no origin: %d after %d requests", w.Code, len(seen))
	}
	for _, tc := range []struct {
		method, media, body, bearer, from string
		want                              int
	}{
		{"GET", "", "", "", "https://127.0.0.1:18448", 403},
		{"DELETE", "", "", "Bearer d.e.f", origin, 403},
		{"DELETE", "", "", "", "", 403},
		{"PUT", "application/json", "{}", "", "", 403},
		{"DELETE", "application/json", "{}", "Bearer a.b.c", origin, 400},
		{"GET", "application/json", "{}", "Bearer a.b.c", origin, 400},
		{"PUT", "text/plain", "{}", "Bearer a.b.c", origin, 400},
		{"PATCH", "application/json", "{", "Bearer a.b.c", origin, 400},
		{"TRACE", "", "", "Bearer a.b.c", origin, 400},
		{"TRACE", "", "", "Basic d", origin, 400},
		{"HEAD", "", "", "Basic d", origin, 400},
		{"OPTIONS", "", "", "Bearer d.e.f", origin, 400},
		{"PUT", "", "", "Bearer d.e.f", origin, 403},
	} {
		if w := send(tc.method, tc.media, tc.body, tc.bearer, tc.from); w.Code != tc.want || len(seen) != 0 {
			t.Errorf("%v: %d after %d requests", tc, w.Code, len(seen))
		}
	}
}

// A POST without a body has the known length 0, not an unknown one.
func TestARefusedSiteGetsTheSameFramingAgain(t *testing.T) {
	const api = "books123.execute-api.us-east-1.amazonaws.com"
	const origin = "https://127.0.0.1:18447"
	var seen []string
	emulator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, fmt.Sprint(r.ProtoMajor, r.ContentLength, r.TransferEncoding, string(body)))
		if r.Header.Get("Origin") != "" {
			w.Header().Set("X-Amzn-Errortype", "AccessDenied")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Requests a browser sends from another site are refused"}`)
		}
	}))
	defer emulator.Close()
	h := Handler{Host: strings.TrimPrefix(emulator.URL, "https://"), Transport: emulator.Client().Transport.(*http.Transport), ResponseLimit: 1 << 20, Receipts: new(Receipts),
		Domains: map[string]string{}, Pools: map[string]string{"books": "pool1"}, Origins: map[string]string{"127.0.0.1:18447": "viewer1"}, APIs: map[string]string{api: "books123"}}
	if !h.record("books", origin, []byte(`{"access_token":"a.b.c","token_type":"Bearer","expires_in":60}`)) {
		t.Fatal("the token was not recorded")
	}
	for body, want := range map[string]string{"": "1 0 []", `{"n":1}`: `1 7 []{"n":1}`} {
		seen = nil
		r := httptest.NewRequest("POST", "/books", strings.NewReader(body))
		r.Host, r.TLS = api, &tls.ConnectionState{ServerName: api}
		r.Header.Set("Origin", origin)
		r.Header.Set("Authorization", "Bearer a.b.c")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || len(seen) != 2 || seen[0] != want || seen[1] != want {
			t.Errorf("%q: %d, received %q, want %q twice", body, w.Code, seen, want)
		}
	}
}

// Only the requests that reach the user pools wait for a turn.
func TestRequestsToThePoolsAreAdmitted(t *testing.T) {
	const pool, discovery = "books.auth.us-east-1.amazoncognito.com", "cognito-idp.us-east-1.amazonaws.com"
	const api = "books123.execute-api.us-east-1.amazonaws.com"
	const origin = "https://127.0.0.1:18447"
	var reached, admitted, released int
	emulator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		if admitted != released+1 && !strings.HasPrefix(r.URL.Path, "/_aws/") {
			t.Errorf("%s arrived without a turn", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"a.b.c","token_type":"Bearer","expires_in":60}`)
	}))
	defer emulator.Close()
	var closed error
	h := Handler{Host: strings.TrimPrefix(emulator.URL, "https://"), Transport: emulator.Client().Transport.(*http.Transport), ResponseLimit: 1 << 20, Receipts: new(Receipts), DiscoveryHost: discovery,
		Domains: map[string]string{pool: "books"}, Pools: map[string]string{pool: "pool1"}, Origins: map[string]string{"127.0.0.1:18447": "viewer1"}, APIs: map[string]string{api: "books123"},
		Discovery: map[string]string{"/pool1/.well-known/openid-configuration": "pool1"},
		Admit: func(context.Context) (func(), error) {
			if closed != nil {
				return nil, closed
			}
			admitted++
			return func() { released++ }, nil
		}}
	fields := url.Values{"grant_type": {"authorization_code"}, "client_id": {"book-client"}, "code": {"one"}, "redirect_uri": {origin + "/callback"}, "code_verifier": {strings.Repeat("v", 43)}}
	for name, tc := range map[string]struct {
		method, host, path, body string
		waits                    bool
	}{
		"discovery":      {"GET", discovery, "/pool1/.well-known/openid-configuration", "", true},
		"token exchange": {"POST", pool, "/oauth2/token", fields.Encode(), true},
		"API":            {"GET", api, "/books", "", false},
	} {
		send := func() int {
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			r.Host, r.TLS = tc.host, &tls.ConnectionState{ServerName: tc.host}
			r.Header.Set("Origin", origin)
			if tc.body != "" {
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			return w.Code
		}
		reached, admitted, released, closed = 0, 0, 0, nil
		if code := send(); code != 200 || reached != 1 || (admitted == 1) != tc.waits || released != admitted {
			t.Errorf("%s: %d, %d requests, %d turns, %d returned", name, code, reached, admitted, released)
		}
		reached, closed = 0, context.DeadlineExceeded
		if code := send(); tc.waits && (code != 503 || reached != 0) || !tc.waits && code != 200 {
			t.Errorf("%s without a turn: %d, %d requests", name, code, reached)
		}
	}
}
