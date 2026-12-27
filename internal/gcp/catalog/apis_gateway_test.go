package catalog

import (
	"encoding/base64"
	"strings"
	"testing"
)

// Exercise what a normal SDK lifecycle cannot assert with positive fields
// alone: source omission, reference replacement and failed writes.
func TestGatewayConfigViewsAndRetarget(t *testing.T) {
	h := newHarnessAt(t, []string{"global", "us-central1"}, apiGateway)
	const (
		prefix   = "/apigateway/v1/"
		global   = "projects/tenkacloud-local/locations/global"
		apis     = global + "/apis"
		configs  = apis + "/shop/configs"
		gateways = "projects/tenkacloud-local/locations/us-central1/gateways"
		gateway  = gateways + "/public"
	)
	call := func(verb, path string, body any, code int, reason string) reply {
		t.Helper()
		r := h.call("owner", verb, prefix+path, body)
		expect(t, r, code, reason)
		return r
	}
	type object = map[string]any
	document := func(data string) object {
		return object{"openapiDocuments": []any{object{"document": object{"path": "shop.json", "contents": data}}}}
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(`{"swagger":"2.0","info":{"title":"shop","version":"1"},"paths":{}}`))
	basic := func(r reply) {
		t.Helper()
		if strings.Contains(r.raw, "openapiDocuments") || strings.Contains(r.raw, encoded) {
			t.Fatal("source returned outside FULL")
		}
	}
	call("POST", apis+"?apiId=shop", object{"managedService": "example.invalid"}, 400, "INVALID_ARGUMENT")
	call("POST", apis+"?apiId=shop", object{}, 200, "")
	for _, body := range []object{{}, document("e30="), {"grpcServices": []any{}}, {"gatewayServiceAccount": "unsupported", "openapiDocuments": document(encoded)["openapiDocuments"]}} {
		call("POST", configs+"?apiConfigId=one", body, 400, "INVALID_ARGUMENT")
	}
	for _, id := range []string{"one", "two"} {
		basic(call("POST", configs+"?apiConfigId="+id, document(encoded), 200, ""))
	}
	basic(call("PATCH", configs+"/one?updateMask=displayName", object{"displayName": "shop"}, 200, ""))
	basic(call("GET", configs, nil, 200, ""))
	basic(call("GET", configs+"/one", nil, 200, ""))
	basic(call("GET", configs+"/one?view=BASIC", nil, 200, ""))
	basic(call("GET", global+"/operations", nil, 200, ""))
	full := call("GET", configs+"/one?view=FULL", nil, 200, "")
	if !strings.Contains(full.raw, encoded) || full.body["displayName"] != "shop" {
		t.Fatal("FULL lost the saved source or label")
	}
	call("GET", configs+"/one?view=UNKNOWN", nil, 400, "INVALID_ARGUMENT")
	call("POST", gateways+"?gatewayId=public", object{"apiConfig": configs + "/one"}, 200, "")
	call("PATCH", gateway+"?updateMask=apiConfig", object{}, 400, "INVALID_ARGUMENT")
	call("PATCH", gateway+"?updateMask=apiConfig", object{"apiConfig": configs + "/missing"}, 404, "NOT_FOUND")
	if saved := call("GET", gateway, nil, 200, "").body; saved["apiConfig"] != configs+"/one" || saved["defaultHostname"] != nil || saved["state"] == "ACTIVE" {
		t.Fatal("invalid update changed the saved reference or claimed a deployment")
	}
	call("DELETE", configs+"/one", nil, 400, "FAILED_PRECONDITION")
	call("PATCH", gateway+"?updateMask=apiConfig", object{"apiConfig": configs + "/two"}, 200, "")
	call("DELETE", configs+"/one", nil, 200, "")
	call("DELETE", configs+"/two", nil, 400, "FAILED_PRECONDITION")
	for _, path := range []string{gateway, configs + "/two", apis + "/shop"} {
		call("DELETE", path, nil, 200, "")
	}
}
