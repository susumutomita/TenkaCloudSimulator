package files

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	root = "/acct/docs"
	id1  = "11111111-1111-4111-8111-111111111111"
	id2  = "22222222-2222-4222-8222-222222222222"
)

type host struct {
	*datatest.Host
	t *testing.T
}

func newHost(t *testing.T) host {
	t.Helper()
	h := host{datatest.New(t, "", func(db *sql.DB, cfg dataplane.Config) (http.Handler, error) {
		return New(db, Config{Config: cfg, Account: "acct", Environment: "local"})
	}), t}
	h.want("PUT "+root+"?restype=share", "", 201)
	return h
}

// want sends a request in the newest version, and checks the status and, in a
// failed one, the code.
func (h host) want(request, body string, status int, headers ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	code := ""
	if status >= 400 && len(headers) > 0 && !strings.Contains(headers[len(headers)-1], ": ") {
		code, headers = headers[len(headers)-1], headers[:len(headers)-1]
	}
	w := h.Call(request, body, append([]string{"x-ms-version: " + APIVersion}, headers...)...)
	datatest.Check(h.t, request, w, status)
	if got := w.Header().Get("x-ms-error-code"); code != "" && got != code {
		h.t.Fatalf("%s: %s, want %s", request, got, code)
	}
	return w
}

func (h host) create(path, content string, headers ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.want("PUT "+root+path, content, 201, append([]string{"x-ms-type: file", fmt.Sprintf("x-ms-content-length: %d", len(content))}, headers...)...)
}

func (h host) read(path, want string) {
	h.t.Helper()
	if w := h.want("GET "+root+path, "", 200); w.Body.String() != want {
		h.t.Fatalf("%s: %.80q, want %.80q", path, w.Body.String(), want)
	}
}

