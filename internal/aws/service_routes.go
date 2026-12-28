package aws

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/browserroute"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/publiclayer"
)

// A service has one owner unless an explicit, provider-defined operation
// group is delegated. A wildcard selects services only, never operation groups.
// It includes services that this simulator does not know.
type ServiceRoutes struct {
	browserReceipts browserroute.Receipts
	external        map[string]bool
	others          bool // the AWS Emulator answers for every name that is not in external
	emulator        *localEmulator
	stacks          *routedStacks
	roles           *emulatorRoleGrants
	calls           *roleCalls // nil until ServeOwned
	conditions      bool       // Tenka evaluates the conditions that the emulator cannot
	standIns        *standIns  // nil unless conditions
	oldStandIns     *standIns  // removes what an earlier start left, if standIns is nil
	provisioner     *stackProvisioner
	channel         *provisionChannel
	settings        *keptSettings      // nil without a support directory
	publicLayers    *publiclayer.Store // likewise
	restoring       sync.WaitGroup
	stopRestoring   context.CancelFunc
	viewers         bool
	browser         bool
	federation      bool
	signIn          *cognitoidp.FederatedSignIn
	linked          func(cognitoidp.Link)
	signInOrigin    string
	metadataCAs     []string
	staticAddresses bool           // see KeepStaticAddresses
	entra           entraDirectory // empty without one
	outside         bool           // see LetBrowserOut
	progress        *progress      // nil until ReportProgress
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
	"application-autoscaling": "AnyScaleFrontendService.",
	"codeconnections":         "com.amazonaws.codeconnections.CodeConnections_20231201.",
	"codepipeline":            "CodePipeline_20150709.",
	"codestar-connections":    "com.amazonaws.codestar.connections.CodeStar_connections_20191201.",
	"codebuild":               "CodeBuild_20161006.",
	"cognito-idp":             "AWSCognitoIdentityProviderService.",
	"dynamodb":                "DynamoDB_20120810.",
	"ecr":                     "AmazonEC2ContainerRegistry_V20150921.",
	"events":                  "AWSEvents.",
	"logs":                    "Logs_20140328.",
	"secretsmanager":          "secretsmanager.",
	"ssm":                     "AmazonSSM.",
	"states":                  "AWSStepFunctions.",
	"sqs":                     "AmazonSQS.",
	"wafv2":                   "AWSWAF_20190729.",
}
var routeVersions = map[string]string{
	"iam": "2010-05-08", "sts": "2011-06-15", "cloudformation": "2010-05-15", "ec2": "2016-11-15",
}

// knownServices are the signing names that either owner can serve.
func knownServices() []string {
	return slices.Concat([]string{"s3", "lambda"}, NativeSDKServices, slices.Collect(maps.Keys(routeTargets)), slices.Collect(maps.Keys(routeVersions)))
}

// routable services have a route in this simulator, whoever owns them.
func routable(service string) bool {
	return service == "s3" || service == "lambda" || routeTargets[service] != "" || routeVersions[service] != ""
}

// delegated reports whether the AWS Emulator answers for a signing name.
func (r *ServiceRoutes) delegated(service string) bool {
	if r == nil || !signingName.MatchString(service) {
		return false
	}
	if external, assigned := r.external[service]; assigned {
		return external
	}
	// The AWS Emulator ignores the case of a name. Another spelling must not
	// lead a request past the checks that this simulator makes for a service.
	return r.others && (service == strings.ToLower(service) || slices.Contains(signingNames, service))
}

// groupDelegated reports whether the AWS Emulator answers for an operation of
// a service that Tenka owns.
func (r *ServiceRoutes) groupDelegated(service, target string) bool {
	operation, ok := strings.CutPrefix(target, routeTargets[service])
	for name, group := range routeGroups {
		if ok && service == group.service && r.external[name] && group.operations[operation] {
			return true
		}
	}
	return false
}

// enabled reports whether a service has a route to either owner.
func (r *ServiceRoutes) enabled(service string) bool {
	if r == nil {
		return false
	}
	_, assigned := r.external[service]
	return assigned && routable(service) || r.delegated(service)
}

