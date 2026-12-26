package aws

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

const (
	tideRegistry = "000000000000.dkr.ecr.us-east-1.localhost"
	tideOfficial = "000000000000.dkr.ecr.us-east-1.amazonaws.com"
)

// repositoryAnswer is the DescribeRepositories answer of the AWS Emulator.
func repositoryAnswer(uri string) string {
	if uri == "" {
		return `{"repositories":[]}`
	}
	return `{"repositories":[{"repositoryName":"tides","repositoryUri":"` + uri + `"}]}`
}

// tideEmulator answers DescribeRepositories with a URI, and all else by serve.
func tideEmulator(t *testing.T, uri string, serve http.HandlerFunc) *localEmulator {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") == "AmazonEC2ContainerRegistry_V20150921.DescribeRepositories" {
			_, _ = io.WriteString(w, repositoryAnswer(uri))
			return
		}
		serve(w, r)
	}))
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	return &localEmulator{host: server.Listener.Addr().String(), key: "operator", secret: "synthetic", transport: transport}
}

func TestTheRegistryIsNamedByItsRepositories(t *testing.T) {
	none := func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "", http.StatusTeapot) }
	for uri, port := range map[string]int{tideRegistry + ":45489/tides": 45489, tideRegistry + "/tides": 443} {
		registry, err := tideEmulator(t, uri, none).registry(t.Context(), "us-east-1")
		if err != nil || registry.name != tideRegistry || registry.port != port || registry.official != tideOfficial {
			t.Errorf("%s: %+v, %v", uri, registry, err)
		}
	}
	for _, name := range []string{"registry.localhost", "1.dkr.ecr.us-east-1.localhost"} {
		registry, err := tideEmulator(t, name+":5000/tides", none).registry(t.Context(), "us-east-1")
		if err != nil || registry.official != "" || registry.serves("") {
			t.Errorf("%s has no account and Region: %+v, %v", name, registry, err)
		}
	}
	if registry, err := tideEmulator(t, "", none).registry(t.Context(), "us-east-1"); registry != nil || err != nil {
		t.Errorf("a Region without a repository: %+v, %v", registry, err)
	}
	for _, uri := range []string{"tides", tideRegistry + ":0/tides", tideRegistry + ":70000/tides", "a b/tides"} {
		if _, err := tideEmulator(t, uri, none).registry(t.Context(), "us-east-1"); err == nil {
			t.Errorf("%s was accepted", uri)
		}
	}
	broken := tideEmulator(t, "", none)
	broken.host = "127.0.0.1:1"
	if _, err := broken.registry(t.Context(), "us-east-1"); err == nil {
		t.Error("an emulator that does not answer has a registry")
	}
}

