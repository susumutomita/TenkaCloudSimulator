package server

import (
	"database/sql"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/servicebus"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// azureMessagePlane is one API for messages or events. It is a provider of its
// own, next to the resource catalog that holds the namespaces.
type azureMessagePlane struct {
	name, title string
	handler     http.Handler
	reference   map[string]any
	capability  map[string]any
}

// registerAzureMessaging adds the message APIs. Their tables refer to those of
// the resource catalog, which must exist.
func registerAzureMessaging(db *sql.DB, registry *provider.Registry, cfg CloudStorageConfig, catalog *arm.Engine) ([]azureMessagePlane, error) {
	const busName = "azure-servicebus"
	bus, err := servicebus.New(db, servicebus.Config{Owner: cfg.AzureOwner, Subject: azureDataOwner, Resource: catalogued(catalog, servicebus.ResourceType)}, provider.Prefix+busName, cfg.Stop)
	if err != nil {
		return nil, err
	}
	for _, kind := range []string{"queues", "topics", "topics/subscriptions"} {
		catalog.Observe(servicebus.ResourceType+"/"+kind, bus.Observe)
	}
	planes := []azureMessagePlane{{busName, "Service Bus", bus, servicebus.Reference(provider.Prefix + busName), map[string]any{
		"endpoint": provider.Prefix + busName + "/{namespace}", "operations": servicebus.Operations(), "bounds": servicebus.Bounds}}}
	for _, plane := range planes {
		if err := registry.Register(plane.name, plane.handler); err != nil {
			return nil, err
		}
	}
	return planes, nil
}

// azureMessagingReference are the API references of the message APIs.
func azureMessagingReference(planes []azureMessagePlane) map[string]func() any {
	index := []map[string]any{}
	files := map[string]func() any{"index.json": func() any { return index }}
	for _, plane := range planes {
		index = append(index, map[string]any{"title": plane.title, "model": plane.name})
		files[plane.name+".json"] = func() any { return plane.reference }
	}
	return files
}

// addAzureMessagingCapability shows the message APIs to their owner. It grants
// no authority.
func addAzureMessagingCapability(r *http.Request, capabilities map[string]any, cfg CloudStorageConfig, planes []azureMessagePlane) {
	if subject, ok := azureDataOwner(r.Context()); !ok || subject != cfg.AzureOwner || consoleScopeFromRequest(r) != nil {
		return
	}
	services := map[string]any{}
	for _, plane := range planes {
		services[plane.name] = plane.capability
	}
	capabilities["azureMessaging"] = map[string]any{"services": services, "reference": "/_simulator/docs/azure-messaging.html",
		"authorization": "Local configured Azure owner only (--cloud-storage-owner); shared access signatures, access keys and Entra tokens are refused"}
}
