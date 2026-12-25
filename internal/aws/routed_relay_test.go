package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// signedAs signs a request as an AWS SDK does. It shares no code with the
// simulator's own path and query rules: the caller states the expected form.
func signedAs(key, secret, service, method, target, canonicalPath, canonicalQuery string, headers map[string]string, body []byte) *http.Request {
	now := time.Now().UTC()
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	r.Host = "127.0.0.1:4566"
	if len(body) == 0 {
		r.Body = http.NoBody // an SDK states the length 0
	}
	r.URL.Scheme, r.URL.Host = "", ""
	r.Header.Set("X-Amz-Date", now.Format("20060102T150405Z"))
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	names := []string{"host"}
	for name := range r.Header {
		names = append(names, strings.ToLower(name))
	}
	slices.Sort(names)
	digest := sha256.Sum256(body)
	payload := hex.EncodeToString(digest[:])
	if stated := r.Header.Get("X-Amz-Content-Sha256"); stated != "" {
		payload = stated
	}
	signHeaders(r, key, secret, service, now.Format("20060102"), canonicalPath, canonicalQuery, payload, names)
	return r
}

// signHeaders signs with any list of headers and any day, valid or not.
func signHeaders(r *http.Request, key, secret, service, day, path, query, payload string, names []string) sdkSignature {
	s := sdkSignature{key: key, service: service, region: "us-east-1", date: day, headers: strings.Join(names, ";")}
	s.scope = s.date + "/us-east-1/" + service + "/aws4_request"
	mac := signatureMAC(s, secret, r.Header.Get("X-Amz-Date"), r.Method, path, query, signedHeaderBlock(r, names), payload)
	s.signature = hex.EncodeToString(mac)
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", key, s.scope, s.headers, mac))
	return s
}

type relayed struct {
	method, uri, body string
	header            http.Header
	host              string
	length            int64
}

// relayFront is a simulator in front of an emulator that records requests.
func relayFront(t *testing.T, services []string, answer http.HandlerFunc) (front *httptest.Server, routes *ServiceRoutes, operator string, seen func() []relayed) {
	t.Helper()
	var mu sync.Mutex
	var requests []relayed
	emulator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, relayed{r.Method, r.RequestURI, string(body), r.Header, r.Host, r.ContentLength})
		mu.Unlock()
		if answer != nil {
			answer(w, r)
		}
	}))
	t.Cleanup(emulator.Close)
	routes = &ServiceRoutes{external: map[string]bool{}, roles: &emulatorRoleGrants{keep: true},
		emulator: &localEmulator{host: emulator.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: emulator.Client().Transport.(*http.Transport)}}
	for _, service := range services {
		routes.external[service] = true
	}
	authority := NewSTSAuthority(strings.Repeat("o", 40))
	front = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if routes.ForwardEmulatorRole(w, r) {
			return
		}
		request, _, err := authority.AuthenticateRouted(r, routes)
		if refusal := (Refusal{}); errors.As(err, &refusal) {
			refusal.Write(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if !routes.Forward(w, request) {
			http.Error(w, "not forwarded", http.StatusTeapot)
		}
	}))
	t.Cleanup(front.Close)
	return front, routes, authority.operator, func() []relayed {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
}

