package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/workflows"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// gcpFlow are the services of the configured project that run the steps and the
// functions of its owner.
type gcpFlow struct {
	workflows *workflows.Engine
}

func newGCPFlow(db *sql.DB, cfg CloudStorageConfig) (*gcpFlow, error) {
	config := rest.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpRegions(), Subject: func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}}
	steps, err := workflows.New(db, workflows.Config{Config: config, Number: cfg.GCPProjectNumber})
	if err != nil {
		return nil, err
	}
	return &gcpFlow{workflows: steps}, nil
}

// handler returns the service of a path, nil when it is not one of them.
func (f *gcpFlow) handler(path string) http.Handler {
	return f.workflows.Handler(path)
}

// run runs what waits until ctx ends.
func (f *gcpFlow) run(ctx context.Context) {
	f.workflows.Run(ctx)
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
}
