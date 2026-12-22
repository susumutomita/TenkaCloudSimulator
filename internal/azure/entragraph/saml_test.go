package entragraph

import (
	"net/url"
	"path/filepath"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func (c operator) newClient(role string) (string, func() string) {
	c.t.Helper()
	app := c.call(c.admin, "POST", "/v1.0/applications", map[string]string{"displayName": "Directory management"}, 201)
	sp := c.call(c.admin, "POST", "/v1.0/servicePrincipals", map[string]any{"appId": app["appId"]}, 201)["id"].(string)
	c.consent(sp, role, 201)
	credentials := c.call(c.admin, "POST", "/v1.0/applications/"+app["id"].(string)+"/addPassword", `{"passwordCredential":{"displayName":"Disposable"}}`, 200)
	return sp, func() string {
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {graphScope}, "client_id": {app["appId"].(string)}, "client_secret": {credentials["secretText"].(string)}}
		return c.call("", "POST", "/"+c.d.TenantID+"/oauth2/v2.0/token", form, 200)["access_token"].(string)
	}
}

func (c operator) consent(sp, role string, status int) map[string]any {
	c.t.Helper()
	return c.call(c.admin, "POST", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", map[string]string{"principalId": sp, "resourceId": c.d.GraphID, "appRoleId": role}, status)
}

func TestSAMLDirectoryOwnership(t *testing.T) {
	const config = `{"preferredSingleSignOnMode":"saml","appRoleAssignmentRequired":true}`
	file := filepath.Join(t.TempDir(), "directory.db")
	open := func() (*core.Store, operator) {
		store, err := core.New(file)
		if err != nil {
			t.Fatal(err)
		}
		d, admin, err := Open(store.Database())
		if err != nil {
			store.Close()
			t.Fatal(err)
		}
		return store, operator{t, d, admin}
	}
	store, c := open()
	defer store.Close()
	_, reader := c.newClient(readApplications)
	client, writer := c.newClient(writeApplications)
	ro, rw := reader(), writer()
	result := c.call(rw, "POST", "/v1.0/applicationTemplates/"+nonGalleryTemplate+"/instantiate", `{"displayName":"Weather"}`, 201)
	app := result["application"].(map[string]any)
	principal := result["servicePrincipal"].(map[string]any)
	role := principal["appRoles"].([]any)[0].(map[string]any)["id"].(string)
	sp := principal["id"].(string)
	path := "/v1.0/servicePrincipals/" + sp
	incoming := path + "/appRoleAssignedTo"
	binding, err := c.d.BindSAML(sp)
	if err != nil {
		t.Fatal(err)
	}
	tenant, user := binding.Subject()
	if binding.Allows(tenant, user) {
		t.Fatal("unconfigured sign-in")
	}
	other, admin := New()
	foreign := operator{t, other, admin}
	appPath := "/v1.0/applications/" + app["id"].(string)
	rename := map[string]string{"displayName": "Storm Watch"}
	foreign.call(rw, "PATCH", appPath, rename, 401)
	foreign.call(admin, "PATCH", appPath, rename, 404)
	c.call(ro, "PATCH", appPath, rename, 403)
	c.call(rw, "PATCH", appPath, `{"displayName":"Other","appId":"changed"}`, 400)
	c.call(rw, "PATCH", appPath, `{"displayName":"A","displayName":"B"}`, 400)
	if c.call(ro, "GET", appPath, nil, 200)["displayName"] != "Weather" {
		t.Fatal("partial update before authorization or validation")
	}
	c.call(rw, "PATCH", appPath, rename, 204)
	foreign.call(rw, "PATCH", path, config, 401)
	foreign.call(admin, "PATCH", path, config, 404)
	if _, err := other.BindSAML(sp); err == nil {
		t.Fatal("bound a different directory")
	}
	c.call(ro, "PATCH", path, config, 403)
	c.call(rw, "PATCH", path+"?$select=id", config, 400)
	for _, bad := range []string{`{}`, `{"preferredSingleSignOnMode":"saml","appRoleAssignmentRequired":false}`, `{"appRoleAssignmentRequired":null}`, `{"preferredSingleSignOnMode":"oidc"}`, `{"preferredSingleSignOnMode":"saml","unsupported":true}`, `{"appRoleAssignmentRequired":true,"appRoleAssignmentRequired":true}`} {
		c.call(rw, "PATCH", path, bad, 400)
	}
	query := path + "?$select=preferredSingleSignOnMode,appRoleAssignmentRequired"
	got := c.call(ro, "GET", query, nil, 200)
	if got["preferredSingleSignOnMode"] != nil || got["appRoleAssignmentRequired"] != false {
		t.Fatal("failed patch was partial")
	}
	c.call(rw, "PATCH", path, config, 204)
	got = c.call(ro, "GET", query, nil, 200)
	if len(got) != 2 || got["preferredSingleSignOnMode"] != "saml" || got["appRoleAssignmentRequired"] != true || binding.Allows(tenant, user) {
		t.Fatal("unassigned principal or invalid projection")
	}
	body := map[string]string{"principalId": user, "resourceId": sp, "appRoleId": role}
	c.call(rw, "POST", incoming, body, 403)
	c.call(ro, "POST", incoming, body, 403)
	const assignmentRole = "06b708a9-e830-4db3-a914-8e69da51d44f"
	c.consent(client, assignmentRole, 201)
	c.consent(client, assignmentRole, 409)
	c.call(rw, "POST", incoming, body, 403)
	assigner := writer()
	c.call(rw, "POST", path+"/appRoleAssignments", body, 403)
	c.call(assigner, "POST", "/v1.0/servicePrincipals/"+client+"/appRoleAssignments",
		map[string]string{"principalId": client, "resourceId": c.d.GraphID, "appRoleId": readApplications}, 403)
	for key, old := range body {
		body[key] = id()
		c.call(assigner, "POST", incoming, body, 400)
		body[key] = old
	}
	grant := c.call(assigner, "POST", incoming, body, 201)["id"].(string)
	c.call(assigner, "POST", incoming, body, 400)
	c.call(rw, "DELETE", incoming+"/"+grant, nil, 403)
	if !binding.Allows(tenant, user) || binding.Allows(tenant, id()) || binding.Allows(id(), user) {
		t.Fatal("subject boundary")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if binding.Allows(tenant, user) {
		t.Fatal("closed directory allowed sign-in")
	}
	reopened, after := open()
	defer reopened.Close()
	after.call(rw, "GET", path, nil, 401)
	after.call(c.admin, "GET", path, nil, 401)
	view := after.call(after.admin, "GET", appPath, nil, 200)
	if view["displayName"] != "Storm Watch" || view["appId"] != app["appId"] {
		t.Fatal("lost registration after rename")
	}
	restored, err := after.d.BindSAML(sp)
	if err != nil || !restored.Allows(tenant, user) {
		t.Fatal("assignment not durable", err)
	}
	list := after.call(after.admin, "GET", incoming, nil, 200)["value"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != grant {
		t.Fatal("wrong restored grant")
	}
	created := after.call(after.admin, "POST", path+"/addTokenSigningCertificate", map[string]string{"displayName": "CN=Storm Watch"}, 200)
	after.call(after.admin, "PATCH", path, map[string]any{"preferredTokenSigningKeyThumbprint": created["thumbprint"]}, 204)
	if found, ok := after.d.SAMLApplication(app["appId"].(string)); !ok || !found.Assigned || found.Signer == nil {
		t.Fatal("restored application cannot sign in")
	}
	owner, active := open()
	defer owner.Close()
	if restored.Allows(tenant, user) {
		t.Fatal("superseded directory remained active")
	}
	if _, ok := after.d.SAMLApplication(app["appId"].(string)); ok {
		t.Fatal("superseded directory still finds the application")
	}
	if _, _, err := restored.SigningCertificate(); err == nil {
		t.Fatal("superseded directory still gives out its certificate")
	}
	after.call(after.admin, "PATCH", path, config, 503)
	current, err := active.d.BindSAML(sp)
	if err != nil {
		t.Fatal(err)
	}
	active.call(active.admin, "DELETE", incoming+"/"+grant, nil, 204)
	if current.Allows(tenant, user) {
		t.Fatal("revocation did not take effect")
	}
	active.call(active.admin, "DELETE", "/v1.0/applications/"+app["id"].(string), nil, 204)
	final, clean := open()
	defer final.Close()
	clean.call(clean.admin, "GET", path, nil, 404)
}
