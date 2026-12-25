package apigateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type dict = map[string]any

const (
	base  = Prefix + "projects/demo-shop/locations/"
	hello = `
swagger: "2.0"
info: {title: hello, version: "1"}
basePath: /v1
x-google-backend: {address: "https://shop.example/base"}
paths:
  /items/{id}:
    get: {operationId: get, responses: {200: {description: ok}}}
    delete:
      operationId: delete
      x-google-backend: {address: "https://shop.example/remove", deadline: 0.05}
  /items/new:
    get:
      x-google-backend: {address: "https://shop.example", path_translation: CONSTANT_ADDRESS}
`
)

type fixture struct {
	*testing.T
	*Engine
	subject string
	slow    time.Duration
}

func newFixture(t *testing.T) *fixture {
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f := &fixture{T: t, subject: "owner"}
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(f.slow):
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Set-Cookie", "a=b")
		w.Header().Set("X-Seen", r.Header.Get("X-Sent")+r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, "%s %s?%s %s", r.Method, r.URL.EscapedPath(), r.URL.RawQuery, body)
	})
	f.Engine, err = New(store.Database(), Config{Project: "demo-shop", ProjectNumber: "100000000001", Owner: "owner", Regions: []string{"us-central1", "asia-northeast1"},
		Subject: func(context.Context) (string, bool) { return f.subject, f.subject != "" },
		Backend: func(host string) (http.Handler, string) {
			if host == "shop.example" {
				return backend, "/mount/" + host
			}
			return nil, ""
		}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) send(code int, method, path, body string) *httptest.ResponseRecorder {
	f.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Sent", "yes")
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	if w.Code != code {
		f.Fatalf("%s %s %.200s: %d %s, want %d", method, path, body, w.Code, w.Body, code)
	}
	return w
}

func (f *fixture) call(code int, method, path string, body any) dict {
	f.Helper()
	raw, _ := json.Marshal(body)
	if body == nil {
		raw = nil
	}
	reply := dict{}
	if err := json.Unmarshal(f.send(code, method, base+path, string(raw)).Body.Bytes(), &reply); err != nil {
		f.Fatal(err)
	}
	return reply
}

func doc(text string) dict {
	return dict{"openapiDocuments": []dict{{"document": dict{"path": "openapi.yaml", "contents": base64.StdEncoding.EncodeToString([]byte(text))}}}}
}

func config(id string) string { return "projects/demo-shop/locations/global/apis/shop/configs/" + id }

func TestGatewayRelaysToItsBackend(t *testing.T) {
	f := newFixture(t)
	f.call(200, "POST", "global/apis?apiId=shop", dict{})
	f.call(200, "POST", "global/apis/shop/configs?apiConfigId=one", doc(hello))
	made := f.call(200, "POST", "asia-northeast1/gateways?gatewayId=front", dict{"apiConfig": config("one")})
	host := made["response"].(dict)["defaultHostname"].(string)
	if made["done"] != true || !strings.HasPrefix(host, "front-") || !strings.HasSuffix(host, ".an.gateway.dev") {
		t.Fatalf("gateway: %v", made)
	}
	for _, c := range []struct {
		code         int
		method, path string
		want         string
	}{
		{202, "GET", "/v1/items/a%2Fb?q=1", "GET /mount/shop.example/base/v1/items/a%2Fb?q=1 "},
		{202, "GET", "/v1/items/new?q=1", "GET /mount/shop.example/?q=1 "},
		{202, "DELETE", "/v1/items/a%2Fb%26c?q=1", "DELETE /mount/shop.example/remove?id=a%2Fb%26c&q=1 body"},
		{405, "POST", "/v1/items/7", `"code":405`},
		{404, "GET", "/items/7", `"code":404`},
		{404, "GET", "/v1/items/", `"code":404`},
	} {
		body := ""
		if c.method == "DELETE" {
			body = "body"
		}
		w := f.send(c.code, c.method, ServePrefix+host+c.path, body)
		if !strings.Contains(w.Body.String(), c.want) || w.Header().Get("Set-Cookie") != "" || c.code == 202 && w.Header().Get("X-Seen") != "yes" {
			t.Errorf("%s %s: %v %s, want %s", c.method, c.path, w.Header(), w.Body, c.want)
		}
	}
	f.slow = time.Second
	f.send(504, "DELETE", ServePrefix+host+"/v1/items/7", "")
	f.slow = 0
	f.send(404, "GET", ServePrefix+"front-00000000.an.gateway.dev/v1/items/7", "")
	f.send(404, "GET", ServePrefix+"front.an.gateway.dev/v1/items/7", "")
	f.subject = "other"
	f.send(403, "GET", ServePrefix+host+"/v1/items/7", "")
	f.call(403, "GET", "global/apis", nil)
	f.subject = ""
	f.send(401, "GET", ServePrefix+host+"/v1/items/7", "")
}

func TestResourcesKeepTheirRelations(t *testing.T) {
	f := newFixture(t)
	f.call(400, "POST", "us-central1/apis?apiId=shop", dict{})
	f.call(400, "POST", "global/gateways?gatewayId=front", dict{"apiConfig": config("one")})
	f.call(400, "POST", "global/apis?apiId=Shop", dict{})
	f.call(400, "POST", "global/apis?apiId=shop", dict{"managedService": "x"})
	f.call(404, "POST", "global/apis/shop/configs?apiConfigId=one", doc(hello))
	f.call(200, "POST", "global/apis?apiId=shop", dict{"labels": dict{"a": "b"}})
	f.call(409, "POST", "global/apis?apiId=shop", dict{})
	f.call(200, "POST", "global/apis/shop/configs?apiConfigId=one", doc(hello))
	f.call(200, "POST", "global/apis/shop/configs?apiConfigId=two", doc(strings.ReplaceAll(hello, "/base", "/two")))
	f.call(400, "POST", "us-central1/gateways?gatewayId=front", dict{"apiConfig": config("three")})
	f.call(200, "POST", "us-central1/gateways?gatewayId=front", dict{"apiConfig": config("one")})
	f.call(400, "DELETE", "global/apis/shop", nil)
	f.call(400, "DELETE", "global/apis/shop/configs/one", nil)

	if basic := f.call(200, "GET", "global/apis/shop/configs/one", nil); basic["openapiDocuments"] != nil || basic["state"] != "ACTIVE" {
		t.Errorf("basic view: %v", basic)
	}
	full, _ := json.Marshal(f.call(200, "GET", "global/apis/shop/configs/one?view=FULL", nil))
	if !strings.Contains(string(full), base64.StdEncoding.EncodeToString([]byte(hello))) {
		t.Errorf("full view: %s", full)
	}
	f.call(400, "PATCH", "global/apis/shop/configs/one?updateMask=openapiDocuments", doc(hello))
	f.call(200, "PATCH", "us-central1/gateways/front?updateMask=apiConfig", dict{"apiConfig": config("two"), "displayName": "ignored"})
	g := f.call(200, "GET", "us-central1/gateways/front", nil)
	if g["displayName"] != "front" || g["apiConfig"] != config("two") {
		t.Errorf("gateway: %v", g)
	}
	if w := f.send(202, "GET", ServePrefix+g["defaultHostname"].(string)+"/v1/items/7", ""); !strings.Contains(w.Body.String(), "/two/v1/items/7") {
		t.Errorf("the gateway still uses the old config: %s", w.Body)
	}
	f.call(200, "DELETE", "global/apis/shop/configs/one", nil)
	for _, list := range []string{"global/apis", "global/apis/shop/configs", "us-central1/gateways", "us-central1/operations"} {
		if all, _ := json.Marshal(f.call(200, "GET", list+"?pageSize=1", nil)); !strings.Contains(string(all), "projects/demo-shop/") {
			t.Errorf("%s: %s", list, all)
		}
	}
	for _, path := range []string{"us-central1/gateways/front", "global/apis/shop/configs/two", "global/apis/shop"} {
		f.call(200, "DELETE", path, nil)
		f.call(404, "GET", path, nil)
	}
}

func TestDocumentsAreRefusedWithTheReason(t *testing.T) {
	f := newFixture(t)
	f.call(200, "POST", "global/apis?apiId=shop", dict{})
	for old, c := range map[string]struct{ new, want string }{
		`swagger: "2.0"`:                     {`openapi: "3.0.4"`, "does not read OpenAPI 3.0.4"},
		"basePath: /v1":                      {"securityDefinitions: {key: {type: apiKey}}", "no API keys"},
		"operationId: get,":                  {"security: [{key: []}],", "get /items/{id}: the simulator has no API keys"},
		"operationId: delete":                {"x-google-quota: {}", "x-google-quota is not supported"},
		"info:":                              {"x-google-management: {}\ninfo:", "x-google-management is not supported"},
		"https://shop.example/base":          {"https://example.com", "sends nothing out"},
		"https://shop.example/remove":        {"http://shop.example", "must be an https URL"},
		"deadline: 0.05":                     {"deadline: 601", "at most 600"},
		"path_translation: CONSTANT_ADDRESS": {"path_translation: OTHER", "path_translation must be"},
		", deadline":                         {", retries: 3, deadline", "x-google-backend.retries is not supported"},
		"/items/new:":                        {"/items/{name}:", "take the same requests"},
		"/items/{id}:":                       {"/items/x{id}:", "neither a text nor one parameter"},
		`x-google-backend: {address: "https://shop.example/base"}`: {"info2: 1", "has no x-google-backend"},
		"info: {title: hello,": {"info: &a {title: hello}\nb: *a\nc: {", "without YAML aliases"},
		"get: {operationId":    {"get: {{", "not valid YAML"},
	} {
		if !strings.Contains(hello, old) {
			t.Fatalf("%q is not in the document", old)
		}
		refused := f.call(400, "POST", "global/apis/shop/configs?apiConfigId=one", doc(strings.Replace(hello, old, c.new, 1)))
		if message := refused["error"].(dict)["message"].(string); !strings.Contains(message, c.want) {
			t.Errorf("%s: %s, want %s", c.new, message, c.want)
		}
	}
	f.call(400, "POST", "global/apis/shop/configs?apiConfigId=one", doc("a: ["+strings.Repeat("1,", maxNodes)+"1]"))
	many := `{"swagger": "2.0", "x-google-backend": {"address": "https://shop.example"}, "paths": {`
	for i := range maxRoutes + 1 {
		many += fmt.Sprintf(`"/p%d": {"get": {}},`, i)
	}
	f.call(400, "POST", "global/apis/shop/configs?apiConfigId=one", doc(strings.TrimSuffix(many, ",")+"}}"))
}
