package entragraph

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type operator struct {
	t     *testing.T
	d     *Directory
	admin string
}

func (c operator) call(auth, method, path string, input any, status int) map[string]any {
	c.t.Helper()
	media := "application/json"
	var body string
	switch v := input.(type) {
	case string:
		body = v
	case url.Values:
		body = v.Encode()
		media = "application/x-www-form-urlencoded"
	case nil:
	default:
		b, _ := json.Marshal(v)
		body = string(b)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", media)
	if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	w := httptest.NewRecorder()
	c.d.ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		c.t.Fatalf("%s %s got %d, expected %d", method, path, w.Code, status)
	}
	if status == http.StatusNoContent {
		return nil
	}
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		c.t.Fatal("expected JSON")
	}
	return result
}

func TestClientLifecycle(t *testing.T) {
	d, admin := New()
	now := time.Now()
	d.now = func() time.Time { return now }
	client := operator{t, d, admin}
	const name = "Sample Reader's Directory"
	const base = "/v1.0/applications"
	app := client.call(admin, "POST", base, map[string]string{"displayName": name}, 201)
	object := base + "/" + app["id"].(string)
	principal := client.call(admin, "POST", "/v1.0/servicePrincipals", map[string]any{"appId": app["appId"]}, 201)["id"].(string)
	password := map[string]any{"passwordCredential": map[string]string{"displayName": "disposable"}}
	p := client.call(admin, "POST", object+"/addPassword", password, 200)
	client.call(admin, "POST", object+"/addPassword", password, 409)
	listed, _ := client.call(admin, "GET", base+"(appId='"+app["appId"].(string)+"')?$select=displayName,passwordCredentials", nil, 200)["passwordCredentials"].([]any)
	client.call(admin, "GET", base+"(appId='"+id()+"')", nil, 404)
	if found := client.call(admin, "GET", "/v1.0/servicePrincipals(appId='"+app["appId"].(string)+"')", nil, 200); found["id"] != principal {
		t.Errorf("service principal %v", found)
	}
	if len(listed) != 1 {
		t.Fatalf("credentials %v", listed)
	}
	shown := listed[0].(map[string]any)
	if ends, err := time.Parse(time.RFC3339, fmt.Sprint(shown["endDateTime"])); err != nil || !ends.After(now) || shown["keyId"] != p["keyId"] || shown["secretText"] != nil || shown["hint"] != p["secretText"].(string)[:3] {
		t.Errorf("credential %v", shown)
	}
	if read := client.call(admin, "GET", object, nil, 200); read["passwordCredentials"] != nil {
		t.Errorf("a plain read shows %v", read)
	}
	grant := map[string]string{"principalId": principal, "resourceId": d.GraphID, "appRoleId": readApplications}
	path := "/v1.0/servicePrincipals/" + principal + "/appRoleAssignments"
	endpoint := "/" + d.TenantID + "/oauth2/v2.0/token"
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {graphScope}, "client_id": {app["appId"].(string)}, "client_secret": {p["secretText"].(string)}}
	client.call("", "POST", endpoint, form, 401)
	grant["resourceId"] = id()
	client.call(admin, "POST", path, grant, 400)
	grant["resourceId"] = d.GraphID
	assignment := client.call(admin, "POST", path, grant, 201)
	client.call(admin, "POST", path, grant, 409)
	fresh := func() string { return client.call("", "POST", endpoint, form, 200)["access_token"].(string) }
	token := fresh()
	principalPath := "/v1.0/servicePrincipals/" + principal
	if client.call(token, "GET", principalPath, nil, 200)["appId"] != app["appId"] {
		t.Fatal("reader lost enterprise application")
	}
	grants := client.call(token, "GET", path, nil, 200)["value"].([]any)
	if len(grantIDs(t, grants)) != 1 || grants[0].(map[string]any)["id"] != assignment["id"] || grants[0].(map[string]any)["principalId"] != principal {
		t.Fatal("assignment identity changed")
	}
	client.call(token, "POST", path, grant, 403)
	found := client.call(token, "GET", object, nil, 200)
	if len(found) != 3 || found["appId"] != app["appId"] || found["displayName"] != name {
		t.Fatal("application projection mismatch")
	}
	query := url.Values{"$select": {"id,appId,displayName"}, "$filter": {"displayName eq 'Sample Reader''s Directory'"}}
	values := client.call(token, "GET", base+"?"+query.Encode(), nil, 200)["value"].([]any)
	if len(values) != 1 {
		t.Fatal("expected one matching app")
	}
	// A client that can discover the absence of an application cannot
	// instantiate it with the same read-only grant.
	missing := url.Values{"$filter": {"displayName eq 'Weather station'"}, "$select": {"id,appId,displayName"}}
	lookup := base + "?" + missing.Encode()
	if len(client.call(token, "GET", lookup, nil, 200)["value"].([]any)) != 0 {
		t.Fatal("unexpected application before template request")
	}
	client.call(token, "POST", "/v1.0/applicationTemplates/"+id()+"/instantiate", map[string]string{"displayName": "Weather station"}, 403)
	if len(client.call(token, "GET", lookup, nil, 200)["value"].([]any)) != 0 {
		t.Fatal("refused template request changed the directory")
	}
	client.call(token, "DELETE", object, nil, 403)
	client.call(token, "POST", object+"/addPassword", password, 403)
	other, op := New()
	isolated := operator{t, other, op}
	isolated.call(token, "GET", object, nil, 401)
	isolated.call(token, "GET", path, nil, 401)
	isolated.call(op, "GET", path, nil, 404)
	isolated.call(admin, "GET", object, nil, 401)
	isolated.call(op, "GET", object, nil, 404)
	now = now.Add(tokenLifetime)
	client.call(token, "GET", path, nil, 401)
	client.call(token, "GET", object, nil, 401)
	current := fresh()
	client.call(admin, "DELETE", object, nil, 204)
	client.call(current, "GET", object, nil, 401)
	client.call("", "POST", endpoint, form, 401)
	if len(d.grants) != 0 || len(d.apps) != 0 {
		t.Fatal("revoked client retained")
	}
}

