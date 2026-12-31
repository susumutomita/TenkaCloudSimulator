package aws

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Why a signed request was not authenticated. Any other error is a signature
// that does not match.
var (
	errSignedHeader = errors.New("invalid local SigV4 authentication")
	errLocalKey     = errors.New("invalid or expired local AWS credentials")
	errStaleSigned  = errors.New("signed at another time than the clock of the simulator")
	errSessionState = errors.New("the role of the local session could not be read")
)

// Why the simulator does not serve an S3 request, whether or not its signature
// matches. A client reads these texts.
var (
	errS3Unrouted    = errors.New("TenkaCloud Simulator does not serve this signed S3 request. Its operation, or a query parameter, a header or the spelling of the path, is not supported.")
	errS3Chunks      = errors.New("The aws-chunked body or its trailing checksum is malformed or incomplete.")
	errRoleDelegated = errors.New("This simulator leaves the service to the AWS Emulator, which does not know the roles of the simulator. A role session cannot call the service here.")
)

// RefuseSignedS3 answers a request that is signed for S3 and could not be
// authenticated, and reports whether r is one. err is nil when r names a second
// identity. The code tells a signer what to change. It never tells an unknown
// key from an expired or deleted session.
// https://docs.aws.amazon.com/AmazonS3/latest/developerguide/ErrorResponses.html
func RefuseSignedS3(w http.ResponseWriter, r *http.Request, err error) bool {
	if r53SigningService(r.Header.Get("Authorization")) != "s3" {
		return false
	}
	s3ResponseHeaders(w)
	switch {
	case err == nil:
		fail(w, r, "InvalidRequest", "Send the signature or an access token of the simulator, not both.")
	case errors.Is(err, errSignedHeader):
		fail(w, r, "AuthorizationHeaderMalformed", "The Authorization header is not a SigV4 header for this simulator. Its Region has to be one of "+strings.Join(Regions, ", ")+".")
	case errors.Is(err, errS3Unrouted), errors.Is(err, errRoleDelegated):
		fail(w, r, "NotImplemented", err.Error())
	case errors.Is(err, errS3Chunks):
		fail(w, r, "InvalidRequest", err.Error())
	case errors.Is(err, errSessionState):
		fail(w, r, "InternalError", "Identity state could not be read.")
	case errors.Is(err, errLocalKey):
		fail(w, r, "InvalidAccessKeyId", "The local access key and session token are not valid, or their session has ended.")
	case errors.Is(err, errStaleSigned):
		fail(w, r, "RequestTimeTooSkewed", "The request was signed more than 5 minutes before or after the time of the simulator.")
	default:
		fail(w, r, "SignatureDoesNotMatch", "The signature does not match the request. Sign the host, every x-amz- header and the SHA-256 of the body with the local secret key.")
	}
	return true
}

// s3SignedPath is the one encoding of an object path that SigV4 signs: every
// byte except "/" and the unreserved characters is escaped, once. A request
// that spells its path in another way is refused, so the signed bytes and the
// authorized object are always the same.
// https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html
func s3SignedPath(path string) string { return strings.ReplaceAll(strictEscape(path), "%2F", "/") }

// signedS3Target splits the path of a signed request into its bucket and key.
// The key is empty for a bucket, which some SDKs write with a "/" at the end.
func signedS3Target(u *url.URL) (bucket, key string, ok bool) {
	if u.EscapedPath() != s3SignedPath(u.Path) || !strings.HasPrefix(u.Path, "/") || strings.Contains(u.Path, "//") {
		return "", "", false
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", "", false
		}
	}
	bucket, key, _ = strings.Cut(u.Path[1:], "/")
	return bucket, key, true
}

// s3HostBucketKey carries the bucket that a request names in its host. Only the
// entry of a virtual machine sets it: a loopback address has no such host.
type s3HostBucketKey struct{}

// s3PathStyle writes the bucket of the host into the path, as every handler here
// expects it. The signature covers the path as it was sent.
func s3PathStyle(r *http.Request) *http.Request {
	bucket, _ := r.Context().Value(s3HostBucketKey{}).(string)
	if bucket == "" {
		return r
	}
	clone, target := r.WithContext(r.Context()), *r.URL
	target.Path, target.RawPath = "/"+bucket+r.URL.Path, "/"+bucket+r.URL.EscapedPath()
	clone.URL = &target
	return clone
}

// nativeSignedS3Request returns the canonical query of a request that the
// native store serves to a signature. The policy of the caller decides later.
func nativeSignedS3Request(r *http.Request) (string, bool) {
	u, trailer := r.URL, s3TrailerUpload(r)
	if u.IsAbs() || u.Host != "" || u.ForceQuery || u.Opaque != "" || len(u.RawQuery) > 4096 || len(r.Trailer) != 0 ||
		len(r.TransferEncoding) != 0 && !trailer || s3ChunkedBody(r.Header) && !trailer {
		return "", false
	}
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-simulator-") {
			return "", false
		}
	}
	return signedS3Request(s3PathStyle(r))
}

// s3TrailerUpload reports the upload that the AWS SDKs send over TLS: chunks
// without signatures, and the checksum of the content after them.
// https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-streaming-trailers.html
func s3TrailerUpload(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get("X-Amz-Content-Sha256") == unsignedTrailer && s3OverTLS(r)
}

// s3OverTLS reports a connection on which a body needs no hash in its signature.
func s3OverTLS(r *http.Request) bool { return r.TLS != nil || fromInstance(r.Context()) }

// s3UnwrapTrailer replaces the chunks by the content, and the trailer by the
// header of the same name, which the handler of the upload verifies.
func s3UnwrapTrailer(r *http.Request, framed []byte) error {
	name := strings.ToLower(r.Header.Get("X-Amz-Trailer"))
	length, err := strconv.Atoi(r.Header.Get("X-Amz-Decoded-Content-Length"))
	if err != nil || !strings.HasPrefix(name, "x-amz-checksum-") || r.Header.Get(name) != "" {
		return errS3Chunks
	}
	content := make([]byte, 0, len(framed))
	for {
		line, rest, ok := bytes.Cut(framed, []byte("\r\n"))
		size, err := strconv.ParseUint(string(line), 16, 31)
		if !ok || err != nil {
			return errS3Chunks
		}
		framed = rest
		if size == 0 {
			break
		}
		if uint64(len(framed)) < size+2 || string(framed[size:size+2]) != "\r\n" {
			return errS3Chunks
		}
		content, framed = append(content, framed[:size]...), framed[size+2:]
	}
	trailer, end, ok := strings.Cut(string(framed), "\r\n")
	key, value, named := strings.Cut(trailer, ":")
	if !ok || end != "\r\n" && end != "" || !named || strings.ToLower(key) != name || len(content) != length {
		return errS3Chunks
	}
	var codings []string
	for _, coding := range strings.Split(strings.Join(r.Header.Values("Content-Encoding"), ","), ",") {
		if coding = strings.TrimSpace(coding); coding != "" && !strings.EqualFold(coding, "aws-chunked") {
			codings = append(codings, coding)
		}
	}
	for _, header := range []string{"X-Amz-Trailer", "X-Amz-Decoded-Content-Length", "X-Amz-Content-Sha256", "Content-Encoding"} {
		r.Header.Del(header)
	}
	if len(codings) != 0 {
		r.Header.Set("Content-Encoding", strings.Join(codings, ","))
	}
	r.Header.Set(name, strings.TrimSpace(value))
	r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(content)), int64(length), nil
	return nil
}
