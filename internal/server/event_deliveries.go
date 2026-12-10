package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// eventDeliveryInspection lists the newest EventBridge delivery attempts of a
// Region, DELIVERED and FAILED, for the team operator and the console.
func eventDeliveryInspection(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		actor, trusted := provider.ActorFromContext(r.Context())
		if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		path := strings.Split(strings.TrimPrefix(r.URL.Path, "/_simulator/v1/events/"), "/")
		if len(path) != 2 || path[1] != "deliveries" || !slices.Contains(aws.Regions, path[0]) {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.Method != http.MethodGet {
			http.Error(w, "Use GET on the canonical delivery path without a body.", http.StatusBadRequest)
			return
		}
		deliveries, err := engine.EventDeliveries(r.Context(), path[0])
		if err != nil {
			http.Error(w, "Local EventBridge delivery records unavailable.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"deliveries": deliveries})
	})
}
