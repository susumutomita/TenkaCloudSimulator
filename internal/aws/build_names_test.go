package aws

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestABuildReachesAPIsAndSignInDomains(t *testing.T) {
	const api, domain, console = "deck7berth" + apiZone, "harbour" + signInZone, "127.0.0.1:34779"
	// One distribution has a name. The other one serves static content and keeps
	// its address on this computer.
	list := strings.NewReplacer("Quantity>1", "Quantity>2", "</Items></DistributionList>",
		"<DistributionSummary><Id>QUAY2</Id><Enabled>true</Enabled><DomainName>"+console+"</DomainName><Origins><Items><Origin><S3OriginConfig/></Origin></Items></Origins></DistributionSummary></Items></DistributionList>").Replace(pierList)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch target := r.Header.Get("X-Amz-Target"); {
		case r.URL.Path == viewerListPath:
			_, _ = io.WriteString(w, list)
		case r.URL.Path == "/restapis":
			_, _ = io.WriteString(w, `{"item":[{"id":"closed1api","disableExecuteApiEndpoint":true}]}`)
		case r.URL.Path == "/v2/apis":
			_, _ = io.WriteString(w, `{"items":[{"apiId":"deck7berth","protocolType":"HTTP"}]}`)
		case strings.HasSuffix(target, ".ListUserPools"):
			_, _ = io.WriteString(w, `{"UserPools":[{"Id":"us-east-1_Crew"}]}`)
		case strings.HasSuffix(target, ".DescribeUserPool"):
			_, _ = io.WriteString(w, `{"UserPool":{"Id":"us-east-1_Crew","Domain":"harbour"}}`)
		default:
			body, _ := io.ReadAll(r.Body)
			_, _ = fmt.Fprintf(w, "%s %s %s %s%s", r.Method, r.RequestURI, r.Header.Get("Authorization"), body, r.Header.Get("Origin"))
		}
	}))
	defer server.Close()
	routes := namingRoutes(&localEmulator{host: server.Listener.Addr().String(), key: "example", secret: "synthetic", transport: server.Client().Transport.(*http.Transport).Clone()})
	routes.staticAddresses = true
	const signIn = "127.0.0.1:41001"
	routes.federation = true
	if _, err := routes.OpenFederatedSignIn("https://" + signIn); err != nil {
		t.Fatal(err)
	}
	login := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s %s %s%s", r.Host, r.RequestURI, r.Header.Get("Origin"), r.Header.Get("X-Forwarded-For"))
	}))
	defer login.Close()
	entra, directory := login.Listener.Addr().String(), t.TempDir()
	for name, content := range map[string]string{"endpoint": login.URL + "\n", "ca.pem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: login.Certificate().Raw}))} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	routes.entra = entraDirectory{path: directory}
	if zones := routes.buildZones(); !slices.Equal(zones, []string{"*.cloudfront.net", "*" + apiZone, "*" + signInZone, "127.0.0.1"}) {
		t.Error(zones)
	}
	if zones := (&ServiceRoutes{}).buildZones(); len(zones) != 0 {
		t.Errorf("without the browser entry: %v", zones)
	}
	var sites siteNames
	ctx, cancel := context.WithCancel(t.Context())
	var following sync.WaitGroup
	defer following.Wait()
	defer cancel()
	learned := make(chan []string, 8)
	following.Go(func() { sites.follow(ctx, routes, func(names []string) { learned <- names }) })
	select {
	case names := <-learned:
		want := []string{signIn, console, entra, api, domain, pierName}
		slices.Sort(want)
		if !slices.Equal(names, want) {
			t.Errorf("a disabled endpoint has no name: %v", names)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no name was learned")
	}
	handler := sites.or(http.NotFoundHandler())
	for _, test := range []struct{ method, host, path, credentials, body, want string }{
		{"GET", console, "/index.html", "", "", "GET /_aws/cloudfront/QUAY2/index.html  "},
		{"POST", domain, "/oauth2/token", "Basic Y3JldzpleGFtcGxl", "grant_type=client_credentials", "POST /harbour/oauth2/token Basic Y3JldzpleGFtcGxl grant_type=client_credentials"},
		{"GET", api, "/boats/a%2Fb?deck=2", "Bearer synthetic", "", "GET /_aws/execute-api/deck7berth/boats/a%2Fb?deck=2 Bearer synthetic "},
		{"GET", "closed1api" + apiZone, "/", "", "", "404 page not found\n"},
	} {
		r := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		r.Host = test.host
		r.Header.Set("Authorization", test.credentials)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if got := w.Body.String(); got != test.want {
			t.Errorf("%s %s: %q", test.host, test.path, got)
		}
	}

	// A page of a viewer uses the entry for browsers: the emulator does not see
	// its origin, and a sign-in moves to the service provider of Tenka.
	page := func(method, host, path, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host, r.RemoteAddr, r.TLS = host, "pipe", &tls.ConnectionState{ServerName: strings.TrimSuffix(host, ":34779")}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	authorize := "/oauth2/authorize?identity_provider=crew&redirect_uri=https%3A%2F%2F127.0.0.1%3A34779%2Fcallback"
	if w := page("GET", domain, authorize, "", ""); w.Code != http.StatusFound || w.Header().Get("Location") != "https://"+signIn+"/harbour"+authorize {
		t.Errorf("sign-in: %d %v", w.Code, w.Header())
	}
	if w := page("GET", domain, "/logout?client_id=1&logout_uri=x", "", ""); w.Header().Get("Location") != "https://"+signIn+"/harbour/logout?client_id=1&logout_uri=x" {
		t.Errorf("sign-out: %d %v", w.Code, w.Header())
	}
	if w := page("GET", domain, "/oauth2/authorize?client_id=1", "", ""); w.Body.String() != "GET /harbour/oauth2/authorize?client_id=1  " {
		t.Errorf("the emulator serves its own sign-in page: %d %s", w.Code, w.Body)
	}
	if w := page("POST", api, "/boats", "https://"+console, `{}`); w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "POST /_aws/execute-api/deck7berth/boats") {
		t.Errorf("a page calls an API: %d %s", w.Code, w.Body)
	}
	if w := page("POST", api, "/boats", "https://other.example.test", `{}`); w.Body.String() != "POST /_aws/execute-api/deck7berth/boats  {}https://other.example.test" {
		t.Errorf("a program that names an origin: %d %s", w.Code, w.Body)
	}
	if w := page("POST", entra, "/tenant/saml2?a=%2F", "https://"+entra, "x"); w.Body.String() != entra+" /tenant/saml2?a=%2F https://"+entra {
		t.Errorf("sign-in page of Entra: %d %s", w.Code, w.Body)
	}
	if w := page("GET", signIn, "/harbour/oauth2/authorize", "", ""); w.Code == http.StatusForbidden || w.Code == http.StatusNotFound && w.Body.String() == "404 page not found\n" {
		t.Errorf("the service provider does not know the connection: %d %s", w.Code, w.Body)
	}
}
