package server

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/cloudfunctions"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/eventarc"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/workflows"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// gcpFlow are the services of the configured project that run the steps and the
// functions of its owner, and the one that starts them with events.
type gcpFlow struct {
	workflows *workflows.Engine
	functions *cloudfunctions.Engine
	events    *eventarc.Engine
}

// gcpTriggerLocations are the ones of the buckets, which can be multi-regions.
func gcpTriggerLocations() []string { return slices.Concat(gcpRegions(), []string{"us", "eu"}) }

func newGCPFlow(db *sql.DB, cfg CloudStorageConfig, python func(context.Context) (*pythonruntime.Runtime, error)) (*gcpFlow, error) {
	subject := func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}
	steps, err := workflows.New(db, workflows.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpRegions(), Subject: subject, Number: cfg.GCPProjectNumber})
	if err != nil {
		return nil, err
	}
	f := &gcpFlow{workflows: steps}
	f.events, err = eventarc.New(db, eventarc.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpTriggerLocations(), Subject: subject,
		Environment: cfg.Environment, Exists: steps.Exists, Started: steps.Notify,
		Start: func(tx *sql.Tx, location, workflow, event string) error {
			_, err := steps.Start(tx, location, workflow, workflows.Execution{Argument: event})
			return err
		},
		Call: func(ctx context.Context, location, function string, event eventarc.Event) eventarc.Outcome {
			return f.functions.Receive(ctx, location, function, event)
		}})
	if err != nil {
		return nil, err
	}
	f.functions, err = cloudfunctions.New(db, cloudfunctions.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpRegions(), Subject: subject,
		Environment: cfg.Environment, Python: python, Events: f.events})
	return f, err
}

// handler returns the service of a path, nil when it is not one of them.
func (f *gcpFlow) handler(path string) http.Handler {
	for _, find := range []func(string) http.Handler{f.workflows.Handler, f.functions.Handler, f.events.Handler} {
		if h := find(path); h != nil {
			return h
		}
	}
	return nil
}

// run runs what waits until ctx ends.
func (f *gcpFlow) run(ctx context.Context) {
	var events sync.WaitGroup
	events.Go(func() { f.events.Run(ctx) })
	f.workflows.Run(ctx)
	events.Wait()
}

func addGCPFlowCapabilities(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, f *gcpFlow) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	endpoint := func(prefix string) string { return "/_simulator/providers/gcp" + strings.TrimSuffix(prefix, "/") }
	deploy, execute := f.workflows.Methods()
	capabilities["gcpWorkflows"] = map[string]any{"project": cfg.GCPProject, "locations": gcpRegions(), "reference": "/_simulator/docs/gcp-workflows.html",
		"endpoint": endpoint(workflows.Prefix), "methods": deploy, "executionsEndpoint": endpoint(workflows.ExecutionsPrefix), "executionsMethods": execute}
	capabilities["gcpCloudFunctions"] = map[string]any{"project": cfg.GCPProject, "locations": gcpRegions(), "reference": "/_simulator/docs/gcp-functions.html",
		"endpoint": endpoint(cloudfunctions.Prefix), "methods": f.functions.Methods(), "servePath": "/_simulator/providers/gcp" + cloudfunctions.ServePrefix, "runtimes": []string{"python312"}}
	capabilities["gcpEventarc"] = map[string]any{"project": cfg.GCPProject, "locations": gcpTriggerLocations(), "reference": "/_simulator/docs/gcp-eventarc.html",
		"endpoint": endpoint(eventarc.Prefix), "methods": f.events.Methods(), "eventTypes": eventarc.EventTypes()}
}