// deliver sends a prepared request over a real connection to the front.
func deliver(t *testing.T, front *httptest.Server, r *http.Request) (int, http.Header, string) {
	t.Helper()
	r.URL.Scheme, r.URL.Host, r.RequestURI = "https", front.Listener.Addr().String(), ""
	client := front.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

func TestTheOwnerReceivesEveryShapeOfRequest(t *testing.T) {
	const jsonMedia = "application/json"
	for name, tc := range map[string]struct {
		service, method, target, path, query string
		headers                              map[string]string
		body                                 string
	}{
		"REST with a query":      {"apigateway", "GET", "/restapis/abc/resources?limit=5&embed=methods", "/restapis/abc/resources", "embed=methods&limit=5", nil, ""},
		"an escaped name":        {"lambda", "GET", "/2015-03-31/functions/arn%3Aaws%3Alambda%3Aus-east-1%3A000000000000%3Afunction%3Aindex/configuration", "/2015-03-31/functions/arn%253Aaws%253Alambda%253Aus-east-1%253A000000000000%253Afunction%253Aindex/configuration", "", nil, ""},
		"an asynchronous call":   {"lambda", "POST", "/2015-03-31/functions/index/invocations?Qualifier=live", "/2015-03-31/functions/index/invocations", "Qualifier=live", map[string]string{"X-Amz-Invocation-Type": "Event", "Content-Type": jsonMedia}, "{}"},
		"a change with DELETE":   {"cloudfront", "DELETE", "/2020-05-31/distribution/E123", "/2020-05-31/distribution/E123", "", map[string]string{"If-Match": "v1"}, ""},
		"a JSON 1.0 protocol":    {"states", "POST", "/", "/", "", map[string]string{"X-Amz-Target": "AWSStepFunctions.StartExecution", "Content-Type": "application/x-amz-json-1.0"}, `{"input":"{}"}`},
		"a Query protocol":       {"sns", "POST", "/", "/", "", map[string]string{"Content-Type": "application/x-www-form-urlencoded; charset=utf-8"}, "Action=ListTopics&Version=2010-03-31"},
		"an object with a space": {"s3", "GET", "/archive/maps/day%20one%2B%E5%9C%B0.tif?response-content-type=image%2Ftiff", "/archive/maps/day%20one%2B%E5%9C%B0.tif", "response-content-type=image%2Ftiff", map[string]string{"X-Amz-Content-Sha256": payloadHash(nil), "Range": "bytes=0-9"}, ""},
		"an empty path segment":  {"s3", "PUT", "/archive//maps", "/archive//maps", "", map[string]string{"X-Amz-Content-Sha256": payloadHash([]byte("x"))}, "x"},
		"a bucket setting":       {"s3", "PUT", "/archive?policy", "/archive", "policy=", map[string]string{"X-Amz-Content-Sha256": payloadHash([]byte("{}"))}, "{}"},
		"a repeated parameter":   {"apigateway", "DELETE", "/tags/x?tagKeys=b&tagKeys=a&tagKeys=a+b", "/tags/x", "tagKeys=a&tagKeys=a%20b&tagKeys=b", nil, ""},
		"unsigned chunks":        {"s3", "PUT", "/archive/log", "/archive/log", "", map[string]string{"X-Amz-Content-Sha256": unsignedTrailer, "Content-Encoding": "aws-chunked", "X-Amz-Trailer": "x-amz-checksum-crc32", "X-Amz-Decoded-Content-Length": "1"}, "1\r\nx\r\n0\r\n\r\n"},
		"an empty object":        {"s3", "PUT", "/archive/empty", "/archive/empty", "", map[string]string{"X-Amz-Content-Sha256": payloadHash(nil)}, ""},
		"an unhashed object":     {"s3", "PUT", "/archive/log", "/archive/log", "", nil, "x"},
		"repeated separators":    {"apigateway", "GET", "/restapis///abc//resources", "/restapis/abc/resources", "", nil, ""},
		"a key operation":        {"kms", "POST", "/", "/", "", map[string]string{"X-Amz-Target": "TrentService.Encrypt", "Content-Type": "application/x-amz-json-1.1"}, "{}"},
		"an unsigned payload":    {"s3", "PUT", "/archive/log", "/archive/log", "", map[string]string{"X-Amz-Content-Sha256": unsignedPayload}, "x"},
	} {
		t.Run(name, func(t *testing.T) {
			front, _, operator, seen := relayFront(t, []string{tc.service}, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Amzn-Requestid", "delivered")
				w.Header().Set("Cache-Control", "max-age=60")
				w.Header().Set("Set-Cookie", "unused=refused")
				w.Header().Set("Content-Security-Policy", "unused")
				w.Header().Set("Keep-Alive", "timeout=5")
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, "answer")
			})
			sent := signedAs("TCSIMOPERATOR", operator, tc.service, tc.method, tc.target, tc.path, tc.query, tc.headers, []byte(tc.body))
			sent.Header.Set("Te", "trailers")
			sent.Header.Set("User-Agent", "") // the Go client then sends none
			status, header, body := deliver(t, front, sent)
			if status != http.StatusAccepted || body != "answer" || header.Get("X-Amzn-Requestid") != "delivered" || header.Get("Cache-Control") != "max-age=60" ||
				header.Get("Set-Cookie") != "" || header.Get("Content-Security-Policy") != "" || header.Get("Keep-Alive") != "" || header.Get("X-Simulator-AWS-Backend") != "aws-emulator" {
				t.Fatal(status, header, body)
			}
			got := seen()[0]
			if got.method != tc.method || got.uri != tc.target || got.body != tc.body || got.length != int64(len(tc.body)) {
				t.Errorf("the owner received %+v", got)
			}
			if got.header.Get("Te") != "" || got.header["User-Agent"] != nil {
				t.Errorf("the owner received headers of the connection or of the simulator: %v", got.header)
			}
			for name, value := range tc.headers {
				if got.header.Get(name) != value {
					t.Errorf("%s = %q", name, got.header.Get(name))
				}
			}
			// The new signature is valid for the emulator's own secret.
			check := httptest.NewRequest(tc.method, tc.target, nil)
			check.Host, check.Header = got.host, got.header
			signature, err := parseScopedSignature(check, &ServiceRoutes{external: map[string]bool{tc.service: true}}, true)
			if err != nil || signature.key != "EMULATORONLY" || strings.Contains(signature.headers, "content-type") != (tc.headers["Content-Type"] != "") {
				t.Fatal(signature, err)
			}
			payload := got.header.Get("X-Amz-Content-Sha256")
			want := signatureMAC(signature, "synthetic", got.header.Get("X-Amz-Date"), tc.method, tc.path, tc.query, signedHeaderBlock(check, strings.Split(signature.headers, ";")), payload)
			if signature.signature != hex.EncodeToString(want) {
				t.Error("the owner cannot verify the new signature")
			}
			if stated := tc.headers["X-Amz-Content-Sha256"]; stated == "" && payload != payloadHash([]byte(tc.body)) {
				t.Error("the owner received another content hash")
			}
		})
	}
}

