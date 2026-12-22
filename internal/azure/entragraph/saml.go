package entragraph

import (
	"errors"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
	"net/http"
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
	var empty entraclaims.Mapping
	if b == nil || b.directory == nil {
		return empty, false
	}
	d := b.directory
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.apps[b.object]
	allowed := a != nil && a.principal == b.principal && tenant == d.TenantID && user == d.user &&
		a.mode == "saml" && a.required && a.assignment != "" && d.current()
	if !allowed || a.policy == "" {
		return empty, allowed
	}
	p := d.policies[a.policy]
	if p == nil {
		return empty, false
	}
	return p.mapping, true
}

// Handle only the supported resource operations. In particular, outgoing
// appRoleAssignments remain operator-only directory permissions.
func (d *Directory) serviceOperation(w http.ResponseWriter, r *http.Request, path, media string, body []byte, g grant, admin bool) bool {
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[0] != "servicePrincipals" || parts[1] == "" {
		return false
	}
	issue := len(parts) == 3 && parts[2] == "addTokenSigningCertificate" && r.Method == "POST"
	patch := len(parts) == 2 && r.Method == "PATCH"
	assign := len(parts) == 3 && parts[2] == "appRoleAssignedTo" && r.Method == "POST"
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
		if fields, ok := object(body, "preferredTokenSigningKeyThumbprint"); ok {
			if !next.selectCertificate(field(fields["preferredTokenSigningKeyThumbprint"]), d.now()) {
				refuse(w, 400)
				return true
			}
			if !d.current() {
				refuse(w, 503)
				return true
			}
			a.preferred = next.preferred
			w.WriteHeader(204)
			return true
		}
		// This profile only supports assignment-required SAML. Never acknowledge
		// other modes or an opt-out from the sign-in check.
		if !next.patchSAML(body) {
			refuse(w, 400)
			return true
		}
	case assign:
		values, ok := object(body, "principalId", "resourceId", "appRoleId")
		if !ok || field(values["principalId"]) != d.user || field(values["resourceId"]) != a.principal ||
			field(values["appRoleId"]) != a.Roles[0].ID {
			refuse(w, 400)
			return true
		}
		if a.assignment != "" {
			refuse(w, 409)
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

func (a *application) patchSAML(body []byte) bool {
	const mode = "preferredSingleSignOnMode"
	const required = "appRoleAssignmentRequired"
	values, ok := object(body, mode, required)
	if !ok {
		values, ok = object(body, mode)
	}
	if !ok {
		values, ok = object(body, required)
	}
	if !ok {
		return false
	}
	if value, found := values[mode]; found {
		if field(value) != "saml" {
			return false
		}
		a.mode = "saml"
	}
	if value, found := values[required]; found {
		if string(value) != "true" {
			return false
		}
		a.required = true
	}
	return true
}

func (d *Directory) userAssignment(a *application) map[string]any {
	return map[string]any{"id": a.assignment, "resourceId": a.principal, "principalId": d.user, "principalType": "User", "appRoleId": a.Roles[0].ID}
}
