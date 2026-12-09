package aws

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type s3ClassWire struct {
	t *testing.T
	g *Gateway
}

func (c s3ClassWire) send(method, path, body string, header http.Header) *httptest.ResponseRecorder {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	w := httptest.NewRecorder()
	c.g.ServeHTTP(w, req)
	return w
}

func (c s3ClassWire) ok(method, path, body string, header http.Header) *httptest.ResponseRecorder {
	c.t.Helper()
	w := c.send(method, path, body, header)
	if w.Code != http.StatusOK && w.Code != http.StatusNoContent {
		c.t.Fatalf("%s %s = %d: %s", method, path, w.Code, w.Body.String())
	}
	return w
}

func (c s3ClassWire) refused(method, path, body string, header http.Header, status int, code string) {
	c.t.Helper()
	w := c.send(method, path, body, header)
	var got failure
	if err := xml.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != status || got.Code != code {
		c.t.Fatalf("%s %s = %d %s; want %d %s", method, path, w.Code, w.Body.String(), status, code)
	}
}

func (c s3ClassWire) defaultClass(bucket string) string {
	c.t.Helper()
	var conf struct {
		XMLName xml.Name `xml:"DefaultStorageClassConfiguration"`
		Class   string   `xml:"DefaultStorageClass"`
	}
	if err := xml.Unmarshal(c.ok("GET", "/"+bucket+"?default-storage-class", "", nil).Body.Bytes(), &conf); err != nil {
		c.t.Fatal(err)
	}
	return conf.Class
}

func (c s3ClassWire) setDefault(bucket, class string) {
	c.t.Helper()
	c.ok("PUT", "/"+bucket+"?default-storage-class", s3DefaultClassXML(class), s3Summed(s3DefaultClassXML(class), nil))
}

// objectClass reads the HEAD header, ListObjectsV2 and ListObjectVersions
// classes for one current object and requires all three to agree.
func (c s3ClassWire) objectClass(bucket, key string) string {
	c.t.Helper()
	head := c.ok("HEAD", "/"+bucket+"/"+key, "", nil).Header().Get("x-amz-storage-class")
	if head == "" {
		head = "STANDARD"
	}
	var listing struct {
		Contents []struct{ Key, StorageClass string }
	}
	if err := xml.Unmarshal(c.ok("GET", "/"+bucket+"?list-type=2&prefix="+key, "", nil).Body.Bytes(), &listing); err != nil {
		c.t.Fatal(err)
	}
	var versions struct {
		Versions []struct {
			Key, StorageClass string
			IsLatest          bool
		} `xml:"Version"`
	}
	if err := xml.Unmarshal(c.ok("GET", "/"+bucket+"?versions&prefix="+key, "", nil).Body.Bytes(), &versions); err != nil {
		c.t.Fatal(err)
	}
	latest := ""
	for _, v := range versions.Versions {
		if v.Key == key && v.IsLatest {
			latest = v.StorageClass
		}
	}
	if len(listing.Contents) != 1 || listing.Contents[0].StorageClass != head || latest != head {
		c.t.Fatalf("%s/%s class disagrees: HEAD %s, list %+v, versions %+v", bucket, key, head, listing.Contents, versions.Versions)
	}
	return head
}

func s3DefaultClassXML(class string) string {
	return `<DefaultStorageClassConfiguration xmlns="` + ns + `"><DefaultStorageClass>` + class + `</DefaultStorageClass></DefaultStorageClassConfiguration>`
}

func s3ClassHeader(class string) http.Header { return http.Header{"X-Amz-Storage-Class": {class}} }

// s3Summed adds the body's SHA-256 checksum, which an SDK always sends for
// PutBucketDefaultStorageClass, unless the header already names that checksum
// (an empty value there means the request deliberately carries none).
func s3Summed(body string, header http.Header) http.Header {
	out := header.Clone()
	if out == nil {
		out = http.Header{}
	}
	if _, set := out["X-Amz-Checksum-Sha256"]; !set {
		sum := sha256.Sum256([]byte(body))
		out.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sum[:]))
	}
	return out
}

