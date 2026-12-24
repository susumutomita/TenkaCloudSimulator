package entragraph

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// OrganizationReadAll is the Graph application role.
const OrganizationReadAll = "498476ce-e0fe-48b0-b801-37ba7e2685c6"

func (d *Directory) organizationScope(a *application) map[string]any {
	return map[string]any{"id": a.organizationGrant, "appRoleId": OrganizationReadAll, "resourceId": d.GraphID, "principalId": a.principal}
}

// readTenant answers the reads of the directory's member and organization.
// They need a client with its own permission. The management credential is
// not a lookup client.
func (d *Directory) readTenant(w http.ResponseWriter, r *http.Request, path string, g grant, admin bool) bool {
	collection, rest, single := strings.Cut(path, "/")
	if admin || collection != "users" && collection != "organization" {
		return false
	}
	user, ok := d.member()
	key, assignments := strings.CutSuffix(rest, "/appRoleAssignments")
	known := key == d.user || ok && strings.EqualFold(key, user["userPrincipalName"].(string))
	switch {
	case collection == "organization" && !g.organization, assignments && !g.assign, collection == "users" && !assignments && !g.users:
		refuse(w, 403)
	case !ok:
		refuse(w, 503)
	case path == "users":
		d.listUsers(w, r)
	case collection == "organization" && (!single || rest == d.TenantID):
		d.readOrganization(w, r.URL.RawQuery, user, !single)
	case collection == "organization" || !known:
		refuse(w, 404)
	case assignments && r.URL.RawQuery != "":
		refuse(w, 400)
	case assignments:
		d.listUserAssignments(w)
	default:
		if fields, ok := selected(user, r.URL.RawQuery, userDefaults); ok {
			respond(w, 200, fields)
		} else {
			refuse(w, 400)
		}
	}
	return true
}

// The initial domain is the one in the member's address.
// https://learn.microsoft.com/graph/api/organization-get
func (d *Directory) readOrganization(w http.ResponseWriter, raw string, user map[string]any, collection bool) {
	_, domain, _ := strings.Cut(user["mail"].(string), "@")
	fields, ok := selected(map[string]any{"id": d.TenantID, "displayName": "Synthetic directory", "verifiedDomains": []any{map[string]any{
		"capabilities": "Email", "isDefault": true, "isInitial": true, "name": domain, "type": "Managed"}}}, raw, "id,displayName,verifiedDomains")
	switch {
	case !ok:
		refuse(w, 400)
	case collection:
		respond(w, 200, map[string]any{"value": []any{fields}})
	default:
		respond(w, 200, fields)
	}
}

// selected projects one object by a query that may only hold $select.
func selected(object map[string]any, raw, defaults string) (map[string]any, bool) {
	q, err := url.ParseQuery(raw)
	if err != nil || len(q) > 1 || len(q) == 1 && len(q["$select"]) != 1 {
		return nil, false
	}
	return pick(object, q, defaults)
}

// https://learn.microsoft.com/graph/api/user-list-approleassignments
func (d *Directory) listUserAssignments(w http.ResponseWriter) {
	rows := make([]map[string]any, 0, len(d.apps))
	for _, a := range d.apps {
		if a.assignment != "" {
			rows = append(rows, d.userAssignment(a))
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i]["id"].(string) < rows[j]["id"].(string) })
	respond(w, 200, map[string]any{"value": rows})
}
