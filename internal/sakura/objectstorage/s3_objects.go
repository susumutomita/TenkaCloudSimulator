package objectstorage

import (
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/objectstorage/objectkey"
)

const versioningEnabled = "Enabled"

// maxDeletes is the documented number of keys of one Multi-Object Delete.
const maxDeletes = 1000

type object struct {
	seq      int64
	bucket   string
	name     objectkey.Key
	version  string // empty for the null version
	marker   bool
	modified time.Time
	etag     string
	size     int64
	headers  map[string]string
	tags     []tag
	acl      string
	data     []byte // only after load
}

type tag struct {
	Key, Value string
	Unknown    extra `xml:",any" json:"-"`
}

const noKey, noVersion = "The specified key does not exist.", "The specified version does not exist."

// findObject reads what is saved about a version of a key, but not its bytes.
func (q *request) findObject(bucket string, key objectkey.Key, want wanted) (object, error) {
	o := object{bucket: bucket, name: key}
	var modified, headers, tags string
	err := q.tx.QueryRowContext(q.Context(), `SELECT seq,version,marker,modified,etag,size,headers,tags,acl FROM sakura_os_objects WHERE bucket=? AND name=? AND (? OR version=?) ORDER BY seq DESC LIMIT 1`, bucket, key, want.newest, want.id).
		Scan(&o.seq, &o.version, &o.marker, &modified, &o.etag, &o.size, &headers, &tags, &o.acl)
	if err == nil {
		err = errors.Join(json.Unmarshal([]byte(headers), &o.headers), json.Unmarshal([]byte(tags), &o.tags))
	}
	if err == nil {
		o.modified, err = time.Parse(time.RFC3339, modified)
	}
	switch {
	case err == sql.ErrNoRows && want.newest:
		return o, fail("NoSuchKey", noKey)
	case err == sql.ErrNoRows:
		return o, fail("NoSuchVersion", noVersion)
	case err != nil || !o.marker:
		return o, err
	case want.newest:
		return o, &s3Error{"NoSuchKey", noKey, map[string]string{"x-amz-delete-marker": "true", "x-amz-version-id": o.versionID()}}
	}
	return o, &s3Error{"MethodNotAllowed", "The specified method is not allowed against this resource.", map[string]string{"x-amz-delete-marker": "true"}}
}

// load reads the bytes from start up to end, and counts them first.
func (q *request) load(o *object, start, end int64) error {
	if err := q.held.take(end - start); err != nil {
		return err
	}
	return q.tx.QueryRowContext(q.Context(), "SELECT substr(data,?,?) FROM sakura_os_objects WHERE seq=?", start+1, end-start, o.seq).Scan(&o.data)
}

func (o object) versionID() string {
	if o.version == "" {
		return "null"
	}
	return o.version
}

// store writes a new version. Only while versioning is enabled does it keep the
// null version, which it replaces otherwise.
func (q *request) store(o *object) error {
	o.bucket, o.modified, o.size = q.name, q.h.now().UTC().Truncate(time.Second), int64(len(o.data))
	if q.bucket.versioning == versioningEnabled {
		o.version = rand.Text()
	} else if err := q.exec("DELETE FROM sakura_os_objects WHERE bucket=? AND name=? AND version=''", o.bucket, o.name); err != nil {
		return err
	}
	headers, _ := json.Marshal(o.headers)
	tags, _ := json.Marshal(o.tags)
	if o.data == nil {
		o.data = []byte{}
	}
	return q.exec("INSERT INTO sakura_os_objects(bucket,name,version,marker,modified,etag,size,headers,tags,acl,weight,data) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)",
		o.bucket, o.name, o.version, o.marker, o.modified.Format(time.RFC3339), o.etag, o.size, string(headers), string(tags), o.acl, o.size+int64(len(o.name.String())+len(headers)+len(tags)), o.data)
}

// versionHeader names the version of a write, once the bucket has versions.
func (q *request) versionHeader(o object) map[string]string {
	if q.bucket.versioning == "" {
		return map[string]string{}
	}
	return map[string]string{"x-amz-version-id": o.versionID()}
}