func TestS3BucketDefaultStorageClassGovernsOnlyLaterOmittedWrites(t *testing.T) {
	db, store := s3TestState(t)
	s3Enable(t, store, "Enabled")
	c := s3ClassWire{t, &Gateway{Store: db, S3: store}}
	const bucket = "versions-test"

	if got := c.defaultClass(bucket); got != "STANDARD" {
		t.Fatalf("a new bucket default = %q, want STANDARD", got)
	}
	c.ok("PUT", "/"+bucket+"/before", "written under STANDARD", nil)
	c.ok("PUT", "/"+bucket+"/explicit-tiering", "explicit", s3ClassHeader("INTELLIGENT_TIERING"))

	c.setDefault(bucket, "INTELLIGENT_TIERING")
	if got := c.defaultClass(bucket); got != "INTELLIGENT_TIERING" {
		t.Fatalf("default after PUT = %q", got)
	}
	c.ok("PUT", "/"+bucket+"/inherited", "omitted class", nil)
	c.ok("PUT", "/"+bucket+"/explicit-standard", "override", s3ClassHeader("STANDARD"))
	for key, want := range map[string]string{"before": "STANDARD", "explicit-tiering": "INTELLIGENT_TIERING", "inherited": "INTELLIGENT_TIERING", "explicit-standard": "STANDARD"} {
		if got := c.objectClass(bucket, key); got != want {
			t.Fatalf("%s class = %s, want %s", key, got, want)
		}
	}
	// A GET carries the same class header as HEAD.
	if got := c.ok("GET", "/"+bucket+"/inherited", "", nil).Header().Get("x-amz-storage-class"); got != "INTELLIGENT_TIERING" {
		t.Fatalf("GetObject class header = %q", got)
	}
	if got := c.ok("GET", "/"+bucket+"/explicit-standard", "", nil).Header().Get("x-amz-storage-class"); got != "" {
		t.Fatalf("a STANDARD object gained a class header %q", got)
	}

	// A new version of a key inherits the default at its own write time; the
	// previous version keeps the class it was written with.
	c.setDefault(bucket, "STANDARD")
	c.ok("PUT", "/"+bucket+"/inherited", "second version", nil)
	if got := c.objectClass(bucket, "inherited"); got != "STANDARD" {
		t.Fatalf("new version class = %s", got)
	}
	versions, err := store.Versions(bucket)
	if err != nil {
		t.Fatal(err)
	}
	var history []string
	for _, v := range versions {
		if v.Key == "inherited" {
			history = append(history, v.StorageClass)
		}
	}
	if !reflect.DeepEqual(history, []string{"STANDARD", "INTELLIGENT_TIERING"}) {
		t.Fatalf("retained version classes = %v", history)
	}
	if got := c.objectClass(bucket, "explicit-tiering"); got != "INTELLIGENT_TIERING" {
		t.Fatalf("changing the default rewrote an existing object: %s", got)
	}
}

func TestS3MultipartKeepsTheStorageClassResolvedAtInitiation(t *testing.T) {
	db, store := s3TestState(t)
	c := s3ClassWire{t, &Gateway{Store: db, S3: store}}
	const bucket = "versions-test"
	start := func(key string, header http.Header) string {
		t.Helper()
		var upload struct {
			UploadID string `xml:"UploadId"`
		}
		if err := xml.Unmarshal(c.ok("POST", "/"+bucket+"/"+key+"?uploads", "", header).Body.Bytes(), &upload); err != nil {
			t.Fatal(err)
		}
		return upload.UploadID
	}
	finish := func(key, id string) {
		t.Helper()
		target := "/" + bucket + "/" + key + "?uploadId=" + id
		etag := c.ok("PUT", target+"&partNumber=1", "part of "+key, nil).Header().Get("ETag")
		c.ok("POST", target, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+etag+"</ETag></Part></CompleteMultipartUpload>", nil)
	}

	c.setDefault(bucket, "INTELLIGENT_TIERING")
	inherited := start("inherited", nil)
	explicit := start("explicit", s3ClassHeader("STANDARD"))
	c.setDefault(bucket, "STANDARD")
	later := start("later", nil)

	var uploads struct {
		Uploads []struct{ Key, StorageClass string } `xml:"Upload"`
	}
	if err := xml.Unmarshal(c.ok("GET", "/"+bucket+"?uploads", "", nil).Body.Bytes(), &uploads); err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, u := range uploads.Uploads {
		listed[u.Key] = u.StorageClass
	}
	if want := map[string]string{"inherited": "INTELLIGENT_TIERING", "explicit": "STANDARD", "later": "STANDARD"}; !reflect.DeepEqual(listed, want) {
		t.Fatalf("ListMultipartUploads classes = %v", listed)
	}
	var parts struct{ StorageClass string }
	if err := xml.Unmarshal(c.ok("GET", "/"+bucket+"/inherited?uploadId="+inherited, "", nil).Body.Bytes(), &parts); err != nil || parts.StorageClass != "INTELLIGENT_TIERING" {
		t.Fatalf("ListParts class = %q (%v)", parts.StorageClass, err)
	}

	finish("inherited", inherited)
	finish("explicit", explicit)
	finish("later", later)
	for key, want := range map[string]string{"inherited": "INTELLIGENT_TIERING", "explicit": "STANDARD", "later": "STANDARD"} {
		if got := c.objectClass(bucket, key); got != want {
			t.Fatalf("completed %s class = %s, want %s", key, got, want)
		}
	}
}

