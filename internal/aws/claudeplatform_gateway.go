package aws

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const (
	claudeBodyBytes = 64 << 10
	// claudeFormBytes is the room for the parts of an upload beside its file.
	claudeFormBytes = 64 << 10
	claudeListIDs   = 100
)

// claudeVersions are the documented API versions, the newest first.
var claudeVersions = []string{"2026-10-21", "2023-06-01"}

// isClaudePlatform recognizes a request by its service name. A request with an
// API key has no signing scope, so the version header that every Claude client
// sends identifies it, and it gets a refusal in the terms of that API.
func isClaudePlatform(r *http.Request) bool {
	hint, signed := r.Header.Get("X-Simulator-Service"), r53SigningService(r.Header.Get("Authorization"))
	return hint == claudeplatform.Service || signed == claudeplatform.Service ||
		hint == "" && signed == "" && r.Header.Get("Anthropic-Version") != "" && strings.HasPrefix(r.URL.Path, "/v1/")
}

// claudeCall is one authenticated request whose route is known.
type claudeCall struct {
	g                 *Gateway
	w                 http.ResponseWriter
	r                 *http.Request
	version, region   string
	workspace, object string // The selected workspace and the ID in the path.
	query             url.Values
	allow             claudeplatform.Authorize
}

type claudeOperation struct {
	method, path string // The path is a path.Match pattern below /v1/.
	run          func(*claudeCall) (any, error)
	query        []string
}

var claudeOperations = []claudeOperation{
	{"POST", "organizations/workspaces", (*claudeCall).createWorkspace, nil},
	{"GET", "organizations/workspaces", (*claudeCall).listWorkspaces, []string{"limit", "after_id", "before_id", "ids[]", "include_archived", "include_default"}},
	{"GET", "organizations/workspaces/*", (*claudeCall).getWorkspace, nil},
	{"POST", "organizations/workspaces/*", (*claudeCall).updateWorkspace, nil},
	{"POST", "organizations/workspaces/*/archive", (*claudeCall).archiveWorkspace, nil},
	{"POST", "files", (*claudeCall).createFile, nil},
	{"GET", "files", (*claudeCall).listFiles, []string{"limit", "page", "ids[]"}},
	{"GET", "files/*", (*claudeCall).getFile, nil},
	{"DELETE", "files/*", (*claudeCall).deleteFile, nil},
	{"GET", "files/*/content", (*claudeCall).getFileContent, nil},
	{"POST", "messages", (*claudeCall).createMessage, nil},
	{"GET", "models", (*claudeCall).listModels, []string{"limit", "after_id", "before_id", "lifecycle[]"}},
	{"GET", "models/*", (*claudeCall).getModel, nil},
}

// claudeUnavailable are routes that the service has and the simulator does not.
var claudeUnavailable = []string{"messages/count_tokens", "messages/batches", "skills", "agents", "deployments", "deployment_runs", "sessions", "environments", "vaults", "memory_stores",
	"webhooks", "user_profiles", "compliance", "organizations/external_keys", "organizations/telemetry_destinations", "organizations/analytics",
	"organizations/usage_report", "organizations/cost_report"}

// ClaudePlatformOperations lists the implemented routes.
func ClaudePlatformOperations() []string {
	routes := make([]string, 0, len(claudeOperations))
	for _, operation := range claudeOperations {
		routes = append(routes, operation.method+" /v1/"+strings.ReplaceAll(operation.path, "*", "{id}"))
	}
	return routes
}

func claudeRoute(r *http.Request) (claudeOperation, string, error) {
	route, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v1/")
	for _, operation := range claudeOperations {
		if match, _ := path.Match(operation.path, route); ok && match && operation.method == r.Method {
			object := ""
			if at := strings.Index(operation.path, "*"); at >= 0 {
				object, _, _ = strings.Cut(route[at:], "/")
			}
			return operation, object, nil
		}
	}
	for _, prefix := range claudeUnavailable {
		if ok && (route == prefix || strings.HasPrefix(route, prefix+"/")) {
			return claudeOperation{}, "", claudeUnimplemented("The simulator does not implement /v1/" + prefix + ".")
		}
	}
	return claudeOperation{}, "", claudeplatform.Missing("Claude Platform on AWS has no %s %s.", r.Method, r.URL.Path)
}

