package objectstorage

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/objectstorage/objectkey"
	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

type harness struct {
	*testing.T
	*Handler
	db    *storagefault.DB
	owner string // the identity of the next requests
}

func newHarness(t *testing.T) *harness {
	db := storagefault.Open(t)
	h, err := New(db.DB, "learner")
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t, h, db, "learner"}
}

// newBucket returns the key of the site account, too. The bucket is versioned.
func newBucket(t *testing.T) (h *harness, root [2]string) {
	h = newHarness(t)
	h.manage("POST", "isk01/v2/account", "", 201)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 201)
	root = h.key("isk01/v2/account/keys")
	h.data(root, "PUT", "first?versioning", "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>", 200)
	return h, root
}

func (h *harness) send(r *http.Request, status int) *httptest.ResponseRecorder {
	h.Helper()
	r = r.WithContext(provider.WithActor(r.Context(), provider.Actor{CredentialIdentity: h.owner, ExerciseIdentity: h.owner, CredentialRole: provider.CredentialParticipant}))
	r.URL.RawPath = r.URL.EscapedPath() // as the provider registry does
	w := httptest.NewRecorder()
	if strings.HasPrefix(r.URL.Path, ManagementPath) {
		h.db.Serve(http.HandlerFunc(h.ServeManagement), w, r)
	} else {
		h.db.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !h.ServeData(w, r) {
				h.Fatalf("%s names no site", r.URL.Path)
			}
		}), w, r)
	}
	if w.Code != status {
		h.Fatalf("%s %s: %d, want %d: %s", r.Method, r.RequestURI, w.Code, status, w.Body)
	}
	return w
}

func (h *harness) manage(method, path, body string, status int) map[string]any {
	h.Helper()
	r := httptest.NewRequest(method, ManagementPath+path, strings.NewReader(body))
	r.SetBasicAuth("TCSIMSAKURA", "dummy-local-only")
	w := h.send(r, status)
	var out map[string]any
	if w.Body.Len() != 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			h.Fatal(err)
		}
	}
	return out
}

func (h *harness) key(path string) [2]string {
	h.Helper()
	data := h.manage("POST", path, "", 201)["data"].(map[string]any)
	return [2]string{data["id"].(string), data["secret"].(string)}
}

// data sends a request signed as a client does; a header "name: value" follows
// the body.
func (h *harness) data(key [2]string, method, path, body string, status int, headers ...string) *httptest.ResponseRecorder {
	h.Helper()
	r := httptest.NewRequest(method, "/s3.isk01.sakurastorage.jp/"+path, strings.NewReader(body))
	stamp := h.now().UTC().Format(stampFormat)
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Content-Sha256", digest([]byte(body)))
	signed := []string{"host"}
	for _, header := range headers {
		name, value, _ := strings.Cut(header, ": ")
		r.Header.Set(name, value)
	}
	for name := range r.Header {
		if strings.HasPrefix(name, "X-Amz-") {
			signed = append(signed, strings.ToLower(name))
		}
	}
	slices.Sort(signed)
	names, lines := strings.Join(signed, ";"), "host:"+r.Host+"\n"
	for _, name := range signed[1:] {
		lines += name + ":" + r.Header.Get(name) + "\n"
	}
	if key[0] != "" {
		uri, _, _ := strings.Cut(r.RequestURI, "?")
		query := strings.ReplaceAll(r.URL.Query().Encode(), "+", "%20")
		scope := stamp[:8] + "/jp-north-1/s3/aws4_request"
		text := digest([]byte(strings.Join([]string{method, uri, query, lines, names, r.Header.Get("X-Amz-Content-Sha256")}, "\n")))
		signing := []byte("AWS4" + key[1])
		for part := range strings.SplitSeq(scope, "/") {
			signing = mac(signing, part)
		}
		value := hex.EncodeToString(mac(signing, algorithm+"\n"+stamp+"\n"+scope+"\n"+text))
		r.Header.Set("Authorization", algorithm+" Credential="+key[0]+"/"+scope+", SignedHeaders="+names+", Signature="+value)
	}
	return h.send(r, status)
}

