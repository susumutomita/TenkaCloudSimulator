# Google Cloud Eventarc

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). A trigger of Eventarc Standard delivers the changes of the objects in a local Cloud Storage bucket to a local [workflow](gcp-workflows.md) or [function](gcp-functions.md). Each change stores its events together with the object, so an event is neither lost nor made up when a request fails. Events that wait are delivered after a restart with `--state`. Nothing is sent outside of the simulator.

The endpoint is `/_simulator/providers/gcp/eventarc/v1/`. Names and members follow the discovery document of [`eventarc.v1`](https://eventarc.googleapis.com/$discovery/rest?version=v1), revision 20261211.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`projects.locations.triggers.create`](https://docs.cloud.google.com/eventarc/docs/reference/rest/v1/projects.locations.triggers/create) | `eventarc.triggers.create` |
| [`projects.locations.triggers.get`](https://docs.cloud.google.com/eventarc/docs/reference/rest/v1/projects.locations.triggers/get), [`list`](https://docs.cloud.google.com/eventarc/docs/reference/rest/v1/projects.locations.triggers/list) | `eventarc.triggers.get`, `list` |
| [`projects.locations.triggers.patch`](https://docs.cloud.google.com/eventarc/docs/reference/rest/v1/projects.locations.triggers/patch) | `eventarc.triggers.update` |
| [`projects.locations.triggers.delete`](https://docs.cloud.google.com/eventarc/docs/reference/rest/v1/projects.locations.triggers/delete), also with `etag` | `eventarc.triggers.delete` |
| [`projects.locations.providers.get`](https://docs.cloud.google.com/eventarc/docs/reference/rest/v1/projects.locations.providers/get), [`list`](https://docs.cloud.google.com/eventarc/docs/reference/rest/v1/projects.locations.providers/list) | `eventarc.providers.get`, `list` |
| `projects.locations.operations.get`, `list` | `eventarc.operations.get`, `list` |
| `projects.locations.get`, `list` | `eventarc.locations.get`, `list` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED`. An event starts the workflow or function of the same project without another check.

The locations are `us`, `eu`, `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`. A trigger must be in the location of its bucket, as in the service. A bucket that was created without a location is in `us`. The workflow or function can be in another location.

## Send events to a workflow

`POST projects/PROJECT/locations/us/triggers?triggerId=uploads`:

```json
{"eventFilters": [
   {"attribute": "type", "value": "google.cloud.storage.object.v1.finalized"},
   {"attribute": "bucket", "value": "BUCKET"}],
 "destination": {"workflow": "projects/PROJECT/locations/us-central1/workflows/greet"}}
```

The reply is an operation that is already done. Each new object of the bucket then starts an execution, whose argument is the event:

```json
{"id": "1", "type": "google.cloud.storage.object.v1.finalized", "source": "//storage.googleapis.com/projects/_/buckets/BUCKET",
 "subject": "objects/a.txt", "bucket": "BUCKET", "time": "2026-01-02T03:04:05.678Z", "specversion": "1.0", "datacontenttype": "application/json",
 "data": {"kind": "storage#object", "bucket": "BUCKET", "name": "a.txt", "size": "4", "contentType": "text/plain", "generation": "1"}}
```

`data` also has `id`, `metageneration`, `storageClass`, `crc32c`, `md5Hash`, `timeCreated`, `updated` and, if the object has some, `metadata`. It does not have the links to the object.

- `patch` changes `destination`, `eventFilters`, `labels`, `eventDataContentType` or the fields of `updateMask`. The filter for `type` cannot change. Events that already wait keep their destination.
- `delete` also deletes the events that wait.

## Send events to a function

Give the function an [`eventTrigger`](https://docs.cloud.google.com/functions/docs/reference/rest/v2/projects.locations.functions#EventTrigger) with the Cloud Functions API:

```json
{"buildConfig": {"runtime": "python312", "entryPoint": "seen", "source": {"storageSource": {"bucket": "SOURCES", "object": "seen.zip"}}},
 "eventTrigger": {"triggerRegion": "us", "eventType": "google.cloud.storage.object.v1.finalized",
   "eventFilters": [{"attribute": "bucket", "value": "BUCKET"}], "retryPolicy": "RETRY_POLICY_RETRY"}}
```

`triggerRegion` is the location of the function when it is not given. The simulator creates the trigger and shows its name in `eventTrigger.trigger`. The Eventarc API lists it with `destination.cloudFunction`, and it changes and ends only with the function. Another `eventTrigger` makes another trigger, and the events that wait for the old one are dropped. The function receives the event in the binary mode of CloudEvents, as `@functions_framework.cloud_event` reads it.

## Events

| Type | When |
| --- | --- |
| `google.cloud.storage.object.v1.finalized` | An object was created, copied or replaced |
| `google.cloud.storage.object.v1.deleted` | An object was deleted or replaced. `data` also has `timeDeleted` |
| `google.cloud.storage.object.v1.metadataUpdated` | The metadata of an object changed |

Every way to write an object counts: the JSON API with its copies and resumable uploads, and the output of Dataflow jobs.

## Delivery

- The simulator looks for events twice a second. Workflows and functions have a queue of their own, in the order of the events. An event that is delivered again comes later, so the order is not certain.
- A workflow has its event when the execution is created. How the execution ends does not matter.
- A function has its event when it answers with a status below 300. Without `RETRY_POLICY_RETRY` a failed event is not sent again.
- A failed event is sent again after 10 seconds. The delay doubles up to 600 seconds, and the event is dropped after 24 hours, as in the [retry policy](https://docs.cloud.google.com/eventarc/docs/retry-events) of the service. The service lets you change the delays in its Pub/Sub subscription; the simulator does not.
- An event for a function that is stopped during its call can arrive twice. Use its `id` to notice that.
- `conditions` of a trigger shows how the last delivery failed and how many events found no room. It is a choice of the simulator, which has no Cloud Logging for triggers. A delivery that succeeds clears the failure and `patch` clears both.

## Limits

| Item | Limit |
| --- | --- |
| Triggers | 50 |
| Events that wait, of all triggers | 1,000. A further event is counted in `conditions` and lost; the change of the object succeeds |
| Operations | The newest 50 |

These limits belong to the simulator.

## What is refused

- The event types of Pub/Sub, Cloud Audit Logs and the other providers. `google.cloud.storage.object.v1.archived` is refused because the local buckets keep no older versions of an object.
- The destinations `cloudRun`, `gke`, `httpEndpoint` and `networkConfig`. `destination.cloudFunction` is refused as in the service.
- `serviceAccount`, `channel`, `transport` and filters with an `operator`.
- `retryPolicy` of a trigger, which the service has only for Cloud Run destinations.
- An `eventDataContentType` other than `application/json`.
- `channels`, `channelConnections`, `googleChannelConfig`, the resources of Eventarc Advanced (`messageBuses`, `enrollments`, `pipelines`, `googleApiSources`) and the IAM policy methods return `501 UNIMPLEMENTED`.
- `filter` and `orderBy` of `list`, `allowMissing` and `validateOnly`.

A member that the simulator does not read returns `400 INVALID_ARGUMENT` with its path.

## Reference

The project owner can send the same requests from the [API reference](/_simulator/docs/gcp-eventarc.html). There is no console page.
