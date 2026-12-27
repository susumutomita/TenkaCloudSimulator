package entragraph

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Project only directory attributes. Neither credentials nor the application
// registration's object ID belong on the service principal. The sign-on
// settings of a plain registration appear only when the caller selects them.
func (a *application) principalFields(selected map[string]bool) map[string]any {
	fields := a.directoryFields(a.principal)
	if a.TemplateID != "" || selected != nil {
		a.settings.principalFields(fields, a.AppID)
	}
	if a.mode != "" {
		fields["preferredSingleSignOnMode"] = a.mode
	}
	if a.required {
		fields["appRoleAssignmentRequired"] = true
	}
	return fields
}

func (a *application) applicationFields(selected map[string]bool) map[string]any {
	fields := a.directoryFields(a.ID)
	if a.TemplateID != "" || selected != nil {
		a.settings.applicationFields(fields)
	}
	if selected["passwordCredentials"] {
		fields["passwordCredentials"] = []any{}
		if a.password != nil {
			fields["passwordCredentials"] = []any{a.password}
		}
	}
	return fields
}

func (a *application) directoryFields(objectID string) map[string]any {
	fields := map[string]any{"id": objectID, "appId": a.AppID, "displayName": a.Name}
	if a.TemplateID != "" {
		fields["applicationTemplateId"] = a.TemplateID
		fields["appRoles"] = a.Roles
	}
	return fields
}

func (d *Directory) assignment(a *application) map[string]any {
	return map[string]any{"id": a.assignmentID, "appRoleId": a.permission, "resourceId": d.GraphID, "principalId": a.principal}
}

func (d *Directory) assignmentScope(a *application) map[string]any {
	return map[string]any{"id": a.assignmentGrant, "appRoleId": AppRoleAssignmentReadWriteAll, "resourceId": d.GraphID, "principalId": a.principal}
}

func (d *Directory) policyScope(a *application) map[string]any {
	return map[string]any{"id": a.policyGrant, "appRoleId": a.policyPermission, "resourceId": d.GraphID, "principalId": a.principal}
}

var clientFilter = regexp.MustCompile("^appId eq '([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})'$")

type directoryQuery struct {
	name, client string
	selectFields map[string]bool
}

func (q directoryQuery) matches(a *application) bool {
	return (q.client == "" || q.client == a.AppID) && (q.name == "" || q.name == a.Name)
}

const sharedSelect = "id appId displayName applicationTemplateId appRoles "

var (
	applicationSelect = strings.Fields(sharedSelect + "identifierUris groupMembershipClaims api web passwordCredentials")
	principalSelect   = strings.Fields(sharedSelect + "keyCredentials preferredSingleSignOnMode appRoleAssignmentRequired " +
		"preferredTokenSigningKeyThumbprint replyUrls loginUrl servicePrincipalNames")
)

func parseDirectoryQuery(raw string, collection bool, known []string) (directoryQuery, bool) {
	var q directoryQuery
	params, err := url.ParseQuery(raw)
	if err != nil {
		return q, false
	}
	for key, values := range params {
		if len(values) != 1 {
			return q, false
		}
		switch key {
		case "$select":
			q.selectFields = make(map[string]bool)
			for _, field := range strings.Split(values[0], ",") {
				if !slices.Contains(known, field) || q.selectFields[field] {
					return q, false
				}
				q.selectFields[field] = true
			}
		case "$filter":
			if !collection {
				return q, false
			}
			if m := nameFilter.FindStringSubmatch(values[0]); m != nil {
				q.name = strings.ReplaceAll(m[1], "''", "'")
			} else if m := clientFilter.FindStringSubmatch(values[0]); m != nil {
				q.client = strings.ToLower(m[1])
			} else {
				return q, false
			}
		default:
			return q, false
		}
	}
	return q, true
}

// Project a fresh object. The caller chooses which directory ID to expose.
// Directory grants are distinct from the roles this application exposes.
func (a *application) project(fields map[string]any, selected map[string]bool) map[string]any {
	if selected == nil {
		return fields
	}
	if selected["applicationTemplateId"] && a.TemplateID == "" {
		fields["applicationTemplateId"] = nil
	}
	if selected["appRoles"] && a.Roles == nil {
		fields["appRoles"] = []applicationRole{}
	}
	if selected["preferredSingleSignOnMode"] && a.mode == "" {
		fields["preferredSingleSignOnMode"] = nil
	}
	if selected["appRoleAssignmentRequired"] {
		fields["appRoleAssignmentRequired"] = a.required
	}
	if selected["preferredTokenSigningKeyThumbprint"] {
		fields["preferredTokenSigningKeyThumbprint"] = nil
		if a.preferred != nil {
			fields["preferredTokenSigningKeyThumbprint"] = a.preferred.thumbprint
		}
	}
	for key := range fields {
		if !selected[key] {
			delete(fields, key)
		}
	}
	return fields
}

func (d *Directory) readPrincipals(w http.ResponseWriter, parts []string, raw string) {
	incoming := len(parts) == 3 && parts[2] == "appRoleAssignedTo"
	assignments := incoming || (len(parts) == 3 && parts[2] == "appRoleAssignments")
	if (len(parts) > 2 && !assignments) || (len(parts) > 1 && parts[1] == "") {
		refuse(w, 404)
		return
	}
	collection := len(parts) == 1
	q, ok := parseDirectoryQuery(raw, collection, principalSelect)
	if !ok || (assignments && raw != "") {
		refuse(w, 400)
		return
	}
	var matches []*application
	for _, a := range d.apps {
		if a.principal == "" || (!collection && parts[1] != a.principal) || !q.matches(a) {
			continue
		}
		matches = append(matches, a)
	}
	if !collection && len(matches) == 0 {
		refuse(w, 404)
		return
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].principal < matches[j].principal })
	rows := make([]map[string]any, 0, len(matches))
	for _, a := range matches {
		if incoming {
			if a.assignment != "" {
				rows = append(rows, d.userAssignment(a))
			}
			continue
		}
		if assignments {
			if a.assignmentID != "" {
				rows = append(rows, d.assignment(a))
				if a.userGrant != "" {
					rows = append(rows, d.userScope(a))
				}
				if a.inviteGrant != "" {
					rows = append(rows, d.inviteScope(a))
				}
				if a.organizationGrant != "" {
					rows = append(rows, d.organizationScope(a))
				}
				if a.groupGrant != "" {
					rows = append(rows, d.groupScope(a))
				}
				if a.policyGrant != "" {
					rows = append(rows, d.policyScope(a))
				}
				if a.assignmentGrant != "" {
					rows = append(rows, d.assignmentScope(a))
				}
			}
			continue
		}
		fields := a.project(a.principalFields(q.selectFields), q.selectFields)
		if q.selectFields["keyCredentials"] {
			keys := make([]map[string]any, 0, len(a.certificates)*2)
			for _, c := range a.certificates {
				keys = append(keys, c.projection(false, false), c.projection(true, !collection))
			}
			fields["keyCredentials"] = keys
		}
		rows = append(rows, fields)
	}
	if !collection && !assignments {
		respond(w, 200, rows[0])
		return
	}
	respond(w, 200, map[string]any{"value": rows})
}