func TestTheRelayServesOnlyTheRegistry(t *testing.T) {
	var seen []string
	registry, err := tideEmulator(t, tideRegistry+":45489/tides", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, fmt.Sprint(r.Method, " ", r.Host, r.URL, " ", r.Header.Get("Authorization"), " ", r.Header.Get("X-Amz-Target"), " ", string(body)))
		w.Header().Set("Docker-Content-Digest", "sha256:0")
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "manifest")
	}).registry(t.Context(), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	ask := func(method, host, target, body string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://"+host+target, strings.NewReader(body))
		for i := 0; i < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		registry.ServeHTTP(w, r)
		return w
	}
	const host, manifest, token = tideRegistry + ":45489", "/v2/tides/high/manifests/low", "Basic dGlkZQ=="
	for reason, refused := range map[string][]string{
		"another path":               {host, "/", "Authorization", token},
		"an API of AWS":              {host, "/v2/apis", "Authorization", token},
		"a path without a /":         {host, "/v2", "Authorization", token},
		"a signature":                {host, manifest, "Authorization", "AWS4-HMAC-SHA256 Credential=a"},
		"two authorizations":         {host, manifest, "Authorization", token, "Authorization", "AWS4-HMAC-SHA256 Credential=a"},
		"a signed query":             {host, manifest + "?X-Amz-Algorithm=AWS4-HMAC-SHA256", "Authorization", token},
		"an unclear query":           {host, manifest + "?a;x-amz-algorithm=AWS4-HMAC-SHA256", "Authorization", token},
		"another host":               {"forecasts.s3.amazonaws.com", manifest, "Authorization", token},
		"another port":               {tideRegistry + ":1", manifest, "Authorization", token},
		"no port":                    {tideRegistry, manifest, "Authorization", token},
		"another account":            {"111111111111.dkr.ecr.us-east-1.amazonaws.com", manifest, "Authorization", token},
		"another Region":             {"000000000000.dkr.ecr.eu-west-1.amazonaws.com", manifest, "Authorization", token},
		"the port of the other name": {tideOfficial + ":45489", manifest, "Authorization", token},
		"a path that goes up":        {host, "/v2/tides/../../restapis/manifests/low", "Authorization", token},
		"a path that hides it":       {host, "/v2/tides%2f..%2f..%2frestapis/manifests/low", "Authorization", token},
	} {
		if w := ask("GET", refused[0], refused[1], "", refused[2:]...); w.Code != http.StatusNotFound || len(seen) != 0 {
			t.Fatalf("%s: %d, %v", reason, w.Code, seen)
		}
	}
	// Some clients send the token only after this answer.
	if w := ask("POST", host, "/v2/tides/high/blobs/uploads/", ""); w.Code != http.StatusUnauthorized || len(seen) != 0 || w.Header().Get("WWW-Authenticate") != `Basic realm="https://`+host+`/",service="ecr.amazonaws.com"` {
		t.Errorf("no authorization: %d %v, %v", w.Code, w.Header(), seen)
	}
	if w := ask("PUT", strings.ToUpper(host), manifest, "{}", "Authorization", token, "X-Amz-Target", "Other.Operation", "Connection", "Authorization"); w.Code != http.StatusAccepted || w.Body.String() != "manifest" || w.Header().Get("Docker-Content-Digest") != "sha256:0" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	ask("GET", host, "/v2/", "")
	if want := []string{"PUT " + host + manifest + " " + token + "  {}", "GET " + host + "/v2/   "}; !slices.Equal(seen, want) {
		t.Errorf("%q", seen)
	}
	seen = nil
	ask("PUT", strings.ToUpper(tideOfficial), manifest, "{}", "Authorization", token)
	if want := []string{"PUT " + tideOfficial + manifest + " " + token + "  {}"}; !slices.Equal(seen, want) {
		t.Errorf("under the name in AWS: %q", seen)
	}
	registry.official = ""
	registry.port = 443
	seen = nil
	if ask("GET", tideRegistry, "/v2/", ""); !slices.Equal(seen, []string{"GET " + tideRegistry + "/v2/   "}) {
		t.Errorf("%q", seen)
	}
}

func TestABuildReachesTheRegistryUnderBothNames(t *testing.T) {
	const port = 45489
	for name, test := range map[string]struct {
		uri      string
		mapped   []string // by --build-host
		prepare  func(*buildHost)
		names    []string
		services map[string]string // the service that answers at a host and port
	}{
		"a local name": {uri: tideRegistry + ":45489/tides", names: []string{tideRegistry, tideOfficial},
			services: map[string]string{tideRegistry + ":45489": "registry", tideOfficial: "registry", "tides.example": "none"}},
		"a mapped host at the same port": {uri: tideRegistry + ":45489/tides", mapped: []string{"tides.example"}, names: []string{"tides.example", tideRegistry, tideOfficial},
			services: map[string]string{tideRegistry + ":45489": "registry", tideOfficial: "registry", "tides.example": "mapped", "other.example": "none"}},
		"a mapped name of the registry": {uri: tideRegistry + ":45489/tides", mapped: []string{tideOfficial}, names: []string{tideOfficial, tideRegistry},
			services: map[string]string{tideRegistry + ":45489": "registry", tideOfficial: "mapped"}},
		"a mapped local name": {uri: tideRegistry + ":45489/tides", mapped: []string{tideRegistry}, names: []string{tideRegistry, tideOfficial},
			services: map[string]string{tideRegistry + ":45489": "registry", tideRegistry: "mapped", tideOfficial: "registry"}},
		"the name in AWS": {uri: tideOfficial + "/tides", names: []string{tideOfficial}, services: map[string]string{tideOfficial: "registry"}},
		"a registry without an account": {uri: "registry.localhost:45489/tides", names: []string{"registry.localhost"},
			services: map[string]string{"registry.localhost:45489": "registry"}},
		"no repository": {names: []string{}},
		"a build without a Docker daemon": {uri: tideRegistry + ":45489/tides", names: []string{},
			prepare: func(h *buildHost) { h.order.Privileged = false }},
		"a registry of Tenka": {uri: tideRegistry + ":45489/tides", names: []string{},
			prepare: func(h *buildHost) { h.builds.routes.external["ecr"] = false }},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := dockerBuild(t, nil)
			h.builds.routes.external["ecr"] = true
			h.builds.routes.emulator = tideEmulator(t, test.uri, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "registry") })
			other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "mapped") }))
			t.Cleanup(other.Close)
			ca := filepath.Join(t.TempDir(), "ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Certificate().Raw}), 0o600); err != nil {
				t.Fatal(err)
			}
			h.builds.hosts = map[string]buildHostTarget{}
			for _, mapped := range test.mapped {
				h.builds.hosts[mapped] = buildHostTarget{address: other.Listener.Addr().String(), ca: ca}
			}
			if test.prepare != nil {
				test.prepare(h)
			}
			hosts, err := h.hosts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(hosts.names, test.names) && len(hosts.names)+len(test.names) != 0 {
				t.Errorf("names %q", hosts.names)
			}
			hosts.zones = []string{"*.tides.example"}
			if !slices.Equal(hosts.certified(), append([]string{"*.tides.example"}, hosts.names...)) {
				t.Errorf("certified %q", hosts.certified())
			}
			if (len(test.services) == 0) != (len(hosts.services) == 0) {
				t.Errorf("services %v", hosts.services)
			}
			for host, want := range test.services {
				service := hosts.services[443]
				if strings.HasSuffix(host, ":45489") {
					service = hosts.services[port]
				}
				w := httptest.NewRecorder()
				service.ServeHTTP(w, httptest.NewRequest("GET", "https://"+host+"/v2/", nil))
				if got := w.Body.String(); got != want && (want != "none" || w.Code < 400) {
					t.Errorf("%s: %d %s", host, w.Code, got)
				}
			}
		})
	}
}

