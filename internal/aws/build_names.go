package aws

import (
	"context"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// A build in AWS reaches the public addresses of the account: distributions,
// APIs and the sign-in pages of user pools, with a program or with a browser
// that it starts. Here these addresses exist on this computer only, so the
// build host serves them on the loopback of the container.

// siteNames holds these addresses as the container calls them: a host name, or
// 127.0.0.1 with a port for a service that the computer itself has there.
type siteNames struct {
	present atomic.Pointer[map[string]http.Handler]
}

// buildLoopback is the host of the services that have no name.
const buildLoopback = "127.0.0.1"

// buildZones are the names that a certificate for these services needs.
func (r *ServiceRoutes) buildZones() (zones []string) {
	if r.namesDistributions() {
		zones = append(zones, "*."+distributionZone)
	}
	if r.BrowserEnabled() {
		zones = append(zones, "*"+apiZone, "*"+signInZone)
	}
	if len(zones) != 0 {
		zones = append(zones, buildLoopback)
	}
	return zones
}

// buildEntries returns the APIs and the sign-in domains.
func (b *BrowserEndpoints) buildEntries() map[string]http.Handler {
	entries := map[string]http.Handler{}
	for name, id := range b.apis {
		entries[name] = b.forPages(b.emulator.below("/_aws/execute-api/" + id))
	}
	for name, domain := range b.domains {
		entries[name] = b.forPages(b.emulator.below("/" + domain))
	}
	return entries
}

// forPages gives the requests of a page to the entry for browsers. The AWS
// Emulator refuses a page of another origin, and it completes no SAML sign-in.
// Every other request brings its own credentials, as in AWS, and the API or the
// user pool decides about them.
func (b *BrowserEndpoints) forPages(program http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origins := r.Header.Values("Origin")
		page := len(origins) == 1 && b.origins[strings.TrimPrefix(origins[0], "https://")] != ""
		signIn := b.signIn != "" && b.domains[r.Host] != "" && r.Method == http.MethodGet &&
			(r.URL.Path == "/logout" || r.URL.Path == "/oauth2/authorize" && r.URL.Query().Has("identity_provider"))
		if page || signIn {
			b.ServeHTTP(w, r)
			return
		}
		program.ServeHTTP(w, r)
	})
}

// buildSignIns are the services that a sign-in leads a browser to.
func (r *ServiceRoutes) buildSignIns() map[string]http.Handler {
	found := map[string]http.Handler{}
	if address, ok := strings.CutPrefix(r.signInOrigin, "https://"); ok && r.signIn != nil {
		found[address] = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			// The connection comes from the loopback of the container.
			request = request.Clone(request.Context())
			request.RemoteAddr = net.JoinHostPort(buildLoopback, "1")
			r.signIn.ServeHTTP(w, request)
		})
	}
	if r.entra != (entraDirectory{}) {
		if address, err := r.entra.address(); err == nil {
			found[address] = &httputil.ReverseProxy{
				Rewrite: func(p *httputil.ProxyRequest) {
					p.Out.URL.Scheme, p.Out.URL.Host, p.Out.URL.RawQuery = "https", address, p.In.URL.RawQuery
				},
				Transport: r.entra, ErrorLog: log.New(io.Discard, "", 0),
			}
		}
	}
	return found
}

// Rounds of follow, one for each second. The inventory of the APIs and sign-in
// domains takes one request for each user pool.
const entryRounds = 3

// follow reads the addresses until ctx ends. A build can create one and call
// it. learn gets every new one.
func (s *siteNames) follow(ctx context.Context, routes *ServiceRoutes, learn func([]string)) {
	known := map[string]bool{}
	var sites, entries map[string]http.Handler
	for round := 0; ; round++ {
		// Without the names of Tenka, the API returns the loopback addresses.
		if routes.namesDistributions() || routes.viewers {
			if present, err := routes.emulator.viewerInventory(ctx, routes.naming()); err == nil {
				sites = map[string]http.Handler{}
				for name, id := range present {
					sites[name] = routes.emulator.site(id)
				}
			}
		}
		if routes.BrowserEnabled() && round%entryRounds == 0 {
			if inventory, err := routes.BrowserInventory(ctx); err == nil {
				entries = inventory.buildEntries()
				maps.Copy(entries, routes.buildSignIns())
			}
		}
		present := map[string]http.Handler{}
		maps.Copy(present, entries)
		maps.Copy(present, sites)
		s.present.Store(&present)
		names := slices.DeleteFunc(slices.Sorted(maps.Keys(present)), func(name string) bool { return known[name] })
		for _, name := range names {
			known[name] = true
		}
		if len(names) != 0 {
			learn(names)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// or serves these addresses, and every other one with next.
func (s *siteNames) or(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if present := s.present.Load(); present != nil && (*present)[r.Host] != nil {
			(*present)[r.Host].ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
