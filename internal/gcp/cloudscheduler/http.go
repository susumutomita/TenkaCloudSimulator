// Package cloudscheduler serves a bounded native subset of the Cloud Scheduler
// v1 API. A job really publishes to a topic of the simulated Pub/Sub or sends
// a request to the App Engine application of the project, at the times of its
// schedule.
package cloudscheduler

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/appengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/cloudscheduler/v1/"

const (
	maxJobs        = 100
	maxJobBody     = 160 << 10
	maxDescription = 500 // characters, documented
	maxPage        = 500 // documented
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	// Route and Send are those of the App Engine application of the project.
	Route func(context.Context, *appengine.Routing) (region string, full appengine.Routing, err error)
	Send  func(ctx context.Context, target *appengine.Target, marks [][2]string) (appengine.Outcome, error)
	// CheckMessage and Publish are those of its Pub/Sub.
	CheckMessage func(topic string, data []byte, attributes map[string]string) error
	Publish      func(ctx context.Context, topic string, data []byte, attributes map[string]string) (string, error)
}

// Engine serves the API and, in Run, runs the jobs.
type Engine struct {
	db     *sql.DB
	config Config
	api    rest.API
	wake   [kinds]chan struct{}
}

// The times are in milliseconds. next is the next time of the schedule and due
// that of the next attempt. started is 0 between executions, and a paused job
// has one only when a caller asked for it. attempt counts all changes of the plan, so that the end of an older attempt does not undo
// a newer one.
const schema = `
CREATE TABLE IF NOT EXISTS gcp_cloudscheduler_jobs(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, kind INTEGER NOT NULL DEFAULT 0, spec TEXT NOT NULL, updated INTEGER NOT NULL,
 paused INTEGER NOT NULL DEFAULT 0, forced INTEGER NOT NULL DEFAULT 0, next INTEGER NOT NULL, due INTEGER NOT NULL, planned INTEGER NOT NULL DEFAULT 0, started INTEGER NOT NULL DEFAULT 0,
 attempt INTEGER NOT NULL DEFAULT 0, tries INTEGER NOT NULL DEFAULT 0, retries INTEGER NOT NULL DEFAULT 0, last INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT '',
 UNIQUE(project, location, id));`

var jobID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,500}$`)

func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, config: config}
	for kind := range e.wake {
		e.wake[kind] = make(chan struct{}, 1)
	}
	paging := []string{"pageSize", "pageToken"}
	e.api = rest.API{Name: "Cloud Scheduler", Prefix: Prefix, ValidID: func(_, id string) bool { return jobID.MatchString(id) },
		Config: rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now},
		Methods: map[string]rest.Method{
			"GET locations":                  {ID: "projects.locations.list", Permission: "cloudscheduler.locations.list", Query: paging, Serve: e.listLocations},
			"GET locations/*":                {ID: "projects.locations.get", Permission: "cloudscheduler.locations.get", Serve: e.getLocation},
			"POST locations/*/jobs":          {ID: "projects.locations.jobs.create", Permission: "cloudscheduler.jobs.create", Body: maxJobBody, Serve: e.createJob},
			"GET locations/*/jobs":           {ID: "projects.locations.jobs.list", Permission: "cloudscheduler.jobs.list", Query: paging, Serve: e.listJobs},
			"GET locations/*/jobs/*":         {ID: "projects.locations.jobs.get", Permission: "cloudscheduler.jobs.get", Serve: e.getJob},
			"PATCH locations/*/jobs/*":       {ID: "projects.locations.jobs.patch", Permission: "cloudscheduler.jobs.update", Query: []string{"updateMask"}, Body: maxJobBody, Serve: e.patchJob},
			"DELETE locations/*/jobs/*":      {ID: "projects.locations.jobs.delete", Permission: "cloudscheduler.jobs.delete", Serve: e.deleteJob},
			"POST locations/*/jobs/*:pause":  {ID: "projects.locations.jobs.pause", Permission: "cloudscheduler.jobs.pause", Body: maxJobBody, Serve: e.pauseJob},
			"POST locations/*/jobs/*:resume": {ID: "projects.locations.jobs.resume", Permission: "cloudscheduler.jobs.enable", Body: maxJobBody, Serve: e.resumeJob},
			"POST locations/*/jobs/*:run":    {ID: "projects.locations.jobs.run", Permission: "cloudscheduler.jobs.run", Body: maxJobBody, Serve: e.runJob},
		},
		Unserved: map[string]string{
			"GET locations/*/cmekConfig": noKey, "PATCH locations/*/cmekConfig": noKey,
			"GET locations/*/operations": noOperation, "GET locations/*/operations/*": noOperation, "DELETE locations/*/operations/*": noOperation, "POST locations/*/operations/*:cancel": noOperation,
		}}
	if db == nil || config.Route == nil || config.Send == nil || config.CheckMessage == nil || config.Publish == nil {
		return nil, errors.New("Cloud Scheduler requires a database, an App Engine application and Pub/Sub")
	}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	_, err := db.Exec(schema)
	return e, err
}

const (
	noKey       = "The simulator does not encrypt jobs with a key of Cloud KMS."
	noOperation = "No served method of Cloud Scheduler starts a long-running operation."
)

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) { e.api.ServeHTTP(w, r) }

// Methods lists the served methods of cloudscheduler.v1.
func (e *Engine) Methods() []string { return e.api.IDs() }

func (e *Engine) listLocations(q *rest.Request) (any, error) {
	all := []map[string]any{}
	for _, id := range slices.Sorted(slices.Values(e.config.Locations)) {
		all = append(all, e.location(id))
	}
	return rest.List(q, "locations", maxPage, all, func(l map[string]any) string { return l["locationId"].(string) })
}

func (e *Engine) getLocation(q *rest.Request) (any, error) { return e.location(q.IDs[0]), nil }

func (e *Engine) location(id string) map[string]any {
	return map[string]any{"name": "projects/" + e.config.Project + "/locations/" + id, "locationId": id, "labels": map[string]string{"cloud.googleapis.com/region": id}}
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

// notify makes Run look for jobs again.
func (e *Engine) notify() {
	for _, wake := range e.wake {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}
