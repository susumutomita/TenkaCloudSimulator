package server

import (
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/monitorlogs"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

func newAzureMonitorLogs(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
	const name = "azure-monitor"
	settings := monitorlogs.Config{Catalog: catalog}
	settings.Owner, settings.Subject = cfg.AzureOwner, azureDataOwner
	handler, err := monitorlogs.New(db, settings)
	return azureDataPlane{name, "Azure Monitor Logs", handler, monitorlogs.Reference(provider.Prefix + name), map[string]any{
		"endpoint": provider.Prefix + name, "apiVersion": monitorlogs.IngestionVersion, "operations": monitorlogs.Operations(), "bounds": monitorlogs.Bounds,
	}}, err
}
