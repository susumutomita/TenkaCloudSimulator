package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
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
	curl, rules := browserSettings(names, "127.0.0.1:22345", "")
	for _, h := range names {
		if !strings.Contains(curl, h+":443:127.0.0.1:22345") || !strings.Contains(rules, "MAP "+h+":443 127.0.0.1:22345") {
			t.Fatal("missing endpoint mapping")
		}
	}
	if !strings.Contains(curl, "::127.0.0.1:1") || !strings.Contains(rules, "MAP * ~NOTFOUND") || strings.Contains(curl, "insecure") {
		t.Fatal("client settings allow fallback")
	}
	if strings.Contains(rules, "MAP *:443") {
		t.Error("public hosts are open without a way to them")
	}
	_, open := browserSettings(names, "127.0.0.1:22345", "127.0.0.1:22346")
	if want := strings.Replace(rules, "MAP * ~NOTFOUND", "MAP *:443 127.0.0.1:22346, MAP * ~NOTFOUND", 1); open != want {
		t.Errorf("rules with public hosts: %s, not %s", open, want)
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
	if _, err := os.Stat(filepath.Join(sdk, companionFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a simulator with choices of its operator changes its neighbours: %v", err)
	}
	companion := open("cognito.federation=tenka")
	companion.LinkInvitedUsers(func(cognitoidp.Link) {})
	beside := filepath.Join(t.TempDir(), "sdk")
	if err := os.Mkdir(beside, 0o700); err != nil {
		t.Fatal(err)
	}
	_, leave, err := startFederatedSignIn(beside, companion, key)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(filepath.Dir(beside))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if !besideSimulator(root) || leave() != nil || besideSimulator(root) {
		t.Error("the neighbours of a companion do not know when it runs")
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

// followedBrowser publishes the browser files of an emulator with one website and
// these REST APIs. It returns the directory around that of the files.
func followedBrowser(t *testing.T, apis string) (parent, sdk string, report *reportedLines) {
	t.Helper()
	before := browserPoll
	browserPoll = 20 * time.Millisecond
	t.Cleanup(func() { browserPoll = before })
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2020-05-31/distribution":
			_, _ = io.WriteString(w, `<DistributionList><IsTruncated>false</IsTruncated><Quantity>1</Quantity><Items><DistributionSummary><Id>EDGEX1</Id><Enabled>true</Enabled><DomainName>127.0.0.1:43210</DomainName><Origins><Items><Origin><S3OriginConfig/></Origin></Items></Origins></DistributionSummary></Items></DistributionList>`)
		case "/restapis":
			_, _ = io.WriteString(w, `{"item":[`+apis+`]}`)
		case "/v2/apis":
			_, _ = io.WriteString(w, `{"items":[]}`)
		default:
			_, _ = io.WriteString(w, `{"UserPools":[]}`)
		}
	}))
	t.Cleanup(backend.Close)
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	emulator := filepath.Join(t.TempDir(), port)
	parent = privateNeighbourhood(t)
	sdk = filepath.Join(parent, "sdk")
	authority := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: backend.Certificate().Raw})
	if err := os.Mkdir(emulator, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"ca.pem":               authority,
		"emulator_credentials": []byte("[default]\naws_access_key_id = EMULATORONLY\naws_secret_access_key = synthetic-secret\n"),
	} {
		if err := os.WriteFile(filepath.Join(emulator, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	routes, err := aws.NewServiceRoutes([]string{"*=aws-emulator", "browser.endpoints=aws-emulator", "cloudfront.viewers=aws-emulator"}, emulator)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(routes.Close)
	routes.UseNeighbours(parent)
	report = &reportedLines{}
	routes.ReportProgress(report)
	stop, err := startBrowserEndpoints(sdk, routes, authority, tls.Certificate{Certificate: [][]byte{backend.Certificate().Raw}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	})
	return parent, sdk, report
}

// A website has its own address, so a browser needs no certificate for a name.
func TestAWebsiteAloneIsPublished(t *testing.T) {
	_, sdk, report := followedBrowser(t, "")
	want := "[progress] https://127.0.0.1:43210/ is published. A browser that reaches it: " + filepath.Join(sdk, openBrowserFile) + "\n"
	for end := time.Now().Add(10 * time.Second); report.String() != want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%q, not %q", report.String(), want)
		}
	}
	if called, _, err := openedBrowser(t, sdk, "0"); err != nil || !slices.Contains(called, "https://127.0.0.1:43210/") {
		t.Errorf("%v, %q", err, called)
	}
	curl, err := os.ReadFile(filepath.Join(sdk, ".curlrc"))
	if err != nil || !strings.Contains(string(curl), "noproxy = \"127.0.0.1\"\n") {
		t.Errorf("%v, %q", err, curl)
	}
}

