package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/bigquery"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newGCPBigQuery serves BigQuery for the configured project and owner in US,
// EU and the simulated regions; BigQuery has no location "global".
func newGCPBigQuery(db *sql.DB, cfg CloudStorageConfig) (*bigquery.Engine, error) {
	return bigquery.New(db, bigquery.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Regions: gcpLocations[1:], Stop: cfg.Stop,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPBigQueryCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || cfg.GCPProject == "" || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpBigQuery"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "locations": append([]string{"US", "EU"}, gcpLocations[1:]...),
		"endpoint": "/_simulator/providers/gcp/bigquery/v2", "reference": "/_simulator/docs/gcp-bigquery.html", "methods": bigquery.Methods,
	}
}