func TestABuildWithoutAnAnswerAboutTheRegistryFails(t *testing.T) {
	h, _, _ := dockerBuild(t, nil)
	h.builds.routes.external["ecr"] = true
	h.builds.routes.emulator = tideEmulator(t, tideRegistry+":0/tides", nil)
	var failure *catalog.BuildFailure
	if _, err := h.hosts(t.Context()); !errors.As(err, &failure) || failure.Code != "CLIENT_ERROR" {
		t.Error(err)
	}
}

func TestTheContainerFindsTheRegistryOnItself(t *testing.T) {
	h, dir, _ := dockerBuild(t, map[string]string{"dockerd": "exit 1", "docker": "exit 1", "sleep": "exit 0"})
	if _, err := h.role(t.Context()); err != nil { // The emulator below knows no role.
		t.Fatal(err)
	}
	h.builds.routes.external["ecr"] = true
	h.builds.routes.emulator = tideEmulator(t, tideRegistry+":45489/tides", nil)
	_, _ = h.Open(t.Context()) // The host of this test may keep port 443 to itself.
	args, _ := os.ReadFile(filepath.Join(dir, "run"))
	if want := "\n--add-host\n" + tideRegistry + ":127.0.0.1\n--add-host\n" + tideOfficial + ":127.0.0.1\n--entrypoint\n"; !strings.Contains(string(args), want) {
		t.Errorf("engine arguments:\n%s", args)
	}
}

