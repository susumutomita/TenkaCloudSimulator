// Package logging stores log entries of the project and finds them again: the
// methods of the Cloud Logging API v2 for entries and logs. The catalog holds
// sinks, exclusions, metrics and buckets, which do nothing to entries here.
package logging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/logging/v2/"

const (
	maxWrite = 10_000_000 // bytes of a request to write, the limit of Cloud Logging
	maxList  = 128 << 10
)

// Source is a service of the simulator that keeps log entries itself.
type Source interface {
	// LogEntries returns the entries that are not older than since, as LogEntry messages.
	LogEntries(ctx context.Context, tx *sql.Tx, since time.Time) ([]json.RawMessage, error)
}

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Number, Owner string
	Subject                func(context.Context) (string, bool)
	Now                    func() time.Time
	Sources                []Source
}

type Engine struct {
	db      *sql.DB
	api     rest.API
	number  string
	sources []Source
	reading budget.Turn // is held by the requests that search entries
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Number == "" {
		return nil, errors.New("Cloud Logging requires a database and the number of the project")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, number: config.Number, sources: config.Sources, reading: make(budget.Turn, 2)}
	e.api = rest.API{Name: "Cloud Logging", Prefix: Prefix, Methods: e.methods(), Unserved: unserved,
		ValidID: func(_, id string) bool { return logID.MatchString(id) },
		Config:  rest.Config{Project: config.Project, Owner: config.Owner, Subject: config.Subject, Now: config.Now}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	_, err := db.Exec(schema)
	return e, err
}

func (e *Engine) methods() map[string]rest.Method {
	return map[string]rest.Method{
		"POST entries:write": {ID: "entries.write", Permission: "logging.logEntries.create", Body: maxWrite, Serve: e.write},
		"POST entries:list":  {ID: "entries.list", Permission: "logging.logEntries.list", Body: maxList, Serve: e.list},
		"GET logs":           {ID: "projects.logs.list", Permission: "logging.logs.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listLogs},
		"DELETE logs/*":      {ID: "projects.logs.delete", Permission: "logging.logs.delete", Serve: e.deleteLog},
	}
}

// Methods lists the served methods.
func Methods() []string {
	api := rest.API{Methods: new(Engine).methods()}
	return api.IDs()
}

var unserved = map[string]string{
	"POST entries:tail": "Live tailing is a stream that Google serves over gRPC. Use entries.list.",
	"POST entries:copy": "The simulator has no log buckets to copy entries from.",
}

var ofProject = regexp.MustCompile(`^projects/[^/]+/logs(/|$)`)

// Owns reports whether a request is about entries or logs. The catalog serves
// the rest of the API under the same prefix.
func Owns(r *http.Request) bool {
	path, ours := strings.CutPrefix(r.URL.EscapedPath(), Prefix)
	return ours && (strings.HasPrefix(path, "entries:") || ofProject.MatchString(path))
}

// ServeHTTP puts the methods for entries, whose path names no project, into the
// only project there is. Their messages name it, and the methods check it there.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if path, entries := strings.CutPrefix(r.URL.Path, Prefix+"entries:"); entries {
		r = r.WithContext(r.Context()) // a copy, whose URL can change
		at := *r.URL
		at.Path, at.RawPath = Prefix+"projects/"+e.api.Config.Project+"/entries:"+path, ""
		r.URL = &at
	}
	e.api.ServeHTTP(w, r)
}

// ours reports whether an ID or a number stands for the project.
func (e *Engine) ours(project string) bool {
	return project == e.api.Config.Project || project == e.number
}

func denied(permission string) error {
	return &rest.Error{Code: http.StatusForbidden, Status: "PERMISSION_DENIED", Message: "Permission " + permission + " denied on the resource: the simulator has only the configured project."}
}