// A browser that has only the published files opens the sign-in page of the
// local Entra directory, whenever that directory starts.
func TestTheBrowserFilesFollowTheLocalEntraDirectory(t *testing.T) {
	parent, sdk, report := followedBrowser(t, `{"id":"books12345"}`)
	// wait returns the published files once their list of pins has this length.
	wait := func(pins int) (list []string, roots *x509.CertPool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			text, err := os.ReadFile(filepath.Join(sdk, "browser-pins"))
			bundle, _ := os.ReadFile(filepath.Join(sdk, "browser.pem"))
			if list = strings.Split(string(text), ","); err == nil && len(list) == pins {
				roots = x509.NewCertPool()
				roots.AppendCertsFromPEM(bundle)
				return list, roots
			}
		}
		t.Fatalf("%d pins, not %d", len(list), pins)
		return nil, nil
	}
	without, _ := wait(3)
	for _, run := range []string{"first", "second"} {
		t.Run(run, func(t *testing.T) {
			lines := startEntra(t, "entra-graph", "serve", "--directory", filepath.Join(parent, "graph"))
			var record signInRecord
			if _, err := lines.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if line, err := lines.ReadString('\n'); err != nil || json.Unmarshal([]byte(line), &record) != nil {
				t.Fatal("no sign-in", err)
			}
			pins, roots := wait(4)
			page, err := url.Parse(record.SignInURL)
			if err != nil {
				t.Fatal(err)
			}
			connection, err := tls.Dial("tcp4", page.Host, &tls.Config{RootCAs: roots})
			if err != nil {
				t.Fatal("the published CAs do not certify the sign-in page:", err)
			}
			defer connection.Close()
			if served, err := browserPin(connection.ConnectionState().PeerCertificates[0].Raw); err != nil || !slices.Contains(pins, served) {
				t.Errorf("the sign-in page has the pin %s, not one of %v: %v", served, pins, err)
			}
		})
		if after, _ := wait(3); !slices.Equal(after, without) {
			t.Errorf("after the end of the directory: %v, not %v", after, without)
		}
	}
	// A provider of one application needs its pin, too.
	var record struct{ TLSPin string }
	if err := json.NewDecoder(startEntra(t, "entra-saml", "--wait-for-sp", "--fixture-dir", filepath.Join(parent, "saml"))).Decode(&record); err != nil {
		t.Fatal(err)
	}
	if pins, _ := wait(4); record.TLSPin == "" || pins[3] != record.TLSPin {
		t.Errorf("%v do not end with %q", pins, record.TLSPin)
	}
	if want := "[progress] https://127.0.0.1:43210/ is published. A browser that reaches it: " + filepath.Join(sdk, openBrowserFile) + "\n"; report.String() != want {
		t.Errorf("%q, not once %q", report.String(), want)
	}
	if called, _, err := openedBrowser(t, sdk, "0"); err != nil || !slices.Contains(called, "https://127.0.0.1:43210/") || !slices.ContainsFunc(called, func(arg string) bool { return strings.HasSuffix(arg, ","+record.TLSPin) }) {
		t.Errorf("%v, %q", err, called)
	}
}

type reportedLines struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *reportedLines) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(data)
}

func (l *reportedLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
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
