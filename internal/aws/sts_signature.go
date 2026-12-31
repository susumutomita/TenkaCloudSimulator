package aws

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

// NativeSDKServices are the signing services a TCSIMOPERATOR or assumed-role
// session may use. Hosts read the same list from the capability document.
var NativeSDKServices = []string{"sts", "iam", "cloudformation", "ssm", "lambda", cognitoUserPoolsSigningName, "kms", "s3", "cloudtrail", "wafv2", "elasticloadbalancing", "ec2", "ecr", dataChannelService}

type sdkSignature struct {
	key, date, region, service, scope, headers, signature string
}

func parseSDKSignature(r *http.Request) (sdkSignature, error) {
	return parseRequestSignature(r, nil)
}

func parseRequestSignature(r *http.Request, routes *ServiceRoutes) (sdkSignature, error) {
	return parseScopedSignature(r, routes, false)
}

func parseScopedSignature(r *http.Request, routes *ServiceRoutes, emulatorRole bool) (sdkSignature, error) {
	fail := func() (sdkSignature, error) { return sdkSignature{}, errSignedHeader }
	if len(r.Header.Values("Authorization")) != 1 {
		return fail()
	}
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 ") || len(authorization) > 4096 {
		return fail()
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(authorization, "AWS4-HMAC-SHA256 "), ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || fields[key] != "" || value == "" {
			return fail()
		}
		fields[key] = value
	}
	if len(fields) != 3 || fields["Credential"] == "" || fields["SignedHeaders"] == "" || fields["Signature"] == "" {
		return fail()
	}
	parts := strings.Split(fields["Credential"], "/")
	if len(parts) != 5 || strings.HasPrefix(parts[0], "TCSIM") == emulatorRole || len(parts[1]) != 8 || parts[4] != "aws4_request" {
		return fail()
	}
	region := slices.Index(Regions, parts[2])
	if region < 0 {
		return fail()
	}
	// This native credential surface is the exact subset needed by unchanged
	// CloudFormation/SSM problems, the bounded Cognito metadata surface,
	// participants using a problem's own Lambda function, reading the CloudTrail
	// event history, and the web ACLs, load balancers, networks and instances of a
	// problem. Other services fail closed.
	serviceSupported := false
	for _, service := range NativeSDKServices {
		serviceSupported = serviceSupported || service == parts[3]
	}
	forwarded := routes.delegated(parts[3]) && (parts[0] == "TCSIMOPERATOR" || emulatorRole)
	routed := forwarded || routes.enabled(parts[3]) && parts[0] == "TCSIMOPERATOR"
	if r.URL.RawQuery != "" && parts[3] != "s3" && parts[3] != dataChannelService && !forwarded && serviceSupported {
		return fail()
	}
	if parts[3] == "kms" && !forwarded && !kmsSignedDescribeRequest(r, parts[0]) {
		return fail()
	}
	decoded, err := hex.DecodeString(fields["Signature"])
	if err != nil || len(decoded) != 32 {
		return fail()
	}
	// The Region is the one of the list, so a log that names it shows nothing of the header.
	signature := sdkSignature{parts[0], parts[1], Regions[region], parts[3], strings.Join(parts[1:], "/"), fields["SignedHeaders"], fields["Signature"]}
	if emulatorRole && !forwarded || !serviceSupported && !routed {
		if routes == nil {
			return fail()
		}
		return signature, unserved(parts[3])
	}
	if parts[3] == "cloudtrail" && !forwarded {
		if routes.delegated(parts[3]) { // The AWS Emulator does not know the roles of this simulator.
			return signature, unserved(parts[3])
		}
		if !cloudTrailSignedLookup(r) {
			return signature, Refusal{parts[3], "TenkaCloud Simulator serves only LookupEvents to signed cloudtrail requests."}
		}
	}
	return signature, nil
}

func sdkHMAC(key []byte, value string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(value))
	return h.Sum(nil)
}

