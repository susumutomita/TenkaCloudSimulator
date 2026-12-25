package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/datastudio"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newGCPDataStudio serves Data Studio for the owner of the configured project.
func newGCPDataStudio(db *sql.DB, cfg CloudStorageConfig) (*datastudio.Handler, error) {
	return datastudio.New(db, datastudio.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Assets: cfg.DataStudioAssets,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPDataStudioCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, studio *datastudio.Handler) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil || !studio.Enabled() {
		return
	}
	capabilities["gcpDataStudio"] = map[string]any{
		"console": false, "endpoint": "/_simulator/providers/gcp/datastudio/v1", "reference": "/_simulator/docs/gcp-data-studio.html",
		"methods": datastudio.Methods, "bounds": datastudio.Bounds,
	}
}
