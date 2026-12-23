package entragraph

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

// https://learn.microsoft.com/graph/api/user-list?view=graph-rest-1.0
// List only the current directory's actual synthetic member. No new account,
// role assignment, or invitation should result from a lookup.
func TestListUsersConsentAndProjection(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	sp, issue := c.newClient(readApplications)
	old := issue()
	c.call("", "GET", "/v1.0/users", nil, 401)
	c.call(old, "GET", "/v1.0/users", nil, 403)
	_, write := c.newClient(writeApplications)
	c.call(write(), "GET", "/v1.0/users", nil, 403)
	const permission = "df021288-bdef-4463-88db-98f22de89214"
	c.consent(sp, permission, 201)
	c.consent(sp, permission, 409)
	c.call(old, "GET", "/v1.0/users", nil, 403)
	token := issue()
	other, _ := New()
	operator{t, other, ""}.call(token, "GET", "/v1.0/users", nil, 401)
	roles := c.call(token, "GET", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", nil, 200)["value"].([]any)
	if len(roles) != 2 || roles[1].(map[string]any)["appRoleId"] != permission {
		t.Fatal("grant not visible")
	}
	address := "user-" + d.user + "@tenant-" + d.TenantID + ".entra.invalid"
	rows := c.call(token, "GET", "/v1.0/users?$select=mail,id,userPrincipalName", nil, 200)["value"].([]any)
	if len(rows) != 1 {
		t.Fatal("expected one member")
	}
	row := rows[0].(map[string]any)
	if len(row) != 3 || row["id"] != d.user || row["mail"] != address || row["userPrincipalName"] != address {
		t.Fatal("unexpected projection")
	}
	check := func(filter string, count int) {
		t.Helper()
		q := url.Values{"$filter": {filter}, "$select": {"id,userType,accountEnabled"}, "$count": {"true"}}
		req := httptest.NewRequest("GET", "/v1.0/users?"+q.Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("ConsistencyLevel", "eventual")
		w := httptest.NewRecorder()
		d.ServeHTTP(w, req)
		var out struct {
			Count *int `json:"@odata.count"`
			Value []struct {
				ID, UserType   string
				AccountEnabled bool
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Count == nil || *out.Count != count || out.Value == nil || len(out.Value) != count {
			t.Fatalf("unexpected member search result, status %d, want %d rows", w.Code, count)
		}
		if count == 1 && (out.Value[0].ID != d.user || out.Value[0].UserType != "Member" || !out.Value[0].AccountEnabled) {
			t.Fatal("incorrect member")
		}
	}
	check("userType eq 'Guest' and (mail eq '"+address+"' or otherMails/any(a:a eq '"+address+"'))", 0)
	check("userType eq 'Member' and accountEnabled eq true and (mail eq '"+address+"' or userPrincipalName eq '"+address+"')", 1)
	check("mail eq 'elsewhere@example.invalid' or userPrincipalName eq '"+strings.ToUpper(address)+"' and accountEnabled eq true", 1)
	check("accountEnabled eq false or (displayName eq 'A''B' and userType eq 'Member')", 0)
	check("id eq '"+other.user+"'", 0)
	check("accountEnabled eq true or userType eq 'Guest' and accountEnabled eq false", 1)
	check("proxyAddresses/any(p:p eq 'smtp:"+address+"')", 1)
	check("mail eq 'elsewhere@example.invalid' or proxyAddresses/any(p:p eq 'SMTP:"+address+"')", 1)
	check("proxyAddresses/any(p:p eq '"+address+"')", 0)
	check("otherMails/any(m:m eq 'SMTP:"+address+"')", 0)
	c.call(token, "GET", "/v1.0/users?$count=true", nil, 400)
	c.call(token, "POST", "/v1.0/users", map[string]string{"displayName": "Rose"}, 403)
	for _, q := range []string{"$select=id,id", "$select=mail&$select=userType", "$select=password", "$expand=memberOf", "$count=no", "$filter=", "$top=0", "$top=1000", "$top=-1", "$top=", "$top=1&$top=1"} {
		c.call(token, "GET", "/v1.0/users?"+q, nil, 400)
	}
	for _, f := range []string{"unknown eq 'a'", "mail ne 'b'", "accountEnabled eq 'true'", "mail eq true", "accountEnabled eq true or unsupported", "(accountEnabled eq true", "mail eq 'x' more", "otherMails/any(a:b eq 'x')", "proxyAddresses/any(a:b eq 'x')", "proxyAddresses eq 'x'", "mail/any(m:m eq 'x')", strings.Repeat("(", 20) + "accountEnabled eq true" + strings.Repeat(")", 20)} {
		c.call(token, "GET", "/v1.0/users?$filter="+url.QueryEscape(f), nil, 400)
	}
	// An application confirms with these fields whom an invitation names.
	const identity = "$select=id,mail,userPrincipalName,otherMails,proxyAddresses"
	named := c.call(token, "GET", "/v1.0/users/"+d.user+"?"+identity, nil, 200)
	for _, top := range []string{"1", "100", "999"} {
		rows = c.call(token, "GET", "/v1.0/users?$top="+top+"&"+identity, nil, 200)["value"].([]any)
		if len(rows) != 1 || !reflect.DeepEqual(rows[0].(map[string]any)["proxyAddresses"], []any{"SMTP:" + address}) {
			t.Fatalf("$top=%s: %v", top, rows)
		}
	}
	if !reflect.DeepEqual(named["proxyAddresses"], []any{"SMTP:" + address}) || named["mail"] != address {
		t.Fatal(named)
	}
	if _, shown := c.call(token, "GET", "/v1.0/users/"+d.user, nil, 200)["proxyAddresses"]; shown {
		t.Error("proxyAddresses is returned without $select")
	}
	for _, app := range d.apps {
		if app.principal == sp {
			c.call(admin, "DELETE", "/v1.0/applications/"+app.ID, nil, 204)
		}
	}
	c.call(token, "GET", "/v1.0/users", nil, 401)
}
