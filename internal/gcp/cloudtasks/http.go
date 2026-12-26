// Package cloudtasks serves a bounded native subset of the Cloud Tasks v2 API.
// A queue keeps its tasks and really sends each to the App Engine application
// of the project, again and again until a reply is a success or the retries of
// the queue end.
package cloudtasks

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
const Prefix = "/cloudtasks/v2/"

// Documented limits: https://docs.cloud.google.com/tasks/docs/quotas
const (
	maxRate       = 500
	maxConcurrent = 5000
	maxAhead      = 30 * 24 * time.Hour // of the time of a task
	maxAge        = 31 * 24 * time.Hour // of a task
)

// Local bounds. Those of a queue keep one full queue from taking all the room.
const (
	maxTaskBody  = 160 << 10 // the largest body of a task in base64 with its headers
	maxQueueBody = 16 << 10
	maxQueues    = 50
	queueTasks   = 1000
	queueBytes   = 8 << 20
	storedTasks  = 5000
	storedBytes  = 32 << 20
	maxPage      = 100

	nameWindow = time.Hour // in which the name of an ended task is not free
	maxNames   = 1000      // of ended tasks of a queue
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
}

// Engine serves the API and, in Run, sends the tasks.
type Engine struct {
	db     *sql.DB
	config Config
	api    rest.API
	wake   chan struct{}
}

// forced is 1 when a caller asked to run a task, and 2 while that attempt is
// under way: one that a stop interrupts is made again.
const schema = `
CREATE TABLE IF NOT EXISTS gcp_cloudtasks_queues(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL,
 paused INTEGER NOT NULL DEFAULT 0, purged INTEGER NOT NULL DEFAULT 0, tokens REAL NOT NULL, refilled INTEGER NOT NULL, served INTEGER NOT NULL DEFAULT 0, UNIQUE(project, location, id));
CREATE TABLE IF NOT EXISTS gcp_cloudtasks_tasks(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, queue INTEGER NOT NULL REFERENCES gcp_cloudtasks_queues(seq) ON DELETE CASCADE, id TEXT NOT NULL, named INTEGER NOT NULL,
 bytes INTEGER NOT NULL, created INTEGER NOT NULL, due INTEGER NOT NULL, forced INTEGER NOT NULL DEFAULT 0,
 dispatches INTEGER NOT NULL DEFAULT 0, responses INTEGER NOT NULL DEFAULT 0, first INTEGER NOT NULL DEFAULT 0, previous INTEGER NOT NULL DEFAULT 0, last TEXT NOT NULL DEFAULT '{}',
 spec TEXT NOT NULL, body BLOB NOT NULL, UNIQUE(queue, id));
CREATE INDEX IF NOT EXISTS gcp_cloudtasks_tasks_due ON gcp_cloudtasks_tasks(queue, due);
CREATE INDEX IF NOT EXISTS gcp_cloudtasks_tasks_room ON gcp_cloudtasks_tasks(queue, bytes);
CREATE INDEX IF NOT EXISTS gcp_cloudtasks_tasks_created ON gcp_cloudtasks_tasks(created);
CREATE INDEX IF NOT EXISTS gcp_cloudtasks_tasks_forced ON gcp_cloudtasks_tasks(queue, due) WHERE forced>0;
CREATE TABLE IF NOT EXISTS gcp_cloudtasks_names(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, queue INTEGER NOT NULL REFERENCES gcp_cloudtasks_queues(seq) ON DELETE CASCADE, id TEXT NOT NULL, ended INTEGER NOT NULL,
 UNIQUE(queue, id));
CREATE INDEX IF NOT EXISTS gcp_cloudtasks_names_order ON gcp_cloudtasks_names(queue, seq);`

var (
	queueID = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}$`)
	taskID  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,500}$`)
)

