# Google Cloud Tasks

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). A queue holds tasks and sends each to the simulated [App Engine](gcp-appengine.md) application of the project. The deployed Python version really receives the request. A task ends when a reply is a success, a status from 200 to 299. Until then the queue sends it again, with the waits and limits of its retry settings.

The endpoint is `/_simulator/providers/gcp/cloudtasks/v2/`. Names, members and defaults follow `cloudtasks.v2`, revision 20260609, of `google-api-python-client` 2.199.0 and the [REST reference](https://docs.cloud.google.com/tasks/docs/reference/rest). The simulator serves HTTP and JSON only, no gRPC.

## Operations

| Method | Google IAM permission |
| --- | --- |
| `projects.locations.get`, `list` | `cloudtasks.locations.get`, `list` |
| `projects.locations.queues.create`, `get`, `list`, `delete`, `pause`, `resume`, `purge` | `cloudtasks.queues.create`, `get`, `list`, `delete`, `pause`, `resume`, `purge` |
| `projects.locations.queues.patch` | `cloudtasks.queues.update` |
| `projects.locations.queues.tasks.create`, `get`, `list`, `delete`, `run` | `cloudtasks.tasks.create`, `get`, `list`, `delete`, `run` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the resource. In Google Cloud `responseView=FULL` needs `cloudtasks.tasks.fullView` as well.

The locations are the regions of the simulator: `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`. A task needs an App Engine application in the region of its queue. Without one, `tasks.create` returns `400 FAILED_PRECONDITION`.

## Send a task

Deploy a version to App Engine first, for example in the location `us-central`. Then:

```sh
base=$ENDPOINT/_simulator/providers/gcp/cloudtasks/v2/projects/tenkacloud-local/locations/us-central1
send() { curl -sS -X "$1" "$base/$2" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d "$3"; }
send PATCH queues/jobs '{"retryConfig":{"maxAttempts":5}}'
send POST queues/jobs/tasks '{"task":{"appEngineHttpRequest":{"relativeUri":"/work","body":"aGVsbG8="}}}'
curl -sS "$base/queues/jobs/tasks" -H "X-Simulator-Token: $TOKEN"
```

- The request goes to the default service, to the service and version in `appEngineRouting`, or to those in `appEngineRoutingOverride` of the queue.
- The version sees the headers `X-AppEngine-QueueName`, `X-AppEngine-TaskName`, `X-AppEngine-TaskRetryCount`, `X-AppEngine-TaskExecutionCount`, `X-AppEngine-TaskETA` and, after a failure, `X-AppEngine-TaskPreviousResponse`. App Engine removes headers that begin with `X-AppEngine-` from every other request, so a version can trust them. It also removes headers with an underscore in the name, which a version could take for them. `X-AppEngine-TaskRetryReason` and `X-AppEngine-FailFast` are not sent.
- The request comes from the address `0.1.0.2`. An App Engine firewall rule for that address or range can deny it. The default rule does not, [as in Google Cloud](https://docs.cloud.google.com/appengine/docs/standard/understanding-firewalls).
- After a failure, `tasks.get` shows `dispatchCount`, `responseCount` and `lastAttempt`. The message of `responseStatus` ends with the first 256 bytes of the reply, which is a choice of the simulator. When no version answers in time, or there is none, the reply is the one of App Engine and counts as a response.
- `tasks.run` sends a task before all others, also from a queue that is paused or has reached its rate.
- With `--state`, queues and tasks stay after a restart. An attempt that a stop interrupts is made again, also one of `tasks.run` in a paused queue. It counts as a dispatch without a response, so a version can receive a task more than once.

| Setting | What it does |
| --- | --- |
| `rateLimits.maxDispatchesPerSecond` | The rate of the queue, with bursts of up to `maxBurstSize`. The simulator sets that to the rate, rounded up, and at most 100 |
| `rateLimits.maxConcurrentDispatches` | Is stored. The simulator sends one task at a time, so it is never reached |
| `retryConfig.minBackoff`, `maxBackoff`, `maxDoublings` | The wait after a failure begins at `minBackoff`, doubles `maxDoublings` times, then grows by the same amount each time, up to `maxBackoff`. The shortest wait is 0.1 seconds |
| `retryConfig.maxAttempts`, `maxRetryDuration` | A task ends without success when both limits that are set are reached. With `maxAttempts` of -1 alone it is sent until it is 31 days old |
| `scheduleTime` | The task waits until this time, at most 30 days from now |
| `dispatchDeadline` | Is checked and stored. An attempt ends after 10 seconds, the limit of the simulated App Engine |

All queues share one worker. Queues with a task that is due take turns, so a queue full of slow tasks does not hold back the others. A request of a task uses the sandbox place that the simulator keeps for work that no client waits for. It can wait there for [Batch](gcp-batch.md) and other such work.

## Limits

| Item | Limit |
| --- | --- |
| Queue ID, task ID | 100 and 500 characters (documented) |
| Rate, concurrent dispatches | 500 and 5,000 (documented) |
| `relativeUri` | 2,083 characters (documented) |
| Age of a task | 31 days (documented) |
| Queues | 50 |
| Tasks of a queue | 1,000 tasks and 8 MiB |
| Tasks of the project | 5,000 tasks and 32 MiB |
| Body and headers of a task | 64 KiB, as the simulated App Engine takes, and 16 KiB |

The limits without "documented" are choices of the simulator. A task over a limit of its queue or project is refused with `429 RESOURCE_EXHAUSTED`.

The name of a task that ended cannot be used again for one hour, for the newest 1,000 such names of a queue. Google Cloud keeps a name for [up to 24 hours](https://docs.cloud.google.com/tasks/docs/reference/rest/v2/projects.locations.queues.tasks/create), and does not let a queue return for some time after it was deleted. Here a deleted queue can be created again at once.

## What is refused

A member that the simulator does not serve returns `400 INVALID_ARGUMENT` with its path:

- `httpRequest` of a task and `httpTarget` of a queue, with their OIDC and OAuth tokens. The simulator sends nothing out.
- `stackdriverLoggingConfig`. There is no log of the attempts.
- `appEngineRouting.instance`. Versions have no instances.
- The headers `Host`, `Content-Length`, `X-Google-*`, `X-AppEngine-*`, those of the connection and any with an underscore in the name.
- `filter` of `queues.list`.
- The names of the protocol buffers, such as `app_engine_http_request`. Google Cloud also takes those; the simulator takes the names of the reference, such as `appEngineHttpRequest`.
- The query parameters that all Google APIs share, such as `fields`, `key` and `quotaUser`. Of them, the simulator takes only `prettyPrint` and the JSON formats of `alt`.

`tasks.buffer`, the methods of `cmekConfig` and `getIamPolicy`, `setIamPolicy` and `testIamPermissions` return `501 UNIMPLEMENTED` with the reason.

The [API reference](/_simulator/docs/gcp-cloud-tasks.html) can send the same requests.