func TestS3DefaultStorageClassRefusalsLeaveStateUnchanged(t *testing.T) {
	db, store := s3TestState(t)
	identities := core.NewIdentities(db)
	for name, statements := range map[string][]core.Statement{
		"reader": {{Effect: "Allow", Action: core.StringList{"s3:GetBucketDefaultStorageClass", "s3:ListBucket", "s3:ListBucketVersions", "s3:GetObject", "s3:PutObject"}, Resource: core.StringList{"arn:aws:s3:::versions-test", "arn:aws:s3:::versions-test/*"}}},
		"denied": {
			{Effect: "Allow", Action: core.StringList{"s3:*"}, Resource: core.StringList{"*"}},
			{Effect: "Deny", Action: core.StringList{"s3:PutBucketDefaultStorageClass"}, Resource: core.StringList{"arn:aws:s3:::versions-test"}},
		},
		"other-bucket": {{Effect: "Allow", Action: core.StringList{"s3:PutBucketDefaultStorageClass"}, Resource: core.StringList{"arn:aws:s3:::peer-bucket"}}},
	} {
		if err := identities.Set(name, core.Policy{Version: "2012-10-17", Statement: statements}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Create("peer-bucket", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	c := s3ClassWire{t, &Gateway{Store: db, S3: store, Identities: identities}}
	const target = "/versions-test?default-storage-class"
	c.setDefault("versions-test", "INTELLIGENT_TIERING")
	c.ok("PUT", "/versions-test/kept", "kept", nil)
	snapshot := func() []string {
		return []string{
			c.defaultClass("versions-test"),
			c.defaultClass("peer-bucket"),
			c.ok("GET", "/versions-test?versions", "", nil).Body.String(),
		}
	}
	before := snapshot()
	sum := md5.Sum([]byte(s3DefaultClassXML("STANDARD")))
	principal := func(name string) http.Header { return http.Header{"X-Simulator-Principal": {name}} }
	for _, test := range []struct {
		name, method, path, body string
		header                   http.Header
		status                   int
		code                     string
	}{
		{"archive class", "PUT", target, s3DefaultClassXML("GLACIER"), nil, 400, "InvalidStorageClass"},
		{"lower case", "PUT", target, s3DefaultClassXML("standard"), nil, 400, "InvalidStorageClass"},
		{"empty class", "PUT", target, s3DefaultClassXML(""), nil, 400, "InvalidStorageClass"},
		{"missing class", "PUT", target, `<DefaultStorageClassConfiguration xmlns="` + ns + `"/>`, nil, 400, "MalformedXML"},
		{"wrong root", "PUT", target, `<StorageClassConfiguration><DefaultStorageClass>STANDARD</DefaultStorageClass></StorageClassConfiguration>`, nil, 400, "MalformedXML"},
		{"unknown field", "PUT", target, `<DefaultStorageClassConfiguration><DefaultStorageClass>STANDARD</DefaultStorageClass><Days>1</Days></DefaultStorageClassConfiguration>`, nil, 400, "MalformedXML"},
		{"duplicate field", "PUT", target, `<DefaultStorageClassConfiguration><DefaultStorageClass>STANDARD</DefaultStorageClass><DefaultStorageClass>STANDARD</DefaultStorageClass></DefaultStorageClassConfiguration>`, nil, 400, "MalformedXML"},
		{"empty body", "PUT", target, "", nil, 400, "MalformedXML"},
		{"oversized body", "PUT", target, s3DefaultClassXML("STANDARD") + strings.Repeat(" ", 4096), nil, 400, "MalformedXML"},
		{"missing checksum", "PUT", target, s3DefaultClassXML("STANDARD"), http.Header{"X-Amz-Checksum-Sha256": {""}}, 400, "InvalidRequest"},
		{"wrong checksum", "PUT", target, s3DefaultClassXML("STANDARD"), http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(sum[:4])}}, 400, "BadDigest"},
		{"no delete operation", "DELETE", target, "", nil, 405, "MethodNotAllowed"},
		{"valued selector", "PUT", "/versions-test?default-storage-class=STANDARD", s3DefaultClassXML("STANDARD"), nil, 400, "InvalidArgument"},
		{"combined selector", "PUT", target + "&versioning", s3DefaultClassXML("STANDARD"), nil, 400, "InvalidArgument"},
		{"missing bucket", "PUT", "/missing-bucket?default-storage-class", s3DefaultClassXML("STANDARD"), nil, 404, "NoSuchBucket"},
		{"expected owner", "PUT", target, s3DefaultClassXML("STANDARD"), http.Header{"X-Amz-Expected-Bucket-Owner": {"123456789012"}}, 501, "NotImplemented"},
		{"read-only identity", "PUT", target, s3DefaultClassXML("STANDARD"), principal("reader"), 403, "AccessDenied"},
		{"explicit deny", "PUT", target, s3DefaultClassXML("STANDARD"), principal("denied"), 403, "AccessDenied"},
		{"other bucket grant", "PUT", target, s3DefaultClassXML("STANDARD"), principal("other-bucket"), 403, "AccessDenied"},
		{"read denied", "GET", "/peer-bucket?default-storage-class", "", principal("reader"), 403, "AccessDenied"},
		{"unknown identity", "PUT", target, s3DefaultClassXML("STANDARD"), principal("nobody"), 403, "AccessDenied"},
		{"archive object", "PUT", "/versions-test/kept", "replaced", s3ClassHeader("GLACIER"), 501, "NotImplemented"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c.t = t
			header := test.header
			if test.method == "PUT" {
				header = s3Summed(test.body, header)
			}
			c.refused(test.method, test.path, test.body, header, test.status, test.code)
			if after := snapshot(); !reflect.DeepEqual(before, after) {
				t.Fatalf("refused request changed saved state:\n%v\n%v", before, after)
			}
		})
	}
	c.t = t
	// The read-only identity can read the setting, and its omitted-class write
	// inherits the bucket default without needing the configuration action.
	if got := c.ok("GET", target, "", principal("reader")).Body.String(); !strings.Contains(got, "INTELLIGENT_TIERING") {
		t.Fatalf("authorized read = %s", got)
	}
	c.ok("PUT", "/versions-test/reader-write", "inherits", principal("reader"))
	if got := c.objectClass("versions-test", "reader-write"); got != "INTELLIGENT_TIERING" {
		t.Fatalf("reader write class = %s", got)
	}
	// The peer bucket in another region keeps its own setting.
	c.ok("PUT", "/peer-bucket?default-storage-class", s3DefaultClassXML("INTELLIGENT_TIERING"), s3Summed(s3DefaultClassXML("INTELLIGENT_TIERING"), principal("other-bucket")))
	if c.defaultClass("peer-bucket") != "INTELLIGENT_TIERING" || c.defaultClass("versions-test") != "INTELLIGENT_TIERING" {
		t.Fatal("bucket defaults are not independent")
	}
	if region := c.ok("HEAD", "/peer-bucket", "", nil).Header().Get("x-amz-bucket-region"); region != "ap-northeast-1" {
		t.Fatalf("peer bucket region = %q", region)
	}
}

