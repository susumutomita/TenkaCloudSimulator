package main

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entragraph"
)

func TestGraphTemplateRegistrationOverHTTPS(t *testing.T) {
	d, operator := entragraph.New()
	srv := httptest.NewTLSServer(d)
	defer srv.Close()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for file, value := range map[string]string{
		"endpoint": srv.URL + "\n", "tenant-id": d.TenantID + "\n", "graph-id": d.GraphID + "\n",
		"ca.pem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})), "admin-token": operator + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := openGraphRegistration(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reg.client.CloseIdleConnections()
	call := func(method, path, token string, body any, status int, result any) {
		t.Helper()
		if !reg.request(t.Context(), method, path, token, body, status, result) {
			t.Fatalf("%s did not return %d with the expected response", method, status)
		}
	}
	register := func(name, permission string) string {
		t.Helper()
		output := filepath.Join(dir, name+".json")
		err := runEntraGraphRegister(t.Context(), []string{"--directory", dir, "--display-name", name, "--permission", permission, "--output", output}, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var c struct{ ClientID, ClientSecret, TenantID string }
		raw, err := os.ReadFile(output)
		if err != nil || json.Unmarshal(raw, &c) != nil || c.TenantID != d.TenantID {
			t.Fatal("invalid private registration")
		}
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {"https://graph.microsoft.com/.default"}, "client_id": {c.ClientID}, "client_secret": {c.ClientSecret}}
		var issued struct {
			Token string `json:"access_token"`
		}
		call("POST", "/"+d.TenantID+"/oauth2/v2.0/token", "", form, 200, &issued)
		if issued.Token == "" || issued.Token == operator {
			t.Fatal("no scoped token")
		}
		return issued.Token
	}
	for _, permission := range []string{"", "Application.*", "Application.ReadWrite.OwnedBy"} {
		if err := runEntraGraphRegister(t.Context(), []string{"--directory", dir, "--display-name", "Unsupported", "--permission", permission, "--output", filepath.Join(dir, "invalid.json")}, io.Discard); err == nil {
			t.Fatal("accepted unsupported permission")
		}
	}
	reader := register("Reporter", "Application.Read.All")
	writer := register("Publisher", "Application.ReadWrite.All")
	const path = "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate"
	body := map[string]string{"displayName": "Weather maps"}
	call("POST", path, reader, body, 403, nil)
	var matches struct{ Value []map[string]any }
	byName := url.Values{"$filter": {"displayName eq 'Weather maps'"}, "$select": {"id,appId,displayName"}}
	call("GET", "/v1.0/applications?"+byName.Encode(), reader, nil, 200, &matches)
	if matches.Value == nil || len(matches.Value) != 0 {
		t.Fatal("a refused request created a directory entry")
	}
	call("POST", path, writer, map[string]string{"displayName": ""}, 400, nil)
	call("POST", path, writer, map[string]string{"displayName": "Invalid", "extra": "unsupported"}, 400, nil)
	call("POST", "/v1.0/applicationTemplates/00000000-0000-0000-0000-000000000000/instantiate", writer, body, 404, nil)
	type role struct {
		ID, DisplayName    string
		IsEnabled          bool
		AllowedMemberTypes []string
	}
	type object struct {
		ID, AppID, DisplayName, ApplicationTemplateID string
		AppRoles                                      []role
	}
	var result struct{ Application, ServicePrincipal object }
	call("POST", path, writer, body, 201, &result)
	app, sp := result.Application, result.ServicePrincipal
	if app.ID == sp.ID || !graphRegisterID.MatchString(app.ID) || !graphRegisterID.MatchString(sp.ID) || !graphRegisterID.MatchString(app.AppID) || app.AppID != sp.AppID || app.DisplayName != body["displayName"] || sp.DisplayName != app.DisplayName || app.ApplicationTemplateID == "" || app.ApplicationTemplateID != sp.ApplicationTemplateID {
		t.Fatal("application and principal are not linked")
	}
	if len(sp.AppRoles) != 1 || sp.AppRoles[0].DisplayName != "msiam_access" || !reflect.DeepEqual(app.AppRoles, sp.AppRoles) || !graphRegisterID.MatchString(sp.AppRoles[0].ID) || !sp.AppRoles[0].IsEnabled || !reflect.DeepEqual(sp.AppRoles[0].AllowedMemberTypes, []string{"User"}) {
		t.Fatal("template role is not stable and assignable")
	}
	call("GET", "/v1.0/applications?"+byName.Encode(), reader, nil, 200, &matches)
	if len(matches.Value) != 1 || len(matches.Value[0]) != 3 || matches.Value[0]["id"] != app.ID {
		t.Fatal("application list projection mismatch")
	}
	var readApp, readSP object
	call("GET", "/v1.0/applications/"+app.ID, writer, nil, 200, &readApp)
	call("GET", "/v1.0/servicePrincipals/"+sp.ID, reader, nil, 200, &readSP)
	if !reflect.DeepEqual(app, readApp) || !reflect.DeepEqual(sp, readSP) {
		t.Fatal("readback mismatch")
	}
	// A client can poll for the directory object and its replicated roles
	// independently, without fetching the complete resources.
	var appFields, principalFields map[string]json.RawMessage
	call("GET", "/v1.0/applications/"+app.ID+"?$select=id", writer, nil, 200, &appFields)
	call("GET", "/v1.0/servicePrincipals/"+sp.ID+"?$select=id,appRoles", writer, nil, 200, &principalFields)
	var roles []role
	if len(appFields) != 1 || string(appFields["id"]) != `"`+app.ID+`"` ||
		len(principalFields) != 2 || string(principalFields["id"]) != `"`+sp.ID+`"` ||
		json.Unmarshal(principalFields["appRoles"], &roles) != nil || !reflect.DeepEqual(roles, sp.AppRoles) {
		t.Fatal("projected directory readback mismatch")
	}
	var reused object
	call("GET", "/v1.0/applications/"+app.ID+"?$select=id,appId,displayName", reader, nil, 200, &reused)
	if !reflect.DeepEqual(reused, object{ID: app.ID, AppID: app.AppID, DisplayName: app.DisplayName}) {
		t.Fatal("application lookup returned unexpected fields")
	}
	var lookup struct{ Value []object }
	q := url.Values{"$filter": {"appId eq '" + app.AppID + "'"}, "$select": {"id,appId,displayName,appRoles,preferredTokenSigningKeyThumbprint"}}
	call("GET", "/v1.0/servicePrincipals?"+q.Encode(), writer, nil, 200, &lookup)
	if len(lookup.Value) != 1 || lookup.Value[0].ID != sp.ID || !reflect.DeepEqual(lookup.Value[0].AppRoles, sp.AppRoles) {
		t.Fatal("filtered service principal lookup mismatch")
	}
	assignmentPath := "/v1.0/servicePrincipals/" + sp.ID + "/appRoleAssignments"
	var grants struct{ Value []json.RawMessage }
	call("GET", assignmentPath, reader, nil, 200, &grants)
	if grants.Value == nil || len(grants.Value) != 0 {
		t.Fatal("template implicitly granted Graph permissions")
	}
	call("POST", assignmentPath, writer, map[string]string{"resourceId": d.GraphID, "principalId": sp.ID, "appRoleId": "1bfefb4e-e0b5-418b-a88f-73c46d2cc8e9"}, 403, nil)
	call("DELETE", "/v1.0/applications/"+app.ID, operator, nil, 204, nil)
	call("GET", "/v1.0/servicePrincipals/"+sp.ID, reader, nil, 404, nil)
}
