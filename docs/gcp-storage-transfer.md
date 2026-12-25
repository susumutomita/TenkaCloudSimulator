# Google Cloud Storage Transfer Service

Jobs copy objects between [Cloud Storage](gcp-storage.md) buckets of the simulator, on request or on a schedule. The counters of an operation are what it really found, copied, skipped and deleted. Jobs, operations and their progress are kept across a restart with `--state`, and an interrupted operation goes on where it was.

## Which clients connect

The endpoint is `/_simulator/providers/gcp/storagetransfer/v1/`. It is the REST mapping of the Storage Transfer API v1; names and members follow the public [discovery document](https://storagetransfer.googleapis.com/$discovery/rest?version=v1), revision 20261213. Every request needs the header `X-Simulator-Token`. A REST client works, for example `google-api-python-client`.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`transferJobs`](https://docs.cloud.google.com/storage-transfer/docs/reference/rest/v1/transferJobs)`.create`, `get`, `list`, `patch`, `delete`, `run` | `storagetransfer.jobs.create`, `get`, `list`, `update`, `delete`, `run` |
| [`transferOperations`](https://docs.cloud.google.com/storage-transfer/docs/reference/rest/v1/transferOperations)`.get`, `list`, `pause`, `resume`, `cancel` | `storagetransfer.operations.get`, `list`, `pause`, `resume`, `cancel` |

The simulator does not evaluate Google IAM, neither for the caller nor for the service agent that reads and writes the buckets. The owner of the configured project can use every method, and any other identity receives `403 PERMISSION_DENIED`.

## Jobs

- `transferSpec` has a `gcsDataSource` and a `gcsDataSink`, each a bucket of the local project with an optional `path`. A job for a bucket that does not exist is refused with `400 FAILED_PRECONDITION`.
- `objectConditions` select objects by `includePrefixes` and `excludePrefixes`, which are relative to the path, and by the time of the last change.
- `transferOptions` say when an object in the sink is replaced, and whether to delete objects that exist only in the sink, or those in the source that were copied. By default only objects with different content are copied.
- An object keeps its content type and its metadata.
- `schedule` starts operations every 24 hours or every `repeatInterval`, from its first to its last day. A job without a schedule waits for `run`. A disabled job can be run, but its schedule starts nothing.
- A job has one active operation. While it runs or is paused, the schedule starts no other one.
- A deleted job ends its operation. It stays visible with the status `DELETED`, and its name in use, for 30 days.

The public documents leave some details open. The simulator does this:

- Lists show deleted jobs only when `jobStatuses` names `DELETED`. Deleted jobs cannot be changed.
- An operation with any error ends as `FAILED`, after it has copied what it can.
- `deleteObjectsFromSourceAfterTransfer` does not delete an object that was skipped because the sink has the same one.
- After a stop, the operations of a job that were due in the meantime become one. A job that is to run once, at a time of day that is over when it is made, never runs.
- A patch without `updateTransferJobFieldMask` changes the members that it gives.

## Limits

1,000 prefixes of each kind, 1,024 bytes for a description, a prefix or a path, one hour as the shortest interval and five samples of each error are documented limits. These are the simulator's own:

| Item | Limit |
| --- | --- |
| Jobs | 100. A deleted one makes room |
| Finished operations | The newest 1,000 |
| Operations at a time | 1; others stay `QUEUED`. Google runs 200 for a project |
| Request body | 1 MiB |
| Objects | Those of [Cloud Storage](gcp-storage.md): 10,000 objects of at most 1 MiB, and 64 MiB in all. Without room an object fails with `RESOURCE_EXHAUSTED` |

## What is refused

- `400 INVALID_ARGUMENT`: sources and sinks outside the local Cloud Storage (Amazon S3, Azure, HTTP, HDFS, file systems), manifests, `matchGlob`, `includeStorageClasses`, `metadataOptions`, event streams, replication, `notificationConfig`, `loggingConfig` and `serviceAccount`.
- `501 UNIMPLEMENTED`: `googleServiceAccounts.get` and agent pools.