func TestTheOperatorsSignatureCoversTheRequest(t *testing.T) {
	front, _, operator, seen := relayFront(t, []string{"apigateway", "s3", "lambda"}, nil)
	sign := func(headers map[string]string) *http.Request {
		return signedAs("TCSIMOPERATOR", operator, "apigateway", "POST", "/restapis?mode=import", "/restapis", "mode=import", headers, []byte("{}"))
	}
	if status, _, body := deliver(t, front, sign(nil)); status != 200 {
		t.Fatal(status, body)
	}
	dated := func(offset time.Duration) *http.Request {
		return sign(map[string]string{"X-Amz-Date": time.Now().Add(offset).UTC().Format("20060102T150405Z")})
	}
	unsigned := func(name string) *http.Request {
		r := sign(nil)
		r.Header.Set(name, "text/plain")
		return r
	}
	otherSecret := signedAs("TCSIMOPERATOR", strings.Repeat("x", 40), "apigateway", "GET", "/restapis", "/restapis", "", nil, nil)
	path, query, method, content := sign(nil), sign(nil), sign(nil), sign(nil)
	path.URL.Path, query.URL.RawQuery, method.Method, content.Body = "/account", "mode=overwrite", "PUT", io.NopCloser(strings.NewReader("[]"))
	hash := sign(map[string]string{"X-Amz-Content-Sha256": payloadHash([]byte("[]"))})
	order := sign(nil)
	order.Header.Set("Authorization", strings.Replace(order.Header.Get("Authorization"), "SignedHeaders=host;x-amz-date", "SignedHeaders=x-amz-date;host", 1))
	absent := sign(nil)
	absent.Header.Set("Authorization", strings.Replace(absent.Header.Get("Authorization"), "SignedHeaders=host;x-amz-date", "SignedHeaders=host;x-absent;x-amz-date", 1))
	count := len(seen())
	for name, r := range map[string]*http.Request{
		"another secret": otherSecret, "another path": path, "another query": query, "another method": method, "other content": content, "another content hash": hash,
		"an old signature": dated(-6 * time.Minute), "a future signature": dated(6 * time.Minute),
		"an added media type": unsigned("Content-Type"), "an added target": unsigned("X-Amz-Target"), "unordered headers": order, "an absent header": absent,
	} {
		if status, _, body := deliver(t, front, r); status != http.StatusForbidden || len(seen()) != count {
			t.Errorf("%s: %d %s", name, status, body)
		}
	}
	// The simulator has already begun to forward an object when it can compare
	// its content. The owner must not receive a complete request.
	object := signedAs("TCSIMOPERATOR", operator, "s3", "PUT", "/archive/log", "/archive/log", "", map[string]string{"X-Amz-Content-Sha256": payloadHash([]byte("one"))}, []byte("two"))
	if status, _, _ := deliver(t, front, object); status != http.StatusBadGateway {
		t.Errorf("a changed object: %d", status)
	}
	// The end of that request can still reach the owner.
	removed := signedAs("TCSIMOPERATOR", operator, "s3", "PUT", "/archive/empty", "/archive/empty", "", map[string]string{"X-Amz-Content-Sha256": payloadHash([]byte("one"))}, nil)
	if status, _, _ := deliver(t, front, removed); status != http.StatusForbidden || slices.ContainsFunc(seen(), func(r relayed) bool { return r.uri == "/archive/empty" }) {
		t.Errorf("a removed content: %d", status)
	}
}

