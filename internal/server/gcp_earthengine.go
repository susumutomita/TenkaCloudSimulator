package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/earthengine"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const earthEngineEndpoint = "/_simulator/providers/gcp/earthengine"

// newGCPEarthEngine serves Earth Engine for the configured project and owner.
// Its images are read from the Cloud Storage of cfg.
func newGCPEarthEngine(db *sql.DB, cfg CloudStorageConfig) (*earthengine.Engine, error) {
	return earthengine.New(db, earthengine.Config{Environment: cfg.Environment, Project: cfg.GCPProject, Owner: cfg.GCPOwner, Endpoint: earthEngineEndpoint,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPEarthEngineCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || cfg.GCPProject == "" || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpEarthEngine"] = map[string]any{
		"console": true, "project": cfg.GCPProject,
		"endpoint": earthEngineEndpoint + "/v1", "reference": "/_simulator/docs/gcp-earth-engine.html", "methods": earthengine.Methods(),
	}
}
