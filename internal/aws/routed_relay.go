package aws

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A request for a service of the AWS Emulator is not interpreted here. The
// simulator authenticates its caller, signs it for the emulator if the caller
// is the operator, and leaves every operation, parameter and error to the
// owner. Only operations that Tenka completes are read; see Forward and
// ForwardEmulatorRole.

// Refusal explains why the simulator cannot serve a signed request. It says
// nothing about the credentials.
type Refusal struct{ Service, Reason string }

func (e Refusal) Error() string { return e.Reason }

// Write answers in the error format that a client of the service can read.
func (e Refusal) Write(w http.ResponseWriter, r *http.Request) {
	const code = "UnsupportedOperation"
	media := r.Header.Get("Content-Type")
	if e.Service == "s3" || e.Service == "cloudfront" || e.Service == "route53" || strings.HasPrefix(media, "application/x-www-form-urlencoded") {
		cfnError(w, ssmFailure{code, e.Reason})
		return
	}
	if !strings.HasPrefix(media, "application/x-amz-json-") {
		media = "application/json"
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("X-Amzn-ErrorType", code)
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"__type": code, "message": e.Reason})
}

// unserved explains a service that has no owner for signed requests.
func unserved(service string) Refusal {
	return Refusal{service, "TenkaCloud Simulator does not serve signed " + service + " requests from this caller. The delegation policy does not give the service to the AWS Emulator."}
}

// singleValued headers decide what a request means. Repeating one of them
// could make the simulator and the AWS Emulator read different requests.
var singleValued = []string{"Authorization", "Content-Type", "X-Amz-Content-Sha256", "X-Amz-Date", "X-Amz-Security-Token", "X-Amz-Target"}

// connectionHeaders describe one connection, not the request.
var connectionHeaders = []string{"Connection", "Expect", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// sizedMethods are those for which net/http states that a body is empty.
var sizedMethods = []string{http.MethodPost, http.MethodPut, http.MethodPatch}

// browserHeaders are the simulator's own decision, not the owner's.
var browserHeaders = []string{"Content-Security-Policy", "Set-Cookie", "X-Content-Type-Options"}

// interpretedServices have operations that Tenka completes, serves or refuses.
// It reads the operation from the body or X-Amz-Target of a POST request. AWS
// also accepts a query operation in the URL, which would escape that reading.
var interpretedServices = []string{"cloudformation", "cognito-idp", "sts", "wafv2"}

// objectMetadata are the headers that Amazon S3 stores with an object.
var objectMetadata = []string{"cache-control", "content-disposition", "content-language", "expires"}

// signInPage matches the addresses at which the AWS Emulator gives out codes and
// tokens of a user pool, with or without the name of its domain. Another service
// can have a resource there, for example one with the name login. The emulator
// takes a path with :// for a whole URL and reads only what follows its host.
var signInPage = regexp.MustCompile(`^(?s:.*://[^/]*)?/*([^/]+/+)?(login|(oauth2/+)?authorize|oauth2/+token)/*$`)

// relayable accepts every AWS request and refuses what is not one.
func relayable(r *http.Request, service string) error {
	refuse := func(reason string) error {
		return Refusal{service, "TenkaCloud Simulator cannot forward this request to the AWS Emulator: " + reason + "."}
	}
	if r.URL.IsAbs() || r.URL.Host != "" || r.URL.Opaque != "" || r.URL.User != nil || !strings.HasPrefix(r.URL.Path, "/") {
		return refuse("its target is not a path")
	}
	if strings.HasPrefix(strings.TrimLeft(r.URL.Path, "/"), "_") {
		return refuse("paths that begin with /_ belong to the simulators")
	}
	if slices.Contains(interpretedServices, service) && (r.Method != http.MethodPost || r.URL.Path != "/" || r.URL.RawQuery != "") {
		return refuse("a " + service + " operation must be a POST request to / without a query")
	}
	for owner, prefix := range routeTargets {
		if owner != service && strings.HasPrefix(r.Header.Get("X-Amz-Target"), prefix) {
			return refuse("it is signed for " + service + " and its X-Amz-Target names " + owner)
		}
	}
	for part := range strings.SplitSeq(r.URL.Path, "/") {
		if part == "." || part == ".." {
			return refuse("its path has a . or .. segment")
		}
	}
	if len(r.Header.Values("Cookie")) != 0 {
		return refuse("it carries a browser cookie")
	}
	if len(r.Header.Values("Upgrade")) != 0 || len(r.Trailer) != 0 {
		return refuse("it changes the protocol or has a trailer")
	}
	for name, values := range r.Header {
		if strings.HasPrefix(name, "X-Simulator-") {
			return refuse("it selects a local identity with an X-Simulator header")
		}
		if len(values) > 1 && slices.Contains(singleValued, name) {
			return refuse("it repeats the " + name + " header")
		}
	}
	return nil
}

func strictEscape(text string) string {
	return strings.ReplaceAll(url.QueryEscape(text), "+", "%20")
}

// canonicalTarget returns the path and the query in the form that SigV4 signs.
// Amazon S3 signs the escaped path as it is. Other services escape it again.
func canonicalTarget(service string, target *url.URL) (path, query string, ok bool) {
	path = target.EscapedPath()
	if service != "s3" {
		for strings.Contains(path, "//") {
			path = strings.ReplaceAll(path, "//", "/")
		}
		path = strings.ReplaceAll(strictEscape(path), "%2F", "/")
	}
	type parameter struct{ name, value string }
	var parameters []parameter
	for part := range strings.SplitSeq(target.RawQuery, "&") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		plainName, nameErr := url.QueryUnescape(name)
		plainValue, valueErr := url.QueryUnescape(value)
		if nameErr != nil || valueErr != nil {
			return "", "", false
		}
		parameters = append(parameters, parameter{strictEscape(plainName), strictEscape(plainValue)})
	}
	slices.SortFunc(parameters, func(a, b parameter) int {
		return strings.Compare(a.name+"\x00"+a.value, b.name+"\x00"+b.value)
	})
	parts := make([]string, len(parameters))
	for i, p := range parameters {
		parts[i] = p.name + "=" + p.value
	}
	return path, strings.Join(parts, "&"), true
}

