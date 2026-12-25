package server

import (
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/keyvault"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newAzureKeyVault(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
	const name = "azure-keyvault"
	handler, err := keyvault.New(db, keyvault.Config{Owner: cfg.AzureOwner, Subject: azureDataOwner, Resource: catalogued(catalog, keyvault.ResourceType)})
	return azureDataPlane{name: name, title: "Key Vault", handler: handler, reference: keyvault.Reference(provider.Prefix + name), capability: map[string]any{
		"endpoint": provider.Prefix + name + "/{vault}", "apiVersion": keyvault.APIVersion, "operations": keyvault.Operations(), "bounds": keyvault.Bounds,
	}}, err
}