func TestSitesAccountsBucketsAndPermissions(t *testing.T) {
	h := newHarness(t)
	site := h.manage("GET", "fed/v1/clusters/isk01", "", 200)["data"].(map[string]any)
	if site["region"] != "jp-north-1" || site["s3_endpoint"] != "example.com/s3.isk01.sakurastorage.jp" {
		t.Fatalf("site %v", site)
	}
	h.manage("GET", "fed/v1/clusters/arc02", "", 404)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 404) // no site account yet
	h.manage("POST", "isk01/v2/account", "", 201)
	h.manage("POST", "isk01/v2/account", "", 409)
	h.manage("PUT", "fed/v1/buckets/Bad", `{"cluster_id":"isk01"}`, 400)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01","plan":{"type":"archive","service_class_path":"objectstorage/arc02/bucket/2t"}}`, 400)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01","plan":{"type":"standard","service_class_path":"objectstorage/isk01/bucket"}}`, 201)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 409)
	h.manage("DELETE", "isk01/v2/account", "", 409)
	h.key("isk01/v2/account/keys")
	h.manage("POST", "isk01/v2/account/keys", "", 409)

	h.manage("POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[{"bucket_name":"other","can_read":true,"can_write":true}]}`, 404)
	if left := h.manage("GET", "isk01/v2/permissions", "", 200)["data"].([]any); len(left) != 0 {
		t.Fatal("a refused permission was saved")
	}
	h.manage("POST", "isk01/v2/permissions", `{"display_name":"p","bucket_controls":[{"bucket_name":"first","can_read":true,"can_write":false}]}`, 201)
	h.key("isk01/v2/permissions/1/keys")
	if keys := h.manage("GET", "isk01/v2/permissions/1/keys", "", 200)["data"].([]any); len(keys) != 1 || keys[0].(map[string]any)["secret"] != nil {
		t.Fatalf("keys %v", keys)
	}

	h.manage("GET", "isk01/v2/buckets/first/plan", "", 405)
	h.manage("GET", "isk01/v2/plans", "", 501)
	h.owner = "other"
	h.manage("GET", "isk01/v2/buckets", "", 403)
	h.owner = "learner"

	h.manage("DELETE", "fed/v1/buckets/first", "", 204)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 409) // the same month
	h.now = func() time.Time { return time.Now().AddDate(0, 1, 5) }
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 201)
	controls := h.manage("GET", "isk01/v2/permissions/1", "", 200)["data"].(map[string]any)["bucket_controls"].([]any)
	if len(controls) != 0 {
		t.Fatal("a permission outlived its bucket")
	}
}

func TestAccessKeysDecideDataRequests(t *testing.T) {
	h := newHarness(t)
	h.manage("POST", "isk01/v2/account", "", 201)
	for _, name := range []string{"first", "second"} {
		h.manage("PUT", "fed/v1/buckets/"+name, `{"cluster_id":"isk01"}`, 201)
	}
	root := h.key("isk01/v2/account/keys")
	h.manage("POST", "isk01/v2/permissions", `{"display_name":"reader","bucket_controls":[{"bucket_name":"first","can_read":true,"can_write":false}]}`, 201)
	reader := h.key("isk01/v2/permissions/1/keys")

	h.data(root, "PUT", "first/a.txt", "hello", 200, "x-amz-meta-kind: text")
	got := h.data(reader, "GET", "first/a.txt", "", 206, "Range: bytes=1-2")
	if got.Body.String() != "el" {
		t.Fatal(got.Body)
	}
	h.data(reader, "PUT", "first/a.txt", "changed", 403)
	h.data(reader, "DELETE", "first/a.txt", "", 403)
	h.data(reader, "GET", "second/a.txt", "", 403)
	h.data(reader, "GET", "", "", 403) // only the key of the account lists buckets
	h.data(reader, "GET", "first?acl", "", 403)
	h.data([2]string{root[0], root[1] + "x"}, "GET", "first/a.txt", "", 403)
	h.data([2]string{"SAKURASIMNONE", root[1]}, "GET", "first/a.txt", "", 403)

	none := [2]string{}
	h.data(none, "GET", "first/a.txt", "", 403)
	h.data(none, "PUT", "first/b.txt", "x", 403)
	h.data(root, "PUT", "first/a.txt?acl", "", 200, "x-amz-acl: public-read")
	if open := h.data(none, "GET", "first/a.txt", "", 200); open.Body.String() != "hello" {
		t.Fatal(open.Body)
	}
	h.owner = "other"
	h.data(none, "GET", "first/a.txt", "", 403)
	h.data(root, "GET", "first/a.txt", "", 403)
	h.owner = "learner"

	h.manage("DELETE", "fed/v1/buckets/first", "", 409)
	h.manage("DELETE", "isk01/v2/permissions/1", "", 204)
	h.data(reader, "GET", "first/a.txt", "", 403)
	h.data(root, "PUT", "first", "", 501) // CreateBucket is not in the documented list
	h.data(root, "PUT", "first/a.txt", "x", 501, "x-amz-server-side-encryption: AES256")

	// A failure of the store is no unknown key.
	if _, err := h.db.Exec("DROP TABLE sakura_os_keys"); err != nil {
		t.Fatal(err)
	}
	h.data(root, "GET", "first/a.txt", "", 500)
	h.manage("POST", "isk01/v2/account/keys", "", 500)
}

