# AWS DataSync

The simulator serves DataSync for Amazon S3 locations on the local S3 store: S3 locations, tasks between two of them, and task executions that copy objects. The service uses the JSON 1.1 protocol with target prefix `FmrsService` and signing name `datasync`. Every other operation of the pinned model (agents, the NFS, SMB, EFS, FSx, HDFS, object storage and Azure Blob location types, and `UpdateTaskExecution`) answers HTTP 501 `UnknownOperationException`. An operation that is not in the pinned model (for example the discontinued Discovery operations) answers HTTP 400 `UnknownOperationException`.

Sources: the pinned botocore 1.41.6 `datasync` 2018-11-09 model and its documentation strings; the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/datasync/datasync.json); the DataSync user guide pages [running a task](https://docs.aws.amazon.com/datasync/latest/userguide/run-task.html), [task statuses](https://docs.aws.amazon.com/datasync/latest/userguide/create-task-how-to.html), [quotas](https://docs.aws.amazon.com/datasync/latest/userguide/datasync-limits.html), [filters](https://docs.aws.amazon.com/datasync/latest/userguide/filtering.html), [S3 locations](https://docs.aws.amazon.com/datasync/latest/userguide/create-s3-location.html), [metadata copied](https://docs.aws.amazon.com/datasync/latest/userguide/metadata-copied.html), [task modes](https://docs.aws.amazon.com/datasync/latest/userguide/choosing-task-mode.html), [Options](https://docs.aws.amazon.com/datasync/latest/userguide/API_Options.html), [common errors](https://docs.aws.amazon.com/datasync/latest/userguide/CommonErrors.html) and [document history](https://docs.aws.amazon.com/datasync/latest/userguide/doc-history.html); [endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/datasync.html).

## Operations

| Operation | IAM checks (exactly those the authorization reference lists that apply) | Notes |
| --- | --- | --- |
| [CreateLocationS3](https://docs.aws.amazon.com/datasync/latest/userguide/API_CreateLocationS3.html) | `datasync:CreateLocationS3` on `*`, `iam:PassRole` on `BucketAccessRoleArn`, `datasync:TagResource` on the new ARN when `Tags` is not empty | The reference names only the agent resource type, which is not served, so the action is checked on `*`. |
| [DescribeLocationS3](https://docs.aws.amazon.com/datasync/latest/userguide/API_DescribeLocationS3.html) | `datasync:DescribeLocationS3` on the location | |
| [UpdateLocationS3](https://docs.aws.amazon.com/datasync/latest/userguide/API_UpdateLocationS3.html) | `datasync:UpdateLocationS3` on the location, `iam:PassRole` on the new role when `S3Config` is sent | |
| [ListLocations](https://docs.aws.amazon.com/datasync/latest/userguide/API_ListLocations.html) | `datasync:ListLocations` on `*` | |
| [DeleteLocation](https://docs.aws.amazon.com/datasync/latest/userguide/API_DeleteLocation.html) | `datasync:DeleteLocation` on the location | |
| [CreateTask](https://docs.aws.amazon.com/datasync/latest/userguide/API_CreateTask.html) | `datasync:CreateTask` on the source and destination locations, `datasync:TagResource` on the new ARN when tagged | `iam:PassRole` applies to manifest and report roles, which are refused, so no role is passed. |
| [DescribeTask](https://docs.aws.amazon.com/datasync/latest/userguide/API_DescribeTask.html), [UpdateTask](https://docs.aws.amazon.com/datasync/latest/userguide/API_UpdateTask.html), [DeleteTask](https://docs.aws.amazon.com/datasync/latest/userguide/API_DeleteTask.html) | the operation's own action on the task | |
| [ListTasks](https://docs.aws.amazon.com/datasync/latest/userguide/API_ListTasks.html), [ListTaskExecutions](https://docs.aws.amazon.com/datasync/latest/userguide/API_ListTaskExecutions.html) | the operation's own action on `*` | |
| [StartTaskExecution](https://docs.aws.amazon.com/datasync/latest/userguide/API_StartTaskExecution.html) | `datasync:StartTaskExecution` on the task, `datasync:TagResource` on the new execution ARN when tagged | As for CreateTask, no role is passed. |
| [DescribeTaskExecution](https://docs.aws.amazon.com/datasync/latest/userguide/API_DescribeTaskExecution.html), [CancelTaskExecution](https://docs.aws.amazon.com/datasync/latest/userguide/API_CancelTaskExecution.html) | the operation's own action on the execution | |
| [TagResource](https://docs.aws.amazon.com/datasync/latest/userguide/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/datasync/latest/userguide/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/datasync/latest/userguide/API_ListTagsForResource.html) | the operation's own action on the location, task or execution | Agent, storage system and discovery job ARNs are valid by pattern but never exist. |

Authorization runs before any lookup, so a denied caller learns nothing and changes nothing. A denied request does not run a due execution either. Denials answer `AccessDeniedException` with HTTP 403, as the common errors page lists. Every other refusal (validation, a missing resource, a quota) answers `InvalidRequestException` with HTTP 400, the only client error the model declares. Resources are looked up only by the ARN the operation documents, in the caller's Region.

## Locations

`S3BucketArn` must be a bucket ARN of the `aws` partition (`arn:aws:s3:::<bucket>`). Access point and Outposts ARNs, and `AgentArns` (which apply only to S3 on Outposts), are refused. `S3StorageClass` accepts `STANDARD` (the default) and `INTELLIGENT_TIERING`. Those are the classes the local S3 store keeps; the other six classes of the model are refused rather than stored and ignored. The troubleshooting guide documents that location creation fails with `S3 location creation failed with (InvalidRequestException) when calling the CreateLocationS3 operation` for IAM, bucket-policy and other permission problems ([troubleshooting](https://docs.aws.amazon.com/datasync/latest/userguide/troubleshooting-storage-issues.html)). The simulator checks two things when a location is created, and again on `UpdateLocationS3`: that the bucket exists in the local S3 store, and that the role exists in the simulator account and trusts `datasync.amazonaws.com`. Either failure is refused with `InvalidRequestException` and nothing is stored. The role's S3 permissions (its identity policy) are evaluated only when an execution runs; bucket policies are never evaluated.

`LocationUri` is `s3://<bucket>/<prefix>`, where the prefix is the `Subdirectory` without one leading `/` and with a trailing `/` (`s3://bucket/photos/`). The user guide's CLI example passes a leading slash (`--subdirectory /prefix`), so one is accepted. How AWS stores it, and the exact `LocationUri` AWS returns, are **not documented** in the pages read; this rendering is the simulator's.

A location that a task uses cannot be deleted (simulator choice; the API reference does not say). At most 1000 locations exist per Region; this is a simulator limit, because no documented quota was found.

## Tasks

At most 100 tasks exist per Region (the documented quota). `TaskMode` is `BASIC` (default) or `ENHANCED`. Refused with `InvalidRequestException`, because the simulator would otherwise ignore them:

* `Schedule` (no scheduler), `CloudWatchLogGroupArn` and `LogLevel` other than `OFF` (no log delivery), and a non-empty `ManifestConfig` or `TaskReportConfig`. An empty structure, which the reference documents as removing the configuration, is accepted.
* `PreserveDeletedFiles` `REMOVE` (no deletion pass).
* `BytesPerSecond` other than `-1` on Basic tasks (no throttle). The model says it is not applicable to Enhanced tasks, so they store and echo it.

Rules taken from the documentation:

* Enhanced tasks refuse `VerifyMode` `POINT_IN_TIME_CONSISTENT` and `Mtime` `NONE` ([Options](https://docs.aws.amazon.com/datasync/latest/userguide/API_Options.html)).
* Basic tasks require `Atime` `BEST_EFFORT` with `Mtime` `PRESERVE`, or `NONE` with `NONE`.

`DescribeTask` returns the stored options with the defaults the Options documentation states filled in. `VerifyMode` defaults to `POINT_IN_TIME_CONSISTENT` for Basic tasks and `ONLY_FILES_TRANSFERRED` for Enhanced tasks. `LogLevel` and `BytesPerSecond`, which document no default, appear only when set.

`Atime`, `Mtime`, `Uid`, `Gid`, `PosixPermissions`, `PreserveDevices`, `SecurityDescriptorCopyFlags` and `ObjectTags` are stored and echoed and have no effect. Objects of the local S3 store carry no POSIX metadata or object tags. An execution copies the bytes and the `Content-Type` only. The metadata page also lists user metadata and other system headers for object storage: [S3](s3.md) saves them with an object, but an execution does not copy them.

`UpdateTask` changes only the members it sends. `Includes` and `Excludes` replace the stored list, and an empty list clears it. A task with a `LAUNCHING` or `QUEUED` execution cannot be deleted (simulator choice). Deleting a task removes its executions.

`Status` is `RUNNING` while an execution is `LAUNCHING`, otherwise `AVAILABLE`; `CREATING`, `QUEUED` and `UNAVAILABLE` (agent-related) are never reported. `CurrentTaskExecutionArn` is the most recent retained execution.

**Object keys Basic mode can't transfer.** The [S3 location guide](https://docs.aws.amazon.com/datasync/latest/userguide/create-s3-location.html) warns: "DataSync Basic mode tasks can't transfer objects with a prefix that begins with a slash (`/`) or includes `//`, `/./`, or `/../` patterns. ... Enhanced mode tasks can transfer objects with these prefixes." It does not say whether AWS skips such an object or fails it. In a Basic task the simulator skips every object whose source key or destination key has such a prefix, counts it in `FilesSkipped`, and leaves it out of verification; Enhanced tasks copy them. A location whose `Subdirectory` itself contains `//` is therefore accepted, but a Basic task copies nothing from or to it.

## Filters

`SIMPLE_PATTERN` only, as documented. The documented default exclusions apply to every execution, before any filter ([filtering](https://docs.aws.amazon.com/datasync/latest/userguide/filtering.html), "Data excluded by default"): any path ending with `.snapshot` (and everything below such a folder), and the `/.aws-datasync`, `/.awssync` and `/.zfs` folders at the location root. Patterns are separated by `|`, are case sensitive and are relative to the location prefix (`/dir/file`). `*` matches any characters including `/`. A pattern also matches every object below a folder it matches (`/dir` and `/dir/` match `/dir/a`). `\` escapes `*`, `|` and `\`, and a backslash before any other character is ignored. Include patterns allow `*` only as the last character. An excluded object is never transferred even when an include matches; the documentation does not define this precedence, so it is the simulator's choice.

## Executions

`StartTaskExecution` merges `OverrideOptions` over the task's options, takes `Includes` and `Excludes` from the request when sent, and stores a `LAUNCHING` execution. If the task already has an active execution, the new one is `QUEUED` when `TaskQueueing` is `ENABLED`, at most 50 queued per task (the documented quota). It is refused when `TaskQueueing` is `DISABLED`. **Difference from AWS:** the [task guide](https://docs.aws.amazon.com/datasync/latest/userguide/run-task.html) says an execution queues when "a task execution is in progress and you start additional executions of the same task using different filters or manifests" (or when tasks share an agent). The simulator queues every additional start of a running task, including one with the same filters, because StartTaskExecution documents that a task runs one execution at a time. The behaviour with `DISABLED` is not documented; refusing is the simulator's choice.

**Timing (simulator choice).** No background worker runs. An execution runs on the first DataSync task or execution request in its Region made at least **3 seconds** after it launched on the engine clock: `DescribeTask`, `ListTasks`, `StartTaskExecution`, `DescribeTaskExecution`, `ListTaskExecutions`, `CancelTaskExecution` or `DeleteTask`. Until then the destination is unchanged, even when read through S3. The run and the read that triggers it share one transaction, so a storage fault undoes both.

**A run** checks each location's bucket access role and that both buckets exist, whether or not any object is selected, and lists the source prefix (at most 1000 objects, simulator limit). It applies the filters, then copies every selected object that differs from its destination object. `TransferMode` `ALL` copies even unchanged objects. `OverwriteMode` `NEVER` skips an existing different object and counts it in `FilesSkipped`. The written objects use the destination location's storage class and keep the source `Content-Type`. At most 32 MiB are written per execution (simulator limit; the local S3 store holds objects of at most 8 MiB). `ONLY_FILES_TRANSFERRED` verification re-reads each written object. `POINT_IN_TIME_CONSISTENT` compares every selected source object with the destination, so an object skipped by `NEVER` that differs fails verification. `NONE` leaves `VerifyStatus` `PENDING`.

The run ends `SUCCESS` or `ERROR` in one transaction, so `PREPARING`, `TRANSFERRING`, `VERIFYING` and `CANCELLING` are never observed. **An execution that ends in `ERROR` leaves the destination exactly as it was**, and its written-byte counters are 0. AWS can leave partial data after a failure; the simulator rolls the writes back. `EndTime` is the launch time plus 3 seconds, and `Result.TotalDuration` is 3000 ms. The phase durations are 0 because the copy is instantaneous. `BytesCompressed` equals `BytesTransferred` because no compression is modelled. `FilesPrepared`, `FilesListed` and `FilesFailed` appear only for Enhanced tasks.

`CancelTaskExecution` ends a `LAUNCHING` or `QUEUED` execution in `ERROR` with zero counters and nothing written. A cancelled queued execution has no `LaunchTime`. A cancelled launching execution launches the oldest queued one immediately. A finished execution is refused. The documentation does not state the final status of a cancelled execution.

**Error codes.** Where the [troubleshooting](https://docs.aws.amazon.com/datasync/latest/userguide/troubleshooting-storage-issues.html) page names a code for the situation, `Result.ErrorCode` uses it: `FsS3HeadBucketFailed` ("DataSync can't access the S3 bucket that you're transferring to or from") and `SrcLocHitAccess` ("DataSync can't access your source location"). The other values start with `Simulator` and are the simulator's own, so they are never mistaken for AWS codes:

| Code | Phase | Meaning |
| --- | --- | --- |
| `FsS3HeadBucketFailed` (AWS) | Prepare | A bucket does not exist, or its location's role is not allowed `s3:ListBucket` on it. Both buckets are checked before any object is written, in the run's transaction, so the transfer itself never reports it. |
| `SrcLocHitAccess` (AWS) | Prepare | The source location's role does not exist or does not trust `datasync.amazonaws.com`, or it is not allowed `s3:GetObject` on a source object. |
| `SimulatorRoleUnusable` | Prepare | The destination location's role does not exist or does not trust `datasync.amazonaws.com`. |
| `SimulatorAccessDenied` | Transfer | The destination role is not allowed `s3:PutObject` on a destination object. |
| `SimulatorLimitExceeded` | Prepare | More than 1000 source objects or more than 32 MiB to write. |
| `SimulatorStorageFull` | Transfer | The local S3 store refused a write. |
| `SimulatorInvalidKey` | Transfer | A destination key (the destination subdirectory followed by the rest of the source key) is longer than 1024 bytes, the S3 object key limit. A subdirectory may be 4096 characters, so such a key can be formed; the S3 API could not read or delete the object, so it is not written. |
| `SimulatorVerificationFailed` | Verify | A destination object does not match its source. |
| `SimulatorCancelled` | — | Cancelled before it ran. |

Executions are kept 30 days after they end (the documented history retention). Older ones are invisible to every read and are removed by the next `StartTaskExecution` in the Region.

## Lists and tags

`ListLocations`, `ListTasks`, `ListTaskExecutions` and `ListTagsForResource` return at most `MaxResults` items. The model allows 0 to 100; the simulator requires at least 1, because an empty page cannot advance. The default is 100 (simulator choice; no default is documented). Each list returns a `NextToken` bound to the operation, Region and filters, ordered by creation.

`ListLocations` filters `LocationType` (only `S3` exists) and `LocationUri` with `Equals`, `NotEquals` and `In`; `LocationUri` also accepts `Contains`, `NotContains` and `BeginsWith`. `ListTasks` filters `LocationId` (source or destination) with `Equals`, `NotEquals`, `In`, `Contains`, `NotContains` and `BeginsWith`; the [filtering guide](https://docs.aws.amazon.com/datasync/latest/userguide/query-resources.html)'s ListTasks example uses `Contains` with a whole location ARN. `NotEquals` and `NotContains` must hold for both locations. `CreationTime` filters are refused (InvalidRequestException): the guide documents the input format as `yyyy-MM-dd:mm:ss` in UTC, but its own example uses `2019-12-15 17:15:20`, and the simulator does not choose between them.

Tags are a list of key and value pairs, at most 50 per resource. `TagResource` replaces the value of a key it names, and a key named twice in one request is refused.

## The bucket access role (dependency)

DataSync assumes each location's `BucketAccessRoleArn`; the caller needs no S3 rights. The simulator resolves it as a local IAM role of the simulator account that trusts `datasync.amazonaws.com`. The role's identity policies are evaluated for `s3:ListBucket` on each bucket, `s3:GetObject` on each source object and `s3:PutObject` on each written object. Bucket policies are not evaluated. Dependencies: the native S3 store (buckets, current object versions, storage classes) and native IAM roles. Both are implemented in this binary. Agents, CloudWatch Logs delivery, EventBridge schedules and manifests are not.

## Discontinued features

* Discovery: "As of May 20, 2025, Discovery is no longer an available DataSync feature" (document history, May 20, 2025). Its operations are not in the pinned model.
* Snowball Edge: "As of November 12, 2024, DataSync no longer supports AWS Snowball Edge" (document history).

## Console and tests

Open **AWS service catalog** and choose **AWS DataSync**. The **DataSync transfers** panel lists every location and task (it follows `NextToken`) and creates S3 locations and tasks. For the open task it starts executions, pages through them ten at a time with their counters and errors, cancels a launching or queued execution, and deletes tasks and locations.

* Go tests (`internal/aws/catalog/datasync_test.go`, `internal/aws/datasync_s3_test.go`) cover the wire shapes and JSON 1.1 timestamps, refusals without side effects, the launch delay against the engine clock, copy, filter and verification rules, and destination rollback on every failure. They also cover queueing, cancellation and concurrent starts; IAM allow, deny, implicit deny and `iam:PassRole`; and pagination tokens. Further cases: the 100-task and 1000-location limits, 30-day retention, restart, Region isolation, 501 for unbound operations, damaged rows, and a storage-fault sweep over every operation. The bridge tests use the real S3 and IAM stores.
* `test/e2e/catalog_fixtures/datasync.json` runs with `test/e2e/aws_catalog_fixtures.py` against the built binary: a real IAM role and S3 buckets, a copy polled to `SUCCESS`, a cancel, a second team, a restart and cleanup.
* `test/e2e/datasync_transfer.py` is started by the `service-scripts` job of a manual CI run (not part of `make e2e`). It runs a denied run that writes nothing, a cancel, a queued copy of eight objects, an incremental run, a restart, team and Region isolation, and cleanup.
* `formal/DataSyncExecutions.tla` is a bounded model of the execution rules (one launching execution per task, writes only from successful runs, the launch delay, the queue bound, first-in first-out launching, the `DISABLED` refusal). It is not a proof of the Go code.
