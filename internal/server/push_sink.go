package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const pushSinkPrefix = "/_simulator/v1/push/sink/"

// pushSinkInspection lets the team operator read and clear the local delivery
// records of AWS End User Messaging Push. No AWS API returns sent messages.
// Paths are /_simulator/v1/push/sink/<region>/<project-id>/messages.
func pushSinkInspection(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		actor, trusted := provider.ActorFromContext(r.Context())
		if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		path := strings.Split(strings.TrimPrefix(r.URL.Path, pushSinkPrefix), "/")
		if len(path) != 3 || path[2] != "messages" || !slices.Contains(aws.Regions, path[0]) {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" || r.URL.RawPath != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			http.Error(w, "Use the canonical local record path without a request body.", 400)
			return
		}
		var receipts []catalog.PushReceipt
		var err error
		switch r.Method {
		case "GET":
			receipts, err = engine.PushSinkList(r.Context(), path[0], path[1])
		case "DELETE":
			err = engine.PushSinkClear(r.Context(), path[0], path[1])
		default:
			http.Error(w, "Unsupported local record method.", 405)
			return
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			http.NotFound(w, r)
		case err != nil:
			http.Error(w, "Local push sink storage unavailable.", 500)
		case r.Method == "DELETE":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"messages": receipts})
		}
	})
}
