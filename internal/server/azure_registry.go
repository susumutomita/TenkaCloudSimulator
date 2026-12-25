package server

import (
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/registry"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newAzureContainerRegistry(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
	const name = "azure-acr"
	handler, err := registry.New(db, registry.Config{Owner: cfg.AzureOwner, Subject: azureDataOwner, Resource: catalogued(catalog, registry.ResourceType)})
	return azureDataPlane{name, "Container Registry", handler, registry.Reference(provider.Prefix + name), map[string]any{
		"endpoint": provider.Prefix + name + "/{registry}", "apiVersion": registry.APIVersion, "operations": registry.Operations(), "bounds": registry.Bounds,
	}}, err
}
