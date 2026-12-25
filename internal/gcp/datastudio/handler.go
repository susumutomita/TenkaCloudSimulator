package datastudio

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	// Prefix is the path of the API below the Google Cloud provider.
	Prefix = "/datastudio/v1/"

	maxBody  = 64 << 10
	maxPage  = 1000 // also the documented default page size
	maxWords = 50   // of the title search
)

// A purged asset keeps its name with no document, so that a start with the same
// file does not bring it back.
const schema = `
CREATE TABLE IF NOT EXISTS gcp_datastudio_users(project TEXT PRIMARY KEY, email TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS gcp_datastudio_assets(project TEXT NOT NULL REFERENCES gcp_datastudio_users(project), name TEXT NOT NULL, document BLOB, PRIMARY KEY(project,name));`

// Methods are the served methods, which are all methods of the reference.
var Methods = []string{"assets.search", "assets.delete", "assets.undelete", "assets.purge",
	"permissions.get", "permissions.patch", "permissions.addMembers", "permissions.revokeAllPermissions"}

// Bounds states what the provider does not do.
var Bounds = []string{
	"Assets are synthetic and come only from the file of --data-studio-assets-file, because the API has no method that creates one. A file has at most 1 MiB and 1000 assets, and an asset at most 100 members besides its owner. A search takes at most 50 words.",
	"No report is rendered and no data source is connected. The simulator does not change the times of an asset.",
	"The owner of the configured project calls the API as the user that the file names. Members of groups are unknown, so a group gives that user no access.",
}

// Config is supplied by the trusted host. Assets is nil without a file.
type Config struct {
	Project, Owner string
	Assets         *AssetsFile
	Subject        func(context.Context) (string, bool)
}

type Handler struct {
	db   *sql.DB
	cfg  Config
	user string // empty until a file has named a user
}

// stored is an asset with its sharing, as the database keeps it.
type stored struct {
	Asset
	Sharing  sharing `json:"sharing"`
	Revision int     `json:"revision"` // counts the changes of Sharing
}

// New adds the assets of the file that the database does not know by name yet.
// Known ones keep their present state, so a restart changes nothing.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	if db == nil || cfg.Project == "" || cfg.Owner == "" || cfg.Subject == nil {
		return nil, errors.New("Data Studio requires a configured project and trusted owner")
	}
	h := &Handler{db: db, cfg: cfg}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return nil, err
	}
	if file := cfg.Assets; file != nil {
		if _, err = tx.Exec("INSERT INTO gcp_datastudio_users(project,email) VALUES(?,?) ON CONFLICT(project) DO UPDATE SET email=excluded.email", cfg.Project, file.User); err != nil {
			return nil, err
		}
		for _, a := range file.Assets {
			s, err := share(a.Owner, a.Permissions)
			if err != nil {
				return nil, err
			}
			document, err := json.Marshal(stored{Asset: a.Asset, Sharing: s})
			if err != nil {
				return nil, err
			}
			if _, err = tx.Exec("INSERT INTO gcp_datastudio_assets(project,name,document) VALUES(?,?,?) ON CONFLICT DO NOTHING", cfg.Project, a.Name, document); err != nil {
				return nil, err
			}
		}
	}
	var count int
	if err = tx.QueryRow("SELECT count(document) FROM gcp_datastudio_assets WHERE project=?", cfg.Project).Scan(&count); err != nil {
		return nil, err
	}
	if count > maxAssets {
		return nil, fmt.Errorf("Data Studio assets file: the database would hold %d assets, and at most %d are supported", count, maxAssets)
	}
	if err = tx.QueryRow("SELECT email FROM gcp_datastudio_users WHERE project=?", cfg.Project).Scan(&h.user); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return h, tx.Commit()
}

// Enabled says whether a file has named a user. Until then every method is denied.
func (h *Handler) Enabled() bool { return h.user != "" }

type fault struct {
	code            int
	status, message string
}

func (f *fault) Error() string { return f.message }
func invalid(format string, args ...any) error {
	return &fault{400, "INVALID_ARGUMENT", fmt.Sprintf(format, args...)}
}
func denied(message string) error { return &fault{403, "PERMISSION_DENIED", message} }

