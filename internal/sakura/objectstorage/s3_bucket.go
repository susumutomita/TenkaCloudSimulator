package objectstorage

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/objectstorage/objectkey"
)

// maxKeys is the documented page size of every listing.
const maxKeys = 1000

type owner struct{ ID, DisplayName string }

func (q *request) owner() *owner {
	name := "simulator@local@" + q.site.id
	return &owner{name, name}
}

func (q *request) listBuckets() (answer, error) {
	held, err := listBuckets(q.Context(), q.tx, q.site)
	if err != nil {
		return answer{}, err
	}
	type bucket struct{ Name, CreationDate string }
	var out struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
		Owner   *owner
		Buckets []bucket `xml:"Buckets>Bucket"`
	}
	out.Owner = q.owner()
	for _, b := range held {
		out.Buckets = append(out.Buckets, bucket{b.Name, b.created})
	}
	return answer{status: 200, document: out}, nil
}

func (q *request) headBucket() (answer, error) {
	return answer{status: 200, header: map[string]string{"x-amz-bucket-region": q.site.region}}, nil
}

func (q *request) getLocation() (answer, error) {
	return answer{status: 200, document: struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
		Region  string   `xml:",chardata"`
	}{Region: q.site.region}}, nil
}

type versioningConfiguration struct {
	XMLName xml.Name `xml:"VersioningConfiguration"`
	Space   string   `xml:"xmlns,attr,omitempty"`
	Status  string   `xml:",omitempty"`
	Unknown extra    `xml:",any"`
}

func (q *request) getVersioning() (answer, error) {
	return answer{status: 200, document: versioningConfiguration{Space: xmlns, Status: q.bucket.versioning}}, nil
}

func (q *request) putVersioning() (answer, error) {
	var in versioningConfiguration
	if err := parse(q.body, &in, func() int { return len(in.Unknown) }); err != nil {
		return answer{}, err
	}
	if in.Status != versioningEnabled && in.Status != "Suspended" {
		return answer{}, fail("IllegalVersioningConfigurationException", "The versioning state must be Enabled or Suspended.")
	}
	return answer{status: 200}, q.exec("UPDATE sakura_os_buckets SET versioning=? WHERE name=?", in.Status, q.name)
}

type grantee struct {
	Type        string `xml:"http://www.w3.org/2001/XMLSchema-instance type,attr"`
	ID          string `xml:",omitempty"`
	DisplayName string `xml:",omitempty"`
	URI         string `xml:",omitempty"`
}

type grant struct {
	Grantee    grantee
	Permission string
}

// aclDocument writes a canned ACL as the grants it stands for.
func (q *request) aclDocument(acl string) any {
	who := q.owner()
	grants := []grant{{grantee{Type: "CanonicalUser", ID: who.ID, DisplayName: who.DisplayName}, "FULL_CONTROL"}}
	if acl == publicRead {
		grants = append(grants, grant{grantee{Type: "Group", URI: "http://acs.amazonaws.com/groups/global/AllUsers"}, "READ"})
	}
	return struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ AccessControlPolicy"`
		Owner   *owner
		Grants  []grant `xml:"AccessControlList>Grant"`
	}{Owner: who, Grants: grants}
}

func (q *request) getBucketACL() (answer, error) {
	return answer{status: 200, document: q.aclDocument(q.bucket.acl)}, nil
}

// newACL is the ACL of a PUT, which has to name one: grants in XML are refused
// by the body limit of the operation.
func (q *request) newACL() (string, error) {
	if q.Header.Get("X-Amz-Acl") == "" {
		return "", fail("NotImplemented", "Set the ACL with the header x-amz-acl.")
	}
	return q.cannedACL()
}

func (q *request) putBucketACL() (answer, error) {
	acl, err := q.newACL()
	if err != nil {
		return answer{}, err
	}
	return answer{status: 200}, q.exec("UPDATE sakura_os_buckets SET acl=? WHERE name=?", acl, q.name)
}

type corsRule struct {
	ID             string   `xml:",omitempty"`
	AllowedHeaders []string `xml:"AllowedHeader"`
	AllowedMethods []string `xml:"AllowedMethod"`
	AllowedOrigins []string `xml:"AllowedOrigin"`
	ExposeHeaders  []string `xml:"ExposeHeader"`
	MaxAgeSeconds  *uint32
	Unknown        extra `xml:",any" json:"-"`
}

