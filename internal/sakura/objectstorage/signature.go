package objectstorage

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	algorithm       = "AWS4-HMAC-SHA256"
	stampFormat     = "20060102T150405Z"
	maxSkew         = 15 * time.Minute
	maxPresigned    = 7 * 24 * time.Hour
	unsignedPayload = "UNSIGNED-PAYLOAD"
	unsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	signedChunks    = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	signedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
)

var emptyHash = hex.EncodeToString(sha256.New().Sum(nil))

// signature is what a request claims before it is verified. The zero key means
// that the request carries no signature at all.
type signature struct {
	key, scope, stamp, signed, value string
	payload                          string // of x-amz-content-sha256
	presigned                        bool
	signingKey                       []byte // set once verified
}

func mac(key []byte, value string) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = io.WriteString(h, value)
	return h.Sum(nil)
}

func digest(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}

// readSignature takes the signature from the header or, for a presigned URL,
// from the query. A request that has a part of one is refused, never treated as
// anonymous.
func (h *Handler) readSignature(r *http.Request, query url.Values, s site) (signature, error) {
	sig := signature{payload: r.Header.Get("X-Amz-Content-Sha256"), stamp: r.Header.Get("X-Amz-Date")}
	authorization := r.Header.Values("Authorization")
	fields := map[string]string{}
	lifetime := maxSkew
	switch {
	case len(authorization) == 0 && !slices.ContainsFunc(presignParameters, query.Has):
		return signature{}, nil
	case len(authorization) == 0:
		for _, name := range presignParameters {
			if len(query[name]) != 1 {
				return sig, fail("AuthorizationQueryParametersError", "A presigned URL needs each signature parameter once.")
			}
		}
		seconds, err := strconv.Atoi(query.Get("X-Amz-Expires"))
		lifetime = time.Duration(seconds) * time.Second
		if err != nil || query.Get("X-Amz-Algorithm") != algorithm || seconds < 1 || lifetime > maxPresigned {
			return sig, fail("AuthorizationQueryParametersError", "Use AWS4-HMAC-SHA256 and an expiry of 1 to 604800 seconds.")
		}
		sig.presigned, sig.stamp, sig.payload = true, query.Get("X-Amz-Date"), unsignedPayload
		fields = map[string]string{"Credential": query.Get("X-Amz-Credential"), "SignedHeaders": query.Get("X-Amz-SignedHeaders"), "Signature": query.Get("X-Amz-Signature")}
	default:
		value, ok := strings.CutPrefix(authorization[0], algorithm+" ")
		if len(authorization) != 1 || !ok {
			return sig, fail("AccessDenied", "Only signature version 4 is supported.")
		}
		for part := range strings.SplitSeq(value, ",") {
			name, field, _ := strings.Cut(strings.TrimSpace(part), "=")
			if _, twice := fields[name]; twice {
				return sig, fail("AuthorizationHeaderMalformed", "The authorization header names a field twice.")
			}
			fields[name] = field
		}
	}
	switch {
	case sig.payload == "":
		return sig, fail("InvalidRequest", "Missing required header for this request: x-amz-content-sha256")
	case strings.HasPrefix(sig.payload, "STREAMING-") && !slices.Contains([]string{unsignedTrailer, signedChunks, signedTrailer}, sig.payload):
		return sig, fail("NotImplemented", "The simulator does not implement the payload signature "+sig.payload)
	}
	sig.signed, sig.value = fields["SignedHeaders"], fields["Signature"]
	sig.key, sig.scope, _ = strings.Cut(fields["Credential"], "/")
	at, err := time.Parse(stampFormat, sig.stamp)
	if err != nil || len(fields) != 3 || sig.key == "" {
		return sig, fail("AuthorizationHeaderMalformed", "The signature needs a credential, signed headers, a value and a date.")
	}
	if want := sig.stamp[:8] + "/" + s.region + "/s3/aws4_request"; sig.scope != want {
		return sig, fail("AuthorizationHeaderMalformed", "The credential scope must be "+want+".")
	}
	now := h.now()
	if at.After(now.Add(maxSkew)) || now.After(at.Add(lifetime)) {
		if sig.presigned {
			return sig, fail("AccessDenied", "Request has expired.")
		}
		return sig, fail("RequestTimeTooSkewed", "The difference between the request time and the current time is too large.")
	}
	return sig, nil
}

var presignParameters = []string{"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature"}