func TestVersionsHideDeleteAndPage(t *testing.T) {
	h := newHarness(t)
	h.manage("POST", "isk01/v2/account", "", 201)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 201)
	root := h.key("isk01/v2/account/keys")
	h.data(root, "PUT", "first/a/1", "null", 200)
	h.data(root, "PUT", "first?versioning", "<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>", 200)
	second := h.data(root, "PUT", "first/a/1", "second", 200).Header().Get("x-amz-version-id")
	h.data(root, "DELETE", "first/a/1", "", 204)
	h.data(root, "GET", "first/a/1", "", 404)
	if old := h.data(root, "GET", "first/a/1?versionId=null", "", 200); old.Body.String() != "null" {
		t.Fatal(old.Body)
	}
	all := h.data(root, "GET", "first?versions=", "", 200).Body.String()
	if strings.Count(all, "<Version>") != 2 || strings.Count(all, "<DeleteMarker>") != 1 || strings.Count(all, "<IsLatest>true") != 1 {
		t.Fatal(all)
	}
	h.manage("DELETE", "fed/v1/buckets/first", "", 409)
	h.data(root, "DELETE", "first/a/1?versionId="+second, "", 204)
	h.data(root, "PUT", "first/a/2", "", 200)
	h.data(root, "PUT", "first/b", "", 200)
	page := h.data(root, "GET", "first?delimiter=%2F&list-type=2&max-keys=1", "", 200).Body.String()
	if !strings.Contains(page, "<Prefix>a/</Prefix>") || !strings.Contains(page, "<IsTruncated>true") || strings.Contains(page, "<Key>") {
		t.Fatal(page)
	}
	_, token, _ := strings.Cut(page, "<NextContinuationToken>")
	token, _, _ = strings.Cut(token, "<")
	for _, rest := range []string{"continuation-token=" + escape(token) + "&delimiter=%2F&list-type=2", "delimiter=%2F&list-type=2&start-after=a%2F1", "delimiter=%2F&marker=a%2F1"} {
		page = h.data(root, "GET", "first?"+rest, "", 200).Body.String()
		if strings.Contains(page, "<Prefix>a/</Prefix>") || !strings.Contains(page, "<Key>b</Key>") || !strings.Contains(page, "<IsTruncated>false") {
			t.Fatal(rest, page)
		}
	}
}

func TestMultipartJoinsOnlyWhatWasUploaded(t *testing.T) {
	h := newHarness(t)
	h.manage("POST", "isk01/v2/account", "", 201)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 201)
	root := h.key("isk01/v2/account/keys")
	_, id, _ := strings.Cut(h.data(root, "POST", "first/big?uploads", "", 200).Body.String(), "<UploadId>")
	id, _, _ = strings.Cut(id, "<")
	part := func(number, body string) string {
		return h.data(root, "PUT", "first/big?partNumber="+number+"&uploadId="+id, body, 200).Header().Get("ETag")
	}
	large, last := part("1", strings.Repeat("x", minPartBytes)), part("2", "end")
	complete := func(status int, parts ...string) string {
		body := "<CompleteMultipartUpload>"
		for i, etag := range parts {
			body += "<Part><PartNumber>" + string(rune('1'+i)) + "</PartNumber><ETag>" + etag + "</ETag></Part>"
		}
		return h.data(root, "POST", "first/big?uploadId="+id, body+"</CompleteMultipartUpload>", status).Body.String()
	}
	complete(400, last, large) // each tag names the other part
	h.manage("DELETE", "fed/v1/buckets/first", "", 409)
	if out := complete(200, large, last); !strings.Contains(out, "-2&#34;</ETag>") {
		t.Fatal(out)
	}
	if got := h.data(root, "GET", "first/big", "", 206, "Range: bytes=-4").Body.String(); got != "xend" {
		t.Fatal(got)
	}
	complete(404, large, last)
	h.data(root, "DELETE", "first/big", "", 204)
	h.manage("DELETE", "fed/v1/buckets/first", "", 204)
}

