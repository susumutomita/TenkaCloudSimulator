package server

import (
	"context"
	"database/sql"
	"net/http"
	"sync"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/eventgrid"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/servicebus"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/webpubsub"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// azureMessagePlane is one API for messages, events or their clients. It is a provider of its
// own, next to the resource catalog that holds the namespaces.
type azureMessagePlane struct {
	name, title string
	handler     http.Handler
	reference   map[string]any
	capability  map[string]any
	run         func(context.Context) // nil without work between requests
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
	const gridName = "azure-eventgrid"
	settings := eventgrid.Config{Find: catalog.Named, Bus: bus.Deliver, Storage: azureStorageAsOwner(registry, cfg.AzureOwner)}
	settings.Owner, settings.Subject = cfg.AzureOwner, azureDataOwner
	grid, err := eventgrid.New(db, settings, cfg.Stop)
	if err != nil {
		return nil, err
	}
	const socketName = "azure-webpubsub"
	sockets, err := webpubsub.New(db, webpubsub.Config{Owner: cfg.AzureOwner, Subject: azureDataOwner, Resource: catalogued(catalog, webpubsub.ResourceType)}, provider.Prefix+socketName)
	if err != nil {
		return nil, err
	}
	planes := []azureMessagePlane{
		{busName, "Service Bus", bus, servicebus.Reference(provider.Prefix + busName), map[string]any{
			"endpoint": provider.Prefix + busName + "/{namespace}", "operations": servicebus.Operations(), "bounds": servicebus.Bounds}, nil},
		{gridName, "Event Grid", grid, eventgrid.Reference(provider.Prefix + gridName), map[string]any{
			"endpoint": provider.Prefix + gridName, "operations": eventgrid.Operations(), "bounds": eventgrid.Bounds}, grid.Run},
		{socketName, "Web PubSub", sockets, webpubsub.Reference(provider.Prefix + socketName), map[string]any{
			"endpoint": provider.Prefix + socketName + "/{resource}", "operations": webpubsub.Operations(), "bounds": webpubsub.Bounds}, sockets.Run},
	}
	for _, plane := range planes {
		if err := registry.Register(plane.name, plane.handler); err != nil {
			return nil, err
		}
	}
	return planes, nil
}

// runAzureMessaging does the work between requests until ctx ends.
func runAzureMessaging(ctx context.Context, planes []azureMessagePlane) {
	var group sync.WaitGroup
	for _, plane := range planes {
		if plane.run != nil {
			group.Go(func() { plane.run(ctx) })
		}
	}
	group.Wait()
}

// azureStorageAsOwner sends the requests of Event Grid to the Queue Storage
// and Blob Storage of this process. Only the configured owner can create an
// event subscription, and it could send the same requests, so this gives nobody
// a new right.
func azureStorageAsOwner(registry *provider.Registry, owner string) func(service string, r *http.Request) int {
	actor := provider.Actor{CredentialIdentity: owner, ExerciseIdentity: owner, CredentialRole: provider.CredentialParticipant}
	return func(service string, r *http.Request) int {
		r = r.Clone(provider.WithActor(r.Context(), actor))
		r.URL.Path, r.URL.RawPath = provider.Prefix+service+r.URL.Path, ""
		w := statusOnly{header: http.Header{}, status: http.StatusOK}
		registry.ServeHTTP(&w, r)
		return w.status
	}
}

// statusOnly keeps the status of a response and drops its body.
type statusOnly struct {
	header http.Header
	status int
}

func (w *statusOnly) Header() http.Header            { return w.header }
func (w *statusOnly) Write(data []byte) (int, error) { return len(data), nil }
func (w *statusOnly) WriteHeader(status int)         { w.status = status }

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
		"authorization": "Local configured Azure owner only (--cloud-storage-owner); shared access signatures, access keys, client access tokens and Entra tokens are refused"}
}
