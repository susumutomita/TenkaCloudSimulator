package arm

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/busrule"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/eventfilter"
)

const (
	cloudEvents = "CloudEventSchemaV1_0"
	gridEvents  = "EventGridSchema"
	noIdentity  = "the simulator does not check the access of a managed identity."
	noExpiry    = "event subscriptions do not end by themselves."
)

var eventGrid = &Provider{
	Namespace: "Microsoft.EventGrid", APIVersion: "2025-02-15", Title: "Event Grid", Issues: catalogIssue,
	Types: []*ResourceType{{
		Name: "topics", Title: "Event Grid topics", Limit: 100, GlobalName: true, NamePattern: name(`^[A-Za-z0-9-]{3,50}$`),
		Unsupported: map[string]string{"properties.inputSchemaMapping": "events have the Event Grid schema or the CloudEvents schema."},
		Check: func(c *Change) error {
			before := text(c.Previous, "properties.inputSchema")
			schema := fallback(c, "properties.inputSchema", cmp.Or(before, gridEvents))
			if schema != gridEvents && schema != cloudEvents {
				return refuse("Member 'properties.inputSchema' must be %s or %s in the simulator.", gridEvents, cloudEvents)
			}
			if before != "" && before != schema {
				return fail(400, "PropertyChangeNotAllowed", "Changing property 'properties.inputSchema' is not allowed.")
			}
			fallback(c, "properties.publicNetworkAccess", "Enabled")
			return nil
		},
		Form: []string{"properties.inputSchema"}, Defaults: map[string]any{"properties.inputSchema": gridEvents},
	}, {
		Name: "topics/eventSubscriptions", Title: "Event subscriptions", Limit: 100, NamePattern: name(`^[A-Za-z0-9-]{3,64}$`), FlatPatch: true,
		Unsupported: map[string]string{
			"properties.deliveryWithResourceIdentity":   noIdentity,
			"properties.deadLetterWithResourceIdentity": noIdentity,
			"properties.expirationTimeUtc":              noExpiry,
		},
		Check: pushCheck,
	}, {
		Name: "namespaces", Title: "Event Grid namespaces", Limit: 50, GlobalName: true, NamePattern: name(`^[A-Za-z0-9-]{3,50}$`),
		Unsupported: map[string]string{
			"properties.topicSpacesConfiguration":   "MQTT is not simulated.",
			"properties.privateEndpointConnections": "private endpoints are not in the catalog.",
			"properties.topicsConfiguration":        "custom domains need a certificate, which the simulator never stores.",
		},
		Check: func(c *Change) error {
			fallback(c, "sku.name", "Standard")
			fallback(c, "properties.publicNetworkAccess", "Enabled")
			if _, set := number(c.Document, "sku.capacity"); !set {
				assign(c.Document, "sku.capacity", int64(1))
			}
			return rangeCheck(c, "sku.capacity", 1, 20)
		},
	}, {
		Name: "namespaces/topics", Title: "Namespace topics", Limit: 100, NamePattern: name(`^[A-Za-z0-9-]{3,50}$`),
		Check: func(c *Change) error {
			fallback(c, "properties.publisherType", "Custom")
			fallback(c, "properties.inputSchema", cloudEvents)
			if _, set := number(c.Document, "properties.eventRetentionInDays"); !set {
				assign(c.Document, "properties.eventRetentionInDays", int64(1))
			}
			days, _ := number(c.Document, "properties.eventRetentionInDays")
			for _, s := range c.Children["namespaces/topics/eventSubscriptions"] {
				if ttl, _ := Duration(text(s, "properties.deliveryConfiguration.queue.eventTimeToLive")); ttl > time.Duration(days)*24*time.Hour {
					return refuse("The event subscription '%s' keeps events for longer than 'properties.eventRetentionInDays'.", text(s, "name"))
				}
			}
			return rangeCheck(c, "properties.eventRetentionInDays", 1, 7)
		},
		Form: []string{"properties.eventRetentionInDays"}, Defaults: map[string]any{"properties.eventRetentionInDays": int64(1)},
	}, {
		Name: "namespaces/topics/eventSubscriptions", Title: "Queue event subscriptions", Limit: 100, NamePattern: name(`^[A-Za-z0-9-]{3,50}$`),
		Unsupported: map[string]string{
			"properties.deliveryConfiguration.push":                                            "the simulator has no Event Hubs or webhook to push to. Use the delivery mode Queue.",
			"properties.deliveryConfiguration.queue.deadLetterDestinationWithResourceIdentity": noIdentity,
			"properties.expirationTimeUtc":                                                     noExpiry,
		},
		Check: pullCheck,
		Form: []string{"properties.deliveryConfiguration.deliveryMode", "properties.deliveryConfiguration.queue.receiveLockDurationInSeconds",
			"properties.deliveryConfiguration.queue.maxDeliveryCount", "properties.deliveryConfiguration.queue.eventTimeToLive"},
		Defaults: map[string]any{"properties.deliveryConfiguration.deliveryMode": "Queue"},
	}},
	Bindings: slices.Concat(
		standard("topics", "Topics_CreateOrUpdate", "Topics_Get", "Topics_Update", "Topics_Delete", "Topics_ListByResourceGroup", "Topics_ListBySubscription",
			map[string][]string{"Topics_ListByResourceGroup": {"$top"}, "Topics_ListBySubscription": {"$top"}}),
		gridBindings("TopicEventSubscriptions", "List", "topics/eventSubscriptions"),
		standard("namespaces", "Namespaces_CreateOrUpdate", "Namespaces_Get", "Namespaces_Update", "Namespaces_Delete", "Namespaces_ListByResourceGroup", "Namespaces_ListBySubscription",
			map[string][]string{"Namespaces_ListByResourceGroup": {"$top"}, "Namespaces_ListBySubscription": {"$top"}}),
		gridBindings("NamespaceTopics", "ListByNamespace", "namespaces/topics"),
		gridBindings("NamespaceTopicEventSubscriptions", "ListByNamespaceTopic", "namespaces/topics/eventSubscriptions")),
	Bounds: []string{
		"Events are published and received through the separate HTTP API azure-eventgrid. No endpoint, access key, shared access signature or Entra ID token exists.",
		"An event subscription of a topic delivers to Queue Storage of the simulator, or to a Service Bus queue or topic of this catalog. Webhooks, Event Hubs, Relay, Azure Functions, monitor alerts and namespace topics are refused, because nothing is sent outside. Undelivered events can go to a container of Blob Storage of the simulator.",
		"The storage account is not a resource of this catalog: use its name with this subscription and any resource group. A destination must exist when the event subscription is stored, except for a queue or container, whose absence shows when an event is delivered.",
		"An event subscription of a namespace topic has the delivery mode Queue. Push, dead-lettering with a managed identity, MQTT, custom domains, domains, system topics and partner topics are refused or not implemented (HTTP 501).",
		"A topic or namespace with publicNetworkAccess Disabled or with inboundIpRules refuses every event: no network rule lets a local caller in. disableLocalAuth, the TLS version, eventTypeInfo and labels are records without effect.",
		"The form that puts event subscriptions below any other resource (EventSubscriptions_*) is not implemented (HTTP 501). Use the operations of the topic.",
		"At most 100 topics, 50 namespaces, 100 topics in a namespace and 100 event subscriptions of a topic.",
	},
}

