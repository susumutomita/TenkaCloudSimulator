package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/bigtable"
	gcpcatalog "github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// gcpBigtableZones are the zones of the simulated regions, where a cluster can be.
func gcpBigtableZones() []string { return gcpcatalog.Zones(gcpLocations) }

func newGCPBigtable(db *sql.DB, cfg CloudStorageConfig) (*bigtable.Engine, error) {
	return bigtable.New(db, bigtable.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Zones: gcpBigtableZones(),
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPBigtableCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	const prefix = "/_simulator/providers/gcp"
	capabilities["gcpBigtable"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "zones": gcpBigtableZones(), "reference": "/_simulator/docs/gcp-bigtable.html",
		"endpoint": prefix + bigtable.AdminPrefix, "methods": bigtable.Methods(bigtable.AdminPrefix),
		"dataEndpoint": prefix + bigtable.DataPrefix, "dataMethods": bigtable.Methods(bigtable.DataPrefix),
	}
}
