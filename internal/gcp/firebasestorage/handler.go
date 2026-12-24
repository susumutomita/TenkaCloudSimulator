// Package firebasestorage links the Cloud Storage buckets of the configured
// project to its Firebase project (firebasestorage.v1beta). The bucket stays
// with the Cloud Storage provider. A link is a row that hangs on the row of its
// bucket: removing the link leaves the bucket and its objects alone, and
// deleting the bucket removes the link, so a new bucket of the same name starts
// without one.
package firebasestorage

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	prefix = "/firebasestorage/v1beta/"
	// maxPage is also the bucket limit of the Cloud Storage provider.
	defaultPage, maxPage = 50, 100
)

const schema = `
CREATE TABLE IF NOT EXISTS gcp_firebase_projects(environment TEXT NOT NULL,project TEXT NOT NULL,PRIMARY KEY(environment,project),FOREIGN KEY(environment,project) REFERENCES gcp_storage_projects(environment,id) ON DELETE RESTRICT);
CREATE TABLE IF NOT EXISTS gcp_firebase_storage_links(environment TEXT NOT NULL,bucket TEXT NOT NULL,PRIMARY KEY(environment,bucket),FOREIGN KEY(environment,bucket) REFERENCES gcp_storage_buckets(environment,name) ON DELETE CASCADE);`

// Methods are the served methods. The Google IAM permission of a method is its
// name with "firebasestorage." in place of "projects.".
var Methods = []string{"projects.buckets.addFirebase", "projects.buckets.get", "projects.buckets.list", "projects.buckets.removeFirebase"}

// unserved are the neighbouring APIs of Firebase that a client may try here.
var unserved = map[string]string{
	"/firebasestorage/v0/": "The object API of the Firebase client SDKs decides access with Security Rules, which the simulator does not evaluate. Read and write objects with the Cloud Storage JSON API.",
	"/firebaserules/":      "Firebase Security Rules are not served. The simulator stores and evaluates no rules.",
	"/firebase/":           "The Firebase Management API is not served. The operator registers the project with --enable-firebase-storage.",
}

// Config is supplied by the trusted host. The Cloud Storage provider has
// already bound the project, its number and its owner to the database.
type Config struct {
	Environment, Project, Number, Owner string
	Enable                              bool
	Subject                             func(context.Context) (string, bool)
}

type Handler struct {
	db      *sql.DB
	cfg     Config
	enabled bool
}

// New registers the project when the host asks for it. The registration stays
// in the database, so a later start without the flag still serves the links.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	if db == nil || cfg.Environment == "" || cfg.Project == "" || cfg.Number == "" || cfg.Owner == "" || cfg.Subject == nil {
		return nil, errors.New("Cloud Storage for Firebase requires a configured project and trusted owner")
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
	if cfg.Enable {
		if _, err = tx.Exec("INSERT INTO gcp_firebase_projects(environment,project) VALUES(?,?) ON CONFLICT DO NOTHING", cfg.Environment, cfg.Project); err != nil {
			return nil, err
		}
	}
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_firebase_projects WHERE environment=? AND project=?)", cfg.Environment, cfg.Project).Scan(&h.enabled); err != nil {
		return nil, err
	}
	return h, tx.Commit()
}

// Enabled reports whether the project is registered for Firebase.
func (h *Handler) Enabled() bool { return h.enabled }

// Owns reports whether the path belongs to this API or to a Firebase API that
// it refuses by name.
func Owns(r *http.Request) bool {
	path := r.URL.EscapedPath()
	return strings.HasPrefix(path, "/firebasestorage/") || refusal(path) != nil
}

func refusal(path string) error {
	for api, message := range unserved {
		if strings.HasPrefix(path, api) {
			return &fault{http.StatusNotImplemented, "UNIMPLEMENTED", message}
		}
	}
	return nil
}

type fault struct {
	code            int
	status, message string
}

func (f *fault) Error() string     { return f.message }
func invalid(message string) error { return &fault{400, "INVALID_ARGUMENT", message} }
func denied(message string) error  { return &fault{403, "PERMISSION_DENIED", message} }
func missing(message string) error { return &fault{404, "NOT_FOUND", message} }

// call is one request. Its method is empty when the simulator serves none.
type call struct {
	method, bucket string
	foreign        bool // it names another project than the configured one
}

func (h *Handler) route(r *http.Request) (c call, err error) {
	path := r.URL.EscapedPath()
	if err := refusal(path); err != nil {
		return c, err
	}
	unknown := missing("The Firebase Storage API v1beta has no such method.")
	rest, ok := strings.CutPrefix(path, prefix)
	parts := strings.Split(rest, "/")
	if !ok || len(parts) < 3 || len(parts) > 4 || parts[0] != "projects" {
		return c, unknown
	}
	c.foreign = parts[1] != h.cfg.Project && parts[1] != h.cfg.Number
	if parts[2] == "defaultBucket" && len(parts) == 3 {
		return c, &fault{http.StatusNotImplemented, "UNIMPLEMENTED", "The default bucket is not served. Create a bucket with the Cloud Storage JSON API and link it with projects.buckets.addFirebase."}
	}
	if parts[2] != "buckets" {
		return c, unknown
	}
	if len(parts) == 3 {
		if r.Method != http.MethodGet {
			return c, unknown
		}
		c.method = "list"
		return c, nil
	}
	bucket, action, custom := strings.Cut(parts[3], ":")
	switch {
	case !custom && r.Method == http.MethodGet:
		c.method, c.bucket = "get", bucket
	case r.Method == http.MethodPost && (action == "addFirebase" || action == "removeFirebase"):
		c.method, c.bucket = action, bucket
	default:
		return c, unknown
	}
	return c, nil
}