// fallback fills in the value that Azure uses for an absent member.
func fallback(c *Change, field, value string) string {
	if given := text(c.Document, field); given != "" {
		return given
	}
	assign(c.Document, field, value)
	return value
}

func gridBindings(group, list, typ string) []Binding {
	return []Binding{{Operation: group + "_CreateOrUpdate", Kind: Put, Type: typ}, {Operation: group + "_Get", Kind: Get, Type: typ}, {Operation: group + "_Update", Kind: Patch, Type: typ},
		{Operation: group + "_Delete", Kind: Delete, Type: typ}, {Operation: group + "_" + list, Kind: List, Type: typ, Query: []string{"$top"}}}
}

// pushCheck checks an event subscription of a topic.
func pushCheck(c *Change) error {
	assign(c.Document, "properties.topic", text(c.Parent, "id"))
	schema := fallback(c, "properties.eventDeliverySchema", text(c.Parent, "properties.inputSchema"))
	if schema == "CustomInputSchema" {
		return refuse("Member 'properties.eventDeliverySchema' must be %s or %s in the simulator.", gridEvents, cloudEvents)
	}
	if text(c.Parent, "properties.inputSchema") == cloudEvents && schema != cloudEvents {
		return refuse("The topic takes CloudEvents, which cannot be delivered in the Event Grid schema. Set 'properties.eventDeliverySchema' to %s.", cloudEvents)
	}
	for field, limit := range map[string]int64{"properties.retryPolicy.maxDeliveryAttempts": 30, "properties.retryPolicy.eventTimeToLiveInMinutes": 1440} {
		if _, set := number(c.Document, field); !set {
			assign(c.Document, field, limit)
		}
		if err := rangeCheck(c, field, 1, limit); err != nil {
			return err
		}
	}
	if err := destinationCheck(c); err != nil {
		return err
	}
	if id := text(c.Document, "properties.deadLetterDestination.properties.resourceId"); present(c.Document, "properties.deadLetterDestination") {
		if err := storageCheck(c, id); err != nil {
			return err
		}
		if text(c.Document, "properties.deadLetterDestination.properties.blobContainerName") == "" {
			return refuse("Member 'properties.deadLetterDestination.properties.blobContainerName' is required.")
		}
	}
	return filterCheck(c, "properties.filter", false)
}

