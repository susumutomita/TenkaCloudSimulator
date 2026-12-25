package registry

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	management = "2025-11-01"
	imageType  = "Content-Type: " + ociManifest
	indexType  = "Content-Type: " + ociIndex
	configType = "application/vnd.oci.image.config.v1+json"
)

func newHost(t *testing.T) *datatest.Host {
	t.Helper()
	h := datatest.New(t, ResourceType, func(db *sql.DB, cfg dataplane.Config) (http.Handler, error) { return New(db, cfg) })
	h.Resource(management, "images", map[string]any{"location": "eastus", "sku": map[string]any{"name": "Basic"}})
	return h
}

func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func push(t *testing.T, h *datatest.Host, repository, content string) string {
	t.Helper()
	digest := digestOf(content)
	datatest.Check(t, "push a blob", h.Call("POST /images/v2/"+repository+"/blobs/uploads/?digest="+digest, content), 201)
	return digest
}

func describe(media, digest string, size int, more string) string {
	return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d%s}`, media, digest, size, more)
}

// image is a manifest of a configuration and layers, which it uploads.
func image(t *testing.T, h *datatest.Host, repository, config, more string, layers ...string) string {
	t.Helper()
	list := []string{}
	for _, layer := range layers {
		list = append(list, describe("application/vnd.oci.image.layer.v1.tar", push(t, h, repository, layer), len(layer), ""))
	}
	return fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":%s,"layers":[%s]%s}`, ociManifest,
		describe(configType, push(t, h, repository, config), len(config), ""), strings.Join(list, ","), more)
}

func tagImage(t *testing.T, h *datatest.Host, repository, reference, manifest string) string {
	t.Helper()
	digest := digestOf(manifest)
	w := h.Call("PUT /images/v2/"+repository+"/manifests/"+reference, manifest, imageType)
	datatest.Check(t, "push a manifest", w, 201)
	if got := w.Header().Get("Docker-Content-Digest"); got != digest {
		t.Fatalf("digest %s, want %s", got, digest)
	}
	return digest
}

