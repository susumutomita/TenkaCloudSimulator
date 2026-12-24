package objectstorage

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/control"
)

const (
	xmlns = "http://s3.amazonaws.com/doc/2006-03-01/"
	// maxDocumentBytes bounds an XML body.
	maxDocumentBytes = 1 << 20
	// Saved bytes are never part of the console origin.
	objectPolicy = "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// s3Error is a refusal in the form of the data API.
type s3Error struct {
	code, message string
	header        map[string]string
}

func (e *s3Error) Error() string { return e.message }

func fail(code, message string) error { return &s3Error{code: code, message: message} }

func denied() error { return fail("AccessDenied", "Access Denied") }

// Codes that are not listed are 400.
var statuses = map[string]int{
	"AccessDenied": 403, "InvalidAccessKeyId": 403, "RequestTimeTooSkewed": 403, "SignatureDoesNotMatch": 403, "UsageLimit": 403,
	"NoSuchBucket": 404, "NoSuchKey": 404, "NoSuchVersion": 404, "NoSuchUpload": 404, "NoSuchCORSConfiguration": 404,
	"MethodNotAllowed": 405, "MissingContentLength": 411, "PreconditionFailed": 412, "InvalidRange": 416,
	"NotModified": 304, "InternalError": 500, "NotImplemented": 501,
}

// answer is what an operation says once its transaction is committed.
type answer struct {
	status   int
	header   map[string]string
	body     []byte
	document any // written as XML in place of body
}

type access int

const (
	byRoot  access = iota // only the key of the site account
	byRead                // a permission that can read the bucket, too
	byWrite               // a permission that can write the bucket, too
)

// operation is one row of the documented list. A query parameter or x-amz-*
// header that its row does not name is refused.
type operation struct {
	method, sub string // sub is the query parameter that selects the operation
	object      bool   // the path names a key
	copies      bool   // x-amz-copy-source selects the operation
	access      access
	public      func(*request) (bool, error) // what an ACL opens without a key
	query       []string
	headers     []string
	limit       int64 // of the body
	run         func(*request) (answer, error)
}

var writeHeaders = []string{"x-amz-acl", "x-amz-meta-", "x-amz-storage-class", "x-amz-tagging"}
var copyHeaders = []string{"x-amz-copy-source", "x-amz-copy-source-if-match", "x-amz-copy-source-if-none-match", "x-amz-copy-source-if-modified-since", "x-amz-copy-source-if-unmodified-since"}

// The first row that matches wins, so a row without sub follows those with one.
var operations = []operation{
	{method: "GET", sub: "versioning", run: (*request).getVersioning},
	{method: "PUT", sub: "versioning", limit: maxDocumentBytes, run: (*request).putVersioning},
	{method: "GET", sub: "location", access: byRead, run: (*request).getLocation},
	{method: "GET", sub: "acl", run: (*request).getBucketACL},
	{method: "PUT", sub: "acl", headers: []string{"x-amz-acl"}, run: (*request).putBucketACL},
	{method: "GET", sub: "cors", run: (*request).getCORS},
	{method: "PUT", sub: "cors", limit: maxDocumentBytes, run: (*request).putCORS},
	{method: "DELETE", sub: "cors", run: (*request).deleteCORS},
	{method: "GET", sub: "versions", access: byRead, query: []string{"prefix", "delimiter", "key-marker", "version-id-marker", "max-keys", "encoding-type"}, run: (*request).listVersions},
	{method: "GET", sub: "uploads", access: byRead, query: []string{"prefix", "delimiter", "key-marker", "upload-id-marker", "max-uploads", "encoding-type"}, run: (*request).listUploads},
	{method: "POST", sub: "delete", access: byWrite, limit: maxDocumentBytes, run: (*request).deleteObjects},
	{method: "GET", sub: "list-type", access: byRead, public: (*request).bucketIsPublic, query: []string{"prefix", "delimiter", "start-after", "continuation-token", "max-keys", "encoding-type", "fetch-owner"}, run: (*request).listObjectsV2},
	{method: "GET", access: byRead, public: (*request).bucketIsPublic, query: []string{"prefix", "delimiter", "marker", "max-keys", "encoding-type"}, run: (*request).listObjects},
	{method: "HEAD", access: byRead, run: (*request).headBucket},

	{object: true, method: "GET", sub: "tagging", access: byRead, query: []string{"versionId"}, run: (*request).getTagging},
	{object: true, method: "PUT", sub: "tagging", access: byWrite, query: []string{"versionId"}, limit: maxDocumentBytes, run: (*request).putTagging},
	{object: true, method: "DELETE", sub: "tagging", access: byWrite, query: []string{"versionId"}, run: (*request).deleteTagging},
	{object: true, method: "GET", sub: "acl", access: byRead, query: []string{"versionId"}, run: (*request).getObjectACL},
	{object: true, method: "PUT", sub: "acl", access: byWrite, query: []string{"versionId"}, headers: []string{"x-amz-acl"}, run: (*request).putObjectACL},
	{object: true, method: "POST", sub: "uploads", access: byWrite, headers: writeHeaders, run: (*request).createUpload},
	{object: true, method: "PUT", sub: "uploadId", copies: true, access: byWrite, query: []string{"partNumber"}, headers: append([]string{"x-amz-copy-source-range"}, copyHeaders...), run: (*request).uploadPartCopy},
	{object: true, method: "PUT", sub: "uploadId", access: byWrite, query: []string{"partNumber"}, limit: maxObjectBytes, run: (*request).uploadPart},
	{object: true, method: "POST", sub: "uploadId", access: byWrite, limit: maxDocumentBytes, run: (*request).completeUpload},
	{object: true, method: "DELETE", sub: "uploadId", access: byWrite, run: (*request).abortUpload},
	{object: true, method: "GET", sub: "uploadId", access: byRead, query: []string{"part-number-marker", "max-parts", "encoding-type"}, run: (*request).listParts},
	{object: true, method: "PUT", copies: true, access: byWrite, headers: append(append([]string{"x-amz-metadata-directive", "x-amz-tagging-directive"}, copyHeaders...), writeHeaders...), run: (*request).copyObject},
	{object: true, method: "PUT", access: byWrite, headers: writeHeaders, limit: maxObjectBytes, run: (*request).putObject},
	{object: true, method: "GET", access: byRead, public: (*request).objectIsPublic, query: []string{"versionId"}, run: (*request).getObject},
	{object: true, method: "HEAD", access: byRead, public: (*request).objectIsPublic, query: []string{"versionId"}, run: (*request).getObject},
	{object: true, method: "DELETE", access: byWrite, query: []string{"versionId"}, run: (*request).deleteObject},
}

// service lists buckets, which needs no bucket and no permission of one.
var service = operation{method: "GET", run: (*request).listBuckets}

// request is one data request inside its transaction.
type request struct {
	*http.Request
	h      *Handler
	tx     *sql.Tx
	site   site
	query  url.Values
	name   string // of the bucket in the path
	bucket s3Bucket
	key    string
	body   []byte
	sig    signature
}

type s3Bucket struct{ versioning, acl, cors string }

// ServeData answers the data API under "/<official S3 host>", or reports false
// if the path names no site.
func (h *Handler) ServeData(w http.ResponseWriter, r *http.Request) bool {
	host, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	s, ok := findSite(func(s site) bool { return s.host() == host })
	if !ok {
		return false
	}
	w.Header().Set("Content-Security-Policy", objectPolicy)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	id := rand.Text()[:16]
	w.Header().Set("x-amz-request-id", id)
	out, err := h.serveData(w, r, s, rest)
	if err != nil {
		var refusal *s3Error
		if !errors.As(err, &refusal) {
			slog.Error("sakura object storage operation failed", "error", err)
			refusal = &s3Error{code: "InternalError", message: "We encountered an internal error. Please try again."}
		}
		out = answer{status: statuses[refusal.code], header: refusal.header, document: struct {
			XMLName                            xml.Name `xml:"Error"`
			Code, Message, Resource, RequestId string
		}{Code: refusal.code, Message: refusal.message, Resource: r.URL.Path, RequestId: id}}
		if out.status == 0 {
			out.status = http.StatusBadRequest
		}
	}
	for name, value := range out.header {
		if strings.HasPrefix(name, "x-amz-meta-") {
			// Clients take the name of a metadata entry as it is written.
			w.Header()[name] = []string{value}
			continue
		}
		w.Header().Set(name, value)
	}
	if out.document != nil {
		out.body, _ = xml.Marshal(out.document)
		out.body = append([]byte(xml.Header), out.body...)
		w.Header().Set("Content-Type", "application/xml")
	}
	if out.status != http.StatusNoContent && out.status != http.StatusNotModified && w.Header().Get("Content-Length") == "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(out.body)))
	}
	w.WriteHeader(out.status)
	if r.Method != http.MethodHead && out.status != http.StatusNotModified {
		_, _ = w.Write(out.body)
	}
	return true
}