func (g *Gateway) serveClaudePlatform(w http.ResponseWriter, r *http.Request) {
	id := "req_01" + rand.Text()[:22]
	w.Header().Set("Request-Id", id)
	w.Header().Set("X-Amzn-Requestid", bedrockRequestID())
	result, err := g.claudePlatform(w, r)
	if err == nil {
		writeBedrockJSON(w, http.StatusOK, result)
		return
	}
	fault := claudeplatform.Fault{Status: http.StatusInternalServerError, Type: "api_error", Message: "The local Claude Platform on AWS state could not be used."}
	errors.As(err, &fault)
	detail := map[string]any{"type": fault.Type, "message": fault.Message}
	if fault.Code != "" {
		detail["details"] = map[string]string{"error_code": fault.Code}
	}
	if fault.Final {
		w.Header().Set("X-Should-Retry", "false") // The official clients repeat a 5xx otherwise.
	}
	writeBedrockJSON(w, fault.Status, map[string]any{"type": "error", "error": detail, "request_id": id})
}

func claudeUnimplemented(message string) error {
	return claudeplatform.Fault{Status: http.StatusNotImplemented, Type: "api_error", Message: message, Final: true}
}

func claudeUnauthenticated(message string) error {
	return claudeplatform.Fault{Status: http.StatusUnauthorized, Type: "authentication_error", Message: message}
}

func (g *Gateway) claudePlatform(w http.ResponseWriter, r *http.Request) (any, error) {
	for _, name := range []string{"Authorization", "X-Simulator-Service", "X-Simulator-Region", "X-Simulator-Principal", "Anthropic-Version", "Anthropic-Workspace-Id", "Content-Type"} {
		if len(r.Header.Values(name)) > 1 {
			return nil, claudeplatform.Invalid("Duplicate %s headers are not supported.", name)
		}
	}
	region, err := claudeRegion(r)
	if err != nil {
		return nil, err
	}
	actor, ok := provider.ActorFromContext(r.Context())
	_, session := SDKIdentityFromContext(r.Context())
	_, instance := r.Context().Value(consoleInstanceBoundaryKey{}).(consoleInstanceBoundary)
	_, parameter := r.Context().Value(consoleParameterBoundaryKey{}).(consoleParameterBoundary)
	if !ok || actor.ExerciseIdentity == "" || session || instance || parameter {
		return nil, claudeUnauthenticated("An ordinary authenticated local exercise identity is required.")
	}
	if g.Identities == nil || g.ClaudePlatform == nil {
		return nil, errors.New("Claude Platform on AWS is not configured")
	}
	version := r.Header.Get("Anthropic-Version")
	if !slices.Contains(claudeVersions, version) {
		return nil, claudeplatform.Invalid("anthropic-version must be one of %s.", strings.Join(claudeVersions, ", "))
	}
	for _, name := range []string{"Anthropic-Beta", "Anthropic-User-Profile-Id"} {
		if r.Header.Get(name) != "" {
			return nil, claudeplatform.Invalid("The simulator does not support the %s header.", strings.ToLower(name))
		}
	}
	operation, object, err := claudeRoute(r)
	if err != nil {
		return nil, err
	}
	query, err := claudeQuery(r.URL.RawQuery, operation.query)
	if err != nil {
		return nil, err
	}
	allow, err := g.claudeAuthorize(w, r, actor.ExerciseIdentity)
	if err != nil {
		return nil, err
	}
	call := &claudeCall{g: g, w: w, r: r, version: version, region: region, object: object, query: query, allow: allow}
	if strings.HasPrefix(operation.path, "organizations/") {
		if object != "" && !claudeplatform.ValidWorkspaceID(object) {
			return nil, claudeplatform.Invalid("The workspace ID in the path is not valid.")
		}
		return operation.run(call)
	}
	call.workspace = r.Header.Get("Anthropic-Workspace-Id")
	if !claudeplatform.ValidWorkspaceID(call.workspace) {
		return nil, claudeplatform.Invalid("The anthropic-workspace-id header must select a workspace, such as wrkspc_01AbCdEf23GhIj.")
	}
	w.Header().Set("Anthropic-Workspace-Id", call.workspace)
	return operation.run(call)
}

