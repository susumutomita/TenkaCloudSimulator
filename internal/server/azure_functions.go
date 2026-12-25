package server

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/functions"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// newAzureFunctions opens Azure Functions on the interpreter that the other
// services share. It serves the actions of function apps in the catalog.
func newAzureFunctions(python func(context.Context) (*pythonruntime.Runtime, error)) func(*sql.DB, CloudStorageConfig, *arm.Engine) (azureDataPlane, error) {
	return func(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
		const name = "azure-functions"
		settings := functions.Config{Catalog: catalog, Account: cfg.AzureAccount, Python: python}
		settings.Owner, settings.Subject, settings.Resource = cfg.AzureOwner, azureDataOwner, catalogued(catalog, functions.ResourceType)
		handler, err := functions.New(db, settings)
		return azureDataPlane{name: name, title: "Azure Functions", handler: handler, run: handler.Run, reference: functions.Reference(provider.Prefix + name), capability: map[string]any{
			"endpoint": provider.Prefix + name + "/{app}.azurewebsites.net", "apiVersion": functions.APIVersion, "operations": functions.Operations(), "bounds": functions.Bounds,
		}}, err
	}
}