const (
	unsignedPayload  = "UNSIGNED-PAYLOAD"
	unsignedTrailer  = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	relayedBody      = 16 << 20
	relayedArchive   = 96 << 20                            // a 50 MB Lambda archive in base64, with room
	relayedOperation = provisionDeadline + 3*relayDeadline // two waits and a preparation leave the call its own time
	relayedTransfer  = 15 * time.Minute                    // the longest Lambda invocation
)

func relayedLimit(service string) int64 {
	if service == "lambda" {
		return relayedArchive
	}
	return relayedBody
}

func relayedTime(service string) time.Duration {
	if service == "lambda" || service == "s3" || service == "states" {
		return relayedTransfer
	}
	return relayedOperation
}

func payloadHash(body []byte) string {
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

// verifiedBody fails instead of ending when the content is not what the
// caller signed. An object can be larger than the memory.
type verifiedBody struct {
	io.ReadCloser
	digest hash.Hash
	want   string
}

func (b *verifiedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.digest.Write(p[:n])
	if err == io.EOF && hex.EncodeToString(b.digest.Sum(nil)) != b.want {
		return n, errors.New("the content differs from its signed hash")
	}
	return n, err
}

// verifyRelayed authenticates an operator request of any shape. It leaves the
// content of an S3 request unread and that of all others buffered.
func verifyRelayed(r *http.Request, s sdkSignature, secret string, now time.Time) error {
	if err := relayable(r, s.service); err != nil {
		return err
	}
	invalid := errors.New("local SigV4 signature verification failed")
	stamp := r.Header.Get("X-Amz-Date")
	path, query, ok := canonicalTarget(s.service, r.URL)
	if err := signedNow(stamp, s.date, now); err != nil {
		return err
	}
	if secret == "" || !ok || !signsItsHeaders(r, s) {
		return invalid
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if s.service != "s3" || payload == "" {
		// A hash that the caller states is not used. The signature covers the
		// hash of the content itself.
		limit := relayedLimit(s.service)
		body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
		_ = r.Body.Close()
		if err != nil {
			return invalid
		}
		if int64(len(body)) > limit {
			return Refusal{s.service, fmt.Sprintf("TenkaCloud Simulator forwards %s requests of up to %d bytes.", s.service, limit)}
		}
		payload = payloadHash(body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	} else if digest, err := hex.DecodeString(payload); err == nil && len(digest) == sha256.Size {
		if r.ContentLength == 0 && payload != payloadHash(nil) {
			return invalid // nobody reads an empty body to its end
		}
		r.Body = &verifiedBody{r.Body, sha256.New(), payload}
	} else if payload != unsignedPayload && payload != unsignedTrailer {
		return Refusal{s.service, "TenkaCloud Simulator cannot sign the chunks of this upload again for the AWS Emulator. Use an HTTPS endpoint, so that the client sends unsigned chunks."}
	}
	expected := signatureMAC(s, secret, stamp, r.Method, path, query, signedHeaderBlock(r, strings.Split(s.headers, ";")), payload)
	provided, err := hex.DecodeString(s.signature)
	if err != nil || !hmac.Equal(provided, expected) {
		return invalid
	}
	return nil
}

// signedNow tells a signature that is too old or too new from one without a
// valid time. The day is the one of the scope.
func signedNow(stamp, day string, now time.Time) error {
	date, err := time.Parse("20060102T150405Z", stamp)
	if err != nil || date.Format("20060102") != day {
		return errors.New("the signature does not name one valid time")
	}
	if date.Before(now.Add(-5*time.Minute)) || date.After(now.Add(5*time.Minute)) {
		return errStaleSigned
	}
	return nil
}

var signedHeaderName = func(char rune) bool {
	return char == '-' || char >= 'a' && char <= 'z' || char >= '0' && char <= '9'
}

// signsItsHeaders requires a well-formed list that covers the host, the media
// type and every x-amz header, so that none can be added after signing.
func signsItsHeaders(r *http.Request, s sdkSignature) bool {
	names := strings.Split(s.headers, ";")
	if len(names) < 2 || len(names) > 64 || !slices.IsSorted(names) || len(slices.Compact(slices.Clone(names))) != len(names) {
		return false
	}
	for _, name := range names {
		if name == "" || strings.ContainsFunc(name, func(char rune) bool { return !signedHeaderName(char) }) {
			return false
		}
		if len(r.Header.Values(name)) == 0 && name != "host" && (name != "content-length" || r.ContentLength < 0) {
			return false
		}
	}
	for name := range r.Header {
		name = strings.ToLower(name)
		if (strings.HasPrefix(name, "x-amz-") && name != "x-amz-content-sha256" || name == "content-type") && !slices.Contains(names, name) {
			return false
		}
	}
	return slices.Contains(names, "host") && slices.Contains(names, "x-amz-date")
}

// relay sends a request to the AWS Emulator. Without a signer, the caller's
// own signature and host stay in place and the emulator verifies them. payload
// is the content hash or one of its literals. Somebody on the way can have added
// a header that the caller did not sign. Object metadata would stay with the
// object, so only what is signed goes on.
func (e *localEmulator) relay(ctx context.Context, r *http.Request, s sdkSignature, as *signer, payload string, body io.Reader, length int64) (*http.Response, error) {
	target := url.URL{Scheme: "https", Host: e.host, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
	req, err := http.NewRequestWithContext(ctx, r.Method, target.String(), body)
	if err != nil {
		return nil, err
	}
	if req.ContentLength = length; length == 0 {
		req.Body = http.NoBody
	}
	signed := strings.Split(s.headers, ";")
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		metadata := slices.Contains(objectMetadata, lower) && (s.service != "s3" || !slices.Contains(signed, lower))
		if !metadata && !slices.Contains(connectionHeaders, name) {
			req.Header[name] = slices.Clone(values)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "") // or net/http adds its own
	}
	if length == 0 && r.Header.Get("Content-Length") != "" && !slices.Contains(sizedMethods, r.Method) {
		// net/http leaves this header out, but the caller may have signed it. It
		// recognizes only the canonical spelling.
		req.Header["content-length"] = []string{"0"}
	}
	if as == nil {
		req.Host = r.Host
		return e.transport.RoundTrip(req)
	}
	if err := ctx.Err(); err != nil {
		return nil, err // The key signs nothing after the end of its grant.
	}
	req.Header.Set("X-Amz-Content-Sha256", payload)
	if as.token != "" {
		req.Header.Set("X-Amz-Security-Token", as.token)
	}
	names := []string{"host"}
	for name := range req.Header {
		if name = strings.ToLower(name); strings.HasPrefix(name, "x-amz-") || name == "content-type" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	s.headers = strings.Join(names, ";")
	path, query, ok := canonicalTarget(s.service, r.URL)
	if !ok {
		return nil, errors.New("invalid query")
	}
	mac := signatureMAC(s, as.secret, req.Header.Get("X-Amz-Date"), r.Method, path, query, signedHeaderBlock(req, names), payload)
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", as.key, s.scope, s.headers, mac))
	return e.transport.RoundTrip(req)
}

// allowTime replaces the server's deadlines, which suit local operations, for
// one forwarded request.
func allowTime(w http.ResponseWriter, service string) time.Duration {
	limit := relayedTime(service)
	control := http.NewResponseController(w)
	_ = control.SetReadDeadline(time.Now().Add(limit))
	_ = control.SetWriteDeadline(time.Now().Add(limit + 5*time.Second))
	return limit
}

// copyResponse returns the owner's answer without holding it in memory. A
// connection that breaks must not look like the end of the content.
func copyResponse(w http.ResponseWriter, resp *http.Response, content io.Reader) {
	for name, values := range resp.Header {
		if !slices.Contains(connectionHeaders, name) && !slices.Contains(browserHeaders, name) {
			w.Header()[name] = values
		}
	}
	if resp.Header.Get("Content-Type") == "" {
		// Otherwise net/http guesses one from the content, such as text/html.
		w.Header()["Content-Type"] = nil
	}
	w.WriteHeader(resp.StatusCode)
	var err error
	if resp.ContentLength < 0 {
		err = copyParts(w, content)
	} else {
		_, err = io.Copy(w, content)
	}
	if err != nil {
		panic(http.ErrAbortHandler)
	}
}

// copyParts sends the parts of a content as the owner makes them ready.
func copyParts(w http.ResponseWriter, content io.Reader) error {
	control, part := http.NewResponseController(w), make([]byte, 32<<10)
	for {
		n, end := content.Read(part)
		if n != 0 {
			if _, err := w.Write(part[:n]); err != nil {
				return err
			}
			if err := control.Flush(); err != nil {
				return err
			}
		}
		if end == io.EOF {
			return nil
		}
		if end != nil {
			return end
		}
	}
}

// adaptAttributes changes True and False, which Amazon Cognito accepts for the
// two verification attributes, to the only spelling that the AWS Emulator
// accepts. Everything else in the request stays with the owner.
func adaptAttributes(operation string, body []byte) []byte {
	if operation != "AdminCreateUser" && operation != "AdminUpdateUserAttributes" {
		return body
	}
	var request map[string]json.RawMessage
	var attributes []map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || json.Unmarshal(request["UserAttributes"], &attributes) != nil {
		return body
	}
	changed := false
	for _, attribute := range attributes {
		var name, value string
		if json.Unmarshal(attribute["Name"], &name) != nil || name != "email_verified" && name != "phone_number_verified" ||
			json.Unmarshal(attribute["Value"], &value) != nil || value != "True" && value != "False" {
			continue
		}
		attribute["Value"], changed = json.RawMessage(`"`+strings.ToLower(value)+`"`), true
	}
	if !changed {
		return body
	}
	list, err := json.Marshal(attributes)
	if err != nil {
		return body
	}
	request["UserAttributes"] = list
	adapted, err := json.Marshal(request)
	if err != nil {
		return body
	}
	return adapted
}
