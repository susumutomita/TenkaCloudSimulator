package entragraph

import (
	"crypto"
	"errors"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
	"net/http"
	"slices"
	"strings"
)

// AppRoleAssignmentReadWriteAll is separate from Application.ReadWrite.All. The directory operator must
// explicitly consent to this additional permission on a registered client.
const AppRoleAssignmentReadWriteAll = "06b708a9-e830-4db3-a914-8e69da51d44f"

type signOn struct {
	certificates []*certificate
	preferred    *certificate
	mode         string
	required     bool
	assignment   string
}

func (d *Directory) principal(sp string) *application {
	for _, a := range d.apps {
		if sp != "" && a.principal == sp {
			return a
		}
	}
	return nil
}

// SAMLAccess is a read-only, directory-bound decision for the trusted
// launcher. It cannot issue credentials or mutate the trust registration.
type SAMLAccess struct {
	directory         *Directory
	object, principal string
}

func (d *Directory) BindSAML(principal string) (*SAMLAccess, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.principal(principal)
	if a == nil || a.TemplateID != nonGalleryTemplate || !d.current() {
		return nil, errors.New("unknown synthetic SAML application")
	}
	return &SAMLAccess{d, a.ID, principal}, nil
}

func (b *SAMLAccess) Subject() (tenant, user string) {
	if b == nil || b.directory == nil {
		return "", ""
	}
	return b.directory.TenantID, b.directory.user
}

func (b *SAMLAccess) Allows(tenant, user string) bool {
	_, ok := b.AssertionMapping(tenant, user)
	return ok
}

// AssertionMapping takes one authorization and claim snapshot at code consumption.
func (b *SAMLAccess) AssertionMapping(tenant, user string) (entraclaims.Mapping, bool) {
	if b == nil || b.directory == nil {
		return entraclaims.Mapping{}, false
	}
	d := b.directory
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.apps[b.object]
	if a == nil || a.principal != b.principal || tenant != d.TenantID || user != d.user {
		return entraclaims.Mapping{}, false
	}
	mapping, ok := d.mapping(a)
	if !ok || !d.assigned(a) {
		return entraclaims.Mapping{}, false
	}
	return mapping, true
}

// assigned tells whether the user may sign in to an application. The caller
// holds the directory mutex, also for mapping.
func (d *Directory) assigned(a *application) bool {
	return a.mode == "saml" && a.required && a.assignment != "" && d.current()
}

// mapping reads the claims of the attached policy. It reports false for a
// policy that does not exist.
func (d *Directory) mapping(a *application) (entraclaims.Mapping, bool) {
	if a.policy == "" {
		return entraclaims.Mapping{}, true
	}
	p := d.policies[a.policy]
	if p == nil {
		return entraclaims.Mapping{}, false
	}
	return p.mapping, true
}

// SAMLApplication is one enterprise application for an issuer that serves the
// whole directory. One lookup reads every member from the same state.
type SAMLApplication struct {
	AppID, Name string
	ReplyURLs   []string
	Assigned    bool                // The user may sign in, with the claims of Mapping.
	Mapping     entraclaims.Mapping // The attached policy, also without an assignment.
	// Both are nil without a valid selected certificate. The signer asks the
	// live directory again and refuses after a change of certificate or access.
	Signer      crypto.Signer
	Certificate []byte
}

// Subject identifies the directory and its synthetic user.
func (d *Directory) Subject() (tenant, user string) { return d.TenantID, d.user }

// SAMLApplication finds an enterprise application by its client ID.
func (d *Directory) SAMLApplication(client string) (SAMLApplication, bool) {
	return d.samlApplication(func(a *application) bool { return strings.EqualFold(a.AppID, client) })
}

// SAMLApplicationByIdentifier finds the enterprise application that has this
// exact identifier URI.
func (d *Directory) SAMLApplicationByIdentifier(uri string) (SAMLApplication, bool) {
	return d.samlApplication(func(a *application) bool { return slices.Contains(a.Identifiers, uri) })
}

func (d *Directory) samlApplication(match func(*application) bool) (SAMLApplication, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.apps {
		if a.TemplateID == nonGalleryTemplate && match(a) && d.current() {
			found := SAMLApplication{AppID: a.AppID, Name: a.Name, ReplyURLs: slices.Clone(a.RedirectURIs)}
			var ok bool
			found.Mapping, ok = d.mapping(a)
			found.Assigned = ok && d.assigned(a)
			if signer, der, err := (&SAMLAccess{d, a.ID, a.principal}).signer(a); err == nil {
				found.Signer, found.Certificate = signer, der
			}
			return found, true
		}
	}
	return SAMLApplication{}, false
}