// A signature can be correct for a list of headers that protects too little.
func TestACorrectSignatureMustProtectTheRequest(t *testing.T) {
	now := time.Date(2026, 3, 1, 0, 2, 0, 0, time.UTC)
	const stamp, day = "20260301T000200Z", "20260301"
	for name, tc := range map[string]struct {
		stamp, day string
		names      []string
		secret     string
		accepted   bool
	}{
		"complete":                   {stamp, day, []string{"host", "x-amz-date"}, "synthetic", true},
		"five minutes old":           {"20260228T235700Z", "20260228", []string{"host", "x-amz-date"}, "synthetic", true},
		"older":                      {"20260228T235659Z", "20260228", []string{"host", "x-amz-date"}, "synthetic", false},
		"five minutes early":         {"20260301T000700Z", day, []string{"host", "x-amz-date"}, "synthetic", true},
		"earlier":                    {"20260301T000701Z", day, []string{"host", "x-amz-date"}, "synthetic", false},
		"another day":                {stamp, "20260228", []string{"host", "x-amz-date"}, "synthetic", false},
		"no date":                    {"", day, []string{"host", "x-amz-date"}, "synthetic", false},
		"no signed host":             {stamp, day, []string{"accept", "x-amz-date"}, "synthetic", false},
		"no signed date":             {stamp, day, []string{"accept", "host"}, "synthetic", false},
		"one header":                 {stamp, day, []string{"host"}, "synthetic", false},
		"unordered":                  {stamp, day, []string{"x-amz-date", "host"}, "synthetic", false},
		"repeated":                   {stamp, day, []string{"host", "host", "x-amz-date"}, "synthetic", false},
		"an upper-case name":         {stamp, day, []string{"Accept", "host", "x-amz-date"}, "synthetic", false},
		"an empty name":              {stamp, day, []string{"", "host", "x-amz-date"}, "synthetic", false},
		"a header that is not there": {stamp, day, []string{"host", "x-absent", "x-amz-date"}, "synthetic", false},
		"no secret":                  {stamp, day, []string{"host", "x-amz-date"}, "", false},
	} {
		r := httptest.NewRequest("GET", "/restapis", nil)
		r.URL.Scheme, r.URL.Host = "", ""
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Amz-Date", tc.stamp)
		s := signHeaders(r, "TCSIMOPERATOR", tc.secret, "apigateway", tc.day, "/restapis", "", payloadHash(nil), tc.names)
		if err := verifyRelayed(r, s, tc.secret, now); (err == nil) != tc.accepted {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The length counts as signed content although it is not in the headers.
	r := httptest.NewRequest("POST", "/restapis", strings.NewReader("{}"))
	r.URL.Scheme, r.URL.Host = "", ""
	r.Header.Set("X-Amz-Date", stamp)
	s := signHeaders(r, "TCSIMOPERATOR", "synthetic", "apigateway", day, "/restapis", "", payloadHash([]byte("{}")), []string{"content-length", "host", "x-amz-date"})
	if err := verifyRelayed(r, s, "synthetic", now); err != nil {
		t.Error(err)
	}
}

func TestRequestsThatCannotBeForwardedSayWhy(t *testing.T) {
	front, _, operator, seen := relayFront(t, []string{"s3", "apigateway"}, nil)
	sign := func(service, target string, headers map[string]string) *http.Request {
		path, _, _ := strings.Cut(target, "?")
		return signedAs("TCSIMOPERATOR", operator, service, "GET", target, path, "", headers, nil)
	}
	repeated := sign("apigateway", "/restapis", map[string]string{"Content-Type": "application/json"})
	repeated.Header.Add("Content-Type", "text/plain")
	for name, tc := range map[string]struct {
		r            *http.Request
		media, words string
	}{
		"a service without an owner": {sign("states", "/", map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "AWSStepFunctions.ListStateMachines"}), "application/x-amz-json-1.0", "does not serve signed states requests"},
		"a Query service":            {sign("sns", "/", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}), "text/xml", "does not serve signed sns requests"},
		"signed chunks":              {sign("s3", "/archive/log", map[string]string{"X-Amz-Content-Sha256": "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"}), "text/xml", "HTTPS endpoint"},
		"a simulator path":           {sign("apigateway", "/_simulator/v1/reset", nil), "application/json", "belong to the simulators"},
		"a parent segment":           {sign("s3", "/archive/a/%2e%2e/b", map[string]string{"X-Amz-Content-Sha256": payloadHash(nil)}), "text/xml", ".. segment"},
		"a cookie":                   {sign("apigateway", "/restapis", map[string]string{"Cookie": "a=b"}), "application/json", "browser cookie"},
		"a local identity":           {sign("apigateway", "/restapis", map[string]string{"X-Simulator-Principal": "simulator-admin"}), "application/json", "X-Simulator header"},
		"a repeated header":          {repeated, "application/json", "repeats the Content-Type header"},
		"another protocol":           {sign("apigateway", "/restapis", map[string]string{"Upgrade": "websocket"}), "application/json", "changes the protocol"},
	} {
		status, header, body := deliver(t, front, tc.r)
		if status != http.StatusBadRequest || header.Get("Content-Type") != tc.media || !strings.Contains(body, tc.words) || !strings.Contains(body, "UnsupportedOperation") {
			t.Errorf("%s: %d %s %s", name, status, header.Get("Content-Type"), body)
		}
		if tc.media != "text/xml" && (header.Get("X-Amzn-ErrorType") != "UnsupportedOperation" || !json.Valid([]byte(body))) {
			t.Errorf("%s: %v %s", name, header, body)
		}
	}
	if len(seen()) != 0 {
		t.Error("a refused request reached the owner")
	}
	for name, r := range map[string]*http.Request{
		"another protocol": {URL: &url.URL{Scheme: "https", Path: "/"}}, "an absolute target": {URL: &url.URL{Scheme: "https", Host: "example.invalid", Path: "/"}}, "another host": {URL: &url.URL{Host: "example.invalid", Path: "/"}},
		"an opaque target": {URL: &url.URL{Opaque: "example", Path: "/"}}, "a user": {URL: &url.URL{User: url.User("a"), Path: "/"}}, "no path": {URL: &url.URL{Path: "*"}},
		"a current segment": {URL: &url.URL{Path: "/a/./b"}}, "a trailer": {URL: &url.URL{Path: "/"}, Trailer: http.Header{"X-A": nil}},
	} {
		if r.Header == nil {
			r.Header = http.Header{}
		}
		if relayable(r, "s3") == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for _, service := range []string{"cloudfront", "route53"} {
		w := httptest.NewRecorder()
		unserved(service).Write(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != http.StatusBadRequest || w.Header().Get("Content-Type") != "text/xml" {
			t.Errorf("%s: %d %v", service, w.Code, w.Header())
		}
	}
	// Without a definition of the owners there is nothing to explain.
	r := sign("sns", "/", map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if refusal := (Refusal{}); errors.As(func() error { _, err := parseScopedSignature(r, nil, false); return err }(), &refusal) {
		t.Error("a simulator without an AWS Emulator names a delegation policy")
	}
	// A role of the simulator itself is unknown to the emulator.
	local := signedAs("TCSIMSESSION", "x", "apigateway", "GET", "/restapis", "/restapis", "", nil, nil)
	if status, _, body := deliver(t, front, local); status != http.StatusBadRequest || !strings.Contains(body, "from this caller") {
		t.Errorf("a local role: %d %s", status, body)
	}
}

func TestTheOperatorsUserRequestsAreCompleted(t *testing.T) {
	front, routes, operator, seen := relayFront(t, []string{"cognito-idp"}, nil)
	const body = `{"UserPoolId":"pool","UserAttributes":[{"Name":"email_verified","Value":"True"}]}`
	send := func() (int, string) {
		status, _, answer := deliver(t, front, signedAs("TCSIMOPERATOR", operator, "cognito-idp", "POST", "/", "/", "", map[string]string{
			"X-Amz-Target": "AWSCognitoIdentityProviderService.AdminCreateUser", "Content-Type": "application/x-amz-json-1.1", "X-Amz-Content-Sha256": payloadHash([]byte(body))}, []byte(body)))
		return status, answer
	}
	if status, answer := send(); status != 200 || len(seen()) != 1 || !strings.Contains(seen()[0].body, `"Value":"true"`) || seen()[0].header.Get("X-Amz-Content-Sha256") != payloadHash([]byte(seen()[0].body)) {
		t.Fatalf("%d %s %+v", status, answer, seen())
	}
	// A pool whose stack is not complete yet has no users.
	routes.stacks = &routedStacks{poolMFA: true, plans: map[string]*routedPlan{"a": {region: "us-east-1", failed: true, poolMFA: map[string]string{"Pool": "ON"}, physical: map[string]string{"Pool": "pool"}}}}
	if status, answer := send(); status != http.StatusConflict || len(seen()) != 1 {
		t.Errorf("%d %s", status, answer)
	}
}

func TestTheSimulatorRemembersEveryGrantOfARole(t *testing.T) {
	grant := func(key string) string {
		return "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>" + key + "</AccessKeyId><SecretAccessKey>synthetic-key</SecretAccessKey><SessionToken>synthetic-token</SessionToken><Expiration>" +
			time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + "</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>"
	}
	keys := []string{"ASIAFIRSTROLE", "ASIASECONDROLE", "ASIASECONDROLE"}
	front, routes, operator, seen := relayFront(t, []string{"sts", "cloudformation"}, func(w http.ResponseWriter, r *http.Request) {
		if len(keys) > 0 {
			_, _ = io.WriteString(w, grant(keys[0]))
			keys = keys[1:]
		}
	})
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	const assume = "Action=AssumeRole&Version=2011-06-15&RoleSessionName=a"
	if status, _, body := deliver(t, front, signedAs("TCSIMOPERATOR", operator, "sts", "POST", "/", "/", "", form, []byte(assume))); status != 200 || !strings.Contains(body, "ASIAFIRSTROLE") {
		t.Fatal(status, body)
	}
	as := func(key, service, body string) int {
		status, _, _ := deliver(t, front, signedAs(key, "synthetic-key", service, "POST", "/", "/", "", map[string]string{"Content-Type": form["Content-Type"], "X-Amz-Security-Token": "synthetic-token"}, []byte(body)))
		return status
	}
	// A role can assume another role, which this simulator then knows too.
	if status := as("ASIAFIRSTROLE", "sts", assume); status != 200 || as("ASIASECONDROLE", "sts", assume) != http.StatusBadGateway {
		t.Errorf("a role chain: %d", status)
	}
	// Stacks that Tenka completes stay with the operator.
	routes.stacks = &routedStacks{plans: map[string]*routedPlan{"key": {region: "us-east-1", id: "idA", name: "stackA", changeID: "changeA"}}}
	count := len(seen())
	if status := as("ASIAFIRSTROLE", "cloudformation", "Action=DeleteStack&StackName=stackA"); status != http.StatusForbidden || len(seen()) != count {
		t.Errorf("a role changed a stack of the operator: %d", status)
	}
	if status := as("ASIAFIRSTROLE", "cloudformation", "Action=DeleteStack&StackName=stackB"); status != 200 {
		t.Errorf("a role cannot use its own stack: %d", status)
	}
}

func TestARoleReachesEveryServiceOfTheOwner(t *testing.T) {
	const key, secret, token = "ASIAARCHIVE", "synthetic-key", "synthetic-token"
	front, routes, operator, seen := relayFront(t, []string{"s3", "ssm", "cognito-idp"}, nil)
	grant := fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>%s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
		key, secret, token, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	if !routes.roles.remember(nil, grant, false, time.Now()) {
		t.Fatal("no grant")
	}
	send := func(service, method, target string, headers map[string]string, body string) (*http.Request, int, string) {
		path, _, _ := strings.Cut(target, "?")
		headers["X-Amz-Security-Token"] = token
		r := signedAs(key, secret, service, method, target, path, "", headers, []byte(body))
		original := r.Clone(t.Context())
		status, _, answer := deliver(t, front, r)
		return original, status, answer
	}
	for name, tc := range map[string]struct {
		service, method, target string
		headers                 map[string]string
		body                    string
	}{
		"an object":   {"s3", "PUT", "/archive/day%20one", map[string]string{"X-Amz-Content-Sha256": unsignedPayload, "If-None-Match": "*"}, "x"},
		"a parameter": {"ssm", "POST", "/", map[string]string{"X-Amz-Target": "AmazonSSM.PutParameter", "Content-Type": "application/x-amz-json-1.1"}, "{}"},
		"a user list": {"cognito-idp", "POST", "/", map[string]string{"X-Amz-Target": "AWSCognitoIdentityProviderService.ListUsers", "Content-Type": "application/x-amz-json-1.1"}, "{}"},
	} {
		original, status, answer := send(tc.service, tc.method, tc.target, tc.headers, tc.body)
		got := seen()[len(seen())-1]
		if status != 200 || got.header.Get("Authorization") != original.Header.Get("Authorization") || got.host != original.Host || got.uri != tc.target || got.body != tc.body ||
			got.header.Get("If-None-Match") != original.Header.Get("If-None-Match") {
			t.Errorf("%s: %d %s %+v", name, status, answer, got)
		}
	}
	// Only a changed body needs a new signature, with the role's own key.
	original, status, answer := send("cognito-idp", "POST", "/", map[string]string{"X-Amz-Target": "AWSCognitoIdentityProviderService.AdminCreateUser", "Content-Type": "application/x-amz-json-1.1"},
		`{"UserAttributes":[{"Name":"email_verified","Value":"True"}]}`)
	got := seen()[len(seen())-1]
	if status != 200 || got.body != `{"UserAttributes":[{"Name":"email_verified","Value":"true"}]}` || got.header.Get("Authorization") == original.Header.Get("Authorization") ||
		!strings.Contains(got.header.Get("Authorization"), "Credential="+key+"/") || got.header.Get("X-Amz-Security-Token") != token {
		t.Errorf("%d %s %+v", status, answer, got)
	}
	count := len(seen())
	forged := signedAs(key, "another-key", "cognito-idp", "POST", "/", "/", "", map[string]string{"X-Amz-Security-Token": token, "Content-Type": "application/x-amz-json-1.1"}, []byte("{}"))
	if status, _, _ := deliver(t, front, forged); status != http.StatusForbidden || len(seen()) != count {
		t.Error("the simulator acted on a forged signature", status)
	}
	list := func() (int, string) {
		_, status, answer := send("sns", "POST", "/", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "Action=ListTopics")
		return status, answer
	}
	if status, answer := list(); status != 400 || !strings.Contains(answer, "does not serve signed sns") || len(seen()) != count {
		t.Error(status, answer)
	}
	routes.others = true
	if status, answer := list(); status != 200 || len(seen()) != count+1 || seen()[count].body != "Action=ListTopics" {
		t.Error(status, answer)
	}
	// Another spelling reaches the same service of the AWS Emulator.
	if _, status, answer := send("CloudFormation", "POST", "/", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, "Action=DeleteStack&StackName=stackA"); status != 400 || !strings.Contains(answer, "does not serve signed CloudFormation") || len(seen()) != count+1 {
		t.Error(status, answer)
	}
	// The default for services that nobody named holds for the operator as well.
	r := signedAs("TCSIMOPERATOR", operator, "monitoring", "POST", "/", "/", "", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte("Action=ListMetrics"))
	if status, _, answer := deliver(t, front, r); status != 200 || seen()[len(seen())-1].body != "Action=ListMetrics" {
		t.Error(status, answer)
	}
}

// Some clients sign the length of an empty body. net/http leaves that header out
// for most methods, and the emulator then computes another signature.
func TestAStatedEmptyLengthReachesTheOwner(t *testing.T) {
	const key, secret, token = "ASIAARCHIVE", "synthetic-key", "synthetic-token"
	front, routes, operator, seen := relayFront(t, []string{"s3"}, nil)
	if !routes.roles.remember(nil, fmt.Appendf(nil, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>%s</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
		key, secret, token, time.Now().Add(time.Hour).UTC().Format(time.RFC3339)), false, time.Now()) {
		t.Fatal("no grant")
	}
	for _, method := range []string{"GET", "HEAD", "DELETE", "PUT", "POST"} {
		for _, stated := range []bool{true, false} {
			for caller, r := range map[string]*http.Request{
				"role":     signedAs(key, secret, "s3", method, "/archive/day", "/archive/day", "", map[string]string{"X-Amz-Security-Token": token, "X-Amz-Content-Sha256": unsignedPayload}, nil),
				"operator": signedAs("TCSIMOPERATOR", operator, "s3", method, "/archive/day", "/archive/day", "", map[string]string{"X-Amz-Content-Sha256": unsignedPayload}, nil),
			} {
				if stated {
					names := []string{"content-length", "host", "x-amz-content-sha256", "x-amz-date"}
					id, private := "TCSIMOPERATOR", operator
					if caller == "role" {
						names, id, private = append(names, "x-amz-security-token"), key, secret
					}
					signHeaders(r, id, private, "s3", time.Now().UTC().Format("20060102"), "/archive/day", "", unsignedPayload, names)
					if method != "PUT" && method != "POST" {
						r.Header["content-length"] = []string{"0"} // as net/http omits it here as well
					}
				}
				status, _, answer := deliver(t, front, r)
				length := seen()[len(seen())-1].header["Content-Length"]
				if want := stated || method == "PUT" || method == "POST"; status != 200 || (len(length) == 1 && length[0] == "0") != want {
					t.Errorf("%s %s, stated %v: %d %s, the owner received the length %q", caller, method, stated, status, answer, length)
				}
			}
		}
	}
}

func TestTheLengthIsStatedOnce(t *testing.T) {
	_, routes, _, _ := relayFront(t, []string{"s3"}, nil)
	for method, body := range map[string]string{"GET": "", "PUT": "", "POST": "", "PATCH": "", "DELETE": "", "OPTIONS": "x"} {
		r := httptest.NewRequest(method, "/archive/day", strings.NewReader(body))
		r.Header.Set("Content-Length", fmt.Sprint(len(body)))
		count := 0
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{WroteHeaderField: func(name string, _ []string) {
			if strings.EqualFold(name, "Content-Length") {
				count++
			}
		}})
		resp, err := routes.emulator.relay(ctx, r, sdkSignature{}, nil, "", r.Body, int64(len(body)))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if count != 1 {
			t.Errorf("%s with %d bytes states its length %d times", method, len(body), count)
		}
	}
}

// Tenka reads the operation of these services before it forwards them. A second
// place to name an operation would let a caller reach another one.
func TestAnOperationHasOnePlace(t *testing.T) {
	const key, secret, token = "ASIAARCHIVE", "synthetic-key", "synthetic-token"
	services := append([]string{"s3", "s3express", "dynamodb", "apigateway"}, interpretedServices...)
	front, routes, operator, seen := relayFront(t, services, nil)
	routes.roles.grants = map[[32]byte]roleGrant{roleGrantID(key, token): {until: time.Now().Add(time.Hour)}}
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	const deleting = "Action=DeleteStack&StackName=archive"
	type request struct {
		service, method, target, query string
		headers                        map[string]string
	}
	refused := map[string]request{
		"a target of another service": {"dynamodb", "POST", "/", "", map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSCognitoIdentityProviderService.AdminDeleteUser"}},
		"a hidden simulator path":     {"apigateway", "GET", "//_simulator/v1/reset", "", nil},
	}
	for _, service := range interpretedServices {
		refused[service+" in a GET query"] = request{service, "GET", "/", deleting, nil}
		refused[service+" in a POST query"] = request{service, "POST", "/", deleting, form}
		refused[service+" at another path"] = request{service, "POST", "/stacks", "", form}
	}
	for name, tc := range refused {
		for caller, identity := range map[string][3]string{"the operator": {"TCSIMOPERATOR", operator, ""}, "a role": {key, secret, token}} {
			headers := map[string]string{}
			for name, value := range tc.headers {
				headers[name] = value
			}
			if identity[2] != "" {
				headers["X-Amz-Security-Token"] = identity[2]
			}
			target := tc.target
			if tc.query != "" {
				target += "?" + tc.query
			}
			r := httptest.NewRequest(tc.method, "http://127.0.0.1"+target, http.NoBody)
			signed := signedAs(identity[0], identity[1], tc.service, tc.method, "/", strings.Replace(tc.target, "//", "/", 1), tc.query, headers, nil)
			signed.URL = &url.URL{Path: r.URL.Path, RawQuery: r.URL.RawQuery}
			if status, _, body := deliver(t, front, signed); status != http.StatusBadRequest || !strings.Contains(body, "UnsupportedOperation") {
				t.Errorf("%s from %s: %d %s", name, caller, status, body)
			}
		}
	}
	if got := seen(); len(got) != 0 {
		t.Errorf("the owner received %+v", got)
	}
	own := map[string]string{"Content-Type": "application/x-amz-json-1.0", "X-Amz-Target": "DynamoDB_20120810.ListTables"}
	if status, _, body := deliver(t, front, signedAs("TCSIMOPERATOR", operator, "dynamodb", "POST", "/", "/", "", own, []byte("{}"))); status != http.StatusOK {
		t.Error("a service's own target:", status, body)
	}
	for _, r := range []*http.Request{ // The API has the address of a sign-in page.
		signedAs("TCSIMOPERATOR", operator, "apigateway", "PATCH", "/restapis/login", "/restapis/login", "", nil, []byte("{}")),
		signedAs(key, secret, "apigateway", "PATCH", "/restapis/login", "/restapis/login", "", map[string]string{"X-Amz-Security-Token": token}, []byte("{}")),
	} {
		if status, _, body := deliver(t, front, r); status != http.StatusOK {
			t.Error("a resource with the name login:", status, body)
		}
	}
	release, err := routes.emulator.pools.write(briefly(t))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, service := range []string{"s3", "s3express"} {
		r := signedAs(key, secret, service, "GET", "/archive/login", "/archive/login", "", map[string]string{"X-Amz-Security-Token": token, "X-Amz-Content-Sha256": payloadHash(nil)}, nil)
		if status, _, body := deliver(t, front, r); status != http.StatusOK {
			t.Errorf("an object of %s waits for the user pools: %d %s", service, status, body)
		}
	}
	if got := seen(); len(got) != 5 || got[1].uri != "/restapis/login" || got[1].body != "{}" || got[2].uri != "/restapis/login" || got[2].body != "{}" {
		t.Errorf("the owner received %+v", got)
	}
}

func TestVerificationAttributesUseTheOwnersSpelling(t *testing.T) {
	const upper = `{"UserPoolId":"p","UserAttributes":[{"Name":"email_verified","Value":"True"},{"Name":"name","Value":"True"},{"Name":"phone_number_verified","Value":"False"}],"Extra":1}`
	const lower = `{"Extra":1,"UserAttributes":[{"Name":"email_verified","Value":"true"},{"Name":"name","Value":"True"},{"Name":"phone_number_verified","Value":"false"}],"UserPoolId":"p"}`
	for _, operation := range []string{"AdminCreateUser", "AdminUpdateUserAttributes"} {
		if got := string(adaptAttributes(operation, []byte(upper))); got != lower {
			t.Errorf("%s: %s", operation, got)
		}
	}
	for name, tc := range map[string][2]string{
		"another operation": {"UpdateUserAttributes", upper}, "no attributes": {"AdminCreateUser", `{"b":1, "a":2}`}, "not JSON": {"AdminCreateUser", `{`},
		"already lower case": {"AdminCreateUser", `{"UserAttributes": [{"Name":"email_verified","Value":"true"}]}`},
		"another value":      {"AdminCreateUser", `{"UserAttributes": [{"Name":"email_verified","Value":"TRUE"}]}`},
		"not a string":       {"AdminCreateUser", `{"UserAttributes": [{"Name":"email_verified","Value":true}]}`},
	} {
		if got := string(adaptAttributes(tc[0], []byte(tc[1]))); got != tc[1] {
			t.Errorf("%s: %s", name, got)
		}
	}
}

func TestAnswersAreStreamedAndNeverCutShort(t *testing.T) {
	more := make(chan struct{})
	front, _, operator, _ := relayFront(t, []string{"s3"}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/archive/slow":
			_, _ = io.WriteString(w, "first")
			w.(http.Flusher).Flush()
			<-more
			_, _ = io.WriteString(w, "second")
		case "/archive/cut":
			_, _ = io.WriteString(w, "half")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		case "/archive/broken":
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "half")
		case "/archive/moved":
			w.WriteHeader(http.StatusMovedPermanently)
			_, _ = io.WriteString(w, "<Error><Code>PermanentRedirect</Code></Error>")
		case "/archive/untyped":
			w.Header()["Content-Type"] = nil
			_, _ = io.WriteString(w, "<html>")
		case "/archive/elsewhere":
			http.Redirect(w, r, "https://example.invalid/", http.StatusTemporaryRedirect)
		}
	})
	open := func(method, path string) (*http.Response, error) {
		r := signedAs("TCSIMOPERATOR", operator, "s3", method, path, path, "", map[string]string{"X-Amz-Content-Sha256": unsignedPayload}, nil)
		r.URL.Scheme, r.URL.Host, r.RequestURI = "https", front.Listener.Addr().String(), ""
		client := front.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return client.Do(r)
	}
	slow, err := open("GET", "/archive/slow")
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, 5)
	if _, err := io.ReadFull(slow.Body, first); err != nil || string(first) != "first" {
		t.Fatal("the simulator waits for the whole object", err)
	}
	close(more)
	if rest, err := io.ReadAll(slow.Body); err != nil || string(rest) != "second" {
		t.Fatal(string(rest), err)
	}
	for _, path := range []string{"/archive/broken", "/archive/cut"} {
		if broken, err := open("GET", path); err == nil {
			if data, err := io.ReadAll(broken.Body); err == nil {
				t.Errorf("%s looks complete: %q", path, data)
			}
		}
	}
	if moved, err := open("GET", "/archive/moved"); err != nil || moved.StatusCode != http.StatusMovedPermanently {
		t.Error("the owner's answer is lost", err)
	}
	if plain, err := open("GET", "/archive/untyped"); err != nil {
		t.Error(err)
	} else if data, err := io.ReadAll(plain.Body); err != nil || string(data) != "<html>" || plain.Header.Values("Content-Type") != nil {
		t.Errorf("an answer without a type got %q: %q, %v", plain.Header.Values("Content-Type"), data, err)
	}
	if elsewhere, err := open("GET", "/archive/elsewhere"); err != nil || elsewhere.StatusCode != http.StatusBadGateway || elsewhere.Header.Get("Location") != "" {
		t.Error("a redirect left the simulator", err)
	}
	if head, err := open("HEAD", "/archive/slow"); err != nil || head.StatusCode != 200 {
		t.Error(err)
	}
}

