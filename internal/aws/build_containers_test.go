package aws

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const fakeImageID = "sha256:0123456789012345678901234567890123456789012345678901234567890123"

// fakeEngine writes a command that knows one image. It runs the container's
// main process on this machine, without any isolation.
func fakeEngine(t *testing.T, run string) (engine, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake engine is a POSIX shell script")
	}
	dir = t.TempDir()
	engine = filepath.Join(dir, "engine")
	script := `#!/bin/sh
dir='` + dir + `'
case "$1" in
image)
  [ "$5" = weather:1 ] && echo ` + fakeImageID + ` && exit
  echo "No such image: $5" >&2; exit 1 ;;
run)
  for source; do :; done
  : > "$dir/run"
  for arg; do [ "$arg" = "$source" ] || printf '%s\n' "$arg" >> "$dir/run"; done
  env > "$dir/env"
  echo $$ > "$dir/pid"
  ` + run + ` ;;
cp)
  echo "$2" > "$dir/cp"
  tar -C "$dir/files" -cf - . ;;
rm)
  echo "$*" > "$dir/rm"
  kill -9 "$(cat "$dir/pid")" ;;
esac
`
	if err := os.WriteFile(engine, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return engine, dir
}

// nodeAgent runs the real main process with its files below the test's directory.
func nodeAgent(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("the main process of a build container needs node")
	}
	return `exec node -e "$(printf %s "$source" | sed "s#/codebuild/#$dir/#g")"`
}

const (
	codeBuildTrust = `{"Effect":"Allow","Principal":{"Service":"codebuild.amazonaws.com"},"Action":"sts:AssumeRole"}`
	operatorTrust  = `{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:user/emulator"},"Action":"sts:AssumeRole"}`
)

// trustAnswer is the GetRole answer for a role with these trust statements.
func trustAnswer(role string, statements ...string) (int, string) {
	document := url.PathEscape(`{"Version":"2012-10-17","Statement":[` + strings.Join(append(statements, operatorTrust), ",") + `]}`)
	return 200, "<GetRoleResponse><GetRoleResult><Role><Arn>" + role + "</Arn><AssumeRolePolicyDocument>" + document + "</AssumeRolePolicyDocument></Role></GetRoleResult></GetRoleResponse>"
}

type seenRequest struct{ target, path, session, body string }

// weatherBuild is a build host with a fake engine, a fake AWS Emulator that
// issues role sessions and a fake simulator endpoint.
func weatherBuild(t *testing.T, run string, lifetime time.Duration, answer http.HandlerFunc) (*buildHost, string, func() []seenRequest) {
	t.Helper()
	engine, dir := fakeEngine(t, run)
	issued := 0
	emulator := queryEmulator(t, func(form url.Values) (int, string) {
		if form.Get("Action") == "GetRole" {
			role := archiveRole
			if name := form.Get("RoleName"); name != "archive-build" {
				role = "arn:aws:iam::000000000000:role/" + name
			}
			return trustAnswer(role, codeBuildTrust)
		}
		if form.Get("RoleArn") != archiveRole || form.Get("DurationSeconds") != "3600" || !strings.HasPrefix(form.Get("RoleSessionName"), "AWSCodeBuild-") {
			return 403, "<Error/>"
		}
		issued++
		return 200, fmt.Sprintf("<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>ASIAWEATHER</AccessKeyId><SecretAccessKey>synthetic-key</SecretAccessKey><SessionToken>session-%d</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
			issued, time.Now().Add(lifetime).UTC().Format(time.RFC3339))
	})
	routes := &ServiceRoutes{external: map[string]bool{"codebuild": false, "iam": true, "sts": true}, emulator: emulator, roles: &emulatorRoleGrants{}}
	builds, err := NewContainerBuilds(BuildOptions{Engine: engine, Images: []string{"aws/codebuild/standard:7.0=weather:1"}}, routes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(builds.Close)
	var mu sync.Mutex
	var seen []seenRequest
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, seenRequest{r.Header.Get("X-Amz-Target"), r.Method + " " + r.URL.Path, r.Header.Get("X-Amz-Security-Token"), string(body)})
		mu.Unlock()
		if answer == nil {
			_, _ = io.WriteString(w, "{}")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		answer(w, r)
	}))
	t.Cleanup(front.Close)
	if err := builds.Attach(front.Listener.Addr().String(), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})); err != nil {
		t.Fatal(err)
	}
	// A real container has a loopback of its own.
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	builds.port = free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	h := builds.open(catalog.BuildOrder{Region: "us-east-1", Role: archiveRole, Project: "weather", ID: "weather:1f0c", Image: "aws/codebuild/standard:7.0", LogGroup: "forecasts", LogStream: "today"}).(*buildHost)
	t.Cleanup(h.Close)
	return h, dir, func() []seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]seenRequest{}, seen...)
	}
}

