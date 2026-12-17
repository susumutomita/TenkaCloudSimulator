package entragraph

import (
	"encoding/json"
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
	grant := map[string]string{"principalId": principal, "resourceId": d.GraphID, "appRoleId": readApplications}
	path := "/v1.0/servicePrincipals/" + principal + "/appRoleAssignments"
	endpoint := "/" + d.TenantID + "/oauth2/v2.0/token"
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {graphScope}, "client_id": {app["appId"].(string)}, "client_secret": {p["secretText"].(string)}}
	client.call("", "POST", endpoint, form, 401)
	grant["resourceId"] = id()
	client.call(admin, "POST", path, grant, 400)
	grant["resourceId"] = d.GraphID
	client.call(admin, "POST", path, grant, 201)
	client.call(admin, "POST", path, grant, 409)
	fresh := func() string { return client.call("", "POST", endpoint, form, 200)["access_token"].(string) }
	token := fresh()
	found := client.call(token, "GET", object, nil, 200)
	if len(found) != 3 || found["appId"] != app["appId"] || found["displayName"] != name {
		t.Fatal("application projection mismatch")
	}
	query := url.Values{"$select": {"id,appId,displayName"}, "$filter": {"displayName eq 'Sample Reader''s Directory'"}}
	values := client.call(token, "GET", base+"?"+query.Encode(), nil, 200)["value"].([]any)
	if len(values) != 1 {
		t.Fatal("expected one matching app")
	}
	client.call(token, "DELETE", object, nil, 403)
	client.call(token, "POST", object+"/addPassword", password, 403)
	other, op := New()
	isolated := operator{t, other, op}
	isolated.call(token, "GET", object, nil, 401)
	isolated.call(admin, "GET", object, nil, 401)
	isolated.call(op, "GET", object, nil, 404)
	now = now.Add(tokenLifetime)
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