func (h host) count(table string) (n int) {
	h.t.Helper()
	if err := h.DB().QueryRow("SELECT count(*) FROM azure_files_" + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func head(t *testing.T, w *httptest.ResponseRecorder, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if got := w.Header().Get(name); got != value {
			t.Fatalf("%s: %q, want %q", name, got, value)
		}
	}
}

func TestTheAccountBelongsToTheOwner(t *testing.T) {
	h := newHost(t)
	h.want("GET /acct/?comp=list", "", 200)
	h.want("GET /other/?comp=list", "", 404, "ResourceNotFound")
	datatest.Check(t, "no version", h.Call("GET /acct/?comp=list", ""), 400, "InvalidHeaderValue")
	datatest.Check(t, "an old version", h.Call("GET /acct/?comp=list", "", "x-ms-version: 2021-12-02"), 400)
	for _, c := range []struct {
		request, code string
		status        int
	}{
		{"GET /acct/?comp=list&other=1", "UnsupportedQueryParameter", 400},
		{"GET /acct/?comp=list&prefix=a&prefix=b", "UnsupportedQueryParameter", 400},
		{"GET /acct/?comp=list&timeout=0", "InvalidQueryParameterValue", 400},
		{"GET /acct/?comp=list&include=snapshots", "NotImplemented", 501},
		{"GET /acct/?restype=service&comp=properties", "NotImplemented", 501},
		{"GET " + root, "NotImplemented", 501},
		{"GET " + root + "?restype=share&comp=acl", "NotImplemented", 501},
		{"GET " + root + "?restype=share&sharesnapshot=x", "NotImplemented", 501},
		{"PUT " + root + "/f?comp=copy&copyid=1", "NotImplemented", 501},
		{"DELETE " + root + "?restype=share&comp=stats", "UnsupportedHttpVerb", 405},
		{"PUT /acct/Upper?restype=share", "InvalidResourceName", 400},
		{"PUT /acct/a--b?restype=share", "InvalidResourceName", 400},
		{"PUT /acct/ab?restype=share", "InvalidResourceName", 400},
	} {
		h.want(c.request, "", c.status, c.code)
	}
	h.want("GET "+root+"?restype=share", "", 400, "If-Match: *", "UnsupportedHeader")
	h.want("DELETE "+root+"?restype=share", "", 501, "x-ms-delete-snapshots: include", "NotImplemented")
	h.want("GET "+root+"?restype=share", "body", 400, "InvalidInput")
	h.Subject = "someone"
	h.want("GET /other/?comp=list", "", 403, "AuthorizationFailure")
	h.Subject = ""
	h.want("GET /acct/?comp=list", "", 401, "NoAuthenticationInformation")
}

func TestShares(t *testing.T) {
	h := newHost(t)
	h.want("PUT "+root+"?restype=share", "", 409, "ShareAlreadyExists")
	h.want("PUT /acct/nfs?restype=share", "", 501, "x-ms-enabled-protocols: NFS", "NotImplemented")
	h.want("PUT /acct/data?restype=share", "", 201, "x-ms-share-quota: 1", "x-ms-access-tier: hot", "x-ms-meta-Team: a<b")
	first := h.want("GET /acct/data?restype=share", "", 200)
	head(t, first, map[string]string{"x-ms-share-quota": "1", "x-ms-access-tier": "Hot", "x-ms-meta-team": "a<b", "x-ms-enabled-protocols": "SMB"})
	second := h.want("PUT /acct/data?restype=share&comp=properties", "", 200, "x-ms-share-quota: 2")
	if first.Header().Get("ETag") == second.Header().Get("ETag") {
		t.Fatal("a change keeps the entity tag")
	}
	head(t, h.want("HEAD /acct/data?restype=share", "", 200), map[string]string{"x-ms-share-quota": "2", "x-ms-access-tier": "Hot", "x-ms-meta-team": "a<b"})
	h.want("PUT /acct/data?restype=share&comp=properties", "", 400, "x-ms-share-quota: 0", "InvalidHeaderValue")
	h.want("PUT /acct/data?restype=share&comp=properties", "", 400, "x-ms-access-tier: Premium", "InvalidHeaderValue")
	h.want("PUT /acct/data?restype=share&comp=metadata", "", 200, "x-ms-meta-a: 1", "x-ms-meta-b: 2")
	h.want("PUT /acct/data?restype=share&comp=metadata", "", 400, "x-ms-meta-a-b: 1", "InvalidMetadata")
	h.want("PUT /acct/data?restype=share&comp=metadata", "", 400, "x-ms-meta-a: "+strings.Repeat("x", maxMetadata), "MetadataTooLarge")

	w := h.want("GET /acct/?comp=list&include=metadata&maxresults=1", "", 200)
	datatest.Check(t, "first page", w, 200, `ServiceEndpoint="http://example.com/acct/"`, "<MaxResults>1</MaxResults>", "<Name>data</Name>", "<Quota>2</Quota>", "<Metadata><a>1</a><b>2</b></Metadata>", "<NextMarker>")
	_, rest, _ := strings.Cut(w.Body.String(), "<NextMarker>")
	next, _, _ := strings.Cut(rest, "<")
	w = h.want("GET /acct/?comp=list&maxresults=1&marker="+next, "", 200)
	datatest.Check(t, "second page", w, 200, "<Name>docs</Name>", "<NextMarker></NextMarker>")
	if w := h.want("GET /acct/?comp=list&prefix=do", "", 200); strings.Contains(w.Body.String(), "data") {
		t.Fatal(w.Body)
	}
	h.want("GET /acct/?comp=list&maxresults=0", "", 400, "OutOfRangeQueryParameterValue")
	h.want("GET /acct/?comp=list&marker=!", "", 400, "InvalidQueryParameterValue")

	// The quota limits the sum of the sizes, and an empty file always fits.
	h.want("PUT /acct/data?restype=share&comp=properties", "", 200, "x-ms-share-quota: 1")
	h.want("PUT /acct/data/one", "", 201, "x-ms-type: file", "x-ms-content-length: 1073741823")
	datatest.Check(t, "statistics", h.want("GET /acct/data?restype=share&comp=stats", "", 200), 200, "<ShareUsageBytes>1073741823</ShareUsageBytes>")
	h.want("PUT /acct/data/two", "", 403, "x-ms-type: file", "x-ms-content-length: 2", "ShareSizeLimitReached")
	h.want("PUT /acct/data/two", "", 201, "x-ms-type: file", "x-ms-content-length: 0")
	h.want("PUT /acct/data/two?comp=properties", "", 200, "x-ms-content-length: 1")
	h.want("PUT /acct/data/two?comp=properties", "", 403, "x-ms-content-length: 2", "ShareSizeLimitReached")
	h.want("PUT /acct/data/three", "", 400, "x-ms-type: file", "x-ms-content-length: 1073741825", "OutOfRangeInput")

	h.create("/file", "content")
	h.want("DELETE "+root+"?restype=share", "", 202)
	h.want("DELETE /acct/data?restype=share", "", 202)
	h.want("GET "+root+"?restype=share", "", 404, "ShareNotFound")
	h.want("GET "+root+"/file", "", 404, "ShareNotFound")
	if n := h.count("entries") + h.count("blocks"); n != 0 {
		t.Fatalf("%d rows are left", n)
	}
}

func TestDirectoriesAndNames(t *testing.T) {
	h := newHost(t)
	dir := func(path string) string { return root + path + "?restype=directory" }
	h.want("PUT "+dir("/A"), "", 201, "x-ms-meta-k: v")
	h.want("PUT "+dir("/a"), "", 409, "ResourceAlreadyExists")
	h.want("PUT "+dir("/x/y"), "", 404, "ParentNotFound")
	h.want("PUT "+dir("/A/B../"), "", 201)
	h.want("PUT "+dir("/A/B.."), "", 201, "x-ms-allow-trailing-dot: true")
	h.create("/a/b/Ä.txt", "text")
	h.read("/A/B/ä.txt", "text")
	h.want("GET "+root+"/A/B", "", 409, "ResourceTypeMismatch")
	h.want("GET "+dir("/A/B/ä.txt"), "", 409, "ResourceTypeMismatch")
	h.want("PUT "+dir("/A/B/ä.txt"), "", 409, "ResourceTypeMismatch")
	h.want("PUT "+root+"/A", "", 409, "x-ms-type: file", "x-ms-content-length: 0", "ResourceTypeMismatch")
	h.want("GET "+root+"/A/B/ä.txt/below", "", 404, "ParentNotFound")
	for _, name := range []string{"a%7Cb", "nul", "Com1", "x%01", "a//b", "..%2Fb", strings.Repeat("x", 256), "%FF"} {
		if w := h.want("PUT "+dir("/"+name), "", 400); !strings.HasPrefix(w.Header().Get("x-ms-error-code"), "Invalid") {
			t.Fatal(name, w.Body)
		}
	}
	h.want("PUT "+dir("/"+strings.Repeat("é", 255)), "", 201)
	h.want("PUT "+dir(strings.Repeat("/x", 251)), "", 400, "InvalidFileOrDirectoryPathName")

	w := h.want("GET "+dir("/A"), "", 200)
	head(t, w, map[string]string{"x-ms-meta-k": "v", "x-ms-file-attributes": "Directory"})
	h.want("PUT "+dir("/A")+"&comp=properties", "", 200, "x-ms-file-attributes: Hidden | archive", "x-ms-file-creation-time: 1999-12-31T23:59:59.1234567Z", "x-ms-file-permission: preserve")
	h.want("PUT "+dir("/A")+"&comp=metadata", "", 200)
	head(t, h.want("GET "+dir("/A"), "", 200), map[string]string{"x-ms-meta-k": "", "x-ms-file-attributes": "Hidden|Directory|Archive",
		"x-ms-file-creation-time": "1999-12-31T23:59:59.1234567Z", "x-ms-file-last-write-time": w.Header().Get("x-ms-file-last-write-time")})
	h.want("PUT "+dir("/A")+"&comp=properties", "", 400, "x-ms-file-attributes: Temporary", "InvalidHeaderValue")
	h.want("PUT "+dir("/A")+"&comp=properties", "", 400, "x-ms-file-creation-time: yesterday", "InvalidHeaderValue")
	h.want("PUT "+dir("/A")+"&comp=properties", "", 501, "x-ms-file-permission: O:BA", "FileInvalidPermission")
	h.want("PUT "+dir("/A")+"&comp=properties", "", 501, "x-ms-file-permission-key: 1", "NotImplemented")

	h.want("DELETE "+dir("/A"), "", 409, "DirectoryNotEmpty")
	h.want("DELETE "+dir("/A/B"), "", 409, "DirectoryNotEmpty")
	h.want("DELETE "+root+"/A/B/Ä.TXT", "", 202)
	h.want("DELETE "+dir("/A/B"), "", 202)
	h.want("DELETE "+dir("/A/B"), "", 404, "ResourceNotFound")
	h.want("DELETE "+dir(""), "", 400, "InvalidInput")
	head(t, h.want("GET "+dir(""), "", 200), map[string]string{"x-ms-file-parent-id": "0"})
}

func TestListsHavePages(t *testing.T) {
	h := newHost(t)
	for _, name := range []string{"b2", "B1", "a", "c&d"} {
		h.create("/"+name, name)
	}
	h.want("PUT "+root+"/b3?restype=directory", "", 201)
	walk := func(query string) string {
		t.Helper()
		names, next := []string{}, ""
		for {
			w := h.want("GET "+root+"?restype=directory&comp=list"+query+"&marker="+next, "", 200)
			parts := strings.Split(w.Body.String(), "<Name>")
			for _, part := range parts[1:] {
				name, _, _ := strings.Cut(part, "<")
				names = append(names, name)
			}
			_, rest, _ := strings.Cut(w.Body.String(), "<NextMarker>")
			if next, _, _ = strings.Cut(rest, "<"); next == "" {
				return strings.Join(names, " ")
			}
		}
	}
	for query, want := range map[string]string{"": "a B1 b2 b3 c&amp;d", "&maxresults=2": "a B1 b2 b3 c&amp;d", "&prefix=B": "B1 b2 b3", "&prefix=b&maxresults=1": "B1 b2 b3", "&prefix=z": ""} {
		if got := walk(query); got != want {
			t.Errorf("%s: %s, want %s", query, got, want)
		}
	}
	w := h.want("GET "+root+"?restype=directory&comp=list&prefix=b2&include=Timestamps,etag,Attributes", "", 200, "x-ms-file-extended-info: true")
	datatest.Check(t, "a file", w, 200, `ShareName="docs" DirectoryPath=""`, "<Entries><File><FileId>", "<Name>b2</Name><Properties><Content-Length>2</Content-Length><CreationTime>2027-", "<Etag>&#34;0x", "<Attributes>Archive</Attributes></File></Entries>")
	datatest.Check(t, "a directory", h.want("GET "+root+"?restype=directory&comp=list&prefix=b3", "", 200), 200, "<Directory><FileId>", "<Name>b3</Name><Properties></Properties></Directory>")
	h.want("GET "+root+"?restype=directory&comp=list&include=PermissionKey", "", 501, "FileInvalidPermission")
}

// The content of a file is what was written, zeros elsewhere, and the ranges
// are those of Azure, in pages of 512 bytes.
func TestRanges(t *testing.T) {
	h := newHost(t)
	const size = 3*blockBytes + 100
	model := make([]byte, size)
	h.want("PUT "+root+"/f", "", 201, "x-ms-type: file", fmt.Sprintf("x-ms-content-length: %d", size))
	ranges := func(query string, want ...string) {
		t.Helper()
		w := h.want("GET "+root+"/f?comp=rangelist"+query, "", 200)
		if got := strings.NewReplacer("<Range><Start>", "", "</Start><End>", "-", "</End></Range>", " ").Replace(w.Body.String()[strings.Index(w.Body.String(), "<Ranges>")+8:]); strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(got, "</Ranges>")), " ") != strings.Join(want, " ") {
			t.Fatalf("%s: %s, want %v", query, got, want)
		}
	}
	put := func(first int, data string) {
		t.Helper()
		copy(model[first:], data)
		w := h.want("PUT "+root+"/f?comp=range", data, 201, "x-ms-write: update", fmt.Sprintf("x-ms-range: bytes=%d-%d", first, first+len(data)-1), "Content-MD5: "+checksum([]byte(data)))
		head(t, w, map[string]string{"Content-MD5": checksum([]byte(data))})
	}
	erase := func(first, last int) {
		t.Helper()
		clear(model[first : last+1])
		h.want("PUT "+root+"/f?comp=range", "", 201, "x-ms-write: clear", fmt.Sprintf("Range: bytes=%d-%d", first, last))
	}
	same := func() {
		t.Helper()
		h.read("/f", string(model))
	}
	ranges("")
	put(10, "hello")
	ranges("", "0-511")
	put(blockBytes-1, strings.Repeat("x", blockBytes+2))
	ranges("", "0-511", fmt.Sprintf("%d-%d", blockBytes-512, 2*blockBytes+511))
	put(size-1, "e")
	ranges("&maxresults=5", "0-511", fmt.Sprintf("%d-%d", blockBytes-512, 2*blockBytes+511), fmt.Sprintf("%d-%d", 3*blockBytes, size-1))
	ranges("&maxresults=1", "0-511", fmt.Sprintf("<NextMarker>%d</NextMarker>", blockBytes-512))
	ranges(fmt.Sprintf("&maxresults=1&marker=%d", blockBytes-512), fmt.Sprintf("%d-%d", blockBytes-512, 2*blockBytes+511), fmt.Sprintf("<NextMarker>%d</NextMarker>", 3*blockBytes))
	h.want(fmt.Sprintf("GET %s/f?comp=rangelist&marker=%d", root, size), "", 400, "InvalidQueryParameterValue")
	datatest.Check(t, "an older version", h.Call("GET "+root+"/f?comp=rangelist&maxresults=1", "", "x-ms-version: 2026-06-06"), 400)
	datatest.Check(t, "a part", h.want("GET "+root+"/f?comp=rangelist", "", 200, "x-ms-range: bytes=100-4000"), 200, "<Start>100</Start><End>511</End>", "<Start>3584</Start><End>4000</End>")
	same()

	// The example of the official reference: the rest of a page gets zeros.
	erase(blockBytes+768, blockBytes+2304)
	ranges("", "0-511", fmt.Sprintf("%d-%d", blockBytes-512, blockBytes+1023), fmt.Sprintf("%d-%d", blockBytes+2048, 2*blockBytes+511), fmt.Sprintf("%d-%d", 3*blockBytes, size-1))
	same()
	put(300, "again")
	erase(301, 302)
	same()
	erase(0, 2*blockBytes+511)
	ranges("", fmt.Sprintf("%d-%d", 3*blockBytes, size-1))
	same()

	h.want("PUT "+root+"/f?comp=range", "ab", 400, "x-ms-write: update", "x-ms-range: bytes=0-2", "InvalidHeaderValue")
	h.want("PUT "+root+"/f?comp=range", "ab", 416, "x-ms-write: update", fmt.Sprintf("x-ms-range: bytes=%d-%d", size-1, size), "InvalidRange")
	h.want("PUT "+root+"/f?comp=range", "ab", 400, "x-ms-write: update", "MissingRequiredHeader")
	h.want("PUT "+root+"/f?comp=range", "ab", 400, "x-ms-write: update", "x-ms-range: bytes=0-1", "Content-MD5: AAAA", "Md5Mismatch")
	h.want("PUT "+root+"/f?comp=range", "ab", 400, "x-ms-write: clear", "x-ms-range: bytes=0-1", "InvalidHeaderValue")
	h.want("PUT "+root+"/f?comp=range", "ab", 400, "x-ms-write: other", "x-ms-range: bytes=0-1", "InvalidHeaderValue")
	h.want("PUT "+root+"/f?comp=range", strings.Repeat("x", maxRange+1), 413, "x-ms-write: update", "RequestBodyTooLarge")
	h.want("PUT "+root+"/none?comp=range", "a", 404, "x-ms-write: update", "x-ms-range: bytes=0-0", "ResourceNotFound")

	// A file that shrinks and grows again has zeros where its content was.
	put(0, strings.Repeat("y", 2000))
	h.want("PUT "+root+"/f?comp=properties", "", 200, "x-ms-content-length: 700")
	h.want("PUT "+root+"/f?comp=properties", "", 200, fmt.Sprintf("x-ms-content-length: %d", size))
	clear(model[700:])
	same()
	ranges("", "0-1023")
	h.want("PUT "+root+"/f?comp=properties", "", 200, "x-ms-content-length: 512")
	h.want("PUT "+root+"/f?comp=properties", "", 200, "x-ms-content-length: 0")
	if n := h.count("blocks"); n != 0 {
		t.Fatalf("%d blocks are left", n)
	}
}

