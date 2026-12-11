package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const smsSinkPrefix = "/_simulator/v1/sms/sink/"

var smsSinkMessageID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// smsSinkInspection lets the team operator read and delete the messages that
// SendTextMessage stored in a Region's local sink. AWS End User Messaging SMS
// has no operation that returns a message, so this is a simulator endpoint.
func smsSinkInspection(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		actor, trusted := provider.ActorFromContext(r.Context())
		if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		path := strings.Split(strings.TrimPrefix(r.URL.Path, smsSinkPrefix), "/")
		if len(path) < 2 || len(path) > 3 || path[1] != "messages" || !slices.Contains(aws.Regions, path[0]) || len(path) == 3 && !smsSinkMessageID.MatchString(path[2]) {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" || r.URL.RawPath != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			http.Error(w, "Use the canonical local message path without a request body.", http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodGet && !(r.Method == http.MethodDelete && len(path) == 3) {
			http.Error(w, "Unsupported local message method.", http.StatusMethodNotAllowed)
			return
		}
		var result any
		var err error
		if len(path) == 2 {
			var messages []catalog.SMSMessage
			messages, err = engine.SMSSinkList(r.Context(), path[0])
			result = map[string]any{"messages": messages}
		} else {
			result, err = engine.SMSSinkMessage(r.Context(), path[0], path[2], r.Method == http.MethodDelete)
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			http.NotFound(w, r)
		case err != nil:
			http.Error(w, "Local SMS sink storage unavailable.", http.StatusInternalServerError)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(result)
		}
	})
}
