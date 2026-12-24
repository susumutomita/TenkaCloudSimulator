package aws

import (
	"net/http"
	"net/url"
	"strings"
)

// A key may hold "=", as in the partitions of a data lake, and ":", as in the
// name of a custom source. signedPathEscapes is the one encoding of them that
// SigV4 signs, and signedPathPlain takes them out for the check of the rest.
var (
	signedPathEscapes = strings.NewReplacer("=", "%3D", ":", "%3A")
	signedPathPlain   = strings.NewReplacer("=", "-", ":", "-")
)

// nativeSignedS3Request binds the signature to the small, native path-style
// surface. It does not opt a participant into the separate operator router.
func nativeSignedS3Request(r *http.Request) (string, bool) {
	u := r.URL
	// Any other escape is refused.
	if u.IsAbs() || u.EscapedPath() != signedPathEscapes.Replace(u.Path) || u.Host != "" || u.ForceQuery || u.Opaque != "" ||
		len(u.RawQuery) > 128 || len(r.Trailer) != 0 || len(r.TransferEncoding) != 0 ||
		r.Header.Get("X-Amz-Target") != "" || r.Header.Get("Content-Encoding") != "" ||
		!plainObjectPath.MatchString(signedPathPlain.Replace(u.Path)) || strings.Contains(u.Path, "//") {
		return "", false
	}
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-simulator-") {
			return "", false
		}
	}
	name, key, object := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
	if !ValidBucket(name) {
		return "", false
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", false
		}
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", false
	}
	action := ""
	switch {
	case object && key != "" && len(key) <= 1024 && r.Method == http.MethodGet:
		action = "GetObject"
	case !object && query.Has("publicAccessBlock") && r.Method == http.MethodGet:
		action = "GetPublicAccessBlock"
	case !object && query.Has("publicAccessBlock") && r.Method == http.MethodPut:
		action = "PutPublicAccessBlock"
	default:
		return "", false
	}
	for key, values := range query {
		if len(values) != 1 {
			return "", false
		}
		switch key {
		case "publicAccessBlock":
			if object || values[0] != "" {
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
