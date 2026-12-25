package arm

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/busrule"
)

const entityName = `^[A-Za-z0-9]([A-Za-z0-9._-]{0,258}[A-Za-z0-9])?$`

var serviceBus = &Provider{
	Namespace: "Microsoft.ServiceBus", APIVersion: "2026-01-01", Title: "Service Bus", Issues: catalogIssue,
	Types: []*ResourceType{messagingNamespace("Service Bus namespaces"), {
		Name: "namespaces/queues", Title: "Queues", Limit: 100, NamePattern: name(entityName),
		Generate: busEntity(map[string]any{"properties.messageCount": int64(0), "properties.sizeInBytes": int64(0),
			"properties.lockDuration": "PT1M", "properties.maxDeliveryCount": int64(10)}),
		Unsupported: map[string]string{"properties.maxMessageSizeInKilobytes": largeMessages},
		Check: func(c *Change) error {
			for _, field := range []string{"properties.forwardTo", "properties.forwardDeadLetteredMessagesTo"} {
				target := text(c.Document, field)
				if target == "" {
					continue
				}
				found := false
				for _, sibling := range c.Siblings {
					found = found || strings.EqualFold(text(sibling, "name"), target)
				}
				if !found || strings.EqualFold(target, c.Name) {
					return refuse("Member '%s' must name another existing queue in this namespace.", field)
				}
			}
			if err := oneName(c, "topics"); err != nil {
				return err
			}
			return busCheck(c, "Active", "Disabled", "SendDisabled", "ReceiveDisabled")
		},
		Form: []string{"properties.maxDeliveryCount", "properties.lockDuration", "properties.defaultMessageTimeToLive", "properties.deadLetteringOnMessageExpiration",
			"properties.requiresDuplicateDetection", "properties.requiresSession"},
		Defaults: map[string]any{"properties.maxDeliveryCount": int64(10)},
	}, {
		Name: "namespaces/topics", Title: "Topics", Limit: 100, NamePattern: name(entityName),
		Generate:    busEntity(map[string]any{"properties.subscriptionCount": int64(0), "properties.sizeInBytes": int64(0)}),
		Unsupported: map[string]string{"properties.maxMessageSizeInKilobytes": largeMessages},
		Check: func(c *Change) error {
			if strings.EqualFold(text(c.Parent, "sku.name"), "Basic") {
				return refuse("Topics cannot be created because the namespace '%s' is using the 'Basic' tier. They need the 'Standard' or 'Premium' tier.", text(c.Parent, "name"))
			}
			if err := oneName(c, "queues"); err != nil {
				return err
			}
			return busCheck(c, "Active", "Disabled", "SendDisabled")
		},
		Form: []string{"properties.defaultMessageTimeToLive", "properties.requiresDuplicateDetection"},
	}, {
		Name: "namespaces/topics/subscriptions", Title: "Subscriptions", Limit: 50, NamePattern: name(`^[A-Za-z0-9]([A-Za-z0-9._-]{0,48}[A-Za-z0-9])?$`),
		Generate: busEntity(map[string]any{"properties.messageCount": int64(0), "properties.lockDuration": "PT1M", "properties.maxDeliveryCount": int64(10)}),
		Unsupported: map[string]string{
			"properties.forwardTo":                           "messages are not forwarded.",
			"properties.forwardDeadLetteredMessagesTo":       "messages are not forwarded.",
			"properties.clientAffineProperties":              "client-affine subscriptions are for JMS, which is not simulated.",
			"properties.duplicateDetectionHistoryTimeWindow": "duplicate detection belongs to the topic.",
		},
		Check: func(c *Change) error {
			for _, field := range []string{"properties.requiresSession", "properties.isClientAffine"} {
				if on, _ := lookup(c.Document, field); on == true {
					return refuse("Member '%s' is not supported by the simulator.", field)
				}
			}
			return busCheck(c, "Active", "Disabled", "ReceiveDisabled")
		},
		Form: []string{"properties.maxDeliveryCount", "properties.lockDuration", "properties.defaultMessageTimeToLive", "properties.deadLetteringOnMessageExpiration",
			"properties.deadLetteringOnFilterEvaluationExceptions"},
		Defaults: map[string]any{"properties.maxDeliveryCount": int64(10)},
		First:    &FirstChild{Type: "namespaces/topics/subscriptions/rules", Name: "$Default", Body: func() map[string]any { return map[string]any{} }},
	}, {
		Name: "namespaces/topics/subscriptions/rules", Title: "Rules", Limit: 20, NamePattern: name(`^(\$Default|[A-Za-z0-9]([A-Za-z0-9._-]{0,48}[A-Za-z0-9])?)$`),
		Check: ruleCheck,
		Form: []string{"properties.filterType", "properties.sqlFilter.sqlExpression", "properties.action.sqlExpression", "properties.correlationFilter.correlationId",
			"properties.correlationFilter.label"},
	}},
	Bindings: slices.Concat(standard("namespaces", "Namespaces_CreateOrUpdate", "Namespaces_Get", "Namespaces_Update", "Namespaces_Delete", "Namespaces_ListByResourceGroup", "Namespaces_List", nil),
		busBindings("Queues", "ListByNamespace", "namespaces/queues"), busBindings("Topics", "ListByNamespace", "namespaces/topics"),
		busBindings("Subscriptions", "ListByTopic", "namespaces/topics/subscriptions"), busBindings("Rules", "ListBySubscriptions", "namespaces/topics/subscriptions/rules")),
	Bounds: []string{
		"Queues, topics, subscriptions and rules carry real messages through the separate HTTP API azure-servicebus. The message counts and sizes in these resources are live. No authorization rule, SAS key, connection string or AMQP endpoint exists.",
		"A subscription starts with the rule $Default, which selects every message. A rule has a SQL filter, a correlation filter or neither (every message), and an optional SQL action; both are checked when the rule is stored.",
		"Forwarding and sessions are records on a queue, whose messages are then refused; subscriptions refuse them. Partitioning, sessions and duplicate detection cannot change after creation; a PUT without them keeps them. autoDeleteOnIdle is refused unless it means never.",
		"Lock durations are 5 seconds to 5 minutes. Azure documents a minimum of 1 minute; the simulator allows less so that redelivery can be tried quickly.",
		"At most 100 queues and 100 topics in a namespace, 50 subscriptions in a topic and 20 rules in a subscription.",
		"Deleting a namespace, a topic or a subscription deletes everything below it, with the messages; every other operation is not implemented (HTTP 501).",
	},
}

