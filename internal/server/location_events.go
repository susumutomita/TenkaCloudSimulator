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

// locationEventInspection lists the newest Amazon Location geofence and
// position events of a Region, which the simulator keeps instead of
// publishing them to the EventBridge default event bus, for the team
// operator and the console.
func locationEventInspection(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		actor, trusted := provider.ActorFromContext(r.Context())
		if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		path := strings.Split(strings.TrimPrefix(r.URL.Path, "/_simulator/v1/location/"), "/")
		if len(path) != 2 || path[1] != "events" || !slices.Contains(aws.Regions, path[0]) {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.Method != http.MethodGet {
			http.Error(w, "Use GET on the canonical event path without a body.", http.StatusBadRequest)
			return
		}
		events, err := engine.LocationEvents(r.Context(), path[0])
		if err != nil {
			http.Error(w, "Local Amazon Location events unavailable.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"events": events})
	})
}