func TestTheRelaySplitsALayer(t *testing.T) {
	const start = "/v2/tides/blobs/uploads/"
	var stored bytes.Buffer
	var seen []string
	next, full, away, host := 0, false, false, tideRegistry+":45489"
	registry, err := tideEmulator(t, tideRegistry+":45489/tides", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, fmt.Sprintf("%s %s %d%s", r.Method, r.URL, len(body), r.Header.Get("Content-Range")))
		if len(body) > 16<<20 || r.Header.Get("Authorization") != "Basic dGlkZQ==" || r.Host != host || full && stored.Len() != 0 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		stored.Write(body)
		next++
		if w.Header().Set("Location", start+"part-"+strconv.Itoa(next)); away {
			w.Header().Set("Location", "/2015-03-31/functions/tides")
		}
		w.Header().Set("Range", "0-"+strconv.Itoa(stored.Len()-1))
		w.WriteHeader(http.StatusCreated)
	}).registry(t.Context(), "us-east-1")
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, target, place string, body io.Reader) *httptest.ResponseRecorder {
		stored.Reset()
		seen, next = nil, 0
		r := httptest.NewRequest(method, "https://"+strings.ToUpper(host)+target, body)
		r.Header.Set("Authorization", "Basic dGlkZQ==")
		if place != "" {
			r.Header.Set("Content-Range", place)
		}
		w := httptest.NewRecorder()
		registry.ServeHTTP(w, r)
		return w
	}
	layer := bytes.Repeat([]byte("tide wave"), 20<<20/9)
	size := len(layer) - 16<<20
	for _, tc := range []struct {
		method, target, place string
		size                  int
		want                  []string
	}{
		{"PATCH", start + "a", "", len(layer), []string{"PATCH " + start + "a 8388608", "PATCH " + start + "part-1 8388608", "PATCH " + start + "part-2 " + strconv.Itoa(size)}},
		{"PUT", start + "a?digest=sha256:1", "", len(layer), []string{"PATCH " + start + "a 8388608", "PATCH " + start + "part-1 8388608", "PUT " + start + "part-2?digest=sha256%3A1 " + strconv.Itoa(size)}},
		{"PATCH", start + "a", "0-20", 16 << 20, []string{"PATCH " + start + "a 8388608", "PATCH " + start + "part-1 8388608"}},
		{"PATCH", start + "a", "0-8", 9, []string{"PATCH " + start + "a 90-8"}},
		{"PUT", start + "a?digest=sha256:1", "", 0, []string{"PUT " + start + "a?digest=sha256%3A1 0"}},
	} {
		w := send(tc.method, tc.target, tc.place, bytes.NewReader(layer[:tc.size]))
		if w.Code != http.StatusCreated || !slices.Equal(seen, tc.want) || !bytes.Equal(stored.Bytes(), layer[:tc.size]) {
			t.Errorf("%s of %d bytes: %d, %v", tc.method, tc.size, w.Code, seen)
		}
		if got := w.Header().Get("Location"); got != start+"part-"+strconv.Itoa(len(tc.want)) {
			t.Errorf("the client continues at %s", got)
		}
	}
	host = tideOfficial
	if w := send("PATCH", start+"a", "", bytes.NewReader(layer)); w.Code != http.StatusCreated || !bytes.Equal(stored.Bytes(), layer) {
		t.Errorf("%d under the name in AWS, %v", w.Code, seen)
	}
	// No answer leads the relay to another API behind the same endpoint.
	away = true
	if w := send("PATCH", start+"a", "", bytes.NewReader(layer[:9<<20])); w.Code != http.StatusCreated || !slices.Equal(seen, []string{"PATCH " + start + "a 8388608", "PATCH " + start + "a 1048576"}) {
		t.Errorf("%d after an answer with another path, %v", w.Code, seen)
	}
	away = false
	// A refused part ends the upload.
	full = true
	if w := send("PATCH", start+"a", "", bytes.NewReader(layer)); w.Code != http.StatusRequestEntityTooLarge || len(seen) != 2 {
		t.Errorf("%d, %v", w.Code, seen)
	}
	registry.emulator.host = "127.0.0.1:1"
	if w := send("PATCH", start+"a", "", bytes.NewReader(layer)); w.Code != http.StatusBadGateway {
		t.Errorf("%d without an emulator", w.Code)
	}
	if w := send("PATCH", start+"a", "", iotest.ErrReader(errors.New("gone"))); w.Code != http.StatusBadRequest || len(seen) != 0 {
		t.Errorf("%d for an incomplete layer, %v", w.Code, seen)
	}
	t.Setenv("TMPDIR", t.TempDir()+"/none")
	if w := send("PATCH", start+"a", "", bytes.NewReader(layer)); w.Code != http.StatusInsufficientStorage || len(seen) != 0 {
		t.Errorf("%d without a place for the copy, %v", w.Code, seen)
	}
}

// dockerBuild is a build in privileged mode whose image has these commands.
func dockerBuild(t *testing.T, commands map[string]string) (*buildHost, string, func() []seenRequest) {
	t.Helper()
	h, dir, seen := weatherBuild(t, nodeAgent(t), time.Hour, nil)
	bin := t.TempDir()
	for name, script := range commands {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	h.order.Privileged = true
	return h, dir, seen
}

func TestAPrivilegedBuildHasADockerDaemon(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "started")
	h, dir, _ := dockerBuild(t, map[string]string{"dockerd": "echo $SSL_CERT_FILE > " + mark, "docker": "test -s " + mark, "sleep": "exec /bin/sleep 0.05", "chmod": "echo $@ >> " + mark + ".modes; exit 1"})
	if _, err := h.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "run"))
	if !strings.Contains(string(args), "\n--user\n0\n--privileged\n--volume\n/var/lib/docker\n--entrypoint\n") {
		t.Errorf("engine arguments:\n%s", args)
	}
	if bundle, _ := os.ReadFile(mark); strings.TrimSpace(string(bundle)) != agentCABundle {
		t.Errorf("the daemon trusts %s", bundle)
	}
	if modes, _ := os.ReadFile(mark + ".modes"); string(modes) != "u+r /etc/shadow\n" {
		t.Errorf("chmod %s", modes)
	}
}

func TestADockerDaemonThatDoesNotStart(t *testing.T) {
	h, _, _ := dockerBuild(t, map[string]string{"dockerd": "exit 1", "docker": "exit 1", "sleep": "exit 0", "tail": "echo no cgroups"})
	var failure *catalog.BuildFailure
	if _, err := h.Open(t.Context()); !errors.As(err, &failure) || !strings.Contains(failure.Message, "Docker daemon") {
		t.Error(err)
	}
}
