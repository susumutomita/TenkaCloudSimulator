package objectstorage

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// inside returns the text of the first XML element with the name.
func inside(document, name string) string {
	_, after, _ := strings.Cut(document, "<"+name+">")
	text, _, _ := strings.Cut(after, "</"+name+">")
	return text
}

// check sends a request and compares the status and a part of the answer.
func (h *harness) check(key [2]string, method, path, body string, status int, want string, headers ...string) *httptest.ResponseRecorder {
	h.Helper()
	w := h.data(key, method, path, body, status, headers...)
	if !strings.Contains(w.Body.String(), want) {
		h.Errorf("%s %s %.200s %q: %s, want %q", method, path, body, headers, w.Body, want)
	}
	return w
}

func TestTheManagementAPIDescribesWhatItHolds(t *testing.T) {
	h, root := newBucket(t)
	h.data(root, "PUT", "first/a", "hello", 200)
	if all := h.manage("GET", "fed/v1/clusters", "", 200)["data"].([]any); len(all) != len(sites) {
		t.Errorf("sites %v", all)
	}
	for path, member := range map[string]string{
		"account": "resource_id", "quota": "num_buckets", "status": "accept_new", "buckets/first/quota": "num_objects_per_bucket", "buckets/first/usage": "num_objects_per_bucket",
	} {
		if data := h.manage("GET", "isk01/v2/"+path, "", 200)["data"].(map[string]any); data[member] == nil {
			t.Errorf("%s: no %s in %v", path, member, data)
		}
	}
	if used := h.manage("GET", "isk01/v2/buckets/first/usage", "", 200)["data"].(map[string]any); used["num_objects_per_bucket"] != 1.0 {
		t.Errorf("usage %v", used)
	}
	if all := h.manage("GET", "isk01/v2/buckets", "", 200)["data"].([]any); len(all) != 1 {
		t.Errorf("buckets %v", all)
	}
	h.manage("POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[]}`, 201)
	key := h.manage("GET", "isk01/v2/account/keys", "", 200)["data"].([]any)[0].(map[string]any)["id"].(string)
	h.manage("GET", "isk01/v2/account/keys/"+key, "", 200)
	for _, c := range []struct {
		status             int
		method, path, body string
	}{
		{404, "GET", "none/v2/account", ""},
		{400, "GET", "isk01/v2/account?all=1", ""},
		{404, "GET", "isk01/v2/buckets/first/penalty", ""},
		{404, "GET", "isk01/v2/buckets/none/penalty", ""},
		{404, "GET", "isk01/v2/buckets/none/usage", ""},
		{404, "GET", "isk01/v2/buckets/none/quota", ""},
		{404, "PUT", "fed/v1/buckets/other", `{"cluster_id":"none"}`},
		{404, "DELETE", "fed/v1/buckets/none", ""},
		{404, "GET", "isk01/v2/account/keys/none", ""},
		{404, "DELETE", "isk01/v2/account/keys/none", ""},
		{404, "GET", "isk01/v2/permissions/01", ""},
		{404, "GET", "isk01/v2/permissions/9", ""},
		{404, "GET", "isk01/v2/permissions/9/keys", ""},
		{404, "POST", "isk01/v2/permissions/9/keys", ""},
		{404, "GET", "isk01/v2/permissions/x/keys/none", ""},
		{404, "PUT", "isk01/v2/permissions/9", `{"display_name":"p","bucket_controls":[]}`},
		{400, "POST", "isk01/v2/permissions", `{"display_name":"","bucket_controls":[]}`},
		{400, "POST", "isk01/v2/permissions", `{"display_name":"p"}`},
		{400, "POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[{"bucket_name":"first","can_read":true}]}`},
		{400, "POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[{"bucket_name":"first","can_read":true,"can_write":true},{"bucket_name":"first","can_read":true,"can_write":true}]}`},
		{409, "POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[` + strings.TrimSuffix(strings.Repeat(`{"bucket_name":"first","can_read":true,"can_write":true},`, maxBucketsPerPermission+1), ",") + `]}`},
	} {
		h.manage(c.method, c.path, c.body, c.status)
	}
	h.manage("DELETE", "isk01/v2/account/keys/"+key, "", 204)
	h.data(root, "GET", "first/a", "", 403)
	for i := 1; i < maxPermissions; i++ {
		h.manage("POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[]}`, 201)
	}
	h.manage("POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[]}`, 409)
	if paths := DataPaths("/data"); paths["isk01"] != "/data/s3.isk01.sakurastorage.jp" {
		t.Errorf("paths %v", paths)
	}
}

func TestBucketSettingsAreCheckedAndAnswered(t *testing.T) {
	h, root := newBucket(t)
	cors := func(rule string) string {
		return "<CORSConfiguration><CORSRule>" + rule + "</CORSRule></CORSConfiguration>"
	}
	const origin, method = "<AllowedOrigin>https://*.example</AllowedOrigin>", "<AllowedMethod>GET</AllowedMethod>"
	for _, c := range []struct {
		status                   int
		method, path, body, want string
		headers                  []string
	}{
		{200, "GET", "", "", "<Name>first</Name>", nil},
		{200, "HEAD", "first", "", "", nil},
		{200, "GET", "first?location", "", "jp-north-1", nil},
		{200, "GET", "first?versioning", "", "<Status>Enabled</Status>", nil},
		{400, "PUT", "first?versioning", "<VersioningConfiguration><Status>On</Status></VersioningConfiguration>", "Enabled or Suspended", nil},
		{400, "PUT", "first?versioning", "<VersioningConfiguration>", "MalformedXML", nil},
		{501, "PUT", "first?versioning", "<VersioningConfiguration><MfaDelete>Enabled</MfaDelete></VersioningConfiguration>", "NotImplemented", nil},
		{200, "GET", "first?acl", "", "FULL_CONTROL", nil},
		{501, "PUT", "first?acl", "", "x-amz-acl", nil},
		{501, "PUT", "first?acl", "", "private and public-read", []string{"x-amz-acl: authenticated-read"}},
		{200, "PUT", "first?acl", "", "", []string{"x-amz-acl: public-read"}},
		{200, "GET", "first?acl", "", "groups/global/AllUsers", nil},
		{404, "GET", "first?cors", "", "NoSuchCORSConfiguration", nil},
		{200, "PUT", "first?cors", cors(origin + method + "<MaxAgeSeconds>5</MaxAgeSeconds>"), "", nil},
		{200, "GET", "first?cors", "", origin, nil},
		{400, "PUT", "first?cors", cors(origin), "CORS configuration has 1 to 100 rules", nil},
		{400, "PUT", "first?cors", cors(origin + "<AllowedMethod>PATCH</AllowedMethod>"), "CORS configuration has 1 to 100 rules", nil},
		{400, "PUT", "first?cors", cors(method + "<AllowedOrigin>*.*</AllowedOrigin>"), "CORS configuration has 1 to 100 rules", nil},
		{501, "PUT", "first?cors", cors(origin + method + "<Other/>"), "NotImplemented", nil},
		{204, "DELETE", "first?cors", "", "", nil},
		{404, "GET", "none", "", "NoSuchBucket", nil},
		{400, "GET", "first?encoding-type=base64", "", "Invalid Encoding Method", nil},
		{400, "GET", "first?max-keys=-1", "", "max-keys", nil},
		{400, "GET", "first?list-type=3", "", "list-type must be 2", nil},
		{400, "GET", "first?continuation-token=%21&list-type=2", "", "continuation token", nil},
		{400, "GET", "first?max-keys=1&max-keys=2", "", "more than once", nil},
		{400, "GET", "first?version-id-marker=x&versions=", "", "without a key marker", nil},
		{400, "GET", "first?max-keys=x&versions=", "", "max-keys", nil},
		{400, "GET", "first?max-uploads=x&uploads=", "", "max-uploads", nil},
		{400, "GET", "first?delimiter=%2F&max-keys=x", "", "max-keys", nil},
		{400, "POST", "first?delete", "<Delete></Delete>", "Name 1 to 1000 keys", nil},
		{400, "POST", "first?delete", "<Delete><Object><Key>a</Key></Object></Delete>", "BadDigest", []string{"Content-MD5: AAAA"}},
	} {
		h.check(root, c.method, c.path, c.body, c.status, c.want, c.headers...)
	}
	h.data(root, "PUT", "first/a%20b/1", "x", 200)
	h.check(root, "GET", "first?encoding-type=url&prefix=a+b", "", 200, "<Key>a%20b/1</Key>")
	h.check(root, "GET", "first?fetch-owner=true&list-type=2", "", 200, "<Owner>")
}

func TestObjectsKeepTagsConditionsAndCopies(t *testing.T) {
	h, root := newBucket(t)
	put := h.data(root, "PUT", "first/a", "hello", 200, "x-amz-tagging: b=2&a=1", "x-amz-meta-kind: text")
	etag, version := put.Header().Get("ETag"), put.Header().Get("x-amz-version-id")
	past, future := time.Now().Add(-time.Hour).UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"), time.Now().Add(time.Hour).UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
	tags := func(items string) string { return "<Tagging><TagSet>" + items + "</TagSet></Tagging>" }
	for _, c := range []struct {
		status                   int
		method, path, body, want string
		headers                  []string
	}{
		{200, "GET", "first/a?tagging", "", "<Tag><Key>a</Key><Value>1</Value></Tag><Tag><Key>b</Key>", nil},
		{200, "GET", "first/a?acl", "", "FULL_CONTROL", nil},
		{404, "GET", "first/none?acl", "", "NoSuchKey", nil},
		{404, "GET", "first/none?tagging", "", "NoSuchKey", nil},
		{404, "GET", "first/a?versionId=null", "", "NoSuchVersion", nil},
		{404, "PUT", "first/none?acl", "", "NoSuchKey", []string{"x-amz-acl: private"}},
		{304, "GET", "first/a", "", "", []string{"If-None-Match: " + etag}},
		{200, "GET", "first/a", "", "hello", []string{`If-None-Match: "other"`}},
		{304, "GET", "first/a", "", "", []string{"If-Modified-Since: " + future}},
		{200, "GET", "first/a", "", "hello", []string{"If-Modified-Since: " + past}},
		{412, "GET", "first/a", "", "PreconditionFailed", []string{`If-Match: "other"`}},
		{200, "GET", "first/a", "", "hello", []string{"If-Match: *"}},
		{412, "GET", "first/a", "", "PreconditionFailed", []string{"If-Unmodified-Since: " + past}},
		{416, "GET", "first/a", "", "InvalidRange", []string{"Range: bytes=9-"}},
		{200, "GET", "first/a", "", "hello", []string{"Range: bytes=x-1"}},
		{206, "GET", "first/a", "", "llo", []string{"Range: bytes=2-99"}},
		{501, "PUT", "first/a", "x", "conditional writes", []string{"If-None-Match: *"}},
		{501, "PUT", "first/a", "x", "storage class STANDARD", []string{"x-amz-storage-class: GLACIER"}},
		{400, "PUT", "first/a", "x", "MetadataTooLarge", []string{"x-amz-meta-long: " + strings.Repeat("x", 2<<10)}},
		{400, "PUT", "first/a", "x", "URL-encoded pairs", []string{"x-amz-tagging: a=%zz"}},
		{400, "PUT", "first/a", "x", "InvalidTag", []string{"x-amz-tagging: a=1&a=2"}},
		{400, "PUT", "first/a", "x", "greater than 10", []string{"x-amz-tagging: a&b&c&d&e&f&g&h&i&j&k"}},
		{400, "PUT", "first/a", "x", "XAmzContentSHA256Mismatch", []string{"x-amz-content-sha256: " + digest(nil)}},
		{400, "PUT", "first/a?tagging", "<Tagging></Tagging>", "TagSet is required", nil},
		{400, "PUT", "first/a?tagging", tags("<Tag><Key></Key><Value>1</Value></Tag>"), "InvalidTag", nil},
		{404, "PUT", "first/none?tagging", tags(""), "NoSuchKey", nil},
		{200, "PUT", "first/a?tagging", tags("<Tag><Key>c</Key><Value>3</Value></Tag>"), "", nil},
		{200, "GET", "first/a?tagging", "", "<Key>c</Key>", nil},
		{204, "DELETE", "first/none", "", "", nil},

		{200, "PUT", "first/b", "", "CopyObjectResult", []string{"x-amz-copy-source: /first/a"}},
		{200, "GET", "first/b?tagging", "", "<Key>c</Key>", nil},
		{200, "PUT", "first/b", "", "CopyObjectResult", []string{"x-amz-copy-source: first/a?versionId=" + version, "x-amz-tagging-directive: REPLACE", "x-amz-tagging: d=4", "x-amz-metadata-directive: REPLACE"}},
		{200, "GET", "first/b?tagging", "", "<Key>d</Key>", nil},
		{400, "PUT", "first/b", "", "Copy Source must mention", []string{"x-amz-copy-source: first"}},
		{404, "PUT", "first/b", "", "NoSuchKey", []string{"x-amz-copy-source: first/none"}},
		{404, "PUT", "first/b", "", "NoSuchBucket", []string{"x-amz-copy-source: none/a"}},
		{412, "PUT", "first/b", "", "PreconditionFailed", []string{"x-amz-copy-source: first/a", `x-amz-copy-source-if-match: "other"`}},
		{412, "PUT", "first/b", "", "PreconditionFailed", []string{"x-amz-copy-source: first/a", "x-amz-copy-source-if-none-match: " + etag}},
		{400, "PUT", "first/b", "", "Unknown directive", []string{"x-amz-copy-source: first/a", "x-amz-metadata-directive: MOVE"}},
		{400, "PUT", "first/a", "", "copy an object to itself", []string{"x-amz-copy-source: first/a"}},
		{204, "DELETE", "first/a?tagging", "", "", nil},
		{204, "DELETE", "first/a", "", "", nil},
		{404, "GET", "first/a", "", "NoSuchKey", nil},
	} {
		h.check(root, c.method, c.path, c.body, c.status, c.want, c.headers...)
	}
	marker := inside(inside(h.data(root, "GET", "first?versions", "", 200).Body.String(), "DeleteMarker"), "VersionId")
	h.check(root, "GET", "first/a?versionId="+marker, "", 405, "MethodNotAllowed")
	if w := h.data(root, "DELETE", "first/a?versionId="+marker, "", 204); w.Header().Get("x-amz-delete-marker") != "true" {
		t.Errorf("a removed marker answers %v", w.Header())
	}
	h.check(root, "POST", "first?delete", "<Delete><Quiet>true</Quiet><Object><Key>a</Key></Object><Object><Key>b</Key></Object></Delete>", 200, "DeleteResult")
}

func TestPartsAreListedCopiedAndChecked(t *testing.T) {
	h, root := newBucket(t)
	h.data(root, "PUT", "first/a", "hello", 200)
	id := inside(h.data(root, "POST", "first/m?uploads", "", 200).Body.String(), "UploadId")
	upload := "&uploadId=" + id
	first := h.data(root, "PUT", "first/m?partNumber=1"+upload, "small", 200).Header().Get("ETag")
	finish := func(parts ...string) string {
		body := "<CompleteMultipartUpload>"
		for _, number := range parts {
			body += "<Part><PartNumber>" + number + "</PartNumber><ETag>" + first + "</ETag></Part>"
		}
		return body + "</CompleteMultipartUpload>"
	}
	for _, c := range []struct {
		status                   int
		method, path, body, want string
		headers                  []string
	}{
		{200, "PUT", "first/m?partNumber=2" + upload, "", "CopyPartResult", []string{"x-amz-copy-source: first/a"}},
		{200, "PUT", "first/m?partNumber=3" + upload, "", "CopyPartResult", []string{"x-amz-copy-source: first/a", "x-amz-copy-source-range: bytes=1-2"}},
		{400, "PUT", "first/m?partNumber=3" + upload, "", "bytes=first-last", []string{"x-amz-copy-source: first/a", "x-amz-copy-source-range: bytes=1-9"}},
		{404, "PUT", "first/m?partNumber=3" + upload, "", "NoSuchKey", []string{"x-amz-copy-source: first/none"}},
		{400, "PUT", "first/m?partNumber=0" + upload, "x", "Part number must be", nil},
		{404, "PUT", "first/m?partNumber=1&uploadId=none", "x", "NoSuchUpload", nil},
		{200, "GET", "first/m?uploadId=" + id, "", "<Size>2</Size>", nil},
		{200, "GET", "first/m?max-parts=1&part-number-marker=1" + upload, "", "<NextPartNumberMarker>2</NextPartNumberMarker>", nil},
		{400, "GET", "first/m?part-number-marker=x" + upload, "", "part-number-marker", nil},
		{400, "GET", "first/m?max-parts=x" + upload, "", "max-parts", nil},
		{404, "GET", "first/m?uploadId=none", "", "NoSuchUpload", nil},
		{400, "POST", "first/m?uploadId=" + id, "<CompleteMultipartUpload></CompleteMultipartUpload>", "at least one part", nil},
		{400, "POST", "first/m?uploadId=" + id, "<Complete", "MalformedXML", nil},
		{404, "POST", "first/m?uploadId=none", finish("1"), "NoSuchUpload", nil},
		{400, "POST", "first/m?uploadId=" + id, finish("0"), "ascending order", nil},
		{400, "POST", "first/m?uploadId=" + id, finish("1", "2"), "smaller than the minimum", nil},
		{404, "DELETE", "first/m?uploadId=none", "", "NoSuchUpload", nil},
	} {
		h.check(root, c.method, c.path, c.body, c.status, c.want, c.headers...)
	}
}

func TestSignaturesAreReadInTheirWholeForm(t *testing.T) {
	h, root := newBucket(t)
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour) // an hour before is the same day
	h.now = func() time.Time { return now }
	stamp := now.UTC().Format(stampFormat)
	scope := stamp[:8] + "/jp-north-1/s3/aws4_request"
	credential := "Credential=" + root[0] + "/" + scope
	presigned := func(change ...string) string { // each change is a name and a value
		query := map[string]string{"X-Amz-Algorithm": algorithm, "X-Amz-Credential": root[0] + "/" + scope, "X-Amz-Date": stamp, "X-Amz-Expires": "60", "X-Amz-SignedHeaders": "host", "X-Amz-Signature": "00"}
		for i := 0; i < len(change); i += 2 {
			query[change[i]] = change[i+1]
		}
		var pairs []string
		for name, value := range query {
			pairs = append(pairs, name+"="+escape(value))
		}
		return "?" + strings.Join(pairs, "&")
	}
	for _, c := range []struct {
		status  int
		query   string
		headers []string
		want    string
	}{
		{400, "?X-Amz-Signature=00", nil, "needs each signature parameter once"},
		{400, presigned("X-Amz-Expires", "0"), nil, "expiry of 1 to 604800 seconds"},
		{403, presigned("X-Amz-Date", now.Add(-time.Hour).UTC().Format(stampFormat)), nil, "Request has expired"},
		{403, presigned(), nil, "SignatureDoesNotMatch"},
		{403, "", []string{"Authorization: AWS " + root[0] + ":00"}, "Only signature version 4"},
		{400, "", []string{"Authorization: " + algorithm + " " + credential + "," + credential, "X-Amz-Content-Sha256: " + unsignedPayload}, "names a field twice"},
		{400, "", []string{"Authorization: " + algorithm + " " + credential}, "Missing required header"},
		{501, "", []string{"Authorization: " + algorithm + " " + credential, "X-Amz-Content-Sha256: STREAMING-OTHER"}, "payload signature STREAMING-OTHER"},
		{400, "", []string{"Authorization: " + algorithm + " " + credential, "X-Amz-Date: " + stamp, "X-Amz-Content-Sha256: " + unsignedPayload}, "needs a credential, signed headers"},
		{400, "", []string{"Authorization: " + algorithm + " Credential=" + root[0] + "/20200101/x/s3/aws4_request,SignedHeaders=host,Signature=00", "X-Amz-Date: " + stamp, "X-Amz-Content-Sha256: " + unsignedPayload}, "The credential scope must be"},
		{403, "", []string{"Authorization: " + algorithm + " Credential=" + root[0] + "/20200101/jp-north-1/s3/aws4_request,SignedHeaders=host,Signature=00", "X-Amz-Date: 20200101T000000Z", "X-Amz-Content-Sha256: " + unsignedPayload}, "RequestTimeTooSkewed"},
		{403, "", []string{"Authorization: " + algorithm + " " + credential + ",SignedHeaders=x-amz-date,Signature=00", "X-Amz-Date: " + stamp, "X-Amz-Content-Sha256: " + unsignedPayload}, "The host header must be signed"},
		{403, "", []string{"Authorization: " + algorithm + " " + credential + ",SignedHeaders=host,Signature=00", "X-Amz-Date: " + stamp, "X-Amz-Content-Sha256: " + unsignedPayload}, "which were not signed"},
	} {
		r := httptest.NewRequest("GET", "/s3.isk01.sakurastorage.jp/first/a"+c.query, nil)
		for _, header := range c.headers {
			name, value, _ := strings.Cut(header, ": ")
			r.Header.Set(name, value)
		}
		if w := h.send(r, c.status); !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s %v: %s, want %q", c.query, c.headers, w.Body, c.want)
		}
	}

	h.data(root, "PUT", "first/a", "5\r\nhello\r\n0\r\nx-amz-checksum-crc32:AAAA\r\n\r\n", 200, "X-Amz-Content-Sha256: "+unsignedTrailer, "X-Amz-Decoded-Content-Length: 5")
	h.check(root, "GET", "first/a", "", 200, "hello")
	h.check(root, "PUT", "first/a", "5\r\nhello\r\n", 411, "x-amz-decoded-content-length", "X-Amz-Content-Sha256: "+unsignedTrailer)
	h.check(root, "PUT", "first/a", "5\r\nhello!\r\n0\r\n\r\n", 400, "aws-chunked framing", "X-Amz-Content-Sha256: "+unsignedTrailer, "X-Amz-Decoded-Content-Length: 5")
	h.check(root, "PUT", "first/a", "0\r\nx-amz-trailer-signature:00\r\n\r\n", 403, "The signature of a chunk", "X-Amz-Content-Sha256: "+signedTrailer, "X-Amz-Decoded-Content-Length: 0")
	h.check(root, "PUT", "first/a", "", 400, "EntityTooLarge", "X-Amz-Content-Sha256: "+unsignedTrailer, "X-Amz-Decoded-Content-Length: 99999999")
	h.check(root, "DELETE", "first/a", "x", 501, "reads no request body here")
}
