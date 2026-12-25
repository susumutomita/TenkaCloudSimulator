package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/transfer"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newGCPTransfer serves Storage Transfer for the configured project and owner.
// Its jobs read and write the Cloud Storage of cfg.
func newGCPTransfer(db *sql.DB, cfg CloudStorageConfig) (*transfer.Engine, error) {
	return transfer.New(db, transfer.Config{Environment: cfg.Environment, Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPTransferCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpStorageTransfer"] = map[string]any{
		"project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp" + transfer.Prefix, "methods": transfer.Methods(),
	}
}