// Handle only the supported resource operations. An outgoing assignment of a
// Graph permission stays with the operator.
func (d *Directory) serviceOperation(w http.ResponseWriter, r *http.Request, path, media string, body []byte, g grant, admin bool) bool {
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[0] != "servicePrincipals" || parts[1] == "" {
		return false
	}
	issue := len(parts) == 3 && parts[2] == "addTokenSigningCertificate" && r.Method == "POST"
	patch := len(parts) == 2 && r.Method == "PATCH"
	assign := len(parts) == 3 && r.Method == "POST" && (parts[2] == "appRoleAssignedTo" || parts[2] == "appRoleAssignments" && d.assignsUser(body))
	revoke := len(parts) == 4 && parts[2] == "appRoleAssignedTo" && r.Method == "DELETE"
	if !issue && !patch && !assign && !revoke {
		return false
	}
	if !admin && (((patch || issue) && g.permission != writeApplications) || ((assign || revoke) && !g.assign)) {
		refuse(w, 403)
		return true
	}
	if r.URL.RawQuery != "" || (!revoke && media != "application/json") || (revoke && len(body) != 0) {
		refuse(w, 400)
		return true
	}
	a := d.principal(parts[1])
	if a == nil || a.TemplateID != nonGalleryTemplate {
		refuse(w, 404)
		return true
	}
	next := *a
	switch {
	case issue:
		d.issueCertificate(w, a, body)
		return true
	case patch:
		if err := d.patchPrincipal(&next, body); err != nil {
			refuseWith(w, 400, badRequest, err.Error())
			return true
		}
	case assign:
		values, ok := object(body, "principalId", "resourceId", "appRoleId")
		if !ok {
			values, ok = object(body, "principalId", "principalType", "resourceId", "appRoleId")
			ok = ok && field(values["principalType"]) == "User"
		}
		if !ok || field(values["principalId"]) != d.user || field(values["resourceId"]) != a.principal ||
			field(values["appRoleId"]) != a.Roles[0].ID {
			refuse(w, 400)
			return true
		}
		if a.assignment != "" {
			refuseWith(w, 400, badRequest, "Permission being assigned already exists on the object")
			return true
		}
		next.assignment = id()
	case revoke:
		if a.assignment == "" || parts[3] != a.assignment {
			refuse(w, 404)
			return true
		}
		next.assignment = ""
	}
	if !d.save(&next) {
		refuse(w, 503)
		return true
	}
	if assign {
		respond(w, 201, d.userAssignment(&next))
	} else {
		w.WriteHeader(204)
	}
	return true
}

// assignsUser tells an assignment of the user from a grant of a Graph
// permission to the service principal itself.
func (d *Directory) assignsUser(body []byte) bool {
	values, ok := members(body)
	return ok && (field(values["principalType"]) == "User" || field(values["principalId"]) == d.user)
}

// patchPrincipal applies PATCH /servicePrincipals/{id} to a copy. This profile
// only supports assignment-required SAML. Never acknowledge other modes or an
// opt-out from the sign-in check.
// https://learn.microsoft.com/graph/api/serviceprincipal-update
func (d *Directory) patchPrincipal(a *application, body []byte) error {
	values, ok := members(body)
	if !ok || len(values) == 0 {
		return refusal("A JSON object with at least one property is required.")
	}
	for name, value := range values {
		valid := true
		switch name {
		case "preferredSingleSignOnMode":
			a.mode, valid = "saml", field(value) == "saml"
		case "appRoleAssignmentRequired":
			a.required, valid = true, string(value) == "true"
		case "preferredTokenSigningKeyThumbprint":
			valid = a.selectCertificate(field(value), d.now())
		case "replyUrls", "loginUrl":
			if err := a.patchReplies(name, value); err != nil {
				return err
			}
		default:
			return unsupportedMember(name)
		}
		if !valid {
			return invalidMember(name)
		}
	}
	return nil
}

func (d *Directory) userAssignment(a *application) map[string]any {
	return map[string]any{"id": a.assignment, "resourceId": a.principal, "resourceDisplayName": a.Name, "appRoleId": a.Roles[0].ID,
		"principalId": d.user, "principalDisplayName": userName, "principalType": "User"}
}
