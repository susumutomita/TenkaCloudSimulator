package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// buildHost serves one container build. Every request to an AWS service, from
// the container or for it, goes to the simulator's own endpoint and is signed
// with a session of the build's service role. The service that owns the
// request then decides whether the role may make it.
type buildHost struct {
	builds *ContainerBuilds
	order  catalog.BuildOrder
	name   string
	log    *buildLog
	agent  *buildAgent
	local  []*http.Server
	once   sync.Once
	sites  siteNames
	lost   sync.Once // the first line of the log that nobody got
	// watched is nil while nobody reads the progress.
	watched *watchedBuild

	mu      sync.Mutex
	session roleSession
}

const (
	// buildSession is the longest session every role allows. A build that
	// needs more gets a new session through its credential endpoint.
	buildSession = time.Hour
	// buildSessionRest is the least time left of a session that is handed
	// out. SDKs start to renew credentials 15 minutes before they expire.
	buildSessionRest = 20 * time.Minute
	buildEngineWait  = 30 * time.Second
)

func (b *ContainerBuilds) open(order catalog.BuildOrder) catalog.BuildHost {
	_, uuid, _ := strings.Cut(order.ID, ":")
	h := &buildHost{builds: b, order: order, name: "tenkacloud-build-" + uuid}
	h.log = newBuildLog(h.deliver, order.LogGroup != "")
	return h
}

// trusts asks the owner of a role whether its trust policy admits a service.
// source is the ARN of the resource that the service assumes the role for. A
// policy outside the evaluated subset admits none.
func (r *ServiceRoutes) trusts(ctx context.Context, role, service, source string) error {
	if !emulatorRoleARN.MatchString(role) {
		return errors.New("the role ARN is invalid")
	}
	data, status, err := r.emulator.query(ctx, "us-east-1", "iam", url.Values{
		"Action": {"GetRole"}, "Version": {routeVersions["iam"]}, "RoleName": {role[strings.LastIndex(role, "/")+1:]},
	})
	if err != nil {
		return err
	}
	var answer struct {
		ARN   string `xml:"GetRoleResult>Role>Arn"`
		Trust string `xml:"GetRoleResult>Role>AssumeRolePolicyDocument"`
	}
	if status != http.StatusOK || xml.Unmarshal(data, &answer) != nil || answer.ARN != role {
		return errors.New("the AWS Emulator does not return its trust policy")
	}
	if !(serviceRequest{service: service, action: "sts:AssumeRole", source: source}).grants(buildIAMDocument(answer.Trust)) {
		return errors.New("its trust policy does not allow " + service + " to assume it for " + cmp.Or(source, "this account"))
	}
	return nil
}

// role returns a session of the service role with enough time left.
func (h *buildHost) role(ctx context.Context) (roleSession, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if time.Until(h.session.expires) > buildSessionRest {
		return h.session, nil
	}
	_, uuid, _ := strings.Cut(h.order.ID, ":")
	// The session is one of the operator, whom the role admits as well. The
	// role must also trust CodeBuild, now and at every renewal.
	err := h.builds.routes.trusts(ctx, h.order.Role, "codebuild.amazonaws.com", "arn:aws:codebuild:"+h.order.Region+":"+localAccount+":project/"+h.order.Project)
	var session roleSession
	if err == nil {
		session, err = h.builds.routes.assume(ctx, h.order.Region, h.order.Role, catalog.CodeBuildSession+uuid, buildSession)
	}
	if err != nil {
		return roleSession{}, &catalog.BuildFailure{Code: "ACCESS_DENIED", Message: "the build cannot use the service role " + h.order.Role + ": " + err.Error()}
	}
	for _, private := range []string{session.key, session.secret, session.token} {
		h.log.hide(private)
	}
	h.session = session
	return session, nil
}

