// Package mediacdn serves the edge cache services, origins and keysets of the
// Network Services API v1, which are the resources of Media CDN, and the
// simulator's own local path to a service.
package mediacdn

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/networkservices/v1/"

const (
	maxBody          = 128 << 10
	maxInvalidations = 10 // per service and minute
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	// Object reads an object of a bucket of the project. It returns ErrNoObject
	// if there is none.
	Object func(ctx context.Context, bucket, name string) (Object, error)
	// Record keeps a finished operation of a location readable through
	// operations.get and operations.list of the API.
	Record func(tx *sql.Tx, name, location string, operation map[string]any) error
}

// Engine serves the API and the local path.
type Engine struct {
	db     *sql.DB
	config Config
	cache  *cache
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Project == "" || config.Owner == "" || config.Subject == nil || config.Object == nil || config.Record == nil {
		return nil, errors.New("Media CDN requires a database, project, owner, authenticated subject, objects and operations")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	_, err := db.Exec(schema)
	return &Engine{db: db, config: config, cache: newCache()}, err
}

func (e *Engine) parent() string { return "projects/" + e.config.Project + "/locations/global" }

// Owns reports whether a provider-relative request is one of Media CDN. The
// rest of the Network Services API belongs to the catalog.
func Owns(r *http.Request) bool {
	path := r.URL.EscapedPath()
	if strings.HasPrefix(path, edgePrefix) {
		return true
	}
	parts := strings.Split(strings.TrimPrefix(path, Prefix), "/")
	return strings.HasPrefix(path, Prefix) && len(parts) > 4 && parts[0] == "projects" && parts[2] == "locations" && strings.HasPrefix(parts[4], "edgeCache")
}

// apiError has the form of a google.rpc.Status.
type apiError struct {
	code            int
	status, message string
}

func (e *apiError) Error() string { return e.message }

func invalid(message string) error { return &apiError{400, "INVALID_ARGUMENT", message} }

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.EscapedPath(), edgePrefix) {
		e.deliver(w, r)
		return
	}
	reply, err := e.handle(w, r)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if err != nil {
		var refusal *apiError
		if !errors.As(err, &refusal) {
			refusal = &apiError{500, "INTERNAL", "The local Media CDN operation did not complete."}
		}
		w.WriteHeader(refusal.code)
		reply = map[string]any{"error": map[string]any{"code": refusal.code, "message": refusal.message, "status": refusal.status}}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// request is an authorized request to a served method.
type request struct {
	ctx   context.Context
	kind  *kind
	id    string // of the resource, unless the method is one of the collection
	query url.Values
	body  []byte
}

// method is a served method of each collection.
type method struct {
	verb, permission string
	query            []string
	body             bool
	serve            func(*Engine, *request) (any, error)
}

// methods holds the served methods by their HTTP method and path.
var methods = map[string]method{
	"POST C":                    {"create", "create", nil, true, (*Engine).create},
	"GET C":                     {"list", "list", []string{"pageSize", "pageToken"}, false, (*Engine).list},
	"GET C/ID":                  {"get", "get", nil, false, (*Engine).get},
	"PATCH C/ID":                {"patch", "update", []string{"updateMask"}, true, (*Engine).patch},
	"DELETE C/ID":               {"delete", "delete", nil, false, (*Engine).delete},
	"POST C/ID:invalidateCache": {"invalidateCache", "invalidateCache", nil, true, (*Engine).invalidateCache},
}

// Methods returns the names of the served methods.
func Methods() []string {
	names := []string{}
	for _, k := range kinds {
		for _, m := range methods {
			if m.verb != "invalidateCache" || k == services {
				names = append(names, "projects.locations."+k.collection+"."+m.verb)
			}
		}
	}
	slices.Sort(names)
	return names
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (any, error) {
	unknown := &apiError{501, "UNIMPLEMENTED", "The simulator does not serve this method of the edge cache resources."}
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), Prefix), "/")
	q, key := &request{ctx: r.Context()}, r.Method+" C"
	for _, k := range kinds {
		if parts[4] == k.collection {
			q.kind = k
		}
	}
	if len(parts) == 6 {
		id, verb, custom := strings.Cut(parts[5], ":")
		key += "/ID"
		if custom {
			key += ":" + verb
		}
		q.id = id
	}
	m, served := methods[key]
	if !served || q.kind == nil || len(parts) > 6 || m.verb == "invalidateCache" && q.kind != services {
		return nil, unknown
	}
	permission := "networkservices." + q.kind.collection + "." + m.permission
	w.Header().Set("X-Simulator-GCP-Permission", permission)
	name := strings.Join(parts, "/")
	// The owner of the configured project holds every permission of it, any
	// other identity none.
	if subject, known := e.config.Subject(r.Context()); !known || subject != e.config.Owner || parts[1] != e.config.Project {
		return nil, &apiError{403, "PERMISSION_DENIED", "Permission '" + permission + "' denied on resource '" + name + "' (or it may not exist)."}
	}
	if parts[3] != "global" {
		return nil, invalid("Media CDN resources are in the location global.")
	}
	var err error
	if m.verb == "create" {
		m.query = []string{strings.TrimSuffix(q.kind.collection, "s") + "Id"}
	}
	if q.query, err = readQuery(r, m.query); err != nil {
		return nil, err
	}
	if q.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody)); err != nil {
		return nil, invalid("The request body is larger than 128 KiB or could not be read.")
	}
	if q.body = bytes.TrimSpace(q.body); len(q.body) > 0 {
		if !m.body {
			return nil, invalid("The request body must be empty.")
		}
		if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
			return nil, invalid("The request body must be application/json.")
		}
	}
	if m.verb == "create" {
		q.id = q.query.Get(m.query[0])
	}
	return m.serve(e, q)
}

func readQuery(r *http.Request, known []string) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, given := range values {
		common := name == "prettyPrint" || name == "alt" && given[0] == "json" || name == "$alt" && strings.HasPrefix(given[0], "json")
		if len(given) != 1 || !common && !slices.Contains(known, name) {
			return nil, invalid("The query parameter " + clip(name) + " is repeated or not one of this method.")
		}
	}
	return values, nil
}

// clip quotes a text of the caller for a message.
func clip(text string) string { return "\"" + text[:min(len(text), 64)] + "\"" }
