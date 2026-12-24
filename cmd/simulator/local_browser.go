package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

// browserPoll is the time between two looks at the resources. Tests shorten it.
var browserPoll = 3 * time.Second

type browserSnapshot struct {
	names   []string
	pages   []string
	cert    tls.Certificate
	handler *aws.BrowserEndpoints
	entra   aws.EntraSignIn
}

// The server has no CA signing authority. Only a per-run end-entity
// certificate is pinned in the private client configuration.
func browserCert(key *ecdsa.PrivateKey, names []string, addresses ...net.IP) (tls.Certificate, error) {
	n, err := localSSOCertSerial()
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: "TenkaCloud isolated local services"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(8 * time.Hour), DNSNames: names, IPAddresses: addresses, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

func writeBrowserFile(dir, name string, data []byte) error {
	file, err := os.CreateTemp(dir, ".next-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil && name == openBrowserFile {
		err = file.Chmod(0o700)
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, name))
}

// browserSettings gives the names to the listener at addr, and every other name
// to the one at outside, if there is one.
func browserSettings(names []string, addr, outside string) (string, string) {
	var curl strings.Builder
	var rules []string
	for _, name := range names {
		fmt.Fprintf(&curl, "connect-to = \"%s:443:%s\"\n", name, addr)
		rules = append(rules, "MAP "+name+":443 "+addr)
	}
	// A browser reads its rules once, and most names appear after its start. The
	// listener refuses those that no local resource has.
	for _, zone := range aws.BrowserZones {
		rules = append(rules, "MAP *."+zone+":443 "+addr)
	}
	if outside != "" {
		rules = append(rules, "MAP *:443 "+outside)
	}
	// Unknown names fail closed. Keep numeric loopback connections unchanged.
	fmt.Fprintf(&curl, "noproxy = \"%s\"\nconnect-to = \"127.0.0.1::127.0.0.1:\"\nconnect-to = \"::127.0.0.1:1\"\n", strings.Join(append([]string{"127.0.0.1"}, names...), ","))
	rules = append(rules, "MAP * ~NOTFOUND", "EXCLUDE 127.0.0.1")
	return curl.String(), strings.Join(rules, ", ")
}

func startBrowserEndpoints(dir string, routes *aws.ServiceRoutes, ca []byte, viewer tls.Certificate) (func() error, error) {
	if !routes.BrowserEnabled() {
		return func() error { return nil }, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	viewerPin, err := browserPin(viewer.Certificate[0])
	if err != nil {
		return nil, err
	}
	backend, err := routes.BrowserBackendLeaf(context.Background())
	if err != nil {
		return nil, err
	}
	backendPin, err := browserPin(backend)
	if err != nil {
		return nil, err
	}
	viewerPin += "," + backendPin
	signInCA, stopSignIn, err := startFederatedSignIn(dir, routes, key)
	if err != nil {
		return nil, err
	}
	ca = append(slices.Clone(ca), signInCA...)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, errors.Join(err, stopSignIn(), removeBrowserFiles(dir))
	}
	outside, stopOutside, err := startBrowserOutside(routes.BrowserOutside())
	if err != nil {
		return nil, errors.Join(err, l.Close(), stopSignIn(), removeBrowserFiles(dir))
	}
	var current atomic.Pointer[browserSnapshot]
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := current.Load()
		if s == nil {
			w.WriteHeader(503)
			return
		}
		s.handler.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	listener := tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if s := current.Load(); s != nil && slices.Contains(s.names, h.ServerName) {
			return &s.cert, nil
		}
		return nil, errors.New("unregistered local service")
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(listener) }()
	go func() {
		defer close(done)
		told := map[string]bool{}
		ticker := time.NewTicker(browserPoll)
		defer ticker.Stop()
		for {
			call, stop := context.WithTimeout(ctx, 8*time.Second)
			b, e := routes.BrowserInventory(call)
			stop()
			if e == nil {
				names := b.Names()
				slices.Sort(names)
				old := current.Load()
				s := &browserSnapshot{names: names, pages: b.Pages(), handler: b, entra: routes.EntraSignIn()}
				known := old != nil && slices.Equal(names, old.names)
				switch {
				case known:
					s.cert = old.cert
				case len(names) > 0:
					s.cert, e = browserCert(key, names)
				case len(s.pages) == 0: // A page alone needs no certificate for a name.
					s = nil
				}
				// The local Entra directory can start or restart at any time.
				if e == nil && s != nil && (!known || s.entra != old.entra || !slices.Equal(s.pages, old.pages)) {
					e = publishBrowserConfig(dir, l.Addr().String(), outside, ca, viewerPin, s)
				}
				if e == nil {
					for _, page := range newPages(s, told) {
						routes.ReportPage(page, filepath.Join(dir, openBrowserFile))
					}
					current.Store(s)
				}
			}
			if e != nil {
				current.Store(nil)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() error {
		cancel()
		stopOutside()
		failure := errors.Join(srv.Close(), stopSignIn())
		_ = listener.Close() // Serve can have ended before it took the listener.
		<-done
		return errors.Join(failure, removeBrowserFiles(dir))
	}, nil
}

// startBrowserOutside returns the address that leads to public hosts.
func startBrowserOutside(way *aws.BrowserOutside) (address string, stop func(), err error) {
	if way == nil {
		return "", func() {}, nil
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); way.Serve(ctx, l) }()
	return l.Addr().String(), func() { cancel(); <-done }, nil
}

func removeBrowserFiles(dir string) error {
	return removeFiles(dir, ".curlrc", "browser.pem", "browser-rules", "browser-pins", "browser-pages", openBrowserFile)
}

// openBrowserFile is a program for the operator that uses the other files.
const openBrowserFile = "open-browser"

//go:embed open-browser.sh
var openBrowser []byte

// newPages returns the pages that were not told before.
func newPages(s *browserSnapshot, told map[string]bool) (pages []string) {
	if s == nil {
		return nil
	}
	for _, page := range s.pages {
		if !told[page] {
			told[page] = true
			pages = append(pages, page)
		}
	}
	return pages
}

func removeFiles(dir string, names ...string) error {
	var result error
	for _, name := range names {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func publishBrowserConfig(dir, addr, outside string, ca []byte, viewerPin string, s *browserSnapshot) error {
	curl, rules := browserSettings(s.names, addr, outside)
	bundle, pins := slices.Clone(ca), viewerPin
	for _, der := range s.cert.Certificate {
		pin, err := browserPin(der)
		if err != nil {
			return err
		}
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
		pins += "," + pin
	}
	bundle = append(bundle, s.entra.CA...)
	if s.entra.Pins != "" {
		pins += "," + s.entra.Pins
	}
	for _, v := range []struct {
		name string
		data []byte
	}{{"browser.pem", bundle}, {"browser-rules", []byte(rules)}, {"browser-pins", []byte(pins)}, {"browser-pages", []byte(strings.Join(s.pages, "\n") + "\n")}, {openBrowserFile, openBrowser}, {".curlrc", []byte(curl)}} {
		if err := writeBrowserFile(dir, v.name, v.data); err != nil {
			return err
		}
	}
	return nil
}
