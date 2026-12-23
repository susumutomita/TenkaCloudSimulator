package server

import (
	"context"
	"database/sql"
	"net/http"

	gcpcatalog "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/cloudsql"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newGCPCloudSQL serves Cloud SQL for the configured project and owner. A
// private network is one of the VPC networks of the Compute Engine catalog.
func newGCPCloudSQL(db *sql.DB, cfg CloudStorageConfig) (*cloudsql.Engine, error) {
	return cloudsql.New(db, cloudsql.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Regions: gcpRegions(),
		Network: func(tx *sql.Tx, name string) (bool, error) { return gcpcatalog.Exists(tx, "compute", "networks", name) },
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPCloudSQLCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpCloudSQL"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "regions": gcpRegions(),
		"endpoint": "/_simulator/providers/gcp/sqladmin/v1", "reference": "/_simulator/docs/gcp-cloudsql.html", "methods": cloudsql.Methods(),
	}
}
