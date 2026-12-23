package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/dataflow"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newGCPDataflow serves Dataflow for the configured project and owner in the
// regional locations. Its jobs read and write the Cloud Storage of cfg.
func newGCPDataflow(db *sql.DB, cfg CloudStorageConfig) (*dataflow.Engine, error) {
	return dataflow.New(db, dataflow.Config{Environment: cfg.Environment, Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpRegions(),
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPDataflowCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpDataflow"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "locations": gcpRegions(),
		"endpoint": "/_simulator/providers/gcp/dataflow/v1b3", "reference": "/_simulator/docs/gcp-dataflow.html", "methods": dataflow.Methods,
	}
}