func validID(collection, id string) bool {
	if collection == "tasks" {
		return taskID.MatchString(id)
	}
	return queueID.MatchString(id)
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	e := &Engine{db: db, config: config, wake: make(chan struct{}, 1)}
	paging, view := []string{"pageSize", "pageToken"}, "responseView"
	e.api = rest.API{Name: "Cloud Tasks", Prefix: Prefix, ValidID: validID,
		Config: rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now},
		Methods: map[string]rest.Method{
			"GET locations":                         {ID: "projects.locations.list", Permission: "cloudtasks.locations.list", Query: paging, Serve: e.listLocations},
			"GET locations/*":                       {ID: "projects.locations.get", Permission: "cloudtasks.locations.get", Serve: e.getLocation},
			"POST locations/*/queues":               {ID: "projects.locations.queues.create", Permission: "cloudtasks.queues.create", Body: maxQueueBody, Serve: e.createQueue},
			"GET locations/*/queues":                {ID: "projects.locations.queues.list", Permission: "cloudtasks.queues.list", Query: paging, Serve: e.listQueues},
			"GET locations/*/queues/*":              {ID: "projects.locations.queues.get", Permission: "cloudtasks.queues.get", Serve: e.getQueue},
			"PATCH locations/*/queues/*":            {ID: "projects.locations.queues.patch", Permission: "cloudtasks.queues.update", Query: []string{"updateMask"}, Body: maxQueueBody, Serve: e.patchQueue},
			"DELETE locations/*/queues/*":           {ID: "projects.locations.queues.delete", Permission: "cloudtasks.queues.delete", Serve: e.deleteQueue},
			"POST locations/*/queues/*:pause":       {ID: "projects.locations.queues.pause", Permission: "cloudtasks.queues.pause", Body: maxQueueBody, Serve: e.pauseQueue},
			"POST locations/*/queues/*:resume":      {ID: "projects.locations.queues.resume", Permission: "cloudtasks.queues.resume", Body: maxQueueBody, Serve: e.resumeQueue},
			"POST locations/*/queues/*:purge":       {ID: "projects.locations.queues.purge", Permission: "cloudtasks.queues.purge", Body: maxQueueBody, Serve: e.purgeQueue},
			"POST locations/*/queues/*/tasks":       {ID: "projects.locations.queues.tasks.create", Permission: "cloudtasks.tasks.create", Body: maxTaskBody, Serve: e.createTask},
			"GET locations/*/queues/*/tasks":        {ID: "projects.locations.queues.tasks.list", Permission: "cloudtasks.tasks.list", Query: append([]string{view}, paging...), Serve: e.listTasks},
			"GET locations/*/queues/*/tasks/*":      {ID: "projects.locations.queues.tasks.get", Permission: "cloudtasks.tasks.get", Query: []string{view}, Serve: e.getTask},
			"DELETE locations/*/queues/*/tasks/*":   {ID: "projects.locations.queues.tasks.delete", Permission: "cloudtasks.tasks.delete", Serve: e.deleteTask},
			"POST locations/*/queues/*/tasks/*:run": {ID: "projects.locations.queues.tasks.run", Permission: "cloudtasks.tasks.run", Body: maxQueueBody, Serve: e.runTask},
		},
		Unserved: map[string]string{
			"POST locations/*/queues/*/tasks:buffer": noHTTP, "POST locations/*/queues/*/tasks/*:buffer": noHTTP,
			"GET locations/*/cmekConfig": noKey, "PATCH locations/*/cmekConfig": noKey,
		}}
	if db == nil || config.Route == nil || config.Send == nil {
		return nil, errors.New("Cloud Tasks requires a database and an App Engine application to send to")
	}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	_, err := db.Exec(schema)
	return e, err
}

const (
	noHTTP = "The simulator sends tasks only to the App Engine application of the project, not to an HTTP target."
	noKey  = "The simulator does not encrypt tasks with a key of Cloud KMS."
)

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) { e.api.ServeHTTP(w, r) }

// Methods lists the served methods of cloudtasks.v2.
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

// notify makes Run look for a task again.
func (e *Engine) notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}