func etagOf(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

var savedHeaders = []string{"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language", "Content-Type", "Expires"}

// describe reads the headers that a write saves with the object.
func (q *request) describe() (object, error) {
	o := object{name: q.key, headers: map[string]string{"Content-Type": "binary/octet-stream"}}
	size := 0
	for name, values := range q.Header {
		value := strings.Join(values, ", ")
		if name == "Content-Encoding" {
			// The framing of the transfer is not part of the object.
			value = strings.TrimSpace(strings.Join(slices.DeleteFunc(strings.Split(value, ","), func(coding string) bool {
				return strings.EqualFold(strings.TrimSpace(coding), "aws-chunked")
			}), ","))
		}
		lower := strings.ToLower(name)
		meta := strings.HasPrefix(lower, "x-amz-meta-")
		if meta {
			size += len(lower) - len("x-amz-meta-") + len(value)
			name = lower
		}
		if value != "" && (meta || slices.Contains(savedHeaders, name)) {
			o.headers[name] = value
		}
	}
	if size > 2<<10 {
		return o, fail("MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size of 2 KB.")
	}
	if class := q.Header.Get("X-Amz-Storage-Class"); class != "" && class != "STANDARD" {
		return o, fail("NotImplemented", "Only the storage class STANDARD is supported.")
	}
	fields, err := url.ParseQuery(q.Header.Get("X-Amz-Tagging"))
	if err != nil {
		return o, fail("InvalidArgument", "The header x-amz-tagging must be URL-encoded pairs.")
	}
	for key, values := range fields {
		for _, value := range values {
			o.tags = append(o.tags, tag{Key: key, Value: value})
		}
	}
	slices.SortFunc(o.tags, func(a, b tag) int { return strings.Compare(a.Key, b.Key) })
	if err = validTags(o.tags); err != nil {
		return o, err
	}
	o.acl, err = q.cannedACL()
	return o, err
}

func validTags(tags []tag) error {
	if len(tags) > 10 {
		return fail("BadRequest", "Object tags cannot be greater than 10")
	}
	seen := map[string]bool{}
	for _, t := range tags {
		if n := utf8.RuneCountInString(t.Key); n < 1 || n > 128 || utf8.RuneCountInString(t.Value) > 256 || seen[t.Key] {
			return fail("InvalidTag", "A tag key must be unique and have 1 to 128 characters; a value has at most 256.")
		}
		seen[t.Key] = true
	}
	return nil
}

func (q *request) putObject() (answer, error) {
	o, err := q.describe()
	if err != nil {
		return answer{}, err
	}
	o.data, o.etag = q.body, etagOf(q.body)
	if err = q.store(&o); err != nil {
		return answer{}, err
	}
	header := q.versionHeader(o)
	header["ETag"] = quote(o.etag)
	return answer{status: 200, header: header}, nil
}

func quote(etag string) string { return `"` + etag + `"` }

func (q *request) getObject() (answer, error) {
	o, err := q.findObject(q.name, q.key, q.want)
	if err != nil {
		return answer{}, err
	}
	header := q.versionHeader(o)
	for name, value := range o.headers {
		header[name] = value
	}
	header["ETag"], header["Last-Modified"], header["Accept-Ranges"] = quote(o.etag), httpTime(o.modified), "bytes"
	if len(o.tags) != 0 {
		header["x-amz-tagging-count"] = strconv.Itoa(len(o.tags))
	}
	if err = conditions(q.Header, "", o); err != nil {
		if refusal := err.(*s3Error); refusal.code == "NotModified" {
			return answer{status: http.StatusNotModified, header: header}, nil
		}
		return answer{}, err
	}
	out, start, end := answer{status: 200, header: header}, int64(0), o.size
	// A range of another object than the client has a part of is no use to it.
	since := q.Header.Get("If-Range")
	if text := q.Header.Get("Range"); text != "" && (since == "" || since == header["ETag"] || since == header["Last-Modified"]) {
		first, last, ok := byteRange(text, o.size)
		if !ok {
			return answer{}, &s3Error{"InvalidRange", "The requested range is not satisfiable", map[string]string{"Content-Range": "bytes */" + strconv.FormatInt(o.size, 10)}}
		}
		if last >= 0 {
			out.status, start, end = http.StatusPartialContent, first, last
			header["Content-Range"] = "bytes " + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(end-1, 10) + "/" + strconv.FormatInt(o.size, 10)
		}
	}
	header["Content-Length"] = strconv.FormatInt(end-start, 10)
	if q.Method != http.MethodHead {
		err = q.load(&o, start, end)
	}
	out.body = o.data
	return out, err
}

// byteRange reads one range as [start,end). An unsupported form is ignored, as
// HTTP asks: end is -1.
func byteRange(text string, size int64) (start, end int64, ok bool) {
	from, to, found := strings.Cut(strings.TrimPrefix(text, "bytes="), "-")
	first, errFrom := strconv.ParseInt(from, 10, 64)
	last, errTo := strconv.ParseInt(to, 10, 64)
	switch {
	case !strings.HasPrefix(text, "bytes=") || !found || from != "" && (errFrom != nil || first < 0) || to != "" && (errTo != nil || last < 0) || from+to == "" || from != "" && to != "" && last < first:
		return 0, -1, true
	case from == "":
		return max(0, size-last), size, last != 0 && size != 0
	case to == "" || last >= size:
		last = size - 1
	}
	return first, last + 1, first < size
}

// conditions evaluates If-Match and its siblings, whose names start with prefix.
func conditions(h http.Header, prefix string, o object) error {
	listed := func(value string) bool {
		return slices.ContainsFunc(strings.Split(value, ","), func(tag string) bool {
			tag = strings.Trim(strings.TrimPrefix(strings.TrimSpace(tag), "W/"), `"`)
			return tag == "*" || tag == o.etag
		})
	}
	failed := fail("PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	unmodified := func(value string) bool {
		at, err := http.ParseTime(value)
		return err != nil || !o.modified.After(at)
	}
	if match := h.Get(prefix + "If-Match"); match != "" {
		if !listed(match) {
			return failed
		}
	} else if since := h.Get(prefix + "If-Unmodified-Since"); since != "" && !unmodified(since) {
		return failed
	}
	changed := true
	if none := h.Get(prefix + "If-None-Match"); none != "" {
		changed = !listed(none)
	} else if since := h.Get(prefix + "If-Modified-Since"); since != "" {
		_, err := http.ParseTime(since)
		changed = err != nil || !unmodified(since)
	}
	if changed {
		return nil
	}
	if prefix == "" {
		return fail("NotModified", "Not Modified")
	}
	return failed
}

// remove deletes one version for good, or hides the key behind a delete marker
// if the bucket has versioning and the caller names none.
func (q *request) remove(key objectkey.Key, want wanted) (header map[string]string, err error) {
	if want.newest && q.bucket.versioning != "" {
		o := object{name: key, marker: true, acl: private}
		err = q.store(&o)
		return map[string]string{"x-amz-delete-marker": "true", "x-amz-version-id": o.versionID()}, err
	}
	header = map[string]string{}
	if !want.newest {
		header["x-amz-version-id"] = object{version: want.id}.versionID()
	}
	var marker bool
	err = q.tx.QueryRowContext(q.Context(), "DELETE FROM sakura_os_objects WHERE bucket=? AND name=? AND version=? RETURNING marker", q.name, key, want.id).Scan(&marker)
	if marker {
		header["x-amz-delete-marker"] = "true"
	}
	if err == sql.ErrNoRows { // A delete is idempotent.
		err = nil
	}
	return header, err
}

func (q *request) deleteObject() (answer, error) {
	header, err := q.remove(q.key, q.want)
	return answer{status: http.StatusNoContent, header: header}, err
}

func (q *request) deleteObjects() (answer, error) {
	var in struct {
		XMLName xml.Name `xml:"Delete"`
		Quiet   bool
		Objects []struct {
			Key       string
			VersionId *string
			Unknown   extra `xml:",any"`
		} `xml:"Object"`
		Unknown extra `xml:",any"`
	}
	err := parse(q.body, &in, func() int {
		n := len(in.Unknown)
		for _, o := range in.Objects {
			n += len(o.Unknown)
		}
		return n
	})
	if err != nil {
		return answer{}, err
	}
	if n := len(in.Objects); n < 1 || n > maxDeletes {
		return answer{}, fail("MalformedXML", "Name 1 to 1000 keys.")
	}
	type deleted struct {
		Key                   string
		VersionId             string `xml:",omitempty"`
		DeleteMarker          bool   `xml:",omitempty"`
		DeleteMarkerVersionId string `xml:",omitempty"`
	}
	var out struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
		Deleted []deleted
	}
	for _, o := range in.Objects {
		d := deleted{Key: o.Key}
		if o.VersionId != nil {
			d.VersionId = *o.VersionId
		}
		key, err := readKeyName(o.Key, nil)
		if err != nil {
			return answer{}, err
		}
		want, err := readVersionID(d.VersionId, o.VersionId != nil)
		if err != nil {
			return answer{}, err
		}
		header, err := q.remove(key, want)
		if err != nil {
			return answer{}, err
		}
		if header["x-amz-delete-marker"] != "" {
			d.DeleteMarker, d.DeleteMarkerVersionId = true, header["x-amz-version-id"]
		}
		if !in.Quiet {
			out.Deleted = append(out.Deleted, d)
		}
	}
	return answer{status: 200, document: out}, nil
}

