package aws

import (
	"net/http"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The checksum and metadata of a version, copies of it, and batch deletes, with
// one principal who may write but not read the source or delete one key.
func TestS3ObjectAttributesCopyAndBatchDelete(t *testing.T) {
	db, store := s3TestState(t)
	s3Enable(t, store, "Enabled")
	ids := core.NewIdentities(db)
	c := s3ClassWire{t, &Gateway{Store: db, S3: store, Identities: ids}}
	h := func(pairs ...string) http.Header {
		headers := http.Header{}
		for i := 0; i < len(pairs); i += 2 {
			headers.Add(pairs[i], pairs[i+1])
		}
		return headers
	}
	want := func(headers http.Header, pairs ...string) {
		t.Helper()
		for i := 0; i < len(pairs); i += 2 {
			if got := strings.Join(headers[pairs[i]], "|"); got != pairs[i+1] {
				t.Fatalf("%s = %q, want %q in %v", pairs[i], got, pairs[i+1], headers)
			}
		}
	}
	const key, digits, mode = "/versions-test/a", "123456789", "X-Amz-Checksum-Mode"
	// The check value of CRC-64/NVME in the CRC catalogue is ae8b14860a799888.
	c.refused("PUT", key, digits+"0", h("X-Amz-Checksum-Crc64nvme", "rosUhgp5mIg="), 400, "BadDigest")
	put := c.ok("PUT", key, digits, h("X-Amz-Checksum-Crc64nvme", "rosUhgp5mIg=", "Content-Type", "text/plain", "Cache-Control", "max-age=60",
		"Content-Disposition", "inline", "Content-Encoding", "gzip", "X-Amz-Meta-Team", "red", "X-Amz-Meta-Nonascii", "ÄMÄZÕÑ S3"))
	want(put.Header(), "X-Amz-Checksum-Crc64nvme", "rosUhgp5mIg=", "X-Amz-Checksum-Type", "FULL_OBJECT")
	whole := c.ok("GET", key, "", h(mode, "ENABLED"))
	want(whole.Header(), "X-Amz-Checksum-Crc64nvme", "rosUhgp5mIg=", "Content-Length", "9", "Cache-Control", "max-age=60", "Content-Disposition", "inline",
		"Content-Encoding", "gzip", "Content-Security-Policy", s3ObjectPolicy, "x-amz-meta-team", "red", "x-amz-meta-nonascii", "=?UTF-8?B?w4PChE3Dg8KEWsODwpXDg8KRIFMz?=")
	want(c.ok("HEAD", key, "", nil).Header(), "X-Amz-Checksum-Crc64nvme", "", "x-amz-meta-team", "red")
	if part := c.send("GET", key, "", h(mode, "ENABLED", "Range", "bytes=1-2")); part.Code != 206 || part.Body.String() != "23" || part.Header().Get("X-Amz-Checksum-Crc64nvme") != "" {
		t.Fatalf("range = %d %q %v", part.Code, part.Body, part.Header())
	}
	c.refused("PUT", key, "x", h("X-Amz-Meta-Large", strings.Repeat("v", s3MetadataBytes)), 400, "MetadataTooLarge")

	copied := func(source string, pairs ...string) (*http.Header, string) {
		w := c.ok("PUT", "/versions-test/b", "", h(append(pairs, "X-Amz-Copy-Source", source)...))
		headers := c.ok("GET", "/versions-test/b", "", h(mode, "ENABLED")).Header()
		if w.Header().Get("X-Amz-Copy-Source-Version-Id") != put.Header().Get("X-Amz-Version-Id") || w.Header().Get("X-Amz-Version-Id") != headers.Get("X-Amz-Version-Id") {
			t.Fatalf("copy versions = %v", w.Header())
		}
		return &headers, w.Body.String()
	}
	first, _ := copied("versions-test/%61")
	want(*first, "X-Amz-Checksum-Crc64nvme", "rosUhgp5mIg=", "Content-Type", "text/plain", "x-amz-meta-team", "red", "Cache-Control", "max-age=60")
	second, result := copied("/versions-test/a?versionId="+put.Header().Get("X-Amz-Version-Id"), "X-Amz-Metadata-Directive", "REPLACE", "X-Amz-Meta-New", "1", "X-Amz-Checksum-Algorithm", "CRC32")
	want(*second, "X-Amz-Checksum-Crc32", "y/Q5Jg==", "Content-Type", "application/octet-stream", "x-amz-meta-team", "", "x-amz-meta-new", "1", "Cache-Control", "")
	if !strings.Contains(result, "<ChecksumType>FULL_OBJECT</ChecksumType><ChecksumCRC32>y/Q5Jg==</ChecksumCRC32>") {
		t.Fatal(result)
	}
	c.refused("PUT", key, "", h("X-Amz-Copy-Source", key), 400, "InvalidRequest")
	c.refused("PUT", key, "", h("X-Amz-Copy-Source", "/versions-test/b", "X-Amz-Copy-Source-If-None-Match", "*"), 412, "PreconditionFailed")

	allow := func(action string, resources ...string) core.Statement {
		return core.Statement{Effect: "Allow", Action: core.StringList{action}, Resource: resources}
	}
	if err := ids.Set("writer", core.Policy{Version: "2012-10-17", Statement: core.Statements{
		allow("s3:PutObject", "*"), allow("s3:DeleteObject", "arn:aws:s3:::versions-test/b"),
	}}); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{key, "/versions-test/missing", "/missing-bucket/a"} {
		c.refused("PUT", key, "", h("X-Amz-Copy-Source", source, "X-Simulator-Principal", "writer"), 403, "AccessDenied")
	}
	batch := func(principal, body string) string {
		sum, _ := s3FullChecksum("CRC32", []byte(body))
		return c.ok("POST", "/versions-test?delete", body, h("X-Amz-Checksum-Crc32", sum.Value, "X-Simulator-Principal", principal)).Body.String()
	}
	partial := batch("writer", `<Delete><Object><Key>a</Key></Object><Object><Key>b</Key></Object></Delete>`)
	if !strings.Contains(partial, "<Deleted><Key>b</Key><DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>") || !strings.Contains(partial, "<Error><Key>a</Key><Code>AccessDenied</Code>") {
		t.Fatal(partial)
	}
	marker, err := store.Get("versions-test", "b", "")
	if err != nil || !marker.Marker {
		t.Fatal(marker, err)
	}
	if quiet := batch(core.Administrator, `<Delete><Quiet>true</Quiet><Object><Key>b</Key><VersionId>`+marker.ID+`</VersionId></Object></Delete>`); strings.Contains(quiet, "<Deleted>") {
		t.Fatal(quiet)
	}
	c.ok("GET", key, "", nil)
	want(c.ok("GET", "/versions-test/b", "", nil).Header(), "x-amz-meta-new", "1")
	c.refused("POST", "/versions-test?delete", `<Delete><Object><Key>a</Key></Object></Delete>`, nil, 400, "InvalidRequest")
	if page := c.ok("GET", "/versions-test?max-keys=1&delimiter=/", "", nil).Body.String(); !strings.Contains(page, "<Marker></Marker>") || !strings.Contains(page, "<NextMarker>a</NextMarker>") || strings.Contains(page, "KeyCount") {
		t.Fatal(page)
	}
}

// Objects, uploads and parts of a database from before these columns stay
// usable, and no checksum is made up for them.
func TestS3AttributesOfEarlierDatabaseAndMultipart(t *testing.T) {
	db, store := s3TestState(t)
	s3Put(t, store, "old")
	early := mpStart(t, store, "early")
	mpPart(t, store, early, 1, []byte("part"))
	s3SQL(t, db, `ALTER TABLE aws_s3_versions DROP COLUMN attributes; ALTER TABLE aws_s3_uploads DROP COLUMN attributes; ALTER TABLE aws_s3_parts DROP COLUMN checksum`)
	for range 2 {
		var err error
		if store, err = NewS3Store(db.Database()); err != nil {
			t.Fatal(err)
		}
	}
	enabled := http.Header{"X-Amz-Checksum-Mode": {"ENABLED"}}
	c := s3ClassWire{t, &Gateway{Store: db, S3: store}}
	if w := c.ok("GET", "/versions-test/evidence", "", enabled); w.Body.String() != "old" || w.Header().Get("X-Amz-Checksum-Type") != "" {
		t.Fatal(w.Body, w.Header())
	}
	complete := func(etag, extra string) string {
		return "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + etag + "</ETag>" + extra + "</Part></CompleteMultipartUpload>"
	}
	parts, err := store.Parts(t.Context(), "versions-test", "early", early.ID)
	if err != nil || len(parts) != 1 {
		t.Fatal(parts, err)
	}
	c.ok("POST", "/versions-test/early?uploadId="+early.ID, complete(parts[0].ETag, ""), nil)
	if w := c.ok("GET", "/versions-test/early", "", enabled); w.Header().Get("X-Amz-Checksum-Type") != "" {
		t.Fatal(w.Header())
	}

	upload, err := store.CreateUploadAttributes(t.Context(), "versions-test", "new", "text/plain", "", s3Attributes{Checksum: &s3Checksum{Algorithm: "CRC32", Type: s3Composite}, User: map[string]string{"team": "red"}})
	if err != nil {
		t.Fatal(err)
	}
	target := "/versions-test/new?uploadId=" + upload.ID
	c.refused("PUT", target+"&partNumber=1", "123456789", nil, 400, "InvalidRequest")
	part := c.ok("PUT", target+"&partNumber=1", "123456789", http.Header{"X-Amz-Checksum-Crc32": {"y/Q5Jg=="}})
	c.refused("POST", target, complete(part.Header().Get("ETag"), ""), nil, 400, "InvalidRequest")
	c.refused("POST", target, complete(part.Header().Get("ETag"), "<ChecksumCRC32>AAAAAA==</ChecksumCRC32>"), nil, 400, "InvalidPart")
	c.ok("POST", target, complete(part.Header().Get("ETag"), "<ChecksumCRC32>y/Q5Jg==</ChecksumCRC32>"), nil)
	got := c.ok("GET", "/versions-test/new", "", enabled).Header()
	if !strings.HasSuffix(got.Get("X-Amz-Checksum-Crc32"), "==-1") || got.Get("X-Amz-Checksum-Type") != s3Composite || got["x-amz-meta-team"][0] != "red" {
		t.Fatal(got)
	}
}
