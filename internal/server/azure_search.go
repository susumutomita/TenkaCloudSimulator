package server

import (
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/search"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newAzureSearch(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
	const name = "azure-search"
	handler, err := search.New(db, search.Config{Owner: cfg.AzureOwner, Subject: azureDataOwner, Resource: catalogued(catalog, search.ResourceType)})
	return azureDataPlane{name, "AI Search", handler, search.Reference(provider.Prefix + name), map[string]any{
		"endpoint": provider.Prefix + name + "/{service}", "apiVersion": search.APIVersion, "operations": search.Operations(), "bounds": search.Bounds,
	}}, err
}
