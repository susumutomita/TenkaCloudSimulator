package entragraph

import (
	"net/url"
	"slices"
	"testing"
)

func TestConsentGivesOnlyWhatARequestNeeds(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	const template = "/v1.0/applicationTemplates/" + nonGalleryTemplate + "/instantiate"
	app := c.call(admin, "POST", "/v1.0/applications", `{"displayName":"Reader"}`, 201)
	object := "/v1.0/applications/" + app["id"].(string)
	principal := c.call(admin, "POST", "/v1.0/servicePrincipals", map[string]any{"appId": app["appId"]}, 201)["id"].(string)
	grants := "/v1.0/servicePrincipals/" + principal + "/appRoleAssignments"
	c.call(admin, "POST", grants, map[string]string{"principalId": principal, "resourceId": d.GraphID, "appRoleId": readApplications}, 201)
	creds := c.call(admin, "POST", object+"/addPassword", `{"passwordCredential":{"displayName":"Test"}}`, 200)
	issue := func() string {
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {graphScope}, "client_id": {app["appId"].(string)}, "client_secret": {creds["secretText"].(string)}}
		return c.call("", "POST", "/"+d.TenantID+"/oauth2/v2.0/token", form, 200)["access_token"].(string)
	}
	token := issue()
	// A directory consents to nothing by itself.
	c.call(token, "POST", template, `{"displayName":"Weather"}`, 403)

	var consents []string
	d.ConsentTo(func(application, permission string) { consents = append(consents, application+" "+permission) })
	expect := func(want ...string) {
		t.Helper()
		if !slices.Equal(consents, want) {
			t.Fatalf("consents %q, want %q", consents, want)
		}
		consents = nil
	}
	c.call(token, "GET", "/v1.0/applications", nil, 200)
	c.call(token, "POST", template, `{"displayName":""}`, 400)
	expect("Reader Application.ReadWrite.All")
	created := c.call(token, "POST", template, `{"displayName":"Weather"}`, 201)
	expect()
	if len(d.apps) != 2 {
		t.Fatalf("%d applications after one creation", len(d.apps))
	}
	c.call(token, "GET", "/v1.0/organization", nil, 200)
	expect("Reader Organization.Read.All")
	// A later token has the permissions, too.
	c.call(issue(), "GET", "/v1.0/organization", nil, 200)
	expect()
	// No permission lets an application remove a registration with credentials.
	c.call(token, "DELETE", object, nil, 403)
	c.call(token, "POST", object+"/addPassword", `{"passwordCredential":{"displayName":"Test"}}`, 403)
	expect()
	c.call(token, "DELETE", "/v1.0/applications/"+created["application"].(map[string]any)["id"].(string), nil, 204)
	expect()
	c.call("unknown", "GET", "/v1.0/organization", nil, 401)
}
