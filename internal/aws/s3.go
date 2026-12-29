// Package aws adapts the declared S3 REST subset to the shared object store.
package aws

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cloudwatchmetrics"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codecatalyst"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/codestarnotifications"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/simpledb"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/supportcases"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const ns = "http://s3.amazonaws.com/doc/2006-03-01/"

var names = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var sequence atomic.Uint64
var Regions = []string{"us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"}

type Gateway struct {
	Notifications          *codestarnotifications.Store
	Support                *supportcases.Store
	CodeCatalyst           *codecatalyst.Store
	ClaudePlatform         *claudeplatform.Store
	CognitoUserPools       *cognitoidp.Store
	CognitoResourceAccount string
	SimpleDB               *simpledb.Store
	SimpleDBScope          simpledb.Scope
	CloudFront             *CloudFrontStore
	AutoScalingPlans       *AutoScalingPlansStore
	ELB                    *ELBStore
	Route53                *Route53Store
	WAF                    *WAFStore
	SNS                    *SNSStore
	QueueFanout            SNSQueueFanout
	Secrets                *SecretStore
	CloudWatchLogs         *CloudWatchLogsStore
	FunctionLogs           *CloudWatchLogsStore // of Lambda functions, see LocalFunctionLog
	CloudWatchMetrics      *cloudwatchmetrics.Store
	KMS                    *KMSStore
	APIGateway             *APIGatewayStore
	LambdaPermissions      *LambdaPermissionStore
	Store                  *core.Store
	S3                     *S3Store
	Identities             *core.Identities
	Parameters             *ParameterStore
	Documents              *SSMDocumentStore
	Sessions               *SSMSessionStore
	Commands               *SSMCommandAPI
	Queues                 *SQSStore
	Stacks                 *StackStore
	Lambdas                *LambdaStore
	Roles                  *IAMRoleStore
	DynamoDB               *DynamoDBStore
	// Catalog serves model-driven bounded control-plane services. It owns
	// only its registered JSON targets and REST signing scopes.
	Catalog http.Handler
	// CatalogOwns reports whether a request belongs to Catalog.
	CatalogOwns func(*http.Request) bool
	// Audit is optional; without it no native call enters the event history.
	Audit NativeAudit
	// BedrockRuntime is the opt-in local inference adapter; nil means
	// disabled, which answers every inference request with an explicit error.
	BedrockRuntime *BedrockRuntime
}
type failure struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string
	Message   string
	Resource  string
	RequestID string `xml:"RequestId"`
}

func writeXML(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(value)
}
func fail(w http.ResponseWriter, r *http.Request, code, message string) {
	status := http.StatusBadRequest
	switch code {
	case "InternalError":
		status = 500
	case "NoSuchBucket", "NoSuchKey", "NoSuchVersion", "NoSuchUpload", "NoSuchPublicAccessBlockConfiguration", "NoSuchTagSet", "NoSuchLifecycleConfiguration":
		status = 404
	case "BucketNotEmpty", "BucketAlreadyExists", "BucketAlreadyOwnedByYou", "ConditionalRequestConflict":
		status = 409
	case "NotImplemented":
		status = 501
	case "MethodNotAllowed":
		status = 405
	case "AccessDenied", "InvalidAccessKeyId", "RequestTimeTooSkewed", "SignatureDoesNotMatch":
		status = 403
	case "EntityTooLarge":
		status = 413
	case "ServiceUnavailable":
		status = 503
	case "PreconditionFailed":
		status = 412
	case "InvalidRange":
		status = 416
	}
	catalog.NoteError(w, code, message)
	writeXML(w, status, failure{Code: code, Message: message, Resource: r.URL.Path, RequestID: w.Header().Get("x-amz-request-id")})
}
func fromError(w http.ResponseWriter, r *http.Request, err error) {
	if core.Code(err) == "InternalError" {
		slog.Error("S3 state operation failed", "error", err)
		fail(w, r, "InternalError", "Simulator S3 state operation failed.")
		return
	}
	fail(w, r, core.Code(err), err.Error())
}
func ValidBucket(name string) bool {
	return names.MatchString(name) && net.ParseIP(name) == nil && !strings.Contains(name, "..") && !strings.Contains(name, ".-") && !strings.Contains(name, "-.") && !strings.HasPrefix(name, "xn--") && !strings.HasSuffix(name, "-s3alias") && !strings.HasSuffix(name, "--ol-s3")
}
func validText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if c < 32 || c == 0xfffe || c == 0xffff {
			return false
		}
	}
	return true
}

