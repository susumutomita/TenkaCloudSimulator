package aws

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The AWS Emulator names ports of its own machine: one for each function URL and
// one for its container registry. That machine can be a container, which
// publishes no such port. Tenka then serves the same address on this machine. It
// learns the address from an answer of the emulator, as every caller does.

const emulatorAddressLimit = 256

type emulatorAddresses struct {
	mu   sync.Mutex
	open map[string]*http.Server // nil unless ServeEmulatorAddresses
	leaf tls.Certificate
	// registries are those of all Regions by the host in a request.
	registries map[string]*emulatorRegistry
	regions    map[string]bool // whose registry is known
}

// ServeEmulatorAddresses serves the addresses that the emulator names until its
// result is called. An address that is in use stays with its owner, for example
// with an emulator on this machine.
func (r *ServiceRoutes) ServeEmulatorAddresses(cert tls.Certificate) func() {
	if r == nil || r.emulator == nil {
		return func() {}
	}
	a := &r.emulator.addresses
	a.mu.Lock()
	defer a.mu.Unlock()
	a.open, a.leaf, a.registries, a.regions = map[string]*http.Server{}, cert, map[string]*emulatorRegistry{}, map[string]bool{}
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, server := range a.open {
			_ = server.Close()
		}
		a.open = nil
	}
}

// lacks reports whether nobody serves an address of this machine yet.
func (a *emulatorAddresses) lacks(address string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.open != nil && a.open[address] == nil && len(a.open) < emulatorAddressLimit
}

func (a *emulatorAddresses) serve(address string, handler http.Handler) {
	if !a.lacks(address) {
		return
	}
	// Some systems let a second program listen on one of the addresses that the
	// first one has.
	if other, err := net.DialTimeout("tcp4", address, time.Second); err == nil {
		_ = other.Close()
		return
	}
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open == nil {
		_ = listener.Close()
		return
	}
	// An answer can be a stream, so there is no limit for the whole request.
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 4 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	a.open[address] = server
	go func() {
		_ = server.Serve(tls.NewListener(listener, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{a.leaf}}))
	}()
}

// namesFunctionURL reports whether the answer to a request to the Lambda API can
// have a function URL.
func namesFunctionURL(path string) bool {
	return strings.HasPrefix(path, "/2021-10-31/functions/") && (strings.HasSuffix(path, "/url") || strings.HasSuffix(path, "/urls"))
}

var functionURLAnswer = regexp.MustCompile(`"FunctionUrl"\s*:\s*"https://(127\.0\.0\.1:[1-9][0-9]{3,4})/`)

// serveFunctionURLs serves the function URLs in an answer of the Lambda API.
func (e *localEmulator) serveFunctionURLs(answer []byte) {
	for _, found := range functionURLAnswer.FindAllSubmatch(answer, -1) {
		address := string(found[1])
		forward := e.below("", nil)
		// The emulator finds the function by the Host header. No other part of the
		// emulator can be reached here.
		e.addresses.serve(address, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != address || strings.HasPrefix(r.URL.Path, "/_aws/") && !strings.HasPrefix(r.URL.Path, "/_aws/lambda-url/") {
				http.Error(w, "Invalid function URL request", http.StatusBadRequest)
				return
			}
			forward.ServeHTTP(w, r)
		}))
	}
}

// serveRegistry serves the container registry of a Region, whose name in the URI
// of a repository belongs to this machine. The registries of all Regions share
// one port. As localhost, a client reaches the first one.
func (e *localEmulator) serveRegistry(ctx context.Context, region string) {
	a := &e.addresses
	a.mu.Lock()
	unknown := a.open != nil && !a.regions[region]
	a.mu.Unlock()
	if !unknown {
		return
	}
	registry, err := e.registry(ctx, region)
	if err != nil || registry == nil || !strings.HasSuffix(registry.name, ".localhost") {
		return
	}
	port := strconv.Itoa(registry.port)
	a.mu.Lock()
	a.regions[region] = true
	if a.registries["localhost:"+port] == nil {
		registry.local = "localhost:" + port
		a.registries[registry.local] = registry
	}
	a.registries[strings.ToLower(registry.authority())] = registry
	a.mu.Unlock()
	a.serve("127.0.0.1:"+port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		registry := a.registries[strings.ToLower(r.Host)]
		a.mu.Unlock()
		if registry == nil {
			http.Error(w, "not a request for the container registry", http.StatusNotFound)
			return
		}
		registry.ServeHTTP(w, r)
	}))
}
