package server

import (
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// discoveryExport serves the download URL of an AWS Application Discovery
// Service export to every caller that may read the URL.
func discoveryExport(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := provider.ActorFromContext(r.Context())
		if !ok {
			http.Error(w, "An authenticated local identity is required.", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Use GET.", http.StatusMethodNotAllowed)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, catalog.DiscoveryExportPath), ".zip")
		archive, err := engine.DiscoveryExport(r.Context(), actor.ExerciseIdentity, id)
		switch {
		case core.Code(err) == "AccessDeniedException":
			http.Error(w, err.Error(), http.StatusForbidden)
		case core.Code(err) == "NotFoundException":
			http.Error(w, err.Error(), http.StatusNotFound)
		case err != nil:
			http.Error(w, "The export could not be read.", http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", "attachment")
			_, _ = w.Write(archive)
		}
	})
}