// An asset out of the user's reach looks like one that does not exist.
func missing() error {
	return &fault{404, "NOT_FOUND", "The asset does not exist, or the user has no access to it."}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out, err := h.serve(w, r)
	code := http.StatusOK
	if err != nil {
		var f *fault
		if !errors.As(err, &f) {
			f = &fault{500, "INTERNAL", "The local operation could not be completed."}
		}
		code, out = f.code, map[string]any{"error": map[string]any{"code": f.code, "status": f.status, "message": f.message}}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(out)
}

// route names the method and the asset of a request.
func route(r *http.Request) (method, name string, err error) {
	path, _ := strings.CutPrefix(r.URL.EscapedPath(), Prefix)
	switch r.Method + " " + path {
	case "GET assets:search":
		return "assets.search", "", nil
	case "POST assets:purge":
		return "assets.purge", "", nil
	}
	rest, ok := strings.CutPrefix(path, "assets/")
	end := strings.IndexAny(rest, "/:")
	if end < 0 {
		end = len(rest)
	}
	method = map[string]string{
		"DELETE ": "assets.delete", "POST :undelete": "assets.undelete",
		"GET /permissions": "permissions.get", "PATCH /permissions": "permissions.patch",
		"POST /permissions:addMembers":           "permissions.addMembers",
		"POST /permissions:revokeAllPermissions": "permissions.revokeAllPermissions",
	}[r.Method+" "+rest[end:]]
	if !ok || method == "" || !assetName.MatchString(rest[:end]) {
		return "", "", &fault{404, "NOT_FOUND", "The Data Studio API v1 has no such method. Assets are created in Data Studio itself, not with the API."}
	}
	return method, rest[:end], nil
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	if subject, ok := h.cfg.Subject(r.Context()); !ok || subject != h.cfg.Owner {
		return nil, denied("Only the owner of the configured project has access.")
	}
	method, name, err := route(r)
	if err != nil {
		return nil, err
	}
	if !h.Enabled() {
		return nil, denied("The Data Studio API is only for users of a Google Workspace or Cloud Identity organization. The operator names a user and synthetic assets with --data-studio-assets-file.")
	}
	query, err := options(r, method)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return nil, invalid("The request body is larger than %d bytes or unreadable.", maxBody)
	}
	if method == "assets.search" {
		if err = empty(body); err != nil {
			return nil, err
		}
		return h.search(r.Context(), query)
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var out map[string]any
	if method == "assets.purge" {
		out, err = h.purge(tx, body)
	} else {
		out, err = h.act(tx, method, name, body)
	}
	// database/sql may see a cancellation only after the last statement. A
	// caller that has gone away must not leave a change behind.
	if err == nil {
		err = r.Context().Err()
	}
	if err == nil {
		err = tx.Commit()
	}
	return out, err
}

// options refuses every query parameter that the method does not define.
func options(r *http.Request, method string) (url.Values, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	search := []string{"assetTypes", "title", "includeTrashed", "owner", "orderBy", "pageSize", "pageToken"}
	for name, values := range query {
		switch {
		case name == "prettyPrint", name == "alt" && len(values) == 1 && values[0] == "json":
		case method != "assets.search" || !slices.Contains(search, name):
			return nil, invalid("Unsupported query parameter or value: %.100s.", name)
		case len(values) != 1:
			return nil, invalid("Give %s exactly once.", name)
		}
	}
	return query, nil
}

func empty(body []byte) error {
	if text := strings.TrimSpace(string(body)); text != "" && text != "{}" {
		return invalid("This method takes no request body.")
	}
	return nil
}

func decode(body []byte, target any) error {
	if !jsonwire.ValidUnicode(body) || jsonwire.Object(body, target) != nil {
		return invalid("The request body must be one JSON object with the documented members only.")
	}
	return nil
}

func (h *Handler) read(tx *sql.Tx, name string) (stored, error) {
	var a stored
	var document []byte
	err := tx.QueryRow("SELECT document FROM gcp_datastudio_assets WHERE project=? AND name=? AND document IS NOT NULL", h.cfg.Project, name).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return a, missing()
	}
	if err == nil {
		err = json.Unmarshal(document, &a)
	}
	return a, err
}