func (h *buildHost) Open(ctx context.Context) (map[string]string, error) {
	if _, err := h.role(ctx); err != nil {
		return nil, err
	}
	if h.order.LogGroup != "" {
		group := map[string]any{"logGroupName": h.order.LogGroup}
		// The group may exist, and the role may be unable to create one.
		_ = h.call(ctx, "logs", "CreateLogGroup", group, nil)
		group["logStreamName"] = h.order.LogStream
		if err := h.call(ctx, "logs", "CreateLogStream", group, nil); err != nil {
			return nil, &catalog.BuildFailure{Code: "ACCESS_DENIED", Message: "the service role " + h.order.Role + " does not allow AWS CodeBuild to create Amazon CloudWatch Logs log streams: " + err.Error()}
		}
	}
	var secret [32]byte
	_, _ = rand.Read(secret[:])
	token := hex.EncodeToString(secret[:])
	h.log.hide(token)
	ports := []int{h.builds.port, 0}
	targets := []agentTarget{dialer(h.builds.front.host), h.serve(h.credentials(token), nil)}
	ca := h.builds.ca
	args := []string{"run", "--interactive", "--rm", "--pull=never", "--name", h.name, "--network", h.builds.network, "--user", "0"}
	hosts, err := h.hosts(ctx)
	if err != nil {
		return nil, err
	}
	if h.order.Privileged {
		args = append(args, "--privileged", "--volume", "/var/lib/docker")
	}
	if len(hosts.services) != 0 {
		authority, certificate, err := hostCertificate(hosts.certified(), time.Now())
		if err != nil {
			return nil, err
		}
		ca += authority
		for port, service := range hosts.services {
			ports = append(ports, port)
			targets = append(targets, h.serve(service, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}))
		}
		for _, name := range hosts.names {
			args = append(args, "--add-host", name+":127.0.0.1")
		}
	}
	image, err := h.builds.image(ctx, h.order.Image)
	if err != nil {
		return nil, err
	}
	args = append(args, "--entrypoint", "node", image, "-e", buildAgentSource)
	agent, err := startAgent(exec.Command(h.builds.engine, args...), h.log, targets)
	if err != nil {
		return nil, err
	}
	h.agent = agent
	browser, err := browserTrust(ca)
	if err != nil {
		return nil, err
	}
	open, err := agent.configure(ctx, ports, ca, browser)
	if err != nil {
		return nil, err
	}
	if len(hosts.zones) != 0 {
		web := slices.Index(ports, 443)
		go h.sites.follow(agent.open, h.builds.routes, func(names []string) { agent.serve(names, web) })
	}
	if h.order.Privileged {
		if err := h.startDocker(ctx); err != nil {
			return nil, err
		}
	}
	env := map[string]string{
		"AWS_REGION": h.order.Region, "AWS_DEFAULT_REGION": h.order.Region, "AWS_ENDPOINT_URL": "https://127.0.0.1:" + strconv.Itoa(h.builds.port),
		"AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://127.0.0.1:" + strconv.Itoa(open[1]) + "/role", "AWS_CONTAINER_AUTHORIZATION_TOKEN": token,
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_PAGER": "",
		// The simulator reads whole requests, without checksum trailers.
		"AWS_REQUEST_CHECKSUM_CALCULATION": "when_required", "AWS_RESPONSE_CHECKSUM_VALIDATION": "when_required",
	}
	for _, name := range []string{"AWS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		env[name] = agentCABundle
	}
	return env, nil
}

// hostedServices are the hosts that a build reaches on its own loopback.
type hostedServices struct {
	names    []string             // known when the container starts
	zones    []string             // of the names that appear during the build
	services map[int]http.Handler // by the port that the container calls
}

// certified are the names that the certificate of these services needs.
func (h *hostedServices) certified() []string { return slices.Concat(h.zones, h.names) }

func (h *buildHost) hosts(ctx context.Context) (*hostedServices, error) {
	hosts := &hostedServices{names: h.builds.hostNames(), services: map[int]http.Handler{}}
	hosts.zones = h.builds.routes.buildZones()
	if len(hosts.names)+len(hosts.zones) != 0 {
		proxy, err := h.builds.hostProxy()
		if err != nil {
			return nil, err
		}
		if len(hosts.zones) != 0 {
			proxy = h.sites.or(proxy)
		}
		hosts.services[443] = proxy
	}
	if !h.order.Privileged || !h.builds.routes.delegated("ecr") {
		return hosts, nil
	}
	registry, err := h.builds.routes.emulator.registry(ctx, h.order.Region)
	if err != nil {
		return nil, &catalog.BuildFailure{Code: "CLIENT_ERROR", Message: err.Error()}
	}
	if registry == nil {
		return hosts, nil
	}
	// The AWS Emulator replaces the registry's name in AWS by its own in some
	// properties of a stack, and keeps it in others.
	for _, place := range []struct {
		name string
		port int
	}{{registry.name, registry.port}, {registry.official, 443}} {
		known := slices.Contains(hosts.names, place.name)
		if place.name == "" || known && place.port == 443 {
			continue // --build-host decides about this name.
		}
		if !known {
			hosts.names = append(hosts.names, place.name)
		}
		hosts.services[place.port] = registry.or(hosts.services[place.port])
	}
	return hosts, nil
}