func (h *Handler) serveData(w http.ResponseWriter, r *http.Request, s site, rest string) (answer, error) {
	// The host token and the owner are asked first, as in the management API. An
	// access key only chooses what this owner may do; alone it opens nothing.
	if !control.IsOwner(r, h.owner) {
		return answer{}, denied()
	}
	name, rawKey, _ := strings.Cut(rest, "/")
	key, err := url.PathUnescape(rawKey)
	if err != nil || !utf8.ValidString(key) || len(key) > 1024 || strings.HasPrefix(r.RequestURI, "http") {
		return answer{}, fail("InvalidArgument", "The key must be UTF-8 of at most 1024 bytes in an origin-form request.")
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return answer{}, fail("InvalidArgument", "The query is malformed.")
	}
	q := &request{Request: r, h: h, site: s, query: query, name: name, key: key}
	if q.sig, err = h.readSignature(r, query, s); err != nil {
		return answer{}, err
	}
	if q.sig.key != "" {
		secret := ""
		if err = h.change(r.Context(), func(tx *sql.Tx) error { secret, _, err = findKey(r.Context(), tx, q.sig.key, s); return err }); err != nil {
			return answer{}, err
		}
		if err = q.sig.verify(r, secret); err != nil {
			return answer{}, err
		}
	}
	op, err := q.find()
	if err != nil {
		return answer{}, err
	}
	if q.sig.key != "" {
		if q.body, err = q.sig.readBody(w, r, op.limit); err != nil {
			return answer{}, err
		}
		if want := r.Header.Get("Content-MD5"); want != "" {
			if sum := md5.Sum(q.body); want != base64.StdEncoding.EncodeToString(sum[:]) {
				return answer{}, fail("BadDigest", "The Content-MD5 you specified did not match what we received.")
			}
		}
	}
	var out answer
	err = h.change(r.Context(), func(tx *sql.Tx) (err error) {
		q.tx = tx
		if err = q.authorize(op); err == nil {
			out, err = op.run(q)
		}
		return err
	})
	return out, err
}

