package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

var scopePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var projectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*[a-z0-9]$`)

func validScope(s string) bool   { return scopePattern.MatchString(s) }
func validProject(s string) bool { return projectPattern.MatchString(s) }
func validBucket(s string) bool {
	if len(s) < 3 || len(s) > 222 || !bucketPattern.MatchString(s) || net.ParseIP(s) != nil || strings.HasPrefix(s, "goog") || strings.Contains(s, "google") {
		return false
	}
	if !strings.Contains(s, ".") && len(s) > 63 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
	}
	return true
}
func validObject(s string) bool {
	return len(s) > 0 && len(s) <= 1024 && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n") && s != "." && s != ".."
}

type bucketInput struct {
	Name         string `json:"name"`
	Location     string `json:"location,omitempty"`
	StorageClass string `json:"storageClass,omitempty"`
}
type objectInput struct {
	Name         string            `json:"name,omitempty"`
	Bucket       string            `json:"bucket,omitempty"`
	ContentType  string            `json:"contentType,omitempty"`
	StorageClass string            `json:"storageClass,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	CRC32C       string            `json:"crc32c,omitempty"`
	MD5          string            `json:"md5Hash,omitempty"`
}

// strictJSON rejects duplicate keys, null, non-string metadata and unknown
// struct fields before execution. It never invokes a caller-provided decoder.
func strictJSON(data []byte, target any) error { return decodeJSON(data, target, 0, passedMembers{}) }

// passedMembers are those that a body can hold although they change nothing.
type passedMembers struct {
	ignored map[string]bool // whatever their value is
	unset   map[string]any  // if they are null or the value given here
}

// decodeJSON is strictJSON that keeps null down to the depth nulls and passes
// over some members.
func decodeJSON(data []byte, target any, nulls int, passed passedMembers) error {
	if !jsonwire.ValidUnicode(data) {
		return invalid("JSON must preserve valid UTF-8 scalar values.")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	allowed := map[string]bool{}
	typeOf := reflect.TypeOf(target)
	if typeOf != nil && typeOf.Kind() == reflect.Pointer && typeOf.Elem().Kind() == reflect.Struct {
		typ := typeOf.Elem()
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "" {
				name = field.Name
			}
			if name != "-" {
				allowed[name] = true
			}
		}
	}
	var visit func(int) error
	visit = func(depth int) error {
		if depth > 16 {
			return invalid("JSON nesting exceeds the local limit.")
		}
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		if token == nil {
			if depth > 0 && depth <= nulls {
				return nil
			}
			return invalid("Null JSON fields are not supported.")
		}
		if delimiter, ok := token.(json.Delim); ok {
			switch delimiter {
			case '{':
				seen := map[string]bool{}
				for decoder.More() {
					key, err := decoder.Token()
					if err != nil {
						return err
					}
					name, ok := key.(string)
					if !ok || seen[name] {
						return invalid("Duplicate JSON field.")
					}
					seen[name] = true
					if depth == 0 && len(allowed) > 0 && !allowed[name] && !passed.ignored[name] {
						value, err := decoder.Token()
						if err != nil {
							return err
						}
						if same, known := passed.unset[name]; !known || value != nil && value != same {
							return invalid(fmt.Sprintf("The simulator does not support the field %.64q.", name))
						}
						continue
					}
					if err = visit(depth + 1); err != nil {
						return err
					}
				}
				_, err = decoder.Token()
				return err
			case '[':
				for decoder.More() {
					if err = visit(depth + 1); err != nil {
						return err
					}
				}
				_, err = decoder.Token()
				return err
			default:
				return invalid("Invalid JSON structure.")
			}
		}
		return nil
	}
	if err := visit(0); err != nil {
		var refused *apiError
		if errors.As(err, &refused) {
			return refused
		}
		return invalid("Expected one strict JSON object without duplicate/null fields.")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return invalid("Expected exactly one JSON object.")
	}
	decode := json.NewDecoder(bytes.NewReader(data))
	if passed.ignored == nil {
		decode.DisallowUnknownFields()
	}
	if err := decode.Decode(target); err != nil {
		return invalid("Invalid or unsupported JSON field.")
	}
	return nil
}