// A key that may only write opens nothing that is saved, by no way.
func TestTheRightToWriteOpensNoObject(t *testing.T) {
	h, root := newBucket(t)
	h.manage("POST", "isk01/v2/permissions", `{"display_name":"writer","bucket_controls":[{"bucket_name":"first","can_read":false,"can_write":true}]}`, 201)
	writer := h.key("isk01/v2/permissions/1/keys")
	old := h.data(root, "PUT", "first/a", "secret", 200).Header().Get("x-amz-version-id")
	h.data(writer, "PUT", "first/a?acl", "", 403, "x-amz-acl: public-read")
	h.data(writer, "PUT", "first/b", "", 403, "x-amz-copy-source: first/a", "x-amz-acl: public-read")
	h.data(writer, "PUT", "first/a", "mine", 200, "x-amz-acl: public-read")
	h.data([2]string{}, "GET", "first/a", "", 200)
	h.data([2]string{}, "GET", "first/a?versionId="+old, "", 403)
	h.manage("PUT", "isk01/v2/permissions/1", `{"display_name":"both","bucket_controls":[{"bucket_name":"first","can_read":true,"can_write":true}]}`, 200)
	h.data(writer, "PUT", "first/a?acl", "", 200, "x-amz-acl: private")
}

func TestPagesGoOnAfterTheirItemsAreDeleted(t *testing.T) {
	h, root := newBucket(t)
	for range 5 {
		h.data(root, "PUT", "first/k", "", 200)
		h.data(root, "POST", "first/k?uploads", "", 200)
	}
	for _, list := range []struct{ page, marker, id, remove string }{
		{"first?versions&max-keys=2", "version-id-marker", "VersionId", ""},
		{"first?versions&max-keys=2", "version-id-marker", "VersionId", "first/k?versionId="},
		{"first?uploads&max-uploads=2", "upload-id-marker", "UploadId", ""},
		{"first?uploads&max-uploads=2", "upload-id-marker", "UploadId", "first/k?uploadId="},
	} {
		seen, mark := 0, ""
		for next := list.page; seen <= 5; {
			page := h.data(root, "GET", next, "", 200).Body.String()
			for _, item := range strings.Split(page, "<"+list.id+">")[1:] {
				if id, _, _ := strings.Cut(item, "<"); list.remove != "" {
					h.data(root, "DELETE", list.remove+id, "", 204)
				}
				seen++
			}
			_, mark, _ = strings.Cut(page, "<Next"+list.id+"Marker>")
			if mark, _, _ = strings.Cut(mark, "<"); mark == "" {
				break
			}
			next = list.page + "&key-marker=k&" + list.marker + "=" + mark
		}
		if seen != 5 {
			t.Fatalf("%+v: %d of 5 items were listed", list, seen)
		}
	}
	h.data(root, "GET", "first?versions&key-marker=k&version-id-marker="+strings.Repeat("A", 26), "", 400)
	h.data(root, "GET", "first?uploads&upload-id-marker=ignored", "", 200)
}

func TestOnlyDocumentedNamesReachTheStore(t *testing.T) {
	h, root := newBucket(t)
	h.data(root, "PUT", "first/a", "hello", 200, "Content-Encoding: gzip,aws-chunked", "x-amz-user-agent: aws-sdk-js/3")
	long := strings.Repeat("k", objectkey.MaxBytes+1)
	h.data(root, "PUT", "first/"+long, "", 400)
	h.data(root, "PUT", "first/%FF", "", 400)
	h.data(root, "PUT", "first/a%01b", "", 400)
	h.data(root, "PUT", "first/b", "", 400, "x-amz-copy-source: first/"+long)
	for _, item := range []string{"<Key>" + long + "</Key>", "<Key></Key>", "<Key>a</Key><VersionId></VersionId>", "<Key>a</Key><VersionId>*</VersionId>"} {
		h.data(root, "POST", "first?delete", "<Delete><Object><Key>a</Key></Object><Object>"+item+"</Object></Delete>", 400)
	}
	h.data(root, "POST", "first?delete", "<Delete><Object><Key>a</Key></Object></Delete><x/>", 400)
	h.data(root, "GET", "first/a?versionId=%2A", "", 400)
	h.data(root, "GET", "first/a?versionId=", "", 400)
	got := h.data(root, "GET", "first/a", "", 200, "Range: bytes=0-1", `If-Range: "another"`)
	if got.Body.String() != "hello" || got.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("%s %v", got.Body, got.Header())
	}
	h.data(root, "GET", "first/a", "", 206, "Range: bytes=0-1", "If-Range: "+got.Header().Get("ETag"))
}

