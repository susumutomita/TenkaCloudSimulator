# Google Cloud Pub/Sub

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). A topic hands every published message to its subscriptions. A subscription delivers a message to whoever pulls, and delivers it again until it is acknowledged. Deadlines, redelivery, ordering keys, filters, dead letters, seeks and snapshots change stored messages, for real.

The endpoint is `/_simulator/providers/gcp/pubsub/v1/`. Names, members and defaults follow `pubsub.v1`, revision 20260716, of `google-api-python-client` 2.199.0 and the [REST reference](https://docs.cloud.google.com/pubsub/docs/reference/rest). The simulator serves HTTP and JSON only. The Google client libraries use gRPC by default; the generated clients also have a REST transport, for example `pubsub_v1.services.subscriber.SubscriberClient(transport="rest")` in Python.

## Operations

| Method | Google IAM permission |
| --- | --- |
| `projects.topics.create`, `get`, `list`, `delete` | `pubsub.topics.create`, `get`, `list`, `delete` |
| `projects.topics.patch` | `pubsub.topics.update` |
| `projects.topics.publish` | `pubsub.topics.publish` |
| `projects.topics.subscriptions.list`, `projects.topics.snapshots.list` | `pubsub.topics.get` |
| `projects.subscriptions.create`, `get`, `list`, `delete` | `pubsub.subscriptions.create`, `get`, `list`, `delete` |
| `projects.subscriptions.patch` | `pubsub.subscriptions.update` |
| `projects.subscriptions.pull`, `acknowledge`, `modifyAckDeadline`, `seek` | `pubsub.subscriptions.consume` |
| `projects.subscriptions.detach` | `pubsub.topics.detachSubscription` |
| `projects.snapshots.create`, `get`, `list`, `delete` | `pubsub.snapshots.create`, `get`, `list`, `delete` |
| `projects.snapshots.patch` | `pubsub.snapshots.update` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the resource. In Google Cloud some methods need a second permission as well, for example `pubsub.topics.attachSubscription` on the topic of a new subscription. See the [access control guide](https://docs.cloud.google.com/pubsub/docs/access-control).

## Publish and receive

```sh
base=$ENDPOINT/_simulator/providers/gcp/pubsub/v1/projects/tenkacloud-local
send() { curl -sS -X "$1" "$base/$2" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d "$3"; }
send PUT topics/orders '{}'
send PUT subscriptions/worker '{"topic":"projects/tenkacloud-local/topics/orders"}'
send POST topics/orders:publish '{"messages":[{"data":"aGVsbG8="}]}'
send POST subscriptions/worker:pull '{"maxMessages":10}'
send POST subscriptions/worker:acknowledge '{"ackIds":["ACK_ID"]}'
```

- A subscription receives what is published after it was created. A message that no subscription, snapshot or topic retention holds is not stored; the publisher still gets an ID.
- `pull` returns messages in the order of publication, at most 1,000 messages and 10 MB. Without any it waits for up to 10 seconds, or answers at once with `returnImmediately`. At most 32 pulls wait at the same time; one more answers at once.
- A message that is not acknowledged before its deadline is available again. An ack ID ends with its deadline. The [reference](https://docs.cloud.google.com/pubsub/docs/reference/rest/v1/projects.subscriptions/acknowledge) says that a later acknowledgment "may succeed"; here it changes nothing and still returns success.
- `modifyAckDeadline` with `0` makes the message available again, after the backoff of the retry policy.
- There is no work in the background. Each request first applies the deadlines and expirations up to its own time, so nothing is lost while the simulator is stopped. With `--state`, everything stays after a restart.

| Setting | What it does |
| --- | --- |
| `retryPolicy` | A failed message waits for `minimumBackoff`, twice as long after each further failure, up to `maximumBackoff`. The doubling is a choice of the simulator: the guide says only that the backoff is exponential. Without a policy the message is available at once |
| `deadLetterPolicy` | After `maxDeliveryAttempts` failed deliveries the message moves to the dead-letter topic with the [attributes of its source](https://docs.cloud.google.com/pubsub/docs/handling-failures). `deliveryAttempt` counts exactly here; Google calls it approximate. The topic must exist when the policy is set and differ from the topic of the subscription. If it was deleted or is full, the message stays and is delivered again. Of several messages, it takes the first ones that fit |
| `enableMessageOrdering` | Messages with the same `orderingKey` come in the order of publication. Nothing passes a message that is still outstanding. After a failure, all that follows it under the key comes again. An early acknowledgment of a later message counts after the ones before it |
| `filter` | The [filter language](https://docs.cloud.google.com/pubsub/docs/subscription-message-filter): `attributes:KEY`, `attributes.KEY = "V"`, `!=`, `hasPrefix(attributes.KEY, "V")`, `NOT`, `-`, `AND`, `OR` and parentheses. A message that does not match counts as acknowledged |
| `enableExactlyOnceDelivery` | An acknowledgment or a change of a deadline that is too late returns `400 INVALID_ARGUMENT`. The details map each such ack ID to `PERMANENT_FAILURE_INVALID_ACK_ID`, which the Python client reads. The other IDs of the request take effect |
| `retainAckedMessages`, `messageRetentionDuration` | Which messages `seek` can bring back, and how long a message is kept at most |
| `expirationPolicy` | A subscription that nobody uses is deleted after `ttl`, 31 days by default. An empty policy means never |

`seek` with a time makes the messages published before it acknowledged and the others unacknowledged. `seek` with a snapshot restores the unacknowledged messages of the snapshot and adds all that was published after it. A seek resets the delivery attempts and the backoff. A snapshot expires seven days after its oldest unacknowledged message was published, and is refused when that is less than an hour away. In Google Cloud a seek takes effect gradually; here it is complete when the request returns.

Deleting a topic keeps its subscriptions with their messages. Their topic is then `_deleted-topic_`.

## Limits

| Item | Limit |
| --- | --- |
| Publish request | 1,000 messages and 10 MB, all with the same ordering key ([quota](https://docs.cloud.google.com/pubsub/quotas)) |
| Attributes of a message | 100, with keys of 256 bytes and values of 1,024 bytes (quota) |
| Ordering key | 1,024 bytes (quota) |
| Request of acknowledgments | 512 KiB (quota) |
| Topics, subscriptions, snapshots | 100, 100 and 50 |
| Attached subscriptions of a topic | 20 |
| Messages held for a topic | 2,000 messages and 16 MiB |
| Messages held for the project | 10,000 messages and 64 MiB |

The limits without "quota" are choices of the simulator. Each subscription refers to the same stored copy of a message. A publish request over a limit returns `429 RESOURCE_EXHAUSTED` and stores nothing.

## What is refused

A member that the simulator does not serve returns `400 INVALID_ARGUMENT` with its path:

- `pushConfig` with content, `bigqueryConfig`, `cloudStorageConfig` and `bigtableConfig`. The simulator sends nothing out. An empty `pushConfig` means pull and is accepted.
- `messageTransforms`, `ingestionDataSourceSettings`, `schemaSettings`, `messageStoragePolicy`, `kmsKeyName` and `tags`.
- `enableExactlyOnceDelivery` together with `enableMessageOrdering`.
- The names of the protocol buffers, such as `ack_ids`. Google Cloud also takes those; the simulator takes the names of the reference, such as `ackIds`.
- The query parameters that all Google APIs share, such as `fields`, `key` and `quotaUser`. Of them, the simulator takes only `prettyPrint` and the JSON formats of `alt`.

These methods return `501 UNIMPLEMENTED`:

| Methods | Why |
| --- | --- |
| `subscriptions.modifyPushConfig` | There are only pull subscriptions |
| `schemas.*` | No message is checked against a schema |
| `getIamPolicy`, `setIamPolicy`, `testIamPermissions` | Google IAM is not evaluated |

`StreamingPull` exists only in gRPC, so the subscriber of the high-level client libraries does not work here. Use `pull`.

The [API reference](/_simulator/docs/gcp-pubsub.html) can send the same requests.
