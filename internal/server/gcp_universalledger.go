package server

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/universalledger"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// newGCPUniversalLedger serves the local ledger for the owner of the configured project.
func newGCPUniversalLedger(db *sql.DB, cfg CloudStorageConfig) (*universalledger.Handler, error) {
	return universalledger.New(db, universalledger.Config{Project: cfg.GCPProject, Number: cfg.GCPProjectNumber, Owner: cfg.GCPOwner, OperatorKey: cfg.UniversalLedgerKey,
		Subject: func(ctx context.Context) (string, bool) {
			actor, ok := provider.ActorFromContext(ctx)
			return actor.ExerciseIdentity, ok
		}})
}

func addGCPUniversalLedgerCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, ledger *universalledger.Handler) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil || !ledger.Enabled() {
		return
	}
	capabilities["gcpUniversalLedger"] = map[string]any{
		"project": cfg.GCPProject, "console": false, "endpoint": "/_simulator/providers/gcp/universalledger/v1",
		"methods": universalledger.Methods, "bounds": universalledger.Bounds,
	}
}