func TestDownload(t *testing.T) {
	h := newHost(t)
	text := strings.Repeat("0123456789", 500)
	h.create("/f", text, "x-ms-content-type: text/html", "Content-Language: en", "x-ms-content-md5: AAAA", "x-ms-content-disposition: inline", "x-ms-meta-a: b", "x-ms-file-attributes: Hidden")
	w := h.want("GET "+root+"/f", "", 200)
	head(t, w, map[string]string{"Content-Type": "text/html", "Content-Language": "en", "Content-MD5": "AAAA", "Content-Disposition": "inline", "x-ms-meta-a": "b", "Content-Length": "5000",
		"x-ms-file-attributes": "Hidden|Archive", "Content-Security-Policy": "sandbox; default-src 'none'", "x-ms-type": "File", "x-ms-lease-state": "available"})
	w = h.want("GET "+root+"/f", "", 206, "Range: bytes=1-2", "x-ms-range: bytes=4095-4097", "x-ms-range-get-content-md5: true")
	if w.Body.String() != text[4095:4098] {
		t.Fatal(w.Body)
	}
	head(t, w, map[string]string{"Content-Range": "bytes 4095-4097/5000", "Content-MD5": checksum([]byte(text[4095:4098])), "x-ms-content-md5": "AAAA", "Content-Length": "3"})
	w = h.want("GET "+root+"/f", "", 206, "Range: bytes=4990-9999")
	head(t, w, map[string]string{"Content-Range": "bytes 4990-4999/5000", "Content-MD5": ""})
	h.want("GET "+root+"/f", "", 416, "Range: bytes=5000-", "InvalidRange")
	h.want("GET "+root+"/f", "", 400, "Range: bytes=-5", "InvalidHeaderValue")
	h.want("GET "+root+"/f", "", 400, "x-ms-range-get-content-md5: true", "InvalidHeaderValue")
	h.want("GET "+root+"/f", "", 501, "x-ms-structured-body: XSM/1.0; properties=crc64", "NotImplemented")
	w = h.want("HEAD "+root+"/f", "", 200)
	head(t, w, map[string]string{"Content-Length": "5000", "Content-MD5": "AAAA"})
	if w.Body.Len() != 0 {
		t.Fatal(w.Body)
	}

	// One of the content headers clears the others, and a request without them none.
	h.want("PUT "+root+"/f?comp=properties", "", 200, "x-ms-file-attributes: ReadOnly")
	head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"Content-Type": "text/html", "Content-Language": "en"})
	h.want("PUT "+root+"/f?comp=range", "a", 409, "x-ms-write: update", "x-ms-range: bytes=0-0", "ReadOnlyAttribute")
	h.want("PUT "+root+"/f?comp=properties", "", 409, "x-ms-content-length: 1", "ReadOnlyAttribute")
	h.want("DELETE "+root+"/f", "", 409, "ReadOnlyAttribute")
	h.want("PUT "+root+"/f", "", 409, "x-ms-type: file", "x-ms-content-length: 0", "ReadOnlyAttribute")
	h.want("PUT "+root+"/f?comp=properties", "", 200, "x-ms-content-language: de", "x-ms-file-attributes: None")
	head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"Content-Type": "application/octet-stream", "Content-Language": "de", "Content-MD5": "", "x-ms-file-attributes": "None"})

	// A change of the file while it is read must not mix two contents.
	var id, tick int64
	if err := h.DB().QueryRow("SELECT id,tick FROM azure_files_entries WHERE name='f'").Scan(&id, &tick); err != nil {
		t.Fatal(err)
	}
	reader := &Handler{db: h.DB()}
	if err := reader.send(t.Context(), &bytes.Buffer{}, &content{id, tick, 0, 10}); err != nil {
		t.Fatal(err)
	}
	h.want("PUT "+root+"/f?comp=range", "a", 201, "x-ms-write: update", "x-ms-range: bytes=0-0")
	if err := reader.send(t.Context(), &bytes.Buffer{}, &content{id, tick, 0, 10}); err != errChanged {
		t.Fatal(err)
	}
}