// An explicit class overrides the bucket default, only on the two operations
// that choose a new object's class and only for the classes this simulator saves.
func acceptsExplicitStorageClass(r *http.Request, query url.Values) bool {
	values := r.Header.Values("X-Amz-Storage-Class")
	bucket, key, object := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(values) != 1 || !s3SavedStorageClass(values[0]) || !object || bucket == "" || key == "" {
		return false
	}
	switch r.Method {
	case http.MethodPut:
		return len(query) == 0 || len(query) == 1 && query.Has("x-id")
	case http.MethodPost:
		return query.Has("uploads") && query.Get("uploads") == "" &&
			(len(query) == 1 || len(query) == 2 && query.Has("x-id"))
	default:
		return false
	}
}

// The operations which accept headers that every other operation refuses.
const (
	s3OpRead          = "read"
	s3OpPut           = "put"
	s3OpCopy          = "copy"
	s3OpCreateUpload  = "create"
	s3OpUploadPart    = "part"
	s3OpComplete      = "complete"
	s3OpDeleteObjects = "delete-objects"
)

func s3Operation(r *http.Request, query url.Values) string {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case bucket == "":
		return ""
	case key == "":
		if r.Method == http.MethodPost && query.Has("delete") {
			return s3OpDeleteObjects
		}
	case r.Method == http.MethodPost && query.Has("uploads"):
		return s3OpCreateUpload
	case r.Method == http.MethodPost && query.Has("uploadId"):
		return s3OpComplete
	case r.Method == http.MethodPut && multipartIntent(query):
		return s3OpUploadPart
	case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
		return s3OpCopy
	case r.Method == http.MethodPut:
		return s3OpPut
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && !multipartIntent(query):
		return s3OpRead
	}
	return ""
}

// s3AcceptsHeader reports whether the operation acts on an x-amz- header.
func s3AcceptsHeader(operation string, multipart bool, header string) bool {
	switch header {
	case "x-amz-date", "x-amz-content-sha256", "x-amz-user-agent":
		return true
	case "x-amz-sdk-checksum-algorithm":
		return operation == s3OpUploadPart || operation != s3OpCopy && !multipart
	case "x-amz-checksum-sha1", "x-amz-checksum-sha256", "x-amz-checksum-crc32", "x-amz-checksum-crc32c", "x-amz-checksum-crc64nvme":
		return operation == s3OpUploadPart || operation == s3OpComplete || operation != s3OpCopy && !multipart
	case "x-amz-checksum-mode":
		return operation == s3OpRead
	case "x-amz-checksum-algorithm":
		return operation == s3OpCreateUpload || operation == s3OpCopy
	case "x-amz-checksum-type":
		return operation == s3OpCreateUpload || operation == s3OpComplete
	case "x-amz-mp-object-size":
		return operation == s3OpComplete
	case "x-amz-copy-source", "x-amz-copy-source-if-match", "x-amz-copy-source-if-none-match", "x-amz-copy-source-if-modified-since", "x-amz-copy-source-if-unmodified-since", "x-amz-metadata-directive":
		return operation == s3OpCopy
	}
	return strings.HasPrefix(header, s3UserMetadata) && (operation == s3OpPut || operation == s3OpCopy || operation == s3OpCreateUpload)
}

// s3ChunkedBody reports the aws-chunked framing, in which a body carries its
// own signatures or trailing checksum. Saving it as is would damage the object.
func s3ChunkedBody(h http.Header) bool {
	for _, coding := range strings.Split(strings.Join(h.Values("Content-Encoding"), ","), ",") {
		if strings.EqualFold(strings.TrimSpace(coding), "aws-chunked") {
			return true
		}
	}
	return strings.HasPrefix(h.Get("X-Amz-Content-Sha256"), "STREAMING-")
}

// s3Decisions evaluates the permissions of one request for its principal.
func (g *Gateway) s3Decisions(r *http.Request, principal string, sdk bool) (func(action, resource string) (string, error), error) {
	if sdk {
		return func(action, resource string) (string, error) { return g.sdkDecision(r, principal, action, resource) }, nil
	}
	decide := func(string, string) string { return "allowed" }
	if g.Identities != nil {
		var err error
		if decide, err = g.Identities.DecisionSnapshot(r.Context(), principal); err != nil {
			return nil, err
		}
	}
	return func(action, resource string) (string, error) { return decide(action, resource), nil }, nil
}

