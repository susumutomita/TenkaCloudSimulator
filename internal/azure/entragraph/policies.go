package entragraph

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

const (
	PolicyReadAll                           = "246dd0d5-5bd0-4def-940b-0421030a5b68"
	PolicyReadWriteApplicationConfiguration = "be74164b-cff1-491c-8741-e671cb536e13"
	policiesPath                            = "policies/claimsMappingPolicies"
	policyURI                               = "https://graph.microsoft.com/v1.0/" + policiesPath + "/"
)

func policyPermission(id string) bool {
	return id == PolicyReadAll || id == PolicyReadWriteApplicationConfiguration
}

type mappingPolicy struct {
	id, name, definition string
	mapping              entraclaims.Mapping
}

// This profile only supports additive mappings from directory-owned fields.
// In particular no literals, transformations, roles or caller-selected IDs.
func compileMapping(def string) (entraclaims.Mapping, bool) {
	var m entraclaims.Mapping
	outer, ok := object([]byte(def), "ClaimsMappingPolicy")
	if !ok {
		return m, false
	}
	cfg, ok := object(outer["ClaimsMappingPolicy"], "Version", "IncludeBasicClaimSet", "ClaimsSchema")
	var schema []json.RawMessage
	if !ok || string(cfg["Version"]) != "1" || field(cfg["IncludeBasicClaimSet"]) != "true" || json.Unmarshal(cfg["ClaimsSchema"], &schema) != nil || len(schema) == 0 || len(schema) > 3 {
		return m, false
	}
	const base = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/"
	for _, raw := range schema {
		item, ok := object(raw, "Source", "ID", "SamlClaimType")
		if !ok || field(item["Source"]) != "user" {
			return m, false
		}
		target, source := field(item["SamlClaimType"]), field(item["ID"])
		switch {
		case target == base+"emailaddress" && source == "userprincipalname" && !m.UPNAsEmail:
			m.UPNAsEmail = true
		case target == base+"nameidentifier" && source == "objectid" && !m.ObjectIDAsSubject:
			m.ObjectIDAsSubject = true
		case target == base+"name" && source == "userprincipalname" && !m.UPNAsName:
			m.UPNAsName = true
		default:
			return m, false
		}
	}
	return m, true
}

func (d *Directory) policyOperation(w http.ResponseWriter, r *http.Request, path, media string, body []byte, g grant, admin bool) bool {
	parts := strings.Split(path, "/")
	global := path == policiesPath || strings.HasPrefix(path, policiesPath+"/")
	if !global && !(len(parts) >= 3 && parts[0] == "servicePrincipals" && parts[2] == "claimsMappingPolicies") {
		return false
	}
	if !admin && (!policyPermission(g.policy) || (!global && g.permission != writeApplications) || (global && r.Method != "GET" && g.policy != PolicyReadWriteApplicationConfiguration)) {
		refuse(w, 403)
		return true
	}
	var app *application
	if !global {
		app = d.principal(parts[1])
		if app == nil || app.TemplateID != nonGalleryTemplate {
			refuse(w, 404)
			return true
		}
	}
	switch {
	case r.Method == "GET" && len(body) == 0 && (len(parts) == 3 || path == policiesPath):
		key := ""
		if global && len(parts) == 3 {
			key = parts[2]
			if d.policies[key] == nil {
				refuse(w, 404)
				return true
			}
		}
		d.listPolicies(w, r.URL.RawQuery, key, app)
	case r.URL.RawQuery != "":
		refuse(w, 400)
	case r.Method == "POST" && media == "application/json" && path == policiesPath:
		d.createPolicy(w, body)
	case app != nil && r.Method == "POST" && media == "application/json" && len(parts) == 4 && parts[3] == "$ref":
		fields, ok := object(body, "@odata.id")
		key, exact := strings.CutPrefix(field(fields["@odata.id"]), policyURI)
		if !ok || !exact || key == "" || strings.ContainsAny(key, "/?#%") {
			refuse(w, 400)
			break
		}
		if d.policies[key] == nil {
			refuse(w, 404)
			break
		}
		if app.policy != "" {
			msg := "A different policy is assigned."
			if app.policy == key {
				msg = "The reference already exists."
			}
			respond(w, 400, map[string]any{"error": map[string]string{"code": "Request_BadRequest", "message": msg}})
			break
		}
		d.setPolicy(w, app, key)
	case app != nil && r.Method == "DELETE" && len(body) == 0 && len(parts) == 5 && parts[4] == "$ref":
		if parts[3] == "" || app.policy != parts[3] {
			refuse(w, 404)
			break
		}
		d.setPolicy(w, app, "")
	default:
		refuse(w, 400)
	}
	return true
}

