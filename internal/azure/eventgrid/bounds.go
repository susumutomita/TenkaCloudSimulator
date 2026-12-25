package eventgrid

import (
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"Only the configured local owner may call. Access keys, shared access signatures and Microsoft Entra tokens are refused, because the simulator has none to verify them with. A topic or namespace with publicNetworkAccess Disabled or with inboundIpRules refuses every request with 403.",
	"Nothing is sent outside. A topic delivers to Queue Storage and Service Bus of the simulator and writes undelivered events to its Blob Storage; it uses the authority of the configured owner for that. Webhooks, Event Hubs, Relay, Azure Functions, MQTT and system events do not exist.",
	"Events have the Event Grid schema or the CloudEvents 1.0 schema. The mapping of a custom schema is refused.",
	"A request has at most 1 MB, with 5,000 events for a topic and 1,000 for a namespace topic. The data of an event has at most 100 levels of arrays and objects.",
	"5,000 events and 16 MiB for an event subscription, 20,000 events and 64 MiB in all of them. A publish that does not fit is refused as a whole with 429.",
	"The retry schedule of a topic has no random part, no probation and no batches. A final error (an event that is too large, for example) is dead-lettered at once, and so is any other event, without the five minutes that Azure waits.",
	"An event that a namespace topic could not deliver, or that was rejected, is deleted. Dead-lettering there needs a managed identity, which the simulator does not have.",
	"A receiver waits 10 to 120 seconds, 16 receivers can wait at a time, and an answer has at most 1 MiB of events unless a single event is larger.",
}

var (
	gridExample = []any{map[string]any{"id": "1", "subject": "orders/1", "eventType": "Order.Created", "eventTime": "2026-01-01T00:00:00Z", "data": map[string]any{"total": 10}, "dataVersion": "1.0"}}
	tokens      = map[string]any{"lockTokens": []any{"{lockToken}"}}
)

const pull = "/namespaces/{namespaceName}/topics/{topicName}/eventsubscriptions/{eventSubscriptionName}:"

var operations = []dataplane.Operation{
	{ID: "PublishEventGridEvents", Method: http.MethodPost, Path: "/topics/{topicName}/api/events", Query: []string{"api-version"}, Body: gridExample},
	{ID: "PublishCloudEvents", Method: http.MethodPost, Path: "/namespaces/{namespaceName}/topics/{topicName}:publish", Query: []string{"api-version"}, Media: batchType,
		Body: []any{map[string]any{"specversion": "1.0", "id": "1", "source": "/shop", "type": "Order.Created", "data": map[string]any{"total": 10}}}},
	{ID: "ReceiveCloudEvents", Method: http.MethodPost, Path: pull + "receive", Query: []string{"api-version", "maxEvents", "maxWaitTime"}},
	{ID: "AcknowledgeCloudEvents", Method: http.MethodPost, Path: pull + "acknowledge", Query: []string{"api-version"}, Body: tokens},
	{ID: "ReleaseCloudEvents", Method: http.MethodPost, Path: pull + "release", Query: []string{"api-version", "releaseDelayInSeconds"}, Body: tokens},
	{ID: "RejectCloudEvents", Method: http.MethodPost, Path: pull + "reject", Query: []string{"api-version"}, Body: tokens},
	{ID: "RenewCloudEventLocks", Method: http.MethodPost, Path: pull + "renewLock", Query: []string{"api-version"}, Body: tokens},
}

// Operations is the number of described operations.
func Operations() int { return len(operations) }

// Reference describes the API for the reference page.
func Reference(base string) map[string]any {
	return dataplane.Reference("Event Grid events", namespaceVersion, base, "The events of Azure Event Grid. The api-version is "+topicVersion+" for a topic and "+namespaceVersion+" for a namespace. "+strings.Join(Bounds, " "), operations)
}
