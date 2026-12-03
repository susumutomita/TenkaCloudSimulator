package server

import (
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func addGCPErrorReportingCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || cfg.GCPProject == "" || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpErrorReporting"] = map[string]any{
		"console": true, "project": cfg.GCPProject, "location": "global",
		"endpoint":          "/_simulator/providers/gcp/clouderrorreporting/v1beta1",
		"sourceLogEndpoint": "/_simulator/providers/gcp/logging/v2/entries:list",
		"reference":         "/_simulator/docs/gcp-error-reporting.html",
		"methods":           []string{"events.report", "events.list", "groupStats.list", "groups.get", "groups.update", "deleteEvents"},
	}
}