func TestCreateFile(t *testing.T) {
	h := newHost(t)
	file := func(more ...string) []string { return append([]string{"x-ms-type: file"}, more...) }
	h.want("PUT "+root+"/f", "", 400, "x-ms-content-length: 0", "InvalidHeaderValue")
	h.want("PUT "+root+"/f", "", 400, file("MissingRequiredHeader")...)
	h.want("PUT "+root+"/f", "abc", 400, file("x-ms-content-length: 2", "InvalidHeaderValue")...)
	h.want("PUT "+root+"/f", "abc", 400, file("x-ms-content-length: 3", "Content-MD5: AAAA", "Md5Mismatch")...)
	h.want("PUT "+root+"/f", "", 501, file("x-ms-content-length: 3", "x-ms-mode: 0644", "NotImplemented")...)
	datatest.Check(t, "content in an old version", h.Call("PUT "+root+"/f", "abc", file("x-ms-content-length: 3", "x-ms-version: 2025-11-05")...), 400)
	w := h.Call("PUT "+root+"/f", "", file("x-ms-content-length: 3", "x-ms-version: 2025-11-05")...)
	datatest.Check(t, "an old version", w, 201)
	head(t, w, map[string]string{"x-ms-file-attributes": "None", "x-ms-version": "2025-11-05"})
	w = h.want("PUT "+root+"/f", "abc", 201, file("x-ms-content-length: 5", "x-ms-file-property-semantics: Restore")...)
	head(t, w, map[string]string{"x-ms-file-attributes": "None", "Content-MD5": checksum([]byte("abc"))})
	h.read("/f", "abc\x00\x00")
	h.create("/f", "new")
	h.read("/f", "new")
	h.want("PUT "+root+"/f?comp=metadata", "", 200, "x-ms-meta-a: 1")
	h.want("PUT "+root+"/f?comp=range", "N", 201, "x-ms-write: update", "x-ms-range: bytes=0-0", "x-ms-file-last-write-time: preserve")
	head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"x-ms-meta-a": "1"})
}

