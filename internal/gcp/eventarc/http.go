// Package eventarc serves the triggers of Eventarc Standard for one project. It
// delivers the changes of the local Cloud Storage to local workflows and functions.
package eventarc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the path of the API below the provider.
const Prefix = "/eventarc/v1/"

const triggerBody = 32 << 10

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	Environment    string // of the Cloud Storage that has the buckets
	// Exists reports whether the project has a workflow.
	Exists func(tx *sql.Tx, location, workflow string) (bool, error)
	// Start starts a workflow with an event in tx. Started follows the commit.
	Start   func(tx *sql.Tx, location, workflow, event string) error
	Started func()
	// Call sends an event to a function.
	Call func(ctx context.Context, location, function string, event Event) Outcome
}

// Engine holds the triggers of a project and delivers the events.
type Engine struct {
	region   regional.Service
	config   Config
	api      rest.API
	watching atomic.Bool // there may be triggers
}

// New creates the engine. Watch follows when Cloud Storage has its tables.
func New(db *sql.DB, config Config) (*Engine, error) {
	if db == nil || config.Exists == nil || config.Start == nil || config.Started == nil || config.Call == nil {
		return nil, errors.New("Eventarc requires a database and its destinations")
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	host := rest.Config{Project: config.Project, Owner: config.Owner, Locations: config.Locations, Subject: config.Subject, Now: config.Now}
	e := &Engine{config: config, region: regional.Service{DB: db, Config: host, Name: "eventarc", Metadata: "google.cloud.eventarc.v1.OperationMetadata"}}
	const triggers, one = "locations/*/triggers", "locations/*/triggers/*"
	paging := []string{"pageSize", "pageToken"}
	unserved := map[string]string{
		"GET locations/*/googleChannelConfig":   "The simulator has no channels and no customer-managed keys for them.",
		"PATCH locations/*/googleChannelConfig": "The simulator has no channels and no customer-managed keys for them.",
	}
	for _, collection := range []string{"channels", "channelConnections"} {
		for _, method := range []string{"GET", "POST"} {
			unserved[method+" locations/*/"+collection] = "The simulator has no channels, because no events come from outside of it."
		}
	}
	for _, collection := range []string{"messageBuses", "enrollments", "pipelines", "googleApiSources"} {
		for _, method := range []string{"GET", "POST"} {
			unserved[method+" locations/*/"+collection] = "The simulator has the triggers of Eventarc Standard and not Eventarc Advanced."
		}
	}
	e.api = rest.API{Name: "Eventarc", Prefix: Prefix, Config: host, ValidID: validID, Unserved: unserved, Methods: e.region.Methods(map[string]rest.Method{
		"POST " + triggers:            {ID: "projects.locations.triggers.create", Permission: "eventarc.triggers.create", Query: []string{"triggerId"}, Body: triggerBody, Serve: e.create},
		"GET " + triggers:             {ID: "projects.locations.triggers.list", Permission: "eventarc.triggers.list", Query: paging, Serve: e.list},
		"GET " + one:                  {ID: "projects.locations.triggers.get", Permission: "eventarc.triggers.get", Serve: e.get},
		"PATCH " + one:                {ID: "projects.locations.triggers.patch", Permission: "eventarc.triggers.update", Query: []string{"updateMask"}, Body: triggerBody, Serve: e.patch},
		"DELETE " + one:               {ID: "projects.locations.triggers.delete", Permission: "eventarc.triggers.delete", Query: []string{"etag"}, Serve: e.delete},
		"GET locations/*/providers":   {ID: "projects.locations.providers.list", Permission: "eventarc.providers.list", Query: paging, Serve: e.listProviders},
		"GET locations/*/providers/*": {ID: "projects.locations.providers.get", Permission: "eventarc.providers.get", Serve: e.getProvider},
	})}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	if err := e.region.Prepare(schema); err != nil {
		return nil, err
	}
	var any bool
	err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_eventarc_triggers)").Scan(&any)
	e.watching.Store(any)
	return e, err
}

// Handler returns the API, nil for the path of another service.
func (e *Engine) Handler(path string) http.Handler {
	if strings.HasPrefix(path, Prefix) {
		return &e.api
	}
	return nil
}

