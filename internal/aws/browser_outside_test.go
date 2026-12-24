package aws

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// outsideRun serves the way out, and leads every public name to host.
func outsideRun(t *testing.T, host string) (address string, asked func() []string, stop func()) {
	t.Helper()
	routes := &ServiceRoutes{browser: true, entra: entraDirectory{path: "/tide"}}
	if routes.BrowserOutside() != nil {
		t.Fatal("the way out is open before anybody opens it")
	}
	routes.LetBrowserOut()
	way := routes.BrowserOutside()
	var mu sync.Mutex
	var names []string
	way.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		names = append(names, address)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, network, host)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); way.Serve(ctx, l) }()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the way out does not end")
		}
	}
	t.Cleanup(stop)
	return l.Addr().String(), func() []string { mu.Lock(); defer mu.Unlock(); return names }, stop
}

func TestABrowserReachesPublicHostsWithTheirOwnCertificates(t *testing.T) {
	host := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Host+" "+string(text))
	}))
	defer host.Close()
	address, asked, _ := outsideRun(t, host.Listener.Addr().String())
	roots := x509.NewCertPool()
	roots.AddCert(host.Certificate()) // for example.com
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}}}
	defer client.CloseIdleConnections()
	text := strings.Repeat("tide", 1<<18)
	response, err := client.Post("https://www.example.org/table", "text/plain", strings.NewReader(text))
	if err == nil {
		t.Error("the browser does not check the host's certificate")
		_ = response.Body.Close()
	}
	response, err = client.Post("https://example.com/table", "text/plain", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if body, err := io.ReadAll(response.Body); err != nil || string(body) != "example.com "+text {
		t.Errorf("%d bytes, %v", len(body), err)
	}
	if names := asked(); len(names) != 2 || names[0] != "www.example.org:443" || names[1] != "example.com:443" {
		t.Errorf("asked for %v", names)
	}
}

func TestTheWayOutOfABrowserLeadsOnlyToPublicNames(t *testing.T) {
	address, asked, _ := outsideRun(t, "127.0.0.1:1")
	for _, name := range []string{"", "localhost", "tide.localhost", "tide.invalid", "quay.s3.eu-west-1.amazonaws.com", "d1.cloudfront.net", "login.microsoftonline.com", "graph.microsoft.com"} {
		if connection, err := tls.Dial("tcp4", address, &tls.Config{ServerName: name, InsecureSkipVerify: true}); err == nil {
			_ = connection.Close()
			t.Errorf("%q has an answer", name)
		}
	}
	plain, err := net.Dial("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	_, _ = io.WriteString(plain, "GET / HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if answer, _ := io.ReadAll(plain); len(answer) != 0 {
		t.Errorf("an answer without TLS: %q", answer)
	}
	if names := asked(); len(names) != 0 {
		t.Errorf("asked for %v", names)
	}
	if (&ServiceRoutes{}).BrowserOutside() != nil || (*ServiceRoutes)(nil).BrowserOutside() != nil {
		t.Error("a way out without a browser")
	}
	closed := &ServiceRoutes{}
	if closed.LetBrowserOut(); closed.BrowserOutside() != nil {
		t.Error("a way out without browser endpoints")
	}
}

func TestTheWayOutOfABrowserEndsWithItsConnections(t *testing.T) {
	host := httptest.NewTLSServer(http.NotFoundHandler())
	defer host.Close()
	address, _, stop := outsideRun(t, host.Listener.Addr().String())
	silent, err := net.Dial("tcp4", address) // names no host
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	open, err := tls.Dial("tcp4", address, &tls.Config{ServerName: "example.com", InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	stop()
	for name, c := range map[string]net.Conn{"silent": silent, "open": open} {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var late net.Error
		if _, err := c.Read(make([]byte, 1)); err == nil || errors.As(err, &late) && late.Timeout() {
			t.Errorf("the %s connection stays: %v", name, err)
		}
	}
}