// claudeRegion checks the dummy signing scope. The access layer has already
// authenticated the caller; these credentials give no authority.
func claudeRegion(r *http.Request) (string, error) {
	region, authorization := r.Header.Get("X-Simulator-Region"), r.Header.Get("Authorization")
	if strings.HasPrefix(authorization, "Bearer ") || r.Header.Get("X-Api-Key") != "" {
		return "", claudeUnauthenticated("The simulator issues no Claude Platform on AWS API keys. Sign requests with dummy TCSIM SigV4 credentials.")
	}
	if r.Header.Get("X-Amz-Security-Token") != "" {
		return "", claudeUnauthenticated("Session credentials are not supported for this service.")
	}
	if authorization != "" {
		_, scope, _ := strings.Cut(authorization, "Credential=")
		scope, _, _ = strings.Cut(scope, ",")
		parts := strings.Split(strings.TrimSpace(scope), "/")
		if !strings.HasPrefix(authorization, "AWS4-HMAC-SHA256 ") || len(parts) != 5 || !strings.HasPrefix(parts[0], "TCSIM") || parts[3] != claudeplatform.Service || parts[4] != "aws4_request" {
			return "", claudeUnauthenticated("Sign requests with dummy TCSIM SigV4 credentials and the service name " + claudeplatform.Service + ".")
		}
		if region != "" && region != parts[2] {
			return "", claudeplatform.Invalid("The Region header and the credential scope disagree.")
		}
		region = parts[2]
	}
	if region == "" {
		region = "us-east-1"
	}
	if !slices.Contains(Regions, region) {
		return "", claudeplatform.Invalid("The simulator does not serve this Region.")
	}
	return region, nil
}

// claudeAuthorize reads the policy before the store opens its transaction, which
// needs the only database connection.
func (g *Gateway) claudeAuthorize(w http.ResponseWriter, r *http.Request, principal string) (claudeplatform.Authorize, error) {
	var policy core.Policy
	if principal != core.Administrator {
		var err error
		if policy, _, err = g.Identities.PolicyContext(r.Context(), principal); err != nil {
			return nil, err
		}
	}
	return func(action, resource string, tags map[string]string) error {
		decision := "allowed"
		if principal != core.Administrator {
			decision = core.EvaluateWithContext(policy, claudeplatform.Service+":"+action, resource, claudePolicyContext(policy, tags))
		}
		w.Header().Set("X-Simulator-IAM-Decision", decision)
		if decision == "allowed" {
			return nil
		}
		return claudeplatform.Fault{Status: http.StatusForbidden, Type: "permission_error",
			Message: "IAM evaluation: " + decision + " for " + principal + " (" + claudeplatform.Service + ":" + action + " on " + resource + ")."}
	}, nil
}

// claudePolicyContext gives the workspace tags to the policy conditions. It is
// nil when the policy needs any other value, such as aws:userid. This service
// does not know it, and nil makes such a policy grant nothing and keep its Deny.
func claudePolicyContext(policy core.Policy, tags map[string]string) core.PolicyContext {
	variable := func(text string) bool { return strings.Contains(text, "${") }
	for _, statement := range policy.Statement {
		for _, terms := range statement.Condition {
			for key, wanted := range terms {
				if !strings.HasPrefix(strings.ToLower(key), "aws:resourcetag/") || slices.ContainsFunc(wanted, variable) {
					return nil
				}
			}
		}
		if slices.ContainsFunc(statement.Resource, variable) {
			return nil
		}
	}
	values := core.PolicyContext{}
	for key, value := range tags {
		values["aws:ResourceTag/"+key] = value
	}
	return values
}

func claudeQuery(raw string, allowed []string) (url.Values, error) {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return nil, claudeplatform.Invalid("The query string is malformed.")
	}
	for name, values := range query {
		if !slices.Contains(allowed, name) {
			return nil, claudeplatform.Invalid("The query parameter %q is not supported here.", name)
		}
		if len(values) > 1 && !strings.HasSuffix(name, "[]") {
			return nil, claudeplatform.Invalid("The query parameter %s is repeated.", name)
		}
	}
	return query, nil
}

func (c *claudeCall) limit() (int, error) {
	if !c.query.Has("limit") {
		return 20, nil
	}
	limit, err := strconv.Atoi(c.query.Get("limit"))
	if err != nil || limit < 1 || limit > 1000 {
		return 0, claudeplatform.Invalid("limit must be an integer from 1 to 1000.")
	}
	return limit, nil
}

func (c *claudeCall) flag(name string) (bool, error) {
	switch c.query.Get(name) {
	case "true":
		return true, nil
	case "false", "":
		return false, nil
	}
	return false, claudeplatform.Invalid("%s must be true or false.", name)
}

func (c *claudeCall) ids() ([]string, error) {
	ids := slices.Clone(c.query["ids[]"])
	slices.Sort(ids)
	if ids = slices.Compact(ids); len(ids) > claudeListIDs {
		return nil, claudeplatform.Invalid("ids[] accepts at most %d IDs.", claudeListIDs)
	}
	return ids, nil
}