// Methods lists the served methods.
func (e *Engine) Methods() []string { return e.api.IDs() }

// EventTypes lists the types of the events that the engine delivers.
func EventTypes() []string {
	all := []string{}
	for _, t := range eventTypes {
		all = append(all, typePrefix+t.verb)
	}
	return all
}

type eventType struct{ verb, description string }

var eventTypes = []eventType{
	{"finalized", "An object, or a new generation of one, was created in the bucket."},
	{"deleted", "An object was deleted or replaced."},
	{"metadataUpdated", "The metadata of an object changed."},
}

const providerID = "storage.googleapis.com"

func (e *Engine) provider(location string) map[string]any {
	types := []any{}
	for _, t := range eventTypes {
		types = append(types, map[string]any{"type": typePrefix + t.verb, "description": t.description,
			"eventSchemaUri": "https://github.com/googleapis/google-cloudevents/blob/master/proto/google/events/cloud/storage/v1/events.proto",
			"filteringAttributes": []any{
				map[string]any{"attribute": "type", "required": true, "description": "The type of the event."},
				map[string]any{"attribute": "bucket", "required": true, "description": "The bucket with the object."},
			}})
	}
	return map[string]any{"name": e.region.Resource(location, "providers", providerID), "displayName": "Cloud Storage", "eventTypes": types}
}

func (e *Engine) listProviders(q *rest.Request) (any, error) {
	return rest.List(q, "providers", 100, []map[string]any{e.provider(q.IDs[0])}, func(p map[string]any) string { return p["name"].(string) })
}

func (e *Engine) getProvider(q *rest.Request) (any, error) {
	if q.IDs[1] != providerID {
		return nil, rest.NotFound("The simulator has no provider %.100q. It delivers the events of %s.", q.IDs[1], providerID)
	}
	return e.provider(q.IDs[0]), nil
}

const (
	unknownMember = "The simulator delivers the events of Cloud Storage to workflows. It has no service accounts, channels, transports, Cloud Run services, GKE services and HTTP endpoints for a trigger."
	triggerType   = "google.cloud.eventarc.v1.Trigger"
)

// check reads what a trigger watches and where it delivers.
func (e *Engine) check(tx *sql.Tx, t trigger) (w watched, to string, err error) {
	if w, err = readFilters(t.EventFilters); err != nil {
		return w, "", err
	}
	if t.ContentType != "" && t.ContentType != "application/json" {
		return w, "", rest.Invalid("The simulator writes events only as application/json, so eventDataContentType can only be that.")
	}
	if t.RetryPolicy != nil {
		return w, "", rest.Invalid("A retryPolicy can be set only for Cloud Run destinations, which the simulator does not have. A function has one in its eventTrigger.")
	}
	if t.Destination.CloudFunction != "" {
		return w, "", rest.Invalid("destination.cloudFunction is set by the service. Give the function an eventTrigger with the Cloud Functions API.")
	}
	name, ours := strings.CutPrefix(t.Destination.Workflow, "projects/"+e.config.Project+"/")
	if len(name) > 200 {
		ours = false
	}
	var parts []string
	if ours {
		parts = workflow.FindStringSubmatch(name)
	}
	if parts == nil {
		return w, "", rest.Invalid("destination.workflow must be projects/%s/locations/LOCATION/workflows/WORKFLOW.", e.config.Project)
	}
	exists, err := e.config.Exists(tx, parts[1], parts[2])
	if err == nil && !exists {
		err = rest.Invalid("The workflow projects/%s/%s does not exist.", e.config.Project, name)
	}
	return w, "workflows/" + parts[1] + "/" + parts[2], err
}

func (e *Engine) report(tx *sql.Tx, location, verb string, t trigger) (json.RawMessage, error) {
	return e.region.Done(tx, location, regional.Change{Verb: verb, Target: t.Name, Kind: triggerType, Response: t, More: map[string]any{"apiVersion": "v1"}})
}

