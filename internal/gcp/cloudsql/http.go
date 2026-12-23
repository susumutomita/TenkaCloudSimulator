package cloudsql

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/sqladmin/v1/"

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Regions        []string // the first one is the default
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	// Network reports whether the VPC network projects/P/global/networks/N exists.
	Network func(*sql.Tx, string) (bool, error)
}

// Engine serves the API.
type Engine struct {
	db     *sql.DB
	config Config
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Project == "" || config.Owner == "" || len(config.Regions) == 0 || config.Subject == nil || config.Network == nil {
		return nil, errors.New("Cloud SQL requires a database, project, owner, regions, authenticated subject and networks")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	_, err := db.Exec(schema)
	return &Engine{db: db, config: config}, err
}

// apiError has the form of the errors of this API, with a reason and no status.
type apiError struct {
	code            int
	reason, message string
}

func (e *apiError) Error() string { return e.message }

func invalid(message string) error   { return &apiError{400, "invalid", message} }
func exhausted(message string) error { return &apiError{429, "quotaExceeded", message} }

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := e.handle(w, r)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		var refusal *apiError
		if !errors.As(err, &refusal) {
			refusal = &apiError{500, "internalError", "The local Cloud SQL operation did not complete."}
		}
		w.WriteHeader(refusal.code)
		reply = map[string]any{"error": map[string]any{"code": refusal.code, "message": refusal.message,
			"errors": []any{map[string]any{"domain": "global", "reason": refusal.reason, "message": refusal.message}}}}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// request is an authorized request to a served method.
type request struct {
	ctx   context.Context
	ids   []string // the IDs in the path after the project
	query url.Values
	body  []byte
}

// method is a served method. docs/gcp-cloudsql.md says where Google
// names its permission; without one, every identity can call it.
type method struct {
	name, permission string
	query            []string // the query parameters it reads
	body             bool
	serve            func(*Engine, *request) (any, error)
}

var paging = []string{"maxResults", "pageToken"}

// methods holds the served methods by their HTTP method and path.
var methods = map[string]method{
	"GET flags":                                  {"flags.list", "", []string{"databaseVersion"}, false, (*Engine).listFlags},
	"GET projects/*/tiers":                       {"tiers.list", "", nil, false, (*Engine).listTiers},
	"POST projects/*/instances":                  {"instances.insert", "cloudsql.instances.create", nil, true, (*Engine).insertInstance},
	"GET projects/*/instances":                   {"instances.list", "cloudsql.instances.list", paging, false, (*Engine).listInstances},
	"GET projects/*/instances/*":                 {"instances.get", "cloudsql.instances.get", nil, false, (*Engine).getInstance},
	"PATCH projects/*/instances/*":               {"instances.patch", "cloudsql.instances.get, cloudsql.instances.update", nil, true, (*Engine).patchInstance},
	"DELETE projects/*/instances/*":              {"instances.delete", "cloudsql.instances.delete", nil, false, (*Engine).deleteInstance},
	"POST projects/*/instances/*/databases":      {"databases.insert", "cloudsql.databases.create", nil, true, databases.insert},
	"GET projects/*/instances/*/databases":       {"databases.list", "cloudsql.databases.list", nil, false, databases.listAll},
	"GET projects/*/instances/*/databases/*":     {"databases.get", "cloudsql.databases.get", nil, false, databases.get},
	"DELETE projects/*/instances/*/databases/*":  {"databases.delete", "cloudsql.databases.delete", nil, false, databases.delete},
	"POST projects/*/instances/*/users":          {"users.insert", "cloudsql.users.create", nil, true, users.insert},
	"GET projects/*/instances/*/users":           {"users.list", "cloudsql.users.list", nil, false, users.listAll},
	"GET projects/*/instances/*/users/*":         {"users.get", "cloudsql.users.get", []string{"host"}, false, users.get},
	"DELETE projects/*/instances/*/users":        {"users.delete", "cloudsql.users.delete", []string{"name", "host"}, false, users.delete},
	"POST projects/*/instances/*/backupRuns":     {"backupRuns.insert", "cloudsql.backupRuns.create", nil, true, backups.insert},
	"GET projects/*/instances/*/backupRuns":      {"backupRuns.list", "cloudsql.backupRuns.list", paging, false, backups.listAll},
	"GET projects/*/instances/*/backupRuns/*":    {"backupRuns.get", "cloudsql.backupRuns.get", nil, false, backups.get},
	"DELETE projects/*/instances/*/backupRuns/*": {"backupRuns.delete", "cloudsql.backupRuns.delete", nil, false, backups.delete},
	"GET projects/*/operations":                  {"operations.list", "cloudsql.instances.list", append([]string{"instance"}, paging...), false, (*Engine).listOperations},
	"GET projects/*/operations/*":                {"operations.get", "cloudsql.instances.get", nil, false, (*Engine).getOperation},
}

// Methods returns the names of the served methods of sqladmin.v1.
func Methods() []string {
	names := []string{}
	for m := range maps.Values(methods) {
		names = append(names, m.name)
	}
	slices.Sort(names)
	return names
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (any, error) {
	unknown := &apiError{501, "notImplemented", "The simulator does not serve this Cloud SQL Admin API method."}
	q := &request{ctx: r.Context()}
	key := r.Method + " "
	for i, part := range strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), Prefix), "/") {
		if i > 0 {
			key += "/"
		}
		if i%2 == 0 {
			key += part
			continue
		}
		id, err := url.PathUnescape(part)
		if err != nil {
			return nil, unknown
		}
		key, q.ids = key+"*", append(q.ids, id)
	}
	m, served := methods[key]
	if !served {
		return nil, unknown
	}
	w.Header().Set("X-Simulator-GCP-Permission", m.permission)
	// The owner of the configured project holds every permission of it, any
	// other identity none.
	subject, known := e.config.Subject(r.Context())
	foreign := len(q.ids) > 0 && q.ids[0] != e.config.Project
	if !known || foreign || m.permission != "" && subject != e.config.Owner {
		return nil, &apiError{403, "notAuthorized", "The client is not authorized to make this request. It needs " + cmp.Or(m.permission, "access") + " on the project. Only the owner of the local project has its permissions."}
	}
	if len(q.ids) > 0 {
		q.ids = q.ids[1:]
	}
	var err error
	if q.query, err = readQuery(r, m.query); err != nil {
		return nil, err
	}
	if q.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody)); err != nil {
		return nil, invalid("The request body is larger than 64 KiB or could not be read.")
	}
	if q.body = bytes.TrimSpace(q.body); len(q.body) > 0 {
		if !m.body {
			return nil, invalid("The request body must be empty.")
		}
		if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
			return nil, invalid("The request body must be application/json.")
		}
	}
	return m.serve(e, q)
}

func readQuery(r *http.Request, known []string) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, given := range values {
		common := name == "prettyPrint" || name == "alt" && given[0] == "json"
		if len(given) != 1 || !common && !slices.Contains(known, name) {
			return nil, invalid("Query parameter " + strconv.Quote(name) + " is repeated or not supported by this method of the simulator.")
		}
	}
	return values, nil
}
