package mediacdn

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

// cdnRequest sends a request as a subject, with headers as "Name: value".
type cdnRequest func(code int, as, method, path, body, want string, headers ...string) string

func newCDN(t *testing.T, now *time.Time) cdnRequest {
	t.Helper()
	db := storagefault.Open(t)
	cdn, err := New(db.DB, Config{Project: project, Owner: "owner", Now: func() time.Time { return *now },
		Subject: func(ctx context.Context) (string, bool) { s, _ := ctx.Value(subject{}).(string); return s, s != "" },
		Object: func(_ context.Context, bucket, name string) (Object, error) {
			if name != "a.ts" {
				return Object{}, ErrNoObject
			}
			return Object{[]byte("of " + bucket), "video/mp2t", `"1"`, *now}, nil
		},
		Record: func(*sql.Tx, string, string, map[string]any) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	return func(code int, as, method, path, body, want string, headers ...string) string {
		t.Helper()
		r, w := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body)), httptest.NewRecorder()
		r.Header.Set("Content-Type", "application/json")
		for _, header := range headers {
			name, value, _ := strings.Cut(header, ": ")
			r.Header.Set(name, value)
		}
		r = r.WithContext(context.WithValue(r.Context(), subject{}, as))
		if strings.HasPrefix(path, "/edgecache/") || strings.HasSuffix(path, ":invalidateCache") {
			cdn.ServeHTTP(w, r) // the cache is in memory, where nothing undoes an attempt
		} else {
			db.Serve(cdn, w, r)
		}
		reply := fmt.Sprintf("%v %s", w.Header(), w.Body)
		if w.Code != code || !strings.Contains(reply, want) {
			t.Errorf("%s %s %.300s: %d %.500s, want %d with %s", method, path, body, w.Code, reply, code, want)
		}
		return w.Body.String()
	}
}

const (
	root   = "/networkservices/v1/projects/" + project + "/locations/global/"
	player = edgePrefix + "svc/media.example.com"
)

// serviceOf is a service whose one path matcher has these route rules.
func serviceOf(rules ...string) string {
	return `{"routing":{"hostRules":[{"hosts":["*"],"pathMatcher":"m"}],"pathMatchers":[{"name":"m","routeRules":[` + strings.Join(rules, ",") + `]}]}}`
}