func (e *Engine) create(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.Query.Get("triggerId")
	if len(id) > 63 || !triggerID.MatchString(id) {
		return nil, rest.Invalid("triggerId must have 1 to 63 lowercase letters, digits and hyphens. It begins with a letter and does not end with a hyphen.")
	}
	var given trigger
	if err := q.Decode("Trigger", unknownMember, &given); err != nil {
		return nil, err
	}
	if given.Name != "" && given.Name != e.region.Resource(location, "triggers", id) {
		return nil, rest.Invalid("The name of the trigger does not match its parent and triggerId.")
	}
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		w, to, err := e.check(tx, given)
		if err != nil {
			return err
		}
		e.watching.Store(true)
		if err := e.insert(tx, location, id, to, w, false, given.Labels); err != nil {
			return err
		}
		t, err := e.find(tx, location, id)
		if err != nil {
			return err
		}
		reply, err = e.report(tx, location, "create", t)
		return err
	})
	return reply, err
}

// own finds a trigger that a request can change.
func (e *Engine) own(tx *sql.Tx, location, id string) (trigger, error) {
	t, err := e.find(tx, location, id)
	if err == nil && t.Destination.CloudFunction != "" {
		err = rest.FailedPrecondition("The trigger belongs to %s. Change the eventTrigger of the function.", t.Destination.CloudFunction)
	}
	return t, err
}

func (e *Engine) patch(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var given trigger
	if err := q.Decode("Trigger", unknownMember, &given); err != nil {
		return nil, err
	}
	fields := []string{"destination", "eventFilters", "labels", "retryPolicy", "eventDataContentType"}
	mask := q.Query.Get("updateMask")
	switch mask {
	case "*":
		mask = strings.Join(fields, ",")
	case "": // The fields of the request, which Decode read as an object.
		named := map[string]json.RawMessage{}
		if len(q.Body) > 0 {
			if err := json.Unmarshal(q.Body, &named); err != nil {
				return nil, err
			}
		}
		maps.DeleteFunc(named, func(name string, _ json.RawMessage) bool { return !slices.Contains(fields, name) })
		if len(named) == 0 {
			return nil, rest.Invalid("The request changes nothing. The fields that can change are %s.", strings.Join(fields, ", "))
		}
		mask = strings.Join(slices.Sorted(maps.Keys(named)), ",")
	}
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		before, err := e.own(tx, location, id)
		if err != nil {
			return err
		}
		var t trigger
		if err := rest.Merge(mask, fields, before, given, &t); err != nil {
			return err
		}
		w, to, err := e.check(tx, t)
		if err != nil {
			return err
		}
		if w.eventType != before.EventFilters[0].Value {
			return rest.Invalid("The type of a trigger cannot change. Create another trigger for %s.", w.eventType)
		}
		if err := e.checkBucket(tx, location, w.bucket); err != nil {
			return err
		}
		labels, err := json.Marshal(t.Labels)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE gcp_eventarc_triggers SET bucket=?, destination=?, labels=?, updated=?, code='', problem='', dropped=0 WHERE seq=?",
			w.bucket, to, string(labels), rest.Stamp(q.Now), before.seq); err != nil {
			return err
		}
		if t, err = e.find(tx, location, id); err != nil {
			return err
		}
		reply, err = e.report(tx, location, "update", t)
		return err
	})
	return reply, err
}

func (e *Engine) delete(q *rest.Request) (any, error) {
	location, id := q.IDs[0], q.IDs[1]
	var reply json.RawMessage
	err := e.region.Transact(q.Context, func(tx *sql.Tx) error {
		t, err := e.own(tx, location, id)
		if err != nil {
			return err
		}
		if etag := q.Query.Get("etag"); etag != "" && etag != t.Etag {
			return &rest.Error{Code: 409, Status: "ABORTED", Message: "The trigger changed. Its etag is another one now."}
		}
		if _, err := tx.Exec("DELETE FROM gcp_eventarc_triggers WHERE seq=?", t.seq); err != nil {
			return err
		}
		reply, err = e.report(tx, location, "delete", t)
		return err
	})
	return reply, err
}

func (e *Engine) get(q *rest.Request) (any, error) {
	var t trigger
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		t, err = e.find(tx, q.IDs[0], q.IDs[1])
		return err
	})
	return t, err
}

func (e *Engine) list(q *rest.Request) (any, error) {
	var all []trigger
	err := e.region.Transact(q.Context, func(tx *sql.Tx) (err error) {
		all, err = e.load(tx, "location=? ORDER BY id", q.IDs[0])
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "triggers", 100, all, func(t trigger) string { return t.id })
}
