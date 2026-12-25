package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/monitoring"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newGCPMonitoring(db *sql.DB, cfg CloudStorageConfig) (*monitoring.Engine, error) {
	return monitoring.New(db, monitoring.Config{Project: cfg.GCPProject, Number: cfg.GCPProjectNumber, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPMonitoringCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpMonitoring"] = map[string]any{
		"project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp" + monitoring.Prefix, "methods": monitoring.Methods(),
	}
}
