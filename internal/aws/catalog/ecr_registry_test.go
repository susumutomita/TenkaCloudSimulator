package catalog

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const ecrTestHost = "000000000000.dkr.ecr.us-east-1.amazonaws.com"

// registryClient sends what docker push and docker pull send.
type registryClient struct{ *harness }

// newRegistry refuses to answer a question about a permission while a transaction
// holds the one connection of the store: the policy of a participant is read with it.
func newRegistry(t *testing.T) registryClient {
	t.Helper()
	h := newHarness(t, ecr)
	h.engine.cfg.AuthorizeTagged = func(ctx context.Context, principal, action, resource string, _ map[string]string) (string, error) {
		if h.db.Stats().InUse > 0 {
			t.Errorf("%s is authorized inside a transaction", action)
		}
		return h.policy.authorize(ctx, principal, action, resource)
	}
	return registryClient{h}
}

func (c registryClient) send(method, path, media string, body []byte, headers ...string) *http.Response {
	c.t.Helper()
	r := httptest.NewRequest(method, "https://"+ecrTestHost+path, bytes.NewReader(body))
	r.Header.Set("Content-Type", media)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	region, ok := RegistryRegion(r.Host)
	if !ok || region != "us-east-1" {
		c.t.Fatalf("the Region of %s is %q", r.Host, region)
	}
	w := httptest.NewRecorder()
	c.engine.ServeRegistry(w, r, region)
	return w.Result()
}

