package entragraph

import (
	"net/url"
	"reflect"
	"testing"
)

// A program that cleans up after itself searches a group by name and expects an
// empty list, not an error, when no group has that name.
func TestGroupsAreAbsentButSearchable(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	sp, issue := c.newClient(writeApplications)
	const unknown = "/v1.0/groups/45b7d2e7-b882-4a80-ba97-10b7a63b8fa4"
	search := "/v1.0/groups?$select=id,displayName&$filter=" + url.QueryEscape("displayName eq 'Rose''s garden'")
	old := issue()
	c.call(old, "GET", search, nil, 403)
	c.call(old, "DELETE", unknown, nil, 403)
	c.consent(sp, GroupReadWriteAll, 201)
	c.consent(sp, GroupReadWriteAll, 409)
	c.call(old, "GET", search, nil, 403)
	token := issue()
	for _, path := range []string{"/v1.0/groups", search} {
		if got := c.call(token, "GET", path, nil, 200); !reflect.DeepEqual(got, map[string]any{"value": []any{}}) {
			t.Errorf("%s returned %v", path, got)
		}
	}
	c.call(token, "GET", unknown+"?$select=id", nil, 404)
	c.call(token, "DELETE", unknown, nil, 404)
	for _, query := range []string{"$select=password", "$filter=unsupported", "$filter=", "$orderby=displayName"} {
		c.call(token, "GET", "/v1.0/groups?"+query, nil, 400)
	}
	c.call(token, "POST", "/v1.0/groups", `{"displayName":"Garden"}`, 403)
	roles := c.call(token, "GET", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", nil, 200)["value"].([]any)
	if len(roles) != 2 || roles[1].(map[string]any)["appRoleId"] != GroupReadWriteAll {
		t.Error("the group permission is not listed")
	}
}