// find returns the operation of the request and refuses what it does not read.
func (q *request) find() (operation, error) {
	copies := q.Header.Get("X-Amz-Copy-Source") != ""
	i := slices.IndexFunc(operations, func(op operation) bool {
		return op.method == q.Method && op.object == (q.key != "") && (op.sub == "" || q.query.Has(op.sub)) && (!op.copies || copies)
	})
	op := service
	switch {
	case q.name == "" && (q.Method != http.MethodGet || q.key != ""), q.name != "" && i < 0:
		return op, fail("NotImplemented", "The simulator does not implement this operation; Sakura Object Storage does not list it or it is out of scope.")
	case q.name != "":
		op = operations[i]
	}
	for name, values := range q.query {
		known := name == op.sub && name != "" || slices.Contains(op.query, name) || name == "x-id" || q.sig.presigned && slices.Contains(presignParameters, name)
		if !known {
			return op, fail("NotImplemented", "The simulator does not implement the query parameter "+name+" here.")
		}
		if len(values) != 1 {
			return op, fail("InvalidArgument", "The query parameter "+name+" is given more than once.")
		}
	}
	if q.sig.presigned && q.Method != http.MethodGet && q.Method != http.MethodHead {
		return op, fail("NotImplemented", "Only GET is documented for a presigned URL.")
	}
	for name, values := range q.Header {
		name = strings.ToLower(name)
		if strings.HasPrefix(name, "x-amz-") {
			known := slices.ContainsFunc(append(signatureHeaders, op.headers...), func(h string) bool {
				return h == name || strings.HasSuffix(h, "-") && strings.HasPrefix(name, h)
			})
			if !known {
				return op, fail("NotImplemented", "The simulator does not implement the header "+name+" here.")
			}
		}
		if len(values) != 1 && (strings.HasPrefix(name, "x-amz-") || strings.HasPrefix(name, "content-") || strings.HasPrefix(name, "if-") || name == "range") {
			return op, fail("InvalidArgument", "The header "+name+" is given more than once.")
		}
		if strings.HasPrefix(name, "if-") && q.Method != http.MethodGet && q.Method != http.MethodHead {
			return op, fail("NotImplemented", "The simulator does not implement conditional writes.")
		}
	}
	return op, nil
}

