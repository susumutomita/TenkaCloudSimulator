package server

import (
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/licensemanager"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"net/http"
)

func addLicenseManagerCapability(r *http.Request, caps map[string]any, cfg CloudStorageConfig, e *licensemanager.Engine) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil || !e.Enabled() {
		return
	}
	caps["gcpLicenseManager"] = map[string]any{"project": cfg.GCPProject, "endpoint": "/_simulator/providers/gcp/licensemanager/v1", "reference": "/_simulator/docs/gcp-license-manager.html", "regions": licensemanager.Regions, "products": e.Products()}
}