// write stores the document of an existing asset, or none once it is purged.
func (h *Handler) write(tx *sql.Tx, name string, document any) error {
	result, err := tx.Exec("UPDATE gcp_datastudio_assets SET document=? WHERE project=? AND name=? AND document IS NOT NULL", document, h.cfg.Project, name)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, errors.New("the asset was not stored"))
	}
	return nil
}

// reach reads an asset that the user may handle with the role a method needs.
func (h *Handler) reach(tx *sql.Tx, name string, needed role) (stored, error) {
	a, err := h.read(tx, name)
	if err != nil {
		return a, err
	}
	switch held := a.roleOf(h.user, true); {
	case held == none:
		return a, missing()
	case held < needed:
		return a, denied("The user needs the " + map[role]string{editor: "EDITOR or OWNER", owner: "OWNER"}[needed] + " role of this asset.")
	}
	return a, nil
}

// act runs a method on one asset. An editor may move an asset to the trash,
// restore it and share it; only the owner may delete it for good:
// https://docs.cloud.google.com/data-studio/roles-and-permissions
func (h *Handler) act(tx *sql.Tx, method, name string, body []byte) (map[string]any, error) {
	a, err := h.reach(tx, name, editor)
	if err != nil {
		return nil, err
	}
	service, _, _ := strings.Cut(method, ".")
	switch method {
	case "assets.delete", "assets.undelete", "permissions.get":
		err = empty(body)
		a.Trashed = a.Trashed && method != "assets.undelete" || method == "assets.delete"
	case "permissions.patch":
		err = a.patch(body)
	case "permissions.addMembers":
		err = a.addMembers(body)
	case "permissions.revokeAllPermissions":
		err = a.revoke(body, h.user)
	}
	if err == nil && method != "permissions.get" {
		if service == "permissions" {
			a.Revision++
		}
		var document []byte
		if document, err = json.Marshal(a); err == nil {
			err = h.write(tx, name, document)
		}
	}
	if err != nil {
		return nil, err
	}
	if service == "permissions" {
		return a.permissions(), nil
	}
	return a.message()
}

func (a *stored) message() (map[string]any, error) {
	document, err := json.Marshal(a.Asset)
	out := map[string]any{}
	if err == nil {
		err = json.Unmarshal(document, &out)
	}
	return out, err
}

func (a *stored) etag() string {
	sum := sha256.Sum256([]byte(a.Name + "/" + strconv.Itoa(a.Revision)))
	return base64.StdEncoding.EncodeToString(sum[:8])
}

// patch replaces the roles of an asset, except its owner.
func (a *stored) patch(body []byte) error {
	var request struct {
		Permissions *struct {
			Permissions map[string]memberSet `json:"permissions"`
			Etag        string               `json:"etag"`
		} `json:"permissions"`
	}
	if err := decode(body, &request); err != nil {
		return err
	}
	given := request.Permissions
	if given == nil || given.Permissions == nil {
		return invalid("Give the updated Permissions object in permissions.")
	}
	if given.Etag != "" && given.Etag != a.etag() {
		return &fault{409, "ABORTED", "The permissions have changed since this etag was read."}
	}
	s, err := share(a.Owner, given.Permissions)
	a.Sharing = s
	return err
}

func (a *stored) addMembers(body []byte) error {
	var request struct {
		Role    string   `json:"role"`
		Members []string `json:"members"`
	}
	if err := decode(body, &request); err != nil {
		return err
	}
	if len(request.Members) == 0 {
		return invalid("Give the members to add.")
	}
	if err := a.Sharing.add(a.Owner, request.Role, request.Members); err != nil {
		return err
	}
	if len(a.Sharing.Members)+len(a.Sharing.LinkMembers) > maxMembers {
		return invalid("An asset takes at most %d members besides its owner.", maxMembers)
	}
	return nil
}