func (s *Store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	// A leaf handler cannot authenticate HTTP credentials or principal headers.
	actor, ok := r.Context().Value(actorKey{}).(Actor)
	if !ok || actor.Subject == "" || actor.Environment != s.environment {
		writeError(w, &apiError{401, "required", "An authenticated local provider actor is required."})
		return
	}
	if r.Header.Get("Content-Encoding") != "" || r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" {
		writeError(w, invalid("Content encodings and HTTP ETag conditions are outside this subset."))
		return
	}
	for key := range r.Header {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-goog-encryption-") || lower == "x-goog-user-project" || lower == "x-http-method-override" {
			writeError(w, invalid("Customer encryption, requester-pays and method overrides are unsupported."))
			return
		}
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, invalid("Malformed query encoding."))
		return
	}
	if q, err = systemParameters(q); err != nil {
		writeError(w, err)
		return
	}
	// Match JSON API route separators before decoding its single object-name
	// segment. Unlike an S3 key tail, /o/foo/acl/entity is a subresource route,
	// not the literal object foo/acl/entity. Encoded slashes remain name bytes.
	path := r.URL.EscapedPath()
	if r.URL.RawPath != "" && path != r.URL.RawPath {
		writeError(w, invalid("Invalid paired escaped request path."))
		return
	}
	if path == "/batch/storage/v1" {
		writeError(w, unserved("batch requests. Send each request on its own"))
		return
	}
	upload := strings.HasPrefix(path, "/upload/storage/v1/")
	download := strings.HasPrefix(path, "/download/storage/v1/")
	base := "/storage/v1/"
	if upload {
		base = "/upload/storage/v1/"
	}
	if download {
		base = "/download/storage/v1/"
		if r.Method != http.MethodGet {
			writeError(w, &apiError{405, "methodNotAllowed", "Download endpoint supports GET only."})
			return
		}
		if q.Get("alt") != "media" {
			writeError(w, invalid("Download endpoint requires alt=media."))
			return
		}
	}
	if r.Header.Get("Range") != "" && (r.Method != http.MethodGet || q.Get("alt") != "media") {
		writeError(w, invalid("A byte range applies only to a download with alt=media."))
		return
	}
	if len(metadataHeaders(r.Header)) > 0 && (!upload || !q.Has("upload_id") || r.Method == http.MethodDelete) {
		writeError(w, invalid("X-Goog-Meta headers belong to the last request of a resumable upload. Send the metadata of an object in a JSON body."))
		return
	}
	if !strings.HasPrefix(path, base) {
		writeError(w, absent())
		return
	}
	rest := strings.TrimPrefix(path, base)
	if rest == "b" || rest == "b/" {
		if download {
			writeError(w, absent())
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			writeError(w, &apiError{405, "methodNotAllowed", "Use GET or POST on the bucket collection."})
			return
		}
		if upload {
			writeError(w, invalid("Bucket operations do not use the upload endpoint."))
			return
		}
		if err = queries(q, "project", "prefix", "maxResults", "pageToken"); err != nil {
			writeError(w, err)
			return
		}
		if r.Method == http.MethodPost {
			if q.Has("prefix") || q.Has("maxResults") || q.Has("pageToken") {
				writeError(w, invalid("Listing parameters cannot be used for bucket creation."))
				return
			}
			var input bucketInput
			data, e := readBounded(r.Body, 64<<10)
			if e == nil {
				e = strictJSON(data, &input)
			}
			if e != nil {
				writeError(w, e)
				return
			}
			out, e := s.createBucket(r.Context(), q.Get("project"), input)
			writeResult(w, q, out, e)
			return
		}
		out, e := s.listBuckets(r.Context(), q)
		writeResult(w, q, out, e)
		return
	}
	if !strings.HasPrefix(rest, "b/") {
		if first, _, _ := strings.Cut(rest, "/"); first == "projects" || first == "channels" {
			writeError(w, unserved("the "+first+" methods of the Cloud Storage API (service accounts, HMAC keys and notification channels)"))
			return
		}
		writeError(w, absent())
		return
	}
	rest = strings.TrimPrefix(rest, "b/")
	name, tail, hasTail := strings.Cut(rest, "/")
	name, err = url.PathUnescape(name)
	if err != nil {
		writeError(w, invalid("Invalid escaped bucket segment."))
		return
	}
	if !validBucket(name) {
		writeError(w, invalid("Invalid bucket name."))
		return
	}
	if !hasTail {
		if download {
			writeError(w, absent())
			return
		}
		if upload {
			writeError(w, invalid("Expected an object upload collection."))
			return
		}
		if r.Method == http.MethodPatch || r.Method == http.MethodPut {
			writeError(w, unserved("changes of a bucket (buckets.patch and buckets.update)"))
			return
		}
		if err = queries(q); err != nil {
			writeError(w, err)
			return
		}
		out, e := s.bucketOperation(r.Context(), r.Method, name)
		writeResult(w, q, out, e)
		return
	}
	if tail == "o" || tail == "o/" && upload {
		if download {
			writeError(w, absent())
			return
		}
		if upload {
			s.serveUpload(w, r, q, name)
			return
		}
		if r.Method != http.MethodGet {
			writeError(w, &apiError{405, "methodNotAllowed", "Object collection supports GET; use /upload for POST."})
			return
		}
		if err = queries(q, "prefix", "delimiter", "maxResults", "pageToken", "versions"); err != nil {
			writeError(w, err)
			return
		}
		// Only live versions exist, so both values give the same list.
		if v := strings.ToLower(q.Get("versions")); q.Has("versions") && v != "true" && v != "false" {
			writeError(w, invalid("versions must be true or false."))
			return
		}
		out, e := s.listObjects(r.Context(), name, q)
		writeResult(w, q, out, e)
		return
	}
	if upload || download && !strings.HasPrefix(tail, "o/") {
		writeError(w, absent())
		return
	}
	if !strings.HasPrefix(tail, "o/") {
		first, _, _ := strings.Cut(tail, "/")
		if what := bucketSubresources[first]; what != "" {
			writeError(w, unserved(what))
			return
		}
		writeError(w, absent())
		return
	}
	s.serveObject(w, r, q, name, strings.Split(strings.TrimPrefix(tail, "o/"), "/"), download)
}