func TestTimes(t *testing.T) {
	h := newHost(t)
	at := func(moment time.Time) string { return iso(ticks(moment)) }
	start := h.Now
	h.create("/f", "abc", "x-ms-file-creation-time: 1601-01-01T00:00:00Z")
	check := func(created, written, changed string) {
		t.Helper()
		head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"x-ms-file-creation-time": created, "x-ms-file-last-write-time": written, "x-ms-file-change-time": changed})
	}
	const oldest = "1601-01-01T00:00:00.0000000Z"
	check(oldest, at(start), at(start))
	step := func(request, body string, status int, headers ...string) {
		t.Helper()
		h.Now = h.Now.Add(time.Second)
		h.want(request, body, status, headers...)
	}
	step("PUT "+root+"/f?comp=range", "x", 201, "x-ms-write: update", "x-ms-range: bytes=0-0", "x-ms-file-last-write-time: preserve")
	check(oldest, at(start), at(h.Now))
	step("PUT "+root+"/f?comp=range", "x", 201, "x-ms-write: update", "x-ms-range: bytes=0-0")
	written := at(h.Now)
	check(oldest, written, written)
	step("PUT "+root+"/f?comp=properties", "", 200, "x-ms-file-last-write-time: preserve")
	check(oldest, written, at(h.Now))
	step("PUT "+root+"/f?comp=properties", "", 200, "x-ms-file-last-write-time: preserve", "x-ms-content-length: 1", "x-ms-file-change-time: 2020-01-02T03:04:05Z")
	check(oldest, at(h.Now), "2020-01-02T03:04:05.0000000Z")
	step("PUT "+root+"/f?comp=metadata", "", 200)
	check(oldest, at(h.Now.Add(-time.Second)), at(h.Now))
}

