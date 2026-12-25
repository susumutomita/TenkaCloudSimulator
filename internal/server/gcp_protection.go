package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/binaryauthorization"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/dlp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// gcpProtection are the services of the configured project that decide what may
// be shown or run, by the prefix of their paths.
type gcpProtection map[string]http.Handler

func newGCPProtection(db *sql.DB, cfg CloudStorageConfig) (gcpProtection, error) {
	subject := func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}
	content, err := dlp.New(db, dlp.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpLocations, Subject: subject})
	if err != nil {
		return nil, err
	}
	images, err := binaryauthorization.New(db, binaryauthorization.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Subject: subject})
	if err != nil {
		return nil, err
	}
	return gcpProtection{dlp.Prefix: content, binaryauthorization.Prefix: images, binaryauthorization.AnalysisPrefix: images}, nil
}

// handler returns the service of a request, nil when it is not one of them.
func (s gcpProtection) handler(r *http.Request) http.Handler {
	for prefix, service := range s {
		if strings.HasPrefix(r.URL.EscapedPath(), prefix) {
			return service
		}
	}
	return nil
}

func addGCPProtectionCapabilities(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	const base = "/_simulator/providers/gcp"
	capabilities["gcpDLP"] = map[string]any{
		"console": false, "project": cfg.GCPProject, "locations": gcpLocations, "reference": "/_simulator/docs/gcp-sensitive-data-protection.html",
		"endpoint": base + strings.TrimSuffix(dlp.Prefix, "/"), "methods": dlp.Methods(),
	}
	capabilities["gcpBinaryAuthorization"] = map[string]any{
		"console": false, "project": cfg.GCPProject, "reference": "/_simulator/docs/gcp-binary-authorization.html",
		"endpoint": base + strings.TrimSuffix(binaryauthorization.Prefix, "/"), "methods": binaryauthorization.Methods(),
		"containerAnalysis": map[string]any{"endpoint": base + strings.TrimSuffix(binaryauthorization.AnalysisPrefix, "/"), "methods": binaryauthorization.AnalysisMethods()},
	}
}
