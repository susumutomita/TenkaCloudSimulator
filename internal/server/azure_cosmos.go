package server

import (
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/cosmos"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newAzureCosmos(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
	const name = "azure-cosmos"
	handler, err := cosmos.New(db, cosmos.Config{Owner: cfg.AzureOwner, Subject: azureDataOwner, Resource: catalogued(catalog, cosmos.ResourceType), Below: catalog.Below})
	return azureDataPlane{name, "Cosmos DB for NoSQL", handler, cosmos.Reference(provider.Prefix + name), map[string]any{
		"endpoint": provider.Prefix + name + "/{account}", "apiVersion": cosmos.APIVersion, "operations": cosmos.Operations(), "bounds": cosmos.Bounds,
	}}, err
}