func TestLeases(t *testing.T) {
	h := newHost(t)
	h.create("/f", "abc")
	lease := func(status int, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		return h.want("PUT "+root+"/f?comp=lease", "", status, headers...)
	}
	const acquire, forever = "x-ms-lease-action: acquire", "x-ms-lease-duration: -1"
	mine, other := "x-ms-lease-id: "+id1, "x-ms-lease-id: "+id2
	write := func(status int, headers ...string) {
		t.Helper()
		h.want("PUT "+root+"/f?comp=range", "x", status, append([]string{"x-ms-write: update", "x-ms-range: bytes=0-0"}, headers...)...)
	}
	lease(400, acquire, "x-ms-lease-duration: 15", "InvalidHeaderValue")
	lease(400, acquire, forever, "x-ms-proposed-lease-id: 1", "InvalidHeaderValue")
	lease(409, "x-ms-lease-action: break", "LeaseNotPresentWithFileLeaseOperation")
	lease(409, "x-ms-lease-action: release", mine, "LeaseNotPresentWithFileLeaseOperation")
	lease(409, "x-ms-lease-action: change", mine, "x-ms-proposed-lease-id: "+id2, "LeaseNotPresentWithFileLeaseOperation")
	lease(400, "x-ms-lease-action: renew", mine, "InvalidHeaderValue")
	write(412, mine, "LeaseNotPresentWithFileOperation")
	before := h.want("HEAD "+root+"/f", "", 200).Header().Get("ETag")
	head(t, lease(201, acquire, forever, "x-ms-proposed-lease-id: {"+strings.ToUpper(id1)+"}"), map[string]string{"x-ms-lease-id": id1, "ETag": before})
	head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"x-ms-lease-state": "leased", "x-ms-lease-status": "locked", "x-ms-lease-duration": "infinite", "ETag": before})
	lease(409, acquire, forever, "LeaseAlreadyPresent")
	lease(201, acquire, forever, "x-ms-proposed-lease-id: "+id1)

	write(412, "LeaseIdMissingWithFileOperation")
	write(412, other, "LeaseIdMismatchWithFileOperation")
	write(201, mine)
	h.want("GET "+root+"/f", "", 200)
	h.want("GET "+root+"/f", "", 412, other, "LeaseIdMismatchWithFileOperation")
	for _, request := range []string{"DELETE " + root + "/f", "PUT " + root + "/f?comp=metadata", "PUT " + root + "/f?comp=properties"} {
		h.want(request, "", 412, "LeaseIdMissingWithFileOperation")
	}
	h.want("PUT "+root+"/f", "", 412, "x-ms-type: file", "x-ms-content-length: 0", "LeaseIdMissingWithFileOperation")
	h.create("/f", "new", mine)
	head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"x-ms-lease-state": "leased"})

	lease(409, "x-ms-lease-action: change", "x-ms-lease-id: 33333333-3333-4333-8333-333333333333", "x-ms-proposed-lease-id: "+id2, "LeaseIdMismatchWithFileLeaseOperation")
	lease(200, "x-ms-lease-action: change", mine, "x-ms-proposed-lease-id: "+id2)
	lease(200, "x-ms-lease-action: change", mine, "x-ms-proposed-lease-id: "+id2)
	lease(409, "x-ms-lease-action: release", mine, "LeaseIdMismatchWithFileLeaseOperation")
	lease(409, "x-ms-lease-action: break", mine, "LeaseIdMismatchWithFileLeaseOperation")
	head(t, lease(202, "x-ms-lease-action: break"), map[string]string{"x-ms-lease-time": "0"})
	head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"x-ms-lease-state": "broken", "x-ms-lease-status": "unlocked"})
	write(412, other, "LeaseLostWithFileOperation")
	write(201)
	head(t, h.want("HEAD "+root+"/f", "", 200), map[string]string{"x-ms-lease-state": "available"})
	id := lease(201, acquire, forever).Header().Get("x-ms-lease-id")
	lease(202, "x-ms-lease-action: break")
	lease(201, acquire, forever, "x-ms-proposed-lease-id: "+id1)
	if id == "" || id == id1 {
		t.Fatal(id)
	}
	lease(200, "x-ms-lease-action: release", mine)
	h.want("DELETE "+root+"/f", "", 202)
	h.want("PUT "+root+"/f", "", 412, "x-ms-type: file", "x-ms-content-length: 0", mine, "LeaseNotPresentWithFileOperation")
}

