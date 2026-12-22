package entragraph

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

func respond(w http.ResponseWriter, status int, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(result)
}
func refuse(w http.ResponseWriter, status int) {
	respond(w, status, map[string]any{"error": map[string]string{"code": http.StatusText(status), "message": "Directory request refused."}})
}

// Exact objects also reject case aliases, duplicate fields and trailing JSON.
func object(data []byte, keys ...string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		k, e := dec.Token()
		name, ok := k.(string)
		var value json.RawMessage
		if e != nil || !ok || fields[name] != nil || dec.Decode(&value) != nil {
			return nil, false
		}
		fields[name] = value
	}
	if _, err := dec.Token(); err != nil || len(fields) != len(keys) {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	for _, key := range keys {
		if fields[key] == nil {
			return nil, false
		}
	}
	return fields, true
}
func field(v json.RawMessage) string {
	var value string
	if json.Unmarshal(v, &value) != nil || strings.TrimSpace(value) == "" || strings.IndexFunc(value, unicode.IsControl) >= 0 || utf8.RuneCountInString(value) > 256 {
		return ""
	}
	return value
}

func (d *Directory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.RawPath != "" || r.URL.IsAbs() || r.URL.ForceQuery || len(r.URL.RawQuery) > 2048 || len(r.Header.Values("Authorization")) > 1 {
		refuse(w, 400)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil || !utf8.Valid(body) {
		refuse(w, 400)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	auth := r.Header.Get("Authorization")
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.current() {
		refuse(w, 503)
		return
	}
	if r.URL.Path == "/"+d.TenantID+"/oauth2/v2.0/token" {
		if auth != "" || r.Method != "POST" || r.URL.RawQuery != "" || media != "application/x-www-form-urlencoded" {
			refuse(w, 400)
			return
		}
		d.issue(w, body)
		return
	}
	raw, ok := strings.CutPrefix(auth, "Bearer ")
	hash := sha256.Sum256([]byte(raw))
	admin := subtle.ConstantTimeCompare(hash[:], d.admin[:]) == 1
	grant, found := d.grants[hash]
	if !ok || (!admin && (!found || !d.now().Before(grant.expires))) {
		refuse(w, 401)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/v1.0/")
	if !ok {
		refuse(w, 404)
		return
	}
	if d.policyOperation(w, r, path, media, body, grant, admin) {
		return
	}
	if r.Method == "GET" {
		if len(body) > 0 {
			refuse(w, 400)
			return
		}
		// The management credential is not a user lookup client.
		if path == "users" && !admin {
			if !grant.users {
				refuse(w, 403)
				return
			}
			d.listUsers(w, r)
			return
		}
		d.read(w, path, r.URL.RawQuery)
		return
	}
	if d.serviceOperation(w, r, path, media, body, grant, admin) {
		return
	}
	if object, ok := strings.CutPrefix(path, "applications/"); ok && r.Method == "PATCH" {
		if !admin && grant.permission != writeApplications {
			refuse(w, 403)
			return
		}
		if r.URL.RawQuery != "" || media != "application/json" {
			refuse(w, 400)
			return
		}
		d.renameTemplateApplication(w, object, body)
		return
	}
	// Credentials and Graph permission grants still require the operator.
	if r.Method == "POST" && strings.HasPrefix(path, "applicationTemplates/") && strings.HasSuffix(path, "/instantiate") {
		if !admin && grant.permission != writeApplications {
			refuse(w, 403)
			return
		}
		if r.URL.RawQuery != "" || media != "application/json" {
			refuse(w, 400)
			return
		}
		d.instantiate(w, path, body)
		return
	}
	if !admin {
		refuse(w, 403)
		return
	}
	if r.URL.RawQuery != "" {
		refuse(w, 400)
		return
	}
	if objectID, ok := strings.CutPrefix(path, "applications/"); ok && r.Method == "DELETE" && len(body) == 0 {
		if d.apps[objectID] == nil {
			refuse(w, 404)
			return
		}
		if !d.erase(d.apps[objectID]) {
			refuse(w, 503)
			return
		}
		d.remove(objectID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != "POST" || media != "application/json" {
		refuse(w, 400)
		return
	}
	d.create(w, path, body)
}

var nameFilter = regexp.MustCompile("^displayName eq '((?:[^']|'')+)'$")

func (d *Directory) read(w http.ResponseWriter, path, raw string) {
	if path == "servicePrincipals" || strings.HasPrefix(path, "servicePrincipals/") {
		d.readPrincipals(w, strings.Split(path, "/"), raw)
		return
	}
	if objectID, ok := strings.CutPrefix(path, "applications/"); ok {
		q, valid := parseDirectoryQuery(raw, false)
		if !valid || q.selectFields["keyCredentials"] || q.selectFields["preferredTokenSigningKeyThumbprint"] || q.selectFields["preferredSingleSignOnMode"] || q.selectFields["appRoleAssignmentRequired"] {
			refuse(w, 400)
			return
		}
		app := d.apps[objectID]
		if app == nil {
			refuse(w, 404)
			return
		}
		respond(w, 200, app.project(app.directoryFields(app.ID), q.selectFields))
		return
	}
	if path != "applications" {
		refuse(w, 404)
		return
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		refuse(w, 400)
		return
	}
	name := ""
	for k, v := range q {
		if len(v) != 1 {
			refuse(w, 400)
			return
		}
		switch k {
		case "$filter":
			m := nameFilter.FindStringSubmatch(v[0])
			if m == nil {
				refuse(w, 400)
				return
			}
			name = strings.ReplaceAll(m[1], "''", "'")
		case "$select":
			if v[0] != "id,appId,displayName" {
				refuse(w, 400)
				return
			}
		default:
			refuse(w, 400)
			return
		}
	}
	list := make([]*application, 0)
	for _, app := range d.apps {
		if name == "" || app.Name == name {
			if q.Has("$select") {
				list = append(list, &application{ID: app.ID, AppID: app.AppID, Name: app.Name})
			} else {
				list = append(list, app)
			}
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	respond(w, 200, map[string]any{"value": list})
}

const maxApplications = 64

func (d *Directory) create(w http.ResponseWriter, path string, body []byte) {
	switch path {
	case "applications":
		data, ok := object(body, "displayName")
		name := field(data["displayName"])
		if !ok || name == "" {
			refuse(w, 400)
			return
		}
		if len(d.apps) >= maxApplications {
			refuse(w, 429)
			return
		}
		app := &application{ID: id(), AppID: id(), Name: name}
		d.apps[app.ID] = app
		respond(w, 201, app)
	case "servicePrincipals":
		data, ok := object(body, "appId")
		app := d.byClient(field(data["appId"]))
		if !ok || app == nil {
			refuse(w, 400)
			return
		}
		if app.principal != "" {
			refuse(w, 409)
			return
		}
		app.principal = id()
		respond(w, 201, app.principalFields())
	default:
		parts := strings.Split(path, "/")
		if len(parts) != 3 || parts[1] == "" {
			refuse(w, 404)
			return
		}
		if parts[0] == "applications" && parts[2] == "addPassword" {
			app := d.apps[parts[1]]
			if app == nil {
				refuse(w, 404)
				return
			}
			values, ok := object(body, "passwordCredential")
			cred, valid := object(values["passwordCredential"], "displayName")
			if !ok || !valid || field(cred["displayName"]) == "" {
				refuse(w, 400)
				return
			}
			if app.secret != [32]byte{} {
				refuse(w, 409)
				return
			}
			raw, hash := credential()
			app.secret = hash
			respond(w, 200, map[string]string{"keyId": id(), "secretText": raw, "displayName": field(cred["displayName"])})
			return
		}
		if parts[0] == "servicePrincipals" && parts[2] == "appRoleAssignments" {
			values, ok := object(body, "principalId", "resourceId", "appRoleId")
			permission := field(values["appRoleId"])
			if !ok || field(values["principalId"]) != parts[1] || field(values["resourceId"]) != d.GraphID || (!supportedRole(permission) && permission != AppRoleAssignmentReadWriteAll && !policyPermission(permission) && permission != UserReadAll) {
				refuse(w, 400)
				return
			}
			for _, a := range d.apps {
				if a.principal != parts[1] {
					continue
				}
				if permission == UserReadAll {
					if a.assignmentID == "" || a.userGrant != "" {
						refuse(w, 409)
						return
					}
					a.userGrant = id()
					respond(w, 201, d.userScope(a))
					return
				}
				if policyPermission(permission) {
					if a.assignmentID == "" || a.policyGrant != "" {
						refuse(w, 409)
						return
					}
					a.policyGrant, a.policyPermission = id(), permission
					respond(w, 201, d.policyScope(a))
					return
				}
				if permission == AppRoleAssignmentReadWriteAll {
					if a.assignmentID == "" || a.assignmentGrant != "" {
						refuse(w, 409)
						return
					}
					a.assignmentGrant = id()
					respond(w, 201, d.assignmentScope(a))
					return
				}
				if a.assignmentID != "" {
					refuse(w, 409)
					return
				}
				a.assignmentID = id()
				a.permission = permission
				respond(w, 201, d.assignment(a))
				return
			}
		}
		refuse(w, 404)
	}
}
