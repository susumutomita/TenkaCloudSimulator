// Package bigquery serves a bounded native subset of the BigQuery v2 API:
// datasets, tables with columns of basic types, rows, and query jobs that run
// a documented subset of the GoogleSQL SELECT statement over these tables. The
// package parses and runs the statement itself: no text of a caller ever
// becomes SQL of the database of the simulator.
package bigquery

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/bigquery/v2/"

// Methods lists the served methods of bigquery.v2.
var Methods = []string{"datasets.insert", "datasets.get", "datasets.list", "datasets.patch", "datasets.delete",
	"tables.insert", "tables.get", "tables.list", "tables.patch", "tables.delete", "tabledata.insertAll", "tabledata.list",
	"jobs.insert", "jobs.query", "jobs.get", "jobs.list", "jobs.getQueryResults"}

const (
	maxBody    = 64 << 10 // of metadata and queries
	maxRowBody = 1 << 20  // of tabledata.insertAll
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Regions        []string // the regional locations beside US and EU
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	Stop           context.Context // is done when the process begins to stop; nil never is
}

// Engine serves the API.
type Engine struct {
	db     *sql.DB
	config Config
	turn   chan struct{} // held by the one query that runs
	wait   time.Duration // the longest wait for the turn
}

// object is a JSON object of a reply.
type object = map[string]any

// apiError is an error of the API; reason is the BigQuery error code.
type apiError struct {
	status          int
	reason, message string
}

func (e *apiError) Error() string { return e.message }

var statusNames = map[int]string{400: "INVALID_ARGUMENT", 403: "PERMISSION_DENIED", 404: "NOT_FOUND", 409: "ALREADY_EXISTS",
	412: "FAILED_PRECONDITION", 500: "INTERNAL", 501: "UNIMPLEMENTED", 503: "UNAVAILABLE"}

func (e *apiError) object() object {
	detail := object{"domain": "global", "reason": e.reason, "message": e.message}
	if e.reason == "invalidQuery" {
		detail["location"], detail["locationType"] = "q", "parameter"
	}
	return object{"error": object{"code": e.status, "message": e.message, "status": statusNames[e.status], "errors": []any{detail}}}
}

func invalid(message string) error { return &apiError{400, "invalid", message} }
func notFound(what string) error   { return &apiError{404, "notFound", "Not found: " + what} }
func duplicate(what string) error  { return &apiError{409, "duplicate", "Already Exists: " + what} }
func quota(message string) error {
	return &apiError{403, "quotaExceeded", "Quota exceeded: " + message}
}

func decimal[T ~int | ~int64](n T) string { return strconv.FormatInt(int64(n), 10) }

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Project == "" || config.Owner == "" || config.Subject == nil {
		return nil, errors.New("BigQuery requires a database, project, owner and authenticated subject")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Stop == nil {
		config.Stop = context.Background()
	}
	_, err := db.Exec(schemaSQL)
	return &Engine{db: db, config: config, turn: make(chan struct{}, 1), wait: turnLimit}, err
}

// request is an authorized request to a served method.
type request struct {
	ctx    context.Context
	ids    []string // the IDs in the path after the project
	query  url.Values
	body   []byte
	header http.Header
}

type method struct {
	permission string   // the first permission that the method requires
	query      []string // the query parameters it reads
	body       int      // the longest body, 0 for none
	serve      func(*Engine, *request) (object, error)
}

// methods holds the served methods by HTTP method and the path after the project.
var methods map[string]method