const largeMessages = "messages have at most 256 KB."

// busEntity are the server fields of everything in a namespace that has messages.
func busEntity(more map[string]any) map[string]any {
	more["properties.createdAt"], more["properties.updatedAt"], more["properties.accessedAt"], more["properties.status"] = "$created", "$now", "$created", "Active"
	return more
}

func busBindings(group, list, typ string) []Binding {
	return []Binding{{Operation: group + "_CreateOrUpdate", Kind: Put, Type: typ}, {Operation: group + "_Get", Kind: Get, Type: typ}, {Operation: group + "_Delete", Kind: Delete, Type: typ},
		{Operation: group + "_" + list, Kind: List, Type: typ, Query: []string{"$skip", "$top"}}}
}

// oneName refuses a queue and a topic with the same path.
func oneName(c *Change, other string) error {
	taken, err := c.Exists(text(c.Parent, "id") + "/" + other + "/" + c.Name)
	if err == nil && taken {
		return fail(409, "Conflict", "The namespace already has an entity with the name '%s' under %s.", c.Name, other)
	}
	return err
}

// busCheck holds the rules that queues, topics and subscriptions share. The
// texts and limits are those of the resource manager exceptions and of the
// quotas in the Service Bus documentation.
func busCheck(c *Change, statuses ...string) error {
	if status := text(c.Document, "properties.status"); !slices.Contains(statuses, status) {
		return refuse("Member 'properties.status' must be one of %s.", strings.Join(statuses, ", "))
	}
	for _, field := range []string{"properties.enablePartitioning", "properties.requiresDuplicateDetection", "properties.requiresSession"} {
		if c.Previous == nil {
			break
		}
		now, _ := lookup(c.Document, field)
		before, _ := lookup(c.Previous, field)
		switch {
		case now == nil && before != nil:
			// A request that leaves it out must not turn it off.
			assign(c.Document, field, before)
		case (now == true) != (before == true):
			return fail(400, "PropertyChangeNotAllowed", "Changing property '%s' is not allowed.", field)
		}
	}
	for field, limits := range map[string][2]time.Duration{
		"properties.lockDuration":                        {5 * time.Second, 5 * time.Minute},
		"properties.duplicateDetectionHistoryTimeWindow": {20 * time.Second, 7 * 24 * time.Hour},
		"properties.defaultMessageTimeToLive":            {time.Second, math.MaxInt64},
		"properties.autoDeleteOnIdle":                    {math.MaxInt64, math.MaxInt64},
	} {
		value := text(c.Document, field)
		if d, ok := Duration(value); value != "" && (!ok || d < limits[0] || d > limits[1]) {
			if limits[0] == math.MaxInt64 {
				return refuse("Member '%s' is not supported by the simulator: idle entities are not deleted. Only the longest duration, P10675199DT2H48M5.4775807S, is accepted.", field)
			}
			return refuse("Member '%s' must be a duration between %s and %s.", field, limits[0], limits[1])
		}
	}
	premium := strings.EqualFold(text(c.Parent, "sku.name"), "Premium")
	if size, ok := number(c.Document, "properties.maxSizeInMegabytes"); ok && !premium && !slices.Contains([]int64{1024, 2048, 3072, 4096, 5120}, size) {
		return refuse("The specified value %d is invalid. The property MaxSizeInMegabytes must be one of the following values: 1024;2048;3072;4096;5120.", size)
	}
	if strings.EqualFold(text(c.Parent, "sku.name"), "Basic") {
		for _, field := range []string{"requiresDuplicateDetection", "requiresSession", "duplicateDetectionHistoryTimeWindow", "autoDeleteOnIdle", "enableExpress", "forwardTo"} {
			if value, _ := lookup(c.Document, "properties."+field); value != nil && value != false && value != "" {
				return refuse("The property '%s' can't be set because the namespace '%s' is using the 'Basic' tier. This operation is only supported in 'Standard' or 'Premium' tier.", field, text(c.Parent, "name"))
			}
		}
		if d, _ := Duration(text(c.Document, "properties.defaultMessageTimeToLive")); d > 14*24*time.Hour {
			return refuse("Member 'properties.defaultMessageTimeToLive' is at most 14 days in the 'Basic' tier.")
		}
	}
	return rangeCheck(c, "properties.maxDeliveryCount", 1, 2000)
}

// ruleCheck fills in the filter that Azure uses when a rule has none, and
// refuses a filter or an action that cannot run.
func ruleCheck(c *Change) error {
	_, correlation := lookup(c.Document, "properties.correlationFilter")
	_, sql := lookup(c.Document, "properties.sqlFilter")
	kind := text(c.Document, "properties.filterType")
	switch {
	case kind == "" && correlation && !sql:
		kind = "CorrelationFilter"
	case kind == "":
		kind = "SqlFilter"
	}
	if correlation && sql || correlation != (kind == "CorrelationFilter") {
		return refuse("A rule has a sqlFilter with the filterType SqlFilter, or a correlationFilter with the filterType CorrelationFilter.")
	}
	assign(c.Document, "properties.filterType", kind)
	if kind == "SqlFilter" {
		if text(c.Document, "properties.sqlFilter.sqlExpression") == "" {
			assign(c.Document, "properties.sqlFilter.sqlExpression", "1=1")
		}
		assign(c.Document, "properties.sqlFilter.compatibilityLevel", int64(20))
	}
	properties, _ := c.Document["properties"].(map[string]any)
	if _, err := busrule.Compile(c.Name, properties); err != nil {
		return refuse("The rule is invalid: %s", err)
	}
	return nil
}