func claudeBodyFault(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return claudeplatform.Fault{Status: http.StatusRequestEntityTooLarge, Type: "request_too_large", Message: "The simulator accepts at most " + strconv.FormatInt(tooLarge.Limit, 10) + " bytes in this request."}
	}
	return claudeplatform.Invalid("The request body is malformed or incomplete.")
}

func (c *claudeCall) body(limit int64) ([]byte, error) {
	data, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, limit))
	if err != nil {
		return nil, claudeBodyFault(err)
	}
	if media, _, err := mime.ParseMediaType(c.r.Header.Get("Content-Type")); len(data) > 0 && (err != nil || media != "application/json") {
		return nil, claudeplatform.Invalid("Content-Type must be application/json.")
	}
	if !utf8.Valid(data) {
		return nil, claudeplatform.Invalid("The request body must be UTF-8.")
	}
	return data, nil
}

func claudeMembers(data []byte, where string) (map[string]json.RawMessage, error) {
	members, failure := bedrockMembers(data, where)
	if failure != nil {
		return nil, claudeplatform.Invalid("%s", failure.message)
	}
	return members, nil
}

func (c *claudeCall) workspaceChange(creating bool) (claudeplatform.Change, error) {
	var in claudeplatform.Change
	data, err := c.body(claudeBodyBytes)
	if err != nil {
		return in, err
	}
	members, err := claudeMembers(data, "The request body")
	if err != nil {
		return in, err
	}
	for name, raw := range members {
		absent := string(raw) == "null"
		switch name {
		case "name", "display_color":
			if absent && creating && name == "display_color" {
				continue
			}
			var text string
			if absent || json.Unmarshal(raw, &text) != nil {
				return in, claudeplatform.Invalid("%s must be a string.", name)
			}
			if name == "name" {
				in.Name = &text
			} else {
				in.Color = &text
			}
		case "tags":
			if absent {
				continue
			}
			tags, err := claudeMembers(raw, "tags")
			if err != nil {
				return in, err
			}
			in.Tags = map[string]*string{}
			for key, value := range tags {
				var text *string
				if json.Unmarshal(value, &text) != nil || creating && text == nil {
					return in, claudeplatform.Invalid("tags must map strings to strings.")
				}
				in.Tags[key] = text
			}
		case "data_residency", "external_key_id", "user_profile_id":
			if !absent {
				return in, claudeplatform.Invalid("%s cannot be set in the simulator.", name)
			}
		default:
			return in, claudeplatform.Invalid("The member %q is not supported.", name)
		}
	}
	return in, nil
}

func (c *claudeCall) createWorkspace() (any, error) {
	in, err := c.workspaceChange(true)
	if err != nil {
		return nil, err
	}
	return c.g.ClaudePlatform.CreateWorkspace(c.r.Context(), c.region, in, c.allow)
}

func (c *claudeCall) listWorkspaces() (any, error) {
	in := claudeplatform.WorkspaceList{After: c.query.Get("after_id"), Before: c.query.Get("before_id")}
	var err error
	if in.Limit, err = c.limit(); err != nil {
		return nil, err
	}
	if in.IDs, err = c.ids(); err != nil {
		return nil, err
	}
	if in.Archived, err = c.flag("include_archived"); err != nil {
		return nil, err
	}
	if in.Default, err = c.flag("include_default"); err != nil {
		return nil, err
	}
	return c.g.ClaudePlatform.ListWorkspaces(c.r.Context(), c.region, in, c.allow)
}

func (c *claudeCall) getWorkspace() (any, error) {
	return c.g.ClaudePlatform.GetWorkspace(c.r.Context(), c.region, c.object, c.allow)
}

func (c *claudeCall) updateWorkspace() (any, error) {
	in, err := c.workspaceChange(false)
	if err != nil {
		return nil, err
	}
	return c.g.ClaudePlatform.UpdateWorkspace(c.r.Context(), c.region, c.object, in, c.allow)
}

func (c *claudeCall) archiveWorkspace() (any, error) {
	if data, err := c.body(claudeBodyBytes); err != nil {
		return nil, err
	} else if text := strings.TrimSpace(string(data)); text != "" && text != "{}" {
		return nil, claudeplatform.Invalid("Archive takes no request body.")
	}
	return c.g.ClaudePlatform.ArchiveWorkspace(c.r.Context(), c.region, c.object, c.allow)
}

type claudeCutOff struct{}

