// Package cloudfunctions serves the Cloud Run functions of one project through
// the Cloud Functions API v2. A deployed function runs in the embedded Python,
// for the owner of the project and for the events of Eventarc.
package cloudfunctions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/eventarc"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// Paths below the provider. A deployed function is at ServePrefix followed by
// its URL without https://.
const (
	Prefix      = "/cloudfunctions/v2/"
	ServePrefix = "/cloudfunctions/"
)

const functionBody = 64 << 10

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	Environment    string // of the Cloud Storage that has the sources
	// Python is the interpreter of the process. Functions run in the background
	// share of it, which leaves a sandbox to Lambda.
	Python func(context.Context) (*pythonruntime.Runtime, error)
	// Events has the triggers of the functions.
	Events *eventarc.Engine
}

// Engine holds the functions of a project and runs them.
type Engine struct {
	region  regional.Service
	config  Config
	api     rest.API
	waiting atomic.Int32 // the runs that wait or run
	// How long a run waits for the interpreter, and a request for its answer.
	wait, answer time.Duration
}

func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Python == nil || config.Events == nil {
		return nil, errors.New("Cloud Run functions requires a database, an interpreter and the triggers of Eventarc")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	host := rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now}
	e := &Engine{config: config, wait: maxWait, answer: maxAnswer, region: regional.Service{DB: db, Config: host, Name: "cloudfunctions", Metadata: "google.cloud.functions.v2.OperationMetadata"}}
	const functions, one = "locations/*/functions", "locations/*/functions/*"
	upgrade := "The simulator has no 1st gen functions to upgrade."
	e.api = rest.API{Name: "Cloud Functions", Prefix: Prefix, Config: host, ValidID: validID, Unserved: map[string]string{
		"POST " + functions + ":generateUploadUrl":        "The simulator signs no upload URLs. Put the source into a bucket with the Cloud Storage API.",
		"POST " + one + ":generateDownloadUrl":            "The simulator signs no download URLs. The source is in the bucket from which it was deployed.",
		"POST " + one + ":setupFunctionUpgradeConfig":     upgrade,
		"POST " + one + ":redirectFunctionUpgradeTraffic": upgrade,
		"POST " + one + ":rollbackFunctionUpgradeTraffic": upgrade,
		"POST " + one + ":commitFunctionUpgrade":          upgrade,
		"POST " + one + ":commitFunctionUpgradeAsGen2":    upgrade,
		"POST " + one + ":abortFunctionUpgrade":           upgrade,
		"POST " + one + ":detachFunction":                 "The simulator has no Cloud Run service to which a function could be detached.",
	}, Methods: e.region.Methods(map[string]rest.Method{
		"POST " + functions:        {ID: "projects.locations.functions.create", Permission: "cloudfunctions.functions.create", Query: []string{"functionId"}, Body: functionBody, Serve: e.create},
		"GET " + functions:         {ID: "projects.locations.functions.list", Permission: "cloudfunctions.functions.list", Query: []string{"pageSize", "pageToken"}, Serve: e.list},
		"GET " + one:               {ID: "projects.locations.functions.get", Permission: "cloudfunctions.functions.get", Serve: e.get},
		"PATCH " + one:             {ID: "projects.locations.functions.patch", Permission: "cloudfunctions.functions.update", Query: []string{"updateMask"}, Body: functionBody, Serve: e.patch},
		"DELETE " + one:            {ID: "projects.locations.functions.delete", Permission: "cloudfunctions.functions.delete", Serve: e.delete},
		"GET locations/*/runtimes": {ID: "projects.locations.runtimes.list", Permission: "iam.permissions.none", Serve: e.runtimes},
	})}
	delete(e.api.Methods, "GET locations/*") // The API lists locations only.
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	return e, e.region.Prepare(schema)
}

// Handler returns the API or the deployed functions, nil for another path.
func (e *Engine) Handler(path string) http.Handler {
	switch {
	case strings.HasPrefix(path, Prefix):
		return &e.api
	case strings.HasPrefix(path, ServePrefix):
		return http.HandlerFunc(e.serve)
	}
	return nil
}

// Methods lists the served methods.
func (e *Engine) Methods() []string { return e.api.IDs() }

func (e *Engine) runtimes(*rest.Request) (any, error) {
	date := func(year, month, day int) map[string]int {
		return map[string]int{"year": year, "month": month, "day": day}
	}
	return map[string]any{"runtimes": []any{map[string]any{"name": runtimeName, "displayName": "Python 3.12", "stage": "GA", "environment": "GEN_2",
		"deprecationDate": date(2028, 10, 2), "decommissionDate": date(2029, 4, 2)}}}, nil
}

func (e *Engine) report(tx *sql.Tx, location, verb, kind string, target string, message string, response any) (json.RawMessage, error) {
	return e.region.Done(tx, location, regional.Change{Verb: verb, Target: target, Kind: message, Response: response,
		More: map[string]any{"apiVersion": "v2", "operationType": kind}})
}

