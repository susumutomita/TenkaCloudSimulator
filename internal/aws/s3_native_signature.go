package aws

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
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
	errS3Unserved    = errors.New("TenkaCloud Simulator serves only header-signed, path-style GetObject, GetPublicAccessBlock and PutPublicAccessBlock to signed S3 requests. This operation, or a query parameter, a header or the spelling of the path, is not among them.")
	errS3Unrouted    = errors.New("TenkaCloud Simulator does not serve this signed S3 request. Its operation, or a query parameter, a header or the spelling of the path, is not supported.")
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
	case errors.Is(err, errS3Unserved), errors.Is(err, errS3Unrouted), errors.Is(err, errRoleDelegated):
		fail(w, r, "NotImplemented", err.Error())
	case errors.Is(err, errSessionState):
		slog.Error("S3 authentication failed", "error", err)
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

// nativeSignedS3Request binds the signature to the small, native path-style
// surface. It does not opt a participant into the separate operator router.
func nativeSignedS3Request(r *http.Request) (string, bool) {
	u := r.URL
	bucket, key, ok := signedS3Target(u)
	if !ok || !ValidBucket(bucket) || u.IsAbs() || u.Host != "" || u.ForceQuery || u.Opaque != "" ||
		len(u.RawQuery) > 128 || len(r.Trailer) != 0 || len(r.TransferEncoding) != 0 ||
		r.Header.Get("X-Amz-Target") != "" || r.Header.Get("Content-Encoding") != "" {
		return "", false
	}
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-simulator-") {
			return "", false
		}
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", false
	}
	action := ""
	switch {
	case key != "" && len(key) <= 1024 && r.Method == http.MethodGet:
		action = "GetObject"
	case key == "" && query.Has("publicAccessBlock") && r.Method == http.MethodGet:
		action = "GetPublicAccessBlock"
	case key == "" && query.Has("publicAccessBlock") && r.Method == http.MethodPut:
		action = "PutPublicAccessBlock"
	default:
		return "", false
	}
	for name, values := range query {
		if len(values) != 1 {
			return "", false
		}
		switch name {
		case "publicAccessBlock":
			if key != "" || values[0] != "" {
				return "", false
			}
		case "x-id":
			if values[0] != action {
				return "", false
			}
		default:
			return "", false
		}
	}
	return query.Encode(), true
}
