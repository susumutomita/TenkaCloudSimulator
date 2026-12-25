package arm

import (
	"slices"
	"strings"
)

// webPubSubUnits are the documented unit counts of a pricing tier; the first
// is the default.
var webPubSubUnits = map[string][]int64{
	"Free_F1":     {1},
	"Standard_S1": {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
	"Premium_P1":  {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
	"Premium_P2":  {100, 200, 300, 400, 500, 600, 700, 800, 900, 1000},
}

var webPubSub = &Provider{
	Namespace: "Microsoft.SignalRService", APIVersion: "2024-03-01", Title: "Web PubSub", Issues: catalogIssue,
	Types: []*ResourceType{{
		Name: "webPubSub", Title: "Web PubSub", Limit: 10, GlobalName: true, NamePattern: name(`^[a-zA-Z][a-zA-Z0-9-]{1,61}[a-zA-Z0-9]$`),
		Unsupported: map[string]string{
			"properties.liveTraceConfiguration":   "there is no live trace.",
			"properties.resourceLogConfiguration": "there are no resource logs.",
			"properties.socketIO":                 "Socket.IO is not simulated.",
		},
		Check: webPubSubCheck,
		Form:  []string{"sku.name", "sku.capacity"}, Defaults: map[string]any{"sku.name": "Free_F1", "sku.capacity": int64(1)},
	}},
	Bindings: standard("webPubSub", "WebPubSub_CreateOrUpdate", "WebPubSub_Get", "WebPubSub_Update", "WebPubSub_Delete", "WebPubSub_ListByResourceGroup", "WebPubSub_ListBySubscription", nil),
	Bounds: []string{
		"Messages, groups and WebSocket clients have the separate API azure-webpubsub. No host name, access key, connection string or Entra ID token exists.",
		"Hub settings with their event handlers and event listeners are not implemented (HTTP 501), because nothing is sent outside. Neither are keys, custom domains, certificates, replicas, private links and restarts.",
		"resourceStopped stops the data plane. publicNetworkAccess Disabled closes it to every caller, and networkACLs to the request types that they deny to the public network. ipRules, disableLocalAuth, disableAadAuth and the unit count are records without effect.",
		"The kind SocketIO, client certificates and a disabled regional endpoint are refused. Without a SKU the resource has Free_F1.",
	},
}

func webPubSubCheck(c *Change) error {
	if kind := fallback(c, "kind", "WebPubSub"); kind != "WebPubSub" {
		return refuse("Member 'kind' must be WebPubSub: Socket.IO is not simulated.")
	}
	sku := fallback(c, "sku.name", "Free_F1")
	units, known := webPubSubUnits[sku]
	if !known {
		return refuse("Member 'sku.name' must be Free_F1, Standard_S1, Premium_P1 or Premium_P2.")
	}
	tier, _, _ := strings.Cut(sku, "_")
	// A PATCH of the name alone still carries the tier of the stored resource.
	given := text(c.Document, "sku.tier")
	assign(c.Document, "sku.tier", tier)
	if given != "" && given != tier && given != text(c.Previous, "sku.tier") {
		return refuse("Member 'sku.tier' must be %s for the SKU %s.", tier, sku)
	}
	if _, set := number(c.Document, "sku.capacity"); !set {
		assign(c.Document, "sku.capacity", units[0])
	}
	if capacity, _ := number(c.Document, "sku.capacity"); !slices.Contains(units, capacity) {
		return refuse("Member 'sku.capacity' is not a unit count of the SKU %s.", sku)
	}
	if on, _ := lookup(c.Document, "properties.tls.clientCertEnabled"); on == true {
		return refuse("Member 'properties.tls.clientCertEnabled' is not supported: the simulator never asks for a client certificate.")
	}
	if stopped := fallback(c, "properties.resourceStopped", "false"); !strings.EqualFold(stopped, "false") && !strings.EqualFold(stopped, "true") {
		return refuse("Member 'properties.resourceStopped' must be true or false.")
	}
	if fallback(c, "properties.regionEndpointEnabled", "Enabled") != "Enabled" {
		return refuse("Member 'properties.regionEndpointEnabled' must be Enabled: the simulator has one endpoint.")
	}
	fallback(c, "properties.publicNetworkAccess", "Enabled")
	return nil
}