type corsConfiguration struct {
	XMLName xml.Name   `xml:"CORSConfiguration" json:"-"`
	Space   string     `xml:"xmlns,attr,omitempty" json:"-"`
	Rules   []corsRule `xml:"CORSRule"`
	Unknown extra      `xml:",any" json:"-"`
}

func (q *request) getCORS() (answer, error) {
	if q.bucket.cors == "" {
		return answer{}, fail("NoSuchCORSConfiguration", "The CORS configuration does not exist")
	}
	out := corsConfiguration{Space: xmlns}
	err := json.Unmarshal([]byte(q.bucket.cors), &out)
	return answer{status: 200, document: out}, err
}

func (q *request) putCORS() (answer, error) {
	var in corsConfiguration
	err := parse(q.body, &in, func() int {
		n := len(in.Unknown)
		for _, r := range in.Rules {
			n += len(r.Unknown)
		}
		return n
	})
	if err != nil {
		return answer{}, err
	}
	wild := func(limit int) func(string) bool {
		return func(value string) bool { return value == "" || strings.Count(value, "*") > limit }
	}
	valid := len(in.Rules) >= 1 && len(in.Rules) <= 100
	for _, r := range in.Rules {
		valid = valid && len(r.ID) <= 255 && len(r.AllowedMethods) != 0 && len(r.AllowedOrigins) != 0 &&
			!slices.ContainsFunc(r.AllowedOrigins, wild(1)) && !slices.ContainsFunc(r.AllowedHeaders, wild(1)) && !slices.ContainsFunc(r.ExposeHeaders, wild(0)) &&
			!slices.ContainsFunc(r.AllowedMethods, func(m string) bool {
				return !slices.Contains([]string{"GET", "PUT", "POST", "DELETE", "HEAD"}, m)
			})
	}
	if !valid {
		return answer{}, fail("InvalidRequest", "A CORS configuration has 1 to 100 rules with methods of GET, PUT, POST, DELETE and HEAD, and origins and headers with at most one wildcard.")
	}
	text, _ := json.Marshal(in)
	return answer{status: 200}, q.exec("UPDATE sakura_os_buckets SET cors=? WHERE name=?", string(text), q.name)
}

func (q *request) deleteCORS() (answer, error) {
	return answer{status: http.StatusNoContent}, q.exec("UPDATE sakura_os_buckets SET cors='' WHERE name=?", q.name)
}

// page is what the listings share: the parameters and how they cut the result.
type page struct {
	prefix, delimiter string
	limit             int
	prefixes          []prefixEntry
	truncated         bool
	encode            func(string) string
	encoding          string
}

type prefixEntry struct{ Prefix string }

func (q *request) page(limit string) (page, error) {
	p := page{prefix: q.query.Get("prefix"), delimiter: q.query.Get("delimiter"), limit: maxKeys, encoding: q.query.Get("encoding-type"), encode: func(s string) string { return s }}
	switch p.encoding {
	case "":
	case "url":
		p.encode = func(s string) string { return strings.ReplaceAll(escape(s), "%2F", "/") }
	default:
		return p, fail("InvalidArgument", "Invalid Encoding Method specified in Request")
	}
	if text := q.query.Get(limit); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 {
			return p, fail("InvalidArgument", "Provided "+limit+" not an integer or within integer range")
		}
		p.limit = min(n, maxKeys)
	}
	return p, nil
}

// cut returns the items of one page in their order. Names that share the prefix
// up to the delimiter become one entry, and after is the last name of the
// previous page or the marker of the caller: a key, or such an entry. An entry
// that after lies in is not repeated. seen reports an item of the name after
// that the previous page had already.
func cut[T any](p *page, items []T, name func(T) string, after string, seen func(T) bool) (kept []T, last T) {
	group := ""
	for _, item := range items {
		n := name(item)
		if !strings.HasPrefix(n, p.prefix) || after != "" && (n < after || n == after && seen(item)) {
			continue
		}
		common := ""
		if p.delimiter != "" {
			if i := strings.Index(n[len(p.prefix):], p.delimiter); i >= 0 {
				common = n[:len(p.prefix)+i+len(p.delimiter)]
			}
		}
		if common != "" && (common == group || strings.HasPrefix(after, common)) {
			continue
		}
		if len(kept)+len(p.prefixes) >= p.limit {
			p.truncated = p.limit > 0
			return kept, last
		}
		last = item
		if common != "" {
			group = common
			p.prefixes = append(p.prefixes, prefixEntry{p.encode(common)})
			continue
		}
		kept = append(kept, item)
	}
	return kept, last
}