func verifyRequestSignature(r *http.Request, s sdkSignature, secret string, now time.Time, routes *ServiceRoutes) error {
	fail := func() error { return fmt.Errorf("local SigV4 signature verification failed") }
	if routes.delegated(s.service) {
		return verifyRelayed(r, s, secret, now)
	}
	handoff := (r.URL.Path == "/_simulator/v1/console-handoffs" || r.URL.Path == "/_simulator/v1/terminal-handoffs") && s.service == "sts"
	lambdaREST := s.service == "lambda"
	// A native Lambda route keeps the existing function REST paths and limits.
	routed := routes.enabled(s.service) && s.key == "TCSIMOPERATOR" && !lambdaREST
	path, query := r.URL.EscapedPath(), ""
	nativeS3 := s.service == "s3" && !routed
	// signedS3Target checks the encoding of an object path itself.
	if secret == "" || r.URL.RawPath != "" && s.service != "s3" || r.URL.User != nil {
		return fail()
	}
	switch {
	case routed:
		var ok bool
		query, ok = routedRequest(r, s.service)
		if !ok && s.service == "s3" {
			return errS3Unrouted
		}
		if !ok {
			return fail()
		}
	case nativeS3:
		var ok bool
		query, ok = nativeSignedS3Request(r)
		if !ok {
			return errS3Unrouted
		}
	case lambdaREST:
		// The REST method and path decide the operation; there is no target header.
		if !lambdaSDKPath(r.Method, r.URL.Path) || r.Header.Get("X-Amz-Target") != "" {
			return fail()
		}
		switch r.Header.Get("Content-Type") {
		case "", "application/json", "application/octet-stream", "binary/octet-stream":
		default:
			return fail()
		}
	case s.service == dataChannelService:
		if !dataChannelRequest(r) {
			return fail()
		}
		path, query = signedTwice(path), dataChannelQuery
	case (r.URL.Path != "/" && !handoff) || r.Method != "POST":
		return fail()
	case handoff:
		if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-Amz-Target") != "" {
			return fail()
		}
	case s.service == cognitoUserPoolsSigningName:
		if !strings.HasPrefix(r.Header.Get("X-Amz-Target"), cognitoidp.TargetPrefix) || r.Header.Get("Content-Type") != cognitoidp.JSONMediaType {
			return fail()
		}
	case s.service == "kms":
		if !kmsSignedDescribeRequest(r, s.key) {
			return fail()
		}
	case s.service == "cloudtrail":
		if !cloudTrailSignedLookup(r) {
			return fail()
		}
	case s.service == "wafv2" || s.service == "ecr":
		if !strings.HasPrefix(r.Header.Get("X-Amz-Target"), routeTargets[s.service]) || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
			return fail()
		}
	case s.service == "ssm":
		if !strings.HasPrefix(r.Header.Get("X-Amz-Target"), "AmazonSSM.") || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
			return fail()
		}
	case r.Header.Get("X-Amz-Target") != "" || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded"):
		return fail()
	}
	for _, name := range []string{"Content-Type", "X-Amz-Target", "X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Content-Sha256", "X-Simulator-Principal", "X-Simulator-Service", "X-Simulator-Region"} {
		if len(r.Header.Values(name)) > 1 {
			return fail()
		}
	}
	if region := r.Header.Get("X-Simulator-Region"); region != "" && region != s.region {
		return fail()
	}
	if service := r.Header.Get("X-Simulator-Service"); service != "" && service != s.service {
		return fail()
	}
	stamp := r.Header.Get("X-Amz-Date")
	if err := signedNow(stamp, s.date, now); err != nil {
		return err
	}
	names := strings.Split(s.headers, ";")
	if len(names) < 2 || len(names) > 64 || !sort.StringsAreSorted(names) {
		return fail()
	}
	seen := map[string]bool{}
	for _, name := range names {
		if name == "" || name != strings.ToLower(name) || seen[name] {
			return fail()
		}
		for _, char := range name {
			if char != '-' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
				return fail()
			}
		}
		seen[name] = true
		if name != "host" && !((routed || nativeS3) && name == "content-length" && r.ContentLength >= 0) && len(r.Header.Values(name)) == 0 {
			return fail()
		}
	}
	if !seen["host"] || !seen["x-amz-date"] || r.Header.Get("X-Amz-Security-Token") != "" && !seen["x-amz-security-token"] {
		return fail()
	}
	if (s.service == cognitoUserPoolsSigningName || s.service == "kms" || s.service == "cloudtrail" || s.service == "wafv2" || s.service == "ecr") && !seen["content-type"] {
		return fail()
	}
	// Signed dispatch and identity selectors cannot be injected after signing.
	for _, name := range []string{"x-amz-target", "x-simulator-principal", "x-simulator-region", "x-simulator-service"} {
		if r.Header.Get(name) != "" && !seen[name] {
			return fail()
		}
	}
	if routed || nativeS3 {
		if s.service != "s3" && !seen["content-type"] {
			return fail()
		}
		for name := range r.Header {
			lower := strings.ToLower(name)
			if strings.HasPrefix(lower, "x-amz-") && !seen[lower] && lower != "x-amz-content-sha256" {
				return fail()
			}
		}
	}
	// UpdateFunctionCode carries a base64 ZIP; Lambda itself caps that body at 384 KiB.
	limit := int64(256 << 10)
	if s.service == "s3" {
		limit = routedLimit(s.service)
	} else if lambdaREST {
		limit = 384 << 10
	} else if s.service == cognitoUserPoolsSigningName {
		limit = cognitoidp.RequestLimitForTarget(r.Header.Get("X-Amz-Target"))
	}
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, limit+1))
		_ = r.Body.Close()
		if err != nil || int64(len(body)) > limit {
			return fail()
		}
	}
	if nativeS3 && r.Method != http.MethodPut && r.Method != http.MethodPost && len(body) != 0 {
		return fail()
	}
	if err := r.Context().Err(); err != nil {
		return err
	}
	if version := routeVersions[s.service]; routed && version != "" {
		values, err := url.ParseQuery(string(body))
		if err != nil || len(values["Action"]) != 1 || !routeAction.MatchString(values.Get("Action")) || len(values["Version"]) != 1 || values.Get("Version") != version {
			return fail()
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	payload := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(payload[:])
	trailer := nativeS3 && s3TrailerUpload(r)
	if trailer {
		payloadHash = unsignedTrailer
	} else if nativeS3 && s3OverTLS(r) && r.Header.Get("X-Amz-Content-Sha256") == unsignedPayload {
		// The AWS CRT client, which "aws s3 cp" uses, does not hash what it sends over TLS.
		payloadHash = unsignedPayload
	}
	if supplied := r.Header.Get("X-Amz-Content-Sha256"); supplied != "" && supplied != payloadHash {
		return fail()
	}
	expected := signatureMAC(s, secret, stamp, r.Method, path, query, signedHeaderBlock(r, names), payloadHash)
	provided, _ := hex.DecodeString(s.signature)
	if !hmac.Equal(provided, expected) {
		return fail()
	}
	if trailer {
		return s3UnwrapTrailer(r, body)
	}
	return nil
}

// hostOverHTTP2 is the name of the host in a request over HTTP/2. Some SDKs sign
// it in place of the header host.
const hostOverHTTP2 = ":authority"

func signedHeaderBlock(r *http.Request, names []string) string {
	var canonical strings.Builder
	for _, name := range names {
		value := r.Host
		if name == "content-length" && r.ContentLength >= 0 {
			value = fmt.Sprint(r.ContentLength)
		} else if name != "host" && name != hostOverHTTP2 {
			values := append([]string(nil), r.Header.Values(name)...)
			for i := range values {
				values[i] = strings.Join(strings.Fields(values[i]), " ")
			}
			value = strings.Join(values, ",")
		}
		canonical.WriteString(name + ":" + value + "\n")
	}
	return canonical.String()
}

func signatureMAC(s sdkSignature, secret, stamp, method, path, query, headers, payloadHash string) []byte {
	request := method + "\n" + path + "\n" + query + "\n" + headers + "\n" + s.headers + "\n" + payloadHash
	digest := sha256.Sum256([]byte(request))
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + s.scope + "\n" + hex.EncodeToString(digest[:])
	dateKey := sdkHMAC([]byte("AWS4"+secret), s.date)
	regionKey := sdkHMAC(dateKey, s.region)
	serviceKey := sdkHMAC(regionKey, s.service)
	return sdkHMAC(sdkHMAC(serviceKey, "aws4_request"), toSign)

}

// MQTTPath is where AWS IoT Core serves MQTT over WebSocket.
const MQTTPath = "/mqtt"

// mqttQuery lists the parameters of a presigned MQTT URL. AWS IoT appends the
// session token after signing, so the token and the signature are not signed.
// https://docs.aws.amazon.com/iot/latest/developerguide/iam-users-groups-roles.html
var mqttQuery = map[string]bool{"X-Amz-Algorithm": true, "X-Amz-Credential": true, "X-Amz-Date": true, "X-Amz-Expires": true, "X-Amz-SignedHeaders": true, "X-Amz-Signature": false, "X-Amz-Security-Token": false}

// SignedMQTT reports whether r asks for MQTT over WebSocket with a local
// access key whose signature must be verified.
func SignedMQTT(r *http.Request) bool {
	if r.URL.Path != MQTTPath {
		return false
	}
	key := r.URL.Query().Get("X-Amz-Credential")
	return strings.HasPrefix(key, "TCSIMOPERATOR/") || strings.HasPrefix(key, "TCSIMASIA")
}

func parseMQTTSignature(r *http.Request) (sdkSignature, url.Values, error) {
	fail := func() (sdkSignature, url.Values, error) {
		return sdkSignature{}, nil, fmt.Errorf("invalid local presigned MQTT URL")
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(r.URL.RawQuery) > 4096 || r.Method != http.MethodGet || r.URL.RawPath != "" || r.Header.Get("Authorization") != "" {
		return fail()
	}
	for name, values := range query {
		if _, known := mqttQuery[name]; !known || len(values) != 1 {
			return fail()
		}
	}
	// Only the host is signed, so no header may select an identity or a Region.
	for name := range r.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-simulator-") || strings.HasPrefix(lower, "x-amz-") {
			return fail()
		}
	}
	parts := strings.Split(query.Get("X-Amz-Credential"), "/")
	if len(parts) != 5 || len(parts[1]) != 8 || !slices.Contains(Regions, parts[2]) || parts[3] != "iotdevicegateway" || parts[4] != "aws4_request" || query.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || query.Get("X-Amz-SignedHeaders") != "host" {
		return fail()
	}
	return sdkSignature{key: parts[0], date: parts[1], region: parts[2], service: parts[3], scope: strings.Join(parts[1:], "/"), headers: "host", signature: query.Get("X-Amz-Signature")}, query, nil
}

