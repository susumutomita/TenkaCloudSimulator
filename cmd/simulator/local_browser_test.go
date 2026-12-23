package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func TestBrowserEndpointProfileOnlyNamesLocalResources(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"reading-room.example.invalid", "checkout.example.invalid"}
	cert, err := browserCert(key, names)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || leaf.IsCA || leaf.VerifyHostname(names[0]) != nil || leaf.VerifyHostname("other.example.invalid") == nil {
		t.Fatal("unexpected certificate scope")
	}
	curl, rules := browserSettings(names, "127.0.0.1:22345")
	for _, h := range names {
		if !strings.Contains(curl, h+":443:127.0.0.1:22345") || !strings.Contains(rules, "MAP "+h+":443 127.0.0.1:22345") {
			t.Fatal("missing endpoint mapping")
		}
	}
	if !strings.Contains(curl, "::127.0.0.1:1") || !strings.Contains(rules, "MAP * ~NOTFOUND") || strings.Contains(curl, "insecure") {
		t.Fatal("client settings allow fallback")
	}
	// A browser that already runs learns no rule of a name that appears later.
	for _, zone := range []string{"execute-api.us-east-1.amazonaws.com", "auth.us-east-1.amazoncognito.com", "cloudfront.net"} {
		later := strings.Index(rules, "MAP *."+zone+":443 127.0.0.1:22345, ")
		if later < 0 || later > strings.Index(rules, "MAP * ~NOTFOUND") {
			t.Errorf("no rule for %s before the last one: %s", zone, rules)
		}
	}
}

func TestFederatedSignInHasItsOwnPinnedAddress(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := browserCert(key, []string{"books.example.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	emulator, sdk := filepath.Join(t.TempDir(), "4567"), t.TempDir()
	if err := os.Mkdir(emulator, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"ca.pem":               pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.Certificate[0]}),
		"emulator_credentials": []byte("[default]\naws_access_key_id = EMULATORONLY\naws_secret_access_key = synthetic-secret\n"),
	} {
		if err := os.WriteFile(filepath.Join(emulator, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open := func(flags ...string) *aws.ServiceRoutes {
		routes, err := aws.NewServiceRoutes(append(flags, "*=aws-emulator", "browser.endpoints=aws-emulator", "cloudfront.viewers=aws-emulator"), emulator)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(routes.Close)
		return routes
	}
	foreign := filepath.Join(sdk, signInFile)
	if err := os.WriteFile(foreign, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if ca, stop, err := startFederatedSignIn(sdk, open(), key); err != nil || ca != nil || errors.Join(stop(), removeBrowserFiles(sdk)) != nil {
		t.Fatal("the emulator's own sign-in needs no address", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal("a file that no sign-in wrote is gone:", err)
	}
	ca, stop, err := startFederatedSignIn(sdk, open("cognito.federation=tenka"), key)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := os.ReadFile(filepath.Join(sdk, signInFile))
	if err != nil || !strings.HasPrefix(string(origin), "https://127.0.0.1:") {
		t.Fatalf("published origin %q, %v", origin, err)
	}
	block, _ := pem.Decode(ca)
	pin, err := browserPin(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := browserPin(authority.Certificate[0]); err != nil || pin != other {
		t.Fatal("the address needs a second browser pin", err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}}
	response, err := client.Get(strings.TrimSpace(string(origin)) + "/books/unknown")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound || response.Header.Get("X-TenkaCloud-Simulator") != "true" {
		t.Fatalf("status %d", response.StatusCode)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(sdk); err != nil || len(entries) != 0 {
		t.Fatalf("left %v, %v", entries, err)
	}
}

// Whoever stops the simulator learns that a sign-in did not end in time.
func TestAnUnfinishedSignInIsReportedAtTheEnd(t *testing.T) {
	backend := httptest.NewTLSServer(http.NotFoundHandler())
	defer backend.Close()
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	emulator, sdk := filepath.Join(t.TempDir(), port), filepath.Join(t.TempDir(), "sdk")
	if err := os.Mkdir(emulator, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"ca.pem":               pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: backend.Certificate().Raw}),
		"emulator_credentials": []byte("[default]\naws_access_key_id = EMULATORONLY\naws_secret_access_key = synthetic-secret\n"),
	} {
		if err := os.WriteFile(filepath.Join(emulator, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	routes, err := aws.NewServiceRoutes([]string{"*=aws-emulator", "browser.endpoints=aws-emulator", "cloudfront.viewers=aws-emulator", "cognito.federation=tenka"}, emulator)
	if err != nil {
		t.Fatal(err)
	}
	defer routes.Close()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, cleanup, err := localSDKListener(l, sdk, strings.Repeat("t", 32), routes)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := os.ReadFile(filepath.Join(sdk, signInFile))
	if err != nil {
		t.Fatal(err)
	}
	// A sign-in waits for the rest of an answer that never arrives. The server
	// asks for the rest when the sign-in reads it.
	host := strings.TrimPrefix(strings.TrimSpace(string(origin)), "https://")
	browser, err := tls.Dial("tcp4", host, &tls.Config{InsecureSkipVerify: true}) // The test above checks the certificate.
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	if _, err := io.WriteString(browser, "POST /books/saml2/idpresponse HTTP/1.1\r\nHost: "+host+"\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 9\r\nExpect: 100-continue\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(browser).ReadString('\n'); err != nil || !strings.Contains(line, " 100 ") {
		t.Fatalf("answered %q, %v", line, err)
	}
	before := signInShutdown
	defer func() { signInShutdown = before }()
	signInShutdown = 50 * time.Millisecond
	if err := cleanup(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the end reported %v", err)
	}
	if _, err := os.Stat(sdk); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the files are still there: %v", err)
	}
}

// The end of the simulator ends every wait, but not a sign-in that has changed
// a user pool.
func TestTheSignInListenerFinishesAChange(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := browserCert(key, nil, net.IPv4(127, 0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, restored := make(chan struct{}), false
	stop := serveSignIn(l, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		time.Sleep(100 * time.Millisecond) // the restoration
		restored = true
	}), certificate)
	t.Cleanup(func() { _ = stop() })
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}}
	wait := func(what string, end <-chan struct{}) {
		t.Helper()
		select {
		case <-end:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: nothing after twenty seconds", what)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if response, err := client.Get("https://" + l.Addr().String()); err == nil {
			_ = response.Body.Close()
		}
	}()
	wait("the sign-in", started)
	if err := stop(); err != nil || !restored {
		t.Fatalf("stopped before the restoration: %v", err)
	}
	wait("the answer", done)
	if _, err := net.Dial("tcp4", l.Addr().String()); err == nil {
		t.Fatal("the address is still open")
	}
}