// What the named parts of a bucket or an object are for. They are refused.
var (
	bucketSubresources = map[string]string{
		"acl": "access control lists of buckets", "defaultObjectAcl": "default access control lists of objects",
		"iam": "IAM policies of buckets. Access follows the owner of the project", "notificationConfigs": "Pub/Sub notifications of buckets",
		"lockRetentionPolicy": "retention policies", "folders": "folders", "managedFolders": "managed folders",
		"anywhereCaches": "Anywhere Cache", "storageLayout": "the storage layout of buckets", "restore": "soft delete and restore",
		"relocate": "bucket relocation", "operations": "long-running operations of buckets",
	}
	objectSubresources = map[string]string{
		"acl": "access control lists of objects", "iam": "IAM policies of objects", "compose": "objects.compose",
		"moveTo": "objects.move. Use objects.rewrite and objects.delete", "restore": "soft delete and restore",
	}
)

// serveObject answers a request on one object. The segments are the escaped
// path after /o/.
func (s *Store) serveObject(w http.ResponseWriter, r *http.Request, q url.Values, bucket string, segments []string, download bool) {
	object, err := objectSegment(segments[0])
	if err != nil {
		writeError(w, err)
		return
	}
	if len(segments) > 1 {
		if !download && len(segments) == 6 && (segments[1] == "copyTo" || segments[1] == "rewriteTo") && segments[2] == "b" && segments[4] == "o" {
			s.serveCopy(w, r, q, bucket, object, segments)
			return
		}
		what := objectSubresources[segments[1]]
		if what == "" {
			what = "this part of an object. Encode slashes inside the object-name segment"
		}
		writeError(w, unserved(what))
		return
	}
	if r.Method == http.MethodPut {
		writeError(w, unserved("objects.update. Use objects.patch"))
		return
	}
	media := r.Method == http.MethodGet && q.Get("alt") == "media"
	if media {
		q.Del("alt")
	}
	if err = queries(q, "generation", "ifGenerationMatch", "ifMetagenerationMatch"); err != nil {
		writeError(w, err)
		return
	}
	match, err := conditions(q, "")
	if err != nil {
		writeError(w, err)
		return
	}
	selected, err := generationSelection(q, "generation")
	if err != nil {
		writeError(w, err)
		return
	}
	if r.Method == http.MethodPatch {
		s.servePatch(w, r, q, bucket, object, match, selected)
		return
	}
	out, err := s.objectOperation(r.Context(), r.Method, bucket, object, match, selected)
	if o, ok := out.(storedObject); ok && err == nil {
		if media {
			writeMedia(w, r, o)
			return
		}
		out = o.dto()
	}
	writeResult(w, q, out, err)
}