// next is the name that continues the listing after a page.
func (p *page) next(last string) string {
	if p.delimiter != "" && strings.HasPrefix(last, p.prefix) {
		if i := strings.Index(last[len(p.prefix):], p.delimiter); i >= 0 {
			return last[:len(p.prefix)+i+len(p.delimiter)]
		}
	}
	return last
}

// mark is where a listing goes on inside the marker key: after the item of the
// order. NextVersionIdMarker and NextUploadIdMarker carry it as "<id>.<order>",
// so that the place stays when the item is deleted between two pages. The bare
// ID of an item is a marker, too, as long as the item exists.
func mark[T any](key, text string, items []T, describe func(T) (key objectkey.Key, id, order string)) (string, error) {
	if _, order, ok := strings.Cut(text, "."); ok || text == "" {
		return order, nil
	}
	for _, item := range items {
		if k, id, order := describe(item); k.String() == key && id == text {
			return order, nil
		}
	}
	return "", fail("InvalidArgument", "The marker names no item of the marker key.")
}

// versions lists the rows of the bucket by key, newest first.
func (q *request) versions(newest bool) ([]object, error) {
	rows, err := q.tx.QueryContext(q.Context(), `SELECT seq,name,version,marker,modified,etag,size FROM sakura_os_objects o WHERE bucket=? AND (? OR marker=0 AND seq=(SELECT max(seq) FROM sakura_os_objects WHERE bucket=o.bucket AND name=o.name)) ORDER BY name,seq DESC`, q.name, !newest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []object{}
	for rows.Next() {
		var o object
		var modified string
		if err = rows.Scan(&o.seq, &o.name, &o.version, &o.marker, &modified, &o.etag, &o.size); err != nil {
			return nil, err
		}
		if o.modified, err = time.Parse(time.RFC3339, modified); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

type listedObject struct {
	Key, LastModified, ETag string
	Size                    int64
	StorageClass            string
	Owner                   *owner `xml:",omitempty"`
}

func (q *request) objectPage(p *page, after string, who *owner) ([]listedObject, string, error) {
	all, err := q.versions(true)
	if err != nil {
		return nil, "", err
	}
	kept, last := cut(p, all, func(o object) string { return o.name.String() }, after, func(object) bool { return true })
	out := make([]listedObject, len(kept))
	for i, o := range kept {
		out[i] = listedObject{p.encode(o.name.String()), o.modified.Format(time.RFC3339), quote(o.etag), o.size, "STANDARD", who}
	}
	return out, p.next(last.name.String()), nil
}

func (q *request) listObjects() (answer, error) {
	p, err := q.page("max-keys")
	if err != nil {
		return answer{}, err
	}
	marker := q.query.Get("marker")
	contents, next, err := q.objectPage(&p, marker, q.owner())
	if err != nil {
		return answer{}, err
	}
	if !p.truncated {
		next = ""
	}
	return answer{status: 200, document: struct {
		XMLName        xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
		Name           string
		Prefix         string
		Marker         string
		NextMarker     string `xml:",omitempty"`
		Delimiter      string `xml:",omitempty"`
		MaxKeys        int
		EncodingType   string `xml:",omitempty"`
		IsTruncated    bool
		Contents       []listedObject
		CommonPrefixes []prefixEntry
	}{Name: q.name, Prefix: p.encode(p.prefix), Marker: p.encode(marker), NextMarker: p.encode(next), Delimiter: p.encode(p.delimiter), MaxKeys: p.limit, EncodingType: p.encoding, IsTruncated: p.truncated, Contents: contents, CommonPrefixes: p.prefixes}}, nil
}

func (q *request) listObjectsV2() (answer, error) {
	p, err := q.page("max-keys")
	if err != nil {
		return answer{}, err
	}
	if q.query.Get("list-type") != "2" {
		return answer{}, fail("InvalidArgument", "list-type must be 2")
	}
	start, token := q.query.Get("start-after"), q.query.Get("continuation-token")
	after := start
	if token != "" {
		text, err := base64.URLEncoding.DecodeString(token)
		if err != nil {
			return answer{}, fail("InvalidArgument", "The continuation token provided is incorrect")
		}
		after = string(text)
	}
	var who *owner
	if q.query.Get("fetch-owner") == "true" {
		who = q.owner()
	}
	contents, next, err := q.objectPage(&p, after, who)
	if err != nil {
		return answer{}, err
	}
	if !p.truncated {
		next = ""
	}
	return answer{status: 200, document: struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
		Name                  string
		Prefix                string
		StartAfter            string `xml:",omitempty"`
		ContinuationToken     string `xml:",omitempty"`
		NextContinuationToken string `xml:",omitempty"`
		Delimiter             string `xml:",omitempty"`
		MaxKeys               int
		KeyCount              int
		EncodingType          string `xml:",omitempty"`
		IsTruncated           bool
		Contents              []listedObject
		CommonPrefixes        []prefixEntry
	}{Name: q.name, Prefix: p.encode(p.prefix), StartAfter: p.encode(start), ContinuationToken: token, NextContinuationToken: base64.URLEncoding.EncodeToString([]byte(next)), Delimiter: p.encode(p.delimiter), MaxKeys: p.limit, KeyCount: len(contents) + len(p.prefixes), EncodingType: p.encoding, IsTruncated: p.truncated, Contents: contents, CommonPrefixes: p.prefixes}}, nil
}

type listedVersion struct {
	element        string // Version or DeleteMarker, in one list by key
	Key, VersionId string
	IsLatest       bool
	LastModified   string
	ETag           string `xml:",omitempty"`
	Size           *int64
	StorageClass   string `xml:",omitempty"`
	Owner          *owner
}

func (v listedVersion) MarshalXML(e *xml.Encoder, _ xml.StartElement) error {
	type plain listedVersion
	return e.EncodeElement(plain(v), xml.StartElement{Name: xml.Name{Local: v.element}})
}

func (q *request) listVersions() (answer, error) {
	p, err := q.page("max-keys")
	if err != nil {
		return answer{}, err
	}
	keyMarker, versionMarker := q.query.Get("key-marker"), q.query.Get("version-id-marker")
	if versionMarker != "" && keyMarker == "" {
		return answer{}, fail("InvalidArgument", "A version-id marker cannot be specified without a key marker.")
	}
	all, err := q.versions(false)
	if err != nil {
		return answer{}, err
	}
	order, err := mark(keyMarker, versionMarker, all, func(o object) (objectkey.Key, string, string) {
		return o.name, o.versionID(), strconv.FormatInt(o.seq, 10)
	})
	if err != nil {
		return answer{}, err
	}
	// Without a version marker every version of the marker key was listed.
	reached, err := strconv.ParseInt(cmp.Or(order, "0"), 10, 64)
	if err != nil {
		return answer{}, fail("InvalidArgument", "The version-id marker is malformed.")
	}
	kept, last := cut(&p, all, func(o object) string { return o.name.String() }, keyMarker, func(o object) bool { return o.seq >= reached })
	entries := make([]listedVersion, len(kept))
	latest := map[objectkey.Key]int64{}
	for _, o := range all {
		latest[o.name] = max(latest[o.name], o.seq)
	}
	for i, o := range kept {
		e := listedVersion{element: "DeleteMarker", Key: p.encode(o.name.String()), VersionId: o.versionID(), IsLatest: latest[o.name] == o.seq, LastModified: o.modified.Format(time.RFC3339), Owner: q.owner()}
		if !o.marker {
			e.element, e.ETag, e.Size, e.StorageClass = "Version", quote(o.etag), &o.size, "STANDARD"
		}
		entries[i] = e
	}
	nextKey, nextVersion := "", ""
	if p.truncated {
		if nextKey = p.next(last.name.String()); nextKey == last.name.String() {
			nextVersion = last.versionID() + "." + strconv.FormatInt(last.seq, 10)
		}
	}
	return answer{status: 200, document: struct {
		XMLName             xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListVersionsResult"`
		Name                string
		Prefix              string
		KeyMarker           string
		VersionIdMarker     string
		NextKeyMarker       string `xml:",omitempty"`
		NextVersionIdMarker string `xml:",omitempty"`
		Delimiter           string `xml:",omitempty"`
		MaxKeys             int
		EncodingType        string `xml:",omitempty"`
		IsTruncated         bool
		Entries             []listedVersion
		CommonPrefixes      []prefixEntry
	}{Name: q.name, Prefix: p.encode(p.prefix), KeyMarker: p.encode(keyMarker), VersionIdMarker: versionMarker, NextKeyMarker: p.encode(nextKey), NextVersionIdMarker: nextVersion, Delimiter: p.encode(p.delimiter), MaxKeys: p.limit, EncodingType: p.encoding, IsTruncated: p.truncated, Entries: entries, CommonPrefixes: p.prefixes}}, nil
}
