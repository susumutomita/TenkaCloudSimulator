# Azure Event Grid

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Topics deliver events to other services of the simulator, and namespace topics keep events until a subscriber takes them. Events that wait are kept across a restart with `--state`.

## Connect

1. Create the topics, namespaces and event subscriptions through [Azure Resource Manager](azure-catalog.md) (`Microsoft.EventGrid`, 2025-02-15).
2. Send events to `http://127.0.0.1:<port>/_simulator/providers/azure-eventgrid` with the paths below. The simulator has no `<topic>.<region>.eventgrid.azure.net` name, and the resources return no endpoint.
3. Send the header `X-Simulator-Token` in every request, and no `Authorization`, `aeg-sas-key` or `aeg-sas-token` header.

| Operation | Request |
| --- | --- |
| Publish to a topic | `POST /topics/<topic>/api/events?api-version=2018-01-01` |
| Publish to a namespace topic | `POST /namespaces/<namespace>/topics/<topic>:publish?api-version=2024-06-01` |
| Receive and lock events | `POST /namespaces/<namespace>/topics/<topic>/eventsubscriptions/<name>:receive?api-version=2024-06-01&maxEvents=<1–100>&maxWaitTime=<10–120>` |
| Acknowledge, release, reject, renew the lock | The same path with `:acknowledge`, `:release`, `:reject` or `:renewLock`, and the body `{"lockTokens": ["…"]}` |

**No key works.** The simulator has no access keys and verifies no shared access signature and no Microsoft Entra token, so it refuses them with `401` instead of ignoring them. Only the configured Azure owner (`--cloud-storage-owner`) may call. Any other identity gets `403` before the simulator looks for the topic.

The official Python clients (`azure-eventgrid`) work with these two changes:

```python
from azure.core.credentials import AzureKeyCredential
from azure.eventgrid import EventGridConsumerClient, EventGridPublisherClient
from azure.core.pipeline.policies import HeadersPolicy

base = 'http://127.0.0.1:4566/_simulator/providers/azure-eventgrid'
local = {'X-Simulator-Token': token}

# A topic: the client insists on a key, so a hook removes the header again.
publisher = EventGridPublisherClient(f'{base}/topics/shop/api/events', AzureKeyCredential('unused'))
publisher.send(events, headers=local, raw_request_hook=lambda r: r.http_request.headers.pop('aeg-sas-key'))

# A namespace: a policy of your own takes the place of the key.
consumer = EventGridConsumerClient(f'{base}/namespaces/shop-events', AzureKeyCredential('unused'), namespace_topic='orders',
                                   subscription='desk', authentication_policy=HeadersPolicy(local))
```

## Events

