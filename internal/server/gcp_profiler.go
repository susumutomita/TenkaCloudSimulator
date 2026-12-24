package server

import (
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func addGCPProfilerCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || cfg.GCPProject == "" || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	capabilities["gcpProfiler"] = map[string]any{
		"console": true, "project": cfg.GCPProject,
		"endpoint":  "/_simulator/providers/gcp/cloudprofiler/v2",
		"methods":   []string{"create", "createOffline", "list", "patch"},
		"reference": "/_simulator/docs/gcp-profiler.html",
	}
}