func (claudeCutOff) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func (c *claudeCall) createFile() (any, error) {
	// Check the permission before up to 8 MiB are read. The store checks it
	// again together with the change.
	if err := c.g.ClaudePlatform.Admit(c.r.Context(), c.region, c.workspace, "CreateFile", c.allow); err != nil {
		return nil, err
	}
	// NextPart returns io.EOF after the last boundary, but also when the body
	// ends inside the header of a part. With another error at the end of the
	// body, only the last boundary completes the form. It may lack its newline.
	c.r.Body = io.NopCloser(io.MultiReader(http.MaxBytesReader(c.w, c.r.Body, claudeplatform.MaxFileBytes+claudeFormBytes), strings.NewReader("\r\n"), claudeCutOff{}))
	form, err := c.r.MultipartReader()
	if err != nil {
		return nil, claudeplatform.Invalid("Send the file as multipart/form-data.")
	}
	var in claudeplatform.Upload
	seen := map[string]bool{}
	for {
		part, err := form.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, claudeBodyFault(err)
		}
		name := part.FormName()
		if seen[name] {
			return nil, claudeplatform.Invalid("The form field %q is repeated.", name)
		}
		seen[name] = true
		data, err := io.ReadAll(io.LimitReader(part, claudeplatform.MaxFileBytes+1))
		if err != nil {
			return nil, claudeBodyFault(err)
		}
		switch name {
		case "file":
			if len(data) > claudeplatform.MaxFileBytes {
				return nil, claudeBodyFault(&http.MaxBytesError{Limit: claudeplatform.MaxFileBytes})
			}
			in.Content = data
			if in.Filename, in.MIMEType, err = claudeFileName(part.FileName(), part.Header.Get("Content-Type"), data); err != nil {
				return nil, err
			}
		case "expires_in_seconds":
			seconds, err := strconv.Atoi(string(data))
			if err != nil || seconds < 3600 || seconds > 7776000 {
				return nil, claudeplatform.Invalid("expires_in_seconds must be an integer from 3600 to 7776000.")
			}
			in.ExpiresIn = time.Duration(seconds) * time.Second
		default:
			return nil, claudeplatform.Invalid("The form field %q is not supported.", name)
		}
	}
	if !seen["file"] {
		return nil, claudeplatform.Invalid("The form field file is required.")
	}
	return c.g.ClaudePlatform.CreateFile(c.r.Context(), c.region, c.workspace, in, c.allow)
}

// claudeExtensions name a file that was sent without a name. A fixed list keeps
// the name independent of the MIME tables of the host.
var claudeExtensions = map[string]string{"text/plain": ".txt", "text/html": ".html", "text/csv": ".csv", "application/json": ".json", "application/pdf": ".pdf",
	"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

func claudeFileName(name, kind string, content []byte) (string, string, error) {
	if kind == "" {
		kind, _, _ = strings.Cut(http.DetectContentType(content), ";")
	}
	media, _, err := mime.ParseMediaType(kind)
	if err != nil || len(kind) > 255 {
		return "", "", claudeplatform.Invalid("The Content-Type of the file is not valid.")
	}
	if name == "" {
		name = "unnamed" + claudeExtensions[media]
	}
	forbidden := func(r rune) bool { return r < 32 || strings.ContainsRune(`<>:"|?*\/`, r) }
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 500 || strings.ContainsFunc(name, forbidden) {
		return "", "", claudeplatform.Invalid(`A file name has at most 500 characters, without control characters and < > : " | ? * \ /.`)
	}
	return name, kind, nil
}

func (c *claudeCall) listFiles() (any, error) {
	limit, err := c.limit()
	if err != nil {
		return nil, err
	}
	ids, err := c.ids()
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		if c.query.Has("limit") || c.query.Has("page") {
			return nil, claudeplatform.Invalid("ids[] cannot be used together with page or limit.")
		}
		limit = claudeListIDs
	}
	return c.g.ClaudePlatform.ListFiles(c.r.Context(), c.region, c.workspace, c.query.Get("page"), limit, ids, c.allow)
}

func (c *claudeCall) getFile() (any, error) {
	return c.g.ClaudePlatform.GetFile(c.r.Context(), c.region, c.workspace, c.object, c.allow)
}

func (c *claudeCall) getFileContent() (any, error) {
	return nil, c.g.ClaudePlatform.GetFileContent(c.r.Context(), c.region, c.workspace, c.object, c.allow)
}

func (c *claudeCall) deleteFile() (any, error) {
	if err := c.g.ClaudePlatform.DeleteFile(c.r.Context(), c.region, c.workspace, c.object, c.allow); err != nil {
		return nil, err
	}
	return map[string]string{"id": c.object, "type": "file_deleted"}, nil
}
