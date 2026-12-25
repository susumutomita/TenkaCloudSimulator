package server

import (
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/files"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newAzureFiles(db *sql.DB, cfg CloudStorageConfig, _ *arm.Engine) (azureDataPlane, error) {
	const name = "azure-files"
	settings := files.Config{Account: cfg.AzureAccount, Environment: cfg.Environment}
	settings.Owner, settings.Subject = cfg.AzureOwner, azureDataOwner
	handler, err := files.New(db, settings)
	return azureDataPlane{name, "Azure Files", handler, files.Reference(provider.Prefix+name, cfg.AzureAccount), map[string]any{
		"endpoint": provider.Prefix + name + "/" + cfg.AzureAccount, "account": cfg.AzureAccount, "apiVersion": files.APIVersion, "operations": files.Operations(), "bounds": files.Bounds,
	}}, err
}