func count(t *testing.T, h *datatest.Host, table string) int {
	t.Helper()
	var n int
	if err := h.DB().QueryRow("SELECT count(*) FROM azure_registry_" + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantCounts(t *testing.T, h *datatest.Host, want ...int) {
	t.Helper()
	got := []int{count(t, h, "repositories"), count(t, h, "blobs"), count(t, h, "manifests"), count(t, h, "tags")}
	if !slices.Equal(got, want) {
		t.Fatalf("repositories, blobs, manifests, tags: %v, want %v", got, want)
	}
}

func TestRegistriesBelongToTheOwner(t *testing.T) {
	h := newHost(t)
	h.Want("GET /images/v2/", "", 200, "{}")
	h.Want("GET /images/v2", "", 200)
	h.Want("GET /IMAGES/v2/", "", 200)
	h.Want("GET /absent/v2/", "", 404, "NAME_UNKNOWN")
	h.Want("POST /images/v2/", "", 405, "UNSUPPORTED")
	h.Want("POST /images/oauth2/token", "", 404, "no tokens")
	h.Want("GET /images/v2/_catalog?unknown=1", "", 400, "UNSUPPORTED")
	h.Want("GET /images/v2/_catalog?n=1&n=2", "", 400, "UNSUPPORTED")
	h.Want("GET /images/acr/v1/_catalog?api-version=2019-08-15-preview", "", 400, APIVersion)
	h.Want("GET /images/acr/v1/_catalog?api-version="+APIVersion, "", 200, `"repositories":[]`)
	h.Want("DELETE /images/acr/v1/app/_manifests/x", "", 400, "NAME_INVALID")
	h.Want("GET /images/v2/Upper/tags/list", "", 400, "NAME_INVALID")
	h.Want("GET /images/v2/a//b/tags/list", "", 400, "NAME_INVALID")
	h.Want("GET /images/v2/"+strings.Repeat("a", maxPath)+"/tags/list", "", 400, "NAME_INVALID")
	h.Subject = "someone"
	h.Want("GET /absent/v2/", "", 403, "DENIED")
	h.Subject = ""
	h.Want("GET /images/v2/", "", 401, "UNAUTHORIZED")
	h.Subject = "owner"

	for _, properties := range []map[string]any{{"publicNetworkAccess": "Disabled"}, {"networkRuleSet": map[string]any{"defaultAction": "Deny"}}} {
		h.Resource(management, "images", map[string]any{"location": "eastus", "sku": map[string]any{"name": "Premium"}, "properties": properties})
		h.Want("GET /images/v2/", "", 403, "DENIED")
	}
}

// An upload takes its content in order, in any number of requests, and becomes
// a blob only with the digest of the whole.
func TestAnUploadBecomesTheBlobOfItsDigest(t *testing.T) {
	h := newHost(t)
	start := func() string {
		w := h.Want("POST /images/v2/team/app/blobs/uploads/", "", 202)
		location := w.Header().Get("Location")
		if !strings.HasPrefix(location, "/v2/team/app/blobs/uploads/") || !strings.HasSuffix(location, w.Header().Get("Docker-Upload-UUID")) || w.Header().Get("Range") != "0-0" {
			t.Fatal(w.Header())
		}
		return "/images" + location
	}
	first, second := strings.Repeat("a", pieceBytes+7), strings.Repeat("b", pieceBytes)
	content := first + second + "end"
	digest := digestOf(content)
	upload := start()
	if w := h.Call("PATCH "+upload, first, fmt.Sprintf("Content-Range: 0-%d", len(first)-1)); w.Code != 202 || w.Header().Get("Range") != fmt.Sprintf("0-%d", len(first)-1) {
		t.Fatal(w.Code, w.Body, w.Header())
	}
	w := h.Call("PATCH "+upload, second, fmt.Sprintf("Content-Range: 0-%d", len(second)-1))
	datatest.Check(t, "a chunk out of order", w, 416, "BLOB_UPLOAD_INVALID")
	if w.Header().Get("Range") != fmt.Sprintf("0-%d", len(first)-1) || w.Header().Get("Location") == "" {
		t.Fatal(w.Header())
	}
	datatest.Check(t, "a wrong length", h.Call("PATCH "+upload, second, fmt.Sprintf("Content-Range: %d-%d", len(first), len(first))), 400, "SIZE_INVALID")
	h.Restart()
	datatest.Check(t, "the next chunk", h.Call("PATCH "+upload, second), 202)
	if w := h.Want("GET "+upload, "", 204); w.Header().Get("Range") != fmt.Sprintf("0-%d", len(first)+len(second)-1) {
		t.Fatal(w.Header())
	}
	h.Want("GET "+strings.Replace(upload, "team/app", "team/other", 1), "", 404, "BLOB_UPLOAD_UNKNOWN")
	h.Want("PUT "+upload, "end", 400, "DIGEST_INVALID")
	h.Want("PUT "+upload+"?digest=sha512:00", "", 400, "DIGEST_INVALID")
	h.Want("PUT "+upload+"?digest="+digestOf("another"), "end", 400, "DIGEST_INVALID")
	h.Want("HEAD /images/v2/team/app/blobs/"+digest, "", 404)
	w = h.Want("PUT "+upload+"?digest="+digest, "", 201)
	if w.Header().Get("Location") != "/v2/team/app/blobs/"+digest || w.Header().Get("Docker-Content-Digest") != digest {
		t.Fatal(w.Header())
	}
	h.Want("GET "+upload, "", 404, "BLOB_UPLOAD_UNKNOWN")

	blob := "/images/v2/team/app/blobs/" + digest
	if w := h.Want("GET "+blob, "", 200); w.Body.String() != content || w.Header().Get("Content-Length") != fmt.Sprint(len(content)) {
		t.Fatal("the content of the blob changed")
	}
	if w := h.Want("HEAD "+blob, "", 200); w.Body.Len() != 0 || w.Header().Get("Content-Length") != fmt.Sprint(len(content)) || w.Header().Get("Docker-Content-Digest") != digest {
		t.Fatal(w.Header())
	}
	for asked, want := range map[string]string{
		fmt.Sprintf("bytes=%d-%d", pieceBytes-1, len(first)+1): content[pieceBytes-1 : len(first)+2],
		fmt.Sprintf("bytes=%d-", len(content)-2):               "nd",
		fmt.Sprintf("bytes=%d-99999999", len(content)-1):       "d",
	} {
		w := h.Call("GET "+blob, "", "Range: "+asked)
		datatest.Check(t, asked, w, 206)
		if w.Body.String() != want || !strings.HasSuffix(w.Header().Get("Content-Range"), fmt.Sprintf("/%d", len(content))) {
			t.Fatal(asked, w.Header())
		}
	}
	datatest.Check(t, "a range after the end", h.Call("GET "+blob, "", fmt.Sprintf("Range: bytes=%d-", len(content))), 416)

	h.Want("DELETE "+start(), "", 204)
	h.Want("POST /images/v2/team/app/blobs/uploads/", "content", 400, "BLOB_UPLOAD_INVALID")
	h.Want("POST /images/v2/team/app/blobs/uploads/?digest="+digestOf("another"), "content", 400, "DIGEST_INVALID")
	wantCounts(t, h, 1, 1, 0, 0)

	// The same blob in another repository takes no more room.
	h.Want("HEAD /images/v2/copy/blobs/"+digest, "", 404)
	h.Want("POST /images/v2/copy/blobs/uploads/?mount="+digest+"&from=team/app", "", 201)
	h.Want("POST /images/v2/copy/blobs/uploads/?mount="+digest+"&from=absent", "", 202)
	push(t, h, "third", content)
	wantCounts(t, h, 3, 2, 0, 0)
	h.Want("DELETE "+blob, "", 202)
	h.Want("GET "+blob, "", 404, "NAME_UNKNOWN")
	h.Want("HEAD /images/v2/copy/blobs/"+digest, "", 200)
	h.Want("DELETE /images/v2/copy/blobs/"+digest, "", 202)
	h.Want("DELETE /images/v2/third/blobs/"+digest, "", 202)
	wantCounts(t, h, 0, 1, 0, 0) // the open upload
}

func TestAManifestNeedsWhatItRefersTo(t *testing.T) {
	h := newHost(t)
	config := `{"architecture":"arm64","os":"linux"}`
	manifest := image(t, h, "app", config, `,"annotations":{"a":"b"}`, "layer 1", "layer 2")
	digest := tagImage(t, h, "app", "v1", manifest)
	w := h.Call("GET /images/v2/app/manifests/v1", "")
	datatest.Check(t, "by tag", w, 200)
	if w.Body.String() != manifest || w.Header().Get("Content-Type") != ociManifest || w.Header().Get("Docker-Content-Digest") != digest {
		t.Fatal(w.Body, w.Header())
	}
	if w := h.Want("HEAD /images/v2/app/manifests/"+digest, "", 200); w.Body.Len() != 0 || w.Header().Get("Content-Length") != fmt.Sprint(len(manifest)) {
		t.Fatal(w.Header())
	}
	h.Want("GET /images/acr/v1/app/_manifests/"+digest, "", 200, `"registry":"images.azurecr.io"`)
	h.Want("GET /images/acr/v1/app/_manifests/"+digest, "", 200, `"architecture":"arm64"`, `"configMediaType":"`+configType, fmt.Sprintf(`"imageSize":%d`, len(config)+14), `"os":"linux"`, `"tags":["v1"]`)

	put := func(status int, body, media, reference, code string) {
		t.Helper()
		datatest.Check(t, body, h.Call("PUT /images/v2/app/manifests/"+reference, body, "Content-Type: "+media), status, code)
	}
	put(400, manifest, ociManifest, digestOf("another"), "DIGEST_INVALID")
	put(400, manifest, ociManifest, "-tag", "TAG_INVALID")
	put(400, manifest, "application/json", "v2", "MANIFEST_INVALID")
	put(400, manifest, dockerManifest, "v2", "MANIFEST_INVALID")
	put(400, "{", ociManifest, "v2", "MANIFEST_INVALID")
	put(400, `{"schemaVersion":2,"layers":[]}`, ociManifest, "v2", "MANIFEST_INVALID")
	put(400, strings.Replace(manifest, `"schemaVersion":2`, `"schemaVersion":1`, 1), ociManifest, "v2", "MANIFEST_INVALID")
	put(400, strings.Replace(manifest, digestOf("layer 1"), digestOf("absent"), 1), ociManifest, "v2", "MANIFEST_BLOB_UNKNOWN")
	put(400, strings.Replace(manifest, `"size":7`, `"size":8`, 1), ociManifest, "v2", "MANIFEST_INVALID")
	put(400, `{"schemaVersion":2,"layers":[`+strings.Repeat("{},", maxReferences)+`{}]}`, ociManifest, "v2", "at most 1000 references")
	put(413, strings.Repeat(" ", maxManifest+1), ociManifest, "v2", "SIZE_INVALID")
	h.Want("GET /images/v2/app/manifests/v2", "", 404, "MANIFEST_UNKNOWN")
	put(201, strings.Replace(manifest, describe("application/vnd.oci.image.layer.v1.tar", digestOf("layer 1"), 7, ""),
		describe("application/vnd.oci.image.layer.nondistributable.v1.tar", digestOf("elsewhere"), 7, `,"urls":["https://example.com/layer"]`), 1), ociManifest, "elsewhere", "")

	index := fmt.Sprintf(`{"schemaVersion":2,"manifests":[%s]}`, describe(ociManifest, digest, len(manifest), `,"platform":{"os":"linux","architecture":"arm64","variant":"v8"}`))
	put(400, strings.Replace(index, digest, digestOf("absent"), 1), ociIndex, "all", "MANIFEST_BLOB_UNKNOWN")
	put(400, index, ociManifest, "all", "MANIFEST_INVALID")
	put(201, index, ociIndex, "all", "")
	h.Want("GET /images/acr/v1/app/_manifests/"+digestOf(index), "", 200, fmt.Sprintf(`"references":[{"digest":%q,"architecture":"arm64","os":"linux"}]`, digest), `"tags":["all"]`)
}

// Deleting a manifest takes its tags, its referrers and the blobs that only
// these used. Deleting a tag takes nothing else.
func TestDeletionFreesWhatNothingElseUses(t *testing.T) {
	h := newHost(t)
	one := tagImage(t, h, "app", "one", image(t, h, "app", "{}", "", "shared", "only one"))
	tagImage(t, h, "app", "also", image(t, h, "app", "{}", "", "shared", "only one"))
	two := tagImage(t, h, "app", "two", image(t, h, "app", "{}", "", "shared"))
	tagImage(t, h, "other", "one", image(t, h, "other", "{}", "", "shared", "only one"))
	subject := func(digest string) string {
		return `,"artifactType":"application/x.sbom","annotations":{"for":"it"},"subject":` + describe(ociManifest, digest, 1, "")
	}
	text := image(t, h, "app", "{}", subject(one), "bill")
	bill := digestOf(text)
	if w := h.Call("PUT /images/v2/app/manifests/"+bill, text, imageType); w.Code != 201 || w.Header().Get("OCI-Subject") != one {
		t.Fatal(w.Code, w.Body, w.Header())
	}
	signature := digestOf("signature " + bill)
	text = image(t, h, "app", "{}", `,"subject":`+describe(ociManifest, bill, 1, ""), "signature")
	signature = tagImage(t, h, "app", digestOf(text), text)
	wantCounts(t, h, 2, 5, 5, 4)

	w := h.Want("GET /images/v2/app/referrers/"+one, "", 200, `"digest":"`+bill, `"artifactType":"application/x.sbom","annotations":{"for":"it"}`)
	if w.Header().Get("Content-Type") != ociIndex {
		t.Fatal(w.Header())
	}
	h.Want("GET /images/v2/app/referrers/"+bill, "", 200, `"digest":"`+signature, `"artifactType":"`+configType)
	h.Want("GET /images/v2/app/referrers/"+two, "", 200, `"manifests":[]`)
	w = h.Want("GET /images/v2/app/referrers/"+one+"?artifactType=application/other", "", 200, `"manifests":[]`)
	if w.Header().Get("OCI-Filters-Applied") != "artifactType" {
		t.Fatal(w.Header())
	}

	h.Want("DELETE /images/v2/app/manifests/one", "", 405, "UNSUPPORTED")
	h.Want("DELETE /images/acr/v1/app/_tags/one", "", 202)
	h.Want("DELETE /images/acr/v1/app/_tags/one", "", 404, "TAG_UNKNOWN")
	wantCounts(t, h, 2, 5, 5, 3)

	h.Want("DELETE /images/v2/app/manifests/"+digestOf("absent"), "", 404, "MANIFEST_UNKNOWN")
	h.Want("PATCH /images/acr/v1/app/_manifests/"+signature, `{"deleteEnabled":false}`, 200, `"deleteEnabled":false`)
	h.Want("DELETE /images/v2/app/manifests/"+one, "", 405, "disallowed")
	h.Want("PATCH /images/acr/v1/app/_manifests/"+signature, `{"deleteEnabled":true}`, 200, `"deleteEnabled":true`)
	h.Want("DELETE /images/v2/app/manifests/"+one, "", 202)
	wantCounts(t, h, 2, 3, 2, 2)
	h.Want("HEAD /images/v2/app/blobs/"+digestOf("only one"), "", 404)
	h.Want("HEAD /images/v2/other/blobs/"+digestOf("only one"), "", 200)
	h.Want("GET /images/v2/app/blobs/"+digestOf("shared"), "", 200, "shared")

	h.Want("DELETE /images/v2/app/manifests/"+two, "", 202)
	h.Want("GET /images/v2/app/tags/list", "", 404, "NAME_UNKNOWN")
	h.Want("DELETE /images/acr/v1/other", "", 202, `"manifestsDeleted":["sha256:`, `"tagsDeleted":["one"]`)
	wantCounts(t, h, 0, 0, 0, 0)
	tagImage(t, h, "app", "one", image(t, h, "app", "{}", "", "shared"))
	h.Delete(management, "images")
	wantCounts(t, h, 0, 0, 0, 0)
	if n := count(t, h, "pieces") + count(t, h, "links") + count(t, h, "layers"); n != 0 {
		t.Fatalf("%d rows are left", n)
	}
}

// A lock stops exactly what its attribute says.
func TestAttributesLock(t *testing.T) {
	h := newHost(t)
	manifest := image(t, h, "app", "{}", "", "layer")
	digest := tagImage(t, h, "app", "v1", manifest)
	other := image(t, h, "app", "{}", "", "other")
	api, tag := "/images/acr/v1/app", "/images/acr/v1/app/_tags/v1"
	set := func(path, body string) { t.Helper(); h.Want("PATCH "+path, body, 200) }
	put := func(reference string, status int) {
		t.Helper()
		datatest.Check(t, "push "+reference, h.Call("PUT /images/v2/app/manifests/"+reference, other, imageType), status)
	}
	h.Want("PATCH "+tag, `{"writeEnabled":0}`, 400)
	h.Want("PATCH "+tag, `{"lockEnabled":true}`, 400)
	h.Want("PATCH "+api+"/_tags/absent", `{"writeEnabled":false}`, 404, "TAG_UNKNOWN")

	set(tag, `{"writeEnabled":false}`)
	h.Want("GET "+tag, "", 200, `"deleteEnabled":true,"listEnabled":true,"readEnabled":true,"writeEnabled":false`)
	put("v1", 405)
	h.Want("DELETE "+tag, "", 405)
	h.Want("DELETE /images/v2/app/manifests/"+digest, "", 405)
	h.Want("DELETE "+api, "", 405)
	set(tag, `{"writeEnabled":true,"deleteEnabled":false}`)
	h.Want("DELETE "+tag, "", 405)
	h.Want("DELETE "+api, "", 405)
	put("v1", 201)
	datatest.Check(t, "back", h.Call("PUT /images/v2/app/manifests/v1", manifest, imageType), 201)
	set(tag, `{"deleteEnabled":true,"readEnabled":false,"listEnabled":false}`)
	h.Want("GET /images/v2/app/manifests/v1", "", 405)
	h.Want("GET /images/v2/app/manifests/"+digest, "", 200)
	h.Want("GET /images/v2/app/tags/list", "", 200, `"tags":[]`)
	h.Want("GET "+api+"/_tags", "", 200, `"tags":[]`)
	set(tag, `{"readEnabled":true,"listEnabled":true}`)

	set(api+"/_manifests/"+digest, `{"writeEnabled":false,"readEnabled":false,"listEnabled":false}`)
	h.Want("GET /images/v2/app/manifests/v1", "", 405)
	h.Want("DELETE /images/v2/app/manifests/"+digest, "", 405)
	h.Want("DELETE /images/v2/app/blobs/"+digestOf("layer"), "", 405)
	h.Want("DELETE "+api, "", 405)
	if body := h.Want("GET "+api+"/_manifests", "", 200).Body.String(); strings.Contains(body, digest) {
		t.Fatal(body)
	}
	set(api+"/_manifests/"+digest, `{"writeEnabled":true,"readEnabled":true,"listEnabled":true}`)

	set(api, `{"writeEnabled":false}`)
	put("v2", 405)
	h.Want("POST /images/v2/app/blobs/uploads/", "", 405)
	h.Want("DELETE "+tag, "", 405)
	h.Want("DELETE /images/v2/app/manifests/"+digest, "", 405)
	h.Want("DELETE /images/v2/app/blobs/"+digestOf("layer"), "", 405)
	h.Want("DELETE "+api, "", 405)
	h.Want("GET /images/v2/app/manifests/v1", "", 200)
	set(api, `{"writeEnabled":true,"deleteEnabled":false}`)
	h.Want("DELETE "+api, "", 405)
	set(api, `{"deleteEnabled":true,"readEnabled":false,"listEnabled":false}`)
	h.Want("GET /images/v2/app/manifests/v1", "", 405)
	h.Want("GET /images/v2/app/blobs/"+digestOf("layer"), "", 405)
	h.Want("POST /images/v2/copy/blobs/uploads/?mount="+digestOf("layer")+"&from=app", "", 202)
	h.Want("GET /images/v2/_catalog", "", 200, `"repositories":[]`)
	h.Want("DELETE "+api, "", 202)
}

func TestListsHavePages(t *testing.T) {
	h := newHost(t)
	digests := map[string]string{}
	for i, name := range []string{"b", "c", "a"} {
		h.Now = h.Now.Add(time.Second)
		digests[name] = tagImage(t, h, "app", name, image(t, h, "app", "{}", "", "layer "+name))
		tagImage(t, h, "team/"+name, "only", image(t, h, "team/"+name, "{}", "", "layer"))
		h.Want("GET /images/acr/v1/app", "", 200, fmt.Sprintf(`"manifestCount":%d`, i+1), fmt.Sprintf(`"tagCount":%d`, i+1))
	}
	// walk follows the links as the official client does, and returns the items.
	walk := func(path, open string) string {
		t.Helper()
		found := []string{}
		for path != "" {
			w := h.Want("GET /images"+path, "", 200)
			_, rest, _ := strings.Cut(w.Body.String(), open)
			item, _, _ := strings.Cut(rest, `"`)
			found = append(found, item)
			next, relation, _ := strings.Cut(strings.TrimPrefix(w.Header().Get("Link"), "<"), ">")
			if path = next; path != "" && relation != `; rel="next"` {
				t.Fatal(w.Header())
			}
		}
		return strings.Join(found, " ")
	}
	manifests := func(names ...string) string {
		for i := range names {
			names[i] = digests[names[i]]
		}
		return strings.Join(names, " ")
	}
	sorted := []string{digests["a"], digests["b"], digests["c"]}
	slices.Sort(sorted)
	for _, c := range []struct{ path, open, want string }{
		{"/v2/_catalog?n=1", `:["`, "app team/a team/b team/c"},
		{"/acr/v1/_catalog?n=1&last=team%2Fa", `:["`, "team/b team/c"},
		{"/v2/app/tags/list?n=1", `"tags":["`, "a b c"},
		{"/acr/v1/app/_tags?n=1", `"name":"`, "a b c"},
		{"/acr/v1/app/_tags?n=1&orderby=timeasc", `"name":"`, "b c a"},
		{"/acr/v1/app/_tags?n=1&orderby=timedesc", `"name":"`, "a c b"},
		{"/acr/v1/app/_tags?n=1&digest=" + digests["c"], `"name":"`, "c"},
		{"/acr/v1/app/_manifests?n=1", `"digest":"`, strings.Join(sorted, " ")},
		{"/acr/v1/app/_manifests?n=1&orderby=timeasc", `"digest":"`, manifests("b", "c", "a")},
		{"/acr/v1/app/_manifests?n=1&orderby=timedesc", `"digest":"`, manifests("a", "c", "b")},
	} {
		if got := walk(c.path, c.open); got != c.want {
			t.Errorf("%s: %s, want %s", c.path, got, c.want)
		}
	}
	h.Want("GET /images/v2/_catalog?n=0", "", 400, "PAGINATION_NUMBER_INVALID")
	h.Want("GET /images/acr/v1/app/_tags?orderby=name", "", 400, "orderby")
	h.Want("GET /images/acr/v1/app/_tags?orderby=timeasc&last=absent", "", 404, "TAG_UNKNOWN")
}

// The bounds hold for all registries, and what is refused leaves nothing.
func TestBounds(t *testing.T) {
	h := newHost(t)
	do := func(query string, args ...any) {
		t.Helper()
		if _, err := h.DB().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for range maxUploads {
		h.Want("POST /images/v2/app/blobs/uploads/", "", 202)
	}
	h.Want("POST /images/v2/app/blobs/uploads/", "", 429, "50 open uploads")
	h.Now = h.Now.Add(24*time.Hour + time.Millisecond)
	upload := "/images" + h.Want("POST /images/v2/app/blobs/uploads/", "", 202).Header().Get("Location")
	wantCounts(t, h, 0, 1, 0, 0)

	do("UPDATE azure_registry_blobs SET size=?,cost=?", maxBlob-1, maxBlob)
	h.Want("PATCH "+upload, "ab", 413, "SIZE_INVALID")
	do("UPDATE azure_registry_blobs SET size=0,cost=?", maxStored-rowBytes-1)
	h.Want("PATCH "+upload, "ab", 429, "256 MiB")
	h.Want("PATCH "+upload, "a", 202)
	h.Want("POST /images/v2/app/blobs/uploads/", "", 429, "256 MiB")
	do("DELETE FROM azure_registry_blobs")

	manifest := image(t, h, "app", "{}", "", "layer")
	do("UPDATE azure_registry_blobs SET cost=? WHERE size=5", maxStored-3*rowBytes)
	datatest.Check(t, "a manifest over the bound", h.Call("PUT /images/v2/app/manifests/v1", manifest, imageType), 429)
	do("UPDATE azure_registry_blobs SET cost=5")
	digest := tagImage(t, h, "app", "v1", manifest)
	fill := func(n int, query string) {
		t.Helper()
		do("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) "+query, n)
	}
	fill(maxTags-1, "INSERT INTO azure_registry_tags(repository,name,manifest,created,updated) SELECT m.repository,'t'||i,m.id,0,0 FROM n,azure_registry_manifests m")
	datatest.Check(t, "a tag over the bound", h.Call("PUT /images/v2/app/manifests/v2", manifest, imageType), 429, "5000 tags")
	datatest.Check(t, "a tag that exists", h.Call("PUT /images/v2/app/manifests/v1", manifest, imageType), 201)
	fill(maxManifests-1, `INSERT INTO azure_registry_manifests(repository,digest,media,size,created,updated,os,architecture,kind,config,subject,annotations,children,bytes,cost,data)
 SELECT repository,'x'||i,media,0,0,0,'','','','','','','[]',0,0,x'' FROM n,(SELECT repository,media FROM azure_registry_manifests)`)
	other := image(t, h, "app", "{}", "", "other")
	datatest.Check(t, "a manifest over the bound", h.Call("PUT /images/v2/app/manifests/"+digestOf(other), other, imageType), 429, "2000 manifests")
	datatest.Check(t, "a manifest that exists", h.Call("PUT /images/v2/app/manifests/"+digest, manifest, imageType), 201)
	fill(maxRepositories-1, "INSERT INTO azure_registry_repositories(registry,name,created,updated) SELECT registry,'r'||i,0,0 FROM n,(SELECT registry FROM azure_registry_repositories)")
	h.Want("POST /images/v2/new/blobs/uploads/?digest="+digestOf("x"), "x", 429, "100 repositories")
	if n := count(t, h, "blobs WHERE upload IS NOT NULL"); n != 0 {
		t.Fatalf("%d uploads are left", n)
	}
}

func TestReference(t *testing.T) {
	paths := Reference("/base")["paths"].(map[string]map[string]any)
	n := 0
	for _, operations := range paths {
		n += len(operations)
	}
	if n != len(Operations()) || !bytes.Contains([]byte(Bounds[3]), []byte("256 MiB")) {
		t.Fatal(n, len(Operations()))
	}
}
