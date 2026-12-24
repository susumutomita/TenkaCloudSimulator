# AWS Device Farm

AWS Device Farm has a single API endpoint, `devicefarm.us-west-2.amazonaws.com` in US West (Oregon) ([AWS Device Farm endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/devicefarm.html)). The simulator serves every Device Farm operation only for requests signed for us-west-2; a request signed for another Region is refused with HTTP 400 ArgumentException before authorization or any read. AWS has no endpoint in other Regions to answer, so that error is a simulator choice. The e2e helpers and the console send us-west-2. Operation names, members, enumerations and errors come from the pinned botocore 1.41.6 model. Rules the simulator chose itself are marked as simulator choices.

This page covers the part of [issue #149](https://github.com/susumutomita/TenkaCloudSimulator/issues/149) that the simulator can serve truthfully: projects, device pools, uploads and runs. No device exists, so a run is scheduled and ends, but no test is ever executed; see [Runs](#runs) and [What is not implemented](#what-is-not-implemented).

## Projects and device pools

| Resource | Operations | Local behaviour |
| --- | --- | --- |
| Projects | CreateProject, GetProject, ListProjects, UpdateProject, DeleteProject | Generic catalog rows, as earlier releases stored them. `defaultJobTimeoutMinutes` defaults to 150. Get, Update and Delete look a project up by its ARN only, never by a name. DeleteProject refuses a project with an active run ("You cannot delete a project if it has an active run or session", [DeleteProject](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_DeleteProject.html)) and otherwise deletes the project's device pools, uploads, stored files and runs with their tags in the same transaction. At most 50 projects (a simulator choice; AWS documents no project quota). |
| Device pools | CreateDevicePool, GetDevicePool, ListDevicePools, UpdateDevicePool, DeleteDevicePool | ARN `arn:aws:devicefarm:us-west-2:<account>:devicepool:<project id>/<pool id>`, looked up by that ARN only. `type` is always PRIVATE. Rules are stored as given and returned; they are never evaluated. [CreateDevicePool](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_CreateDevicePool.html) · [UpdateDevicePool](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_UpdateDevicePool.html) · [ListDevicePools](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_ListDevicePools.html) |
| Tags | TagResource, UntagResource, ListTagsForResource | Projects, device pools, runs, instance profiles, test grid projects and VPC endpoint configurations, by ARN. An upload cannot be tagged (ArgumentException): [ListTagsForResource](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_ListTagsForResource.html) does not list it. |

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

The service quotas on the endpoints page (concurrency and session length) concern devices, which the simulator does not have.

## Uploads

| Operation | IAM resource | Local behaviour |
| --- | --- | --- |
| [CreateUpload](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_CreateUpload.html) | project | Stores an INITIALIZED, PRIVATE upload with ARN `arn:aws:devicefarm:us-west-2:<account>:upload:<project id>/<upload id>` and returns its `url`. |
| [GetUpload](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_GetUpload.html), [DeleteUpload](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_DeleteUpload.html) | upload | By ARN. Delete also removes the stored file. |
| [ListUploads](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_ListUploads.html) | project | Uploads of the project, optionally of one `type`. |

`url` is an address of this simulator, `http://127.0.0.1:<port>/_devicefarm/uploads/<project id>/<upload id>`, in place of a presigned Amazon S3 URL. Send the file with PUT:

```sh
curl -T app.apk -H "X-Simulator-Token: $TOKEN" "$URL"
```

The URL carries no authority of its own, unlike a presigned URL of AWS: like every request it needs the simulator token. The PUT is authorized as `devicefarm:CreateUpload` on the project and a GET, which returns the stored file, as `devicefarm:GetUpload` on the upload. The PUT works once and for 24 hours after CreateUpload ("The URL expires after 24 hours", [Automating Device Farm](https://docs.aws.amazon.com/devicefarm/latest/developerguide/api-ref.html)); later it is HTTP 403. The Content-Type of the PUT is not compared with `contentType`. A file may hold 8 MiB, and all files together 64 MiB; both are simulator bounds (AWS documents 4 GB for an app).

The simulator checks the file while it answers the PUT, so PROCESSING is never reported. The result is SUCCEEDED, or FAILED with a message. For an archive the message starts with a code, named as [Troubleshooting Device Farm](https://docs.aws.amazon.com/devicefarm/latest/developerguide/troubleshooting-packaging.html) names them; the guide does not list a code for every upload type, so `EXTERNAL_DATA_UNZIP_FAILED` and the Node.js and Ruby `…_UNZIP_FAILED` codes are the simulator's. A test spec has a message without a code:

| Upload type | File name | Checked |
| --- | --- | --- |
| ANDROID_APP | `.apk` | ZIP archive with `AndroidManifest.xml` |
| IOS_APP | `.ipa` | `Payload`, an `.app` directory in it, and its `Info.plist` |
| APPIUM and APPIUM_WEB `JAVA_JUNIT`, `JAVA_TESTNG` packages | `.zip` | `dependency-jars` with a `.jar`, and a `*-tests.jar` |
| APPIUM and APPIUM_WEB `PYTHON` packages | `.zip` | `tests` and `requirements.txt` |
| APPIUM and APPIUM_WEB `NODE`, `RUBY` packages, EXTERNAL_DATA | `.zip` | ZIP archive |
| INSTRUMENTATION_TEST_PACKAGE | `.apk` or `.zip` | `AndroidManifest.xml` |
| XCTEST_TEST_PACKAGE | `.zip` | an `.xctest` directory and its `Info.plist` |
| XCTEST_UI_TEST_PACKAGE | `.ipa` or `.zip` | `.ipa`: `Payload`, the `.app`, `Plugins`, the `.xctest` and both `Info.plist`; `.zip`: an `.app` directory or an `.ipa` |
| `*_TEST_SPEC` | `.yml` or `.yaml` | YAML of at most 256 KiB with `version: 0.1` and only the phases `install`, `pre_test`, `test` and `post_test` |

Only the names in an archive are read, never the entries. Signatures, the values of manifests and property lists, class files and Python dependencies are not checked, so the other codes of the guide never occur, and `metadata` is never returned. The file name rules follow the CreateUpload reference; the test spec, instrumentation and XCTest UI names follow the developer guide, which uses them although the reference asks for `.zip`. The guide's `.zip` app of an iOS simulator build is refused. WEB_APP is ArgumentException as documented, and so are the Calabash, UI Automation and UI Automator types, which the reference no longer lists.

## Runs

| Operation | IAM resource | Local behaviour |
| --- | --- | --- |
| [ScheduleRun](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_ScheduleRun.html) | project, device pool and every upload the request names; `iam:PassRole` on `configuration.executionRoleArn` ([IAM execution role](https://docs.aws.amazon.com/devicefarm/latest/developerguide/custom-test-environments-iam-roles.html)) | Stores a run with ARN `arn:aws:devicefarm:us-west-2:<account>:run:<project id>/<run id>`. |
| [GetRun](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_GetRun.html), [StopRun](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_StopRun.html), [DeleteRun](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_DeleteRun.html) | run | By ARN. An active run cannot be deleted, as documented; a run that ended cannot be stopped (a simulator choice). Both are ArgumentException. |
| [ListRuns](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_ListRuns.html) | project | Runs of the project, oldest first. |
| [ListJobs](https://docs.aws.amazon.com/devicefarm/latest/APIReference/API_ListJobs.html) | run | Always an empty list: a run has one job per device, and no device takes one. |

No device exists, so a run never starts:

| When | `status` | `result` | `message` |
| --- | --- | --- | --- |
| After ScheduleRun | PENDING_DEVICE | PENDING | Waiting for a device. The simulator has none, so no test will run. |
| 5 minutes later on the simulator clock | COMPLETED | ERRORED | The simulator has no device: the run never started and no test ran. |
| StopRun before that | COMPLETED | STOPPED | Stopped by StopRun while waiting for a device: no test ran. |

The 5 minutes are a simulator choice; AWS starts a run "typically within a few minutes" and keeps it queued for up to 24 hours. No run is ever PASSED. `started`, `webUrl`, `parsingResultUrl` and `resultCode` are never returned, and `totalJobs`, `completedJobs`, every counter, `deviceMinutes` and `matchedDevicesCount` stay 0.

ScheduleRun requires exactly one of `devicePoolArn` and `deviceSelectionConfiguration`; an `appArn`, except for APPIUM_WEB tests, which refuse it; and a `testPackageArn`, except for BUILTIN_FUZZ, which refuses it. Uploads must be SUCCEEDED, belong to the project and have the type the test needs (`<test type>_TEST_PACKAGE`, `<test type>_TEST_SPEC`, EXTERNAL_DATA for `extraDataPackageArn`, an app of the same platform for `auxiliaryApps`); BUILTIN_FUZZ and INSTRUMENTATION need an Android app, XCTEST and XCTEST_UI an iOS app. `event_count` (1 to 10000), `throttle` (0 to 1000) and `seed` of a fuzz test are checked, device filters follow the documented operators, and `jobTimeoutMinutes` is 1 to 150 ([Limits](https://docs.aws.amazon.com/devicefarm/latest/developerguide/limits.html)). `networkProfileArn` ("Reserved for internal use"), environment variable names that start with `DEVICEFARM_` and a role of another account are refused. All of these are ArgumentException; a missing resource is NotFoundException.

The run's `executionRoleArn`, `environmentVariables` and `jobTimeoutMinutes` replace those of the project. The remaining settings are stored and have no effect, because nothing runs; those that the Run shape of the pinned model does not have, such as the test package, filter and parameters, are not returned. The values of device filters are not checked. A project holds at most 100 uploads and 100 runs (LimitExceededException, simulator choices), and neither expires.

## Authorization and errors

Each operation evaluates its own `devicefarm:` action before anything is read, on the resource the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/devicefarm/devicefarm.json) names: CreateDevicePool and ListDevicePools on the project ARN; GetDevicePool, UpdateDevicePool and DeleteDevicePool on the device pool ARN; uploads and runs as the tables above state. The reference lists no dependent action for these operations. A denied caller gets HTTP 403 AccessDeniedException, as the [Common Errors](https://docs.aws.amazon.com/devicefarm/latest/APIReference/CommonErrors.html) page lists, whether or not the named project or pool exists. A refused request changes nothing.

ArgumentException, NotFoundException and LimitExceededException are HTTP 400, as each operation's Errors section lists. A project or pool ARN of another Region or account, a pool ARN sent as a project ARN and the reverse are NotFoundException. A project row that an earlier release stored in another Region is kept in the database but no longer served, because Device Farm has no endpoint there.

## What is not implemented

The simulator has no device fleet, so nothing executes a test and no job, suite, test or artifact exists. These operations return HTTP 501 UnknownOperationException: UpdateUpload, GetDevicePoolCompatibility, ListDevices, GetDevice, the network profile operations, GetAccountSettings, the offering operations, remote access sessions, GetJob, StopJob, suites, tests, artifacts, samples, unique problems, device instances, CreateTestGridUrl and the test grid session operations. Instance profiles, test grid projects and VPC endpoint configurations are stored metadata only.

## Console and tests

In **AWS service catalog**, select **AWS Device Farm**. Every request of this service, the generic tables included, goes to us-west-2 whatever Region is selected. The **Device pools** panel lists the projects and the device pools of the selected project, following every `nextToken`, and creates and deletes pools through the same API. Uploads and runs use the generic tables; the console does not send a file, so use the upload's `url`. A failed list or change is reported under its own name, and a pool list is shown only under the project it was read for.

`internal/aws/catalog/devicefarm_pool_test.go` covers the wire shapes, validation, Region binding, authorization (allow, deny and explicit deny), paging, the pool limit, restart, rows stored by the previous release, concurrent updates and storage faults of device pools. `internal/aws/catalog/devicefarm_runs_test.go` covers the path from an upload to a run that ends without a device, its refusals and its permissions. `test/e2e/devicefarm_pools.py` drives the workflow with boto3 against the built binary with two teams and a restart; no CI step runs it, so it is run by hand. `test/e2e/catalog_fixtures/devicefarm.json` runs under `test/e2e/aws_catalog_fixtures.py`. The finite model `formal/DeviceFarmDevicePools.tla` covers device pools only: it checks that pools belong to live projects, the pool limit and that denied, other-Region and both-maximum requests change nothing; it is not a proof of the implementation.