func TestRename(t *testing.T) {
	h := newHost(t)
	source := func(path string) string { return "x-ms-file-rename-source: http://example.com" + root + path }
	rename := func(path string, status int, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		return h.want("PUT "+root+path+"?comp=rename", "", status, headers...)
	}
	move := func(path string, status int, headers ...string) {
		t.Helper()
		h.want("PUT "+root+path+"?restype=directory&comp=rename", "", status, headers...)
	}
	for _, path := range []string{"/d", "/d/e", "/x"} {
		h.want("PUT "+root+path+"?restype=directory", "", 201)
	}
	id := h.create("/d/e/a b", "one", "x-ms-meta-k: v", "x-ms-content-type: text/plain", "x-ms-content-language: en").Header().Get("x-ms-file-id")
	h.create("/x/other", "two", "x-ms-file-attributes: ReadOnly")

	rename("/x/other", 409, source("/d/e/a%20b"), "ResourceAlreadyExists")
	rename("/x/other", 409, source("/d/e/a%20b"), "x-ms-file-rename-replace-if-exists: true", "ReadOnlyAttribute")
	rename("/x/other", 400, source("/d/e/a%20b"), "x-ms-file-rename-ignore-readonly: true", "InvalidHeaderValue")
	rename("/x", 409, source("/d/e/a%20b"), "x-ms-file-rename-replace-if-exists: true", "ResourceTypeMismatch")
	rename("/none/other", 404, source("/d/e/a%20b"), "ParentNotFound")
	rename("/x/new", 404, source("/d/e/none"), "ResourceNotFound")
	rename("/x/new", 409, source("/d/e"), "ResourceTypeMismatch")
	rename("/x/new", 400, "MissingRequiredHeader")
	rename("/x/new", 400, "x-ms-file-rename-source: http://example.org"+root+"/d/e/a%20b", "InvalidHeaderValue")
	rename("/x/new", 400, "x-ms-file-rename-source: http://example.com/acct2/docs/d/e/a%20b", "InvalidHeaderValue")
	h.want("PUT /acct/more?restype=share", "", 201)
	h.want("PUT /acct/more/new?comp=rename", "", 400, source("/d/e/a%20b"), "RenameAcrossAccountsAndSharesNotSupported")

	w := rename("/x/Other", 200, source("/d/e/a%20b"), "x-ms-file-rename-replace-if-exists: true", "x-ms-file-rename-ignore-readonly: true", "x-ms-content-type: text/html")
	head(t, w, map[string]string{"x-ms-file-id": id})
	h.read("/x/other", "one")
	head(t, h.want("HEAD "+root+"/x/other", "", 200), map[string]string{"x-ms-meta-k": "v", "Content-Type": "text/html", "Content-Language": "en"})
	h.want("GET "+root+"/d/e/a%20b", "", 404, "ResourceNotFound")
	rename("/x/OTHER", 200, source("/x/other?sig=secret"), "x-ms-meta-n: w")
	head(t, h.want("HEAD "+root+"/x/other", "", 200), map[string]string{"x-ms-meta-k": "", "x-ms-meta-n": "w"})
	datatest.Check(t, "the new case", h.want("GET "+root+"/x?restype=directory&comp=list", "", 200), 200, "<Name>OTHER</Name>")

	h.want("PUT "+root+"/x/other?comp=lease", "", 201, "x-ms-lease-action: acquire", "x-ms-lease-duration: -1", "x-ms-proposed-lease-id: "+id1)
	rename("/x/last", 412, source("/x/other"), "LeaseIdMissingWithFileOperation")
	rename("/x/last", 412, source("/x/other"), "x-ms-source-lease-id: "+id1, "x-ms-destination-lease-id: "+id1, "LeaseNotPresentWithFileOperation")
	rename("/x/last", 200, source("/x/other"), "x-ms-source-lease-id: "+id1)
	h.create("/y", "y")
	rename("/x/last", 412, source("/y"), "x-ms-file-rename-replace-if-exists: true", "LeaseIdMissingWithFileOperation")
	rename("/x/last", 200, source("/y"), "x-ms-file-rename-replace-if-exists: true", "x-ms-destination-lease-id: "+id1)

	move("/d/e/f", 409, source("/d"), "RenameCycle")
	move("/D/e/d", 409, source("/d"), "RenameCycle")
	move("/d", 409, source("/x"), "ResourceAlreadyExists")
	move("/d", 400, source("/x"), "x-ms-file-rename-replace-if-exists: true", "RenameDirectoryOperationNotSupported")
	move("/d/e/x", 200, source("/x"))
	h.read("/d/e/x/last", "y")
	move("/D", 200, source("/d"))
	move("/z", 400, source(""), "InvalidInput")
	deep := strings.Repeat("/n", 248)
	for i := 1; i <= 248; i++ {
		h.want("PUT "+root+deep[:2*i]+"?restype=directory", "", 201)
	}
	move(deep+"/d", 400, source("/d"), "InvalidFileOrDirectoryPathName")
	move(deep+"/x", 200, source("/d/e/x"))
}

