package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/firestore"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newGCPFirestore(db *sql.DB, cfg CloudStorageConfig) (*firestore.Engine, error) {
	return firestore.New(db, firestore.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPFirestoreCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpFirestore"] = map[string]any{
		"project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp" + firestore.Prefix, "methods": firestore.Methods(),
		"databases": "projects.databases of gcpCatalog, type FIRESTORE_NATIVE, Standard edition",
	}
}
