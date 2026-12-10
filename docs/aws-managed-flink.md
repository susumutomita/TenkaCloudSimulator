# Amazon Managed Service for Apache Flink

The simulator stores Managed Service for Apache Flink applications, their versions and their tags as control-plane metadata in the team's SQLite database. It embeds no Apache Flink or SQL engine and runs no job. Every application therefore stays `READY`: nothing starts, stops, checkpoints or snapshots, and application code, input, output and VPC settings are never read. This page records what the pinned official model (botocore 1.41.6, service `kinesisanalyticsv2`, API version 2018-05-23, JSON 1.1, target prefix `KinesisAnalytics_20180523`) and the AWS documentation fix, and what the simulator decides for itself. The upstream issue (#73) asks for "applications, versions and snapshots; create/describe/start/stop/delete; do not fabricate Flink execution"; the parts that need execution stay refused, so the pull request says "Part of #73".

## Operations

The IAM prefix is `kinesisanalytics` and an application ARN is `arn:aws:kinesisanalytics:<region>:<account>:application/<name>`.

| Operation | Status | Notes |
| --- | --- | --- |
| CreateApplication, DescribeApplication, ListApplications, UpdateApplication, DeleteApplication | Served | Rules below. A refused call changes nothing. Authorization is evaluated before the application is looked up. |
| DescribeApplicationVersion, ListApplicationVersions | Served | One version per creation and per successful update. |
| TagResource, UntagResource, ListTagsForResource | Served | An application holds at most 50 user-defined tags (documented). |
| StartApplication, StopApplication, RollbackApplication | HTTP 501 `UnknownOperationException` | They start, stop or roll back a Flink job. The documentation allows `StopApplication` (without `Force`) only for a running application, and a rollback only for `UPDATING`, `AUTOSCALING` or `RUNNING`; no application here is ever in those states, and reporting `STARTING` or `RUNNING` would claim work nobody does. This follows how the other run APIs of the catalog (Glue, EMR Serverless) are handled. |
| CreateApplicationSnapshot, DescribeApplicationSnapshot, ListApplicationSnapshots, DeleteApplicationSnapshot, CreateSnapshot, DescribeSnapshot, ListSnapshots, DeleteSnapshot and the other enhanced snapshot operations | HTTP 501 | A snapshot is an Apache Flink savepoint of a running application's state ([developer guide](https://docs.aws.amazon.com/managed-flink/latest/java/how-snapshots.html)). With no job there is no state, so a snapshot would be invented data. |
| DescribeApplicationOperation, ListApplicationOperations, UpdateApplicationMaintenanceConfiguration, AddApplication* and DeleteApplication* configuration operations, DiscoverInputSchema, CreateApplicationPresignedUrl | HTTP 501 | Not part of the bounded scope; the configuration they edit is not stored. |

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/kinesisanalytics/kinesisanalytics.json), exactly the actions it lists per operation: `kinesisanalytics:CreateApplication` on `*` (the reference gives it no resource type) plus `iam:PassRole` on the execution role and, only when tags are sent, `kinesisanalytics:TagResource` on the new application ARN; `UpdateApplication` on the application ARN plus `iam:PassRole` on the new role when `ServiceExecutionRoleUpdate` is sent; `ListApplications` on `*`; every other served operation on the application ARN. The `iam:PassedToService` condition and the `aws:RequestTag`, `aws:ResourceTag` and `aws:TagKeys` condition keys are not evaluated by the local policy engine.

## Rules

