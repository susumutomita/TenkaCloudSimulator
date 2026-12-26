package entragraph

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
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
	address := "user-" + d.user + "@" + entraclaims.SyntheticDomain(d.TenantID)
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
	check("proxyAddresses/any(p:p eq 'SMTP:"+address+"')", 1)
	check("proxyAddresses/any(p:p eq '"+address+"')", 0)
	c.call(token, "GET", "/v1.0/users?$count=true", nil, 400)
	c.call(token, "POST", "/v1.0/users", map[string]string{"displayName": "Rose"}, 403)
	for _, q := range []string{"$select=id,id", "$select=mail&$select=userType", "$select=password", "$expand=memberOf", "$count=no", "$filter="} {
		c.call(token, "GET", "/v1.0/users?"+q, nil, 400)
	}
	for _, f := range []string{"unknown eq 'a'", "mail ne 'b'", "accountEnabled eq 'true'", "mail eq true", "accountEnabled eq true or unsupported", "(accountEnabled eq true", "mail eq 'x' more", "otherMails/any(a:b eq 'x')", strings.Repeat("(", 20) + "accountEnabled eq true" + strings.Repeat(")", 20)} {
		c.call(token, "GET", "/v1.0/users?$filter="+url.QueryEscape(f), nil, 400)
	}
	for _, app := range d.apps {
		if app.principal == sp {
			c.call(admin, "DELETE", "/v1.0/applications/"+app.ID, nil, 204)
		}
	}
	c.call(token, "GET", "/v1.0/users", nil, 401)
}

// An application that gets the refusal of an invitation looks the person up by
// every address before it assigns a role to them.
func TestUsersCanBeFoundByProxyAddress(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	sp, issue := c.newClient(readApplications)
	c.consent(sp, UserReadAll, 201)
	token := issue()
	get := func(path string, status int) map[string]any {
		t.Helper()
		return c.call(token, "GET", "/v1.0/users"+path, nil, status)
	}
	list := func(filter, options string) []any {
		t.Helper()
		return get("?$filter="+url.QueryEscape(filter)+options, 200)["value"].([]any)
	}
	address := "user-" + d.user + "@" + entraclaims.SyntheticDomain(d.TenantID)
	proxy := func(value string) string { return "proxyAddresses/any(p:p eq '" + value + "')" }
	same := func(got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}

	const identity = "$select=id,mail,userPrincipalName,otherMails,proxyAddresses"
	person := map[string]any{"id": d.user, "mail": address, "userPrincipalName": address, "otherMails": []any{}, "proxyAddresses": []any{"SMTP:" + address}}
	defaults := map[string]any{"id": d.user, "displayName": userName, "mail": address, "userPrincipalName": address}
	same(get("/"+d.user+"?"+identity, 200), person)
	same(get("/"+d.user, 200), defaults)
	same(get("", 200), map[string]any{"value": []any{defaults}})
	same(get("?$select=proxyAddresses", 200), map[string]any{"value": []any{map[string]any{"proxyAddresses": []any{"SMTP:" + address}}}})

	for _, value := range []string{"smtp:" + address, "SMTP:" + strings.ToUpper(address)} {
		same(list(proxy(value), ""), []any{defaults})
		same(list("mail eq 'elsewhere@example.invalid' or "+proxy(value), "&$top=1&"+identity), []any{person})
	}
	other, _ := New()
	for _, value := range []string{address, "smtp:" + strings.TrimSuffix(address, "d"), "smtp:" + strings.Replace(address, entraclaims.SyntheticDomain(d.TenantID), entraclaims.SyntheticDomain(other.TenantID), 1), "smtp:" + strings.Replace(address, d.user, other.user, 1)} {
		same(list(proxy(value), "&$top=1&"+identity), []any{})
	}
	same(list("otherMails/any(m:m eq 'SMTP:"+address+"')", ""), []any{})

	for _, size := range []string{"1", "01", "10", "0999", "999"} {
		same(get("?$top="+size, 200)["value"], []any{defaults})
	}
	refused := map[string]any{"error": map[string]any{"code": "Request_BadRequest", "message": "Directory request refused."}}
	for _, size := range []string{"", "0", "00", "-1", "1x", "1000", "01000", "1&$top=1"} {
		same(get("?$top="+size, 400), refused)
	}
	for _, filter := range []string{"proxyAddresses/any(a:b eq 'x')", "proxyAddresses eq 'x'", "mail/any(m:m eq 'x')"} {
		same(get("?$filter="+url.QueryEscape(filter), 400), refused)
	}
	same(get("/"+d.user+"?$top=1", 400), refused)
}