func verifyMQTTSignature(r *http.Request, s sdkSignature, query url.Values, secret string, now time.Time) error {
	fail := fmt.Errorf("local SigV4 signature verification failed")
	valid := 5 * time.Minute
	if query.Has("X-Amz-Expires") {
		seconds, err := strconv.ParseUint(query.Get("X-Amz-Expires"), 10, 20)
		if err != nil || seconds == 0 {
			return fail
		}
		valid = min(valid, time.Duration(seconds)*time.Second)
	}
	stamp := query.Get("X-Amz-Date")
	date, err := time.Parse("20060102T150405Z", stamp)
	if secret == "" || err != nil || date.Format("20060102") != s.date || date.Before(now.Add(-valid)) || date.After(now.Add(5*time.Minute)) {
		return fail
	}
	signed := url.Values{}
	for name, values := range query {
		if mqttQuery[name] {
			signed[name] = values
		}
	}
	// No permitted value holds a space, so Encode is the SigV4 canonical form.
	empty := sha256.Sum256(nil)
	expected := signatureMAC(s, secret, stamp, r.Method, MQTTPath, signed.Encode(), signedHeaderBlock(r, []string{"host"}), hex.EncodeToString(empty[:]))
	provided, err := hex.DecodeString(s.signature)
	if err != nil || !hmac.Equal(provided, expected) {
		return fail
	}
	return nil
}

