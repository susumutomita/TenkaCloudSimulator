package servicebus

import (
	"net/http"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"Only the HTTP API is served. There is no AMQP port, so the azure-servicebus clients cannot send or receive; the management API of a namespace ($Resources) is refused too. Manage entities through Azure Resource Manager.",
	"Only the configured local owner may call. Shared access signatures, Microsoft Entra tokens and connection strings are refused, because the simulator does not verify them. A namespace with publicNetworkAccess Disabled refuses every request with 403.",
	"1,000 messages and 16 MiB in a queue or subscription, 10,000 messages and 64 MiB in all of them. Scheduled and dead-lettered messages count. A full subscription refuses the whole send.",
	"256 KB for a message with its properties and for a batch, in every tier; 100 messages in a batch, 64 user properties in a message. Times are kept in milliseconds.",
	"A receiver waits at most 60 seconds, and 16 receivers can wait at a time. Deadlines are applied when a request needs them, not by a timer. The rules do a limited amount of work for a request; scheduled messages beyond it wait for the next one.",
	"Duplicate detection remembers 10,000 message IDs for an entity and 50,000 in total.",
	"Sessions, forwarding, transactions, deferral and transfer dead-letter queues do not exist. A queue whose record has requiresSession or forwardTo refuses messages.",
	"A user property is returned as a header, so its name must be possible as a header and not reserved by HTTP. Text in a header is JSON text: characters outside ASCII are escaped.",
	"The tier limits of Azure (throughput, connections, entity sizes in gigabytes) do not apply.",
}

var operations = []dataplane.Operation{
	{ID: "SendMessage", Method: http.MethodPost, Path: "/{namespace}/{queueOrTopic}/messages", Query: []string{"timeout"}, Body: "This is a message.", Media: "text/plain"},
	{ID: "PeekLockMessage", Method: http.MethodPost, Path: "/{namespace}/{queue}/messages/head", Query: []string{"timeout"}},
	{ID: "ReceiveAndDeleteMessage", Method: http.MethodDelete, Path: "/{namespace}/{queue}/messages/head", Query: []string{"timeout"}},
	{ID: "RenewLock", Method: http.MethodPost, Path: "/{namespace}/{queue}/messages/{sequenceNumber}/{lockToken}"},
	{ID: "UnlockMessage", Method: http.MethodPut, Path: "/{namespace}/{queue}/messages/{sequenceNumber}/{lockToken}"},
	{ID: "DeleteMessage", Method: http.MethodDelete, Path: "/{namespace}/{queue}/messages/{sequenceNumber}/{lockToken}"},
	{ID: "PeekLockSubscriptionMessage", Method: http.MethodPost, Path: "/{namespace}/{topic}/subscriptions/{subscription}/messages/head", Query: []string{"timeout"}},
	{ID: "ReceiveAndDeleteSubscriptionMessage", Method: http.MethodDelete, Path: "/{namespace}/{topic}/subscriptions/{subscription}/messages/head", Query: []string{"timeout"}},
	{ID: "RenewSubscriptionLock", Method: http.MethodPost, Path: "/{namespace}/{topic}/subscriptions/{subscription}/messages/{sequenceNumber}/{lockToken}"},
	{ID: "UnlockSubscriptionMessage", Method: http.MethodPut, Path: "/{namespace}/{topic}/subscriptions/{subscription}/messages/{sequenceNumber}/{lockToken}"},
	{ID: "DeleteSubscriptionMessage", Method: http.MethodDelete, Path: "/{namespace}/{topic}/subscriptions/{subscription}/messages/{sequenceNumber}/{lockToken}"},
}

// Operations is the number of described operations.
func Operations() int { return len(operations) }

// Reference describes the API for the reference page.
func Reference(base string) map[string]any {
	return dataplane.Reference("Service Bus messages", "runtime", base, "The runtime HTTP API of Azure Service Bus. Put $deadletterqueue before messages to receive from the dead-letter queue. "+strings.Join(Bounds, " "), operations)
}