// revoke removes members from every role. As documented, a member that is
// invalid or has no role does not fail the request, and the owner and the
// calling user stay.
func (a *stored) revoke(body []byte, user string) error {
	var request struct {
		Members []string `json:"members"`
	}
	if err := decode(body, &request); err != nil {
		return err
	}
	for _, member := range request.Members {
		member = lower(member)
		if member != "user:"+user {
			delete(a.Sharing.Members, member)
		}
		a.Sharing.LinkMembers = slices.DeleteFunc(a.Sharing.LinkMembers, func(held string) bool { return held == member })
	}
	if len(a.Sharing.LinkMembers) == 0 {
		a.Sharing.Link = none
	}
	return nil
}

var purgeFilter = regexp.MustCompile(`^\s*name\s*=\s*"assets/([A-Za-z0-9_-]{1,100})"\s*$`)

func (h *Handler) purge(tx *sql.Tx, body []byte) (map[string]any, error) {
	var request struct {
		Filter string `json:"filter"`
		Force  bool   `json:"force"`
	}
	if err := decode(body, &request); err != nil {
		return nil, err
	}
	match := purgeFilter.FindStringSubmatch(request.Filter)
	if match == nil {
		return nil, invalid(`The filter must name one asset, as name = "assets/{assetName}".`)
	}
	if _, err := h.reach(tx, match[1], owner); err != nil {
		return nil, err
	}
	const types = "type.googleapis.com/google.analytics.datastudio.v1.PurgeAssets"
	response := map[string]any{"@type": types + "Response", "purgeCount": 1}
	if request.Force {
		if err := h.write(tx, match[1], nil); err != nil {
			return nil, err
		}
	} else {
		response["purgeSample"] = []string{"assets/" + match[1]}
	}
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	return map[string]any{"name": "operations/" + hex.EncodeToString(id), "metadata": map[string]any{"@type": types + "Metadata"}, "done": true, "response": response}, nil
}

// orders are the documented sort fields.
var orders = map[string]func(*stored) string{
	"":                   func(*stored) string { return "" },
	"id":                 func(*stored) string { return "" },
	"title":              func(a *stored) string { return a.Title },
	"create_time":        func(a *stored) string { return a.CreateTime },
	"last_viewed_by_me":  func(a *stored) string { return a.LastViewByMeTime },
	"last_accessed_time": func(a *stored) string { return a.LastAccessTime },
}

// unsupportedFilters are documented search filters over facts that the
// simulator does not have.
var unsupportedFilters = map[string]string{
	"from": "it does not record who shared an asset", "to": "it does not record who shared an asset",
	"projectNumber": "its assets belong to no Google Cloud project", "parentWorkspace": "it has no team workspaces or folders",
}

// matcher reads the search string: owner: and creator: filters, and words that
// must all occur in the title or the description.
func (h *Handler) matcher(text string) (func(*stored) bool, error) {
	words := strings.Fields(text)
	if len(words) > maxWords {
		return nil, invalid("title takes at most %d words and filters.", maxWords)
	}
	var tests []func(a *stored, text string) bool
	for _, word := range words {
		key, value, _ := strings.Cut(word, ":")
		if reason := unsupportedFilters[key]; reason != "" && value != "" {
			return nil, &fault{501, "UNIMPLEMENTED", "The simulator cannot search with " + key + ": because " + reason + "."}
		}
		if key != "owner" && key != "creator" || value == "" {
			word = strings.ToLower(word)
			tests = append(tests, func(_ *stored, text string) bool { return strings.Contains(text, word) })
			continue
		}
		if value = strings.ToLower(value); value == "me" {
			value = h.user
		}
		tests = append(tests, func(a *stored, _ string) bool {
			return map[string]string{"owner": a.Owner, "creator": a.Creator}[key] == value
		})
	}
	return func(a *stored) bool {
		text := strings.ToLower(a.Title + "\n" + a.Description)
		return !slices.ContainsFunc(tests, func(test func(*stored, string) bool) bool { return !test(a, text) })
	}, nil
}

// cursor is the asset next to a page, and the search that the page belongs to.
type cursor struct {
	Search string `json:"s"`
	Key    string `json:"k"`
	Name   string `json:"n"`
	Before bool   `json:"b,omitempty"`
}