// lambdaSDKPath admits the Lambda REST operations a signed SDK session may call:
// ListFunctions, GetFunction, GetFunctionConfiguration, Invoke, UpdateFunctionCode,
// CreateFunction and DeleteFunction, and those of the resource policy and the URL
// of a function. Function names must be plain names (no ARN, no escaping), so
// the canonical path equals the request path.
func lambdaSDKPath(method, path string) bool {
	const prefix = "/2015-03-31/functions"
	url := strings.HasPrefix(path, lambdaURLAPI+"/")
	if url {
		path = prefix + strings.TrimPrefix(path, lambdaURLAPI)
	}
	if !url && (path == prefix || path == prefix+"/") {
		return method == "GET" || method == "POST"
	}
	rest, ok := strings.CutPrefix(path, prefix+"/")
	if !ok {
		return false
	}
	name, operation, _ := strings.Cut(rest, "/")
	if name == "" || len(name) > 64 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		return false
	}
	if url {
		return operation == "url" && (method == "GET" || method == "POST" || method == "DELETE")
	}
	switch operation {
	case "":
		return method == "GET" || method == "DELETE"
	case "policy":
		return method == "GET" || method == "POST"
	case "configuration", "configuration/":
		return method == "GET"
	case "invocations", "invocations/":
		return method == "POST"
	case "code", "code/":
		return method == "PUT"
	}
	sid, ok := strings.CutPrefix(operation, "policy/")
	return ok && lambdaStatementID.MatchString(sid) && method == "DELETE"
}