const functionType = "google.cloud.functions.v2.Function"

func (e *Engine) create(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.Query.Get("functionId")
	if !validID("functions", id) {
		return nil, rest.Invalid("functionId must have 4 to 63 lowercase letters, digits and hyphens. It begins with a letter and does not end with a hyphen.")
	}
	var given function
	if err := q.Decode("Function", unknownMember, &given); err != nil {
		return nil, err
	}
	if given.Name != "" && given.Name != e.name(location, id) {
		return nil, rest.Invalid("The name of the function does not match its parent and functionId.")
	}
	url := "https://" + e.host(location) + "/" + id
	r := record{location: location, id: id, function: function{Name: e.name(location, id), Description: given.Description, Environment: given.Environment, Labels: given.Labels, EventTrigger: given.EventTrigger, URL: url}}
	r.configure(given)
	if err := r.settle(); err != nil {
		return nil, err
	}
	r.ServiceConfig.URI = url
	// What needs no interpreter comes first; save looks again.
	if _, err := e.one(q.Context, location, id); err == nil {
		return nil, rest.Exists("The function %s already exists.", r.Name)
	} else if refused := (*rest.Error)(nil); !errors.As(err, &refused) {
		return nil, err
	}
	if err := e.deploy(q.Context, &r, true); err != nil {
		return nil, err
	}
	r.CreateTime = rest.Stamp(q.Now)
	r.UpdateTime = r.CreateTime
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		if err = e.bind(tx, &r); err == nil {
			err = e.save(tx, &r, nil)
		}
		if err == nil {
			reply, err = e.report(tx, location, "create", "CREATE_FUNCTION", r.Name, functionType, r.function)
		}
		return err
	})
	return reply, err
}

// configure takes the settings of given without what the service sets itself.
func (r *record) configure(given function) {
	resolved, revision, uri := r.BuildConfig.SourceProvenance, r.ServiceConfig.Revision, r.ServiceConfig.URI
	r.BuildConfig, r.ServiceConfig = given.BuildConfig, given.ServiceConfig
	r.BuildConfig.SourceProvenance, r.ServiceConfig.Revision, r.ServiceConfig.URI = resolved, revision, uri
}

func (e *Engine) patch(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var given function
	if err := q.Decode("Function", unknownMember, &given); err != nil {
		return nil, err
	}
	before, err := e.one(q.Context, location, id)
	if err != nil {
		return nil, err
	}
	mask := q.Query.Get("updateMask")
	if mask == "" {
		mask = strings.Join(fields, ",")
	}
	var merged function
	if err := rest.Merge(mask, fields, before.function, given, &merged); err != nil {
		return nil, err
	}
	r := before
	r.Description, r.Labels, r.EventTrigger = merged.Description, merged.Labels, merged.EventTrigger
	r.configure(merged)
	if err := r.settle(); err != nil {
		return nil, err
	}
	if r.receives() {
		r.EventTrigger.Trigger, r.EventTrigger.TriggerRegion = before.EventTrigger.Trigger, cmp.Or(r.EventTrigger.TriggerRegion, location)
	}
	// The same trigger stays, with the events that wait.
	build, events := strings.Contains(mask, "build"), !reflect.DeepEqual(r.EventTrigger, before.EventTrigger)
	if build || events || strings.Contains(mask, "service") {
		// A source without a generation is the object as it is now.
		if err := e.deploy(q.Context, &r, build); err != nil {
			return nil, err
		}
	}
	r.UpdateTime = rest.Stamp(q.Now)
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		if events {
			err = e.bind(tx, &r)
		}
		if err == nil {
			err = e.save(tx, &r, &before)
		}
		if err == nil {
			reply, err = e.report(tx, location, "update", "UPDATE_FUNCTION", r.Name, functionType, r.function)
		}
		return err
	})
	return reply, err
}

func (e *Engine) delete(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		r, err := e.find(tx, location, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM gcp_cloudfunctions_functions WHERE project=? AND location=? AND id=?", e.config.Project, location, id); err != nil {
			return err
		}
		if err := e.config.Events.Unbind(tx, location, id); err != nil {
			return err
		}
		reply, err = e.report(tx, location, "delete", "DELETE_FUNCTION", r.Name, "google.protobuf.Empty", struct{}{})
		return err
	})
	return reply, err
}

func (e *Engine) get(q *rest.Request) (any, error) {
	r, err := e.one(q.Context, q.IDs[0], q.IDs[1])
	return r.function, err
}

func (e *Engine) list(q *rest.Request) (any, error) {
	all := []function{}
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		found, err := e.load(tx, q.IDs[0], "NULL", "1 ORDER BY id")
		for _, r := range found {
			all = append(all, r.function)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "functions", maxFunctions, all, func(f function) string { return f.Name })
}