// verify compares the claimed signature with the one the secret makes for the
// request as it was sent.
func (sig *signature) verify(r *http.Request, secret string) error {
	names := strings.Split(sig.signed, ";")
	if !slices.IsSorted(names) || !slices.Contains(names, "host") {
		return fail("AccessDenied", "The host header must be signed, and signed headers must be in order.")
	}
	// A header that changes what the request does must not be added after signing.
	for name := range r.Header {
		if name = strings.ToLower(name); strings.HasPrefix(name, "x-amz-") && !slices.Contains(names, name) {
			return fail("AccessDenied", "There were headers present in the request which were not signed: "+name)
		}
	}
	var headers strings.Builder
	for _, name := range names {
		values := slices.Clone(r.Header.Values(name))
		switch name {
		case "host":
			values = []string{r.Host}
		case "content-length":
			values = []string{strconv.FormatInt(r.ContentLength, 10)}
		}
		for i := range values {
			values[i] = strings.Join(strings.Fields(values[i]), " ")
		}
		headers.WriteString(name + ":" + strings.Join(values, ",") + "\n")
	}
	path, rawQuery, _ := strings.Cut(r.RequestURI, "?")
	pairs := []string{}
	for pair := range strings.SplitSeq(rawQuery, "&") {
		name, value, _ := strings.Cut(pair, "=")
		name, errName := url.QueryUnescape(name)
		value, errValue := url.QueryUnescape(value)
		if errName != nil || errValue != nil {
			return fail("InvalidArgument", "The query is not percent-encoded.")
		}
		if pair != "" && !(sig.presigned && name == "X-Amz-Signature") {
			pairs = append(pairs, escape(name)+"="+escape(value))
		}
	}
	slices.Sort(pairs)
	canonical := strings.Join([]string{r.Method, path, strings.Join(pairs, "&"), headers.String(), sig.signed, sig.payload}, "\n")
	key := []byte("AWS4" + secret)
	for part := range strings.SplitSeq(sig.scope, "/") {
		key = mac(key, part)
	}
	want := mac(key, strings.Join([]string{algorithm, sig.stamp, sig.scope, digest([]byte(canonical))}, "\n"))
	got, err := hex.DecodeString(sig.value)
	if err != nil || !hmac.Equal(got, want) {
		return fail("SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.")
	}
	sig.signingKey = key
	return nil
}

// escape is the percent-encoding of signature version 4.
func escape(value string) string {
	return strings.NewReplacer("+", "%20", "%7E", "~").Replace(url.QueryEscape(value))
}

// readBody returns the payload, at most limit bytes, after checking what the
// signature says about it.
func (sig *signature) readBody(w http.ResponseWriter, r *http.Request, limit int64, held *hold) ([]byte, error) {
	chunked := strings.HasPrefix(sig.payload, "STREAMING-")
	length := r.ContentLength
	if chunked {
		var err error
		if length, err = strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err != nil || length < 0 {
			return nil, fail("MissingContentLength", "A streamed payload needs x-amz-decoded-content-length.")
		}
	}
	if length < 0 {
		return nil, fail("MissingContentLength", "You must provide the Content-Length HTTP header.")
	}
	if limit == 0 && length > 0 {
		return nil, fail("NotImplemented", "The simulator reads no request body here.")
	}
	if length > limit {
		return nil, fail("EntityTooLarge", "The simulator accepts at most "+strconv.FormatInt(limit, 10)+" bytes here.")
	}
	if err := held.take(length); err != nil {
		return nil, err
	}
	if chunked {
		// Framing of small chunks may weigh more than the data it carries.
		return sig.readChunks(http.MaxBytesReader(w, r.Body, 2*length+64<<10), length)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r.Body, body); err != nil {
		return nil, fail("IncompleteBody", "The request body is shorter than its Content-Length.")
	}
	if sig.payload != unsignedPayload && sig.payload != digest(body) {
		return nil, fail("XAmzContentSHA256Mismatch", "The provided x-amz-content-sha256 header does not match what was computed.")
	}
	return body, nil
}

// readChunks reads the aws-chunked framing: "size;chunk-signature=…", the data,
// …, a chunk of size 0 and, if announced, trailing headers.
func (sig *signature) readChunks(body io.Reader, length int64) ([]byte, error) {
	malformed := fail("IncompleteBody", "The streamed payload does not have the aws-chunked framing it announces.")
	mismatch := fail("SignatureDoesNotMatch", "The signature of a chunk does not match.")
	trailer := sig.payload == unsignedTrailer || sig.payload == signedTrailer
	signed := sig.payload != unsignedTrailer
	previous := sig.value
	matches := func(kind, claimed string, hashes ...string) bool {
		text := append([]string{kind, sig.stamp, sig.scope, previous}, hashes...)
		previous = hex.EncodeToString(mac(sig.signingKey, strings.Join(text, "\n")))
		return hmac.Equal([]byte(previous), []byte(claimed))
	}
	in := bufio.NewReader(body)
	line := func() (string, error) {
		text, err := in.ReadSlice('\n')
		if err != nil || !bytes.HasSuffix(text, []byte("\r\n")) {
			return "", malformed
		}
		return string(text[:len(text)-2]), nil
	}
	data := make([]byte, 0, length)
	for {
		head, err := line()
		if err != nil {
			return nil, err
		}
		head, claimed, _ := strings.Cut(head, ";chunk-signature=")
		size, err := strconv.ParseUint(head, 16, 31)
		if err != nil || int64(size) > length-int64(len(data)) {
			return nil, malformed
		}
		start := len(data)
		data = data[:start+int(size)]
		if _, err = io.ReadFull(in, data[start:]); err != nil {
			return nil, malformed
		}
		if signed && !matches(algorithm+"-PAYLOAD", claimed, emptyHash, digest(data[start:])) {
			return nil, mismatch
		}
		if size == 0 {
			break
		}
		if end, err := line(); err != nil || end != "" {
			return nil, malformed
		}
	}
	var trailing strings.Builder
	claimed := ""
	for {
		text, err := line()
		if err != nil || !trailer && text != "" || trailing.Len() > 4<<10 {
			return nil, malformed
		}
		if text == "" {
			break
		}
		if value, ok := strings.CutPrefix(text, "x-amz-trailer-signature:"); ok {
			claimed = value
			continue
		}
		trailing.WriteString(text + "\n")
	}
	if sig.payload == signedTrailer && !matches(algorithm+"-TRAILER", claimed, digest([]byte(trailing.String()))) {
		return nil, mismatch
	}
	if _, err := in.ReadByte(); err != io.EOF || int64(len(data)) != length {
		return nil, malformed
	}
	return data, nil
}
