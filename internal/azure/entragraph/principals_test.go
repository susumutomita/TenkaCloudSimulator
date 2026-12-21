package entragraph

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
)

func TestEnterpriseApplicationReads(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	const apps = "/v1.0/applications"
	const base = "/v1.0/servicePrincipals"
	list := func(query string) []any { return c.call(admin, "GET", base+query, nil, 200)["value"].([]any) }
	create := func(name string) map[string]any {
		return c.call(admin, "POST", apps, map[string]string{"displayName": name}, 201)
	}
	app := create("Owner's inventory")
	if len(list("")) != 0 {
		t.Fatal("registration created an enterprise app implicitly")
	}
	add := func(app map[string]any) map[string]any {
		return c.call(admin, "POST", base, map[string]any{"appId": app["appId"]}, 201)
	}
	sp := add(app)
	other := add(create("Weather"))
	path := base + "/" + sp["id"].(string)
	got := c.call(admin, "GET", path, nil, 200)
	if !reflect.DeepEqual(got, sp) || got["id"] == app["id"] {
		t.Fatal("principal identity mismatch")
	}
	c.call(admin, "GET", base+"/"+app["id"].(string), nil, 404)
	all := list("")
	if len(all) != 2 || !reflect.DeepEqual(all, list("")) {
		t.Fatal("unordered or missing directory objects")
	}
	filtered := func(expr, fields string) []any {
		return list("?" + url.Values{"$filter": {expr}, "$select": {fields}}.Encode())
	}
	values := filtered("appId eq '"+app["appId"].(string)+"'", "displayName,id")
	if !reflect.DeepEqual(values, []any{map[string]any{"displayName": app["displayName"], "id": sp["id"]}}) {
		t.Fatal("client filter or projection mismatch")
	}
	if got := filtered("displayName eq 'Owner''s inventory'", "appId"); !reflect.DeepEqual(got, []any{map[string]any{"appId": app["appId"]}}) {
		t.Fatal("escaped name lookup failed")
	}
	if len(filtered("appId eq '"+id()+"'", "id")) != 0 {
		t.Fatal("unknown app matched")
	}
	if item := c.call(admin, "GET", path+"?$select=id", nil, 200); len(item) != 1 || item["id"] != sp["id"] {
		t.Fatal("item projection failed")
	}
	c.call("", "GET", base, nil, 401)
	for _, suffix := range []string{"?$select=secretText", "?$select=id,id", "?$select=id&$select=appId", "?$filter=unsupported", "?$filter=appId+eq+%27abc%27", "?$select=%zz", "?$expand=owners", "/" + sp["id"].(string) + "?$filter=unknown"} {
		c.call(admin, "GET", base+suffix, nil, 400)
	}
	c.call(admin, "GET", base+"/", nil, 404)
	c.call(admin, "GET", base+"/bad/key/x", nil, 404)
	c.call(admin, "GET", path+"/owners", nil, 404)
	c.call(admin, "GET", path+"/appRoleAssignments?$expand=owners", nil, 400)
	if v := c.call(admin, "GET", path+"/appRoleAssignments", nil, 200)["value"].([]any); len(v) != 0 {
		t.Fatal("implicit grant")
	}
	c.call(admin, "DELETE", apps+"/"+app["id"].(string), nil, 204)
	c.call(admin, "GET", path, nil, 404)
	c.call(admin, "GET", path+"/appRoleAssignments", nil, 404)
	if !reflect.DeepEqual(list(""), []any{other}) {
		t.Fatal("deletion did not isolate principal")
	}
}

// Exercise OData projection over TLS against a fresh, independently owned
// directory. Request a different field order from the default representation.
func TestServicePrincipalHTTPSProjection(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	app := c.call(admin, "POST", "/v1.0/applications", map[string]string{"displayName": "Clock"}, 201)
	sp := c.call(admin, "POST", "/v1.0/servicePrincipals", map[string]any{"appId": app["appId"]}, 201)
	server := httptest.NewTLSServer(d)
	defer server.Close()
	query := url.Values{"$filter": {"appId eq '" + app["appId"].(string) + "'"}, "$select": {"appRoles,preferredTokenSigningKeyThumbprint,displayName,id,appId"}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/v1.0/servicePrincipals?"+query.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+admin)
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var page struct {
		Value []map[string]any `json:"value"`
	}
	sp["appRoles"] = []any{}
	sp["preferredTokenSigningKeyThumbprint"] = nil
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&page) != nil || !reflect.DeepEqual(page.Value, []map[string]any{sp}) {
		t.Fatal("unexpected enterprise application projection")
	}
}
