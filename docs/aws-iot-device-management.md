# AWS IoT Device Management: thing groups, jobs and executions

AWS IoT Device Management sends remote operations to devices as jobs. The simulator keeps static thing group membership, SNAPSHOT jobs and one execution per target thing in the team's SQLite database, and serves the device side through the AWS IoT Jobs data plane (`iot-jobs-data`). Both use the pinned botocore 1.41.6 shapes over REST JSON. Nothing is published over MQTT, no device connects, and nothing leaves the process. [AWS IoT Jobs](https://docs.aws.amazon.com/iot/latest/developerguide/iot-jobs.html)

Things and thing groups are the registry resources of the `iot` model (see the AWS IoT Bounds in [the catalog service list](aws-catalog-services.md)). Memberships and executions bind the id of the thing or group row, so a thing or group that is deleted and created again under the same name starts without members, groups or executions.

## Operations

| Operation | Local behaviour |
| --- | --- |
| AddThingToThingGroup, RemoveThingFromThingGroup | The thing and the static group are named by name or ARN; when both are sent they must name the same resource, else `InvalidRequestException`. A missing thing or group, or an ARN of another Region or account, answers `ResourceNotFoundException`. Adding an existing member and removing a non-member succeed without change (a simulator choice: the API reference names no error for them). overrideDynamicGroups is accepted; no dynamic group exists. [API_AddThingToThingGroup](https://docs.aws.amazon.com/iot/latest/apireference/API_AddThingToThingGroup.html) |
| ListThingsInThingGroup, ListThingGroupsForThing | Live members in the order they were added. recursive is accepted because thing groups have no children (parents are refused by CreateThingGroup). |
| CreateJob | A SNAPSHOT job with an inline `document` (at most 32768 characters; tabs and line breaks are allowed, other control characters are refused) and 1 to 100 targets, each the ARN of an existing thing or static thing group of this Region and account. One QUEUED execution (executionNumber 1, versionNumber 1) is created for each distinct thing named or in a named group at that moment; a thing added to the group later gets none. An existing jobId answers `ResourceAlreadyExistsException` (409). [API_CreateJob](https://docs.aws.amazon.com/iot/latest/apireference/API_CreateJob.html) |
| DescribeJob, GetJobDocument, ListJobs | The job with targets, description, reasonCode, comment, forceCanceled (when canceled), createdAt, lastUpdatedAt, completedAt and jobProcessDetails counts per execution status; processingTargets, scheduledJobRollouts and the other configuration members are never returned and isConcurrent is false. ListJobs filters by status, targetSelection (CONTINUOUS matches nothing), thingGroupName and thingGroupId, in creation order. |
| UpdateJob | Changes description only. |
| CancelJob | Only an IN_PROGRESS job. Its QUEUED executions become CANCELED, and with force also its IN_PROGRESS ones; forceCanceled records the force value on the job and on each execution it canceled. A COMPLETED or CANCELED job answers `InvalidRequestException` with the simulator's message, because the API reference names no error for it. [API_CancelJob](https://docs.aws.amazon.com/iot/latest/apireference/API_CancelJob.html) |
| DeleteJob | Removes the job and its executions at once, so `DELETION_IN_PROGRESS` is never reported and the documented limit of 10 jobs in that state is never reached. An IN_PROGRESS job needs force, else `InvalidStateTransitionException` (409), as documented. [API_DeleteJob](https://docs.aws.amazon.com/iot/latest/apireference/API_DeleteJob.html) |
| DescribeJobExecution, ListJobExecutionsForJob, ListJobExecutionsForThing | The control-plane execution: status, forceCanceled (when canceled), statusDetails, thingArn, queuedAt, startedAt, lastUpdatedAt, executionNumber and versionNumber. retryAttempt and approximateSecondsBeforeTimedOut are never returned. Status and jobId filters apply; lists are in creation order. |
| CancelJobExecution | A QUEUED execution, or an IN_PROGRESS one with force; otherwise, and for every terminal execution, `InvalidStateTransitionException` (409). An expectedVersion that is not the current version answers `VersionConflictException` (409). statusDetails replace the stored ones when sent. [API_CancelJobExecution](https://docs.aws.amazon.com/iot/latest/apireference/API_CancelJobExecution.html) |
| DeleteJobExecution | A QUEUED or terminal execution, or an IN_PROGRESS one with force (else `InvalidStateTransitionException`). executionNumber must be 1, else `ResourceNotFoundException`. |
| GetPendingJobExecutions (iot-jobs-data) | The thing's IN_PROGRESS and QUEUED executions, each list in creation order. The thing must exist, else `ResourceNotFoundException`. |
| StartNextPendingJobExecution (iot-jobs-data) | The first IN_PROGRESS execution, else the first QUEUED one, in creation order, as the HTTPS device API page documents ("Any job executions with status IN_PROGRESS are returned first." and "Job executions are returned in the order in which they were created."). A QUEUED execution becomes IN_PROGRESS with the statusDetails sent; an IN_PROGRESS one is returned unchanged; with none pending the response has no execution member, as documented. The job document is included. [Devices and jobs over HTTPS](https://docs.aws.amazon.com/iot/latest/developerguide/jobs-http-device-api.html) |
| DescribeJobExecution (iot-jobs-data) | A named execution of the thing, or jobId `$next` for the next pending one (with none pending the response has no execution member, a simulator choice). The job document is included unless includeJobDocument is false. Terminal executions are described; `TerminalStateException` is never returned. |
| UpdateJobExecution (iot-jobs-data) | See the state rules below. Each update replaces statusDetails when they are sent, increments versionNumber and returns executionState and jobDocument when asked. |

Every other official operation of both models, including CreateDynamicThingGroup, UpdateThingGroupsForThing, AssociateTargetsWithJob, the job template operations and StartCommandExecution, answers HTTP 501 `UnknownOperationException`.

## States

Job and execution states follow [Jobs and job execution states](https://docs.aws.amazon.com/iot/latest/developerguide/iot-jobs-lifecycle.html).

- A job is IN_PROGRESS when created. It is CANCELED after CancelJob. Otherwise it is COMPLETED, evaluated on read, once none of its executions is QUEUED or IN_PROGRESS ("For a snapshot job, the job status changes to COMPLETED when all of its job executions enter a terminal state"); a job without executions (a group without members) is COMPLETED at once. completedAt is the latest update of its executions. SCHEDULED and DELETION_IN_PROGRESS are never reported.
- The device sets the statuses the lifecycle table marks as "Initiated by device": IN_PROGRESS from QUEUED or IN_PROGRESS, and SUCCEEDED, FAILED or REJECTED from IN_PROGRESS. The page lists IN_PROGRESS, CANCELED and REMOVED as the exits of QUEUED, so a device cannot move a QUEUED execution straight to a terminal status. QUEUED, TIMED_OUT, REMOVED and CANCELED sent by a device answer `InvalidRequestException`; every other change, including any change of a terminal execution (SUCCEEDED, FAILED, TIMED_OUT, REJECTED, REMOVED, CANCELED), answers `InvalidStateTransitionException` (409).
- A pending execution whose thing was deleted reads as REMOVED and counts as terminal; its lastUpdatedAt stays the last stored update, because the deletion is not timestamped. A finished execution keeps its status.
- An expectedVersion that is not the current version of an UpdateJobExecution answers `InvalidRequestException` whose message starts with VersionMismatch. The API reference says such an update "is rejected with a VersionMismatch error" but lists no HTTP error for it, so the mapping is the simulator's.
- No timer exists: timeoutConfig and stepTimeoutInMinutes are refused, so TIMED_OUT is never reached.

## Refused input

CreateJob refuses targetSelection CONTINUOUS, documentSource (no Amazon S3 read), presignedUrlConfig, jobExecutionsRolloutConfig, abortConfig, timeoutConfig, jobExecutionsRetryConfig, schedulingConfig, namespaceId, jobTemplateArn, documentParameters, destinationPackageVersions and tags with `InvalidRequestException` before authorization and before anything is stored. UpdateJob refuses the same configurations, and DeleteJob, CancelJobExecution, DeleteJobExecution, ListJobs and ListJobExecutionsForThing refuse namespaceId. statusDetails hold at most 10 pairs whose values have at most 1024 characters; keys follow the model pattern `[a-zA-Z0-9:_-]+` of at most 128 characters.

## Authorization

Each operation checks the actions and resources the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/iot/iot.json) lists, before anything is read: AddThingToThingGroup and RemoveThingFromThingGroup on the thing ARN and the thing group ARN; CreateJob on the job ARN and on every target ARN (the job template and package resources apply only to refused members); DescribeJob, GetJobDocument, UpdateJob, CancelJob, DeleteJob and ListJobExecutionsForJob on the job ARN; DescribeJobExecution, CancelJobExecution and DeleteJobExecution on the job and the thing ARNs; ListJobExecutionsForThing, ListThingGroupsForThing on the thing ARN; ListThingsInThingGroup on the thing group ARN; ListJobs on `*`. The data plane checks `iotjobsdata:<operation>` on the thing ARN, as the [iotjobsdata reference](https://servicereference.us-east-1.amazonaws.com/v1/iotjobsdata/iotjobsdata.json) lists; its condition key iot:JobId is not supplied to policies. A deny on any one of the resources refuses the request.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Targets per job | 100; more answer `LimitExceededException` (410) | "Job Targets", AWS IoT Device Management endpoints and quotas |
| Thing groups per thing | 10; an 11th answers `InvalidRequestException` | "Maximum number of thing groups a thing can belong to", AWS IoT Core endpoints and quotas |
| Jobs per Region | 100000 stored jobs; more answer `LimitExceededException` | "Active snapshot jobs" quota, applied to every stored job (stricter than AWS for finished jobs) |
| Job executions per Region | 10000 | Simulator choice that bounds the database |
| Job bytes per Region | 32 MiB of job ids, targets, documents, descriptions, reason codes and comments | Simulator choice that bounds the database |
| statusDetails | 10 pairs, values of at most 1024 characters | "StatusDetail map key-value pairs" and value length quotas |
| Job document | 32768 characters | CreateJob API reference |
| List page | 100 entries when maxResults is absent; at most 250 | Simulator choice; the model's maxResults range |
| Data retention | Not applied: jobs stay until DeleteJob, although AWS keeps inactive job data for 730 days | "Data retention" quota |

TPS quotas are not enforced. Execution times on the data plane are whole epoch seconds (the model types them as long); on the control plane they are timestamps with milliseconds.

## Console

Open **AWS service catalog** and select **AWS IoT**. Below the registry resources, the **Jobs (Device Management)** panel lists every job through ListJobs (following nextToken), creates a job from thing names and `group:<name>` lines, and shows the selected job's details and every page of its executions. Cancel job and Delete job act on the job whose details are shown, with an optional force flag. Selecting another job aborts the load of the previous one.

## Tests

- `go test -run 'TestIoT' ./internal/aws/catalog/`: the lifecycle across a restart, membership bounds and ids, refusals without side effects, the job and execution state rules, device ordering, deleted things, list filters and signed pages, IAM per resource and deny, Region isolation, concurrent updates, limits, storage faults and damaged rows.
- `test/e2e/catalog_fixtures/iot.json` and `iot-jobs-data.json` (run by `test/e2e/aws_catalog_fixtures.py`): the SDK lifecycle against the built binary, a second team and a restart.
- `test/e2e/iot_device_jobs.py`: the SDK, the device API and the console panel in Chromium across a restart. No CI step runs it; it was run by hand.
- `node --test tools/console/test/iot-jobs.test.mjs`: console helpers.
- `formal/IoTJobExecutions.tla`: a finite model of membership, snapshot targeting, the device moves, cancellation with force and versions (see `formal/models.json` for its bounds and limits).
