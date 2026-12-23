package catalog

import (
	"fmt"
	"strings"
	"testing"
)

func TestSchemaRegistryKeepsEveryVersion(t *testing.T) {
	h := newHarness(t, eventBridgeSchemas)
	call := func(method, path string, body any, status int, code string) reply {
		t.Helper()
		r := h.rest("schemas", method, "/v1/registries"+path, body)
		expect(t, r, status, code)
		return r
	}
	content := func(title string) map[string]any {
		return map[string]any{"Type": "OpenApi3", "Content": fmt.Sprintf(`{"openapi":"3.0.0","info":{"title":%q}}`, title)}
	}
	const order = "/name/shop/schemas/name/shop@Order"
	call("POST", "/name/shop", map[string]any{"Description": "Shop", "tags": map[string]any{"team": "a"}}, 201, "")
	call("POST", "/name/other", nil, 201, "")
	call("POST", order, content("first"), 201, "")
	call("POST", "/name/other/schemas/name/shop@Order", content("elsewhere"), 201, "")
	if r := call("PUT", order, content("Second Title"), 200, ""); r.body["SchemaVersion"] != "2" {
		t.Fatal(r.raw)
	}
	// The same content is no new version.
	if r := call("PUT", order, map[string]any{"Description": "Orders", "Content": content("Second Title")["Content"]}, 200, ""); r.body["SchemaVersion"] != "2" {
		t.Fatal(r.raw)
	}
	if r := call("GET", order+"?schemaVersion=1", nil, 200, ""); r.body["SchemaVersion"] != "1" || !strings.Contains(r.raw, "first") || r.body["Description"] != "Orders" {
		t.Fatal(r.raw)
	}
	for path, want := range map[string]string{
		order + "/versions": `"SchemaVersion":"1"`, "/name/shop/schemas": `"VersionCount":2`, "/name/shop/schemas/search?keywords=second+ORDERS": `"SchemaVersions":[{`,
		"?registryNamePrefix=sh&scope=LOCAL": `"RegistryName":"shop"`,
	} {
		if r := call("GET", path, nil, 200, ""); !strings.Contains(r.raw, want) || strings.Contains(r.raw, "other") {
			t.Fatal(path, r.raw)
		}
	}
	if r := call("GET", "/name/shop/schemas/search?keywords=first", nil, 200, ""); len(r.body["Schemas"].([]any)) != 0 {
		t.Fatal(r.raw)
	}
	// Without the current version the previous one is current; its number is
	// not used again, and the last version stays.
	call("DELETE", order+"/version/2", nil, 204, "")
	if r := call("GET", order, nil, 200, ""); r.body["SchemaVersion"] != "1" || !strings.Contains(r.raw, "first") {
		t.Fatal(r.raw)
	}
	call("DELETE", order+"/version/1", nil, 400, "BadRequestException")
	if r := call("PUT", order, content("third"), 200, ""); r.body["SchemaVersion"] != "3" {
		t.Fatal(r.raw)
	}
	call("GET", order+"?schemaVersion=2", nil, 404, "NotFoundException")
	call("POST", "/name/shop/schemas/name/bad", map[string]any{"Type": "OpenApi3", "Content": "{}"}, 400, "BadRequestException")
	call("GET", "?scope=AWS", nil, 400, "BadRequestException")
	call("DELETE", "/name/shop", nil, 400, "BadRequestException")
	h.policy.deny["schemas:DeleteSchema arn:aws:schemas:us-east-1:000000000000:schema/shop/shop@Order"] = true
	call("DELETE", order, nil, 403, "AccessDeniedException")
	h.policy.deny["schemas:TagResource"] = true
	call("POST", "/name/tagged", map[string]any{"tags": map[string]any{"team": "a"}}, 403, "AccessDeniedException")
	call("POST", "/name/shop/schemas/name/tagged", map[string]any{"Type": "OpenApi3", "Content": `{"openapi":"3.0.0"}`, "tags": map[string]any{"team": "a"}}, 403, "AccessDeniedException")
	clear(h.policy.deny)
	call("DELETE", order, nil, 204, "")
	call("DELETE", "/name/shop", nil, 204, "")
	if r := call("GET", "/name/other/schemas/name/shop@Order/versions", nil, 200, ""); len(r.body["SchemaVersions"].([]any)) != 1 {
		t.Fatal(r.raw)
	}
}