// copySource finds the object that x-amz-copy-source names in the same site,
// and asks the key for the right to read it.
func (q *request) copySource() (object, error) {
	path, version, given := strings.Cut(q.Header.Get("X-Amz-Copy-Source"), "?versionId=")
	bucket, rawKey, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if rawKey == "" || strings.Contains(path, "?") {
		return object{}, fail("InvalidArgument", "Copy Source must mention the source bucket and key: sourcebucket/sourcekey")
	}
	key, err := readKeyName(url.PathUnescape(rawKey))
	if err != nil {
		return object{}, err
	}
	want, err := readVersionID(version, given)
	if err != nil {
		return object{}, err
	}
	_, permission, err := findKey(q.Context(), q.tx, q.sig.key, q.site)
	if err == nil && permission != 0 {
		err = q.permitted(permission, bucket, byRead)
	}
	if err != nil {
		return object{}, err
	}
	source := request{Request: q.Request, tx: q.tx, site: q.site, name: bucket}
	if err = source.loadBucket(); err != nil {
		return object{}, err
	}
	o, err := q.findObject(bucket, key, want)
	if err != nil {
		return o, err
	}
	return o, conditions(q.Header, "X-Amz-Copy-Source-", o)
}

// replaces reads a COPY or REPLACE directive.
func (q *request) replaces(header string) (bool, error) {
	switch value := q.Header.Get(header); value {
	case "", "COPY":
		return false, nil
	case "REPLACE":
		return true, nil
	default:
		return false, fail("InvalidArgument", "Unknown directive "+value+".")
	}
}