func objectSegment(escaped string) (string, error) {
	object, err := url.PathUnescape(escaped)
	if err != nil {
		return "", invalid("Invalid escaped object-name segment.")
	}
	if !validObject(object) {
		return "", invalid("Invalid object name.")
	}
	return object, nil
}

// writeMedia answers with the bytes of an object, or with the range of them
// that the request names.
func writeMedia(w http.ResponseWriter, r *http.Request, o storedObject) {
	data, status, tag := o.Data, http.StatusOK, `"`+o.etag()+`"`
	value := r.Header.Get("Range")
	// The rest of another version does not continue what the client has. No
	// answer has a Last-Modified, so a date never matches (RFC 9110, 13.1.5).
	if known := r.Header.Values("If-Range"); len(known) > 0 && strings.Join(known, ",") != tag {
		value = ""
	}
	if value != "" {
		first, last, err := byteRange(value, len(o.Data))
		if err != nil {
			var refused *apiError
			if errors.As(err, &refused) && refused.status == http.StatusRequestedRangeNotSatisfiable {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(o.Data)))
			}
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(o.Data)))
		data, status = o.Data[first:last+1], http.StatusPartialContent
	}
	filename := o.Name[strings.LastIndex(o.Name, "/")+1:]
	if filename == "" {
		filename = "object"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("Content-Type", o.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("X-Goog-Generation", strconv.FormatInt(o.Generation, 10))
	w.Header().Set("X-Goog-Metageneration", strconv.FormatInt(o.Metageneration, 10))
	w.Header().Set("X-Goog-Storage-Class", "STANDARD")
	w.Header().Set("X-Goog-Stored-Content-Length", strconv.Itoa(len(o.Data)))
	w.Header().Set("X-Goog-Hash", "crc32c="+o.CRC32C+",md5="+o.MD5)
	w.Header().Set("ETag", tag)
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

var rangePattern = regexp.MustCompile(`^bytes=([0-9]{0,18})-([0-9]{0,18})$`)

// byteRange reads one range of the forms a-b, a- and -n for size bytes.
func byteRange(value string, size int) (first, last int, err error) {
	part := rangePattern.FindStringSubmatch(value)
	if part == nil || part[1] == "" && part[2] == "" {
		return 0, 0, invalid("Range must name one byte range.")
	}
	last = size - 1
	if part[1] == "" {
		suffix, _ := strconv.Atoi(part[2])
		if first = max(0, size-suffix); suffix == 0 {
			first = size
		}
	} else {
		first, _ = strconv.Atoi(part[1])
		if part[2] != "" {
			end, _ := strconv.Atoi(part[2])
			if end < first {
				return 0, 0, invalid("Range must name one byte range.")
			}
			last = min(last, end)
		}
	}
	if first >= size {
		return 0, 0, &apiError{http.StatusRequestedRangeNotSatisfiable, "requestedRangeNotSatisfiable", "The requested range cannot be satisfied."}
	}
	return first, last, nil
}

var fieldsPattern = regexp.MustCompile(`^(\*|[A-Za-z][A-Za-z0-9]*(,[A-Za-z][A-Za-z0-9]*)*)$`)

// systemParameters refuses repeated parameters and gives the parameters that
// every method of the API has their names without "$".
func systemParameters(q url.Values) (url.Values, error) {
	out := url.Values{}
	for key, values := range q {
		if len(values) != 1 {
			return nil, invalid("Repeated query parameters are not supported.")
		}
		switch key {
		case "$alt", "$fields", "$prettyPrint":
			key = key[1:]
			if q.Has(key) {
				return nil, invalid("Repeated query parameters are not supported.")
			}
		}
		out[key] = values
	}
	return out, nil
}

// queries refuses parameters that are neither allowed nor common to all
// methods, and values of the common ones that the simulator cannot follow.
func queries(q url.Values, allowed ...string) error {
	for key := range q {
		switch key {
		case "alt", "fields", "prettyPrint", "projection":
		default:
			if !slices.Contains(allowed, key) {
				return invalid(fmt.Sprintf("Unsupported query parameter: %.64q", key))
			}
		}
	}
	if q.Has("alt") && q.Get("alt") != "json" {
		return invalid("Unsupported alt: this method answers alt=json, and only objects.get answers alt=media.")
	}
	// Objects have no access control lists, so there is none to add.
	if p := q.Get("projection"); p != "" && p != "noAcl" && p != "full" {
		return invalid("projection must be noAcl or full.")
	}
	if p := q.Get("prettyPrint"); p != "" && p != "true" && p != "false" {
		return invalid("prettyPrint must be true or false.")
	}
	if q.Has("fields") && !fieldsPattern.MatchString(q.Get("fields")) {
		return invalid("fields must be * or the names of members of the response separated by commas. Selection inside a member is not supported.")
	}
	return nil
}

// condition holds the generations that a request expects of a live object.
type condition struct {
	Generation     *int64 `json:"generation,omitempty"`
	Metageneration *int64 `json:"metageneration,omitempty"`
}

// check compares the condition with a stored object, which is nil if it does
// not exist. Generation 0 expects that.
func (c condition) check(o *storedObject) error {
	if c.Generation != nil && (o == nil && *c.Generation != 0 || o != nil && o.Generation != *c.Generation) || c.Metageneration != nil && (o == nil || o.Metageneration != *c.Metageneration) {
		return conditionFailed()
	}
	return nil
}

// conditions reads if<of>GenerationMatch and if<of>MetagenerationMatch.
func conditions(q url.Values, of string) (condition, error) {
	var c condition
	for _, part := range []struct {
		name  string
		least int64
		into  **int64
	}{{"if" + of + "GenerationMatch", 0, &c.Generation}, {"if" + of + "MetagenerationMatch", 1, &c.Metageneration}} {
		value, err := generation(q, part.name, part.least)
		if err != nil {
			return c, err
		}
		*part.into = value
	}
	return c, nil
}
func generationSelection(q url.Values, name string) (*int64, error) { return generation(q, name, 1) }
func generation(q url.Values, name string, least int64) (*int64, error) {
	values, present := q[name]
	if !present {
		return nil, nil
	}
	value, err := strconv.ParseInt(values[0], 10, 64)
	if err != nil || value < least || strconv.FormatInt(value, 10) != values[0] {
		return nil, invalid(name + " must be a canonical integer of at least " + strconv.FormatInt(least, 10) + ".")
	}
	return &value, nil
}
func tooLarge() error {
	return &apiError{413, "uploadTooLarge", "Request exceeds the documented local byte budget."}
}
func readBounded(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, invalid("Request body could not be read.")
	}
	if int64(len(data)) > limit {
		return nil, tooLarge()
	}
	return data, nil
}
func (s *Store) upload(r *http.Request, q url.Values) (objectInput, []byte, error) {
	var input objectInput
	var data []byte
	var err error
	switch q.Get("uploadType") {
	case "media":
		input.Name = q.Get("name")
		input.ContentType = r.Header.Get("Content-Type")
		data, err = readBounded(r.Body, s.limits.ObjectBytes)
	case "multipart":
		kind, params, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if e != nil || kind != "multipart/related" || params["boundary"] == "" {
			return input, nil, invalid("Use bounded multipart/related metadata and media parts.")
		}
		envelope, e := readBounded(r.Body, s.limits.ObjectBytes+(64<<10))
		if e != nil {
			return input, nil, e
		}
		reader := multipart.NewReader(bytes.NewReader(envelope), params["boundary"])
		part, e := reader.NextRawPart()
		if e != nil {
			return input, nil, invalid("Missing metadata part.")
		}
		if encoding := part.Header.Get("Content-Transfer-Encoding"); encoding != "" && encoding != "binary" {
			return input, nil, invalid("Multipart transfer encodings are unsupported.")
		}
		kind, _, e = mime.ParseMediaType(part.Header.Get("Content-Type"))
		if e != nil || kind != "application/json" {
			return input, nil, invalid("First multipart part must be JSON metadata.")
		}
		metadata, e := readBounded(part, 64<<10)
		if e == nil {
			e = strictJSON(metadata, &input)
		}
		if e != nil {
			return input, nil, e
		}
		part, e = reader.NextRawPart()
		if e != nil {
			return input, nil, invalid("Missing media part.")
		}
		if encoding := part.Header.Get("Content-Transfer-Encoding"); encoding != "" && encoding != "binary" {
			return input, nil, invalid("Multipart transfer encodings are unsupported.")
		}
		if input.ContentType == "" {
			input.ContentType = part.Header.Get("Content-Type")
		}
		data, err = readBounded(part, s.limits.ObjectBytes)
		if err != nil {
			return input, nil, err
		}
		if _, e = reader.NextRawPart(); e != io.EOF {
			return input, nil, invalid("Expected exactly two multipart parts.")
		}
		if _, supplied := q["name"]; supplied {
			input.Name = q.Get("name")
		} // Documented query-name precedence.
	default:
		return input, nil, invalid("uploadType must be media, multipart or resumable.")
	}
	if err != nil {
		return input, nil, err
	}
	return input, data, input.normalize()
}

// normalize checks what a request says of an object and fills in its type.
func (input *objectInput) normalize() error {
	if !validObject(input.Name) {
		return invalid("Use an exact 1–1024 byte UTF-8 object name without NUL/CR/LF.")
	}
	if input.StorageClass != "" && input.StorageClass != "STANDARD" {
		return invalid("Only STANDARD storage is implemented.")
	}
	if input.ContentType == "" {
		input.ContentType = defaultContentType
	}
	if !validContentType(input.ContentType) {
		return invalid("Invalid media content type.")
	}
	return validateMetadata(input.Metadata)
}

const defaultContentType = "application/octet-stream"

func validContentType(value string) bool {
	_, _, err := mime.ParseMediaType(value)
	return err == nil && len(value) <= 256 && !strings.ContainsAny(value, "\r\n")
}
func validateMetadata(metadata map[string]string) error {
	if len(metadata) > 16 {
		return invalid("At most 16 custom metadata entries are supported.")
	}
	for key, value := range metadata {
		if len(key) == 0 || len(key) > 64 || len(value) > 256 || !utf8.ValidString(key) || !utf8.ValidString(value) || strings.ContainsAny(key+value, "\x00\r\n") {
			return invalid("Invalid bounded custom metadata.")
		}
	}
	return nil
}

func writeResult(w http.ResponseWriter, q url.Values, out any, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	if out == nil {
		w.WriteHeader(204)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	encoder := json.NewEncoder(w)
	if q.Get("prettyPrint") == "true" {
		encoder.SetIndent("", "  ")
	}
	if fields := q.Get("fields"); fields != "" && fields != "*" {
		all, _ := out.(map[string]any)
		chosen := map[string]any{}
		for _, name := range strings.Split(fields, ",") {
			if value, present := all[name]; present {
				chosen[name] = value
			}
		}
		out = chosen
	}
	_ = encoder.Encode(out)
}
func writeError(w http.ResponseWriter, err error) {
	e := &apiError{500, "internalError", "The local Storage state operation failed."}
	var expected *apiError
	if errors.As(err, &expected) {
		e = expected
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": e.status, "message": e.message, "errors": []any{map[string]string{"domain": "global", "reason": e.reason, "message": e.message}}}})
}
