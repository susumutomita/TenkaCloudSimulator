package server

import (
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/rosa"
)

func registerROSA(db *sql.DB, registry *provider.Registry, owner string) (*rosa.Provider, error) {
	if owner == "" {
		return nil, nil
	}
	service, err := rosa.New(db, owner)
	if err != nil {
		return nil, err
	}
	return service, registry.Register(rosa.Name, service)
}

func addROSACapability(r *http.Request, capabilities map[string]any, service *rosa.Provider) {
	if service != nil && consoleScopeFromRequest(r) == nil && service.Allowed(r.Context()) {
		capabilities["rosa"] = rosa.Capabilities()
	}
}

func rosaReference() map[string]func() any {
	return map[string]func() any{
		"index.json": func() any { return []map[string]any{{"title": "Red Hat OpenShift Service on AWS", "model": rosa.Name}} },
		"rosa.json":  func() any { return rosa.Reference() },
	}
}
