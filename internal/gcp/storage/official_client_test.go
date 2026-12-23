package storage

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The official clients change metadata, copy objects, read ranges and send
// content in parts. The mount prefix, another identity and a restart in the
// middle of an upload are part of it.
func TestStorageServesTheRequestsOfTheOfficialClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "clients.sqlite")
	open := func() (*core.Store, func(subject, method, path, body string, status int, headers ...string) (map[string]any, func(string) string)) {
		db, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		handler, err := NewProjectHandler(db.Database(), projectFactoryConfig("clients"))
		if err != nil {
			t.Fatal(err)
		}
		return db, func(subject, method, path, body string, status int, headers ...string) (map[string]any, func(string) string) {
			t.Helper()
			server := factoryServer(handler, subject)
			defer server.Close()
			sent := map[string]string{}
			for i := 0; i < len(headers); i += 2 {
				sent[headers[i]] = headers[i+1]
			}
			w := actualRequest(t, server, method, "/_simulator/providers/gcp"+path, body, sent)
			if w.Body.Len() == 0 || w.Header().Get("Content-Type") == "text/plain" {
				if w.Code != status {
					t.Fatalf("%s %s: HTTP %d, want %d", method, path, w.Code, status)
				}
				return map[string]any{"body": w.Body.String()}, w.Header().Get
			}
			return mustStatus(t, w, status), w.Header().Get
		}
	}
	db, call := open()
	const objects, uploads = "/storage/v1/b/clients/o/", "/upload/storage/v1/b/clients/o?uploadType="
	call("exercise-one", "POST", "/storage/v1/b?project=project-one&alt=json", `{"name":"clients"}`, 200)
	first, _ := call("exercise-one", "POST", uploads+"media&name=a%2Fb&$alt=json", "0123456789", 200, "Content-Type", "text/plain")

	patched, _ := call("exercise-one", "PATCH", objects+"a%2Fb?alt=json&ifMetagenerationMatch=1", `{"metadata":{"k":"v","gone":"x"}}`, 200)
	patched, _ = call("exercise-one", "PATCH", objects+"a%2Fb?projection=full", `{"metadata":{"gone":null}}`, 200)
	if m := patched["metadata"].(map[string]any); len(m) != 1 || m["k"] != "v" || patched["metageneration"] != "3" || patched["generation"] != first["generation"] || patched["etag"] == first["etag"] {
		t.Fatal("patch", patched)
	}
	call("exercise-one", "PATCH", objects+"a%2Fb?ifMetagenerationMatch=1", `{}`, 412)
	refused, _ := call("exercise-one", "PATCH", objects+"a%2Fb", `{"cacheControl":"no-store"}`, 400)
	if !strings.Contains(refused["error"].(map[string]any)["message"].(string), "cacheControl") {
		t.Fatal("refusal does not name the member", refused)
	}

	rewritten, _ := call("exercise-one", "POST", objects+"a%2Fb/rewriteTo/b/clients/o/copy?ifGenerationMatch=0", "", 200)
	copied := rewritten["resource"].(map[string]any)
	if rewritten["done"] != true || rewritten["objectSize"] != "10" || copied["md5Hash"] != first["md5Hash"] || copied["contentType"] != "text/plain" || copied["metageneration"] != "1" || copied["generation"] == first["generation"] {
		t.Fatal("rewrite", rewritten)
	}
	call("exercise-one", "POST", objects+"a%2Fb/copyTo/b/clients/o/copy?ifSourceGenerationMatch=999", "", 412)
	// A client sends back the object that it has read, with what Google sets and
	// the checksums of the content that the rewrite replaces.
	for name, value := range map[string]any{"selfLink": "x", "mediaLink": "x", "componentCount": 1, "owner": map[string]string{"entity": "x"}, "timeStorageClassUpdated": "x"} {
		copied[name] = value
	}
	loaded, _ := json.Marshal(copied)
	other, _ := call("exercise-one", "POST", uploads+"media&name=other", "other", 200)
	for _, method := range []string{"copyTo", "rewriteTo"} {
		replaced, _ := call("exercise-one", "POST", objects+"other/"+method+"/b/clients/o/again", string(loaded), 200)
		if o, ok := replaced["resource"].(map[string]any); ok {
			replaced = o
		}
		if replaced["md5Hash"] != other["md5Hash"] || replaced["contentType"] != "text/plain" || replaced["metadata"].(map[string]any)["k"] != "v" || replaced["id"] == copied["id"] {
			t.Fatal(method, replaced)
		}
	}
	call("exercise-one", "PATCH", objects+"copy", string(loaded), 200)
	// After a download google-cloud-storage sends the headers of the answer.
	call("exercise-one", "POST", objects+"copy/rewriteTo/b/clients/o/copy", `{"contentType":"text/plain","contentEncoding":null,"contentLanguage":null,"cacheControl":"no-store","storageClass":"STANDARD"}`, 200)
	call("exercise-one", "PATCH", objects+"copy", `{"cacheControl":null,"acl":null}`, 200)
	call("exercise-one", "PATCH", objects+"copy", `{"unknown":null}`, 400)
	call("exercise-one", "POST", objects+"copy/copyTo/b/clients/o/x", `{"metadata":{"k":null}}`, 400)
	for _, attempt := range [][3]string{{"POST", "copy/rewriteTo/b/clients/o/x", "acl"}, {"POST", "copy/rewriteTo/b/clients/o/x", "kmsKeyName"}, {"POST", "copy/copyTo/b/clients/o/x", "cacheControl"}, {"PATCH", "copy", "storageClass"}, {"PATCH", "copy", "md5Hash"}} {
		refused, _ := call("exercise-one", attempt[0], objects+attempt[1], `{"size":"1","`+attempt[2]+`":"NEARLINE"}`, 400)
		if !strings.Contains(refused["error"].(map[string]any)["message"].(string), attempt[2]) {
			t.Fatal("refusal does not name the member", attempt, refused)
		}
	}
	call("exercise-one", "POST", objects+"copy/compose", `{}`, 501)
	part, header := call("exercise-one", "GET", objects+"copy?alt=media", "", 206, "Range", "bytes=-3")
	if part["body"] != "789" || header("Content-Range") != "bytes 7-9/10" {
		t.Fatal("range", part, header("Content-Range"))
	}
	// Another version than the one that the client has part of is sent whole.
	for known, status := range map[string]int{header("ETag"): 206, "W/" + header("ETag"): 200, `"older"`: 200, "Wed, 23 Dec 2026 00:00:00 GMT": 200} {
		resumed, sent := call("exercise-one", "GET", objects+"copy?alt=media", "", status, "Range", "bytes=7-", "If-Range", known)
		if whole := status == 200; whole != (resumed["body"] == "0123456789") || whole != (sent("Content-Range") == "") {
			t.Fatal("If-Range", known, resumed)
		}
	}
	call("exercise-one", "GET", objects+"copy?alt=media", "", 416, "Range", "bytes=10-")

	// Two parts with a restart between them.
	whole := strings.Repeat("x", chunkUnit) + "end"
	call("exercise-one", "POST", uploads+"resumable&name=large", "", 400, "X-Goog-Meta-Late", "1")
	call("exercise-one", "POST", uploads+"media&name=large", "", 400, "X-Goog-Meta-Late", "1")
	_, header = call("exercise-one", "POST", uploads+"resumable&name=large", `{"metadata":{"k":"v","first":"1"}}`, 200, "X-Upload-Content-Type", "text/plain")
	_, session, _ := strings.Cut(header("Location"), "/_simulator/providers/gcp")
	call("exercise-one", "PUT", session, "short", 400, "Content-Range", "bytes 0-4/*")
	call("exercise-one", "PUT", session, whole[:chunkUnit], 400, "Content-Range", "bytes 0-262143/*", "X-Goog-Meta-Late", "1")
	if _, header = call("exercise-one", "PUT", session, whole[:chunkUnit], 308, "Content-Range", "bytes 0-262143/*"); header("Range") != "bytes=0-262143" {
		t.Fatal("received", header("Range"))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, call = open()
	defer db.Close()
	call("exercise-one", "PUT", session, "", 308, "Content-Range", "bytes */*")
	call("exercise-one", "PUT", session, "end", 400, "Content-Range", "bytes 262144-262146/262147", "X-Goog-Hash", "crc32c=AAAAAA==")
	done, _ := call("exercise-one", "PUT", session, "end", 200, "Content-Range", "bytes 262144-262146/262147", "X-Goog-Meta-K", "new", "X-Goog-Meta-Late", "1")
	if m := done["metadata"].(map[string]any); len(m) != 3 || m["first"] != "1" || m["k"] != "new" || m["late"] != "1" {
		t.Fatal("metadata of the last request", done)
	}
	call("exercise-one", "PUT", session, "", 400, "Content-Range", "bytes */262147", "X-Goog-Meta-Late", "2")
	crc, _ := checksums([]byte(whole))
	if again, _ := call("exercise-one", "PUT", session, "", 200, "Content-Range", "bytes */262147", "X-Goog-Meta-Late", "1"); done["crc32c"] != crc || done["size"] != "262147" || again["generation"] != done["generation"] {
		t.Fatal("upload", done, again)
	}
	_, header = call("exercise-one", "POST", uploads+"resumable&name=cancelled", "", 200)
	_, session, _ = strings.Cut(header("Location"), "/_simulator/providers/gcp")

	// Another identity learns the missing permission and not what exists.
	for _, attempt := range [][3]string{{"PATCH", objects + "missing", "storage.objects.update"}, {"POST", objects + "missing/copyTo/b/clients/o/x", "storage.objects.create"}, {"PUT", session, "storage.objects.create"}} {
		denied, _ := call("reader", attempt[0], attempt[1], "{}", 403)
		if !strings.Contains(denied["error"].(map[string]any)["message"].(string), attempt[2]) {
			t.Fatal("denial", attempt, denied)
		}
	}
	call("exercise-one", "DELETE", session, "", 499)
	call("exercise-one", "PUT", session, "late", 404)
	call("exercise-one", "GET", objects+"cancelled", "", 404)
}

