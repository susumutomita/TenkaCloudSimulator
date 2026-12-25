package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/logging"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newGCPLogging(db *sql.DB, cfg CloudStorageConfig, sources ...logging.Source) (*logging.Engine, error) {
	return logging.New(db, logging.Config{Project: cfg.GCPProject, Number: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, Sources: sources,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPLoggingCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpLogging"] = map[string]any{
		"project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp" + logging.Prefix, "methods": logging.Methods(),
	}
}
