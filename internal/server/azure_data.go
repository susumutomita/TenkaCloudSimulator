package server

import (
	"context"
	"database/sql"
	"net/http"
	"sync"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/appconfig"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/automation"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/table"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// azureDataPlane is a data plane of Azure resources. It is a provider of its
// own, next to the resource catalog that holds the resources.
type azureDataPlane struct {
	name, title string
	handler     http.Handler
	reference   map[string]any
	capability  map[string]any
	// run does the work that no request starts, until the context ends.
	run func(context.Context)
}

// azureDataOwner says how a data plane learns who calls it.
func azureDataOwner(ctx context.Context) (string, bool) {
	actor, ok := provider.ActorFromContext(ctx)
	return actor.ExerciseIdentity, ok
}

// catalogued finds the resources of a type in the resource catalog.
func catalogued(catalog *arm.Engine, resourceType string) func(*sql.Tx, string) (string, map[string]any, error) {
	return func(tx *sql.Tx, name string) (string, map[string]any, error) {
		return catalog.Named(tx, resourceType, name)
	}
}

// registerAzureData adds the data planes, and Azure Automation, which is a part
// of the resource catalog alone. Their tables refer to those of the catalog,
// which must exist. The workers do what no request starts.
func registerAzureData(db *sql.DB, registry *provider.Registry, cfg CloudStorageConfig, catalog *arm.Engine, python func(context.Context) (*pythonruntime.Runtime, error), models *aws.BedrockRuntime) (planes []azureDataPlane, workers []func(context.Context), err error) {
	runbooks, err := automation.New(db, automation.Config{Catalog: catalog, Python: python})
	if err != nil {
		return nil, nil, err
	}
	workers = append(workers, runbooks.Run)
	for _, open := range []func(*sql.DB, CloudStorageConfig, *arm.Engine) (azureDataPlane, error){newAzureAppConfiguration, newAzureTable, newAzureKeyVault, newAzureFunctions(python), newAzureOpenAI(models)} {
		plane, err := open(db, cfg, catalog)
		if err == nil {
			err = registry.Register(plane.name, plane.handler)
		}
		if err != nil {
			return nil, nil, err
		}
		if planes = append(planes, plane); plane.run != nil {
			workers = append(workers, plane.run)
		}
	}
	return planes, workers, catalog.Complete()
}

// runAzureData runs the workers until the context ends. The channel closes when
// all of them have ended.
func runAzureData(ctx context.Context, workers []func(context.Context)) <-chan struct{} {
	var running sync.WaitGroup
	for _, work := range workers {
		running.Go(func() { work(ctx) })
	}
	done := make(chan struct{})
	go func() { defer close(done); running.Wait() }()
	return done
}

func newAzureAppConfiguration(db *sql.DB, cfg CloudStorageConfig, catalog *arm.Engine) (azureDataPlane, error) {
	const name = "azure-appconfig"
	handler, err := appconfig.New(db, appconfig.Config{Owner: cfg.AzureOwner, Subject: azureDataOwner, Resource: catalogued(catalog, appconfig.ResourceType)})
	return azureDataPlane{name: name, title: "App Configuration", handler: handler, reference: appconfig.Reference(provider.Prefix + name), capability: map[string]any{
		"endpoint": provider.Prefix + name + "/{store}", "apiVersion": appconfig.APIVersion, "operations": appconfig.Operations(), "bounds": appconfig.Bounds,
	}}, err
}

func newAzureTable(db *sql.DB, cfg CloudStorageConfig, _ *arm.Engine) (azureDataPlane, error) {
	const name = "azure-table"
	settings := table.Config{Account: cfg.AzureAccount, Environment: cfg.Environment}
	settings.Owner, settings.Subject = cfg.AzureOwner, azureDataOwner
	handler, err := table.New(db, settings)
	return azureDataPlane{name: name, title: "Table Storage", handler: handler, reference: table.Reference(provider.Prefix+name, cfg.AzureAccount), capability: map[string]any{
		"endpoint": provider.Prefix + name + "/" + cfg.AzureAccount, "account": cfg.AzureAccount, "apiVersion": table.APIVersion, "operations": table.Operations(), "bounds": table.Bounds,
	}}, err
}

// azureDataReference are the API references of the data planes.
func azureDataReference(planes []azureDataPlane) map[string]func() any {
	index := []map[string]any{}
	files := map[string]func() any{"index.json": func() any { return index }}
	for _, plane := range planes {
		index = append(index, map[string]any{"title": plane.title, "model": plane.name})
		files[plane.name+".json"] = func() any { return plane.reference }
	}
	return files
}

// addAzureDataCapability shows the data planes to their owner. It grants no
// authority.
func addAzureDataCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, planes []azureDataPlane) {
	if subject, ok := azureDataOwner(r.Context()); !ok || subject != cfg.AzureOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	services := map[string]any{}
	for _, plane := range planes {
		services[plane.name] = plane.capability
	}
	capabilities["azureData"] = map[string]any{"services": services, "reference": "/_simulator/docs/azure-data.html",
		"authorization": "Local configured Azure owner only (--cloud-storage-owner); no key, signature, SAS, Entra token or role is checked"}
}