func TestS3StorageClassesSurviveRestartAndDeleteWithTheBucket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() (*core.Store, s3ClassWire) {
		t.Helper()
		db, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewS3Store(db.Database())
		if err != nil {
			t.Fatal(err)
		}
		return db, s3ClassWire{t, &Gateway{Store: db, S3: store}}
	}
	db, c := open()
	c.ok("PUT", "/restart-bucket", "", nil)
	c.setDefault("restart-bucket", "INTELLIGENT_TIERING")
	c.ok("PUT", "/restart-bucket/object", "saved", nil)
	var upload struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.Unmarshal(c.ok("POST", "/restart-bucket/staged?uploads", "", nil).Body.Bytes(), &upload); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, c = open()
	defer db.Close()
	if got := c.defaultClass("restart-bucket"); got != "INTELLIGENT_TIERING" {
		t.Fatalf("default after restart = %s", got)
	}
	if got := c.objectClass("restart-bucket", "object"); got != "INTELLIGENT_TIERING" {
		t.Fatalf("object class after restart = %s", got)
	}
	if got := c.ok("GET", "/restart-bucket/staged?uploadId="+upload.UploadID, "", nil).Body.String(); !strings.Contains(got, "<StorageClass>INTELLIGENT_TIERING</StorageClass>") {
		t.Fatalf("upload class after restart: %s", got)
	}
	c.ok("DELETE", "/restart-bucket/staged?uploadId="+upload.UploadID, "", nil)
	c.ok("DELETE", "/restart-bucket/object", "", nil)
	c.ok("DELETE", "/restart-bucket", "", nil)
	var rows int
	if err := db.Database().QueryRow("SELECT count(*) FROM aws_s3_config WHERE bucket='restart-bucket'").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("bucket deletion left %d configuration rows (%v)", rows, err)
	}
	// A replacement bucket with the same name starts from STANDARD again.
	c.ok("PUT", "/restart-bucket", "", nil)
	if got := c.defaultClass("restart-bucket"); got != "STANDARD" {
		t.Fatalf("replacement bucket default = %s", got)
	}
}

