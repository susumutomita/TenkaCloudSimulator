package aws

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type dialedInstanceRuntime struct {
	fixtureStackInstanceRuntime
	address string
}

func (r dialedInstanceRuntime) DialInstance(ctx context.Context, region, instance string, port uint16, _ *EC2PrivateSource) (net.Conn, error) {
	switch {
	case region != "ap-northeast-1" || instance != "i-0123456789abcdef0":
		return nil, ErrInstanceMissing
	case port != 8080:
		return nil, ErrInstancePortClosed
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", r.address)
}

// The web server gets what the client sent, without the credentials of this
// simulator, and its answer cannot act on the origin of this simulator.
func TestEC2WebPassesPlainHTTP(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/large") {
			_, _ = w.Write(make([]byte, ec2WebAnswer+1))
			return
		}
		if r.URL.Path == "/status" {
			c, _, _ := w.(http.Hijacker).Hijack()
			_, _ = io.WriteString(c, "HTTP/1.1 099 Odd\r\nContent-Length: 0\r\n\r\n")
			_ = c.Close()
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Set-Cookie", "session=guest")
		w.WriteHeader(418)
		_, _ = io.WriteString(w, strings.Join([]string{r.Method, r.Host, r.RequestURI, r.Header.Get("Content-Type"), r.Header.Get("X-Simulator-Token"), r.Header.Get("Cookie"), strings.Join(r.TransferEncoding, ""), string(body)}, "|"))
	}))
	defer site.Close()
	gateway := &Gateway{Stacks: &StackStore{instanceRuntime: dialedInstanceRuntime{address: site.Listener.Addr().String()}}}
	call := func(method, target, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1"+target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Simulator-Token", "secret")
		r.Header.Set("Cookie", "simulator=secret")
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		return w
	}
	const instance = "/_ec2/ap-northeast-1/i-0123456789abcdef0/"
	w := call("POST", instance+"8080/api/v1/a%2Fb?x=1&x=2", `{"a":1}`)
	if want := `POST|i-0123456789abcdef0.simulator.invalid:8080|/api/v1/a%2Fb?x=1&x=2|application/json||||{"a":1}`; w.Code != 418 || w.Body.String() != want {
		t.Fatal(w.Code, w.Body)
	}
	if h := w.Header(); h.Get("Set-Cookie") != "" || h.Get("Content-Type") != "application/octet-stream" || h.Get("Content-Disposition") == "" {
		t.Fatal(h)
	}
	if w = call("POST", instance+"8080/", ""); !strings.HasSuffix(w.Body.String(), "|/|application/json||||") {
		t.Fatal(w.Body)
	}
	if w = call("GET", instance+"8080", ""); !strings.HasPrefix(w.Body.String(), "GET|i-0123456789abcdef0.simulator.invalid:8080|/|") {
		t.Fatal(w.Body)
	}
	for _, test := range []struct {
		method, target, body string
		status               int
	}{
		{"GET", instance + "8080/large", "", 502},
		{"GET", instance + "8080/status", "", 502},
		{"POST", instance + "8080/", strings.Repeat("a", 256<<10+1), 413},
		{"GET", instance + "22/", "", 504},
		{"GET", "/_ec2/ap-northeast-1/i-00000000000000000/8080/", "", 404},
		{"GET", "/_ec2/ap-northeast-1/i-0123456789abcdef0/0/", "", 400},
		{"TRACE", instance + "8080/", "", 400},
		{"GET", "/_ec2/nowhere/i-0123456789abcdef0/8080/", "", 400},
	} {
		if w = call(test.method, test.target, test.body); w.Code != test.status || !strings.Contains(w.Body.String(), "Message") {
			t.Error(test.method, test.target, w.Code, w.Body)
		}
	}
	gateway.Stacks = nil
	if w = call("GET", instance+"8080/", ""); w.Code != 404 {
		t.Fatal(w.Code)
	}
}

func TestInstanceMetadataHops(t *testing.T) {
	for _, test := range []struct {
		options any
		hops    uint8
	}{
		{nil, 0},
		{map[string]any{}, 2},
		{map[string]any{"HttpTokens": "required", "HttpEndpoint": "enabled", "HttpPutResponseHopLimit": 1}, 1},
		{map[string]any{"HttpPutResponseHopLimit": "64"}, 64},
		{map[string]any{"HttpPutResponseHopLimit": 65}, 0},
		{map[string]any{"HttpTokens": "optional"}, 0},
		{map[string]any{"HttpEndpoint": "disabled"}, 0},
		{map[string]any{"Other": "x"}, 0},
	} {
		hops, err := instanceMetadataHops(map[string]any{"MetadataOptions": test.options})
		if hops != test.hops || (err == nil) != (test.hops != 0) {
			t.Error(test.options, hops, err)
		}
	}
	if hops, err := instanceMetadataHops(nil); hops != 2 || err != nil {
		t.Error(hops, err)
	}
}
