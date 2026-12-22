package entragraph

import (
	"net/http"
	"slices"
	"strings"
)

// The global non-gallery template is the only template in this directory.
// https://learn.microsoft.com/graph/api/applicationtemplate-instantiate
const nonGalleryTemplate = "8adf8e6e-67b2-4cf2-a259-e3dc5476c621"

type applicationRole struct {
	ID                 string   `json:"id"`
	DisplayName        string   `json:"displayName"`
	Description        string   `json:"description"`
	Origin             string   `json:"origin"`
	AllowedMemberTypes []string `json:"allowedMemberTypes"`
	IsEnabled          bool     `json:"isEnabled"`
	Value              *string  `json:"value"`
}

// The caller holds the directory lock. Publish the complete pair once.
// Template instantiation never creates client credentials or Graph grants.
func (d *Directory) instantiate(w http.ResponseWriter, path string, body []byte) {
	parts := strings.Split(path, "/")
	if len(parts) != 3 || !strings.EqualFold(parts[1], nonGalleryTemplate) {
		refuse(w, 404)
		return
	}
	values, ok := object(body, "displayName")
	name := field(values["displayName"])
	if !ok || name == "" {
		refuse(w, 400)
		return
	}
	if len(d.apps) >= maxApplications {
		refuse(w, 429)
		return
	}
	app := &application{
		ID: id(), AppID: id(), Name: name, principal: id(), TemplateID: nonGalleryTemplate,
		Roles: templateRoles(id()),
	}
	if !d.save(app) {
		refuse(w, 503)
		return
	}
	respond(w, 201, map[string]any{"application": app.applicationFields(nil), "servicePrincipal": app.principalFields(nil)})
}

func templateRoles(roleID string) []applicationRole {
	return []applicationRole{{ID: roleID, DisplayName: "msiam_access", Description: "msiam_access", Origin: "Application", AllowedMemberTypes: []string{"User"}, IsEnabled: true}}
}

// trusted tells whether the operator gave an application credentials or a
// Graph permission. Every further permission needs the first one.
func (a *application) trusted() bool { return a.secret != [32]byte{} || a.assignmentID != "" }

// Keep the same resource, assignment, policy and signing handle across a change.
func (d *Directory) updateTemplateApplication(w http.ResponseWriter, objectID string, body []byte) {
	a := d.apps[objectID]
	if a == nil || a.TemplateID != nonGalleryTemplate {
		refuse(w, 404)
		return
	}
	updated := *a
	err := updated.patchApplication(body)
	if err == nil && d.identifierTaken(&updated) {
		err = refusal("Another object with the same value for property identifierUris already exists.")
	}
	if err != nil {
		refuseWith(w, 400, badRequest, err.Error())
		return
	}
	if !d.save(&updated) {
		refuse(w, 503)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// An identifier URI names one application of the directory.
func (d *Directory) identifierTaken(candidate *application) bool {
	for _, a := range d.apps {
		if a.ID != candidate.ID && slices.ContainsFunc(candidate.Identifiers, func(uri string) bool { return slices.Contains(a.Identifiers, uri) }) {
			return true
		}
	}
	return false
}