// The three resources take only what the simulator can do.
func TestResourcesAreChecked(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	send := newCDN(t, &now)
	key := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	send(200, "owner", "POST", root+"edgeCacheKeysets?edgeCacheKeysetId=keys", `{"publicKeys":[{"id":"k","value":"`+key+`"}]}`, `"done":true`)
	send(200, "owner", "POST", root+"edgeCacheOrigins?edgeCacheOriginId=films", `{"originAddress":"films.storage.googleapis.com","labels":{"team":"video"}}`, `"done":true`)
	send(200, "owner", "POST", root+"edgeCacheOrigins?edgeCacheOriginId=more", `{"originAddress":"gs://more"}`, `"done":true`)
	page := send(200, "owner", "GET", root+"edgeCacheOrigins?pageSize=1", "", `"team":"video"`)
	_, token, _ := strings.Cut(page, `"nextPageToken":"`)
	token, _, _ = strings.Cut(token, `"`)
	send(200, "owner", "GET", root+"edgeCacheOrigins?pageToken="+token, "", "gs://more")
	send(200, "owner", "GET", root+"edgeCacheOrigins/films", "", "films.storage.googleapis.com")
	for _, step := range []struct {
		code                     int
		method, path, body, want string
	}{
		{400, "GET", "edgeCacheOrigins?pageToken=x", "", "pageToken is not a token of this list."},
		{400, "GET", "edgeCacheOrigins?pageSize=-1", "", "pageSize must not be negative."},
		{400, "GET", "edgeCacheOrigins?why=1", "", "is repeated or not one of this method."},
		{404, "GET", "edgeCacheOrigins/none", "", "NOT_FOUND"},
		{404, "DELETE", "edgeCacheOrigins/none", "", "NOT_FOUND"},
		{409, "POST", "edgeCacheOrigins?edgeCacheOriginId=films", `{"originAddress":"gs://films"}`, "ALREADY_EXISTS"},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=1", `{"originAddress":"gs://films"}`, "edgeCacheOriginId must have 1 to 64 letters"},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"gs://A"}`, "does not name a valid Cloud Storage bucket."},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"10.0.0.1"}`, "must be publicly routable"},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"https://example.com"}`, "a fully qualified domain name"},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"gs://films","maxAttempts":5}`, "maxAttempts must be from 1 to 4."},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"gs://films","retryConditions":["ALWAYS"]}`, "retryConditions can have CONNECT_FAILURE"},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"gs://films","failoverOrigin":"x"}`, "failoverOrigin cannot be the origin itself."},
		{404, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"gs://films","failoverOrigin":"none"}`, "which does not exist."},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"gs://films","failoverOrigin":"a/b"}`, "must be the name of one of the edgeCacheOrigins"},
		{400, "POST", "edgeCacheOrigins?edgeCacheOriginId=x", `{"originAddress":"gs://films","labels":{"Team":"x"}}`, "A label has a key and a value"},
		{400, "PATCH", "edgeCacheOrigins/films?updateMask=createTime", `{}`, "is not a field of the resource that the simulator can change."},
		{400, "PATCH", "edgeCacheOrigins/films", `{"name":"other"}`, "name must be the name of the resource of the request."},
		{400, "POST", "edgeCacheKeysets?edgeCacheKeysetId=x", `{"publicKeys":[{"id":"1","value":"` + key + `"}]}`, "publicKeys[0].id must have"},
		{400, "POST", "edgeCacheKeysets?edgeCacheKeysetId=x", `{"publicKeys":[{"id":"k","value":"short"}]}`, "publicKeys[0].value must be the 32 bytes"},
		{400, "POST", "edgeCacheKeysets?edgeCacheKeysetId=x", `{"publicKeys":[]}`, "publicKeys must have 1 to 3 entries."},
		{400, "POST", "edgeCacheKeysets?edgeCacheKeysetId=x", `{"publicKeys":[{"id":"k","value":"` + key + `"},{"id":"k","value":"` + key + `"}]}`, "twice."},
	} {
		send(step.code, "owner", step.method, root+step.path, step.body, step.want)
	}
	send(400, "owner", "GET", strings.Replace(root, "global", "asia-northeast1", 1)+"edgeCacheOrigins", "", "are in the location global.")
	send(400, "owner", "DELETE", root+"edgeCacheOrigins/more", "{}", "The request body must be empty.")

	const all = `"priority":1,"matchRules":[{"prefixMatch":"/"}]`
	policy := func(text string) string {
		return `{` + all + `,"origin":"films","routeAction":{"cdnPolicy":{` + text + `}}}`
	}
	redirect := func(text string) string { return `{` + all + `,"urlRedirect":{` + text + `}}` }
	for rule, want := range map[string]string{
		`{"priority":1000,"matchRules":[{"prefixMatch":"/"}],"origin":"films"}`: "priority must be a number from 1 to 999",
		`{"priority":1,"matchRules":[],"origin":"films"}`:                       "matchRules must have 1 to 5 entries.",
		`{"priority":1,"matchRules":[{}],"origin":"films"}`:                     "exactly one of prefixMatch, fullPathMatch and pathTemplateMatch.",
		`{"priority":1,"matchRules":[{"prefixMatch":"x"}],"origin":"films"}`:    "must begin with / and be a path",
		`{` + all + `}`: "must have exactly one of origin and urlRedirect.",
		`{` + all + `,"origin":"films","routeMethods":{"allowedMethods":["POST"]}}`:                                                     "allowedMethods can name GET, HEAD and OPTIONS here.",
		`{` + all + `,"origin":"films","routeMethods":{"allowedMethods":[]}}`:                                                           "allowedMethods must have 1 to 3 entries.",
		`{` + all + `,"origin":"films","routeMethods":{"allowedMethods":["GET","GET"]}}`:                                                "twice.",
		`{` + all + `,"urlRedirect":{"hostRedirect":"a.example.com"},"routeAction":{"cdnPolicy":{}}}`:                                   "routeAction has no effect on a redirect.",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/{a}","ignoreCase":true}],"origin":"films"}`:                                 "ignoreCase applies to prefixMatch and fullPathMatch only.",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/x{a}"}],"origin":"films"}`:                                                  "pathTemplateMatch",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/a*"}],"origin":"films"}`:                                                    "can have * and ** only at the beginning",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/{a}/{a}"}],"origin":"films"}`:                                               "must give each variable its own name",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/a?b"}],"origin":"films"}`:                                                   "must be a path as it is written in a URL",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"` + strings.Repeat("/*", 11) + `"}],"origin":"films"}`:                       "can have at most 10 operators.",
		`{"priority":1,"matchRules":[{"prefixMatch":"/","headerMatches":[{"headerName":"a b","presentMatch":true}]}],"origin":"films"}`: "headerName must be the name of a header, or :method.",
		`{"priority":1,"matchRules":[{"prefixMatch":"/","headerMatches":[{"headerName":"a"}]}],"origin":"films"}`:                       "exactly one of exactMatch, prefixMatch, suffixMatch and presentMatch",
		`{"priority":1,"matchRules":[{"prefixMatch":"/","queryParameterMatches":[{"name":"","presentMatch":true}]}],"origin":"films"}`:  "must have 1 to 32 characters.",
		`{"priority":1,"matchRules":[{"prefixMatch":"/","queryParameterMatches":[{"name":"q"}]}],"origin":"films"}`:                     "exactly one of exactMatch and presentMatch",
		`{` + all + `,"origin":"films","headerAction":{"responseHeadersToAdd":[{"headerName":"a b","headerValue":"x"}]}}`:               "is not the name of a header that a route can change",
		`{` + all + `,"origin":"films","headerAction":{"responseHeadersToAdd":[{"headerName":"x-a","headerValue":"é"}]}}`:               "must have printable ASCII characters.",
		`{` + all + `,"origin":"films","headerAction":{"responseHeadersToAdd":[{"headerName":"x-a","headerValue":"{client_city}"}]}}`:   "the simulator has no value for {client_city}",
		`{` + all + `,"origin":"films","headerAction":{"requestHeadersToRemove":[{"headerName":"x-simulator-a"}]}}`:                     "is not the name of a header that a route can change",
		redirect(`"redirectResponseCode":"NEVER","hostRedirect":"a.example.com"`):                                                       "redirectResponseCode is not one of",
		redirect(`"hostRedirect":"A"`):                        "hostRedirect must be a lowercase host name.",
		redirect(`"pathRedirect":"/a","prefixRedirect":"/b"`): "only one of pathRedirect and prefixRedirect.",
		redirect(`"pathRedirect":"a"`):                        "pathRedirect must begin with /",
		`{"priority":1,"matchRules":[{"fullPathMatch":"/a"}],"urlRedirect":{"prefixRedirect":"/b"}}`:                                              "prefixRedirect replaces a prefixMatch",
		`{` + all + `,"origin":"films","routeAction":{"urlRewrite":{}}}`:                                                                          "exactly one of pathPrefixRewrite and pathTemplateRewrite.",
		`{` + all + `,"origin":"films","routeAction":{"urlRewrite":{"pathTemplateRewrite":"/a"}}}`:                                                "pathTemplateRewrite needs pathTemplateMatch",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/{a}"}],"origin":"films","routeAction":{"urlRewrite":{"pathPrefixRewrite":"/"}}}`:      "pathPrefixRewrite needs prefixMatch or fullPathMatch",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/{a}"}],"origin":"films","routeAction":{"urlRewrite":{"pathTemplateRewrite":"a"}}}`:    "must be a path of at most 255 characters",
		`{"priority":1,"matchRules":[{"pathTemplateMatch":"/{a}"}],"origin":"films","routeAction":{"urlRewrite":{"pathTemplateRewrite":"/{b}"}}}`: "which a pathTemplateMatch of the route does not capture.",
		policy(`"cacheMode":"SOMETIMES"`):                                                            "cacheMode is not one of",
		policy(`"cacheMode":"BYPASS_CACHE","defaultTtl":"1s"`):                                       "the other cache modes take none",
		policy(`"defaultTtl":"1m"`):                                                                  "must be a duration in whole seconds",
		policy(`"defaultTtl":"60s","maxTtl":"30s"`):                                                  "cannot be greater than maxTtl",
		policy(`"defaultTtl":"60s","clientTtl":"90s"`):                                               "clientTtl cannot be greater than",
		policy(`"negativeCachingPolicy":{"404":"1s"}`):                                               "negativeCachingPolicy needs negativeCaching.",
		policy(`"negativeCaching":true,"negativeCachingPolicy":{"200":"1s"}`):                        "negativeCachingPolicy can name these status codes",
		policy(`"negativeCaching":true,"negativeCachingPolicy":{"404":""}`):                          "negativeCachingPolicy.404 must be a duration",
		policy(`"signedRequestKeyset":"keys"`):                                                       "need the signedRequestMode REQUIRE_SIGNATURES.",
		policy(`"signedRequestMode":"REQUIRE_SIGNATURES"`):                                           "needs a signedRequestKeyset.",
		policy(`"signedRequestMode":"REQUIRE_TOKENS"`):                                               "The simulator does not validate tokens.",
		policy(`"cacheKeyPolicy":{"includedQueryParameters":["a"],"excludedQueryParameters":["b"]}`): "only one of excludeQueryString",
		policy(`"cacheKeyPolicy":{"includedQueryParameters":[""]}`):                                  "the name of a query parameter must have",
		policy(`"cacheKeyPolicy":{"includedHeaderNames":["access-control-max-age"]}`):                "cannot be in a cache key.",
		policy(`"cacheKeyPolicy":{"includedCookieNames":["edge-cache-a"]}`):                          "cannot be in a cache key.",
		policy(`"cacheKeyPolicy":{"includedCookieNames":["a","b","c","d"]}`):                         "includedCookieNames must have 0 to 3 entries.",
	} {
		send(400, "owner", "POST", root+"edgeCacheServices?edgeCacheServiceId=svc", serviceOf(rule), want)
	}
	for body, want := range map[string]string{
		`{"routing":{"hostRules":[],"pathMatchers":[]}}`:                                    "routing.hostRules must have 1 to 50 entries.",
		strings.Replace(serviceOf(policy("")), `"name":"m"`, `"name":"1"`, 1):               "name must be a name of 1 to 64 letters",
		strings.Replace(serviceOf(policy("")), `"pathMatcher":"m"`, `"pathMatcher":"x"`, 1): "does not name one of routing.pathMatchers.",
		strings.Replace(serviceOf(policy("")), `["*"]`, `["A"]`, 1):                         "is not a lowercase host name",
		strings.Replace(serviceOf(policy("")), `["*"]`, `["a.*","a.*"]`, 1):                 "twice.",
	} {
		send(400, "owner", "POST", root+"edgeCacheServices?edgeCacheServiceId=svc", body, want)
	}
}

// The policy of a route decides who is answered and what the cache keeps.
func TestRoutesFollowTheirPolicy(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	send := newCDN(t, &now)
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	other := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	for _, step := range [][2]string{
		{"edgeCacheKeysets?edgeCacheKeysetId=keys", `{"publicKeys":[{"id":"o","value":"` + other + `"},{"id":"k","value":"` + base64.RawURLEncoding.EncodeToString(public) + `"}]}`},
		{"edgeCacheOrigins?edgeCacheOriginId=films", `{"originAddress":"gs://films"}`},
		{"edgeCacheOrigins?edgeCacheOriginId=backup", `{"originAddress":"gs://backup","failoverOrigin":"films","maxAttempts":2,"retryConditions":["HTTP_5XX","GATEWAY_ERROR","RETRIABLE_4XX","FORBIDDEN","NOT_FOUND"]}`},
	} {
		send(200, "owner", "POST", root+step[0], step[1], `"done":true`)
	}
	rule := func(priority int, match, rest string) string {
		return fmt.Sprintf(`{"priority":%d,"matchRules":[{%s}],%s}`, priority, match, rest)
	}
	to := func(prefix, policy string) string {
		return `"origin":"films","routeAction":{"urlRewrite":{"pathPrefixRewrite":"` + prefix + `"},"cdnPolicy":{` + policy + `}}`
	}
	const keep = `"cacheMode":"FORCE_CACHE_ALL","defaultTtl":"60s"`
	send(200, "owner", "POST", root+"edgeCacheServices?edgeCacheServiceId=svc", serviceOf(
		rule(1, `"prefixMatch":"/key/","queryParameterMatches":[{"name":"v","exactMatch":"1"}],"headerMatches":[{"headerName":"x-kind","prefixMatch":"fi","invertMatch":false},{"headerName":"x-kind","suffixMatch":"lm"},{"headerName":":method","exactMatch":"GET"}]`,
			to("/", keep+`,"clientTtl":"30s","cacheKeyPolicy":{"includeProtocol":true,"excludeHost":true,"includedQueryParameters":["v"],"includedHeaderNames":["x-kind"],"includedCookieNames":["who"]}`)),
		rule(2, `"prefixMatch":"/KEEP/","ignoreCase":true`, to("/", keep+`,"negativeCaching":true`)),
		rule(3, `"prefixMatch":"/some/"`, to("/", keep+`,"negativeCaching":true,"negativeCachingPolicy":{"404":"5s"}`)),
		rule(4, `"prefixMatch":"/other/"`, to("/", keep+`,"negativeCaching":true,"negativeCachingPolicy":{"403":"5s"}`)),
		rule(5, `"prefixMatch":"/pass/"`, to("/", `"cacheMode":"BYPASS_CACHE"`)),
		rule(6, `"prefixMatch":"/backup/"`, `"origin":"backup","routeAction":{"urlRewrite":{"pathPrefixRewrite":"/no/"}}`),
		rule(7, `"prefixMatch":"/get/"`, `"origin":"films","routeMethods":{"allowedMethods":["GET"]}`),
		rule(8, `"prefixMatch":"/all/"`, `"origin":"films","routeMethods":{"allowedMethods":["GET","OPTIONS"]}`),
		rule(9, `"prefixMatch":"/go/"`, `"urlRedirect":{"hostRedirect":"new.example.com","pathRedirect":"/there","stripQuery":true}`),
		rule(10, `"prefixMatch":"/vip/"`, to("/", `"signedRequestMode":"REQUIRE_SIGNATURES","signedRequestKeyset":"keys","signedRequestMaximumExpirationTtl":"3600s"`)),
		rule(11, `"prefixMatch":"/head/"`, to("/", keep)+`,"headerAction":{"requestHeadersToAdd":[{"headerName":"cache-control","headerValue":"no-store"}],"responseHeadersToAdd":[{"headerName":"x-host","headerValue":"{host}"},{"headerName":"x-host","headerValue":"b"}],"responseHeadersToRemove":[{"headerName":"x-none"}]}`),
	), `"done":true`)

	get := func(code int, path, want string, headers ...string) {
		t.Helper()
		send(code, "player", "GET", player+path, "", want, headers...)
	}
	get(200, "/key/a.ts?v=1&w=1", "Cache:["+miss, "X-Kind: film", "Cookie: who=a")
	get(200, "/key/a.ts?v=1&w=2", "Cache:["+hit, "X-Kind: film", "Cookie: who=a")
	get(200, "/key/a.ts?v=1", "Cache:["+miss, "X-Kind: film", "Cookie: who=b")
	get(200, "/key/a.ts?v=1", "public,max-age=30", "X-Kind: film", "Cookie: who=b")
	get(404, "/key/a.ts?v=2", "No route rule of the path matcher m matches", "X-Kind: film")
	get(404, "/key/a.ts?v=1", "No route rule of the path matcher m matches", "X-Kind: file")
	get(404, "/key/a.ts?v=1", "No route rule of the path matcher m matches")
	get(200, "/keep/a.ts", "Cache:["+uncached, "Cache-Control: max-age=0, no-store")
	get(200, "/keep/a.ts", "The request has an Authorization header", "Authorization: Bearer x")
	get(200, "/keep/a.ts", "Cache:["+miss)
	get(404, "/keep/none", "Cache:["+miss)
	get(404, "/keep/none", "Cache:["+hit)
	get(404, "/some/no", "public,max-age=5")
	get(404, "/other/not", "negativeCachingPolicy does not name this status code.")
	get(200, "/pass/a.ts", "Cache:["+bypassed)
	get(404, "/backup/a.ts", "NoSuchKey")
	get(301, "/go/x?q=1", "http://new.example.com/there]")
	get(200, "/head/a.ts", "no-store")
	get(200, "/head/a.ts", "X-Host:[media.example.com")
	send(405, "player", "HEAD", player+"/get/a.ts", "", "Allow:[GET]")
	send(501, "player", "OPTIONS", player+"/all/a.ts", "", "does not send OPTIONS")
	send(400, "player", "GET", player+"/all/a.ts", "body", "must not have a body.")
	send(400, "player", "GET", edgePrefix+"svc", "", "Name a service, a host and a path")
	send(404, "player", "GET", edgePrefix+"none/media.example.com/", "", "no Media CDN service of this name.")
	send(431, "player", "GET", player+"/"+strings.Repeat("a", 1<<14), "", "at most 16 KiB.")

	const site = "http://media.example.com"
	sign := func(text string) string {
		return strings.TrimPrefix(text+"&Signature="+base64.RawURLEncoding.EncodeToString(ed25519.Sign(private, []byte(text))), site)
	}
	until := func(seconds int) string {
		return fmt.Sprintf(site+"/vip/a.ts?Expires=%d&KeyName=keys", now.Unix()+int64(seconds))
	}
	ranges := func(text string) string { return "&IPRanges=" + base64.RawURLEncoding.EncodeToString([]byte(text)) }
	get(200, sign(until(60)), "of films")
	get(403, strings.Replace(sign(until(60)), "a.ts", "b.ts", 1), "No public key of the keyset verifies")
	get(403, sign(strings.Replace(until(60), "keys", "other", 1)), "KeyName is not the name of the keyset")
	get(403, sign(until(7200)), "expires later than signedRequestMaximumExpirationTtl")
	get(200, sign(until(60)+"&HeaderName=x-user&HeaderValue=a"), "of films", "X-User: a")
	get(403, sign(until(60)+"&HeaderName=x-user&HeaderValue=a"), "does not have the signed header.", "X-User: b")
	get(200, sign(until(60)+ranges("10.0.0.0/8,192.0.2.0/24")), "of films")
	get(403, sign(until(60)+ranges("10.0.0.0/8")), "not in the signed IPRanges.")
	get(403, "/vip/a.ts", "malformed", "Cookie: Edge-Cache-Cookie=Expires=1:KeyName=keys:Signature=x")

	for body, want := range map[string]string{
		`{}`:                     "Name what to invalidate",
		`{"host":"A"}`:           "host must be a lowercase host name",
		`{"path":"a"}`:           "path must begin with /",
		`{"cacheTags":["film"]}`: "cacheTags can have status=CODE",
		`{"cacheTags":["a","a","a","a","a","a","a","a","a","a","a"]}`: "cacheTags must have 0 to 10 entries.",
	} {
		send(400, "owner", "POST", root+"edgeCacheServices/svc:invalidateCache", body, want)
	}
	for _, body := range []string{`{"cacheTags":["status=404"]}`, `{"cacheTags":["content-type=video/mp2t"]}`} {
		send(200, "owner", "POST", root+"edgeCacheServices/svc:invalidateCache", body, "{}")
	}
	get(200, "/keep/a.ts", "Cache:["+miss)
	get(404, "/keep/none", "Cache:["+miss)
	for range 8 {
		send(200, "owner", "POST", root+"edgeCacheServices/svc:invalidateCache", `{"host":"*.example.com"}`, "{}")
	}
	send(429, "owner", "POST", root+"edgeCacheServices/svc:invalidateCache", `{"path":"/*"}`, "at most 10 invalidations per minute.")
}