func TestRejectUnsupportedContract(t *testing.T) {
	d, admin := New()
	client := operator{t, d, admin}
	const urlPath = "/v1.0/applications"
	client.call("", "GET", urlPath, nil, 401)
	for _, input := range []string{`{}`, `{"displayName":"one","displayName":"two"}`, `{"displayName":"sample","roles":["unsupported"]}`, `{"displayName":"sample"}{}`, `{"displayName":null}`, strings.Repeat("z", 16385)} {
		client.call(admin, "POST", urlPath, input, 400)
	}
	client.call(admin, "GET", urlPath+"?$expand=owners", nil, 400)
	client.call(admin, "GET", "/v1.0/users", nil, 404)
	if len(d.apps) > 0 {
		t.Fatal("invalid request changed state")
	}
}

func TestDirectoryRequestContract(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	const apps = "/v1.0/applications"
	const principals = "/v1.0/servicePrincipals"
	app := c.call(admin, "POST", apps, `{"displayName":"Inventory"}`, 201)
	path := apps + "/" + app["id"].(string)
	reader := map[string]any{"appId": app["appId"]}
	c.call(admin, "POST", principals, reader, 201)
	missing := id()
	for _, tc := range []struct {
		method, path string
		body         any
		status       int
	}{
		{"GET", "/beta/applications", nil, 404},
		{"GET", apps + "?", nil, 400},
		{"GET", apps, "{}", 400},
		{"GET", apps + "?$filter=unknown", nil, 400},
		{"GET", path + "?$filter=unknown", nil, 400},
		{"GET", path + "?$select=id,id", nil, 400},
		{"GET", path + "?$select=preferredTokenSigningKeyThumbprint", nil, 400},
		{"GET", path + "?$select=id,secret", nil, 400},
		{"GET", apps + "?$select=loginUrl", nil, 400},
		{"GET", apps + "?$select=%zz", nil, 400},
		{"GET", apps + "?$select=id&$select=displayName", nil, 400},
		{"POST", apps, "[]", 400},
		{"POST", apps, `{"DisplayName":"Draft"}`, 400},
		{"POST", apps + "?$select=id", `{"displayName":"Draft"}`, 400},
		{"POST", apps, url.Values{"displayName": {"Draft"}}, 400},
		{"POST", principals, map[string]string{"appId": missing}, 400},
		{"POST", principals, reader, 409},
		{"POST", path + "/addPassword", `{"passwordCredential":{"displayName":" "}}`, 400},
		{"POST", apps + "/" + missing + "/addPassword", "{}", 404},
		{"POST", principals + "/" + missing + "/appRoleAssignments", map[string]string{
			"principalId": missing, "resourceId": d.GraphID, "appRoleId": readApplications,
		}, 404},
		{"POST", "/v1.0/users", "{}", 404},
		{"DELETE", apps + "/" + missing, nil, 404},
	} {
		c.call(admin, tc.method, tc.path, tc.body, tc.status)
	}
	token := "/" + d.TenantID + "/oauth2/v2.0/token"
	c.call("", "POST", token, "{}", 400)
	for _, form := range []url.Values{
		{"grant_type": {"client_credentials"}},
		{"grant_type": {"client_credentials"}, "scope": {graphScope, graphScope}, "client_id": {missing}, "client_secret": {id()}},
	} {
		if err := c.call("", "POST", token, form, 400)["error"]; err != "invalid_request" {
			t.Fatal("expected a rejected request before client lookup")
		}
	}
	items := c.call(admin, "GET", apps, nil, 200)["value"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != app["id"] || len(d.grants) != 0 {
		t.Fatal("refused requests changed directory membership or issued grants")
	}
	c.call(admin, "POST", path+"/addPassword", `{"passwordCredential":{"displayName":"first"}}`, 200)
}

func TestDirectoryCapacityAndStableListing(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	const apps = "/v1.0/applications"
	const entry = `{"displayName":"Reader"}`
	for range 64 {
		c.call(admin, "POST", apps, entry, 201)
	}
	c.call(admin, "POST", apps, entry, 429)
	c.call(admin, "POST", "/v1.0/applicationTemplates/"+nonGalleryTemplate+"/instantiate", entry, 429)
	if principals := c.call(admin, "GET", "/v1.0/servicePrincipals", nil, 200)["value"].([]any); len(principals) != 0 {
		t.Fatal("capacity failure created a partial principal")
	}
	list := c.call(admin, "GET", apps, nil, 200)["value"].([]any)
	if len(list) != 64 {
		t.Fatal("unexpected application count")
	}
	var previous string
	for _, item := range list {
		current := item.(map[string]any)["id"].(string)
		if current <= previous {
			t.Fatal("expected unique applications ordered by object ID")
		}
		previous = current
	}
	c.call(admin, "DELETE", apps+"/"+previous, nil, 204)
	c.call(admin, "POST", apps, entry, 201)
	c.call(admin, "GET", apps+"/"+previous, nil, 404)
}

func TestTemplatePermissionLifetime(t *testing.T) {
	d, admin := New()
	now := time.Now()
	d.now = func() time.Time { return now }
	c := operator{t, d, admin}
	const apps = "/v1.0/applications"
	const template = "/v1.0/applicationTemplates/" + nonGalleryTemplate + "/instantiate"
	const name = `{"displayName":"Navigation"}`
	app := c.call(admin, "POST", apps, name, 201)
	path := apps + "/" + app["id"].(string)
	sp := c.call(admin, "POST", "/v1.0/servicePrincipals", map[string]any{"appId": app["appId"]}, 201)["id"].(string)
	grants := "/v1.0/servicePrincipals/" + sp + "/appRoleAssignments"
	role := map[string]string{"principalId": sp, "resourceId": d.GraphID, "appRoleId": "1bfefb4e-e0b5-418b-a88f-73c46d2cc8e9"}
	c.call(admin, "POST", grants, role, 201)
	creds := c.call(admin, "POST", path+"/addPassword", `{"passwordCredential":{"displayName":"Test"}}`, 200)
	issue := func() string {
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {graphScope}, "client_id": {app["appId"].(string)}, "client_secret": {creds["secretText"].(string)}}
		return c.call("", "POST", "/"+d.TenantID+"/oauth2/v2.0/token", form, 200)["access_token"].(string)
	}
	token := issue()
	got := c.call(token, "GET", grants, nil, 200)["value"].([]any)
	if len(got) != 1 || got[0].(map[string]any)["appRoleId"] != role["appRoleId"] {
		t.Fatal("incorrect permission readback")
	}
	other, op := New()
	operator{t, other, op}.call(token, "POST", template, name, 401)
	c.call(token, "POST", template+"?$select=id", name, 400)
	c.call(token, "POST", template, url.Values{"displayName": {"Weather"}}, 400)
	c.call(token, "POST", template, `{"displayName":"Weather","displayName":"Rivers"}`, 400)
	c.call(token, "POST", "/v1.0/applicationTemplates/"+nonGalleryTemplate+"/another/instantiate", name, 404)
	c.call(token, "POST", path+"/addPassword", name, 403)
	now = now.Add(tokenLifetime)
	c.call(token, "POST", template, name, 401)
	renewed := issue()
	created := c.call(renewed, "POST", template, name, 201)
	createdID := created["application"].(map[string]any)["id"].(string)
	c.call(admin, "DELETE", path, nil, 204)
	c.call(renewed, "POST", template, name, 401)
	c.call(admin, "GET", apps+"/"+createdID, nil, 200)
	if len(d.apps) != 1 || len(other.apps) != 0 {
		t.Fatal("refused operation changed directory")
	}
}
