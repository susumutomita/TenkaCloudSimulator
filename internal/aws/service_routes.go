package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A service has one owner unless an explicit, provider-defined operation
// group is delegated. Wildcards select services only, never operation groups.
type ServiceRoutes struct {
	external map[string]bool
	emulator *localEmulator
}

// Groups keep related reads and mutations together. Callers cannot supply
// operation names or arbitrary destinations.
type routeGroup struct {
	service    string
	operations map[string]bool
	validate   func(*ServiceRoutes) error
}

var routeGroups = map[string]routeGroup{
	buildProjectGroup: buildProjectRoutes,
}

type routedSignatureKey struct{}

var routeTargets = map[string]string{
	"codebuild":      "CodeBuild_20161006.",
	"cognito-idp":    "AWSCognitoIdentityProviderService.",
	"dynamodb":       "DynamoDB_20120810.",
	"events":         "AWSEvents.",
	"logs":           "Logs_20140328.",
	"secretsmanager": "secretsmanager.",
	"ssm":            "AmazonSSM.",
	"sqs":            "AmazonSQS.",
}
var routeVersions = map[string]string{
	"iam": "2010-05-08", "sts": "2011-06-15", "cloudformation": "2010-05-15", "ec2": "2016-11-15",
}

// DelegatesTarget is only a protocol prefilter. Access still verifies the
// corresponding SigV4 service and operator before Forward can delegate it.
func (r *ServiceRoutes) DelegatesTarget(target string) bool {
	if r == nil {
		return false
	}
	for service, prefix := range routeTargets {
		if r.external[service] && strings.HasPrefix(target, prefix) {
			return true
		}
	}
	return false
}

// NewSDKServiceRoutes connects a private management API to a single SDK
// router. The router, not this listener, chooses each backend.
func NewSDKServiceRoutes(services []string, dir string) (*ServiceRoutes, error) {
	if len(services) == 0 && dir == "" {
		return nil, nil
	}
	if len(services) == 0 || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, errors.New("expected services and an absolute local SDK profile directory")
	}
	r := &ServiceRoutes{external: make(map[string]bool)}
	for _, name := range services {
		if !IsJSONService(name) || r.enabled(name) {
			return nil, errors.New("invalid or duplicate SDK service")
		}
		r.external[name] = true
	}
	var err error
	r.emulator, err = openLocalEndpoint(dir, 0)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func IsJSONService(service string) bool { return routeTargets[service] != "" }

func (r *ServiceRoutes) enabled(service string) bool {
	if r == nil {
		return false
	}
	_, ok := r.external[service]
	return ok
}

func NewServiceRoutes(flags []string, dir string) (*ServiceRoutes, error) {
	if len(flags) == 0 && dir == "" {
		return nil, nil
	}
	r := &ServiceRoutes{external: map[string]bool{}}
	for _, flag := range flags {
		service, backend, ok := strings.Cut(flag, "=")
		_, group := routeGroups[service]
		if group && backend != "aws-emulator" {
			return nil, fmt.Errorf("unsupported route group owner for %s", service)
		}
		if !ok || (!group && service != "*" && service != "s3" && routeTargets[service] == "" && routeVersions[service] == "") ||
			(backend != "tenka" && backend != "aws-emulator") {
			return nil, errors.New("invalid --aws-route signing service or backend")
		}
		if r.enabled(service) {
			return nil, fmt.Errorf("duplicate --aws-route for %s", service)
		}
		r.external[service] = backend == "aws-emulator"
	}
	if backend, ok := r.external["*"]; ok {
		delete(r.external, "*")
		add := func(s string) {
			if !r.enabled(s) {
				r.external[s] = backend
			}
		}
		for s := range routeTargets {
			add(s)
		}
		for s := range routeVersions {
			add(s)
		}
		add("s3")
	}
	for name, group := range routeGroups {
		if r.external[name] {
			if !r.enabled(group.service) || r.external[group.service] {
				return nil, fmt.Errorf("%s requires %s=tenka", name, group.service)
			}
			if err := group.validate(r); err != nil {
				return nil, err
			}
		}
	}
	for _, external := range r.external {
		if external {
			e, err := openLocalEmulator(dir)
			if err != nil {
				return nil, err
			}
			r.emulator = e
			return r, nil
		}
	}
	if dir != "" {
		return nil, errors.New("--aws-emulator-dir requires an aws-emulator route")
	}
	return r, nil
}

func (r *ServiceRoutes) Close() {
	if r != nil && r.emulator != nil {
		r.emulator.transport.CloseIdleConnections()
	}
}

const routeObjectLimit = 16 << 20

func routedLimit(service string) int64 {
	if service == "s3" {
		return routeObjectLimit
	}
	return 1 << 20
}

