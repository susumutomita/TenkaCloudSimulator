package server

import (
	"context"
	"database/sql"
	"net/http"

	gcpbatch "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/batch"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// newGCPBatch serves Batch for the configured project and owner in the
// regional locations. Its jobs share the interpreter that Lambda functions use.
func newGCPBatch(db *sql.DB, cfg CloudStorageConfig, python func(context.Context) (*pythonruntime.Runtime, error)) (*gcpbatch.Engine, error) {
	return gcpbatch.New(db, gcpbatch.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpBatchLocations(),
		Python: func(ctx context.Context) (gcpbatch.Runner, error) { return python(ctx) },
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

// gcpBatchLocations are the simulated regions; Batch has no location "global".
func gcpBatchLocations() []string { return gcpLocations[1:] }

func addGCPBatchCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpBatch"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "locations": gcpBatchLocations(),
		"endpoint": "/_simulator/providers/gcp/batch/v1", "reference": "/_simulator/docs/gcp-batch.html", "methods": gcpbatch.Methods,
	}
}
