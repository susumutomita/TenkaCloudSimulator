package aws

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// freeAddress is an address of this machine that nothing serves.
func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestAFunctionURLAnswersAtItsAddress(t *testing.T) {
	address, fromTemplate, taken := freeAddress(t), freeAddress(t), ""
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2021-10-31/functions/deck/url":
			_, _ = io.WriteString(w, `{"FunctionUrl":"https://`+address+`/_aws/lambda-url/0a1b/","AuthType":"AWS_IAM"}`)
		case "/2021-10-31/functions/pier/url":
			_, _ = io.WriteString(w, `{"FunctionUrl": "https://`+fromTemplate+`/_aws/lambda-url/0a1c/"}`)
		case "/2021-10-31/functions/quay/urls":
			_, _ = io.WriteString(w, `{"FunctionUrlConfigs":[{"FunctionUrl":"https://`+taken+`/"},{"FunctionUrl":"https://192.0.2.1:4433/"}]}`)
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, r.Method+" "+r.Host+" "+r.RequestURI+" "+r.Header.Get("Authorization"))
		}
	}))
	defer server.Close()
	taken = server.Listener.Addr().String()
	emulator := &localEmulator{host: taken, key: "example", secret: "synthetic", transport: server.Client().Transport.(*http.Transport).Clone()}
	routes := namingRoutes(emulator)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"}}}
	ask := func(address, path, host string) (int, string) {
		r, _ := http.NewRequest("POST", "https://"+address+path, strings.NewReader("x"))
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 x")
		if host != "" {
			r.Host = host
		}
		resp, err := client.Do(r)
		if err != nil {
			return 0, ""
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	read := func(path string) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", path, nil)
		send := func() (*http.Response, error) {
			return emulator.invoke(r.Context(), "us-east-1", "lambda", "GET", path, "", "", nil)
		}
		if !routes.finish(w, r, sdkSignature{service: "lambda", region: "us-east-1"}, roleGrant{}, nil, send) || w.Code != http.StatusOK {
			t.Fatal(path, w.Code)
		}
	}
	read("/2021-10-31/functions/deck/url")
	if status, _ := ask(address, "/", ""); status != 0 {
		t.Fatal("served without ServeEmulatorAddresses")
	}
	stop := routes.ServeEmulatorAddresses(server.TLS.Certificates[0])
	read("/2021-10-31/functions/deck/url")
	read("/2021-10-31/functions/deck/url")
	read("/2021-10-31/functions/quay/urls") // An address that somebody serves, and one of another machine.
	if _, _, err := (&provisionChannel{emulator: emulator}).callFunctionURL(t.Context(), "us-east-1", http.MethodPost, functionURLAddress{name: "pier"}, nil); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ address, path, host, want string }{
		{address, "/", "", "403 POST " + address + " / AWS4-HMAC-SHA256 x"},
		{address, "/_aws/lambda-url/0a1b/deck?next=https://example.test", "", "403 POST " + address + " /_aws/lambda-url/0a1b/deck?next=https%3A//example.test AWS4-HMAC-SHA256 x"},
		{address, "/_next/static", "", "403 POST " + address + " /_next/static AWS4-HMAC-SHA256 x"},
		{address, "/_aws/cloudfront/PIER1/", "", "400 Invalid function URL request\n"},
		{address, "/", fromTemplate, "400 Invalid function URL request\n"},
		{fromTemplate, "/", "", "403 POST " + fromTemplate + " / AWS4-HMAC-SHA256 x"},
	} {
		status, body := ask(test.address, test.path, test.host)
		if got := strings.TrimSpace(http.StatusText(status)); status == 0 || !strings.HasSuffix(test.want, body) || !strings.HasPrefix(test.want, map[string]string{"Forbidden": "403", "Bad Request": "400"}[got]) {
			t.Errorf("%s %s: %d %q", test.address, test.path, status, body)
		}
	}
	if len(emulator.addresses.open) != 2 {
		t.Error(emulator.addresses.open)
	}
	stop()
	if status, _ := ask(address, "/", ""); status != 0 {
		t.Error("served after its end", status)
	}
	var none *ServiceRoutes
	none.ServeEmulatorAddresses(tls.Certificate{})()
}

func TestTheRegistryAnswersAtItsAddress(t *testing.T) {
	const token = "Basic dGlkZQ=="
	address := freeAddress(t)
	_, port, _ := net.SplitHostPort(address)
	uri := "000000000000.dkr.ecr.us-east-1.localhost:" + port
	var hosts []string
	emulator := tideEmulator(t, uri+"/tides", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".CreateRepository") {
			_, _ = io.WriteString(w, `{}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		hosts = append(hosts, r.Method+" "+r.Host+" "+r.Header.Get("Authorization")+" "+string(body))
		w.WriteHeader(http.StatusAccepted)
	})
	routes := namingRoutes(emulator)
	own := httptest.NewTLSServer(nil)
	defer own.Close()
	defer routes.ServeEmulatorAddresses(own.TLS.Certificates[0])()
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Amz-Target", "AmazonEC2ContainerRegistry_V20150921.CreateRepository")
	send := func() (*http.Response, error) {
		return emulator.invoke(r.Context(), "us-east-1", "ecr", "POST", "/", cognitoMedia, r.Header.Get("X-Amz-Target"), []byte(`{}`))
	}
	if w := httptest.NewRecorder(); !routes.finish(w, r, sdkSignature{service: "ecr", region: "us-east-1"}, roleGrant{}, nil, send) || w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	routes.finish(httptest.NewRecorder(), r, sdkSignature{service: "ecr", region: "us-east-1"}, roleGrant{}, nil, send)
	if len(emulator.addresses.open) != 1 || len(emulator.addresses.registries) != 2 || !emulator.addresses.regions["us-east-1"] {
		t.Errorf("%+v", emulator.addresses.registries)
	}
	client := own.Client()
	client.Transport.(*http.Transport).TLSClientConfig.ServerName = "example.com"
	for _, test := range []struct {
		host, token string
		status      int
		realm, sent string
	}{
		{"localhost:" + port, "", http.StatusUnauthorized, `Basic realm="https://localhost:` + port + `/",service="ecr.amazonaws.com"`, ""},
		{uri, "", http.StatusUnauthorized, `Basic realm="https://` + uri + `/",service="ecr.amazonaws.com"`, ""},
		{"localhost:" + port, token, http.StatusAccepted, "", "PATCH " + uri + " " + token + " wave"},
		{uri, token, http.StatusAccepted, "", "PATCH " + uri + " " + token + " wave"},
		{"registry.example.com", token, http.StatusNotFound, "", ""},
	} {
		hosts = nil
		r, _ := http.NewRequest("PATCH", "https://"+address+"/v2/tides/blobs/uploads/a", strings.NewReader("wave"))
		r.Host = test.host
		if test.token != "" {
			r.Header.Set("Authorization", test.token)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != test.status || resp.Header.Get("WWW-Authenticate") != test.realm || strings.Join(hosts, "\n") != test.sent {
			t.Errorf("%s %q: %d %q %q", test.host, test.token, resp.StatusCode, resp.Header.Get("WWW-Authenticate"), hosts)
		}
	}
}