// startDocker starts the Docker daemon of the image, as the images of CodeBuild
// do in privileged mode. In a privileged container, the AppArmor profiles of
// the engine's host apply to programs with the same path. The one of Ubuntu for
// unix_chkpwd ignores the capabilities of root, so sudo would fail in an image
// whose root may not read /etc/shadow without them, such as Amazon Linux.
func (h *buildHost) startDocker(ctx context.Context) error {
	const script = `chmod u+r /etc/shadow 2> /dev/null
command -v dockerd > /dev/null || exit 3
log=${0%/*}/docker.log
dockerd > "$log" 2>&1 &
for second in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do
  docker version > /dev/null 2>&1 && exit 0
  sleep 1
done
tail -n 5 "$log" >&2
exit 1
`
	code, err := h.agent.run(ctx, agentCommand{"/bin/sh", script, map[string]string{"SSL_CERT_FILE": agentCABundle}}, nil)
	switch {
	case err != nil:
		return err
	case code == 3:
		h.log.line("[Container] The local image has no Docker daemon")
	case code != 0:
		return &catalog.BuildFailure{Code: "CLIENT_ERROR", Message: "the Docker daemon of the build image does not start"}
	}
	return nil
}

// credentials is the container credential endpoint that AWS SDKs read.
func (h *buildHost) credentials(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/role" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(token)) != 1 {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		session, err := h.role(r.Context())
		if err != nil {
			http.Error(w, "the service role is not available", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"AccessKeyId": session.key, "SecretAccessKey": session.secret, "Token": session.token,
			"Expiration": session.expires.UTC().Format(time.RFC3339), "RoleArn": h.order.Role})
	})
}

// pipeListener serves connections of the container without a host port.
type pipeListener struct {
	conns chan net.Conn
	ended context.Context
	end   context.CancelFunc
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.ended.Done():
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error { l.end(); return nil }
func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}

func (h *buildHost) serve(handler http.Handler, secure *tls.Config) agentTarget {
	server, target := pipeServer(handler, secure)
	h.local = append(h.local, server)
	return target
}

// pipeServer serves the connections that the returned target opens.
func pipeServer(handler http.Handler, secure *tls.Config) (*http.Server, agentTarget) {
	l := &pipeListener{conns: make(chan net.Conn)}
	l.ended, l.end = context.WithCancel(context.Background())
	server := &http.Server{Handler: handler, TLSConfig: secure, ReadHeaderTimeout: 30 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		if secure != nil {
			_ = server.ServeTLS(l, "", "")
			return
		}
		_ = server.Serve(l)
	}()
	return server, func(ctx context.Context) (net.Conn, error) {
		near, far := net.Pipe()
		select {
		case l.conns <- far:
			return near, nil
		case <-l.ended.Done():
		case <-ctx.Done():
		}
		return nil, net.ErrClosed
	}
}

func (h *buildHost) Log(line string)   { h.log.line(line) }
func (h *buildHost) Hide(value string) { h.log.hide(value) }

func (h *buildHost) Place(ctx context.Context, files []catalog.BuildFile) error {
	return h.agent.place(ctx, files)
}

func (h *buildHost) Run(ctx context.Context, shell, script string, env map[string]string, output io.Writer) (int, error) {
	defer h.log.flush()
	if output == nil {
		return h.agent.share(ctx, agentCommand{shell, script, env})
	}
	return h.agent.run(ctx, agentCommand{shell, script, env}, output)
}

// containerFiles is the archive that the engine writes for one directory.
type containerFiles struct {
	io.Reader
	process *exec.Cmd
}

func (f *containerFiles) Close() error {
	_, _ = io.Copy(io.Discard, f.Reader)
	if f.process.Wait() != nil {
		return errors.New("the container engine cannot read the files of the build")
	}
	return nil
}