var plainObjectPath = regexp.MustCompile(`^/([a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/[a-zA-Z0-9._/-]*)?)?$`)
var routeAction = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,127}$`)

// Dispatch is authorized by both the signing scope and its wire protocol.
// S3 is path-style, with an unambiguous, bounded subset of subresources.
func routedRequest(r *http.Request, service string) (string, bool) {
	if r.URL.IsAbs() || r.URL.RawPath != "" || r.URL.Host != "" || r.URL.ForceQuery || r.URL.Opaque != "" || len(r.URL.RawQuery) > 4096 ||
		len(r.Header.Values("Cookie")) != 0 || len(r.Header.Values("X-Amz-Security-Token")) != 0 || len(r.Trailer) != 0 {
		return "", false
	}
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-simulator-") {
			return "", false
		}
	}
	target := r.Header.Get("X-Amz-Target")
	if service == "s3" {
		switch r.Method {
		case "GET", "PUT", "HEAD", "DELETE":
		default:
			return "", false
		}
		if target != "" || !plainObjectPath.MatchString(r.URL.Path) || strings.Contains(r.URL.Path, "//") {
			return "", false
		}
		for _, part := range strings.Split(r.URL.Path, "/") {
			if part == "." || part == ".." {
				return "", false
			}
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return "", false
		}
		for k, v := range q {
			switch k {
			case "x-id", "versionId", "versioning", "versions", "location", "list-type", "prefix", "max-keys", "delimiter", "continuation-token", "encoding-type", "start-after", "key-marker", "version-id-marker", "max-buckets", "bucket-region", "tagging":
			default:
				return "", false
			}
			if len(v) != 1 {
				return "", false
			}
		}
		return strings.ReplaceAll(q.Encode(), "+", "%20"), true
	}
	if r.Method != "POST" || r.URL.Path != "/" || r.URL.RawQuery != "" {
		return "", false
	}
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if prefix := routeTargets[service]; prefix != "" {
		version := "1.1"
		if service == "dynamodb" || service == "sqs" {
			version = "1.0"
		}
		op, ok := strings.CutPrefix(target, prefix)
		return "", ok && routeAction.MatchString(op) && media == "application/x-amz-json-"+version
	}
	return "", routeVersions[service] != "" && target == "" && media == "application/x-www-form-urlencoded"
}

type localEmulator struct {
	host, key, secret string
	transport         *http.Transport
}

func openLocalEmulator(dir string) (*localEmulator, error) {
	port, err := strconv.ParseUint(filepath.Base(dir), 10, 16)
	if !filepath.IsAbs(dir) || err != nil || port == 0 || filepath.Base(dir) != strconv.FormatUint(port, 10) {
		return nil, errors.New("--aws-emulator-dir must be an absolute AWS Emulator port directory")
	}
	return openLocalEndpoint(dir, port)
}

// A zero port selects the private SDK profile emitted by --aws-sdk-dir.
// The original AWS Emulator format always takes its port from the directory.
func openLocalEndpoint(dir string, port uint64) (*localEmulator, error) {
	sdk := port == 0
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("cannot open local AWS Emulator directory")
	}
	defer root.Close()
	read := func(name string) ([]byte, error) {
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 || (name == "emulator_credentials" && info.Mode().Perm()&0077 != 0) {
			return nil, errors.New("expected a local AWS Emulator CA and private emulator_credentials")
		}
		f, err := root.Open(name)
		if err != nil {
			return nil, errors.New("cannot open local AWS Emulator input")
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) {
			return nil, errors.New("AWS Emulator configuration changed during startup")
		}
		data, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
		if err != nil || len(data) > 64<<10 {
			return nil, errors.New("invalid local AWS Emulator input")
		}
		return data, nil
	}
	if sdk {
		info, err := root.Stat(".")
		if err != nil || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("expected a private SDK directory")
		}
		data, err := read("endpoint")
		if err != nil {
			return nil, err
		}
		port, err = strconv.ParseUint(strings.TrimPrefix(strings.TrimSuffix(string(data), "\n"), "https://127.0.0.1:"), 10, 16)
		if err != nil || port == 0 || string(data) != "https://127.0.0.1:"+strconv.FormatUint(port, 10)+"\n" {
			return nil, errors.New("expected an SDK HTTPS numeric loopback endpoint")
		}
	}
	pem, err := read("ca.pem")
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid local AWS Emulator CA")
	}
	data, err := read("emulator_credentials")
	if err != nil {
		return nil, err
	}
	key, secret, err := localProfileKeys(string(data), sdk)
	if err != nil {
		return nil, err
	}
	// No proxy discovery, ambient trust roots, DNS, redirects or alternate targets.
	return &localEmulator{
		host: "127.0.0.1:" + strconv.FormatUint(port, 10), key: key, secret: secret,
		transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DisableCompression: true, TLSHandshakeTimeout: 4 * time.Second, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 32 << 10},
	}, nil
}

func localProfileKeys(data string, sdk bool) (string, string, error) {
	invalid := errors.New("expected a generated local default SDK profile")
	var profile bool
	var key, secret string
	for line := range strings.Lines(data) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !profile && line == "[default]" {
			profile = true
			continue
		}
		name, v, ok := strings.Cut(line, "=")
		v = strings.TrimSpace(v)
		if !profile || !ok || len(v) < 8 || len(v) > 256 || strings.ContainsAny(v, " \t\r\n") {
			return "", "", invalid
		}
		switch strings.TrimSpace(name) {
		case "aws_access_key_id":
			if key != "" {
				return "", "", invalid
			}
			key = v
		case "aws_secret_access_key":
			if secret != "" {
				return "", "", invalid
			}
			secret = v
		default:
			return "", "", invalid
		}
	}
	if key == "" || secret == "" || strings.ContainsAny(key, "/,=") || (sdk && key != "TCSIMOPERATOR") || (!sdk && strings.HasPrefix(key, "TCSIM")) {
		return "", "", invalid
	}
	return key, secret, nil
}

// Forward is called only after STSAuthority verifies the original signature.
// The caller's credentials, principal, browser headers and local selectors
// never leave the simulator. A failure is terminal, including for writes.
func (routes *ServiceRoutes) Forward(w http.ResponseWriter, r *http.Request) bool {
	if routes == nil {
		return false
	}
	s, ok := r.Context().Value(routedSignatureKey{}).(sdkSignature)
	if !ok {
		return false
	}
	delegate := routes.external[s.service]
	for name, group := range routeGroups {
		if s.service != group.service || !routes.external[name] {
			continue
		}
		if _, valid := routedRequest(r, s.service); !valid || s.key != "TCSIMOPERATOR" || len(r.Header.Values("X-Amz-Target")) != 1 {
			http.Error(w, "Invalid local AWS operation group request", http.StatusForbidden)
			return true
		}
		operation := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), routeTargets[s.service])
		if group.operations[operation] {
			delegate = true
		}
	}
	if !delegate {
		w.Header().Set("X-Simulator-AWS-Backend", "tenka")
		return false
	}
	if s.key != "TCSIMOPERATOR" || routes.emulator == nil {
		http.Error(w, "Local AWS route denied", 403)
		return true
	}
	backend := "aws-emulator"
	if routes.emulator.key == "TCSIMOPERATOR" {
		backend = "sdk-router"
	}
	w.Header().Set("X-Simulator-AWS-Backend", backend)
	body, err := io.ReadAll(io.LimitReader(r.Body, routedLimit(s.service)+1))
	if err != nil || int64(len(body)) > routedLimit(s.service) {
		http.Error(w, "Invalid local request", 400)
		return true
	}
	q, valid := routedRequest(r, s.service)
	if !valid {
		http.Error(w, "Invalid local request", 400)
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	resp, err := routes.emulator.send(ctx, s, r.Method, r.URL.Path, q, r.Header, body)
	if err != nil {
		http.Error(w, "Local AWS Emulator unavailable", 502)
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != 304 {
		http.Error(w, "Local AWS Emulator redirect refused", 502)
		return true
	}
	response, err := io.ReadAll(io.LimitReader(resp.Body, routeObjectLimit+1))
	if err != nil || len(response) > routeObjectLimit {
		http.Error(w, "Invalid local AWS Emulator response", 502)
		return true
	}
	for k, vs := range resp.Header {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, "x-amz-") || strings.HasPrefix(lower, "x-amzn-") ||
			lower == "content-type" || lower == "content-length" || lower == "etag" || lower == "last-modified" || lower == "content-range" {
			w.Header()[k] = vs
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != "HEAD" {
		_, _ = w.Write(response)
	}
	return true
}

// invoke sends a new request composed by a local service adapter. No caller
// headers, host, query or credentials are copied to the selected owner.
func (e *localEmulator) invoke(ctx context.Context, region, service, method, path, media, target string, body []byte) (*http.Response, error) {
	now := time.Now().UTC()
	date := now.Format("20060102")
	sig := sdkSignature{service: service, region: region, date: date, scope: date + "/" + region + "/" + service + "/aws4_request", headers: "x-amz-date"}
	h := make(http.Header)
	h.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	if media != "" {
		h.Set("Content-Type", media)
		sig.headers = "content-type;" + sig.headers
	}
	if target != "" {
		h.Set("X-Amz-Target", target)
		sig.headers += ";x-amz-target"
	}
	return e.send(ctx, sig, method, path, "", h, body)
}

func (e *localEmulator) send(ctx context.Context, s sdkSignature, method, path, query string, headers http.Header, body []byte) (*http.Response, error) {
	endpoint := url.URL{Scheme: "https", Host: e.host, Path: path, RawQuery: query}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for _, k := range strings.Split(s.headers, ";") {
		if strings.HasPrefix(k, "x-amz-") || k == "content-type" || k == "content-md5" || k == "content-encoding" || k == "range" || k == "if-match" || k == "if-none-match" {
			req.Header[http.CanonicalHeaderKey(k)] = headers.Values(k)
		}
	}
	payload := sha256.Sum256(body)
	hash := hex.EncodeToString(payload[:])
	req.Header.Set("X-Amz-Content-Sha256", hash)
	names := []string{"host"}
	for name := range req.Header {
		names = append(names, strings.ToLower(name))
	}
	sort.Strings(names)
	s.headers = strings.Join(names, ";")
	mac := signatureMAC(s, e.secret, req.Header.Get("X-Amz-Date"), method, req.URL.EscapedPath(), query, signedHeaderBlock(req, names), hash)
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", e.key, s.scope, s.headers, mac))
	return e.transport.RoundTrip(req)
}