// What the JavaScript SDK adds to a presigned URL says nothing more than this.
func TestPresignedURLsOfTheJavaScriptSDK(t *testing.T) {
	for _, c := range []struct {
		query     string
		presigned bool
		known     bool
	}{
		{"X-Amz-Content-Sha256=UNSIGNED-PAYLOAD&x-amz-checksum-mode=ENABLED&x-id=GetObject", true, true},
		{"X-Amz-Content-Sha256=" + digest(nil), true, false},
		{"X-Amz-Content-Sha256=UNSIGNED-PAYLOAD", false, false},
	} {
		r := httptest.NewRequest("GET", "/first/a?"+c.query, nil)
		key, _ := objectkey.Parse("a")
		q := &request{Request: r, query: r.URL.Query(), name: "first", key: key, sig: signature{presigned: c.presigned}}
		if _, err := q.find(); (err == nil) != c.known {
			t.Fatalf("%+v: %v", c, err)
		}
	}
}

func TestEveryRowAndEveryHeldByteCounts(t *testing.T) {
	h := newHarness(t)
	h.manage("POST", "isk01/v2/account", "", 201)
	h.manage("PUT", "fed/v1/buckets/first", `{"cluster_id":"isk01"}`, 201)
	root := h.key("isk01/v2/account/keys")
	h.data(root, "PUT", "first/a", "hello", 200)
	_, id, _ := strings.Cut(h.data(root, "POST", "first/m?uploads", "", 200).Body.String(), "<UploadId>")
	id, _, _ = strings.Cut(id, "<")
	h.held.Store(maxHeldBytes - 4)
	h.data(root, "GET", "first/a", "", 503)
	h.data(root, "PUT", "first/b", "hello", 503)
	h.data(root, "GET", "first/a", "", 206, "Range: bytes=0-1")
	h.data(root, "HEAD", "first/a", "", 200)
	if left := h.held.Load(); left != maxHeldBytes-4 {
		t.Fatalf("%d bytes are still held", left-maxHeldBytes+4)
	}
	h.held.Store(0)

	fill := func(statement string) {
		t.Helper()
		if _, err := h.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	// A state over a limit takes no more, but whatever adds nothing.
	fill("UPDATE sakura_os_objects SET headers=json_object('Cache-Control',printf('%.*c'," + strconv.Itoa(maxStoredBytes) + ",'x')),weight=size+octet_length(name)+octet_length(tags)+" + strconv.Itoa(maxStoredBytes+len(`{"Cache-Control":""}`)))
	h.data(root, "PUT", "first/b", "", 403)
	h.data(root, "PUT", "first/a?acl", "", 200, "x-amz-acl: private")
	h.data(root, "PUT", "first/a", "hello", 200)
	fill("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<" + strconv.Itoa(maxObjects-1) + ") INSERT INTO sakura_os_parts SELECT upload.id,i,'',0,'',x'' FROM n,(SELECT id FROM sakura_os_uploads) upload")
	h.data(root, "PUT", "first/m?partNumber="+strconv.Itoa(maxPartNumber)+"&uploadId="+id, "", 403)
	h.data(root, "PUT", "first/m?partNumber=1&uploadId="+id, "again", 200)
	h.data(root, "DELETE", "first/a", "", 204)
	h.data(root, "PUT", "first/a", "", 403)
}

// The example of https://docs.aws.amazon.com/AmazonS3/latest/API/sigv4-streaming.html
func TestChunksFollowTheDocumentedSignature(t *testing.T) {
	sig := signature{payload: signedChunks, stamp: "20130524T000000Z", scope: "20130524/us-east-1/s3/aws4_request", value: "4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9"}
	sig.signingKey = []byte("AWS4wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	for part := range strings.SplitSeq(sig.scope, "/") {
		sig.signingKey = mac(sig.signingKey, part)
	}
	body := "10000;chunk-signature=ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648\r\n" + strings.Repeat("a", 65536) +
		"\r\n400;chunk-signature=0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497\r\n" + strings.Repeat("a", 1024) +
		"\r\n0;chunk-signature=b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9\r\n\r\n"
	if data, err := sig.readChunks(strings.NewReader(body), 66560); err != nil || string(data) != strings.Repeat("a", 66560) {
		t.Fatalf("%d bytes, %v", len(data), err)
	}
	for _, changed := range []string{strings.Replace(body, "aa\r\n0;", "ab\r\n0;", 1), strings.Replace(body, "400;", "ffffff;", 1), body[:66000], body + "x"} {
		if _, err := sig.readChunks(strings.NewReader(changed), 66560); err == nil {
			t.Fatal("a changed stream was accepted")
		}
	}
}
