# Google Cloud Scheduler

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). A job has a schedule and one target. When the time comes, it really publishes to a topic of the simulated [Pub/Sub](gcp-pubsub.md) or sends a request to the simulated [App Engine](gcp-appengine.md) application of the project.

The endpoint is `/_simulator/providers/gcp/cloudscheduler/v1/`. Names, members and defaults follow `cloudscheduler.v1`, revision 20260522, of `google-api-python-client` 2.199.0 and the [REST reference](https://docs.cloud.google.com/scheduler/docs/reference/rest). The simulator serves HTTP and JSON only, no gRPC.

## Operations

| Method | Google IAM permission |
| --- | --- |
| `projects.locations.get`, `list` | `cloudscheduler.locations.get`, `list` |
| `projects.locations.jobs.create`, `get`, `list`, `delete`, `pause`, `run` | `cloudscheduler.jobs.create`, `get`, `list`, `delete`, `pause`, `run` |
| `projects.locations.jobs.patch` | `cloudscheduler.jobs.update` |
| `projects.locations.jobs.resume` | `cloudscheduler.jobs.enable` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the resource. No service account is involved when a job runs.

The locations are the regions of the simulator: `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`. A job with an App Engine target needs an application in its region. A job with a Pub/Sub target can be in any of them.

## Run a job

```sh
base=$ENDPOINT/_simulator/providers/gcp/cloudscheduler/v1/projects/tenkacloud-local/locations/us-central1
send() { curl -sS -X "$1" "$base/$2" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d "$3"; }
send POST jobs '{"name":"projects/tenkacloud-local/locations/us-central1/jobs/tick","schedule":"*/5 * * * *","timeZone":"Asia/Tokyo",
  "pubsubTarget":{"topicName":"projects/tenkacloud-local/topics/orders","data":"aGVsbG8="}}'
send POST jobs/tick:run '{}'
curl -sS "$base/jobs/tick" -H "X-Simulator-Token: $TOKEN"
```

The [schedule](https://docs.cloud.google.com/scheduler/docs/configuring/cron-job-schedules) has the five fields of the unix-cron format: minute, hour, day of the month, month and day of the week. A field is `*`, a value, a range or a list of them, and `*` and a range can have a step. Months and weekdays can be the first three letters of their names in uppercase. When both fields of days are restricted, a day that matches one of them is enough. `timeZone` is a name of the tz database, UTC by default. When the clock moves forward, a time that it skips does not come. When it moves back, a time that it repeats comes twice.

- `status` holds the result of the last attempt. It is empty for a success. For a failure it has the code and the first 256 bytes of the reply, which is a choice of the simulator.
- An App Engine version sees the headers `X-CloudScheduler`, `X-CloudScheduler-JobName`, which holds the job ID, and `X-CloudScheduler-ScheduleTime`, which stays the same for all attempts of a run. App Engine does not remove these from other requests, so they do not prove that a job sent the request. The request comes from the address `0.1.0.2`, as a [task](gcp-cloud-tasks.md) does.
- `retryConfig` has the waits of `minBackoffDuration`, `maxBackoffDuration` and `maxDoublings`. The retries end when `retryCount` and `maxRetryDuration` are both reached. A reply with status 503 from App Engine does not count.
- Two runs of a job never overlap. The retries of a run end before the next time of the schedule. Google Cloud can skip that next time instead.
- `run` starts the job now, also one that is paused, with its retries, and leaves the schedule as it is. The header has the time of the request.
- `pause` needs a job that is `ENABLED` and `resume` one that is `PAUSED`. A paused job has no `scheduleTime`. Neither `resume` nor a change of a job catches up on times that passed.
- With `--state`, jobs stay after a restart. Times that passed while the simulator was stopped are skipped. A run that the stop interrupted goes on with its retries, also one of a paused job, so a target can receive it more than once.

The simulator sends the requests to App Engine one at a time, and the messages to Pub/Sub one at a time beside them. A request to App Engine uses the sandbox place that the simulator keeps for work that no client waits for. It can wait there for [Batch](gcp-batch.md) and other such work.

## Limits

| Item | Limit |
| --- | --- |
| Job ID, description | 500 characters each (documented) |
| `retryCount` | 5 (documented) |
| `attemptDeadline` | From 15 seconds to 24 hours and 15 seconds (documented). It is stored: an attempt ends after 10 seconds, the limit of the simulated App Engine |
| Jobs | 100 |
| Body and headers for App Engine | 64 KiB and 16 KiB |
| Request | 160 KiB |
| Schedule | 500 characters |

The limits without "documented" are choices of the simulator. One more job is refused with `429 RESOURCE_EXHAUSTED`.

## What is refused

These return `400 INVALID_ARGUMENT` with the member and the reason:

- `httpTarget`, with its OIDC and OAuth tokens. The simulator sends nothing out.
- English-like schedules such as `every 5 minutes`, and a schedule that never comes, such as February 30.
- `appEngineRouting.instance`. Versions have no instances.
- The headers `Host`, `Content-Length`, `X-Google-*`, `X-AppEngine-*`, those of the connection and any with an underscore in the name.
- The names of the protocol buffers, such as `pubsub_target`. Google Cloud also takes those; the simulator takes the names of the reference, such as `pubsubTarget`.
- The query parameters that all Google APIs share, such as `fields`, `key` and `quotaUser`. Of them, the simulator takes only `prettyPrint` and the JSON formats of `alt`.

The methods of `cmekConfig` and `operations`, and `getIamPolicy`, `setIamPolicy` and `testIamPermissions`, return `501 UNIMPLEMENTED` with the reason.

The [API reference](/_simulator/docs/gcp-cloud-scheduler.html) can send the same requests.