func (h *buildHost) Files(ctx context.Context, dir string) (io.ReadCloser, error) {
	process := exec.CommandContext(ctx, h.builds.engine, "cp", h.name+":"+dir+"/.", "-")
	out, err := process.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := process.Start(); err != nil {
		return nil, errors.New("the container engine does not start")
	}
	return &containerFiles{out, process}, nil
}

// Close removes the container and returns when the engine has done so.
func (h *buildHost) Close() {
	h.once.Do(func() {
		if h.agent != nil {
			ctx, cancel := context.WithTimeout(context.Background(), buildEngineWait)
			defer cancel()
			h.agent.close()
			_ = exec.CommandContext(ctx, h.builds.engine, "rm", "--force", "--volumes", h.name).Run()
			select {
			case <-h.agent.done:
			case <-ctx.Done():
				_ = h.agent.process.Process.Kill()
			}
		}
		for _, server := range h.local {
			_ = server.Close()
		}
		h.log.close()
	})
}

// call makes one JSON request to a service as the build's role.
func (h *buildHost) call(ctx context.Context, service, operation string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	headers := http.Header{"Content-Type": {"application/x-amz-json-1.1"}, "X-Amz-Target": {routeTargets[service] + operation}}
	_, data, status, err := h.request(ctx, service, http.MethodPost, "/", nil, headers, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		var failure struct {
			Type    string `json:"__type"`
			Message string `json:"message"`
			Other   string `json:"Message"`
		}
		_ = json.Unmarshal(data, &failure)
		_, code, qualified := strings.Cut(failure.Type, "#")
		if !qualified {
			code = failure.Type
		}
		return roleFailure(service+":"+operation, status, code, failure.Message+failure.Other)
	}
	if output != nil && json.Unmarshal(data, output) != nil {
		return errors.New(service + ":" + operation + " gave an invalid answer")
	}
	return nil
}