func destinationCheck(c *Change) error {
	const at = "properties.destination.properties."
	id := text(c.Document, at+"resourceId")
	switch kind := text(c.Document, "properties.destination.endpointType"); kind {
	case "":
		return refuse("Member 'properties.destination' is required.")
	case "StorageQueue":
		if text(c.Document, at+"queueName") == "" {
			return refuse("Member '%squeueName' is required.", at)
		}
		if ttl, set := number(c.Document, at+"queueMessageTimeToLiveInSeconds"); set && ttl != -1 && (ttl < 1 || ttl > 7*86400) {
			return refuse("Member '%squeueMessageTimeToLiveInSeconds' must be -1 or between 1 and 604800.", at)
		}
		return storageCheck(c, id)
	case "ServiceBusQueue", "ServiceBusTopic":
		segments := strings.Split(strings.ToLower(id), "/")
		if len(segments) != 11 || segments[6] != "microsoft.servicebus" || segments[7] != "namespaces" || segments[9] != map[string]string{"ServiceBusQueue": "queues", "ServiceBusTopic": "topics"}[kind] {
			return refuse("Member '%sresourceId' must be the ID of the destination of the type %s.", at, kind)
		}
		if found, err := c.Exists(id); err != nil || !found {
			return missing(err, id)
		}
		mappings, _ := lookup(c.Document, at+"deliveryAttributeMappings")
		return mappingCheck(mappings)
	default:
		return refuse("The destination type '%s' is not supported by the simulator, which sends nothing outside. Use StorageQueue, ServiceBusQueue or ServiceBusTopic.", kind)
	}
}

func missing(err error, id string) error {
	if err != nil {
		return err
	}
	return refuse("The resource '%.200s' was not found in the simulator.", id)
}

func storageCheck(c *Change, id string) error {
	if !strings.Contains(strings.ToLower(id), "/providers/microsoft.storage/storageaccounts/") {
		return refuse("The destination needs the resource ID of a storage account.")
	}
	if found, err := c.Exists(id); err != nil || !found {
		return missing(err, id)
	}
	return nil
}

// mappingCheck checks the properties that are added to a Service Bus message.
func mappingCheck(value any) error {
	mappings, _ := value.([]any)
	if len(mappings) > 10 {
		return refuse("An event subscription has at most 10 delivery attributes.")
	}
	seen := map[string]bool{}
	for _, value := range mappings {
		m, _ := value.(map[string]any)
		name, field, fixed := text(m, "name"), text(m, "properties.sourceField"), text(m, "properties.value")
		lower := strings.ToLower(name)
		if name == "" || len(name) > 128 || seen[lower] || strings.HasPrefix(lower, "aeg-") {
			return refuse("A delivery attribute needs a name of its own with 1 to 128 characters that does not start with 'aeg-'.")
		}
		seen[lower] = true
		if err := busrule.PropertyName(name); err != nil {
			return refuse("The delivery attribute cannot be used: %s.", err)
		}
		if secret, _ := lookup(m, "properties.isSecret"); secret == true {
			return refuse("The delivery attribute '%s' would carry a secret; the simulator never accepts or stores secret values.", name)
		}
		if (text(m, "type") == "Dynamic") != (field != "") || len(field) > 512 || len(fixed) > 4096 {
			return refuse("The delivery attribute '%s' needs a value with at most 4,096 characters, or a sourceField if its type is Dynamic.", name)
		}
	}
	if seen["sessionid"] && seen["messageid"] {
		return refuse("Only one of the delivery attributes SessionId and MessageId can be set.")
	}
	return nil
}

// pullCheck checks an event subscription of a namespace topic.
func pullCheck(c *Change) error {
	const at = "properties.deliveryConfiguration."
	if mode := text(c.Document, at+"deliveryMode"); mode != "Queue" {
		return refuse("Member '%sdeliveryMode' must be Queue in the simulator.", at)
	}
	fallback(c, "properties.eventDeliverySchema", cloudEvents)
	for field, limits := range map[string][3]int64{"queue.receiveLockDurationInSeconds": {60, 60, 300}, "queue.maxDeliveryCount": {10, 1, 10}} {
		if _, set := number(c.Document, at+field); !set {
			assign(c.Document, at+field, limits[0])
		}
		if err := rangeCheck(c, at+field, limits[1], limits[2]); err != nil {
			return err
		}
	}
	days, _ := number(c.Parent, "properties.eventRetentionInDays")
	retention := time.Duration(days) * 24 * time.Hour
	if text(c.Document, at+"queue.eventTimeToLive") == "" {
		assign(c.Document, at+"queue.eventTimeToLive", "P"+strconv.FormatInt(days, 10)+"D")
	}
	if ttl, ok := Duration(text(c.Document, at+"queue.eventTimeToLive")); !ok || ttl < time.Minute || ttl > retention {
		return refuse("Member '%squeue.eventTimeToLive' must be a duration between PT1M and the retention of the topic, %d days.", at, days)
	}
	return filterCheck(c, "properties.filtersConfiguration", true)
}

func filterCheck(c *Change, field string, namespace bool) error {
	value, _ := lookup(c.Document, field)
	filter, _ := value.(map[string]any)
	if _, err := eventfilter.Compile(filter, namespace); err != nil {
		return refuse("Member '%s' is invalid: %s.", field, err)
	}
	return nil
}