func NewServiceRoutes(flags []string, dir string) (*ServiceRoutes, error) {
	if len(flags) == 0 && dir == "" {
		return nil, nil
	}
	r, err := assignRoutes(flags)
	if err != nil {
		return nil, err
	}
	if r.others || slices.Contains(slices.Collect(maps.Values(r.external)), true) {
		if r.emulator, err = openLocalEmulator(dir); err != nil {
			return nil, err
		}
		return r, nil
	}
	if dir != "" {
		return nil, errors.New("--aws-emulator-dir requires an aws-emulator route")
	}
	return r, nil
}

// CheckServiceRoutes reports whether the assignments can be used together.
// It opens no file and no connection.
func CheckServiceRoutes(flags []string) error {
	_, err := assignRoutes(flags)
	return err
}

func assignRoutes(flags []string) (*ServiceRoutes, error) {
	r := &ServiceRoutes{external: map[string]bool{}}
	edge := false
	for _, flag := range flags {
		service, backend, ok := strings.Cut(flag, "=")
		if service == "browser.endpoints" {
			if backend != "aws-emulator" || r.browser {
				return nil, errors.New("expected one browser.endpoints=aws-emulator route")
			}
			r.browser = true
			continue
		}
		if service == "cognito.federation" {
			if backend != "tenka" || r.federation {
				return nil, errors.New("expected one cognito.federation=tenka route")
			}
			r.federation = true
			continue
		}
		if service == "cloudfront.viewers" {
			if backend != "aws-emulator" || r.viewers {
				return nil, errors.New("expected one cloudfront.viewers=aws-emulator route")
			}
			r.viewers = true
			continue
		}
		if service == "sts.assumed-roles" {
			if backend != "aws-emulator" || r.roles != nil {
				return nil, errors.New("expected a single sts.assumed-roles=aws-emulator route")
			}
			r.roles = &emulatorRoleGrants{}
			continue
		}
		if service == "iam.policy-conditions" {
			if backend != "tenka" || r.conditions {
				return nil, errors.New("expected one iam.policy-conditions=tenka route")
			}
			r.conditions = true
			continue
		}
		if service == "wafv2.cloudfront" {
			if backend != "tenka" || edge {
				return nil, errors.New("expected one wafv2.cloudfront=tenka route")
			}
			edge = true
			continue
		}
		if service == "cloudformation.resources" {
			if backend != "tenka" || r.stacks != nil {
				return nil, errors.New("expected a single cloudformation.resources=tenka route")
			}
			r.stacks = &routedStacks{plans: make(map[string]*routedPlan)}
			continue
		}
		_, group := routeGroups[service]
		if group && backend != "aws-emulator" {
			return nil, fmt.Errorf("unsupported route group owner for %s", service)
		}
		if !ok || !group && service != "*" && !slices.Contains(knownServices(), service) && !slices.Contains(signingNames, service) || backend != "tenka" && backend != "aws-emulator" {
			return nil, errors.New("invalid --aws-route signing service or backend")
		}
		if backend == "tenka" && service != "*" && !slices.Contains(knownServices(), service) {
			return nil, fmt.Errorf("tenka does not serve signed %s requests", service)
		}
		if _, assigned := r.external[service]; assigned {
			return nil, fmt.Errorf("duplicate --aws-route for %s", service)
		}
		r.external[service] = backend == "aws-emulator"
	}
	if backend, ok := r.external["*"]; ok {
		delete(r.external, "*")
		r.others = backend
		for _, s := range knownServices() {
			if _, assigned := r.external[s]; !assigned {
				r.external[s] = backend
			}
		}
	}
	if r.browser && (!r.viewers || !r.external["cognito-idp"]) {
		return nil, errors.New("browser endpoints require delegated viewers and Cognito")
	}
	if r.federation && (!r.browser || !r.external["lambda"]) {
		return nil, errors.New("a federated Cognito sign-in requires browser endpoints and Lambda in the same AWS Emulator")
	}
	if r.viewers && !r.external["s3"] {
		return nil, errors.New("CloudFront viewers require S3 in the same AWS Emulator")
	}
	if r.roles != nil && (!r.external["sts"] || !r.external["iam"]) {
		return nil, errors.New("delegated role requests require STS and IAM in the same AWS Emulator")
	}
	if r.conditions && (r.roles == nil || !r.external["cloudformation"]) {
		return nil, errors.New("iam.policy-conditions=tenka requires sts.assumed-roles and CloudFormation in the same AWS Emulator")
	}
	if edge {
		if r.stacks == nil {
			return nil, errors.New("wafv2.cloudfront=tenka requires cloudformation.resources=tenka")
		}
		r.stacks.edge = true
	}
	if r.stacks != nil {
		r.stacks.waf = r.external["wafv2"] && r.external["logs"]
		r.stacks.poolMFA = r.external["cognito-idp"]
		if !r.external["cloudformation"] || !r.stacks.waf && (edge || !r.stacks.poolMFA) {
			return nil, errors.New("resource providers require CloudFormation and their service owners in the same AWS Emulator")
		}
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
	return r, nil
}

func (r *ServiceRoutes) Close() {
	if r != nil {
		r.progress.close()
	}
	if r != nil && r.stopRestoring != nil {
		r.stopRestoring()
		r.restoring.Wait()
	}
	if r != nil {
		r.settings.close()
	}
	if r != nil && r.signIn != nil {
		r.signIn.Close()
	}
	if r != nil && r.provisioner != nil {
		r.provisioner.egress.close()
		r.provisioner.builds.close()
	}
	if r != nil && r.channel != nil {
		r.channel.close()
	}
	if r != nil && r.standIns != nil {
		r.standIns.close()
	}
	if r != nil && r.oldStandIns != nil {
		r.oldStandIns.close()
	}
	if r != nil && r.emulator != nil {
		r.emulator.transport.CloseIdleConnections()
	}
}

const (
	routeObjectLimit = 16 << 20
	relayDeadline    = 25 * time.Second // for one call to the backend
)

func routedLimit(service string) int64 {
	if service == "s3" {
		return routeObjectLimit
	}
	return 1 << 20
}

var plainObjectPath = regexp.MustCompile(`^/([a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/[a-zA-Z0-9._/-]*)?)?$`)
var routeAction = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,127}$`)

// Only the exact bucket read and multipart write shapes are routable.
// SDKs may append an operation ID. It must agree with the method and query.
func routedS3Transfer(method, path string, q url.Values) bool {
	bucket, key, object := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ValidBucket(bucket) {
		return false
	}
	for _, values := range q {
		if len(values) != 1 {
			return false
		}
	}
	exact := func(action string, fields int) bool {
		if q.Has("x-id") {
			return len(q) == fields+1 && q.Get("x-id") == action
		}
		return len(q) == fields
	}
	if q.Has("encryption") {
		return method == http.MethodGet && !object && q.Get("encryption") == "" && exact("GetBucketEncryption", 1)
	}
	if key == "" || len(key) > 1024 {
		return false
	}
	if q.Has("uploads") {
		return method == http.MethodPost && q.Get("uploads") == "" && exact("CreateMultipartUpload", 1)
	}
	if id := q.Get("uploadId"); id == "" || !validText(id) {
		return false
	}
	switch method {
	case http.MethodPut:
		part := q.Get("partNumber")
		n, err := strconv.Atoi(part)
		return err == nil && n >= 1 && n <= 10000 && strconv.Itoa(n) == part && exact("UploadPart", 2)
	case http.MethodPost:
		return exact("CompleteMultipartUpload", 1)
	case http.MethodDelete:
		return exact("AbortMultipartUpload", 1)
	}
	return false
}

// signedS3Request returns the canonical query of a signed S3 request whose
// operation the native store serves.
func signedS3Request(r *http.Request) (string, bool) {
	bucket, key, ok := signedS3Target(r.URL)
	if !ok || r.Header.Get("X-Amz-Target") != "" || !plainObjectPath.MatchString("/"+bucket) {
		return "", false
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", false
	}
	if q.Has("encryption") || q.Has("uploads") || q.Has("uploadId") || q.Has("partNumber") {
		// UploadPartCopy uses the same PUT query as UploadPart.
		if len(r.Header.Values("X-Amz-Copy-Source")) != 0 || !routedS3Transfer(r.Method, r.URL.Path, q) {
			return "", false
		}
		return strings.ReplaceAll(q.Encode(), "+", "%20"), true
	}
	switch r.Method {
	case "GET", "PUT", "HEAD", "DELETE":
	default:
		return "", false
	}
	for kind, actions := range map[string]map[string]string{
		"publicAccessBlock": {"GET": "GetPublicAccessBlock", "PUT": "PutPublicAccessBlock", "DELETE": "DeletePublicAccessBlock"},
		"lifecycle":         {"GET": "GetBucketLifecycleConfiguration", "PUT": "PutBucketLifecycleConfiguration", "DELETE": "DeleteBucketLifecycle"},
	} {
		values, ok := q[kind]
		if !ok {
			continue
		}
		// This is a bucket subresource, never an object or a list filter.
		action := actions[r.Method]
		validID := len(q) == 1 || len(q) == 2 && len(q["x-id"]) == 1 && q.Get("x-id") == action
		if !ValidBucket(bucket) || key != "" || action == "" || len(values) != 1 || values[0] != "" || !validID {
			return "", false
		}
		return q.Encode(), true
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

// routedRequest bounds the operator's requests to a service that Tenka serves
// under a route. Dispatch is authorized by both the signing scope and its wire
// protocol. S3 is path-style, with an unambiguous subset of subresources.
func routedRequest(r *http.Request, service string) (string, bool) {
	if r.URL.IsAbs() || r.URL.RawPath != "" && service != "s3" || r.URL.Host != "" || r.URL.ForceQuery || r.URL.Opaque != "" || len(r.URL.RawQuery) > 4096 ||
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
		return signedS3Request(r)
	}
	if r.Method != "POST" || r.URL.Path != "/" || r.URL.RawQuery != "" {
		return "", false
	}
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if prefix := routeTargets[service]; prefix != "" {
		op, ok := strings.CutPrefix(target, prefix)
		if !ok {
			// The SDKs for JavaScript and Go leave out the namespace of a prefix.
			op, ok = strings.CutPrefix(target, prefix[strings.LastIndexByte(strings.TrimSuffix(prefix, "."), '.')+1:])
		}
		return "", ok && routeAction.MatchString(op) && media == "application/x-amz-json-"+awsJSONVersion(service)
	}
	return "", routeVersions[service] != "" && target == "" && media == "application/x-www-form-urlencoded"
}

func awsJSONVersion(service string) string {
	switch service {
	case "codeconnections", "codestar-connections", "dynamodb", "sqs", "states":
		return "1.0"
	}
	return "1.1"
}

type localEmulator struct {
	host, key, secret string
	transport         *http.Transport
	// pools is held exclusively while a sign-in has changed a user pool.
	pools     gate
	layers    largeLayers // of images, for the container registry
	addresses emulatorAddresses
}

const gateReaders = 64

// gate lets many readers or one writer in. A wait ends with its context.
type gate struct {
	once   sync.Once
	places chan struct{} // A reader takes one place, a writer takes them all.
	writer chan struct{}
}

func (g *gate) open() {
	g.once.Do(func() { g.places, g.writer = make(chan struct{}, gateReaders), make(chan struct{}, 1) })
}

func enter(ctx context.Context, places chan struct{}) error {
	if ctx.Err() == nil {
		select {
		case places <- struct{}{}:
			return nil
		case <-ctx.Done():
		}
	}
	return fmt.Errorf("another change did not finish in time: %w", ctx.Err())
}

func (g *gate) read(ctx context.Context) (release func(), err error) {
	g.open()
	return func() { <-g.places }, enter(ctx, g.places)
}

func (g *gate) write(ctx context.Context) (release func(), err error) {
	g.open()
	if err := enter(ctx, g.writer); err != nil {
		return nil, err
	}
	taken := 0
	release = func() {
		for range taken {
			<-g.places
		}
		<-g.writer
	}
	for ; taken < gateReaders; taken++ {
		if err := enter(ctx, g.places); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

func openLocalEmulator(dir string) (*localEmulator, error) {
	port, err := strconv.ParseUint(filepath.Base(dir), 10, 16)
	if !filepath.IsAbs(dir) || err != nil || port == 0 || filepath.Base(dir) != strconv.FormatUint(port, 10) {
		return nil, errors.New("--aws-emulator-dir must be an absolute AWS Emulator port directory")
	}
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
		f, err := root.OpenFile(name, os.O_RDONLY|openWithoutWaiting, 0)
		if err != nil {
			return nil, errors.New("cannot open local AWS Emulator input")
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Mode() != info.Mode() {
			return nil, errors.New("AWS Emulator configuration changed during startup")
		}
		data, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
		if err != nil || len(data) > 64<<10 {
			return nil, errors.New("invalid local AWS Emulator input")
		}
		return data, nil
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
	key, secret, err := emulatorKeys(string(data))
	if err != nil {
		return nil, err
	}
	// No proxy discovery, ambient trust roots, DNS, redirects or alternate targets.
	return &localEmulator{
		host: "127.0.0.1:" + strconv.FormatUint(port, 10), key: key, secret: secret,
		transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DisableCompression: true, TLSHandshakeTimeout: 4 * time.Second, IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 32 << 10},
	}, nil
}

func emulatorKeys(data string) (string, string, error) {
	invalid := errors.New("expected the AWS Emulator generated default profile")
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
	if key == "" || secret == "" || strings.ContainsAny(key, "/,=") || strings.HasPrefix(key, "TCSIM") {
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
	delegate := routes.delegated(s.service)
	for name, group := range routeGroups {
		if s.service != group.service || !routes.external[name] {
			continue
		}
		if _, valid := routedRequest(r, s.service); !valid || s.key != "TCSIMOPERATOR" || len(r.Header.Values("X-Amz-Target")) != 1 {
			http.Error(w, "Invalid local AWS operation group request", http.StatusForbidden)
			return true
		}
		delegate = delegate || routes.groupDelegated(s.service, r.Header.Get("X-Amz-Target"))
	}
	if !delegate {
		w.Header().Set("X-Simulator-AWS-Backend", "tenka")
		return false
	}
	w.Header().Set("X-Simulator-AWS-Backend", "aws-emulator")
	if s.key != "TCSIMOPERATOR" || routes.emulator == nil {
		http.Error(w, "Local AWS route denied", 403)
		return true
	}
	ctx, cancel := routes.settings.lifetime(r, s.service, allowTime(w, s.service))
	defer cancel()
	w, leavePage, entered := routes.enterPage(ctx, w, r, s.service)
	if !entered {
		return true
	}
	defer leavePage()
	operator := roleGrant{signer: signer{routes.emulator.key, routes.emulator.secret, ""}}
	if payload := r.Header.Get("X-Amz-Content-Sha256"); s.service == "s3" && payload != "" {
		return routes.finish(w, r, s, operator, nil, func() (*http.Response, error) {
			if tooLarge(r, s) {
				return routes.emulator.relayInParts(ctx, r, s, operator.signer)
			}
			return routes.emulator.relay(ctx, r, s, &operator.signer, payload, r.Body, r.ContentLength)
		})
	}
	if slices.Contains(interpretedServices, s.service) {
		held := &heldResponse{ResponseWriter: w}
		defer held.send() // This runs after every release below.
		w = held
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, relayedLimit(s.service)+1))
	if err != nil || int64(len(body)) > relayedLimit(s.service) {
		http.Error(w, "Invalid local request", 400)
		return true
	}
	if zones := routes.zonesFor(s.service); zones != nil {
		answer, local, changed, leave, err := zones.enter(ctx, w, r, body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return true
		}
		defer leave()
		w, r, body = answer, local, changed
	}
	var stack url.Values
	if s.service == "cloudformation" {
		if stack, err = stackForm(body); err != nil {
			cfnError(w, err)
			return true
		}
		// A preparation or a composite stack can take longer than the server
		// gives an answer.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(cfnMutationWriteBudget))
	}
	wait, done := context.WithTimeout(r.Context(), relayDeadline)
	defer done()
	if s.service == "wafv2" && routes.stacks != nil && routes.stacks.edge && routes.stacks.serveEdge(wait, w, s.region, strings.TrimPrefix(r.Header.Get("X-Amz-Target"), routeTargets["wafv2"]), body) {
		return true
	}
	if s.service == "cloudformation" && routes.stacks != nil && routes.stacks.serve(r.Context(), w, routes.emulator, s.region, body) {
		if answer, ok := w.(*heldResponse); ok && answer.status == http.StatusOK {
			routes.progress.called(s.region, stack)
		}
		return true
	}
	leave, err := routes.enterPools(ctx, s, r.Header.Values("X-Amz-Target"), body)
	if busy := poolsBusy(""); errors.As(err, &busy) {
		http.Error(w, string(busy), http.StatusServiceUnavailable)
		return true
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return true
	}
	defer leave()
	body, err = routes.complete(ctx, r, s, operator.signer, stack, body)
	if err != nil {
		cfnError(w, err)
		return true
	}
	left, err := routes.enterStacks(ctx, s, stack)
	if err != nil {
		cfnError(w, err)
		return true
	}
	defer left()
	send := func(body []byte) (*http.Response, error) {
		return routes.emulator.relay(ctx, r, s, &operator.signer, payloadHash(body), bytes.NewReader(body), int64(len(body)))
	}
	return routes.finish(w, r, s, operator, body, func() (*http.Response, error) {
		resp, err := send(body)
		if err != nil {
			return nil, err
		}
		return routes.provisioner.changeImage(ctx, r, s, body, resp, send)
	})
}

// poolsBusy is the answer for a caller that has waited for the user pools.
type poolsBusy string

func (b poolsBusy) Error() string { return string(b) }

const (
	errStacksBusy  poolsBusy = "A stack with user pools is still changing. Retry later."
	errSignInsBusy poolsBusy = "A sign-in still changes a user pool. Retry later."
)

var errPoolUnfinished = errors.New("User pool provisioning incomplete")

// enterPools holds a user pool request back while a sign-in changes a pool,
// and refuses one for a pool that Tenka has not finished. A stack that is
// created takes the lock of the stacks first, too.
func (routes *ServiceRoutes) enterPools(ctx context.Context, s sdkSignature, targets []string, body []byte) (leave func(), err error) {
	if s.service != "cognito-idp" {
		return func() {}, nil
	}
	wait, cancel := context.WithTimeout(ctx, relayDeadline)
	defer cancel()
	unlock := func() {}
	if routes.stacks != nil && routes.stacks.poolMFA {
		if unlock, err = routes.stacks.mu.read(wait); err != nil {
			return nil, errStacksBusy
		}
		if !routes.stacks.poolAccess(s.region, targets, body) {
			unlock()
			return nil, errPoolUnfinished
		}
	}
	release, err := routes.emulator.pools.read(wait)
	if err != nil {
		unlock()
		return nil, errSignInsBusy
	}
	return func() {
		release()
		unlock()
	}, nil
}

// enterPage holds a request back like enterPools if a sign-in page has its
// address. If the AWS Emulator does not know the service of the signature, it
// lets a user pool answer there. It knows S3, whose objects can be too large to
// hold.
func (routes *ServiceRoutes) enterPage(ctx context.Context, w http.ResponseWriter, r *http.Request, service string) (answer http.ResponseWriter, leave func(), entered bool) {
	if service == "s3" || service == "s3express" || !signInPage.MatchString(r.URL.Path) {
		return w, func() {}, true
	}
	// A slow caller must not hold the place while it sends or receives.
	body, err := io.ReadAll(io.LimitReader(r.Body, relayedLimit(service)+1))
	if err != nil || int64(len(body)) > relayedLimit(service) {
		http.Error(w, "Invalid local request", http.StatusBadRequest)
		return nil, nil, false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	wait, done := context.WithTimeout(ctx, relayDeadline)
	defer done()
	release, err := routes.emulator.pools.read(wait)
	if err != nil {
		http.Error(w, string(errSignInsBusy), http.StatusServiceUnavailable)
		return nil, nil, false
	}
	held := &heldResponse{ResponseWriter: w}
	return held, func() {
		release()
		held.send()
	}, true
}

// enterStacks lets no composite stack begin until the answer to a request about
// another stack is there. It refuses the request if one has begun since the
// first look at the plans.
func (routes *ServiceRoutes) enterStacks(ctx context.Context, s sdkSignature, stack url.Values) (leave func(), err error) {
	if s.service != "cloudformation" || routes.stacks == nil {
		return func() {}, nil
	}
	wait, cancel := context.WithTimeout(ctx, relayDeadline)
	defer cancel()
	return routes.stacks.admit(wait, s.region, stack)
}

// complete returns the request body with what the AWS Emulator needs and the
// caller cannot know. It is the caller's own body in all other cases. stack is
// the form of a CloudFormation request.
func (routes *ServiceRoutes) complete(ctx context.Context, r *http.Request, s sdkSignature, caller signer, stack url.Values, body []byte) ([]byte, error) {
	switch {
	case s.service == "cognito-idp":
		return adaptAttributes(strings.TrimPrefix(r.Header.Get("X-Amz-Target"), routeTargets[s.service]), body), nil
	case s.service == "cloudformation" && routes.channel != nil:
		ctx, cancel := context.WithTimeout(ctx, provisionDeadline)
		defer cancel()
		return routes.prepareStack(ctx, caller, s.region, stack, body)
	}
	return body, nil
}

// prepareStack returns the body to send for a CloudFormation request, and gets
// ready for what the stack will ask of Tenka. Without a type for Tenka, it adds
// nothing to a template. It then refuses an update that would undo what Tenka
// did for the stack under an earlier policy.
func (routes *ServiceRoutes) prepareStack(ctx context.Context, caller signer, region string, form url.Values, body []byte) ([]byte, error) {
	var template []byte
	if routes.provisioner != nil {
		var err error
		if body, template, err = routes.provisioner.prepare(ctx, caller, region, form, body); err != nil {
			return nil, err
		}
	} else {
		var err error
		if template, err = routes.emulator.guardUpdate(ctx, caller, region, form); err != nil {
			return nil, ssmFailure{"ValidationError", err.Error()}
		}
		// An earlier policy can have prepared the template for this stack. A change
		// set is read again when somebody executes it.
		if action := form.Get("Action"); template == nil && (action == "CreateStack" || action == "UpdateStack") {
			if template, _, err = routes.emulator.namedTemplate(ctx, caller, region, form); err != nil {
				return nil, err
			}
		}
	}
	if err := routes.channel.expect(ctx, region, form, template); err != nil {
		return nil, ssmFailure{"ValidationError", err.Error()}
	}
	return body, nil
}

// heldResponse keeps an answer until send. A client can read as slowly as it
// likes, so no gate may be held while an answer is written to it. The other
// services need no gate, and their answers can be too large to keep.
type heldResponse struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (h *heldResponse) WriteHeader(status int) {
	if h.status == 0 && status >= http.StatusOK { // An interim status is no answer.
		h.status = status
	}
}

func (h *heldResponse) Write(data []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	return h.body.Write(data)
}

// FlushError sends nothing yet, and keeps Unwrap from sending the header.
func (h *heldResponse) FlushError() error { return nil }

// Unwrap gives a ResponseController the deadlines of the connection.
func (h *heldResponse) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// send writes the answer, if there is one.
func (h *heldResponse) send() {
	if h.status != 0 {
		h.ResponseWriter.WriteHeader(h.status)
		_, _ = h.ResponseWriter.Write(h.body.Bytes())
	}
}

// finish sends a request of the caller to the AWS Emulator and returns its
// answer. The operator is a caller without limits.
func (routes *ServiceRoutes) finish(w http.ResponseWriter, r *http.Request, s sdkSignature, caller roleGrant, body []byte, send func() (*http.Response, error)) bool {
	resp, err := routes.settings.through(r.Context(), s, r.Header.Get("X-Amz-Target"), body, send)
	if err != nil {
		http.Error(w, "Local AWS Emulator unavailable", http.StatusBadGateway)
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.Header.Get("Location") != "" {
		http.Error(w, "Local AWS Emulator redirect refused", http.StatusBadGateway)
		return true
	}
	if s.service == "cognito-idp" {
		if certificate := routes.signingCertificate(r.Header.Get("X-Amz-Target"), resp.StatusCode); certificate != nil {
			resp.Header.Del("Content-Length")
			w.Header().Set("X-Simulator-AWS-Backend", "tenka")
			copyResponse(w, resp, bytes.NewReader(certificate))
			return true
		}
	}
	var fields url.Values
	if resp.StatusCode == http.StatusOK && (s.service == "sts" || s.service == "cloudformation") {
		if form, err := url.ParseQuery(string(body)); err == nil {
			fields = form
		}
	}
	if s.service == "cloudformation" {
		routes.progress.called(s.region, fields)
	}
	grant := s.service == "sts" && routes.roles != nil && fields.Get("Action") == "AssumeRole"
	template := s.service == "cloudformation" && fields.Get("Action") == "GetTemplate"
	names := s.service == "cloudfront" && resp.StatusCode/100 == 2 && routes.namesDistributions()
	records := s.service == "logs" && resp.StatusCode == http.StatusOK && routes.namesDistributions() && readsRecords(r.Header.Get("X-Amz-Target"), body)
	if s.service == "ecr" && resp.StatusCode == http.StatusOK {
		routes.emulator.serveRegistry(r.Context(), s.region)
	}
	urls := s.service == "lambda" && resp.StatusCode/100 == 2 && namesFunctionURL(r.URL.Path)
	if !grant && !template && !names && !records && !urls {
		copyResponse(w, resp, resp.Body)
		return true
	}
	response, err := io.ReadAll(io.LimitReader(resp.Body, routeObjectLimit+1))
	if err != nil || len(response) > routeObjectLimit {
		http.Error(w, "Invalid local AWS Emulator response", http.StatusBadGateway)
		return true
	}
	if grant && !routes.roles.remember(body, response, caller.limited, time.Now()) {
		http.Error(w, "Invalid local STS grant", http.StatusBadGateway)
		return true
	}
	if names {
		response = nameDistributions(response, routes.naming())
		resp.Header.Del("Content-Length")
	}
	if urls {
		routes.emulator.serveFunctionURLs(response)
	}
	if records {
		response = nameRecords(response)
		resp.Header.Del("Content-Length")
	}
	if template {
		// The stack can come from an earlier policy.
		restored, err := routes.emulator.restoreTemplate(resp.Request.Context(), s.region, fields, response)
		if err != nil {
			http.Error(w, "Local AWS Emulator unavailable", http.StatusBadGateway)
			return true
		}
		if !bytes.Equal(restored, response) {
			response = restored
			resp.Header.Del("Content-Length")
		}
	}
	copyResponse(w, resp, bytes.NewReader(response))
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
	return e.sendAs(ctx, signer{e.key, e.secret, ""}, sig, method, path, "", h, body)
}

func (e *localEmulator) sendAs(ctx context.Context, as signer, s sdkSignature, method, path, query string, headers http.Header, body []byte) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err // The key signs nothing after the end of its grant.
	}
	endpoint := url.URL{Scheme: "https", Host: e.host, Path: path, RawQuery: query}
	if s.service == "s3" {
		endpoint.RawPath = s3SignedPath(path)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for _, k := range strings.Split(s.headers, ";") {
		if k != "host" {
			req.Header[http.CanonicalHeaderKey(k)] = headers.Values(k)
		}
	}
	hash := payloadHash(body)
	req.Header.Set("X-Amz-Content-Sha256", hash)
	names := []string{"host"}
	for name := range req.Header {
		names = append(names, strings.ToLower(name))
	}
	sort.Strings(names)
	s.headers = strings.Join(names, ";")
	mac := signatureMAC(s, as.secret, req.Header.Get("X-Amz-Date"), method, req.URL.EscapedPath(), query, signedHeaderBlock(req, names), hash)
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", as.key, s.scope, s.headers, mac))
	return e.transport.RoundTrip(req)
}