func (h *buildHost) request(ctx context.Context, service, method, path string, query url.Values, headers http.Header, body []byte) (http.Header, []byte, int, error) {
	session, err := h.role(ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	wait, limit := 30*time.Second, int64(routeObjectLimit)
	if service == "s3" {
		wait, limit = 5*time.Minute, catalog.MaxBuildObjectBytes
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	response, err := h.builds.front.signedWith(ctx, session.signer, h.order.Region, service, method, path, query, headers, body)
	data, status, err := readEmulatorObject(response, err, limit)
	if err != nil {
		return nil, nil, 0, errors.New("the local endpoint does not answer a request for " + service)
	}
	return response.Header, data, status, nil
}

// roleFailure reports an error of a service in the terms of a build phase.
func roleFailure(operation string, status int, code, message string) error {
	kind := "CLIENT_ERROR"
	if status == http.StatusForbidden || strings.HasPrefix(code, "AccessDenied") {
		kind = "ACCESS_DENIED"
	}
	reason := strings.TrimSpace(strings.TrimSpace(code) + " " + strings.TrimSpace(message))
	if reason == "" {
		reason = "HTTP " + strconv.Itoa(status)
	}
	return &catalog.BuildFailure{Code: kind, Message: operation + ": " + reason}
}

func (h *buildHost) object(ctx context.Context, method, bucket, key string, headers http.Header, body []byte) ([]byte, error) {
	send := func(method string, query url.Values, headers http.Header, body []byte) (http.Header, []byte, int, error) {
		return h.request(ctx, "s3", method, "/"+bucket+"/"+key, query, headers, body)
	}
	var data []byte
	var status int
	var err error
	if method == http.MethodPut {
		data, status, err = storeObject(send, headers, body)
	} else {
		_, data, status, err = send(method, nil, headers, nil)
	}
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		var failure struct{ Code, Message string }
		_ = xml.Unmarshal(data, &failure)
		return nil, roleFailure("s3:"+map[string]string{"GET": "GetObject", "PUT": "PutObject"}[method]+" arn:aws:s3:::"+bucket+"/"+key, status, failure.Code, failure.Message)
	}
	return data, nil
}

func (h *buildHost) Object(ctx context.Context, bucket, key string) ([]byte, error) {
	return h.object(ctx, http.MethodGet, bucket, key, http.Header{}, nil)
}

func (h *buildHost) Store(ctx context.Context, bucket, key string, data []byte, metadata map[string]string) error {
	headers := http.Header{}
	for name, value := range metadata {
		headers.Set("X-Amz-Meta-"+name, value)
	}
	_, err := h.object(ctx, http.MethodPut, bucket, key, headers, data)
	return err
}

func (h *buildHost) Parameter(ctx context.Context, name string) (string, error) {
	var out struct{ Parameter struct{ Value string } }
	err := h.call(ctx, "ssm", "GetParameter", map[string]any{"Name": name, "WithDecryption": true}, &out)
	return out.Parameter.Value, err
}

func (h *buildHost) Secret(ctx context.Context, id, stage, version string) (string, error) {
	in := map[string]any{"SecretId": id}
	if stage != "" {
		in["VersionStage"] = stage
	}
	if version != "" {
		in["VersionId"] = version
	}
	var out struct{ SecretString *string }
	if err := h.call(ctx, "secretsmanager", "GetSecretValue", in, &out); err != nil {
		return "", err
	}
	if out.SecretString == nil {
		return "", &catalog.BuildFailure{Code: "CLIENT_ERROR", Message: "the secret " + id + " has no text"}
	}
	return *out.SecretString, nil
}

// deliver sends one batch of the build log.
func (h *buildHost) deliver(events []LogsInputEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list := make([]map[string]any, len(events))
	for i, event := range events {
		list[i] = map[string]any{"timestamp": event.Timestamp, "message": event.Message}
	}
	// A log that cannot be written does not change the result of a build.
	if err := h.call(ctx, "logs", "PutLogEvents", map[string]any{"logGroupName": h.order.LogGroup, "logStreamName": h.order.LogStream, "logEvents": list}, nil); err != nil {
		h.lost.Do(func() { log.Printf("the log of the build %s lacks lines: %v", h.order.ID, err) })
	}
}

// hostProxy sends each mapped name to its HTTPS service on the host.
func (b *ContainerBuilds) hostProxy() (http.Handler, error) {
	proxies := map[string]http.Handler{}
	for name, host := range b.hosts {
		var transport http.RoundTripper = b.routes.entra
		if host.ca != "" {
			pem, err := os.ReadFile(host.ca)
			roots := x509.NewCertPool()
			if err != nil || !roots.AppendCertsFromPEM(pem) {
				return nil, &catalog.BuildFailure{Code: "CLIENT_ERROR", Message: "the CA file of the build host " + name + " is not available"}
			}
			transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DisableCompression: true, DisableKeepAlives: true}
		}
		target := &url.URL{Scheme: "https", Host: host.address}
		proxies[name] = &httputil.ReverseProxy{
			Rewrite:   func(r *httputil.ProxyRequest) { r.SetURL(target) },
			Transport: transport,
			ErrorLog:  log.New(io.Discard, "", 0),
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if proxy := proxies[strings.ToLower(r.Host)]; proxy != nil {
			proxy.ServeHTTP(w, r)
			return
		}
		http.Error(w, "unknown build host", http.StatusMisdirectedRequest)
	}), nil
}

// hostCertificate certifies the mapped names for one build. The authority's
// key is gone when it returns.
func hostCertificate(names []string, now time.Time) (string, tls.Certificate, error) {
	fail := func(err error) (string, tls.Certificate, error) { return "", tls.Certificate{}, err }
	authority, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fail(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return fail(err)
	}
	// The longest build runs for 36 hours.
	issuer := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: "TenkaCloudSimulator build hosts"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(48 * time.Hour), IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign}
	root, err := x509.CreateCertificate(rand.Reader, issuer, issuer, &authority.PublicKey, authority)
	if err != nil {
		return fail(err)
	}
	if issuer, err = x509.ParseCertificate(root); err != nil {
		return fail(err)
	}
	var hosts []string
	var addresses []net.IP
	for _, name := range names {
		if address := net.ParseIP(name); address != nil {
			addresses = append(addresses, address)
		} else {
			hosts = append(hosts, name)
		}
	}
	leaf, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano() + 1), Subject: pkix.Name{CommonName: names[0]}, DNSNames: hosts, IPAddresses: addresses,
		NotBefore: issuer.NotBefore, NotAfter: issuer.NotAfter, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, issuer, &key.PublicKey, authority)
	if err != nil {
		return fail(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root})), tls.Certificate{Certificate: [][]byte{leaf}, PrivateKey: key}, nil
}

