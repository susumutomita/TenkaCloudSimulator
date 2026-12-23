package entragraph

import (
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyConsentBindingAndStorage(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "directory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	open := func() operator {
		d, admin, err := Open(store.Database())
		if err != nil {
			t.Fatal(err)
		}
		return operator{t, d, admin}
	}
	c := open()
	client, issue := c.newClient(writeApplications)
	stale := issue()
	c.consent(client, PolicyReadWriteApplicationConfiguration, 201)
	c.consent(client, PolicyReadAll, 409)
	token := issue()
	reader, read := c.newClient(readApplications)
	c.consent(reader, PolicyReadAll, 201)
	viewer := read()
	editor, edit := c.newClient(writeApplications)
	c.consent(editor, PolicyReadAll, 201)
	link := edit()
	const collection = "/v1.0/policies/claimsMappingPolicies"
	const definition = `{"ClaimsMappingPolicy":{"Version":1,"IncludeBasicClaimSet":"true","ClaimsSchema":[{"Source":"user","ID":"userprincipalname","SamlClaimType":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"}]}}`
	input := func(def string) map[string]any {
		return map[string]any{"displayName": "Books' Club", "definition": []string{def}, "isOrganizationDefault": false}
	}
	c.call(stale, "GET", collection, nil, 403)
	c.call(link, "POST", collection, input(definition), 403)
	c.call(viewer, "POST", collection, input(definition), 403)
	for _, bad := range []string{
		strings.Replace(definition, "emailaddress", "role", 1),
		strings.Replace(definition, "userprincipalname", "objectid", 1),
		strings.Replace(definition, "userprincipalname", "userprincipalname\",\"Value\":\"literal", 1),
		strings.Replace(definition, "true", "false", 1),
		strings.Replace(definition, `"Version":1`, `"Version":2,"Version":1`, 1),
		strings.Replace(definition, "user\"", "external\"", 1),
		strings.Replace(definition, "emailaddress", "nameidentifier", 1),
	} {
		c.call(token, "POST", collection, input(bad), 400)
	}
	org := input(definition)
	org["isOrganizationDefault"] = true
	c.call(token, "POST", collection, org, 400)
	p := c.call(token, "POST", collection, input(definition), 201)["id"].(string)
	q := url.Values{"$select": {"id,displayName"}, "$filter": {"displayName eq 'Books'' Club'"}}
	entries := c.call(viewer, "GET", collection+"?"+q.Encode(), nil, 200)["value"].([]any)
	if len(entries) != 1 || len(entries[0].(map[string]any)) != 2 || entries[0].(map[string]any)["id"] != p {
		t.Fatal("policy projection")
	}
	c.call(viewer, "GET", collection+"?$select=id&$select=definition", nil, 400)
	c.call(viewer, "GET", collection+"?$select=unknown", nil, 400)
	target := c.call(token, "POST", "/v1.0/applicationTemplates/"+nonGalleryTemplate+"/instantiate", map[string]string{"displayName": "Museum"}, 201)
	sp := target["servicePrincipal"].(map[string]any)["id"].(string)
	path := "/v1.0/servicePrincipals/" + sp + "/claimsMappingPolicies"
	ref := map[string]string{"@odata.id": policyURI + p}
	c.call(viewer, "GET", path, nil, 403)
	c.call(viewer, "POST", path+"/$ref", ref, 403)
	c.call(stale, "POST", path+"/$ref", ref, 403)
	c.call(link, "POST", path+"/$ref", map[string]string{"@odata.id": "https://example.invalid/" + p}, 400)
	c.call(link, "POST", path+"/$ref", map[string]string{"@odata.id": policyURI + id()}, 404)
	c.call(link, "POST", path+"/$ref", ref, 204)
	c.call(link, "POST", path+"/$ref", ref, 400)
	c.call(link, "DELETE", path+"/"+id()+"/$ref", nil, 404)
	bound, err := c.d.BindSAML(sp)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Allows(bound.Subject()) {
		t.Fatal("policy authorized user")
	}
	other, admin := New()
	stranger := operator{t, other, admin}
	stranger.call(token, "GET", collection, nil, 401)
	stranger.call(admin, "GET", collection+"/"+p, nil, 404)
	fresh := open()
	c.call(token, "GET", collection, nil, 503)
	fresh.call(token, "GET", collection, nil, 401)
	if fresh.call(fresh.admin, "GET", collection+"/"+p, nil, 200)["definition"].([]any)[0] != definition {
		t.Fatal("policy lost on reload")
	}
	got := fresh.call(fresh.admin, "GET", path, nil, 200)["value"].([]any)
	if len(got) != 1 || got[0].(map[string]any)["id"] != p {
		t.Fatal("assignment lost on reload")
	}
	fresh.call(fresh.admin, "DELETE", path+"/"+p+"/$ref", nil, 204)
	if len(fresh.call(fresh.admin, "GET", path, nil, 200)["value"].([]any)) != 0 {
		t.Fatal("reference left attached")
	}
	fresh.call(fresh.admin, "GET", collection+"/"+p, nil, 200)
	fresh.call(fresh.admin, "POST", path+"/$ref", ref, 204)
	fresh.call(fresh.admin, "DELETE", "/v1.0/applications/"+target["application"].(map[string]any)["id"].(string), nil, 204)
	reloaded := open()
	reloaded.call(reloaded.admin, "GET", path, nil, 404)
	if _, err := store.Database().Exec("UPDATE entra_claims SET definition='{}'"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(store.Database()); err == nil {
		t.Fatal("accepted invalid persisted mapping")
	}
}
