package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/kms"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/privateca"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/secretmanager"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// gcpSecurity are the services of the configured project that keep keys and
// secrets, by the prefix of their paths.
type gcpSecurity map[string]http.Handler

func newGCPSecurity(db *sql.DB, cfg CloudStorageConfig) (gcpSecurity, error) {
	subject := func(ctx context.Context) (string, bool) {
		actor, ok := provider.ActorFromContext(ctx)
		return actor.ExerciseIdentity, ok
	}
	keys, err := kms.New(db, kms.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpLocations, Subject: subject})
	if err != nil {
		return nil, err
	}
	// Secret Manager calls the regions "locations"; its global secrets have none.
	secrets, err := secretmanager.New(db, secretmanager.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Regions: gcpRegions(), Subject: subject})
	if err != nil {
		return nil, err
	}
	authorities, err := privateca.New(db, privateca.Config{Project: cfg.GCPProject, Owner: cfg.GCPOwner, Locations: gcpRegions(), Subject: subject})
	if err != nil {
		return nil, err
	}
	return gcpSecurity{kms.Prefix: keys, secretmanager.Prefix: secrets, secretmanager.ParameterPrefix: secrets, privateca.Prefix: authorities}, nil
}

// handler returns the service of a request, nil when it is not one of them.
func (s gcpSecurity) handler(r *http.Request) http.Handler {
	for prefix, service := range s {
		if strings.HasPrefix(r.URL.EscapedPath(), prefix) {
			return service
		}
	}
	return nil
}

func addGCPSecurityCapabilities(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig) {
	actor, ok := provider.ActorFromContext(r.Context())
	if !ok || actor.ExerciseIdentity != cfg.GCPOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	endpoint := func(prefix string) string { return "/_simulator/providers/gcp" + strings.TrimSuffix(prefix, "/") }
	capabilities["gcpKMS"] = map[string]any{
		"console": false, "project": cfg.GCPProject, "locations": gcpLocations, "reference": "/_simulator/docs/gcp-kms.html",
		"endpoint": endpoint(kms.Prefix), "methods": kms.Methods(),
	}
	secretMethods, parameterMethods := secretmanager.Methods()
	capabilities["gcpSecretManager"] = map[string]any{
		"console": false, "project": cfg.GCPProject, "locations": gcpRegions(), "reference": "/_simulator/docs/gcp-secret-manager.html",
		"endpoint": endpoint(secretmanager.Prefix), "methods": secretMethods,
		"parameterEndpoint": endpoint(secretmanager.ParameterPrefix), "parameterMethods": parameterMethods,
	}
	capabilities["gcpCertificateAuthority"] = map[string]any{
		"console": false, "project": cfg.GCPProject, "locations": gcpRegions(), "reference": "/_simulator/docs/gcp-certificate-authority-service.html",
		"endpoint": endpoint(privateca.Prefix), "methods": privateca.Methods(),
	}
}