func TestCopy(t *testing.T) {
	h := newHost(t)
	source := func(path string) string { return "x-ms-copy-source: http://example.com/acct" + path }
	content := strings.Repeat("c", blockBytes+1)
	h.create("/from", content, "x-ms-meta-k: v", "x-ms-content-type: text/plain", "x-ms-file-creation-time: 2001-02-03T04:05:06Z", "x-ms-file-attributes: Hidden")
	h.want("PUT /acct/more?restype=share", "", 201)
	w := h.want("PUT /acct/more/to", "", 202, source("/docs/from?sv=1"), "x-ms-file-creation-time: source", "x-ms-file-attributes: source")
	head(t, w, map[string]string{"x-ms-copy-status": "success"})
	w = h.want("GET /acct/more/to", "", 200)
	head(t, w, map[string]string{"x-ms-meta-k": "v", "Content-Type": "text/plain", "x-ms-file-creation-time": "2001-02-03T04:05:06.0000000Z", "x-ms-file-attributes": "Hidden|Archive",
		"x-ms-copy-status": "success", "x-ms-copy-source": "http://example.com/acct/docs/from", "x-ms-copy-progress": "4097/4097"})
	if w.Body.String() != content {
		t.Fatal("the content changed")
	}
	h.want("PUT /acct/more/to?comp=properties", "", 200)
	head(t, h.want("HEAD /acct/more/to", "", 200), map[string]string{"x-ms-copy-status": ""})

	h.want("PUT "+root+"/from", "", 202, source("/docs/from"), "x-ms-meta-n: w", "x-ms-file-copy-set-archive: true")
	w = h.want("GET "+root+"/from", "", 200)
	head(t, w, map[string]string{"x-ms-meta-k": "", "x-ms-meta-n": "w", "x-ms-file-attributes": "Archive"})
	if w.Body.String() != content {
		t.Fatal("a copy to itself changed the content")
	}
	h.create("/locked", "x", "x-ms-file-attributes: ReadOnly")
	h.want("PUT "+root+"/locked", "", 409, source("/docs/from"), "ReadOnlyAttribute")
	h.want("PUT "+root+"/locked", "", 202, source("/docs/from"), "x-ms-file-copy-ignore-readonly: true")
	h.read("/locked", content)
	h.want("PUT "+root+"/n", "", 404, source("/docs/none"), "ResourceNotFound")
	h.want("PUT "+root+"/n", "", 404, source("/none/from"), "ShareNotFound")
	h.want("PUT "+root+"/n", "", 400, "x-ms-copy-source: https://example.org/acct/docs/from", "InvalidHeaderValue")
	h.want("PUT "+root+"/n", "", 409, source("/docs"), "ResourceTypeMismatch")
	h.want("PUT "+root+"/n", "", 501, source("/docs/from"), "x-ms-file-permission-copy-mode: override", "FileInvalidPermission")
	h.want("PUT "+root+"/n", "", 501, source("/docs/from?sharesnapshot=2020-01-01T00:00:00.0000000Z"), "NotImplemented")
}

func TestBounds(t *testing.T) {
	h := newHost(t)
	do := func(query string, args ...any) {
		t.Helper()
		if _, err := h.DB().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	h.create("/f", "x")
	do("UPDATE azure_files_entries SET cost=? WHERE name='f'", maxStoredBytes-2*blockCost-entryBytes)
	h.want("PUT "+root+"/f?comp=metadata", "", 200) // calculates the cost again
	do("UPDATE azure_files_entries SET cost=? WHERE name=''", maxStoredBytes-2*blockCost)
	h.want("PUT "+root+"/g", "", 409, "x-ms-type: file", "x-ms-content-length: 5000", "QuotaExceeded")
	do("UPDATE azure_files_entries SET cost=? WHERE name=''", maxStoredBytes-3*blockCost-2*entryBytes)
	h.want("PUT "+root+"/g", "", 201, "x-ms-type: file", "x-ms-content-length: 9000")
	h.want("PUT "+root+"/g", strings.Repeat("x", 9000), 409, "x-ms-type: file", "x-ms-content-length: 9000", "QuotaExceeded")
	h.want("PUT "+root+"/g?comp=range", strings.Repeat("x", 9000), 409, "x-ms-write: update", "x-ms-range: bytes=0-8999", "QuotaExceeded")
	h.want("PUT "+root+"/g?comp=range", "x", 201, "x-ms-write: update", "x-ms-range: bytes=0-0")
	h.want("PUT "+root+"/h", "", 409, "x-ms-copy-source: http://example.com"+root+"/g", "QuotaExceeded")
	do("UPDATE azure_files_entries SET cost=1")
	do(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO azure_files_entries(share,parent,name,folded,directory,size,tick,modified,created,written,changed,attributes,metadata,content,copy,lease,broken,cost)
 SELECT share,id,'n'||i,'N'||i,0,0,1,0,0,0,0,0,'{}','{}','{}','',0,1 FROM n,(SELECT share,id FROM azure_files_entries WHERE name='')`, maxEntries-3)
	h.want("PUT "+root+"/last?restype=directory", "", 409, "QuotaExceeded")
	h.create("/f", "still")
	do("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO azure_files_shares(name,tick,modified,quota,tier,tiered,metadata) SELECT 's'||i,1,0,1,'Hot',0,'{}' FROM n", maxShares-1)
	h.want("PUT /acct/last?restype=share", "", 409, "QuotaExceeded")
}

func TestStateBelongsToOneAccount(t *testing.T) {
	h := newHost(t)
	h.create("/f", "kept")
	h.Restart()
	h.read("/f", "kept")
	cfg := Config{Account: "other", Environment: "local"}
	cfg.Owner, cfg.Subject = "owner", nil
	if _, err := New(h.DB(), cfg); err == nil {
		t.Fatal("no subject")
	}
	if err := initialize(h.DB(), cfg); err == nil {
		t.Fatal("the state of another account was taken over")
	}
}

func TestReference(t *testing.T) {
	paths := Reference("/base", "acct")["paths"].(map[string]map[string]any)
	n := 0
	for _, methods := range paths {
		n += len(methods)
	}
	if n != len(operations) || len(Operations()) != n+4 {
		t.Fatal(n, len(operations), len(Operations()))
	}
}