func TestContainerBuildOptions(t *testing.T) {
	engine, _ := fakeEngine(t, "exit 1")
	routed := &ServiceRoutes{external: map[string]bool{"codebuild": false}, emulator: &localEmulator{}, roles: &emulatorRoleGrants{}}
	image := []string{"aws/codebuild/standard:7.0=weather:1"}
	host := func(value string) BuildOptions {
		return BuildOptions{Engine: engine, Images: image, Hosts: []string{value}}
	}
	for want, tc := range map[string]struct {
		options BuildOptions
		routes  *ServiceRoutes
	}{
		"require --build-engine":      {BuildOptions{Images: image}, routed},
		"--build-privileged require":  {BuildOptions{Privileged: true}, routed},
		"absolute path":               {BuildOptions{Engine: "engine", Images: image}, routed},
		"at least one --build-image":  {BuildOptions{Engine: engine}, routed},
		"No such image: other:2":      {BuildOptions{Engine: engine, Images: []string{"a=other:2"}}, routed},
		"once for each name":          {BuildOptions{Engine: engine, Images: []string{image[0], image[0]}}, routed},
		"--build-network":             {BuildOptions{Engine: engine, Images: image, Network: "host"}, routed},
		"requires CodeBuild builds":   {BuildOptions{Engine: engine, Images: image}, &ServiceRoutes{external: map[string]bool{"codebuild": true}, emulator: &localEmulator{}, roles: &emulatorRoleGrants{}}},
		"requires CodeBuild builds i": {BuildOptions{Engine: engine, Images: image}, &ServiceRoutes{external: map[string]bool{"codebuild": false}, emulator: &localEmulator{}}},
		"requires CodeBuild build":    {BuildOptions{Engine: engine, Images: image}, nil},
		"--build-host must be":        {host("tides.example.test=http://127.0.0.1:9000,/ca.pem"), routed},
		"--build-host must be ":       {host("tides.example.test=https://127.0.0.1:9000/path,/ca.pem"), routed},
		"--build-host must be <":      {host("tides.example.test=https://127.0.0.1:9000"), routed},
		"--build-host must be <h":     {host("*.example.test=https://127.0.0.1:9000,/ca.pem"), routed},
		"service on 127.0.0.1":        {host("tides.example.test=https://192.0.2.1:9000,/ca.pem"), routed},
	} {
		if builds, err := NewContainerBuilds(tc.options, tc.routes); builds != nil || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", tc.options, err, want)
		}
	}
	none, err := NewContainerBuilds(BuildOptions{}, nil)
	var cfg catalog.Config
	none.Configure(&cfg)
	if none.Close(); none != nil || err != nil || cfg.BuildContainers != nil || none.Attach("", nil) != nil {
		t.Errorf("builds without an engine: %v, %v", none, err)
	}
	builds, err := NewContainerBuilds(host("tides.example.test=https://127.0.0.1:9000,/ca.pem"), routed)
	if err != nil || builds.images["aws/codebuild/standard:7.0"] != fakeImageID || builds.network != "none" || builds.hosts["tides.example.test"] != (buildHostTarget{"127.0.0.1:9000", "/ca.pem"}) {
		t.Fatalf("%+v, %v", builds, err)
	}
	if builds.Configure(&cfg); cfg.BuildContainers == nil {
		t.Error("the runner is not configured")
	}
	authority, _, err := hostCertificate([]string{"sky.example.test"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for address, ca := range map[string]string{"0.0.0.0:80": authority, "127.0.0.1:80": "", "[::1]:80": authority} {
		if builds.Attach(address, []byte(ca)) == nil {
			t.Errorf("the endpoint %s with a CA of %d bytes was accepted", address, len(ca))
		}
	}
	for port, inside := range map[string]int{"80": 80, "443": 20443, "9001": 20443} { // The container needs 443 and 9001.
		if err := builds.Attach("127.0.0.1:"+port, []byte(authority)); err != nil || builds.port != inside {
			t.Errorf("the container has the endpoint %s at port %d, %v", port, builds.port, err)
		}
	}
}

func TestBuildHostRunsCommandsForTheRole(t *testing.T) {
	h, dir, seen := weatherBuild(t, nodeAgent(t), time.Hour, nil)
	env, err := h.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The bundle of a container is an absolute path that this machine lacks.
	for _, name := range []string{"AWS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		if env[name] != agentCABundle {
			t.Errorf("%s is %q", name, env[name])
		}
	}
	if env["AWS_ENDPOINT_URL"] != "https://127.0.0.1:"+strconv.Itoa(h.builds.port) || env["AWS_REGION"] != "us-east-1" {
		t.Errorf("%v", env)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "run"))
	want := []string{"run", "--interactive", "--rm", "--pull=never", "--name", "tenkacloud-build-1f0c", "--network", "none", "--user", "0", "--entrypoint", "node", fakeImageID, "-e", ""}
	if string(args) != strings.Join(want, "\n") {
		t.Errorf("engine arguments:\n%s", args)
	}
	process, _ := os.ReadFile(filepath.Join(dir, "env"))
	for _, private := range []string{"synthetic-key", "session-1", env["AWS_CONTAINER_AUTHORIZATION_TOKEN"]} {
		if bytes.Contains(process, []byte(private)) || bytes.Contains(args, []byte(private)) {
			t.Error("a credential is visible in the engine process")
		}
	}
	work := filepath.Join(dir, "work")
	if err := h.Place(t.Context(), []catalog.BuildFile{{Path: work + "/a", Mode: 0o755, Directory: true}, {Path: work + "/a/tool", Mode: 0o755, Data: []byte("#!/bin/sh\necho placed $1\n")}, {Path: work + "/a/large", Mode: 0o600, Data: bytes.Repeat([]byte("x"), 3<<20)}}); err != nil {
		t.Fatal(err)
	}
	run := func(script string, env map[string]string, out io.Writer) int {
		t.Helper()
		code, err := h.Run(t.Context(), "/bin/sh", script, env, out)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	h.Hide("hunter2")
	if code := run("exec 2>&1; echo out; echo hunter2 >&2; printf unfinished; exit 4", nil, nil); code != 4 {
		t.Errorf("exit status %d", code)
	}
	var out bytes.Buffer
	if code := run(work+"/a/tool \"$NAME\"; wc -c < "+work+"/a/large; echo aside >&2", map[string]string{"NAME": "value"}, &out); code != 0 || strings.Join(strings.Fields(out.String()), " ") != "placed value 3145728" {
		t.Errorf("%d, %q", code, out.String())
	}
	if code := run("kill -9 $$", nil, nil); code != 137 {
		t.Errorf("exit status %d of a killed command", code)
	}
	if code, err := h.Run(t.Context(), "/no/such/shell", "", nil, nil); code != 127 || err != nil {
		t.Errorf("%d, %v", code, err)
	}
	// A background process does not hold the build.
	begun := time.Now()
	if code := run("sleep 30 & echo back", nil, nil); code != 0 || time.Since(begun) > 10*time.Second {
		t.Errorf("%d after %v", code, time.Since(begun))
	}
	// The scripts of the log share a shell until one ends it or brings an
	// environment. A script with a writer has its own.
	for i, step := range []struct {
		script string
		env    map[string]string
		code   int
	}{{"kept() { return 6; }", nil, 0}, {"kept", nil, 6}, {"kept; exit $(($? + 1))", nil, 7}, {"kept", nil, 127}, {"kept() { return $CODE; }", map[string]string{"CODE": "8"}, 0}, {"kept", nil, 8}, {"kept", map[string]string{"CODE": "9"}, 127}, {"exec 3>&1", nil, 0}, {"echo >&3", nil, 0}} {
		if code := run(step.script, step.env, nil); code != step.code {
			t.Errorf("step %d: exit status %d instead of %d", i, code, step.code)
		}
	}
	run("kept() { return 6; }", nil, nil)
	if code := run("kept", nil, io.Discard); code != 127 {
		t.Errorf("exit status %d of a script with a writer", code)
	}
	// The credential endpoint answers the build's token only.
	fetch := `curl --silent --write-out ' %{http_code}' --header "Authorization: $TOKEN" "$URI"`
	out.Reset()
	run(fetch, map[string]string{"TOKEN": env["AWS_CONTAINER_AUTHORIZATION_TOKEN"], "URI": env["AWS_CONTAINER_CREDENTIALS_FULL_URI"]}, &out)
	var got map[string]string
	body, status, _ := strings.Cut(out.String(), "\n ")
	if json.Unmarshal([]byte(body), &got) != nil || status != "200" || got["AccessKeyId"] != "ASIAWEATHER" || got["SecretAccessKey"] != "synthetic-key" || got["Token"] != "session-1" || got["Expiration"] == "" {
		t.Errorf("credentials: %s", out.String())
	}
	// A build that prints the answer, and its own token, prints no secret.
	run("exec 2>&1; "+fetch+`; echo; echo "token $TOKEN"`, map[string]string{"TOKEN": env["AWS_CONTAINER_AUTHORIZATION_TOKEN"], "URI": env["AWS_CONTAINER_CREDENTIALS_FULL_URI"]}, nil)
	out.Reset()
	run(fetch, map[string]string{"TOKEN": "guess", "URI": env["AWS_CONTAINER_CREDENTIALS_FULL_URI"]}, &out)
	if !strings.HasSuffix(out.String(), " 404") || strings.Contains(out.String(), "session") {
		t.Errorf("a wrong token: %s", out.String())
	}
	// Requests of the container reach the simulator's endpoint over its own TLS.
	out.Reset()
	run(`curl --silent --insecure --data-binary @`+work+`/a/large --header 'X-Amz-Target: from the container' "$URI/upload"`, map[string]string{"URI": env["AWS_ENDPOINT_URL"]}, &out)
	if out.String() != "{}" {
		t.Errorf("answer %q", out.String())
	}
	if err := os.MkdirAll(filepath.Join(dir, "files", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	files, err := h.Files(t.Context(), "/codebuild/output/src/src")
	if err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(files); err != nil || !bytes.Contains(data, []byte("sub")) || files.Close() != nil {
		t.Errorf("archive %v", err)
	}
	if source, _ := os.ReadFile(filepath.Join(dir, "cp")); string(source) != "tenkacloud-build-1f0c:/codebuild/output/src/src/.\n" {
		t.Errorf("copied %s", source)
	}
	h.Close()
	if removed, _ := os.ReadFile(filepath.Join(dir, "rm")); string(removed) != "rm --force --volumes tenkacloud-build-1f0c\n" {
		t.Errorf("removed %q", removed)
	}
	select {
	case <-h.agent.done:
	default:
		t.Error("Close returned before the container ended")
	}
	if _, err := h.Run(t.Context(), "/bin/sh", "echo", nil, nil); err == nil {
		t.Error("a command ran in a closed container")
	}
	var lines strings.Builder
	uploaded := false
	for i, request := range seen() {
		if target := []string{"Logs_20140328.CreateLogGroup", "Logs_20140328.CreateLogStream"}; i < 2 && (request.target != target[i] || !strings.Contains(request.body, `"logGroupName":"forecasts"`)) {
			t.Errorf("request %d: %+v", i, request)
		}
		if request.target == "from the container" {
			uploaded = request.path == "POST /upload" && len(request.body) == 3<<20
			continue
		}
		if request.session != "session-1" {
			t.Errorf("%s was not signed by the role", request.target)
		}
		var in struct{ LogEvents []struct{ Message string } }
		_ = json.Unmarshal([]byte(request.body), &in)
		for _, event := range in.LogEvents {
			lines.WriteString(event.Message)
		}
	}
	for _, private := range []string{"ASIAWEATHER", "synthetic-key", "session-1", env["AWS_CONTAINER_AUTHORIZATION_TOKEN"]} {
		if strings.Contains(lines.String(), private) {
			t.Errorf("the log shows %s", private)
		}
	}
	if !strings.Contains(lines.String(), `"SecretAccessKey":"***"`) || !strings.Contains(lines.String(), "token ***\n") {
		t.Errorf("the credentials were not printed:\n%s", lines.String())
	}
	if !uploaded {
		t.Error("the upload of the container did not arrive")
	}
	if text := lines.String(); !strings.HasPrefix(text, "out\n***\nunfinished\naside\n") || strings.Contains(text, "hunter2") || !strings.Contains(text, "back\n") {
		t.Errorf("log:\n%s", text)
	}
}

func TestBuildHostFailures(t *testing.T) {
	var failure *catalog.BuildFailure
	h, _, _ := weatherBuild(t, `echo "no space left on device" >&2; exit 125`, time.Hour, nil)
	if _, err := h.Open(t.Context()); !errors.As(err, &failure) || !strings.Contains(failure.Message, "no space left on device") {
		t.Errorf("a container that does not start: %v", err)
	}
	h, _, _ = weatherBuild(t, "exec cat", time.Hour, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"__type":"com.amazonaws.logs#AccessDeniedException","message":"no logs for you"}`)
	})
	if _, err := h.Open(t.Context()); !errors.As(err, &failure) || failure.Code != "ACCESS_DENIED" || !strings.Contains(failure.Message, "no logs for you") || h.agent != nil {
		t.Errorf("a role without logs: %v", err)
	}
	h, _, _ = weatherBuild(t, "exec cat", time.Hour, nil)
	h.order.Role = "arn:aws:iam::000000000000:role/other"
	if _, err := h.Open(t.Context()); !errors.As(err, &failure) || failure.Code != "ACCESS_DENIED" || h.agent != nil {
		t.Errorf("a role that refuses the session: %v", err)
	}
}

func TestBuildHostAsksServicesAsTheRole(t *testing.T) {
	h, _, seen := weatherBuild(t, "exec cat", time.Hour, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.Header.Get("X-Amz-Target") + r.Method + r.URL.Path {
		case "AmazonSSM.GetParameterPOST/":
			_, _ = io.WriteString(w, `{"Parameter":{"Value":"rain"}}`)
		case "secretsmanager.GetSecretValuePOST/":
			if strings.Contains(string(body), "binary") {
				_, _ = io.WriteString(w, `{"SecretBinary":"cmFpbg=="}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"SecretString":%q}`, body)
		case "GET/forecasts/open.csv":
			_, _ = io.WriteString(w, "data")
		case "PUT/forecasts/out.csv":
			if r.Header.Get("X-Amz-Meta-Codebuild-Buildarn") != "arn" || string(body) != "result" {
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>bucket policy</Message></Error>")
		}
	})
	ctx := t.Context()
	if value, err := h.Parameter(ctx, "/sky"); value != "rain" || err != nil {
		t.Error(value, err)
	}
	if value, err := h.Secret(ctx, "sky", "", "v1"); value != `{"SecretId":"sky","VersionId":"v1"}` || err != nil {
		t.Error(value, err)
	}
	if value, err := h.Secret(ctx, "binary", "", ""); value != "" || err == nil {
		t.Error("a secret without text was used")
	}
	if data, err := h.Object(ctx, "forecasts", "open.csv"); string(data) != "data" || err != nil {
		t.Error(string(data), err)
	}
	if err := h.Store(ctx, "forecasts", "out.csv", []byte("result"), map[string]string{"codebuild-buildarn": "arn"}); err != nil {
		t.Error(err)
	}
	var failure *catalog.BuildFailure
	if _, err := h.Object(ctx, "forecasts", "closed.csv"); !errors.As(err, &failure) || failure.Code != "ACCESS_DENIED" || !strings.Contains(failure.Message, "bucket policy") {
		t.Error(err)
	}
	for _, request := range seen() {
		if request.session != "session-1" {
			t.Errorf("%+v", request)
		}
	}
	// A session that is about to expire is replaced.
	h, _, _ = weatherBuild(t, "exec cat", 15*time.Minute, nil)
	for _, want := range []string{"session-1", "session-2"} {
		if session, err := h.role(ctx); err != nil || session.token != want {
			t.Error(session.token, err)
		}
	}
}

func TestBuildHostLeadsNamesToLocalServices(t *testing.T) {
	service := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "%s %s", r.Host, r.URL)
	}))
	defer service.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	h, _, _ := weatherBuild(t, "exec cat", time.Hour, nil)
	h.builds.hosts = map[string]buildHostTarget{"sky.example.test": {service.Listener.Addr().String(), ca}}
	if _, err := h.builds.hostProxy(); err == nil {
		t.Fatal("a missing CA was accepted")
	}
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: service.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	proxy, err := h.builds.hostProxy()
	if err != nil {
		t.Fatal(err)
	}
	authority, certificate, err := hostCertificate(h.builds.hostNames(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dial := h.serve(proxy, &tls.Config{Certificates: []tls.Certificate{certificate}})
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(authority))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}}
	defer client.CloseIdleConnections()
	response, err := client.Get("https://sky.example.test/v1.0/now?at=noon")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if text, _ := io.ReadAll(response.Body); string(text) != service.Listener.Addr().String()+" /v1.0/now?at=noon" {
		t.Errorf("%s", text)
	}
	if leaf, err := x509.ParseCertificate(certificate.Certificate[0]); err != nil || leaf.VerifyHostname("sea.example.test") == nil {
		t.Error("the certificate holds for an unmapped name")
	}
	status := func(proxy http.Handler, name string) int {
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://"+name+"/", nil))
		return w.Code
	}
	if got := status(proxy, "sea.example.test"); got != http.StatusMisdirectedRequest {
		t.Errorf("an unmapped name: HTTP %d", got)
	}
	if err := os.WriteFile(ca, []byte(authority), 0o600); err != nil {
		t.Fatal(err)
	}
	if proxy, err = h.builds.hostProxy(); err != nil {
		t.Fatal(err)
	}
	if got := status(proxy, "sky.example.test"); got != http.StatusBadGateway {
		t.Errorf("a service with a certificate of another CA: HTTP %d", got)
	}
}

func TestBuildLogEvents(t *testing.T) {
	var batches [][]LogsInputEvent
	l := newBuildLog(func(events []LogsInputEvent) { batches = append(batches, events) }, true)
	l.hide("one\ntwo")
	l.hide("two words")
	_, _ = l.Write([]byte("par"))
	_, _ = l.Write([]byte("tial\ntwo words, one\n" + strings.Repeat("y", buildLogLine+1)))
	l.line("next")
	l.close()
	var got []string
	for _, batch := range batches {
		for _, event := range batch {
			if len(event.Message) > 40 {
				event.Message = fmt.Sprint(len(event.Message))
			}
			got = append(got, event.Message)
		}
	}
	if want := fmt.Sprint([]string{"partial\n", "***, ***\n", fmt.Sprint(buildLogLine), "y\n", "next\n"}); fmt.Sprint(got) != want {
		t.Errorf("%q", got)
	}
	batches = nil
	for range 5 {
		_, _ = l.Write([]byte(strings.Repeat("z", buildLogBatch/4) + "\n"))
	}
	if len(batches) == 0 {
		t.Error("a full batch waits")
	}
	// A hidden value across the cut of a long line leaves in no part.
	batches = nil
	l.hide("0123456789")
	for _, part := range []string{strings.Repeat("w", buildLogLine-5), "01234", "56789", "end\n", strings.Repeat("0123456789", buildLogLine/8), "01234", "56789\n"} {
		_, _ = l.Write([]byte(part))
	}
	l.close()
	for _, batch := range batches {
		for _, event := range batch {
			if strings.ContainsAny(event.Message, "0123456789") {
				t.Errorf("a part of %d bytes shows a hidden value", len(event.Message))
			}
		}
	}
	// The braces of a JSON secret say nothing, but a value of signs alone does.
	batches = nil
	l.hide("{\n  \"pin\": \"four\"\n}\n")
	l.hide("--!--\n")
	_, _ = l.Write([]byte("if x { y }\n  \"pin\": \"four\"\n--!--\n"))
	l.close()
	if len(batches) != 1 || len(batches[0]) != 3 || batches[0][0].Message != "if x { y }\n" || batches[0][1].Message != "***\n" || batches[0][2].Message != "***\n" {
		t.Errorf("%+v", batches)
	}
	silent := newBuildLog(func([]LogsInputEvent) { t.Error("a disabled log was sent") }, false)
	silent.line("text")
	silent.close()
}

func TestBuildsStartFromAnotherService(t *testing.T) {
	store, err := core.New("")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	signed := false
	var services []*catalog.Service
	for _, service := range catalog.Services() {
		if service.Model == "codebuild" {
			services = append(services, service)
		}
	}
	engine, err := catalog.New(store.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: func(ctx context.Context, _, _, _ string) (string, error) {
			signed = signedBuildOperator(ctx, "us-east-1")
			return "allowed", nil
		}}, services)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{Catalog: engine}
	project := map[string]any{"name": "forecast", "serviceRole": archiveRole, "artifacts": map[string]any{"type": "NO_ARTIFACTS"},
		"source":      map[string]any{"type": "NO_SOURCE", "buildspec": "version: 0.2\nphases: {build: {commands: ['sleep 1', 'false']}}\n"},
		"environment": map[string]any{"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "computeType": "BUILD_GENERAL1_SMALL"},
		"logsConfig":  map[string]any{"cloudWatchLogs": map[string]any{"status": "DISABLED"}}}
	if err := g.callBuilds(t.Context(), "us-east-1", "CreateProject", project, &struct{}{}); err != nil {
		t.Fatal(err)
	}
	id, err := g.StartBuild(t.Context(), "us-east-1", map[string]any{"ProjectName": "forecast", "LogsConfigOverride": map[string]any{"CloudWatchLogs": map[string]any{"Status": "DISABLED"}}})
	if err != nil || !strings.HasPrefix(id, "forecast:") || !signed {
		t.Fatalf("%q, %v, signed %v", id, err, signed)
	}
	build, err := g.WaitBuild(t.Context(), "us-east-1", id)
	if err != nil || build["Id"] != id || build["BuildStatus"] != "FAILED" || build["Environment"].(map[string]any)["ComputeType"] != "BUILD_GENERAL1_SMALL" {
		t.Errorf("%v, %v", build, err)
	}
	var failure *BuildError
	if _, err := g.StartBuild(t.Context(), "us-east-1", map[string]any{"projectName": "unknown"}); !errors.As(err, &failure) || failure.Code != "ResourceNotFoundException" {
		t.Error(err)
	}
	if _, err := g.WaitBuild(t.Context(), "us-east-1", "forecast:00000000-0000-0000-0000-000000000000"); !errors.As(err, &failure) || failure.Code != "ResourceNotFoundException" {
		t.Error(err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if id, err = g.StartBuild(t.Context(), "us-east-1", map[string]any{"projectName": "forecast"}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.WaitBuild(stopped, "us-east-1", id); err == nil {
		t.Error("a canceled wait returned a build")
	}
}

// The operator may assume every role in these cases. Only a role that also
// trusts CodeBuild gives a build a session, and only as long as it does.
func TestBuildHostRequiresTrustInCodeBuild(t *testing.T) {
	for want, answer := range map[string]func() (int, string){
		"does not allow codebuild.amazonaws.com": func() (int, string) { return trustAnswer(archiveRole) },
		"does not allow codebuild.amazonaws.com ": func() (int, string) {
			return trustAnswer(archiveRole, strings.Replace(codeBuildTrust, "codebuild", "lambda", 1))
		},
		"does not allow codebuild.amazonaws.com to": func() (int, string) {
			return trustAnswer(archiveRole, codeBuildTrust, strings.Replace(codeBuildTrust, "Allow", "Deny", 1))
		},
		"does not return its trust policy": func() (int, string) { return 404, "<Error/>" },
		"does not return its trust policy ": func() (int, string) {
			return trustAnswer("arn:aws:iam::000000000000:role/archive-build", codeBuildTrust)
		},
	} {
		h, dir, seen := weatherBuild(t, "exec cat", 15*time.Minute, nil)
		if _, err := h.role(t.Context()); err != nil {
			t.Fatal(err)
		}
		// The trust changes, and the next request needs a new session.
		assumed := false
		h.builds.routes.emulator = queryEmulator(t, func(form url.Values) (int, string) {
			if form.Get("Action") == "GetRole" && form.Get("RoleName") == "archive-build" {
				return answer()
			}
			assumed = true
			return 500, "<Error/>"
		})
		_, err := h.Open(t.Context())
		var failure *catalog.BuildFailure
		if !errors.As(err, &failure) || failure.Code != "ACCESS_DENIED" || !strings.Contains(failure.Message+" ", strings.TrimSpace(want)) || assumed || len(seen()) != 0 {
			t.Errorf("%s: %v, assumed %v", want, err, assumed)
		}
		if _, err := os.Stat(filepath.Join(dir, "run")); err == nil {
			t.Errorf("%s: a container started", want)
		}
	}
}

// The container has no other tie to the simulator than this stream, so its
// main process must end with it, also while it serves connections.
func TestBuildAgentEndsWithItsInput(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("the main process of a build container needs node")
	}
	process := exec.Command("node", "-e", strings.ReplaceAll(buildAgentSource, "/codebuild/", t.TempDir()+"/"))
	agent, err := startAgent(process, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.configure(t.Context(), []int{0}, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := agent.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-agent.done:
	case <-time.After(20 * time.Second):
		_ = process.Process.Kill()
		t.Error("the main process outlived its input")
	}
}

func TestABuildTellsThatItsLogLacksLines(t *testing.T) {
	var told bytes.Buffer
	log.SetOutput(&told)
	defer log.SetOutput(os.Stderr)
	h := &buildHost{builds: &ContainerBuilds{}, order: catalog.BuildOrder{ID: "forecasts:1f0c", Role: "none"}}
	h.deliver(nil)
	h.deliver(nil)
	if text := told.String(); strings.Count(text, "the log of the build forecasts:1f0c lacks lines") != 1 || !strings.Contains(text, "the role ARN is invalid") {
		t.Errorf("%q", text)
	}
}
