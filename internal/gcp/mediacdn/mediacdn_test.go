package mediacdn

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/storage"
)

type subject struct{}

const project = "tenkacloud-local"

// TestServiceRoutesSignsAndCachesTheObjectsOfALocalBucket configures the three
// resources and sends requests to the local path of the service.
func TestServiceRoutesSignsAndCachesTheObjectsOfALocalBucket(t *testing.T) {
	opened, err := core.New(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	db, now := opened.Database(), time.Unix(1_800_000_000, 0)
	who := func(ctx context.Context) (string, bool) { s, _ := ctx.Value(subject{}).(string); return s, s != "" }
	objects, err := storage.NewProjectHandler(db, storage.FactoryConfig{Environment: "test", ExtractSubject: who,
		Projects: []storage.ProjectBinding{{Project: storage.Project{ID: project, Number: "100000000001"}, OwnerSubject: "owner"}}})
	if err != nil {
		t.Fatal(err)
	}
	api, err := catalog.New(db, catalog.Config{Project: project, ProjectNumber: "100000000001", Owner: "owner", Locations: []string{"global"}, Subject: who}, catalog.APIs())
	if err != nil {
		t.Fatal(err)
	}
	cdn, err := New(db, Config{Project: project, Owner: "owner", Subject: who, Now: func() time.Time { return now },
		Object: func(ctx context.Context, bucket, name string) (Object, error) {
			o, err := storage.ServeProjectObject(ctx, db, "test", project, bucket, name, 1<<20)
			if errors.Is(err, storage.ErrObjectNotFound) {
				err = ErrNoObject
			}
			return Object{o.Data, o.ContentType, `"` + o.ETag + `"`, o.Updated}, err
		},
		Record: func(tx *sql.Tx, name, location string, op map[string]any) error {
			return catalog.RecordOperation(tx, "networkservices", name, location, op)
		}})
	if err != nil {
		t.Fatal(err)
	}
	cookie := ""
	// call checks the code of a reply and that its headers and body have the parts.
	call := func(handler http.Handler, as, method, path, body string, code int, parts ...string) string {
		t.Helper()
		r, w := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Cookie", cookie)
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), subject{}, as)))
		reply := fmt.Sprintf("%v %s", w.Header(), w.Body)
		for _, part := range parts {
			if !strings.Contains(reply, part) {
				t.Errorf("%s %s has no %q", method, path, part)
			}
		}
		if w.Code != code || t.Failed() {
			t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, reply, code)
		}
		return w.Body.String()
	}
	const root, svc = "/networkservices/v1/projects/" + project + "/locations/global/", "edgeCacheServices/svc"
	upload := func(data string) {
		call(objects, "owner", "POST", "/upload/storage/v1/b/films/o?uploadType=media&name=hls%2Fen%2Fa.ts", data, 200)
	}
	call(objects, "owner", "POST", "/storage/v1/b?project="+project, `{"name":"films"}`, 200)
	upload("first")
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"edgeCacheOrigins?edgeCacheOriginId=films": `{"originAddress":"gs://films"}`,
		"edgeCacheOrigins?edgeCacheOriginId=alone": `{"originAddress":"origin.example.com"}`,
		"edgeCacheKeysets?edgeCacheKeysetId=keys":  `{"publicKeys":[{"id":"k1","value":"` + base64.RawURLEncoding.EncodeToString(public) + `"}]}`,
	} {
		call(cdn, "owner", "POST", root+path, body, 200, `"done":true`)
	}
	call(cdn, "owner", "POST", root+"edgeCacheOrigins?edgeCacheOriginId=far", `{"originAddress":"origin.example.com","failoverOrigin":"films"}`, 200)
	created := call(cdn, "owner", "POST", root+"edgeCacheServices?edgeCacheServiceId=svc", `{"routing":{"hostRules":[{"hosts":["*.example.com"],"pathMatcher":"m"}],"pathMatchers":[{"name":"m","routeRules":[
	 {"priority":9,"matchRules":[{"prefixMatch":"/"}],"origin":"films"},
	 {"priority":1,"matchRules":[{"pathTemplateMatch":"/{lang}/{kind}/{file=**}"}],"origin":"films","routeAction":{"urlRewrite":{"pathTemplateRewrite":"/{kind}/{lang}/{file}"},"cdnPolicy":{"cacheMode":"FORCE_CACHE_ALL","defaultTtl":"60s"}},"headerAction":{"responseHeadersToAdd":[{"headerName":"x-cache","headerValue":"{cdn_cache_status}"}]}},
	 {"priority":"2","matchRules":[{"prefixMatch":"/far/"}],"origin":"far","routeAction":{"urlRewrite":{"pathPrefixRewrite":"/hls/en/"}}},
	 {"priority":3,"matchRules":[{"fullPathMatch":"/alone"}],"origin":"alone"},
	 {"priority":4,"matchRules":[{"prefixMatch":"/old/"}],"urlRedirect":{"prefixRedirect":"/new/","redirectResponseCode":"FOUND"}},
	 {"priority":5,"matchRules":[{"prefixMatch":"/vip/"}],"origin":"films","routeAction":{"urlRewrite":{"pathPrefixRewrite":"/hls/en/"},"cdnPolicy":{"signedRequestMode":"REQUIRE_SIGNATURES","signedRequestKeyset":"keys"}}}]}]}}`, 200)
	var operation struct{ Name string }
	_ = json.Unmarshal([]byte(created), &operation)
	call(api, "owner", "GET", "/networkservices/v1/"+operation.Name, "", 200, svc)

	get := func(path string, code int, parts ...string) {
		t.Helper()
		call(cdn, "player", "GET", "/edgecache/svc/media.example.com"+path, "", code, parts...)
	}
	get("/en//hls/x/../a.ts?b=2&a=1", 200, "X-Cache:["+miss, "first")
	upload("second")
	get("/en/hls/a.ts?a=1&b=2", 200, "X-Cache:["+hit, "first", "Age:[0]", "public,max-age=60")
	call(cdn, "owner", "POST", root+svc+":invalidateCache", `{"path":"/en/*","cacheTags":["origin=films"]}`, 200)
	get("/en/hls/a.ts?a=1&b=2", 200, miss, "second")
	now = now.Add(time.Minute)
	get("/en/hls/a.ts?a=1&b=2", 200, miss, "second")
	get("/none", 404, uncached, "NoSuchKey")
	get("/far/a.ts", 200, uncached, "second")
	get("/alone", 502, "contacts no other origin")
	get("/old/x?q=1", 302, "Location:["+DataPlanePrefix+"svc/media.example.com/new/x?q=1", "http://media.example.com/new/x?q=1")
	const site = "https://media.example.com"
	sign := func(text, separator string) string {
		return strings.TrimPrefix(text+separator+"Signature="+base64.RawURLEncoding.EncodeToString(ed25519.Sign(private, []byte(text))), site)
	}
	until := func(at time.Time) string { return fmt.Sprintf("Expires=%d&KeyName=keys", at.Unix()) }
	soon := until(now.Add(time.Hour))
	prefix := "URLPrefix=" + base64.RawURLEncoding.EncodeToString([]byte(site+"/vip/a")) + "&" + soon
	get("/vip/a.ts", 403, "no signature")
	get("/vip/a.ts?"+sign(prefix, "&"), 200, "second")
	get("/vip/b.ts?"+sign(prefix, "&"), 403, "does not cover")
	get(sign(site+"/vip/a.ts?"+soon, "&"), 200, "second")
	get(sign(site+"/vip/a.ts?"+until(now.Add(-time.Hour)), "&"), 403, "expired")
	get(sign(site+"/vip/edge-cache-token="+soon, "&")+"/a.ts", 200, "second")
	cookie = "Edge-Cache-Cookie=" + sign(strings.ReplaceAll(prefix, "&", ":"), ":")
	get("/vip/a.ts", 200, "second")

	// The answer of a route with a policy is still a hit after the policy is gone.
	call(cdn, "owner", "PATCH", root+svc+"?updateMask=routing", `{"routing":{"hostRules":[{"hosts":["*"],"pathMatcher":"m"}],"pathMatchers":[{"name":"m","routeRules":[{"priority":1,"matchRules":[{"prefixMatch":"/"}],"origin":"films"}]}]}}`, 200)
	get("/en/hls/a.ts?a=1&b=2", 200, "Cache:["+hit, "second", "public,max-age=60")
	// A key counts for the size of the cache, also without a body.
	for i := range 40 {
		cdn.cache.put(&entry{service: -1, key: fmt.Sprint(i), path: strings.Repeat("p", 1<<20)}, cdn.cache.epoch)
	}
	if n := cdn.cache.used.Len(); n > 32 {
		t.Errorf("the cache holds %d paths of 1 MiB", n)
	}

	call(cdn, "", "GET", "/edgecache/svc/media.example.com/none", "", 401)
	call(cdn, "player", "GET", root+"edgeCacheServices/none", "", 403, "networkservices.edgeCacheServices.get")
	call(cdn, "owner", "PATCH", root+svc, `{"requireTls":true}`, 400, "EdgeCacheService.requireTls is not supported")
	call(cdn, "owner", "DELETE", root+"edgeCacheOrigins/films", "", 400, "FAILED_PRECONDITION")
	call(cdn, "owner", "DELETE", root+svc, "", 200, "protobuf.Empty")
	call(cdn, "owner", "DELETE", root+"edgeCacheKeysets/keys", "", 200)
}
