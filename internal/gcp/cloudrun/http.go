// Package cloudrun serves the Cloud Run Admin API v2 for the services and jobs
// whose containers run a Python program, and the services themselves. There is
// no container runtime: every request and every task runs its program from the
// start in the contained interpreter.
package cloudrun

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/container"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	// Prefix is the provider-relative path of the API.
	Prefix = "/run/v2/"
	// ServePrefix begins the path of a service: the rest is its URL without https://.
	ServePrefix = "/run.app/"
)

// The bodies have room for texts that JSON writes with six bytes for one.
const (
	maxServiceBody = 512 << 10
	maxJobBody     = 512 << 10
	maxSmallBody   = 256 << 10
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, ProjectNumber, Owner, Environment string
	Locations                                  []string
	Subject                                    func(context.Context) (string, bool)
	Now                                        func() time.Time
	// Python waits for the contained interpreter that runs the programs.
	Python func(context.Context) (container.Runner, error)
}

// Engine serves the API and the services. Run, called once, runs the jobs.
type Engine struct {
	config  Config
	region  *regional.Service
	api     *rest.API
	waiting atomic.Int32 // requests that run or wait for their turn
	wait    time.Duration
	answer  time.Duration
	wake    chan struct{}
	current atomic.Pointer[currentRun]
}

const schema = `CREATE TABLE IF NOT EXISTS gcp_run_sources(project TEXT NOT NULL, digest TEXT NOT NULL, archive BLOB NOT NULL, PRIMARY KEY(project, digest));
CREATE TABLE IF NOT EXISTS gcp_run_services(project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(project, location, id));
CREATE TABLE IF NOT EXISTS gcp_run_revisions(seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, service TEXT NOT NULL,
 id TEXT NOT NULL, ready INTEGER NOT NULL, source TEXT NOT NULL, body TEXT NOT NULL, UNIQUE(project, location, service, id));
CREATE TABLE IF NOT EXISTS gcp_run_jobs(project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(project, location, id));
CREATE TABLE IF NOT EXISTS gcp_run_executions(seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, job TEXT NOT NULL,
 id TEXT NOT NULL, state TEXT NOT NULL, operation TEXT NOT NULL, body TEXT NOT NULL, UNIQUE(project, location, job, id));
CREATE TABLE IF NOT EXISTS gcp_run_tasks(execution INTEGER NOT NULL REFERENCES gcp_run_executions(seq) ON DELETE CASCADE, task INTEGER NOT NULL,
 state TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(execution, task));`

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Python == nil || config.ProjectNumber == "" || config.Environment == "" {
		return nil, errors.New("Cloud Run requires a database, project number, environment and interpreter")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	common := rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now}
	e := &Engine{config: config, region: &regional.Service{DB: db, Config: common, Name: "run", Metadata: serviceKind}, wait: maxWait, answer: maxAnswer, wake: make(chan struct{}, 1)}
	noInstances := "The simulator starts an instance for every request and every task, and serves neither instances nor worker pools."
	noExport := "The simulator has no container images to export."
	e.api = &rest.API{Name: "Cloud Run", Prefix: Prefix, Config: common, ValidID: validID, Methods: e.region.PendingMethods(map[string]rest.Method{
		"POST locations/*/services":                   {ID: "projects.locations.services.create", Permission: "run.services.create", Query: []string{"serviceId"}, Body: maxServiceBody, Serve: e.createService},
		"GET locations/*/services":                    {ID: "projects.locations.services.list", Permission: "run.services.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listServices},
		"GET locations/*/services/*":                  {ID: "projects.locations.services.get", Permission: "run.services.get", Serve: e.getService},
		"PATCH locations/*/services/*":                {ID: "projects.locations.services.patch", Permission: "run.services.update", Query: []string{"updateMask", "allowMissing", "forceNewRevision"}, Body: maxServiceBody, Serve: e.patchService},
		"DELETE locations/*/services/*":               {ID: "projects.locations.services.delete", Permission: "run.services.delete", Query: []string{"etag"}, Serve: e.deleteService},
		"GET locations/*/services/*/revisions":        {ID: "projects.locations.services.revisions.list", Permission: "run.revisions.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listRevisions},
		"GET locations/*/services/*/revisions/*":      {ID: "projects.locations.services.revisions.get", Permission: "run.revisions.get", Serve: e.getRevision},
		"DELETE locations/*/services/*/revisions/*":   {ID: "projects.locations.services.revisions.delete", Permission: "run.revisions.delete", Query: []string{"etag"}, Serve: e.deleteRevision},
		"POST locations/*/jobs":                       {ID: "projects.locations.jobs.create", Permission: "run.jobs.create", Query: []string{"jobId"}, Body: maxJobBody, Serve: e.createJob},
		"GET locations/*/jobs":                        {ID: "projects.locations.jobs.list", Permission: "run.jobs.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listJobs},
		"GET locations/*/jobs/*":                      {ID: "projects.locations.jobs.get", Permission: "run.jobs.get", Serve: e.getJob},
		"PATCH locations/*/jobs/*":                    {ID: "projects.locations.jobs.patch", Permission: "run.jobs.update", Query: []string{"allowMissing"}, Body: maxJobBody, Serve: e.patchJob},
		"DELETE locations/*/jobs/*":                   {ID: "projects.locations.jobs.delete", Permission: "run.jobs.delete", Query: []string{"etag"}, Serve: e.deleteJob},
		"POST locations/*/jobs/*:run":                 {ID: "projects.locations.jobs.run", Permission: "run.jobs.run", Body: maxSmallBody, Serve: e.runJob},
		"GET locations/*/jobs/*/executions":           {ID: "projects.locations.jobs.executions.list", Permission: "run.executions.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listExecutions},
		"GET locations/*/jobs/*/executions/*":         {ID: "projects.locations.jobs.executions.get", Permission: "run.executions.get", Serve: e.getExecution},
		"POST locations/*/jobs/*/executions/*:cancel": {ID: "projects.locations.jobs.executions.cancel", Permission: "run.executions.cancel", Body: 1 << 10, Serve: e.cancelExecution},
		"DELETE locations/*/jobs/*/executions/*":      {ID: "projects.locations.jobs.executions.delete", Permission: "run.executions.delete", Query: []string{"etag"}, Serve: e.deleteExecution},
		"GET locations/*/jobs/*/executions/*/tasks":   {ID: "projects.locations.jobs.executions.tasks.list", Permission: "run.tasks.list", Query: []string{"pageSize", "pageToken"}, Serve: e.listTasks},
		"GET locations/*/jobs/*/executions/*/tasks/*": {ID: "projects.locations.jobs.executions.tasks.get", Permission: "run.tasks.get", Serve: e.getTask},
	}), Unserved: map[string]string{
		"POST locations/*/instances": noInstances, "GET locations/*/instances": noInstances, "GET locations/*/instances/*": noInstances,
		"POST locations/*/workerPools": noInstances, "GET locations/*/workerPools": noInstances, "GET locations/*/workerPools/*": noInstances,
		"POST locations/*/builds:submit":        "The simulator builds no container images.",
		"POST locations/*:uploadSource":         "Upload the archive to a bucket of Cloud Storage and name it in sourceCode.cloudStorageSource.",
		"GET locations/*:exportProjectMetadata": noExport,
	}}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	if err := e.region.Prepare(schema); err != nil {
		return nil, err
	}
	return e, e.region.PreparePending()
}

// Methods lists the served methods.
func (e *Engine) Methods() []string { return e.api.IDs() }

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, ServePrefix) {
		e.serve(w, r)
		return
	}
	e.api.ServeHTTP(w, r)
}
