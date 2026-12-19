# AWS Device Farm

AWS Device Farm has a single API endpoint, `devicefarm.us-west-2.amazonaws.com` in US West (Oregon) ([AWS Device Farm endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/devicefarm.html)). The simulator serves every Device Farm operation only for requests signed for us-west-2; a request signed for another Region is refused with HTTP 400 ArgumentException before authorization or any read. AWS has no endpoint in other Regions to answer, so that error is a simulator choice. The e2e helpers and the console send us-west-2. Operation names, members, enumerations and errors come from the pinned botocore 1.41.6 model. Rules the simulator chose itself are marked as simulator choices.

This page covers the part of [issue #149](https://github.com/susumutomita/TenkaCloudSimulator/issues/149) that the simulator can serve truthfully: projects and device pools. Uploads and runs stay refused; see [What is not implemented](#what-is-not-implemented).

## Projects and device pools

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| Projects | CreateProject, GetProject, ListProjects, UpdateProject, DeleteProject | Generic catalog rows, as earlier releases stored them. `defaultJobTimeoutMinutes` defaults to 150. Get, Update and Delete look a project up by its ARN only, never by a name. DeleteProject also deletes the project's device pools and their tags in the same transaction. At most 50 projects (a simulator choice; AWS documents no project quota). |
| Device pools | CreateDevicePool, GetDevicePool, ListDevicePools, UpdateDevicePool, DeleteDevicePool | ARN `arn:aws:devicefarm:us-west-2:<account>:devicepool:<project id>/<pool id>`, looked up by that ARN only. `type` is always PRIVATE. Rules are stored as given and returned; they are never evaluated. [CreateDevicePool](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_CreateDevicePool.html) · [UpdateDevicePool](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_UpdateDevicePool.html) · [ListDevicePools](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_ListDevicePools.html) |
| Tags | TagResource, UntagResource, ListTagsForResource | Projects, device pools, instance profiles, test grid projects and VPC endpoint configurations, by ARN. |

Rules of device pools, from the pinned model's `Rule.attribute` documentation:

| Attribute | Operators |
| --- | --- |
| APPIUM_VERSION, INSTANCE_LABELS | CONTAINS |
| ARN, FORM_FACTOR, MANUFACTURER, PLATFORM | EQUALS, IN, NOT_IN |
| AVAILABILITY, FLEET_TYPE, REMOTE_ACCESS_ENABLED, REMOTE_DEBUG_ENABLED | EQUALS |
| INSTANCE_ARN | IN, NOT_IN |
| MODEL | CONTAINS, EQUALS, IN, NOT_IN |
| OS_VERSION | EQUALS, GREATER_THAN, GREATER_THAN_OR_EQUALS, IN, LESS_THAN, LESS_THAN_OR_EQUALS, NOT_IN |

Another operator for an attribute is refused with ArgumentException. Each rule must carry attribute, operator and value (a simulator choice: the model marks none of the three required). The value is a stringified JSON value as the API reference describes (for example `"\"ANDROID\""`); the simulator does not parse it. REMOTE_DEBUG_ENABLED is accepted and stored; the model says the filter is ignored because remote debugging is no longer supported. Names, rule values and descriptions may not hold control characters, except tabs and line breaks in a description (ArgumentException, a simulator choice). An empty name and an empty rule list are accepted, since the model allows them.

UpdateDevicePool changes only the members it names. `rules` replaces the whole rule list ("Rule updates are all-or-nothing"). `clearMaxDevices` true removes `maxDevices`; false changes nothing. The API reference says that a request using `clearMaxDevices` cannot use `maxDevices`; the simulator refuses a request that names both members, whatever the value of `clearMaxDevices`, with ArgumentException. What GetDevicePool returns can be sent back through UpdateDevicePool unchanged.

The simulator holds no curated (AWS-managed) device pool, so ListDevicePools without `type` returns the project's private pools and with `type` CURATED returns an empty list. AWS documents neither a device pool quota nor a ListDevicePools page size: a project holds at most 100 pools (LimitExceededException) and pages hold 50 pools with a `nextToken` bound to the project and the `type` filter; both numbers are simulator choices. Another token is refused with ArgumentException.

The service quotas on the endpoints page (concurrency, session length, run timeout, upload size) concern runs, remote access and uploads, which the simulator does not implement.

## Authorization and errors

Each operation evaluates its own `devicefarm:` action before anything is read, on the resource the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/devicefarm/devicefarm.json) names: CreateDevicePool and ListDevicePools on the project ARN; GetDevicePool, UpdateDevicePool and DeleteDevicePool on the device pool ARN. The reference lists no dependent action for these operations. A denied caller gets HTTP 403 AccessDeniedException, as the [Common Errors](https://docs.aws.amazon.com/devicefarm/latest/APIReference/CommonErrors.html) page lists, whether or not the named project or pool exists. A refused request changes nothing.

ArgumentException, NotFoundException and LimitExceededException are HTTP 400, as each operation's Errors section lists. A project or pool ARN of another Region or account, a pool ARN sent as a project ARN and the reverse are NotFoundException. A project row that an earlier release stored in another Region is kept in the database but no longer served, because Device Farm has no endpoint there.

## What is not implemented

The simulator has no device fleet, no presigned Amazon S3 upload URL and no package processing, so a run cannot be scheduled truthfully: a run needs devices selected by a pool and uploaded app and test packages. These operations return HTTP 501 UnknownOperationException: ScheduleRun, GetRun, ListRuns, StopRun, DeleteRun, CreateUpload, GetUpload, ListUploads, UpdateUpload, DeleteUpload, GetDevicePoolCompatibility, ListDevices, GetDevice, the network profile operations, GetAccountSettings, the offering operations, remote access sessions, jobs, suites, tests, artifacts, samples, unique problems, device instances, CreateTestGridUrl and the test grid session operations. Instance profiles, test grid projects and VPC endpoint configurations are stored metadata only.

## Console and tests

In **AWS service catalog**, select **AWS Device Farm**. Every request of this service, the generic tables included, goes to us-west-2 whatever Region is selected. The **Device pools** panel lists the projects and the device pools of the selected project, following every `nextToken`, and creates and deletes pools through the same API. A failed list or change is reported under its own name, and a pool list is shown only under the project it was read for.

`internal/aws/catalog/devicefarm_pool_test.go` covers the wire shapes, validation, Region binding, authorization (allow, deny and explicit deny), paging, the pool limit, restart, rows stored by the previous release, concurrent updates and storage faults. `test/e2e/devicefarm_pools.py` drives the workflow with boto3 against the built binary with two teams and a restart; no CI step runs it, so it is run by hand. `test/e2e/catalog_fixtures/devicefarm.json` runs under `test/e2e/aws_catalog_fixtures.py`. The finite model `formal/DeviceFarmDevicePools.tla` checks that pools belong to live projects, the pool limit and that denied, other-Region and both-maximum requests change nothing; it is not a proof of the implementation.