// buildLog splits the output of a build into events and sends them in order.
type buildLog struct {
	deliver func([]LogsInputEvent)
	enabled bool
	mu      sync.Mutex
	partial []byte
	hidden  []string
	events  []LogsInputEvent
	size    int
	timer   *time.Timer
	// sending keeps the batches in order.
	sending sync.Mutex
}

const (
	buildLogLine  = 64 << 10
	buildLogBatch = 256 << 10
	buildLogDelay = time.Second
)

func newBuildLog(deliver func([]LogsInputEvent), enabled bool) *buildLog {
	return &buildLog{deliver: deliver, enabled: enabled}
}

func (l *buildLog) hide(value string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	value = strings.TrimRight(value, "\r\n")
	for line := range strings.Lines(value) {
		line = strings.TrimRight(line, "\r\n")
		// A brace of a JSON document is no secret, and the log is full of them.
		telling := line == value || strings.ContainsFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
		if line != "" && telling && !slices.Contains(l.hidden, line) {
			l.hidden = append(l.hidden, line)
		}
	}
	// A longer value may contain a shorter one.
	slices.SortFunc(l.hidden, func(a, b string) int { return len(b) - len(a) })
}

func (l *buildLog) Write(p []byte) (int, error) {
	if !l.enabled {
		return len(p), nil
	}
	l.mu.Lock()
	l.partial = append(l.partial, p...)
	// A line that is too long is cut. A hidden value must not leave in two
	// halves, so the cut waits until no value can cross it unseen.
	enough := buildLogLine
	if len(l.hidden) != 0 {
		enough += len(l.hidden[0])
	}
	for {
		end := bytes.IndexByte(l.partial, '\n')
		if end > buildLogLine || end < 0 && len(l.partial) >= enough {
			l.partial = []byte(l.mask(string(l.partial)))
			end = bytes.IndexByte(l.partial, '\n')
		}
		if end < 0 && len(l.partial) < enough {
			break
		}
		if end < 0 || end > buildLogLine {
			end = buildLogLine - 1
		}
		l.add(string(l.partial[:end+1]))
		l.partial = l.partial[end+1:]
	}
	full := l.size >= buildLogBatch
	if !full && l.timer == nil && len(l.events) != 0 {
		l.timer = time.AfterFunc(buildLogDelay, l.send)
	}
	l.mu.Unlock()
	if full {
		l.send()
	}
	return len(p), nil
}

func (l *buildLog) mask(text string) string {
	for _, value := range l.hidden {
		text = strings.ReplaceAll(text, value, "***")
	}
	return text
}

func (l *buildLog) add(text string) {
	text = l.mask(text)
	l.events = append(l.events, LogsInputEvent{Timestamp: time.Now().UnixMilli(), Message: strings.ToValidUTF8(text, "\uFFFD")})
	l.size += len(text) + 64
}

// line writes a whole line after the output so far.
func (l *buildLog) line(text string) {
	l.flush()
	_, _ = l.Write([]byte(text + "\n"))
}

// flush ends an unfinished line.
func (l *buildLog) flush() {
	l.mu.Lock()
	unfinished := len(l.partial) != 0
	l.mu.Unlock()
	if unfinished {
		_, _ = l.Write([]byte("\n"))
	}
}

func (l *buildLog) send() {
	l.sending.Lock()
	defer l.sending.Unlock()
	l.mu.Lock()
	events := l.events
	l.events, l.size = nil, 0
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	l.mu.Unlock()
	if len(events) != 0 {
		l.deliver(events)
	}
}

func (l *buildLog) close() {
	l.flush()
	l.send()
}

// Allows asks the owner of the service role if the role allows an action.
func (h *buildHost) Allows(ctx context.Context, action, resource string) error {
	refused, err := h.builds.routes.emulator.refusal(ctx, h.order.Region, rolePrincipal{arn: h.order.Role, session: catalog.CodeBuildSession + h.order.ID[strings.LastIndexByte(h.order.ID, ':')+1:]}, action, resource)
	if err != nil {
		return err
	}
	if refused != "" {
		return &catalog.BuildFailure{Code: "ACCESS_DENIED", Message: "the service role " + h.order.Role + " does not allow " + action + " on " + resource}
	}
	return nil
}