func (c cursor) token() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (h *Handler) search(ctx context.Context, query url.Values) (map[string]any, error) {
	kind, by := query.Get("assetTypes"), orders[query.Get("orderBy")]
	if kind != "REPORT" && kind != "DATA_SOURCE" {
		return nil, invalid("assetTypes is required and must be REPORT or DATA_SOURCE.")
	}
	if by == nil {
		return nil, invalid("orderBy must be title, last_viewed_by_me, create_time, last_accessed_time or id.")
	}
	trashed := query.Get("includeTrashed") == "true"
	if value := query.Get("includeTrashed"); value != "" && value != "false" && !trashed {
		return nil, invalid("includeTrashed must be true or false.")
	}
	size, err := strconv.Atoi(cmp.Or(query.Get("pageSize"), "0"))
	if err != nil || size < 0 {
		return nil, invalid("pageSize must be a number that is not negative.")
	}
	if size == 0 || size > maxPage {
		size = maxPage
	}
	matches, err := h.matcher(query.Get("title"))
	if err != nil {
		return nil, err
	}
	ownedBy := strings.ToLower(query.Get("owner"))
	found, err := h.find(ctx, func(a *stored) bool {
		return a.AssetType == kind && a.Trashed == trashed && (ownedBy == "" || a.Owner == ownedBy) && a.roleOf(h.user, false) != none && matches(a)
	})
	if err != nil {
		return nil, err
	}
	at := func(a *stored, c cursor) int { return cmp.Or(cmp.Compare(by(a), c.Key), cmp.Compare(a.Name, c.Name)) }
	slices.SortFunc(found, func(a, b *stored) int { return at(a, cursor{Key: by(b), Name: b.Name}) })
	sum := sha256.Sum256([]byte(strings.Join([]string{h.user, kind, query.Get("title"), strconv.FormatBool(trashed), ownedBy, query.Get("orderBy")}, "\x00")))
	c, start, end := cursor{Search: hex.EncodeToString(sum[:8])}, 0, 0
	if token := query.Get("pageToken"); token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		var given cursor
		if err != nil || json.Unmarshal(raw, &given) != nil || given.Search != c.Search {
			return nil, invalid("The page token belongs to another search.")
		}
		if start, _ = slices.BinarySearchFunc(found, given, at); given.Before {
			start, end = max(0, start-size), start
		}
	}
	if end == 0 {
		end = min(start+size, len(found))
	}
	page := found[start:end]
	assets := []any{}
	for _, a := range page {
		message, err := a.message()
		if err != nil {
			return nil, err
		}
		assets = append(assets, message)
	}
	out := map[string]any{"assets": assets}
	if end < len(found) {
		out["nextPageToken"] = cursor{Search: c.Search, Key: by(found[end]), Name: found[end].Name}.token()
	}
	if start > 0 && len(page) > 0 {
		out["previousPageToken"] = cursor{Search: c.Search, Key: by(page[0]), Name: page[0].Name, Before: true}.token()
	}
	return out, nil
}

// find reads the documents first and looks at them afterwards, because all
// services share the one connection to the database.
func (h *Handler) find(ctx context.Context, wanted func(*stored) bool) ([]*stored, error) {
	documents, err := h.documents(ctx)
	var found []*stored
	for i := 0; err == nil && i < len(documents); i++ {
		a := new(stored)
		if err = json.Unmarshal(documents[i], a); err == nil && wanted(a) {
			found = append(found, a)
		}
		err = cmp.Or(err, ctx.Err())
	}
	return found, err
}

func (h *Handler) documents(ctx context.Context) ([][]byte, error) {
	rows, err := h.db.QueryContext(ctx, "SELECT document FROM gcp_datastudio_assets WHERE project=? AND document IS NOT NULL", h.cfg.Project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var documents [][]byte
	for rows.Next() {
		var document []byte
		if err := rows.Scan(&document); err != nil {
			return nil, err
		}
		documents = append(documents, document)
	}
	return documents, rows.Err()
}
