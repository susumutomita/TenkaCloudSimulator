# Azure Service Bus

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Queues, topics, subscriptions and rules hold and select real messages. They are kept across a restart with `--state`.

## Connect

1. Create a namespace and its queues, topics, subscriptions and rules through [Azure Resource Manager](azure-catalog.md) (`Microsoft.ServiceBus`, 2026-01-01). Topics need the tier Standard or Premium.
2. Use the [runtime HTTP API](https://learn.microsoft.com/en-us/rest/api/servicebus/service-bus-runtime-rest) at `http://127.0.0.1:<port>/_simulator/providers/azure-servicebus/<namespace>`. The simulator has no `<namespace>.servicebus.windows.net` name and returns no endpoint in the resource.
3. Send the header `X-Simulator-Token` in every request, and no `Authorization` header.

```sh
bus=http://127.0.0.1:4566/_simulator/providers/azure-servicebus/shop-1
curl -X POST "$bus/orders/messages" -H "X-Simulator-Token: $token" -H 'Content-Type: text/plain' \
  -H 'BrokerProperties: {"Label":"new","MessageId":"o-1"}' -H 'region: "eu"' -d 'order 1'
curl -i -X POST "$bus/orders/subscriptions/europe/messages/head?timeout=5" -H "X-Simulator-Token: $token" -d ''
```

**The official `azure-servicebus` clients do not work**, because they speak AMQP and the simulator opens no port for it. Connection strings, shared access signatures and Microsoft Entra tokens are refused with `401`: the simulator does not verify them, so it does not accept them either. Only the configured Azure owner (`--cloud-storage-owner`) may call. Any other identity gets `403` before the simulator looks for the namespace, and a request without a valid access token gets `401`.

## Operations

Every path starts with a queue or with `<topic>/subscriptions/<subscription>`. Add `/$deadletterqueue` to it for the dead-letter queue.

| Operation | Request |
| --- | --- |
| Send a message or a batch | `POST /<queue or topic>/messages` |
| Receive and lock (peek-lock) | `POST …/messages/head?timeout=<seconds>` |
| Receive and delete | `DELETE …/messages/head?timeout=<seconds>` |
| Complete a locked message | `DELETE …/messages/<sequence number or message ID>/<lock token>` |
| Abandon it (unlock) | `PUT …/messages/<sequence number or message ID>/<lock token>` |
| Renew its lock | `POST …/messages/<sequence number or message ID>/<lock token>` |

- **Properties**: `BrokerProperties` carries the broker properties as JSON. Any other header is a user property: text in quotation marks, a number, `true`, `false`, or a quoted HTTP date. A value in another form is refused, as in Azure.
- **Batches** use the type `application/vnd.microsoft.servicebus.json`.
- **Locks and redelivery**: a locked message is hidden until it is completed, abandoned, or its lock ends. Then the next receiver gets it with a higher `DeliveryCount`. After `maxDeliveryCount` deliveries it goes to the dead-letter queue with the reason `MaxDeliveryCountExceeded`.
- **Expiry**: the shorter one of `TimeToLive` and `defaultMessageTimeToLive` counts. An expired message is deleted, or dead-lettered with the reason `TTLExpiredException` if `deadLetteringOnMessageExpiration` is set. A locked message does not expire before its lock ends.
- **Duplicate detection** drops a message whose `MessageId` was sent within `duplicateDetectionHistoryTimeWindow`. The sender gets the usual `201`.
- **Schedule**: a message with `ScheduledEnqueueTimeUtc` in the future becomes available at that time with a new sequence number. The rules of a topic select it at that time, when a request reads one of the subscriptions.
- **Rules**: a subscription starts with the rule `$Default`, which selects everything. [SQL filters](https://learn.microsoft.com/en-us/azure/service-bus-messaging/service-bus-messaging-sql-filter), correlation filters, true and false filters, and [SQL actions](https://learn.microsoft.com/en-us/azure/service-bus-messaging/service-bus-messaging-sql-rule-action) work. The rules without an action give a subscription one copy together; each rule with an action gives a copy of its own with the property `RuleName`.
- **Counts**: reading a queue, topic or subscription through Azure Resource Manager returns the present numbers of messages.

Errors have the documented form `<Error><Code>…</Code><Detail>…</Detail></Error>`. The texts of the details are the simulator's own.

## Limits

Azure sets these [limits](https://learn.microsoft.com/en-us/azure/service-bus-messaging/service-bus-quotas) and the simulator applies them in every tier: 256 KB for a message, 64 KB for its properties, 32 KB for one property (both only in a batch, because all headers of a request together have at most 32 KB), 128 characters for a message ID and a session ID, 1,024 characters for a filter or an action, 32 statements in an action.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Messages of a queue or subscription, with scheduled and dead-lettered ones | 1,000 and 16 MiB |
| Messages of all queues and subscriptions | 10,000 and 64 MiB |
| Remembered message IDs for duplicate detection | 10,000 for an entity, 50,000 in total |
| Batch | 100 messages, 256 KB, 512 KiB as a request body |
| User properties of a message | 64 |
| Waiting time of a receiver (`timeout`) | 60 seconds; 5 seconds without `timeout` (Azure) |
| Work of the rules in a request | About 20 million steps. A request that sends more is refused with `403`; scheduled messages that are due wait for the next request. When a single scheduled message needs more, its filters count as failed |
| Receivers that wait at the same time | 16 |
| Queues, topics of a namespace; subscriptions of a topic; rules of a subscription | 100, 100; 50; 20 |
| Lock duration | 5 seconds to 5 minutes. Azure documents 1 minute as the shortest; the shorter time is for exercises |

A full queue or subscription answers `403`, and nothing of that request is stored. Times have the precision of a millisecond. Throughput, connections and the size in gigabytes of the tiers do not apply.

## What is different or refused

- Sessions, forwarding, transactions, deferral and transfer dead-letter queues do not exist. A queue may have `requiresSession` or `forwardTo` in its record, but then its messages are refused with `501`. A subscription cannot have them.
- The management API of a namespace (`$Resources`, entity descriptions in Atom) is refused with `501`. Use Azure Resource Manager.
- Authorization rules, access keys, network rules, private endpoints, geo-replication, partitioned throughput, customer-managed keys and messages over 256 KB do not exist.
- A namespace with `publicNetworkAccess` `Disabled` or `SecuredByPerimeter` answers `403` to every request for its messages, and Event Grid cannot deliver to it. The simulator has no private endpoint and no network security perimeter, so nothing reaches such a namespace. Reading and changing the resources still works.
- `disableLocalAuth` changes nothing, because a shared access signature gets `401` in every namespace. `minimumTlsVersion` is a stored setting without an effect. `autoDeleteOnIdle` other than "never" is refused, because nothing would be deleted.
- A user property comes back as an HTTP header, so names that HTTP or the simulator reserves are refused in a batch and are not taken from the headers of a request.
- `requiresDuplicateDetection`, `requiresSession` and `enablePartitioning` cannot be changed after creation, as in Azure. A `PUT` without them keeps their values; the documentation does not say what Azure does then.
- `EnqueuedSequenceNumber` is always 0.
- Deadlines (expiry, locks, schedules) are applied when a request needs them, not by a timer.
- Deleting an entity, its namespace or its resource group deletes its messages at once.
- The console shows the records. The [API reference](/_simulator/docs/azure-messaging.html) can send every request.

## Test

`test/e2e/azure_service_bus.py` creates the entities with the official management client and sends and receives over HTTP, with an expired lock, a restart and a second team.