- A topic takes the [Event Grid schema](https://learn.microsoft.com/en-us/azure/event-grid/event-schema) or, with `inputSchema` `CloudEventSchemaV1_0`, [CloudEvents 1.0](https://learn.microsoft.com/en-us/azure/event-grid/cloud-event-schema). A namespace topic takes CloudEvents. CloudEvents come as one event, as a batch, or in the binary content mode with `ce-` headers.
- An event of the Event Grid schema needs `id`, `subject`, `eventType`, `eventTime` and `data`. The topic adds `topic` and `metadataVersion`. The simulator refuses members outside the schema.
- An event subscription can deliver events of the Event Grid schema as CloudEvents. Then `topic` becomes `source`, `eventType` becomes `type`, `eventTime` becomes `time`, and `dataVersion` becomes the extension `dataversion`; the last name is the simulator's own choice. The other direction is refused, as in Azure. Without `eventDeliverySchema` the events keep the schema of the topic.
- The answer comes after the event is stored for every event subscription that selects it. An event that no event subscription selects is dropped, and the publisher is not told.

## Filters

Event types, the beginning and end of the subject, and all [operators](https://learn.microsoft.com/en-us/azure/event-grid/event-filtering) of the advanced filters work: `NumberIn`, `NumberNotIn`, `NumberLessThan`, `NumberGreaterThan`, `NumberLessThanOrEquals`, `NumberGreaterThanOrEquals`, `NumberInRange`, `NumberNotInRange`, `BoolEquals`, `StringContains`, `StringBeginsWith`, `StringEndsWith`, `StringIn`, `StringNotContains`, `StringNotBeginsWith`, `StringNotEndsWith`, `StringNotIn`, `IsNullOrUndefined` and `IsNotNull`. The documented limits apply: 25 filters and 25 values in an event subscription, and 512 characters in a value.

Text is compared without regard to case. `enableAdvancedFilteringOnArrays` makes a filter look into arrays; a namespace topic always does. The names of members in `data` are case-sensitive. A key without a value matches `NumberNotIn`, `StringNotIn` and `IsNullOrUndefined` as documented, and `NumberNotInRange` as the simulator's own choice.

## Delivery from a topic

| Destination | What arrives |
| --- | --- |
| `StorageQueue` | One message in the Queue Storage of the simulator (`/_simulator/providers/azure-queue/tenkacloudlocal`) for each event: the event as JSON, in base64. `queueMessageTimeToLiveInSeconds` is applied |
| `ServiceBusQueue`, `ServiceBusTopic` | One [Service Bus](azure-service-bus.md) message for each event, with the event as its body, the documented `aeg-` properties and up to 10 delivery attributes. The message ID stays the same in every attempt, so duplicate detection works |

That the body is a single event and not an array, and that a queue message is in base64, is the simulator's own choice; the documentation does not say it.

The resource ID of the storage account is `/subscriptions/00000000-0000-4000-8000-000000000001/resourceGroups/<any>/providers/Microsoft.Storage/storageAccounts/<name>` with the name of the simulator's own account, `tenkacloudlocal`. The simulator delivers with the authority of the configured owner, who is also the only one who can create an event subscription.

A delivery that fails is tried again after 10 seconds, 30 seconds, 1, 5, 10 and 30 minutes, 1, 3 and 6 hours, and then every 12 hours, as [documented](https://learn.microsoft.com/en-us/azure/event-grid/delivery-and-retry). A missing queue, a disabled queue and a full queue wait at least 5 minutes. An event that is too large and a request that is refused for good are not tried again. `maxDeliveryAttempts` (1–30) and `eventTimeToLiveInMinutes` (1–1,440) end the attempts; the time to live is looked at when the next attempt is due.

With `deadLetterDestination`, an event that could not be delivered is written to Blob Storage of the simulator as `<container>/<NAME OF THE EVENT SUBSCRIPTION>/<year>/<month>/<day>/<hour>/<id>.json`: an array with the event and the documented members `deadLetterReason`, `deliveryAttempts`, `lastDeliveryOutcome`, `publishTime` and `lastDeliveryAttemptTime`. The reason `MaxDeliveryAttemptsExceeded` is documented; `TimeToLiveExceeded` and `NotRetried` are the simulator's own. When the container does not exist, the event is dropped. When Blob Storage cannot take it, the simulator tries for 4 hours. Without `deadLetterDestination` the event is dropped. A dropped event leaves a line in the log of the simulator.

An event whose delivery fails because of a defect of the simulator is dropped with a line in the log, so that it holds up neither the other events nor the next start.

An event can arrive twice when the simulator stops during a delivery.

## Receiving from a namespace topic

An event subscription with the delivery mode `Queue` keeps the events that it selects. `:receive` locks up to `maxEvents` events for `receiveLockDurationInSeconds` (60–300) and waits for `maxWaitTime` when there is none. An event whose lock ends, or that is released, can be received again with a higher `deliveryCount`. `releaseDelayInSeconds` is 0, 10, 60, 600 or 3,600. After `maxDeliveryCount` (1–10) deliveries, after `eventTimeToLive`, and when it is rejected, the event is **deleted**: Azure can dead-letter it, which needs a managed identity that the simulator does not have.

## Limits

| Item | Limit |
| --- | --- |
| Request, and one event | 1 MB (Azure) |
| Depth of the arrays and objects in `data` | 100 levels |
| Events of a request | 1,000 for a namespace topic (Azure), 5,000 for a topic |
| Events of an event subscription | 5,000 and 16 MiB |
| Events of all event subscriptions | 20,000 and 64 MiB |
| Value of an attribute or of a member of the Event Grid schema other than `data` | 4,096 bytes |
| Lock tokens of a request | 1,000 |
| Receivers that wait at the same time | 16 |
| Topics; namespaces; topics of a namespace; event subscriptions of a topic | 100; 50; 100; 100 |

Rows without "(Azure)" are the simulator's own. A publish that does not fit is refused as a whole with `429`.

## What is different or refused

- Destinations outside the simulator: `WebHook`, `EventHub`, `HybridConnection`, `AzureFunction`, `MonitorAlert`, `NamespaceTopic`, and the delivery mode `Push` of a namespace topic.
- `deliveryWithResourceIdentity`, `deadLetterWithResourceIdentity` and `deadLetterDestinationWithResourceIdentity`, because no access of a managed identity is checked.
- `CustomEventSchema`, `inputSchemaMapping`, `expirationTimeUtc`, MQTT (`topicSpacesConfiguration`), custom domains, private endpoints, and delivery attributes whose `isSecret` is `true`.
- Access keys, domains, system topics, partner topics and event subscriptions of other resources (`EventSubscriptions_*`) answer `501`. No resource of the simulator sends events by itself.
- There is no random delay in the schedule of the attempts, no probation, no batch and no wait of 5 minutes before the dead letter.
- A topic or namespace with `publicNetworkAccess` `Disabled` answers `403` to every request for its events. The simulator has no private endpoint, so nothing reaches it. One with `inboundIpRules` answers `403` too, as Azure does for an address outside the rules: the simulator does not evaluate the ranges, and no rule lets a local caller in.
- A Service Bus namespace with `publicNetworkAccess` `Disabled` refuses the deliveries as well. The outcome is `Forbidden`, and the event is not tried again.
- `disableLocalAuth` changes nothing, because access keys and shared access signatures get `401` everywhere. The TLS version, `eventTypeInfo` and `labels` are stored settings without an effect.
- Errors have the documented form `{"error": {"code": "…", "message": "…"}}`. The texts are the simulator's own.
- Deleting an event subscription, its topic or its resource group deletes the events at once.

## Test

`test/e2e/azure_event_grid.py` publishes and receives with the official clients, with three destinations, a dead letter, a restart and a second team.