// An answer that waits behind a gate is sent as a whole. The parts in which the
// owner sends it must not send a header early.
func TestAHeldAnswerKeepsItsStatusAndItsEnd(t *testing.T) {
	cut := false
	front, _, operator, _ := relayFront(t, []string{"cognito-idp"}, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"__type":`)
		w.(http.Flusher).Flush()
		if cut {
			panic(http.ErrAbortHandler)
		}
		_, _ = io.WriteString(w, `"LimitExceededException"}`)
	})
	for _, cut = range []bool{false, true} {
		r := signedAs("TCSIMOPERATOR", operator, "cognito-idp", "POST", "/", "/", "", map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": routeTargets["cognito-idp"] + "ListUserPools"}, []byte("{}"))
		r.URL.Scheme, r.URL.Host, r.RequestURI = "https", front.Listener.Addr().String(), ""
		response, err := front.Client().Do(r)
		if cut {
			if err == nil {
				if data, err := io.ReadAll(response.Body); err == nil {
					t.Errorf("half an answer looks complete: %q", data)
				}
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if data, err := io.ReadAll(response.Body); err != nil || response.StatusCode != http.StatusBadRequest || string(data) != `{"__type":"LimitExceededException"}` {
			t.Errorf("HTTP %d %s, %v", response.StatusCode, data, err)
		}
	}
}

func TestLongOperationsOutliveTheServersDeadlines(t *testing.T) {
	front, _, operator, seen := relayFront(t, []string{"lambda", "s3"}, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(w, "done")
	})
	bounded := httptest.NewUnstartedServer(front.Config.Handler)
	bounded.Config.ReadTimeout, bounded.Config.WriteTimeout = 200*time.Millisecond, 200*time.Millisecond
	bounded.StartTLS()
	defer bounded.Close()
	r := signedAs("TCSIMOPERATOR", operator, "lambda", "POST", "/2015-03-31/functions/index/invocations", "/2015-03-31/functions/index/invocations", "", nil, []byte("{}"))
	if status, _, body := deliver(t, bounded, r); status != 200 || body != "done" {
		t.Fatal(status, body)
	}
	content, slow := io.Pipe()
	go func() {
		_, _ = io.WriteString(slow, "first")
		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(slow, "second")
		_ = slow.Close()
	}()
	upload := signedAs("TCSIMOPERATOR", operator, "s3", "PUT", "/archive/log", "/archive/log", "", map[string]string{"X-Amz-Content-Sha256": unsignedPayload}, nil)
	upload.Body, upload.ContentLength = content, 11
	if status, _, body := deliver(t, bounded, upload); status != 200 || seen()[len(seen())-1].body != "firstsecond" {
		t.Fatal(status, body)
	}
	if relayedTime("ssm") <= provisionDeadline || relayedTime("lambda") < 15*time.Minute || relayedTime("s3") <= relayedTime("ssm") || relayedTime("states") <= relayedTime("ssm") {
		t.Error("an operation has less time than it can need")
	}
}

func TestForwardedContentIsBounded(t *testing.T) {
	r := httptest.NewRequest("POST", "/", io.LimitReader(zeros{}, relayedBody+1))
	r.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
	s := sdkSignature{service: "ssm", date: time.Now().UTC().Format("20060102"), headers: "host;x-amz-date", signature: strings.Repeat("0", 64)}
	if refusal := (Refusal{}); !errors.As(verifyRelayed(r, s, "secret", time.Now()), &refusal) || !strings.Contains(refusal.Reason, "16777216 bytes") {
		t.Errorf("%v", refusal)
	}
	if relayedLimit("lambda") < 50<<20*4/3 {
		t.Error("the largest Lambda archive does not fit")
	}
	var none *signer
	e := &localEmulator{host: "127.0.0.1:1", transport: &http.Transport{}}
	if _, err := e.relay(context.Background(), httptest.NewRequest("GET", "/", nil), s, none, "", http.NoBody, 0); err == nil {
		t.Error("an emulator that does not run")
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