// s3ResponseHeaders come before any branch of an S3 request.
func s3ResponseHeaders(w http.ResponseWriter) {
	// Random: the event history keeps request IDs across restarts.
	w.Header().Set("x-amz-request-id", rand.Text()[:16])
	// Saved bytes and names are never part of the console origin.
	w.Header().Set("Content-Security-Policy", s3ObjectPolicy)
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func (g *Gateway) serveS3(w http.ResponseWriter, r *http.Request) {
	s3ResponseHeaders(w)
	if a := r.Header.Get("Authorization"); a != "" {
		_, credential, ok := strings.Cut(a, "Credential=")
		key, _, _ := strings.Cut(credential, "/")
		if !ok || !strings.HasPrefix(key, "TCSIM") {
			fail(w, r, "AccessDenied", "Use simulator-only TCSIM credentials. AWS signature verification and sessions are unsupported.")
			return
		}
	}
	query, queryErr := url.ParseQuery(r.URL.RawQuery)
	if r.Header.Get("X-Amz-Security-Token") != "" || query.Get("X-Amz-Credential") != "" {
		fail(w, r, "NotImplemented", "Session tokens and presigned requests are not supported.")
		return
	}
	for k, values := range query {
		if len(values) != 1 {
			fail(w, r, "InvalidArgument", "Duplicate query parameters are unsupported.")
			return
		}
		switch k {
		case "uploads", "uploadId", "partNumber", "max-parts", "part-number-marker", "max-uploads", "upload-id-marker", "list-type", "marker", "delete", "prefix", "delimiter", "max-keys", "continuation-token", "start-after", "encoding-type", "location", "x-id", "versioning", "publicAccessBlock", "versions", "versionId", "key-marker", "version-id-marker", "tagging", "default-storage-class", "lifecycle":
		default:
			fail(w, r, "NotImplemented", "Unsupported S3 query: "+k)
			return
		}
	}
	if s3ChunkedBody(r.Header) {
		fail(w, r, "NotImplemented", "Streaming signatures are not supported. Use a buffered body and optional checksums.")
		return
	}
	if r.Method == "DELETE" && (r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "") {
		fail(w, r, "NotImplemented", "Conditional DELETE is unsupported.")
		return
	}
	operation := s3Operation(r, query)
	var source s3CopySource
	if operation == s3OpCopy {
		var err error
		if source, err = s3ParseCopySource(strings.Join(r.Header.Values("x-amz-copy-source"), ",")); err != nil {
			fromError(w, r, err)
			return
		}
	}
	if call, ok := g.auditPublicAccess(r, query); ok {
		var done func()
		w, done = g.audit(w, r, call)
		defer done()
	}
	principal := r.Header.Get("x-simulator-principal")
	if principal == "" {
		principal = core.Administrator
	}
	identity, sdk := SDKIdentityFromContext(r.Context())
	if sdk {
		principal = identity.Principal
	}
	decide, err := g.s3Decisions(r, principal, sdk)
	if err != nil {
		fail(w, r, "InternalError", "Identity state could not be read.")
		return
	}
	// DeleteObjects decides key by key. A copy also reads its source: both
	// decisions come before anything tells whether a bucket or object exists.
	permitted := func(action, resource string) bool {
		decision, err := decide(action, resource)
		if err != nil {
			fail(w, r, "InternalError", "Identity state could not be read.")
			return false
		}
		if sdk || g.Identities != nil {
			w.Header().Set("X-Simulator-IAM-Decision", decision)
		}
		if decision != "allowed" {
			fail(w, r, "AccessDenied", "IAM evaluation: "+decision+" for "+principal+" ("+action+").")
			return false
		}
		return true
	}
	if operation != s3OpDeleteObjects && !permitted(permission(r)) || operation == s3OpCopy && !permitted(source.permission()) {
		return
	}
	for _, header := range []string{"x-amz-expected-bucket-owner", "x-amz-request-payer", "x-amz-optional-object-attributes", "x-amz-acl", "x-amz-server-side-encryption", "x-amz-tagging"} {
		if r.Header.Get(header) != "" {
			fail(w, r, "NotImplemented", "Unsupported option: "+header)
			return
		}
	}
	for name := range r.Header {
		header := strings.ToLower(name)
		if header == "x-amz-storage-class" {
			if queryErr != nil || !acceptsExplicitStorageClass(r, query) {
				fail(w, r, "NotImplemented", "Unsupported option: x-amz-storage-class")
				return
			}
		} else if strings.HasPrefix(header, "x-amz-") && !s3AcceptsHeader(operation, multipartIntent(query), header) {
			fail(w, r, "NotImplemented", "Unsupported header: "+name)
			return
		}
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	name, key, object := strings.Cut(path, "/")
	if name == "" {
		for k := range r.URL.Query() {
			if k != "x-id" {
				fail(w, r, "NotImplemented", "Unsupported ListBuckets query: "+k)
				return
			}
		}
		g.root(w, r)
		return
	}
	if !ValidBucket(name) {
		fail(w, r, "InvalidBucketName", "Use a DNS-compatible bucket name of 3–63 characters.")
		return
	}
	if g.S3 == nil && (object || r.Method == "PUT" || r.Method == "DELETE" || operation == s3OpDeleteObjects) {
		fail(w, r, "InternalError", "S3 version state is unavailable.")
		return
	}
	if object && key != "" {
		if !validS3Key(key) {
			fail(w, r, "InvalidArgument", "Object keys must be valid printable UTF-8, at most 1024 bytes.")
			return
		}
		if multipartIntent(r.URL.Query()) {
			g.multipart(w, r, name, key)
			return
		}
		for k := range r.URL.Query() {
			if k != "x-id" && k != "versionId" {
				fail(w, r, "NotImplemented", "Unsupported object query: "+k)
				return
			}
		}
		if r.URL.Query().Has("versionId") && (r.URL.Query().Get("versionId") == "" || len(r.URL.Query().Get("versionId")) > 128 || !validText(r.URL.Query().Get("versionId")) || r.Method == "PUT") {
			fail(w, r, "InvalidArgument", "versionId must be printable UTF-8, 1–128 bytes, with GET, HEAD or DELETE.")
			return
		}
		if operation == s3OpCopy {
			g.copyObject(w, r, name, key, source)
			return
		}
		g.object(w, r, name, key, permitted)
		return
	}
	if multipartIntent(r.URL.Query()) {
		g.multipart(w, r, name, "")
		return
	}
	if query.Has("delete") {
		if operation != s3OpDeleteObjects || query.Get("delete") != "" || len(query) != 1 && !(len(query) == 2 && query.Has("x-id")) {
			fail(w, r, "InvalidArgument", "Use POST with an empty delete query and no other selector.")
			return
		}
		g.deleteObjects(w, r, name, decide)
		return
	}
	for _, kind := range []string{"versioning", "publicAccessBlock", "versions", "tagging", "default-storage-class", "lifecycle"} {
		if r.URL.Query().Has(kind) {
			allowed := map[string]bool{kind: true, "x-id": true}
			if kind == "versions" {
				for _, k := range []string{"prefix", "delimiter", "max-keys", "encoding-type", "key-marker", "version-id-marker"} {
					allowed[k] = true
				}
			}
			for k := range r.URL.Query() {
				if !allowed[k] {
					fail(w, r, "InvalidArgument", "Incompatible bucket query: "+k)
					return
				}
			}
			if r.URL.Query().Get(kind) != "" {
				fail(w, r, "InvalidArgument", "Bucket subresource must not have a value.")
				return
			}
			if kind == "tagging" {
				g.bucketTags(w, r, name)
			} else if kind == "lifecycle" {
				g.bucketLifecycle(w, r, name)
			} else if kind == "versions" {
				g.listVersions(w, r, name)
			} else {
				g.bucketConfiguration(w, r, name, kind)
			}
			return
		}
	}
	if r.URL.Query().Has("versionId") || r.URL.Query().Has("key-marker") || r.URL.Query().Has("version-id-marker") {
		fail(w, r, "InvalidArgument", "Version cursors require ListObjectVersions.")
		return
	}
	if r.Method != "GET" {
		for k := range r.URL.Query() {
			if k != "x-id" {
				fail(w, r, "NotImplemented", "Unsupported bucket query: "+k)
				return
			}
		}
	}
	g.bucket(w, r, name)
}
func (g *Gateway) root(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		fail(w, r, "MethodNotAllowed", "Use GET to list buckets.")
		return
	}
	type item struct {
		Name         string
		CreationDate string
		BucketRegion string
	}
	result := struct {
		XMLName xml.Name `xml:"ListAllMyBucketsResult"`
		XMLNS   string   `xml:"xmlns,attr"`
		Buckets []item   `xml:"Buckets>Bucket"`
	}{XMLNS: ns, Buckets: []item{}}
	buckets, err := g.Store.Buckets()
	if err != nil {
		fromError(w, r, err)
		return
	}
	for _, b := range buckets {
		result.Buckets = append(result.Buckets, item{b.Name, b.Created.Format(time.RFC3339), b.Region})
	}
	writeXML(w, 200, result)
}
func (g *Gateway) bucket(w http.ResponseWriter, r *http.Request, name string) {
	if r.URL.Query().Has("location") {
		if r.Method != "GET" {
			fail(w, r, "NotImplemented", "Only GetBucketLocation is supported.")
			return
		}
		b, err := g.Store.BucketContext(r.Context(), name)
		if err != nil {
			fromError(w, r, err)
			return
		}
		region := b.Region
		if region == "us-east-1" {
			region = ""
		}
		writeXML(w, 200, struct {
			XMLName xml.Name `xml:"LocationConstraint"`
			XMLNS   string   `xml:"xmlns,attr"`
			Region  string   `xml:",chardata"`
		}{XMLNS: ns, Region: region})
		return
	}
	switch r.Method {
	case "PUT":
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil {
			fail(w, r, "MalformedXML", "Bucket configuration exceeds 4 KiB.")
			return
		}
		region := "us-east-1"
		if len(body) > 0 {
			var conf struct {
				XMLName xml.Name `xml:"CreateBucketConfiguration"`
				Region  string   `xml:"LocationConstraint"`
			}
			if xml.Unmarshal(body, &conf) != nil || conf.Region == "" {
				fail(w, r, "MalformedXML", "Expected a CreateBucketConfiguration with LocationConstraint.")
				return
			}
			region = conf.Region
		}
		found := false
		for _, v := range Regions {
			if region == v {
				found = true
			}
		}
		if !found {
			fail(w, r, "InvalidLocationConstraint", "This simulator supports us-east-1, us-west-2, ap-northeast-1 and eu-west-1.")
			return
		}
		if err := g.S3.Create(name, region); err != nil {
			fromError(w, r, err)
			return
		}
		w.Header().Set("Location", "/"+name)
		w.Header().Set("x-amz-bucket-region", region)
		w.WriteHeader(200)
	case "HEAD":
		b, err := g.Store.BucketContext(r.Context(), name)
		if err != nil {
			fromError(w, r, err)
			return
		}
		w.Header().Set("x-amz-bucket-region", b.Region)
		w.WriteHeader(200)
	case "DELETE":
		if err := g.S3.DeleteBucket(name); err != nil {
			fromError(w, r, err)
			return
		}
		w.WriteHeader(204)
	case "GET":
		g.list(w, r, name)
	default:
		fail(w, r, "MethodNotAllowed", "Unsupported bucket method.")
	}
}

type listedObject struct {
	Key          string
	LastModified string
	ETag         string
	Size         int
	StorageClass string
}
type commonPrefix struct{ Prefix string }
type cursor struct{ Bucket, Prefix, Delimiter, Last string }

func (g *Gateway) list(w http.ResponseWriter, r *http.Request, name string) {
	q := r.URL.Query()
	v1 := !q.Has("list-type")
	if !v1 && q.Get("list-type") != "2" {
		fail(w, r, "NotImplemented", "Use ListObjectsV2 (list-type=2) or ListObjects (no list-type).")
		return
	}
	if v1 && (q.Has("continuation-token") || q.Has("start-after")) || !v1 && q.Has("marker") {
		fail(w, r, "InvalidArgument", "marker belongs to ListObjects; continuation-token and start-after belong to ListObjectsV2.")
		return
	}
	b, classes, err := g.currentObjects(r.Context(), name)
	if err != nil {
		fromError(w, r, err)
		return
	}
	prefix, delimiter := q.Get("prefix"), q.Get("delimiter")
	if !validText(prefix) || !validText(delimiter) {
		fail(w, r, "InvalidArgument", "Invalid prefix or delimiter.")
		return
	}
	limit := 1000
	if q.Has("max-keys") {
		limit, err = strconv.Atoi(q.Get("max-keys"))
		if err != nil || limit < 0 || limit > 1000 {
			fail(w, r, "InvalidArgument", "max-keys must be between 0 and 1000.")
			return
		}
	}
	encoded := q.Get("encoding-type")
	if encoded != "" && encoded != "url" {
		fail(w, r, "InvalidArgument", "Only URL encoding is supported.")
		return
	}
	after := q.Get("start-after")
	if v1 {
		if after = q.Get("marker"); !validText(after) {
			fail(w, r, "InvalidArgument", "Invalid marker.")
			return
		}
	}
	if t := q.Get("continuation-token"); t != "" {
		raw, e := base64.RawURLEncoding.DecodeString(t)
		var c cursor
		if e != nil || json.Unmarshal(raw, &c) != nil || c.Bucket != name || c.Prefix != prefix || c.Delimiter != delimiter {
			fail(w, r, "InvalidArgument", "Invalid continuation token for this listing.")
			return
		}
		after = c.Last
	}
	type entry struct {
		name string
		obj  *core.Object
	}
	entries := []entry{}
	seen := map[string]bool{}
	for i := range b.Objects {
		o := &b.Objects[i]
		if !strings.HasPrefix(o.Key, prefix) {
			continue
		}
		if delimiter != "" {
			if j := strings.Index(strings.TrimPrefix(o.Key, prefix), delimiter); j >= 0 {
				p := o.Key[:len(prefix)+j+len(delimiter)]
				if !seen[p] && p > after {
					entries = append(entries, entry{name: p})
					seen[p] = true
				}
				continue
			}
		}
		if o.Key > after {
			entries = append(entries, entry{o.Key, o})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	result := struct {
		XMLName               xml.Name `xml:"ListBucketResult"`
		XMLNS                 string   `xml:"xmlns,attr"`
		Name                  string
		Prefix                string
		Delimiter             string `xml:",omitempty"`
		MaxKeys               int
		KeyCount              *int
		IsTruncated           bool
		Marker                *string
		NextMarker            string `xml:",omitempty"`
		ContinuationToken     string `xml:",omitempty"`
		NextContinuationToken string `xml:",omitempty"`
		StartAfter            string `xml:",omitempty"`
		EncodingType          string `xml:",omitempty"`
		Contents              []listedObject
		CommonPrefixes        []commonPrefix
	}{XMLNS: ns, Name: name, Prefix: prefix, Delimiter: delimiter, MaxKeys: limit, ContinuationToken: q.Get("continuation-token"), StartAfter: q.Get("start-after"), EncodingType: encoded}
	encode := func(s string) string {
		if encoded == "url" {
			return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
		}
		return s
	}
	if len(entries) > limit && limit > 0 {
		result.IsTruncated = true
		entries = entries[:limit]
		last := entries[len(entries)-1].name
		if !v1 {
			raw, _ := json.Marshal(cursor{name, prefix, delimiter, last})
			result.NextContinuationToken = base64.RawURLEncoding.EncodeToString(raw)
		} else if delimiter != "" {
			// Without a delimiter the last Key is the next marker, as in AWS.
			result.NextMarker = encode(last)
		}
	} else if limit == 0 {
		entries = nil
	}
	if v1 {
		marker := encode(after)
		result.Marker = &marker
	} else {
		count := len(entries)
		result.KeyCount = &count
	}
	result.Prefix = encode(prefix)
	result.Delimiter = encode(delimiter)
	result.StartAfter = encode(result.StartAfter)
	for _, e := range entries {
		if e.obj == nil {
			result.CommonPrefixes = append(result.CommonPrefixes, commonPrefix{encode(e.name)})
		} else {
			o := e.obj
			class := classes[o.Key]
			if class == "" {
				class = s3StandardClass
			}
			result.Contents = append(result.Contents, listedObject{encode(o.Key), o.Modified.Format(time.RFC3339), o.ETag, o.Size, class})
		}
	}
	writeXML(w, 200, result)
}

// currentObjects reads the current object view and each object's saved class
// from one snapshot. Without the version store every object is STANDARD.
func (g *Gateway) currentObjects(ctx context.Context, name string) (core.Bucket, map[string]string, error) {
	if g.S3 == nil {
		b, err := g.Store.BucketContext(ctx, name)
		return b, nil, err
	}
	return g.S3.CurrentObjectsContext(ctx, name)
}

// s3ReadIfMatch validates the entire combined field before testing the
// selected representation. Weak tags are valid list members but never match.
func s3ReadIfMatch(fields []string, selected string) bool {
	value := strings.Trim(strings.Join(fields, ","), " \t")
	if value == "*" {
		return true
	}
	matched := false
	for value != "" {
		tag, weak := strings.CutPrefix(value, "W/")
		if len(tag) < 2 || tag[0] != '"' {
			return false
		}
		end := strings.IndexByte(tag[1:], '"') + 1
		if end == 0 {
			return false
		}
		// Inside the quotes RFC 9110 etagc excludes controls, space and DEL.
		for i := 1; i < end; i++ {
			if tag[i] <= ' ' || tag[i] == 0x7f {
				return false
			}
		}
		matched = matched || !weak && tag[:end+1] == selected
		rest := strings.TrimLeft(tag[end+1:], " \t")
		if rest == "" {
			return matched
		}
		if rest[0] != ',' {
			return false
		}
		value = strings.TrimLeft(rest[1:], " \t")
	}
	return false
}

func (g *Gateway) object(w http.ResponseWriter, r *http.Request, name, key string, permitted func(action, resource string) bool) {
	switch r.Method {
	case "PUT":
		attributes, err := s3RequestMetadata(r.Header)
		if err != nil {
			fromError(w, r, err)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, core.MaxObjectBytes))
		if err != nil {
			fail(w, r, "EntityTooLarge", "Object exceeds the 8 MiB simulator limit.")
			return
		}
		if attributes.Checksum, err = s3BodyChecksum(r, data); err != nil {
			fromError(w, r, err)
			return
		}
		obj, err := g.S3.PutObjectContext(r.Context(), name, key, s3Write{ContentType: s3ContentType(r.Header), Data: data, Match: r.Header.Get("If-Match"), None: r.Header.Get("If-None-Match"), Class: r.Header.Get("X-Amz-Storage-Class"), Attributes: attributes})
		if err != nil {
			fromError(w, r, err)
			return
		}
		attributes.Checksum.writeHeaders(w.Header())
		w.Header().Set("ETag", obj.ETag)
		if obj.ID != "" {
			w.Header().Set("x-amz-version-id", obj.ID)
		}
		w.WriteHeader(200)
	case "GET", "HEAD":
		mode := r.Header.Get("x-amz-checksum-mode")
		if mode != "" && !strings.EqualFold(mode, "ENABLED") { // The AWS CRT client writes it in lower case.
			fail(w, r, "InvalidArgument", "x-amz-checksum-mode must be ENABLED.")
			return
		}
		obj, err := g.S3.GetContext(r.Context(), name, key, r.URL.Query().Get("versionId"))
		// Only a caller who may list the bucket is told that a key has no object.
		// https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObject.html
		absent := core.Code(err) == "NoSuchKey" || obj.Marker && !r.URL.Query().Has("versionId")
		if absent && !permitted("s3:ListBucket", "arn:aws:s3:::"+name) {
			return
		}
		if err != nil {
			fromError(w, r, err)
			return
		}
		if obj.ID != "" {
			w.Header().Set("x-amz-version-id", obj.ID)
		}
		if obj.Marker {
			w.Header().Set("x-amz-delete-marker", "true")
			if r.URL.Query().Has("versionId") {
				w.Header().Set("Last-Modified", obj.Modified.Format(http.TimeFormat))
				fail(w, r, "MethodNotAllowed", "The specified version is a delete marker.")
			} else {
				fail(w, r, "NoSuchKey", "The current version is a delete marker.")
			}
			return
		}
		w.Header().Set("ETag", obj.ETag)
		w.Header().Set("Last-Modified", obj.Modified.Format(http.TimeFormat))
		w.Header().Set("Accept-Ranges", "bytes")
		// Like S3, STANDARD objects omit the header; other saved classes name it.
		if obj.StorageClass != "" && obj.StorageClass != s3StandardClass {
			w.Header().Set("x-amz-storage-class", obj.StorageClass)
		}
		if match := r.Header.Values("If-Match"); len(match) != 0 {
			if !s3ReadIfMatch(match, obj.ETag) {
				fail(w, r, "PreconditionFailed", "ETag does not match.")
				return
			}
			if len(match) != 1 || match[0] != "*" && match[0] != obj.ETag {
				// ServeContent rechecks only the first field value. Preserve a
				// true If-Match and its precedence over If-Unmodified-Since.
				r = r.Clone(r.Context())
				r.Header.Set("If-Match", obj.ETag)
			}
		}
		if mode == "" {
			obj.Attributes.Checksum = nil
		}
		answer := s3ObjectWriter{w, obj.Attributes, r.Header.Get("Authorization") != ""}
		if none := r.Header.Get("If-None-Match"); none == "*" || none == obj.ETag {
			answer.WriteHeader(304)
			return
		}
		if value := r.Header.Get("Range"); value != "" && !validRange(value, obj.Size) {
			fail(w, r, "InvalidRange", "Only a valid single byte range is supported.")
			return
		}
		w.Header().Set("Content-Type", obj.ContentType)
		http.ServeContent(answer, r, key, obj.Modified, bytes.NewReader(obj.Data))
	case "DELETE":
		obj, err := g.S3.DeleteContext(r.Context(), name, key, r.URL.Query().Get("versionId"))
		if err != nil {
			fromError(w, r, err)
			return
		}
		if obj.ID != "" {
			w.Header().Set("x-amz-version-id", obj.ID)
		}
		if obj.Marker {
			w.Header().Set("x-amz-delete-marker", "true")
		}
		w.WriteHeader(204)
	default:
		fail(w, r, "MethodNotAllowed", "Unsupported object method.")
	}
}

// permission maps protocol operations to the documented S3 IAM action and ARN.
func permission(r *http.Request) (string, string) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	name, key, object := strings.Cut(path, "/")
	if name == "" {
		return "s3:ListAllMyBuckets", "*"
	}
	resource := "arn:aws:s3:::" + name
	if object && key != "" {
		resource += "/" + key
		if multipartIntent(r.URL.Query()) {
			if r.Method == "DELETE" {
				return "s3:AbortMultipartUpload", resource
			}
			if r.Method == "GET" {
				return "s3:ListMultipartUploadParts", resource
			}
			return "s3:PutObject", resource
		}
		switch r.Method {
		case "PUT":
			return "s3:PutObject", resource
		case "DELETE":
			if r.URL.Query().Has("versionId") {
				return "s3:DeleteObjectVersion", resource
			}
			return "s3:DeleteObject", resource
		default:
			if r.URL.Query().Has("versionId") {
				return "s3:GetObjectVersion", resource
			}
			return "s3:GetObject", resource
		}
	}
	if r.URL.Query().Has("uploads") {
		return "s3:ListBucketMultipartUploads", resource
	}
	if r.URL.Query().Has("tagging") {
		if r.Method == "GET" {
			return "s3:GetBucketTagging", resource
		}
		return "s3:PutBucketTagging", resource
	}
	if r.URL.Query().Has("versions") {
		return "s3:ListBucketVersions", resource
	}
	if r.URL.Query().Has("versioning") {
		if r.Method == "PUT" {
			return "s3:PutBucketVersioning", resource
		}
		return "s3:GetBucketVersioning", resource
	}
	if r.URL.Query().Has("publicAccessBlock") {
		if r.Method == "GET" {
			return "s3:GetBucketPublicAccessBlock", resource
		}
		return "s3:PutBucketPublicAccessBlock", resource
	}
	if r.URL.Query().Has("default-storage-class") {
		if r.Method == "GET" {
			return "s3:GetBucketDefaultStorageClass", resource
		}
		return "s3:PutBucketDefaultStorageClass", resource
	}
	if r.URL.Query().Has("lifecycle") {
		if r.Method == "GET" {
			return "s3:GetLifecycleConfiguration", resource
		}
		return "s3:PutLifecycleConfiguration", resource
	}
	if r.URL.Query().Has("location") {
		return "s3:GetBucketLocation", resource
	}
	switch r.Method {
	case "PUT":
		return "s3:CreateBucket", resource
	case "DELETE":
		return "s3:DeleteBucket", resource
	default:
		return "s3:ListBucket", resource
	}
}

func validRange(value string, size int) bool {
	if !strings.HasPrefix(value, "bytes=") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(parts) != 2 || size == 0 {
		return false
	}
	if parts[0] == "" {
		suffix, e := strconv.Atoi(parts[1])
		return e == nil && suffix > 0
	}
	start, e := strconv.Atoi(parts[0])
	if e != nil || start < 0 || start >= size {
		return false
	}
	if parts[1] == "" {
		return true
	}
	end, e := strconv.Atoi(parts[1])
	return e == nil && end >= start
}
