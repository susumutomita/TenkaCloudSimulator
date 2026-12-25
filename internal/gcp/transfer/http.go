// Package transfer copies objects between Cloud Storage buckets of the
// simulator: transfer jobs and operations of the Storage Transfer API v1. A
// worker runs the operations, one at a time and one object after the other.
package transfer

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/storagetransfer/v1/"

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Environment, Project, Owner string // Environment is that of Cloud Storage
	Subject                     func(context.Context) (string, bool)
	Now                         func() time.Time
}

type Engine struct {
	db          *sql.DB
	api         rest.API
	environment string
	wake        chan struct{}
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Environment == "" {
		return nil, errors.New("Storage Transfer requires a database and the environment of Cloud Storage")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, environment: config.Environment, wake: make(chan struct{}, 1)}
	e.api = rest.API{Name: "Storage Transfer", Prefix: Prefix, Methods: e.methods(), Unserved: unserved,
		ValidID: func(_, id string) bool { return validID.MatchString(id) },
		Config:  rest.Config{Project: config.Project, Owner: config.Owner, Subject: config.Subject, Now: config.Now}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	_, err := db.Exec(schema)
	return e, err
}

var validID = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,160}$`)

const maxBody = 1 << 20

func (e *Engine) methods() map[string]rest.Method {
	list := []string{"filter", "pageSize", "pageToken"}
	return map[string]rest.Method{
		"POST transferJobs":                {ID: "transferJobs.create", Permission: "storagetransfer.jobs.create", Body: maxBody, Serve: e.createJob},
		"GET transferJobs":                 {ID: "transferJobs.list", Permission: "storagetransfer.jobs.list", Query: list, Serve: e.listJobs},
		"GET transferJobs/*":               {ID: "transferJobs.get", Permission: "storagetransfer.jobs.get", Query: []string{"projectId"}, Serve: e.getJob},
		"PATCH transferJobs/*":             {ID: "transferJobs.patch", Permission: "storagetransfer.jobs.update", Body: maxBody, Serve: e.patchJob},
		"DELETE transferJobs/*":            {ID: "transferJobs.delete", Permission: "storagetransfer.jobs.delete", Query: []string{"projectId"}, Serve: e.deleteJob},
		"POST transferJobs/*:run":          {ID: "transferJobs.run", Permission: "storagetransfer.jobs.run", Body: 4 << 10, Serve: e.runJob},
		"GET transferOperations":           {ID: "transferOperations.list", Permission: "storagetransfer.operations.list", Query: list, Serve: e.listOperations},
		"GET transferOperations/*":         {ID: "transferOperations.get", Permission: "storagetransfer.operations.get", Serve: e.getOperation},
		"POST transferOperations/*:pause":  {ID: "transferOperations.pause", Permission: "storagetransfer.operations.pause", Body: 4 << 10, Serve: e.pause},
		"POST transferOperations/*:resume": {ID: "transferOperations.resume", Permission: "storagetransfer.operations.resume", Body: 4 << 10, Serve: e.resume},
		"POST transferOperations/*:cancel": {ID: "transferOperations.cancel", Permission: "storagetransfer.operations.cancel", Body: 4 << 10, Serve: e.cancel},
	}
}

// Methods lists the served methods.
func Methods() []string {
	api := rest.API{Methods: new(Engine).methods()}
	return api.IDs()
}

var unserved = map[string]string{
	"GET googleServiceAccounts/*": "The simulator has no service accounts. Its transfers reach every bucket of the local project.",
	"GET agentPools":              noAgents,
	"POST agentPools":             noAgents,
}

const noAgents = "The simulator has no agents, and so no transfers from or to file systems."

// ServeHTTP puts the methods, whose paths name no project, into the only
// project there is. The project that a request names is checked by mine.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if path, ours := strings.CutPrefix(r.URL.EscapedPath(), Prefix); ours && !strings.HasPrefix(path, "projects/") {
		r = r.WithContext(r.Context()) // a copy, whose URL can change
		at := *r.URL
		in := Prefix + "projects/" + e.api.Config.Project + "/"
		at.Path, at.RawPath = in+strings.TrimPrefix(at.Path, Prefix), in+path
		r.URL = &at
	}
	e.api.ServeHTTP(w, r)
}

// mine checks the project that a request names.
func (e *Engine) mine(project string) error {
	switch project {
	case e.api.Config.Project:
		return nil
	case "":
		return rest.Invalid("projectId is missing.")
	}
	return &rest.Error{Code: http.StatusForbidden, Status: "PERMISSION_DENIED", Message: "The simulator has only the configured project, " + e.api.Config.Project + "."}
}

// inside runs work in a SQLite transaction.
func (e *Engine) inside(ctx context.Context, work func(*sql.Tx) error) error {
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

// poke lets the worker look at the jobs and operations again.
func (e *Engine) poke() {
	select {
	case e.wake <- struct{}{}:
	default: // it is already going to
	}
}