// signatureHeaders belong to any request. A checksum other than MD5 is accepted
// and never compared, which is what the service documents.
var signatureHeaders = []string{"x-amz-date", "x-amz-content-sha256", "x-amz-decoded-content-length", "x-amz-trailer", "x-amz-sdk-checksum-algorithm", "x-amz-checksum-"}

// findKey returns the secret of an access key and its permission, 0 for the key
// of the site account.
func findKey(ctx context.Context, tx *sql.Tx, id string, s site) (secret string, permission int64, err error) {
	err = tx.QueryRowContext(ctx, "SELECT secret,coalesce(permission,0) FROM sakura_os_keys WHERE id=? AND site=?", id, s.id).Scan(&secret, &permission)
	if err == sql.ErrNoRows {
		err = fail("InvalidAccessKeyId", "The access key Id you provided does not exist in our records.")
	}
	return secret, permission, err
}

// authorize is the one decision about a data request. It reads the key again in
// the transaction of the operation, so a key deleted meanwhile does nothing.
func (q *request) authorize(op operation) error {
	if q.sig.key == "" {
		if op.public == nil {
			return denied()
		}
		if err := q.loadBucket(); err != nil {
			return err
		}
		open, err := op.public(q)
		if err == nil && !open {
			err = denied()
		}
		return err
	}
	_, permission, err := findKey(q.Context(), q.tx, q.sig.key, q.site)
	if err != nil {
		return err
	}
	if permission != 0 {
		if err = q.permitted(permission, q.name, op.access); err != nil {
			return err
		}
	}
	if q.name == "" {
		return nil
	}
	return q.loadBucket()
}

// permitted denies byRoot and the request without a bucket, which no permission
// names.
func (q *request) permitted(permission int64, bucket string, need access) error {
	var read, write bool
	err := q.tx.QueryRowContext(q.Context(), "SELECT can_read,can_write FROM sakura_os_controls WHERE permission=? AND bucket=?", permission, bucket).Scan(&read, &write)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if need == byRead && read || need == byWrite && write {
		return nil
	}
	return denied()
}

func (q *request) loadBucket() error {
	err := q.tx.QueryRowContext(q.Context(), "SELECT versioning,acl,cors FROM sakura_os_buckets WHERE name=? AND site=?", q.name, q.site.id).Scan(&q.bucket.versioning, &q.bucket.acl, &q.bucket.cors)
	if err == sql.ErrNoRows {
		err = fail("NoSuchBucket", "The specified bucket does not exist")
	}
	return err
}

func (q *request) bucketIsPublic() (bool, error) { return q.bucket.acl == publicRead, nil }

// objectIsPublic also hides whether a key exists, unless the bucket may be listed.
func (q *request) objectIsPublic() (bool, error) {
	o, err := q.findObject(q.name, q.key, q.query.Get("versionId"))
	if refusal := new(s3Error); errors.As(err, &refusal) {
		return q.bucket.acl == publicRead, nil
	}
	return err == nil && o.acl == publicRead, err
}

const (
	private    = "private"
	publicRead = "public-read"
)

// cannedACL reads the two documented values; without the header it is private.
func (q *request) cannedACL() (string, error) {
	switch acl := q.Header.Get("X-Amz-Acl"); acl {
	case "":
		return private, nil
	case private, publicRead:
		return acl, nil
	}
	return "", fail("NotImplemented", "Only the ACLs private and public-read are supported.")
}

// room refuses a write that would pass the limits of the simulator.
func (q *request) room(rows, bytes int64) error {
	count, held, err := usage(q.Context(), q.tx, "")
	if err == nil && (count+rows > maxObjects || held+bytes > maxStoredBytes) {
		err = fail("UsageLimit", "Usage Limit")
	}
	return err
}

func (q *request) exec(statement string, args ...any) error {
	_, err := q.tx.ExecContext(q.Context(), statement, args...)
	return err
}

// parse reads an XML body into v, whose "any" fields collect what it has no
// field for; unknown reports them.
func parse(body []byte, v any, unknown func() int) error {
	if err := xml.Unmarshal(body, v); err != nil {
		return fail("MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema")
	}
	if unknown() != 0 {
		return fail("NotImplemented", "The XML has an element that the simulator does not implement.")
	}
	return nil
}

type extra []struct{ XMLName xml.Name }

func httpTime(t time.Time) string { return t.UTC().Format(http.TimeFormat) }