// A database of an older version has no metageneration column.
func TestStorageOpensObjectsOfOlderVersions(t *testing.T) {
	db, s := fixture(t, ":memory:", "older", projectPolicy, Limits{})
	defer db.Close()
	create(t, s, "project-one", "older-bucket")
	saved := upload(t, s, "project-one", "older-bucket", "key", "kept", "0")
	sqlExec(t, db, "DROP TABLE gcp_storage_uploads; ALTER TABLE gcp_storage_objects DROP COLUMN metageneration")
	s, err := New(db.Database(), Config{Environment: "older", Projects: []Project{{"project-one", "1001"}, {"project-two", "1002"}}, AuthorizeTx: projectPolicy})
	if err != nil {
		t.Fatal(err)
	}
	expectMedia(t, s, "project-one", "older-bucket", "key", "kept")
	if got := mustStatus(t, request(s, "project-one", "GET", objectPath("older-bucket", "key"), "", ""), 200); got["metageneration"] != "1" || got["etag"] != saved["etag"] {
		t.Fatal("object of an older version", got)
	}
	if got := mustStatus(t, request(s, "project-one", "PATCH", objectPath("older-bucket", "key"), `{"contentType":"text/html"}`, ""), 200); got["metageneration"] != "2" {
		t.Fatal("patch of an older object", got)
	}
}
