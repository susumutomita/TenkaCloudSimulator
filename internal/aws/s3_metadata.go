package aws

import (
	"encoding/json"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	// AWS limits the user-defined and the system-defined metadata of an object
	// to 2 KB each, counted over the UTF-8 bytes of the names and values.
	s3MetadataBytes = 2 << 10
	s3UserMetadata  = "x-amz-meta-"
	// Every S3 answer has this policy instead of the console's. A browser also
	// updates a cached answer with the headers of a 304. Whatever it opens has an
	// origin of its own, without scripts, forms or subresources.
	s3ObjectPolicy = "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// s3SystemHeaders are the system-defined metadata a writer chooses, besides
// the Content-Type and the storage class, which have columns of their own.
var s3SystemHeaders = []string{"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language", "Expires"}

// s3Attributes is saved as one JSON column with an object version or a
// multipart upload. Versions of older releases and objects which a simulated
// service delivers have none of them.
type s3Attributes struct {
	Checksum *s3Checksum       `json:"checksum,omitempty"`
	System   map[string]string `json:"system,omitempty"`
	User     map[string]string `json:"user,omitempty"`
}

func (a s3Attributes) save() (string, error) {
	raw, err := json.Marshal(a)
	return string(raw), err
}
func s3LoadAttributes(raw string) (s3Attributes, error) {
	var a s3Attributes
	if json.Unmarshal([]byte(raw), &a) != nil {
		return a, core.Fail("InternalError", "Saved S3 object attributes are invalid.")
	}
	return a, nil
}

// s3RequestMetadata reads the metadata headers of a request that writes an
// object. An empty system header is the same as an absent one.
func s3RequestMetadata(h http.Header) (s3Attributes, error) {
	a := s3Attributes{System: map[string]string{}, User: map[string]string{}}
	size := 0
	for _, name := range s3SystemHeaders {
		value := strings.Join(h.Values(name), ",")
		if value == "" {
			continue
		}
		if !utf8.ValidString(value) {
			return a, core.Fail("InvalidArgument", name+" must be UTF-8 text.")
		}
		size += len(name) + len(value)
		a.System[name] = value
	}
	userSize := 0
	for header, values := range h {
		name, ok := strings.CutPrefix(strings.ToLower(header), s3UserMetadata)
		if !ok {
			continue
		}
		if name == "" {
			return a, core.Fail("InvalidArgument", "User-defined metadata needs a name after x-amz-meta-.")
		}
		value := s3DecodeMetadata(strings.Join(values, ","))
		userSize += len(name) + len(value)
		a.User[name] = value
	}
	if size > s3MetadataBytes || userSize > s3MetadataBytes {
		return a, core.Fail("MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size of 2048 bytes.")
	}
	return a, nil
}

// s3DecodeMetadata follows the Amazon S3 User Guide: a header is US-ASCII or
// RFC 2047 text, so any other byte is the ISO-8859-1 character it stands for.
func s3DecodeMetadata(raw string) string {
	runes := make([]rune, len(raw))
	for i := range len(raw) {
		runes[i] = rune(raw[i])
	}
	text := string(runes)
	if decoded, err := new(mime.WordDecoder).DecodeHeader(text); err == nil && utf8.ValidString(decoded) {
		return decoded
	}
	return text
}

// writeUserMetadata adds the saved user-defined metadata to an object answer.
func (a s3Attributes) writeUserMetadata(h http.Header) {
	missing := 0
	for name, value := range a.User {
		if strings.ContainsFunc(value, func(c rune) bool { return c < ' ' && c != '\t' || c == 0x7f }) {
			missing++
			continue
		}
		// SDKs keep the letter case of a metadata name: S3 answers lower case.
		encoded := mime.BEncoding.Encode("UTF-8", value)
		if encoded != value {
			encoded = strings.ReplaceAll(encoded, "=?UTF-8?b?", "=?UTF-8?B?")
		}
		h[s3UserMetadata+name] = []string{encoded}
	}
	if missing != 0 {
		h.Set("x-amz-missing-meta", strconv.Itoa(missing))
	}
}

// s3CallerHeaders decide who asks. A copy that a browser kept for one caller
// must not answer a page that repeats the Authorization header as another one.
const s3CallerHeaders = "Authorization, Cookie, X-Simulator-Principal, X-Simulator-Token"

// s3ObjectWriter completes the headers of an object answer when its status is
// known, so that a 304 and a whole body follow the same rules.
type s3ObjectWriter struct {
	http.ResponseWriter
	attributes s3Attributes
	// signed is a request with an Authorization header, which a browser sends for
	// no navigation or subresource. Only such a client gets the system metadata:
	// a browser downloads every object, decodes nothing and keeps no copy.
	signed bool
}

func (w s3ObjectWriter) WriteHeader(status int) {
	h := w.Header()
	if !w.signed {
		h.Set("Content-Disposition", "attachment")
	}
	switch status {
	case http.StatusOK:
		// SDKs would verify the bytes of a range against the checksum of the body.
		w.attributes.Checksum.writeHeaders(h)
		fallthrough
	case http.StatusPartialContent:
		w.attributes.writeUserMetadata(h)
		fallthrough
	case http.StatusNotModified:
		if w.signed {
			h.Del("Cache-Control")
			h.Set("Vary", s3CallerHeaders)
			for name, value := range w.attributes.System {
				h.Set(name, value)
			}
		}
	}
	w.ResponseWriter.WriteHeader(status)
}