func (q *request) copyObject() (answer, error) {
	source, err := q.copySource()
	if err != nil {
		return answer{}, err
	}
	o, err := q.describe()
	if err != nil {
		return answer{}, err
	}
	newHeaders, errHeaders := q.replaces("X-Amz-Metadata-Directive")
	newTags, errTags := q.replaces("X-Amz-Tagging-Directive")
	if err = errors.Join(errHeaders, errTags); err != nil {
		return answer{}, err
	}
	if source.bucket == q.name && source.name == q.key && !newHeaders && !newTags && !strings.Contains(q.Header.Get("X-Amz-Copy-Source"), "?versionId=") {
		return answer{}, fail("InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata.")
	}
	if !newHeaders {
		o.headers = source.headers
	}
	if !newTags {
		o.tags = source.tags
	}
	if err = q.load(&source, 0, source.size); err != nil {
		return answer{}, err
	}
	o.data, o.etag = source.data, etagOf(source.data)
	if err = q.store(&o); err != nil {
		return answer{}, err
	}
	header := q.versionHeader(o)
	if source.version != "" {
		header["x-amz-copy-source-version-id"] = source.version
	}
	return answer{status: 200, header: header, document: struct {
		XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
		LastModified string
		ETag         string
	}{LastModified: o.modified.Format(time.RFC3339), ETag: quote(o.etag)}}, nil
}

type tagging struct {
	XMLName xml.Name `xml:"Tagging"`
	Space   string   `xml:"xmlns,attr,omitempty"`
	Set     *struct {
		Tags    []tag `xml:"Tag"`
		Unknown extra `xml:",any"`
	} `xml:"TagSet"`
	Unknown extra `xml:",any"`
}

func (q *request) getTagging() (answer, error) {
	o, err := q.findObject(q.name, q.key, q.want)
	out := tagging{Space: xmlns}
	out.Set = &struct {
		Tags    []tag `xml:"Tag"`
		Unknown extra `xml:",any"`
	}{Tags: o.tags}
	return answer{status: 200, header: q.versionHeader(o), document: out}, err
}

func (q *request) putTagging() (answer, error) {
	var in tagging
	err := parse(q.body, &in, func() int {
		n := len(in.Unknown)
		if in.Set != nil {
			n += len(in.Set.Unknown)
			for _, t := range in.Set.Tags {
				n += len(t.Unknown)
			}
		}
		return n
	})
	if err != nil {
		return answer{}, err
	}
	if in.Set == nil {
		return answer{}, fail("MalformedXML", "TagSet is required.")
	}
	return q.setTags(http.StatusOK, in.Set.Tags)
}

func (q *request) deleteTagging() (answer, error) { return q.setTags(http.StatusNoContent, nil) }

func (q *request) setTags(status int, tags []tag) (answer, error) {
	if err := validTags(tags); err != nil {
		return answer{}, err
	}
	o, err := q.findObject(q.name, q.key, q.want)
	if err != nil {
		return answer{}, err
	}
	text, _ := json.Marshal(tags)
	return answer{status: status, header: q.versionHeader(o)}, q.exec("UPDATE sakura_os_objects SET tags=?1,weight=weight-octet_length(tags)+octet_length(?1) WHERE seq=?2", string(text), o.seq)
}

func (q *request) getObjectACL() (answer, error) {
	o, err := q.findObject(q.name, q.key, q.want)
	if err != nil {
		return answer{}, err
	}
	return answer{status: 200, header: q.versionHeader(o), document: q.aclDocument(o.acl)}, nil
}

func (q *request) putObjectACL() (answer, error) {
	acl, err := q.newACL()
	if err != nil {
		return answer{}, err
	}
	o, err := q.findObject(q.name, q.key, q.want)
	if err != nil {
		return answer{}, err
	}
	return answer{status: 200, header: q.versionHeader(o)}, q.exec("UPDATE sakura_os_objects SET acl=? WHERE seq=?", acl, o.seq)
}
