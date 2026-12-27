package server

import (
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/telcoautomation"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func addTelcoCapability(r *http.Request, caps map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !cfg.EnableTelcoAutomation || !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	caps["gcpTelcoAutomation"] = map[string]any{
		"project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp/telcoautomation/v1",
		"reference": "/_simulator/docs/gcp-telco-automation.html", "regions": telcoautomation.Regions,
		"cluster": telcoautomation.Cluster, "source": telcoautomation.Source,
	}
}