func init() {
	paging := []string{"maxResults", "pageToken"}
	results := append([]string{"startIndex", "formatOptions.useInt64Timestamp"}, paging...)
	methods = map[string]method{
		"POST datasets":                      {"bigquery.datasets.create", nil, maxBody, (*Engine).insertDataset},
		"GET datasets":                       {"bigquery.datasets.get", append([]string{"all"}, paging...), 0, (*Engine).listDatasets},
		"GET datasets/*":                     {"bigquery.datasets.get", nil, 0, (*Engine).getDataset},
		"PATCH datasets/*":                   {"bigquery.datasets.update", nil, maxBody, (*Engine).patchDataset},
		"DELETE datasets/*":                  {"bigquery.datasets.delete", []string{"deleteContents"}, 0, (*Engine).deleteDataset},
		"POST datasets/*/tables":             {"bigquery.tables.create", nil, maxBody, (*Engine).insertTable},
		"GET datasets/*/tables":              {"bigquery.tables.list", paging, 0, (*Engine).listTables},
		"GET datasets/*/tables/*":            {"bigquery.tables.get", nil, 0, (*Engine).getTable},
		"PATCH datasets/*/tables/*":          {"bigquery.tables.update", nil, maxBody, (*Engine).patchTable},
		"DELETE datasets/*/tables/*":         {"bigquery.tables.delete", nil, 0, (*Engine).deleteTable},
		"POST datasets/*/tables/*/insertAll": {"bigquery.tables.updateData", nil, maxRowBody, (*Engine).insertAll},
		"GET datasets/*/tables/*/data":       {"bigquery.tables.getData", results, 0, (*Engine).listRows},
		"POST jobs":                          {"bigquery.jobs.create", nil, maxBody, (*Engine).insertJob},
		"GET jobs":                           {"bigquery.jobs.list", append([]string{"allUsers", "projection", "stateFilter"}, paging...), 0, (*Engine).listJobs},
		"GET jobs/*":                         {"bigquery.jobs.get", []string{"location", "projection"}, 0, (*Engine).getJob},
		"POST queries":                       {"bigquery.jobs.create", nil, maxBody, (*Engine).queryJob},
		"GET queries/*":                      {"bigquery.jobs.get", append([]string{"location", "timeoutMs"}, results...), 0, (*Engine).queryResults},
	}
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := e.handle(w, r)
	status := http.StatusOK
	if err != nil {
		var refusal *apiError
		if !errors.As(err, &refusal) {
			refusal = &apiError{500, "internalError", "The local BigQuery operation did not complete."}
		}
		status, reply = refusal.status, refusal.object()
	} else if reply == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(reply)
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (object, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), Prefix), "/")
	q := &request{ctx: r.Context(), header: r.Header}
	key, project := r.Method, ""
	if len(parts) > 2 && parts[0] == "projects" {
		project = parts[1]
		for i, part := range parts[2:] {
			switch id, err := url.PathUnescape(part); {
			case i == 0:
				key += " " + part
			case i%2 == 0:
				key += "/" + part
			case err != nil || !validID(tableID, id):
				return nil, invalid("Invalid ID in the path.")
			default:
				key += "/*"
				q.ids = append(q.ids, id)
			}
		}
	}
	m, served := methods[key]
	subject, ok := e.config.Subject(r.Context())
	if !ok || subject != e.config.Owner || project != "" && project != e.config.Project {
		message := "Access Denied: Project " + clip(project) + ": the local project owner is required."
		if served {
			w.Header().Set("X-Simulator-GCP-Permission", m.permission)
			message = "Access Denied: Project " + clip(project) + ": User does not have " + m.permission + " permission in project " + clip(project) + "."
		}
		return nil, &apiError{403, "accessDenied", message}
	}
	if !served {
		return nil, &apiError{501, "notImplemented", "The simulator does not serve this BigQuery method."}
	}
	var err error
	if q.query, err = readQuery(r, m.query); err != nil {
		return nil, err
	}
	if q.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, int64(max(m.body, 1)))); err != nil {
		return nil, invalid("The request body is too large for this method of the simulator or could not be read.")
	}
	if m.body == 0 && len(bytes.TrimSpace(q.body)) > 0 {
		return nil, invalid("The request body must be empty.")
	}
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); m.body > 0 && (err != nil || kind != "application/json") {
		return nil, invalid("The request body must be application/json.")
	}
	reply, err := m.serve(e, q)
	if names := q.query.Get("fields"); err == nil && names != "" && names != "*" {
		selected := strings.Split(names, ",")
		for name := range reply {
			if !slices.Contains(selected, name) {
				delete(reply, name)
			}
		}
	}
	return reply, err
}

var fieldList = regexp.MustCompile(`^(\*|[A-Za-z_]+(,[A-Za-z_]+)*)?$`)

func readQuery(r *http.Request, known []string) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, given := range values {
		common := name == "prettyPrint" || name == "fields" || name == "alt" && given[0] == "json"
		if !common && !slices.Contains(known, name) {
			return nil, invalid("Query parameter " + strconv.Quote(clip(name)) + " is not supported by this method of the simulator.")
		}
		if len(given) != 1 {
			return nil, invalid("Query parameter " + name + " must appear once.")
		}
	}
	if !fieldList.MatchString(values.Get("fields")) {
		return nil, invalid("The simulator accepts only the names of top-level members in fields.")
	}
	return values, nil
}

// flag reads a boolean query parameter. The official Python client sends True.
func (q *request) flag(name string) (bool, error) {
	switch strings.ToLower(q.query.Get(name)) {
	case "true":
		return true, nil
	case "", "false":
		return false, nil
	}
	return false, invalid("Invalid value for " + name + ": it must be true or false.")
}

// number reads a query parameter that is not negative.
func (q *request) number(name string, absent int64) (int64, error) {
	text := q.query.Get(name)
	if text == "" {
		return absent, nil
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 0 {
		return 0, invalid("Invalid value for " + name + ".")
	}
	return n, nil
}

// after returns the position in a page token of one list. The reader is the
// owner, so a changed token shows nothing new.
func (q *request) after(list string) (string, error) {
	text := q.query.Get("pageToken")
	if text == "" {
		return "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(text)
	key, same := strings.CutPrefix(string(raw), list+"\n")
	if err != nil || !same || key == "" {
		return "", invalid("Invalid page token for this list.")
	}
	return key, nil
}

func pageToken(list, key string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(list + "\n" + key))
}

// members reads a JSON object. It drops the output-only members, which a
// client may send back, and refuses by name what the simulator does not read.
func members(raw []byte, what, known, outputOnly string) (map[string]json.RawMessage, error) {
	var given map[string]json.RawMessage
	if !jsonwire.ValidUnicode(raw) || jsonwire.Object(raw, &given) != nil {
		return nil, invalid(what + " must be one JSON object without repeated members.")
	}
	for name := range given {
		if slices.Contains(strings.Fields(outputOnly), name) {
			delete(given, name)
		} else if !slices.Contains(strings.Fields(known), name) {
			return nil, invalid(what + "." + clip(name) + " is not supported by the simulator.")
		}
	}
	return given, nil
}

// decode reads one member, if it is given, into target.
func decode(given map[string]json.RawMessage, name string, target any) error {
	raw, ok := given[name]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return invalid("Invalid value for " + name + ".")
	}
	return nil
}

func (e *Engine) transact(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}
