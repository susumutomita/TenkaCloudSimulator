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

const incidentSinkPrefix = "/_simulator/v1/incident-manager/sink/"

// incidentSinkInspection lets the team operator read what Incident Manager
// would send in a Region: the activation codes and pages of contacts, which
// leave the simulator on no channel, and the attempts to publish on SNS topics
// and to start incidents from alarms. No AWS operation returns these.
func incidentSinkInspection(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		actor, trusted := provider.ActorFromContext(r.Context())
		if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		region, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, incidentSinkPrefix), "/")
		if rest != "messages" || !slices.Contains(aws.Regions, region) {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" || r.URL.RawPath != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			http.Error(w, "Use the canonical local message path without a request body.", http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "Unsupported local message method.", http.StatusMethodNotAllowed)
			return
		}
		messages, err := engine.ContactMessages(r.Context(), region)
		var attempts catalog.IncidentAttempts
		if err == nil {
			attempts, err = engine.IncidentAttempts(region)
		}
		if err != nil {
			http.Error(w, "Local Incident Manager sink storage unavailable.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(struct {
			Messages []catalog.ContactMessage `json:"messages"`
			catalog.IncidentAttempts
		}{messages, attempts})
	})
}