func TestS3StorageClassColumnsMigrateEarlierStateAsStandard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "earlier.db")
	db, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	// The schema and rows an earlier simulator wrote, before classes were saved.
	if _, err = db.Database().Exec(`CREATE TABLE aws_s3_config(bucket TEXT PRIMARY KEY REFERENCES buckets(name) ON DELETE CASCADE,status TEXT NOT NULL CHECK(status IN ('','Enabled','Suspended')),public_access TEXT);
 CREATE TABLE aws_s3_versions(seq INTEGER PRIMARY KEY AUTOINCREMENT,bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT,key TEXT NOT NULL,version TEXT NOT NULL,marker INTEGER NOT NULL CHECK(marker IN (0,1)),content_type TEXT NOT NULL,etag TEXT NOT NULL,modified TEXT NOT NULL,data BLOB NOT NULL,UNIQUE(bucket,key,version));
 CREATE TABLE aws_s3_uploads(id TEXT PRIMARY KEY,bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE RESTRICT,key TEXT NOT NULL,content_type TEXT NOT NULL,initiated TEXT NOT NULL);
 INSERT INTO buckets VALUES('earlier-bucket','us-east-1','2026-11-01T00:00:00Z');
 INSERT INTO aws_s3_config VALUES('earlier-bucket','Enabled',NULL);
 INSERT INTO aws_s3_versions(bucket,key,version,marker,content_type,etag,modified,data) VALUES('earlier-bucket','old','v1',0,'text/plain','"e"','2026-11-01T00:00:00Z',X'6f6c64');
 INSERT INTO objects VALUES('earlier-bucket','old','text/plain','"e"','2026-11-01T00:00:00Z',X'6f6c64');
 INSERT INTO aws_s3_uploads VALUES('0123456789abcdef0123456789abcdef','earlier-bucket','staged','text/plain','2026-11-01T00:00:00.000000000Z');`); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ { // The migration is idempotent.
		if _, err = NewS3Store(db.Database()); err != nil {
			t.Fatal(err)
		}
	}
	var config, version, upload string
	if err = db.Database().QueryRow(`SELECT (SELECT default_storage_class FROM aws_s3_config),(SELECT storage_class FROM aws_s3_versions),(SELECT storage_class FROM aws_s3_uploads)`).Scan(&config, &version, &upload); err != nil {
		t.Fatal(err)
	}
	if config != "STANDARD" || version != "STANDARD" || upload != "STANDARD" {
		t.Fatalf("migrated classes = %s %s %s", config, version, upload)
	}
	if _, err = db.Database().Exec("UPDATE aws_s3_versions SET storage_class='GLACIER'"); err == nil {
		t.Fatal("the migrated column accepted an unsaved class")
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
}
