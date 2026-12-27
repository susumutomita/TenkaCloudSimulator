package entragraph

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func respond(w http.ResponseWriter, status int, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(result)
}

var errorCodes = map[int]string{
	http.StatusBadRequest: badRequest, http.StatusUnauthorized: "InvalidAuthenticationToken",
	http.StatusForbidden: "Authorization_RequestDenied", http.StatusNotFound: "Request_ResourceNotFound",
	http.StatusTooManyRequests: "TooManyRequests", http.StatusServiceUnavailable: "ServiceUnavailable",
}

const badRequest = "Request_BadRequest"

func refuse(w http.ResponseWriter, status int) {
	code := errorCodes[status]
	if code == "" {
		code = http.StatusText(status)
	}
	refuseWith(w, status, code, "Directory request refused.")
}

func refuseWith(w http.ResponseWriter, status int, code, message string) {
	respond(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// Exact objects also reject case aliases, duplicate fields and trailing JSON.
func object(data []byte, keys ...string) (map[string]json.RawMessage, bool) {
	fields, ok := members(data)
	if !ok || len(fields) != len(keys) {
		return nil, false
	}
	for _, key := range keys {
		if fields[key] == nil {
			return nil, false
		}
	}
	return fields, true
}

// members reads one JSON object without duplicate names or trailing data.
func members(data []byte) (map[string]json.RawMessage, bool) {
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
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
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

// plainPath refuses escapes in a path. The one exception is a client that sends
// the @ of a user principal name as %40.
func plainPath(r *http.Request) bool {
	raw := r.URL.RawPath
	return raw == "" || raw == r.URL.Path || r.Method == http.MethodGet && strings.HasPrefix(raw, "/v1.0/users/") && strings.ReplaceAll(raw, "%40", "@") == r.URL.Path
}

func (d *Directory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !plainPath(r) || r.URL.IsAbs() || r.URL.ForceQuery || len(r.URL.RawQuery) > 2048 || len(r.Header.Values("Authorization")) > 1 {
		refuse(w, 400)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil || !utf8.Valid(body) {
		refuse(w, 400)
		return
	}
	response := &answer{header: http.Header{}}
	d.answer(response, r, body)
	response.send(w)
}

// An answer is complete before it is sent. A client that reads slowly must not
// hold the lock, which every sign-in needs too. It has a status and JSON only.
type answer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *answer) Header() http.Header         { return a.header }
func (a *answer) WriteHeader(status int)      { a.status = status }
func (a *answer) Write(p []byte) (int, error) { return a.body.Write(p) }

func (a *answer) send(w http.ResponseWriter) {
	if a.body.Len() == 0 {
		w.WriteHeader(a.status)
		return
	}
	respond(w, a.status, json.RawMessage(a.body.Bytes()))
}

// The form of a Content-Type header. No space is allowed around the "=" of a
// parameter, and a parameter can be missing between two semicolons.
// https://www.rfc-editor.org/rfc/rfc9110.html#section-5.6.6
const (
	mediaToken     = "[-!#$%&'*+.^_`|~0-9A-Za-z]+"
	mediaParameter = `[ \t]*;[ \t]*(?:(` + mediaToken + `)=(?:` + mediaToken + `|"(?:[^"\\]|\\.)*"))?`
)

var (
	mediaForm       = regexp.MustCompile("^(" + mediaToken + "/" + mediaToken + ")((?:" + mediaParameter + ")*)$")
	mediaParameters = regexp.MustCompile(mediaParameter)
)

// declaredMedia returns the media type of a request that declares exactly one,
// in lower case, or nothing. A parameter must not repeat (RFC 6838, 4.3).
func declaredMedia(values []string) string {
	if len(values) != 1 {
		return ""
	}
	declared := mediaForm.FindStringSubmatch(values[0])
	if declared == nil {
		return ""
	}
	seen := map[string]bool{}
	for _, parameter := range mediaParameters.FindAllStringSubmatch(declared[2], -1) {
		name := strings.ToLower(parameter[1])
		if name != "" && seen[name] {
			return ""
		}
		seen[name] = true
	}
	return strings.ToLower(declared[1])
}

// answer reads or changes the directory in one state.
func (d *Directory) answer(w http.ResponseWriter, r *http.Request, body []byte) {
	media := declaredMedia(r.Header.Values("Content-Type"))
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
	if admin || d.consent == nil {
		d.operate(w, r, path, media, body, grant, admin)
		return
	}
	d.withConsent(w, r, path, media, body, grant)
}

// operate serves one operation for a caller that is known.
func (d *Directory) operate(w http.ResponseWriter, r *http.Request, path, media string, body []byte, grant grant, admin bool) {
	if d.policyOperation(w, r, path, media, body, grant, admin) || d.groupOperation(w, r, path, body, grant, admin) {
		return
	}
	if r.Method == "GET" {
		if len(body) > 0 {
			refuse(w, 400)
			return
		}
		if d.readTenant(w, r, path, grant, admin) {
			return
		}
		d.read(w, path, r.URL.RawQuery)
		return
	}
	if d.serviceOperation(w, r, path, media, body, grant, admin) {
		return
	}
	// Like a user lookup, an invitation needs a client with its own permission.
	if path == "invitations" && r.Method == "POST" && !admin {
		d.invite(w, r, media, body, grant)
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
		d.updateTemplateApplication(w, object, body)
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
	objectID, single := strings.CutPrefix(path, "applications/")
	if single = single && r.Method == "DELETE" && len(body) == 0; single && !admin && grant.permission == writeApplications {
		// A client manages enterprise applications. A registration that holds
		// credentials or Graph permissions stays with the operator.
		a := d.apps[objectID]
		admin = a == nil || a.TemplateID == nonGalleryTemplate && !a.trusted()
	}
	if !admin {
		refuse(w, 403)
		return
	}
	if r.URL.RawQuery != "" {
		refuse(w, 400)
		return
	}
	if single {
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

// clientKey names an application or its service principal by the client ID.
var clientKey = regexp.MustCompile("^(applications|servicePrincipals)\\(appId='([0-9a-fA-F-]{36})'\\)(/.*)?$")

func (d *Directory) read(w http.ResponseWriter, path, raw string) {
	if m := clientKey.FindStringSubmatch(path); m != nil {
		app := d.byClient(strings.ToLower(m[2]))
		if app == nil || m[1] == "servicePrincipals" && app.principal == "" {
			refuse(w, 404)
			return
		}
		key := app.ID
		if m[1] == "servicePrincipals" {
			key = app.principal
		}
		path = m[1] + "/" + key + m[3]
	}
	if path == "servicePrincipals" || strings.HasPrefix(path, "servicePrincipals/") {
		d.readPrincipals(w, strings.Split(path, "/"), raw)
		return
	}
	if objectID, ok := strings.CutPrefix(path, "applications/"); ok {
		q, valid := parseDirectoryQuery(raw, false, applicationSelect)
		if !valid {
			refuse(w, 400)
			return
		}
		app := d.apps[objectID]
		if app == nil {
			refuse(w, 404)
			return
		}
		respond(w, 200, app.project(app.applicationFields(q.selectFields), q.selectFields))
		return
	}
	if path != "applications" {
		refuse(w, 404)
		return
	}
	q, ok := parseDirectoryQuery(raw, true, applicationSelect)
	if !ok {
		refuse(w, 400)
		return
	}
	list := make([]*application, 0)
	for _, app := range d.apps {
		if q.matches(app) {
			list = append(list, app)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	rows := make([]map[string]any, 0, len(list))
	for _, app := range list {
		rows = append(rows, app.project(app.applicationFields(q.selectFields), q.selectFields))
	}
	respond(w, 200, map[string]any{"value": rows})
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
		respond(w, 201, app.applicationFields(nil))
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
		respond(w, 201, app.principalFields(nil))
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
			now := d.now().UTC()
			app.secret = hash
			app.password = map[string]any{"customKeyIdentifier": nil, "displayName": field(cred["displayName"]), "hint": raw[:3], "keyId": id(), "secretText": nil,
				"startDateTime": now.Format(time.RFC3339), "endDateTime": now.AddDate(2, 0, 0).Format(time.RFC3339)}
			created := maps.Clone(app.password)
			created["secretText"] = raw // Graph shows it only now.
			respond(w, 200, created)
			return
		}
		if parts[0] == "servicePrincipals" && parts[2] == "appRoleAssignments" {
			values, ok := object(body, "principalId", "resourceId", "appRoleId")
			permission := field(values["appRoleId"])
			if !ok || field(values["principalId"]) != parts[1] || field(values["resourceId"]) != d.GraphID || (!supportedRole(permission) && permission != AppRoleAssignmentReadWriteAll && !policyPermission(permission) && permission != UserReadAll && permission != UserInviteAll && permission != OrganizationReadAll && permission != GroupReadWriteAll) {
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
				if permission == UserInviteAll {
					if a.assignmentID == "" || a.inviteGrant != "" {
						refuse(w, 409)
						return
					}
					a.inviteGrant = id()
					respond(w, 201, d.inviteScope(a))
					return
				}
				if permission == OrganizationReadAll {
					if a.assignmentID == "" || a.organizationGrant != "" {
						refuse(w, 409)
						return
					}
					a.organizationGrant = id()
					respond(w, 201, d.organizationScope(a))
					return
				}
				if permission == GroupReadWriteAll {
					if a.assignmentID == "" || a.groupGrant != "" {
						refuse(w, 409)
						return
					}
					a.groupGrant = id()
					respond(w, 201, d.groupScope(a))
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