func (d *Directory) createPolicy(w http.ResponseWriter, body []byte) {
	f, ok := object(body, "displayName", "definition", "isOrganizationDefault")
	var defs []string
	name := field(f["displayName"])
	if !ok || name == "" || string(f["isOrganizationDefault"]) != "false" || json.Unmarshal(f["definition"], &defs) != nil || len(defs) != 1 || len(defs[0]) > 4096 {
		refuse(w, 400)
		return
	}
	m, ok := compileMapping(defs[0])
	if !ok {
		refuse(w, 400)
		return
	}
	if len(d.policies) >= maxApplications {
		refuse(w, 409)
		return
	}
	p := &mappingPolicy{id(), name, defs[0], m}
	if d.db != nil && !d.persist(`INSERT INTO entra_claims SELECT ?,tenant,?,? FROM entra_directory WHERE tenant=? AND generation=?`, p.id, name, p.definition, d.TenantID, d.generation) {
		refuse(w, 503)
		return
	}
	d.policies[p.id] = p
	respond(w, 201, p.fields(nil))
}
func (p *mappingPolicy) fields(selected map[string]bool) map[string]any {
	v := map[string]any{"id": p.id, "displayName": p.name, "definition": []string{p.definition}, "isOrganizationDefault": false}
	for k := range v {
		if len(selected) > 0 && !selected[k] {
			delete(v, k)
		}
	}
	return v
}
func (d *Directory) listPolicies(w http.ResponseWriter, raw, key string, app *application) {
	params, err := url.ParseQuery(raw)
	if err != nil {
		refuse(w, 400)
		return
	}
	selected := map[string]bool{}
	name := ""
	for k, v := range params {
		if len(v) != 1 {
			refuse(w, 400)
			return
		}
		switch k {
		case "$filter":
			m := nameFilter.FindStringSubmatch(v[0])
			if key != "" || m == nil {
				refuse(w, 400)
				return
			}
			name = strings.ReplaceAll(m[1], "''", "'")
		case "$select":
			for _, s := range strings.Split(v[0], ",") {
				if selected[s] || (s != "id" && s != "displayName" && s != "definition" && s != "isOrganizationDefault") {
					refuse(w, 400)
					return
				}
				selected[s] = true
			}
		default:
			refuse(w, 400)
			return
		}
	}
	if key != "" {
		respond(w, 200, d.policies[key].fields(selected))
		return
	}
	ids := []string{}
	for id, p := range d.policies {
		if (name == "" || name == p.name) && (app == nil || app.policy == id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	values := make([]map[string]any, 0, len(ids))
	for _, k := range ids {
		values = append(values, d.policies[k].fields(selected))
	}
	respond(w, 200, map[string]any{"value": values})
}
func (d *Directory) setPolicy(w http.ResponseWriter, a *application, key string) {
	if d.db != nil {
		var saved bool
		if key == "" {
			saved = d.persist(`DELETE FROM entra_claim_refs WHERE object=? AND policy=? AND EXISTS (SELECT 1 FROM entra_directory WHERE tenant=? AND generation=?)`, a.ID, a.policy, d.TenantID, d.generation)
		} else {
			saved = d.persist(`INSERT INTO entra_claim_refs SELECT s.object,p.id FROM entra_saml s JOIN entra_claims p ON p.tenant=s.tenant JOIN entra_directory d ON d.tenant=s.tenant WHERE s.object=? AND p.id=? AND d.tenant=? AND d.generation=?`, a.ID, key, d.TenantID, d.generation)
		}
		if !saved {
			refuse(w, 503)
			return
		}
	}
	a.policy = key
	w.WriteHeader(204)
}
