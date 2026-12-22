package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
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
	if ca, stop, err := startFederatedSignIn(sdk, open(), key); err != nil || ca != nil || stop() != nil {
		t.Fatal("the emulator's own sign-in needs no address", err)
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
	if err := errors.Join(stop(), removeBrowserFiles(sdk)); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(sdk); err != nil || len(entries) != 0 {
		t.Fatalf("left %v, %v", entries, err)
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
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if response, err := client.Get("https://" + l.Addr().String()); err == nil {
			_ = response.Body.Close()
		}
	}()
	<-started
	if err := stop(); err != nil || !restored {
		t.Fatalf("stopped before the restoration: %v", err)
	}
	<-done
	if _, err := net.Dial("tcp4", l.Addr().String()); err == nil {
		t.Fatal("the address is still open")
	}
}
