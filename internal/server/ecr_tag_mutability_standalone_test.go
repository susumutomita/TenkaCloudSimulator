package server

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestECRTagMutabilityStandaloneProfilesUseOnlySupportedBoundAddresses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		address net.Addr
		options ProviderConfig
		want    bool
	}{
		{name: "no address"},
		{name: "IPv4", address: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4566}, want: true},
		{name: "IPv6", address: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 4566}, want: true},
		{name: "no allocated port", address: &net.TCPAddr{IP: net.ParseIP("127.0.0.1")}},
		{name: "default HTTP", address: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 80}},
		{name: "default TLS", address: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 443}},
		{name: "wildcard", address: &net.TCPAddr{IP: net.ParseIP("0.0.0.0"), Port: 4566}},
		{name: "non-TCP", address: &net.UnixAddr{Name: "/unused/local", Net: "unix"}},
		{name: "Battle config", address: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4566},
			options: ProviderConfig{battleCapabilities: http.NotFoundHandler()}},
		{name: "owned PostgreSQL config", address: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4566},
			options: ProviderConfig{ownedPostgres: &ownedPostgresOperator{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := standaloneECRListener(tc.options, tc.address).IsValid(); got != tc.want {
				t.Fatalf("standalone ECR bound eligibility = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestECRTagMutabilityStandaloneDefaultEmbeddingAndUnsupportedPortStayUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		compose func(string) (http.Handler, func() error, error)
	}{
		{"existing embedding", New},
		{"default-port composition", func(path string) (http.Handler, func() error, error) {
			// Do not bind a privileged OS port in tests. Exercise the actual
			// unsupported-address composition, then serve ordinary APIs.
			return NewAuthenticatedStandaloneOnListener(path, DefaultProviderConfig(), &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 80})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers, closeState, err := tc.compose(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := closeState(); err != nil {
					t.Error(err)
				}
			})
			access, err := NewAccess(providers, ecrHTTPFixtureOperator, false)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(access)
			t.Cleanup(server.Close)
			f := &ecrHTTPFixture{t: t, server: server}
			f.client = f.newClient()
			f.login(f.client, ecrHTTPFixtureOperator)
			capabilities, err := f.client.Get(f.server.URL + "/_simulator/v1/capabilities")
			if err != nil {
				t.Fatal(err)
			}
			defer capabilities.Body.Close()
			var manifest map[string]any
			if err := json.NewDecoder(io.LimitReader(capabilities.Body, 256<<10)).Decode(&manifest); err != nil {
				t.Fatalf("decode full standalone capability manifest: %v", err)
			}
			services, _ := manifest["services"].(map[string]any)
			catalog, _ := services["catalog"].(map[string]any)
			if _, present := catalog["ecrTagMutabilityProfile"]; capabilities.StatusCode != http.StatusOK || present || catalog["descriptors"] != catalogDescriptorsPath {
				t.Fatal("embedding or unsupported address changed existing catalog discovery")
			}
			notMounted := f.call(f.client, http.MethodGet, ecrHTTPFixturePath(ecrHTTPFixtureRegion), "", nil)
			if notMounted.status != http.StatusNotFound || notMounted.header.Get("ETag") != "" {
				t.Fatalf("unexpected private route in excluded composition: %d", notMounted.status)
			}
			f.create(ecrHTTPFixtureRegion)
			f.delete(ecrHTTPFixtureRegion)
		})
	}
}