func (c registryClient) want(r *http.Response, status int, text string) *http.Response {
	c.t.Helper()
	body, _ := io.ReadAll(r.Body)
	if r.StatusCode != status || !strings.Contains(string(body), text) {
		c.t.Fatalf("want %d %q, got %d %s", status, text, r.StatusCode, body)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return r
}

// layer uploads one blob in pieces.
func (c registryClient) layer(repository string, pieces ...[]byte) ecrDescriptor {
	c.t.Helper()
	whole := bytes.Join(pieces, nil)
	at := c.want(c.send("POST", "/v2/"+repository+"/blobs/uploads/", "", nil), 202, "").Header.Get("Location")
	for _, piece := range pieces {
		at = c.want(c.send("PATCH", at, "", piece), 202, "").Header.Get("Location")
	}
	done := c.want(c.send("PUT", at+"?digest="+ecrDigest(whole), "", nil), 201, "")
	if done.Header.Get("Docker-Content-Digest") != ecrDigest(whole) {
		c.t.Fatalf("a layer is stored as %v", done.Header)
	}
	return ecrDescriptor{MediaType: "application/octet-stream", Digest: ecrDigest(whole), Size: int64(len(whole))}
}

func ecrTestManifest(media string, m map[string]any) []byte {
	m["schemaVersion"], m["mediaType"] = 2, media
	body, _ := json.Marshal(m)
	return body
}

func (c registryClient) blobs() (rows, parts, bytes int) {
	c.t.Helper()
	if err := c.db.QueryRow("SELECT (SELECT count(*) FROM aws_ecr_blobs), (SELECT count(*) FROM aws_ecr_parts), (SELECT COALESCE(SUM(size), 0) FROM aws_ecr_blobs)").Scan(&rows, &parts, &bytes); err != nil {
		c.t.Fatal(err)
	}
	return rows, parts, bytes
}

func TestECRStoresWhatDockerPushSends(t *testing.T) {
	c := newRegistry(t)
	for _, name := range []string{"shop/users", "shop/orders"} {
		expect(t, c.json1("ecr", "CreateRepository", map[string]any{"repositoryName": name}), 200, "")
	}
	c.want(c.send("GET", "/v2/", "", nil), 200, "")
	big := bytes.Repeat([]byte("0123456789abcdef"), (2*ecrPart+4096)/16)
	config := c.layer("shop/users", []byte(`{"os":"linux"}`))
	config.MediaType = "application/vnd.docker.container.image.v1+json"
	base := c.layer("shop/users", big[:100], big[100:])
	if head := c.want(c.send("HEAD", "/v2/shop/users/blobs/"+base.Digest, "", nil), 200, ""); head.ContentLength != base.Size && head.Header.Get("Content-Length") != fmt.Sprint(base.Size) {
		t.Fatalf("the length of a layer: %v", head.Header)
	}
	got, _ := io.ReadAll(c.want(c.send("GET", "/v2/shop/users/blobs/"+base.Digest, "", nil), 200, "").Body)
	if !bytes.Equal(got, big) {
		t.Fatalf("a layer came back with %d bytes", len(got))
	}
	if part, _ := io.ReadAll(c.want(c.send("GET", "/v2/shop/users/blobs/"+base.Digest, "", nil, "Range", fmt.Sprintf("bytes=%d-%d", ecrPart-3, ecrPart+4)), 206, "").Body); !bytes.Equal(part, big[ecrPart-3:ecrPart+5]) {
		t.Fatalf("a resumed download got %q", part)
	}
	// Another repository does not have the layer, and stores it no second time.
	c.want(c.send("GET", "/v2/shop/orders/blobs/"+base.Digest, "", nil), 404, "BLOB_UNKNOWN")
	before, _, _ := c.blobs()
	c.layer("shop/orders", big)
	if after, _, _ := c.blobs(); after != before {
		t.Fatalf("the same layer takes %d rows instead of %d", after, before)
	}

	first := ecrTestManifest(ecrDockerImage, map[string]any{"config": config, "layers": []ecrDescriptor{base}})
	put := c.want(c.send("PUT", "/v2/shop/users/manifests/v1", ecrDockerImage, first), 201, "")
	digest := put.Header.Get("Docker-Content-Digest")
	if digest != ecrDigest(first) {
		t.Fatalf("the image has the digest %s", digest)
	}
	c.want(c.send("PUT", "/v2/shop/users/manifests/latest", ecrDockerImage, first), 201, "")
	for _, reference := range []string{"v1", "latest", digest} {
		r := c.want(c.send("GET", "/v2/shop/users/manifests/"+reference, "", nil), 200, "")
		if body, _ := io.ReadAll(r.Body); !bytes.Equal(body, first) || r.Header.Get("Content-Type") != ecrDockerImage {
			t.Fatalf("%s gives %v %s", reference, r.Header, body)
		}
	}
	layer := c.layer("shop/users", []byte("version 2"))
	second := ecrTestManifest(ecrOCIImage, map[string]any{"config": config, "layers": []ecrDescriptor{base, layer}})
	c.want(c.send("PUT", "/v2/shop/users/manifests/latest", ecrOCIImage, second), 201, "")
	index := ecrTestManifest(ecrOCIIndex, map[string]any{"manifests": []ecrDescriptor{{MediaType: ecrOCIImage, Digest: ecrDigest(second), Size: int64(len(second))}}})
	c.want(c.send("PUT", "/v2/shop/users/manifests/all", ecrOCIIndex, index), 201, "")
	selected := c.json1("ecr", "DescribeImages", map[string]any{"repositoryName": "shop/users", "imageIds": []any{map[string]any{"imageTag": "all"}}})
	expect(t, selected, 200, "")
	if size := selected.body["imageDetails"].([]any)[0].(map[string]any)["imageSizeInBytes"]; fmt.Sprint(size) != fmt.Sprint(config.Size+base.Size+layer.Size) {
		t.Fatalf("the index should report the size of its largest image: %s", selected.raw)
	}

	details := c.json1("ecr", "DescribeImages", map[string]any{"repositoryName": "shop/users"})
	expect(t, details, 200, "")
	images := details.body["imageDetails"].([]any)
	var one map[string]any
	for _, image := range images {
		if image := image.(map[string]any); image["imageDigest"] == digest {
			one = image
		}
	}
	if len(images) != 3 || one == nil || fmt.Sprint(one["imageTags"]) != "[v1]" || fmt.Sprint(one["imageSizeInBytes"]) != fmt.Sprint(base.Size+config.Size) ||
		one["artifactMediaType"] != config.MediaType || one["imageManifestMediaType"] != ecrDockerImage || one["imagePushedAt"] == nil {
		t.Fatalf("DescribeImages: %s", details.raw)
	}
	page := c.json1("ecr", "ListImages", map[string]any{"repositoryName": "shop/users", "maxResults": 2, "filter": map[string]any{"tagStatus": "TAGGED"}})
	rest := c.json1("ecr", "ListImages", map[string]any{"repositoryName": "shop/users", "maxResults": 2, "filter": map[string]any{"tagStatus": "TAGGED"}, "nextToken": page.body["nextToken"]})
	if len(page.body["imageIds"].([]any)) != 2 || len(rest.body["imageIds"].([]any)) != 1 || rest.body["nextToken"] != nil {
		t.Fatalf("ListImages: %s then %s", page.raw, rest.raw)
	}
	batch := c.json1("ecr", "BatchGetImage", map[string]any{"repositoryName": "shop/users", "imageIds": []any{map[string]any{"imageTag": "v1"}, map[string]any{"imageTag": "none"}, map[string]any{"imageTag": "v1", "imageDigest": ecrDigest(second)}, map[string]any{}}})
	if batch.body["images"].([]any)[0].(map[string]any)["imageManifest"] != string(first) || !strings.Contains(batch.raw, "ImageNotFound") || !strings.Contains(batch.raw, "ImageTagDoesNotMatchDigest") || !strings.Contains(batch.raw, "MissingDigestAndTag") {
		t.Fatalf("BatchGetImage: %s", batch.raw)
	}

	// An image of an index stays. The first image goes, and the layers that the
	// second one has stay.
	remove := c.json1("ecr", "BatchDeleteImage", map[string]any{"repositoryName": "shop/users", "imageIds": []any{map[string]any{"imageDigest": ecrDigest(second)}, map[string]any{"imageTag": "v1"}}})
	if len(remove.body["imageIds"].([]any)) != 1 || !strings.Contains(remove.raw, "ImageReferencedByManifestList") {
		t.Fatalf("BatchDeleteImage: %s", remove.raw)
	}
	c.want(c.send("GET", "/v2/shop/users/manifests/v1", "", nil), 404, "MANIFEST_UNKNOWN")
	c.want(c.send("HEAD", "/v2/shop/users/blobs/"+base.Digest, "", nil), 200, "")
	expect(t, c.json1("ecr", "BatchDeleteImage", map[string]any{"repositoryName": "shop/users", "imageIds": []any{map[string]any{"imageTag": "all"}, map[string]any{"imageDigest": ecrDigest(second)}}}), 200, "")
	c.want(c.send("HEAD", "/v2/shop/users/blobs/"+layer.Digest, "", nil), 404, "")

	c.want(c.send("PUT", "/v2/shop/users/manifests/v1", ecrDockerImage, first), 400, "MANIFEST_BLOB_UNKNOWN")
	c.layer("shop/users", []byte(`{"os":"linux"}`))
	c.layer("shop/users", big)
	c.want(c.send("PUT", "/v2/shop/users/manifests/v1", ecrDockerImage, first), 201, "")
	expect(t, c.json1("ecr", "DeleteRepository", map[string]any{"repositoryName": "shop/users"}), 400, "RepositoryNotEmptyException")
	expect(t, c.json1("ecr", "DeleteRepository", map[string]any{"repositoryName": "shop/users", "force": true}), 200, "")
	expect(t, c.json1("ecr", "DeleteRepository", map[string]any{"repositoryName": "shop/orders"}), 200, "")
	if rows, parts, size := c.blobs(); rows+parts+size != 0 {
		t.Fatalf("deleted repositories leave %d layers, %d parts, %d bytes", rows, parts, size)
	}
}

func TestECRRefusesWhatDoesNotFit(t *testing.T) {
	c := newRegistry(t)
	expect(t, c.json1("ecr", "CreateRepository", map[string]any{"repositoryName": "shop", "imageTagMutability": "IMMUTABLE_WITH_EXCLUSION",
		"imageTagMutabilityExclusionFilters": []any{map[string]any{"filterType": "WILDCARD", "filter": "dev-*"}}}), 200, "")
	config := c.layer("shop", []byte("{}"))
	image := func(note string) []byte {
		return ecrTestManifest(ecrOCIImage, map[string]any{"config": config, "layers": []any{}, "annotations": map[string]string{"n": note}})
	}
	for _, tag := range []string{"v1", "dev-1"} {
		c.want(c.send("PUT", "/v2/shop/manifests/"+tag, ecrOCIImage, image("a")), 201, "")
		c.want(c.send("PUT", "/v2/shop/manifests/"+tag, ecrOCIImage, image("a")), 201, "")
	}
	c.want(c.send("PUT", "/v2/shop/manifests/v1", ecrOCIImage, image("b")), 400, "TAG_INVALID")
	c.want(c.send("PUT", "/v2/shop/manifests/dev-1", ecrOCIImage, image("b")), 201, "")
	c.want(c.send("PUT", "/v2/shop/manifests/"+ecrDigest([]byte("x")), ecrOCIImage, image("c")), 400, "DIGEST_INVALID")
	c.want(c.send("PUT", "/v2/shop/manifests/c", ecrDockerImage, image("c")), 400, "MANIFEST_INVALID")
	c.want(c.send("PUT", "/v2/shop/manifests/c", "application/vnd.docker.distribution.manifest.v1+json", []byte(`{"schemaVersion":1}`)), 400, "MANIFEST_INVALID")
	c.want(c.send("PUT", "/v2/shop/manifests/c", ecrOCIIndex, ecrTestManifest(ecrOCIIndex, map[string]any{"manifests": []ecrDescriptor{{Digest: ecrDigest([]byte("x"))}}})), 400, "do not exist")
	wrong := config
	wrong.Size++
	c.want(c.send("PUT", "/v2/shop/manifests/c", ecrOCIImage, ecrTestManifest(ecrOCIImage, map[string]any{"config": wrong})), 400, "MANIFEST_INVALID")

	// An upload with other bytes than its digest is gone, and so is one that is cancelled.
	start := func() string {
		return c.want(c.send("POST", "/v2/shop/blobs/uploads/?mount="+config.Digest+"&from=other", "", nil), 202, "").Header.Get("Location")
	}
	at := start()
	if r := c.want(c.send("PATCH", at, "", []byte("abc")), 202, ""); r.Header.Get("Range") != "0-2" {
		t.Fatalf("after three bytes the range is %q", r.Header.Get("Range"))
	}
	c.want(c.send("PATCH", at, "", []byte("x"), "Content-Range", "9-9"), 416, "")
	c.want(c.send("PATCH", at, "", []byte("x"), "Content-Range", "3-9"), 416, "")
	c.want(c.send("PATCH", at, "", []byte("x"), "Content-Range", "3-2"), 416, "")
	c.want(c.send("PATCH", at, "", []byte("d"), "Content-Range", "3-3"), 202, "")
	if r := c.want(c.send("GET", at, "", nil), 204, ""); r.Header.Get("Range") != "0-3" {
		t.Fatalf("a client that resumes sees %q", r.Header.Get("Range"))
	}
	c.want(c.send("PUT", at+"?digest="+ecrDigest([]byte("abc")), "", nil), 400, "DIGEST_INVALID")
	c.want(c.send("PATCH", at, "", []byte("e")), 404, "BLOB_UPLOAD_UNKNOWN")
	at = start()
	c.want(c.send("DELETE", at, "", nil), 204, "")
	c.want(c.send("GET", at, "", nil), 404, "BLOB_UPLOAD_UNKNOWN")
	stale := start()
	c.now = c.now.Add(ecrUploadLife + time.Second)
	start()
	c.want(c.send("GET", stale, "", nil), 404, "BLOB_UPLOAD_UNKNOWN")

	// Every request is its own action on the repository.
	digest := ecrDigest(image("a"))
	for _, call := range []struct{ action, method, path string }{
		{"BatchCheckLayerAvailability", "HEAD", "/blobs/" + config.Digest}, {"GetDownloadUrlForLayer", "GET", "/blobs/" + config.Digest},
		{"InitiateLayerUpload", "POST", "/blobs/uploads/"}, {"UploadLayerPart", "PATCH", "/blobs/uploads/x"}, {"CompleteLayerUpload", "PUT", "/blobs/uploads/x?digest=" + digest},
		{"BatchGetImage", "GET", "/manifests/v1"}, {"PutImage", "PUT", "/manifests/new"}} {
		denied := "ecr:" + call.action + " arn:aws:ecr:us-east-1:000000000000:repository/shop"
		c.policy.deny[denied] = true
		text := "DENIED"
		if call.method == "HEAD" {
			text = ""
		}
		c.want(c.send(call.method, "/v2/shop"+call.path, ecrOCIImage, image("new")), 403, text)
		delete(c.policy.deny, denied)
	}
	c.want(c.send("GET", "/v2/none/manifests/v1", "", nil), 404, "NAME_UNKNOWN")
	c.want(c.send("GET", "/v2/shop/tags/list", "", nil), 404, "UNSUPPORTED")
	c.want(c.send("DELETE", "/v2/shop/manifests/v1", "", nil), 405, "UNSUPPORTED")

	// The password is the one that the simulator makes for the session.
	expect(t, c.json1("ecr", "GetAuthorizationToken", map[string]any{}), 400, "")
	c.engine.cfg.RegistryPassword = func(_ context.Context, region string) (string, time.Time, error) {
		if region != "us-east-1" {
			return "", time.Time{}, errors.New("another Region")
		}
		return "secret", c.now.Add(time.Hour), nil
	}
	token := c.json1("ecr", "GetAuthorizationToken", map[string]any{})
	expect(t, token, 200, "")
	data := token.body["authorizationData"].([]any)[0].(map[string]any)
	if data["authorizationToken"] != base64.StdEncoding.EncodeToString([]byte("AWS:secret")) || data["proxyEndpoint"] != "https://"+ecrTestHost {
		t.Fatalf("GetAuthorizationToken: %s", token.raw)
	}
	expect(t, c.json1("ecr", "GetAuthorizationToken", map[string]any{"registryIds": []any{"111122223333"}}), 400, "InvalidParameterException")
}

func TestECRStorageLimit(t *testing.T) {
	c := newRegistry(t)
	for _, name := range []string{"team/one", "team/two"} {
		expect(t, c.json1("ecr", "CreateRepository", map[string]any{"repositoryName": name}), 200, "")
	}
	// Exercise the real file-backed accounting without writing four GiB of padding.
	index := ecrTestManifest(ecrOCIIndex, map[string]any{"manifests": []any{}})
	if _, err := c.db.Exec("INSERT INTO aws_ecr_blobs(digest, size) VALUES(?, ?)", ecrDigest(nil), int64(4<<30)-int64(len(index))-1); err != nil {
		t.Fatal(err)
	}
	c.layer("team/one", []byte("a"))
	// One copy fits exactly. The other repository links to the same bytes.
	for _, name := range []string{"team/one", "team/two"} {
		c.want(c.send("PUT", "/v2/"+name+"/manifests/v1", ecrOCIIndex, index), 201, "")
	}
	at := c.want(c.send("POST", "/v2/team/two/blobs/uploads/", "", nil), 202, "").Header.Get("Location")
	c.want(c.send("PATCH", at, "", []byte("b")), 403, "4096 MiB")
	c.want(c.send("PUT", "/v2/team/two/manifests/v2", ecrOCIIndex, append(index, ' ')), 403, "4096 MiB")
	c.want(c.send("GET", "/v2/team/two/manifests/v2", "", nil), 404, "MANIFEST_UNKNOWN")
	expect(t, c.json1("ecr", "DeleteRepository", map[string]any{"repositoryName": "team/one", "force": true}), 200, "")
	c.want(c.send("GET", "/v2/team/two/manifests/v1", "", nil), 200, "")
	c.want(c.send("PATCH", at, "", []byte("b")), 202, "")
	expect(t, c.json1("ecr", "DeleteRepository", map[string]any{"repositoryName": "team/two", "force": true}), 200, "")
	var left int
	if err := c.db.QueryRow("SELECT count(*) FROM aws_ecr_manifests").Scan(&left); err != nil || left != 0 {
		t.Fatal("unreferenced manifests", left, err)
	}
}
