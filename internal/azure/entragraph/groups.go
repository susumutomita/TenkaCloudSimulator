package entragraph

import (
	"net/http"
	"net/url"
	"strings"
)

// GroupReadWriteAll is the Graph application role. It permits reading and
// deleting a group.
// https://learn.microsoft.com/graph/api/group-delete
const GroupReadWriteAll = "62a82d76-70ea-41e2-9197-370581804d09"

const groupDefaults = "id,deletedDateTime,createdDateTime,description,displayName,groupTypes,mail,mailEnabled,mailNickname,securityEnabled,visibility"

func (d *Directory) groupScope(a *application) map[string]any {
	return map[string]any{"id": a.groupGrant, "appRoleId": GroupReadWriteAll, "resourceId": d.GraphID, "principalId": a.principal}
}

// groupOperation answers searches, reads and deletions of groups. No operation
// creates a group, so a search finds none and every group ID is unknown. The
// management credential is not a lookup client.
func (d *Directory) groupOperation(w http.ResponseWriter, r *http.Request, path string, body []byte, g grant, admin bool) bool {
	collection, _, single := strings.Cut(path, "/")
	read := r.Method == http.MethodGet
	if admin || collection != "groups" || !read && (!single || r.Method != http.MethodDelete) {
		return false
	}
	switch {
	case !g.groups:
		refuse(w, 403)
	case len(body) > 0 || !read && r.URL.RawQuery != "" || !groupQuery(r.URL.RawQuery, !single):
		refuse(w, 400)
	case single:
		refuse(w, 404)
	default:
		respond(w, 200, map[string]any{"value": []any{}})
	}
	return true
}

// groupQuery accepts what a search by name or a read by ID can send.
func groupQuery(raw string, collection bool) bool {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return false
	}
	for key, values := range q {
		if len(values) != 1 || key != "$select" && (key != "$filter" || !collection || !nameFilter.MatchString(values[0])) {
			return false
		}
	}
	known := map[string]any{}
	for _, name := range strings.Split(groupDefaults, ",") {
		known[name] = true
	}
	_, ok := pick(known, q, groupDefaults)
	return ok
}