// options refuses every query parameter that the method does not define.
func options(r *http.Request, method string) (url.Values, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, values := range query {
		switch {
		case len(values) != 1:
			return nil, invalid("Do not repeat query parameters.")
		case (name == "alt" || name == "$alt") && values[0] == "json", name == "prettyPrint":
		case (name == "pageSize" || name == "pageToken") && method == "list":
		default:
			return nil, invalid("Unsupported query parameter or value.")
		}
	}
	return query, nil
}

// emptyMessage accepts no body or an empty JSON object: the four requests have
// no fields.
func emptyMessage(w http.ResponseWriter, r *http.Request) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		return invalid("The request body must be empty.")
	}
	text := strings.TrimSpace(string(raw))
	var fields map[string]json.RawMessage
	if text != "" && (json.Unmarshal([]byte(text), &fields) != nil || fields == nil || len(fields) != 0) {
		return invalid("The request body must be empty.")
	}
	return nil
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

func (h *Handler) serve(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	c, err := h.route(r)
	if actor, ok := h.cfg.Subject(r.Context()); c.foreign || !ok || actor != h.cfg.Owner {
		message := "Only the owner of the configured project has access, and only to that project."
		if c.method != "" {
			message = "Permission firebasestorage.buckets." + c.method + " denied on the project: " + message
		}
		return nil, denied(message)
	}
	if err != nil {
		return nil, err
	}
	if !h.enabled {
		return nil, denied("Cloud Storage for Firebase is not enabled for this project. The operator registers the project with --enable-firebase-storage.")
	}
	query, err := options(r, c.method)
	if err != nil {
		return nil, err
	}
	if err = emptyMessage(w, r); err != nil {
		return nil, err
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var out map[string]any
	switch c.method {
	case "list":
		out, err = h.list(tx, query)
	case "get":
		var linked bool
		err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_firebase_storage_links WHERE environment=? AND bucket=?)", h.cfg.Environment, c.bucket).Scan(&linked)
		if err == nil && !linked {
			err = missing("The bucket is not linked to the Firebase project.")
		}
		out = h.resource(c.bucket)
	case "addFirebase":
		out, err = h.resource(c.bucket), h.link(tx, c.bucket)
	case "removeFirebase":
		out, err = map[string]any{}, h.unlink(tx, c.bucket)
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

// resource is the Bucket message. Google names it by project number.
func (h *Handler) resource(bucket string) map[string]any {
	return map[string]any{"name": "projects/" + h.cfg.Number + "/buckets/" + bucket}
}

// link leaves a bucket that is already linked as it is, so a repeated request
// answers the same.
func (h *Handler) link(tx *sql.Tx, bucket string) error {
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_storage_buckets WHERE environment=? AND name=? AND project=?)", h.cfg.Environment, bucket, h.cfg.Project).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return missing("The project has no Cloud Storage bucket of this name.")
	}
	_, err := tx.Exec("INSERT INTO gcp_firebase_storage_links(environment,bucket) VALUES(?,?) ON CONFLICT DO NOTHING", h.cfg.Environment, bucket)
	return err
}

func (h *Handler) unlink(tx *sql.Tx, bucket string) error {
	result, err := tx.Exec("DELETE FROM gcp_firebase_storage_links WHERE environment=? AND bucket=?", h.cfg.Environment, bucket)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return missing("The bucket is not linked to the Firebase project.")
}

// list pages by bucket name. A token holds the page size it was issued for,
// because Google requires the other parameters to stay the same.
func (h *Handler) list(tx *sql.Tx, query url.Values) (map[string]any, error) {
	size := defaultPage
	if raw := query.Get("pageSize"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || n < 0 {
			return nil, invalid("Invalid pageSize.")
		}
		if n > 0 {
			size = min(int(n), maxPage)
		}
	}
	issued, after := strconv.Itoa(size)+"/", ""
	if token := query.Get("pageToken"); token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		ok := false
		if after, ok = strings.CutPrefix(string(raw), issued); err != nil || !ok || after == "" {
			return nil, invalid("The page token belongs to a different list request.")
		}
	}
	rows, err := tx.Query("SELECT bucket FROM gcp_firebase_storage_links WHERE environment=? AND bucket>? ORDER BY bucket LIMIT ?", h.cfg.Environment, after, size+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	buckets, last, out := []any{}, "", map[string]any{}
	for rows.Next() {
		if len(buckets) == size {
			out["nextPageToken"] = base64.RawURLEncoding.EncodeToString([]byte(issued + last))
			break
		}
		if err = rows.Scan(&last); err != nil {
			return nil, err
		}
		buckets = append(buckets, h.resource(last))
	}
	out["buckets"] = buckets
	return out, rows.Err()
}
