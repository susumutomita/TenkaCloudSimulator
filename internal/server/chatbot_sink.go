package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const chatbotSinkPrefix = "/_simulator/v1/chatbot/sink/"

// chatbotSinkInspection lets the team operator read the notifications that
// Amazon Q Developer in chat applications configurations received from local
// SNS topics: GET <prefix><chime-webhook, slack-channel or ms-teams-channel>/<ConfigurationName>/notifications.
// Nothing is ever posted to a chat client.
func chatbotSinkInspection(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		actor, trusted := provider.ActorFromContext(r.Context())
		if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		path := strings.Split(strings.TrimPrefix(r.URL.Path, chatbotSinkPrefix), "/")
		if len(path) != 3 || path[2] != "notifications" {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" || r.URL.RawPath != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			http.Error(w, "Use the canonical local notification path without a query or request body.", 400)
			return
		}
		if r.Method != "GET" {
			http.Error(w, "Unsupported local notification method.", 405)
			return
		}
		deliveries, more, err := engine.ChatbotSinkList(r.Context(), path[0], path[1])
		switch {
		case errors.Is(err, sql.ErrNoRows):
			http.NotFound(w, r)
		case err != nil:
			http.Error(w, "Local chat notification storage unavailable.", 500)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"notifications": deliveries, "truncated": more})
		}
	})
}