| Member | Rule | Source |
| --- | --- | --- |
| ApplicationName | 1 to 128 characters of `[a-zA-Z0-9_.-]`, unique per Region; a duplicate is `ResourceInUseException` | model, error text unverified |
| RuntimeEnvironment | one of SQL-1_0, FLINK-1_6, FLINK-1_8, ZEPPELIN-FLINK-1_0, FLINK-1_11, FLINK-1_13, ZEPPELIN-FLINK-2_0, FLINK-1_15, ZEPPELIN-FLINK-3_0, FLINK-1_18, FLINK-1_19, FLINK-1_20 | model |
| ServiceExecutionRole | required, `arn:.*`, up to 2048 characters; not resolved against IAM | model |
| ApplicationMode | `STREAMING` or `INTERACTIVE`; stored and reported only when sent, because the default is not documented; the runtime and mode pairing is not checked | model |
| Tags | 1 to 200 per request in the model, at most 50 per application in total (`TooManyTagsException`); a repeated key in one request keeps its last value | model, [quotas](https://docs.aws.amazon.com/managed-flink/latest/java/limits.html) |
| ApplicationConfiguration, CloudWatchLoggingOptions | refused with `UnsupportedOperationException` (the documented error for "a specified parameter is not supported") because nothing would read them | simulator |
| ApplicationVersionId | 1 on creation; each successful `UpdateApplication` creates the next ("updates the ApplicationVersionId each time you update your application"); `ApplicationVersionUpdatedFrom` is the previous version | API reference |
| UpdateApplication | needs `CurrentApplicationVersionId`; a different value is `ConcurrentModificationException`. Only `ServiceExecutionRoleUpdate` changes anything. `RuntimeEnvironmentUpdate` is accepted only when it equals the stored runtime, because the documented upgrade paths are not modeled; `ApplicationConfigurationUpdate`, `RunConfigurationUpdate`, `CloudWatchLoggingOptionUpdates` and `ConditionalToken` (the simulator mints none) are refused with `InvalidArgumentException` | API reference, simulator |
| DeleteApplication | `CreateTimestamp` must equal the application's, compared in whole seconds because SDKs send whole epoch seconds; otherwise `ConcurrentModificationException`. Deleting removes the application, its versions and its tags at once and keeps no deleted row | API reference; the exception for a mismatch is unverified |
| DescribeApplication | `IncludeAdditionalDetails` is accepted and adds nothing, because no configuration is stored; no `ApplicationConfigurationDescription`, `CloudWatchLoggingOptionDescriptions` or `ConditionalToken` is returned | simulator |
| Versions | `ApplicationStatus` is `READY` for every version; `LastUpdateTimestamp` and `ApplicationVersionCreateTimestamp` are the creation time of that version | simulator |

Simulator choices the documentation leaves open, also stated in `Bounds`: at most 100 applications per Region and 1000 versions per application (`LimitExceededException`), 50 results per page when `Limit` is omitted (the model allows 1 to 50), creation order for `ListApplications` and ascending version order for `ListApplicationVersions`, and pagination tokens that are bound to the operation, Region and application and satisfy the `[a-zA-Z0-9_.-]+` pattern of the `ListApplications` token. Shape violations (a bad name, an unknown runtime, a missing required member) use the error the engine selects for the operation (`InvalidRequestException` where the operation models it, otherwise `InvalidArgumentException`); the documentation does not say which of the two AWS returns for which mistake.

## Not verified

- The state table of `StartApplication`, `StopApplication` and updates of a running application, the legacy snapshot quota and an applications-per-Region quota were not found in the pages read (the API reference, the developer guide on snapshots, and the quotas page), so none is modeled or invented.
- The Flink runtime upgrade paths, the runtime and mode pairing, and the order of the two list operations.
- The wording and the exact exception of several refusals (see the table).

## Storage and restart

State lives in the tables `aws_flink_applications` and `aws_flink_versions` of the team's SQLite database and survives a restart. Start-up writes no row. The service is new, so no row of an earlier release exists; a row whose current version or tags are damaged is reported as an internal error and left unchanged, and start-up never fails on a stored row. Time is not part of any rule, so no clock-evaluated state exists.

## Console, finite model and tests

The service catalog page for this service lists applications (following every `NextToken`), shows their versions, creates applications, replaces the execution role as a new version and deletes an application, through the same HTTP API as the SDK. `formal/ManagedFlinkApplications.tla` checks, with two mutant-sensitive Regions, that refused requests change nothing, a request touches only its own Region, a stale version never commits, version numbers advance by one without a gap, a duplicate create is refused and a delete needs the matching timestamp and removes every version. It is a bounded model, not a proof of the Go code. `test/e2e/catalog_fixtures/kinesisanalyticsv2.json` runs in `test/e2e/aws_catalog_fixtures.py`; `test/e2e/kinesisanalyticsv2_application.py` is a longer SDK script that no CI step runs and is run by hand.
