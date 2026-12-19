# AWS Database Migration Service

The simulator serves AWS Database Migration Service (DMS) replication instances, Amazon S3 endpoints, full-load replication tasks and DMS Serverless replication configurations. A task or a serverless replication runs one bounded full load: the CSV tables that the source endpoint's `ExternalTableDefinition` describes are read from one local S3 bucket, validated against their column types and written to another local bucket, with the permissions of each endpoint's service access role. Records, per-table checkpoints and S3 bytes live in the team's SQLite database. Nothing connects to a database and nothing leaves the process.

This page records what the pinned official model (botocore 1.41.6, API version 2016-01-01, AWS JSON 1.1, target prefix `AmazonDMSv20160101`, signing name `dms`) and the AWS documentation fix, what the simulator decides itself, and what could not be checked. The replication subnet groups, event subscriptions, data providers, instance profiles and migration projects served before this change are unchanged stored records; they are described in [the catalog service table](aws-catalog-services.md).

## Sources read

- The pinned botocore model: operation, member and shape documentation, the error shapes of each operation and the waiters `EndpointDeleted`, `ReplicationInstanceAvailable`, `ReplicationInstanceDeleted`, `ReplicationTaskReady`, `ReplicationTaskRunning`, `ReplicationTaskStopped` and `ReplicationTaskDeleted`.
- The service authorization reference: <https://servicereference.us-east-1.amazonaws.com/v1/dms/dms.json> (actions, resources and the dependent actions of each operation).
- User guide pages: "Using Amazon S3 as a target for AWS Database Migration Service" (`CHAP_Target.S3`), "Using Amazon S3 as a source for AWS DMS" (`CHAP_Source.S3`), "Monitoring AWS DMS tasks" (`CHAP_Monitoring`: task status and table state), "Selection rules and actions" (`CHAP_Tasks.CustomizingTasks.TableMapping.SelectionTransformation.Selections`), "AWS DMS Serverless" and "AWS DMS Serverless components" (`CHAP_Serverless`, `CHAP_Serverless.Components`), "AWS DMS Serverless limitations", "Quotas for AWS Database Migration Service" (`CHAP_Limits`) and the release notes (`CHAP_ReleaseNotes`).
- The API reference "Common Errors" page: <https://docs.aws.amazon.com/dms/latest/APIReference/CommonErrors.html>.
- Not readable when checked (the pages returned only their title): `CHAP_Serverless.Monitoring`, `CHAP_Serverless.SupportedVersions`, `CHAP_Tasks.Status`. The statements below that depend on them are marked unverified.

## Operations

| Operation | Status | Notes |
| --- | --- | --- |
| CreateReplicationInstance | Served | Identifier stored lowercase, class `dms.<family>.<size>`, `AllocatedStorage` 1 to 30000, `EngineVersion` 3.5.4 (default) or 3.6.1, `AutoMinorVersionUpgrade` and `PubliclyAccessible` (default true), `ResourceIdentifier`. Available at once. |
| DescribeReplicationInstances | Served | Filters `replication-instance-arn`, `replication-instance-id`, `replication-instance-class`, `engine-version`. |
| DeleteReplicationInstance | Served | Refused with `InvalidResourceStateFault` while tasks use the instance. |
| CreateEndpoint | Served | `EngineName` `s3` only, see [Endpoints](#endpoints). |
| DescribeEndpoints | Served | Filters `endpoint-arn`, `endpoint-type`, `endpoint-id`, `engine-name`. |
| ModifyEndpoint | Served | Merges `S3Settings`, or replaces them with `ExactSettings` true; a rename is checked for uniqueness. |
| DeleteEndpoint | Served | Refused with `InvalidResourceStateFault` while a task or replication configuration uses the endpoint, as the reference requires ("All tasks associated with the endpoint must be deleted before you can delete the endpoint"). |
| CreateReplicationTask, ModifyReplicationTask, DeleteReplicationTask | Served | `full-load` only, see [Tasks](#replication-tasks). |
| DescribeReplicationTasks | Served | Filters `replication-task-arn`, `replication-task-id`, `migration-type`, `endpoint-arn`, `replication-instance-arn`; `WithoutSettings` drops `ReplicationTaskSettings`. |
| StartReplicationTask | Served | Runs the full load inside the request. |
| StopReplicationTask | Served, always refused | A task is never running, so the answer is `InvalidResourceStateFault`. |
| DescribeTableStatistics | Served | Filters `schema-name`, `table-name`, `table-state`; `MaxRecords` 20 to 500. |
| CreateReplicationConfig, ModifyReplicationConfig, DeleteReplicationConfig, DescribeReplicationConfigs | Served | See [DMS Serverless](#dms-serverless). |
| StartReplication, DescribeReplications, DescribeReplicationTableStatistics | Served | |
| StopReplication | Served, always refused | `InvalidResourceStateFault`. |
| Every other operation of the model (tags, certificates, `ModifyReplicationInstance`, `RebootReplicationInstance`, `MoveReplicationTask`, `ReloadTables`, `ReloadReplicationTables`, `TestConnection`, `DescribeConnections`, assessments, Fleet Advisor, metadata models, recommendations, data migrations, ...) | HTTP 501 `UnknownOperationException` | |

## IAM

Each served operation checks `dms:<Operation>` as the service authorization reference lists it:

| Operation | Resource checked |
| --- | --- |
| Describe operations | `*` |
| CreateReplicationInstance | the new instance ARN `arn:aws:dms:<region>:<account>:rep:<id>` |
| CreateEndpoint | the new endpoint ARN `...:endpoint:<id>`, then `iam:PassRole` on `S3Settings.ServiceAccessRoleArn` |
| ModifyEndpoint | the endpoint ARN, then `iam:PassRole` on a service access role the request supplies |
| CreateReplicationTask | the replication instance, the source endpoint and the target endpoint (the reference lists the `Endpoint` and `ReplicationInstance` resources, not the new task) |
| CreateReplicationConfig | the source and the target endpoint (the reference lists only `Endpoint`) |
| Other task and configuration operations, DescribeTableStatistics, DescribeReplicationTableStatistics | the task ARN `...:task:<id>` or the configuration ARN `...:replication-config:<id>` named in the request |

The reference also lists `dms:AddTagsToResource` for the create operations and `iam:PassRole` for CreateReplicationInstance, CreateReplicationTask and ModifyReplicationTask. Tags are refused, so no tagging action is checked; those three operations name no role in their input, so there is no role to check `iam:PassRole` on. Authorization runs before any lookup and outside the store transaction, so a denied caller learns nothing about whether the resource exists and nothing is changed. A denial is `AccessDeniedException` with HTTP 403, the status the Common Errors page gives.

## Errors

| Situation | Response |
| --- | --- |
| Invalid or unsupported input (another engine, an unsupported setting, CDC, a bad identifier, a bad table definition or mapping, a bad filter, `MaxRecords` or `Marker`) | `ValidationException`, HTTP 400. The other DMS operations of this catalog answer the same; the Common Errors page names the generic error `ValidationError`, which the catalog does not use. |
| Unknown resource in the Region, or a Describe call that matches nothing | `ResourceNotFoundFault`, HTTP 400. The waiters `EndpointDeleted`, `ReplicationInstanceDeleted` and `ReplicationTaskDeleted` expect this fault from a filtered Describe call. For an unfiltered Describe call in a Region with no such resource the same fault is the simulator's choice, not verified: no waiter or page read covers that case. |
| Identifier already used | `ResourceAlreadyExistsFault`, HTTP 400 (ModifyReplicationConfig models no such fault and answers `ValidationException`). |
| Repeated start, stop, delete of an endpoint or instance in use, modify of a started configuration | `InvalidResourceStateFault`, HTTP 400 |
| Quota | `ResourceQuotaExceededFault`, HTTP 400 |
| Missing IAM permission | `AccessDeniedException`, HTTP 403 |
| Storage failure or a damaged stored record | `InternalFailure`, HTTP 500; the request changes nothing. |

## Endpoints

Only Amazon S3 endpoints are accepted, because S3 is the only engine with a local backend. Every other `EngineName`, the database members (`Username`, `Password`, `ServerName`, `Port`, `DatabaseName`, `ExtraConnectionAttributes`), `KmsKeyId`, `CertificateArn`, an `SslMode` other than `none`, `Tags` and every other engine settings structure are refused, never stored.

`S3Settings` must hold `ServiceAccessRoleArn` (an IAM role ARN of the local account, required as the S3Settings reference states) and `BucketName`. Accepted settings and the defaults returned when omitted:

| Setting | Accepted values | Default |
| --- | --- | --- |
| `BucketFolder` | a folder; leading and trailing slashes are ignored, an empty segment is refused | none |
| `CsvDelimiter` | one character other than a double quote or a line break | `,` |
| `CsvRowDelimiter` | only `\n` | `\n` |
| `CompressionType` | only `none` | `none` |
| `DataFormat` | only `csv` | `csv` |
| `Rfc4180` | only `true` | `true` |
| `CsvNullValue` | text without the delimiter, a quote or a line break | none: an empty value is null |
| `ExternalTableDefinition` (source, required) | see below | |
| `IgnoreHeaderRows` (source) | 0 or 1 | 0 |
| `AddColumnName` (target) | boolean | false |
| `IncludeOpForFullLoad` (target) | boolean, not together with `AddColumnName` (the header name of the operation column is not documented) | false |

The top-level `ServiceAccessRoleArn` and `ExternalTableDefinition` members replace the S3Settings members; when a request supplies both, they must be equal, or it is refused with `ValidationException` before authorization, so `iam:PassRole` is always checked on the role that is stored. An endpoint is `active` at once; the role and the buckets are resolved only when a task runs.

### External table definition

One JSON object with `TableCount` and `Tables`. Each table has `TableName`, `TableOwner` (the schema), `TablePath` (a relative folder such as `hr/employee/`), `TableColumnsTotal` and `TableColumns`; each column has `ColumnName`, `ColumnType` and, where they apply, `ColumnLength`, `ColumnPrecision` and `ColumnScale`, plus `ColumnNullable` and `ColumnIsPk`. Counts may be numbers or numeric strings, as the S3 source example writes them. Unknown keys are refused.

| Column type | Accepted value |
| --- | --- |
| INT1, INT2, INT4, INT8 | a signed decimal integer in range |
| UINT1, UINT2, UINT4, UINT8 | an unsigned decimal integer in range |
| REAL4, REAL8 | a finite decimal number in range |
| NUMERIC | digits with an optional sign and fraction within `ColumnPrecision` (1 to 38) and `ColumnScale` (0 to 31) |
| STRING | at most `ColumnLength` bytes (required) |
| BOOLEAN | `true`, `false`, `1`, `0` in any case (the simulator's choice; the pages read list no literals) |
| DATE | `YYYY-MM-DD` |
| DATETIME | `YYYY-MM-DD HH:MM:SS` with up to nine fraction digits |

`BYTE`, `TIME`, `BLOB`, `CLOB` and `ColumnDateFormat` are refused. `ColumnNullable` and `ColumnIsPk` are stored and not enforced, because an S3 target holds no constraints. Limits chosen by the simulator: 10 tables, 100 columns per table.

## Replication tasks

- `MigrationType` must be `full-load`; `cdc` and `full-load-and-cdc` are refused because no change data is captured. `CdcStartTime`, `CdcStartPosition`, `CdcStopPosition`, `TaskData` and `Tags` are refused.
- `TableMappings` holds selection rules only (`rule-type` `selection`, numeric unique `rule-id`, unique `rule-name`, `object-locator` with `schema-name`, `table-name` and optionally `table-type` `table`, `rule-action` `include`, `exclude` or `explicit`, optional positive `load-order`). The user guide requires at least one selection rule; one must include tables. `%` is the only wildcard; an explicit rule takes no wildcard. A table is selected when an including rule matches and no excluding rule does; higher `load-order` loads first.
- `ReplicationTaskSettings` must be absent or `{}`: the runner honours no task setting.
- A new task is `ready` at once (AWS passes through `creating`).

`StartReplicationTask` runs the whole full load inside the request and answers the final state; the `starting` and `running` states never occur (AWS answers `starting` and runs in the background). The result is:

- `stopped` with `Stop Reason FULL_LOAD_ONLY_FINISHED` when at least one table is completed; `FullLoadFinishDate` is set only when no table errored.
- `failed` with `Stop Reason FATAL_ERROR` and `LastFailureMessage` when no table could be loaded, including when the mappings select no table.

Start types, following the `StartReplicationTaskType` reference:

| Type | Behaviour |
| --- | --- |
| `start-replication` | Loads every selected table. Refused with `InvalidResourceStateFault` after the first run ("valid only for tasks running for the first time"). |
| `resume-processing` | "For a full-load task, the resume-processing option will reload any tables that were partially loaded or not yet loaded": tables the checkpoint records as `Table completed` keep their target and statistics; the others are loaded. Refused with `InvalidResourceStateFault` on a task that has never run. |
| `reload-target` | Loads every selected table again and sets a new `FreshStartDate`. Refused with `InvalidResourceStateFault` on a task that has never run, because the reference names start-replication "the only valid action that can be used for the first time a task ... is run". |

`ReplicationTaskStats` reports `FullLoadProgressPercent`, `TablesLoaded`, `TablesErrored`, zero `TablesLoading` and `TablesQueued`, `ElapsedTimeMillis` 0 (the engine clock does not advance inside a request) and the start, stop and full-load dates.

## The full load

For each selected table, in order:

1. The bridge resolves the source endpoint's service access role: a local IAM role that trusts `dms.amazonaws.com` (the S3 target guide requires this trust) and whose identity policy allows `s3:ListBucket` on the source bucket and `s3:GetObject` on each source object (the S3 source guide lists both). The bucket must be in the request Region.
2. It reads the objects directly under `<BucketFolder>/<TablePath>` in key order; objects in nested folders and folder markers are skipped. Limits chosen by the simulator: 16 objects per table and 8 MiB per run.
3. Each object must be UTF-8 CSV without a byte order mark, NUL or carriage return (the row delimiter is `\n`), quoted as RFC 4180, with exactly `TableColumnsTotal` fields per record. With `IgnoreHeaderRows` 1 the first record of each object is skipped, whatever its field count. An empty value (or `CsvNullValue`) is null; every other value must pass its column type. Empty lines are skipped.
4. A table with no rows writes no object, as the S3 target guide creates a folder only "for each source table that contains records". Otherwise the target role must allow `s3:PutObject` on `<BucketFolder>/<schema>/<table>/LOAD00000001.csv` (the guide's full-load file name), and that one object is written: an `AddColumnName` header row, an `I` column first with `IncludeOpForFullLoad`, the values as read (null as an empty value or the target `CsvNullValue`), RFC 4180 quoting where the target delimiter, a quote or a line break requires it, `\n` after each row.

Each table runs inside a SQLite savepoint. A refused role, bucket, object or permission, a data error or a limit rolls back that table's writes and records it as `Table error` with the message; the other tables still load. A storage failure fails the whole request with HTTP 500 and changes nothing. Bucket policies, KMS, versioning rules, `ExpectedBucketOwner`, `s3:DeleteObject` and `s3:PutObjectTagging` (which the guide's example policy grants) are not evaluated. A reload overwrites `LOAD00000001.csv` and does not delete other objects.

`DescribeTableStatistics` and `DescribeReplicationTableStatistics` serve per table `FullLoadRows`, `TableState` (`Table completed` or `Table error`, two of the states the monitoring guide lists), `FullLoadStartTime`, `FullLoadEndTime` (completed tables), `LastUpdateTime`, `FullLoadReloaded` false and zero for the insert, update, delete, DDL and DynamoDB-only counters. Validation and resync fields are not served.

## DMS Serverless

- `CreateReplicationConfig` accepts `ReplicationType` `full-load` only, the same `TableMappings`, `ReplicationSettings` absent or `{}` and `ComputeConfig` with `MaxCapacityUnits` (required) and `MinCapacityUnits` (default 1) from the documented DCU values 1, 2, 4, 8, 16, 32, 64, 128, 192, 256 and 384, and `MultiAZ` stored. `AvailabilityZone`, `DnsNameServers`, `KmsKeyId`, `PreferredMaintenanceWindow`, `ReplicationSubnetGroupId`, `VpcSecurityGroupIds`, `SupplementalSettings` and `Tags` are refused. The identifier follows the task identifier rule (the simulator's choice; the reference states no rule). The user guide lists Amazon S3 as a supported source and target of DMS Serverless.
- Each configuration has one replication. `DescribeReplications` lists it with `Status` `created` until its first start. The status strings are lowercase like the task statuses; the user guide writes the states both as `CREATED` and as lowercase log values, and the monitoring page could not be read, so the case is the simulator's choice.
- `StartReplication` runs the full load like a task. The first run must use `start-replication` ("the only valid value for the first run"); later runs use `reload-target`. `resume-processing` is refused with `ValidationException`, as the reference states it "isn't applicable for a full-load replication". `PremigrationAssessmentSettings` and CDC positions are refused. The replication becomes `stopped` with `Stop Reason FULL_LOAD_ONLY_FINISHED` or `failed` with `FailureMessages`.
- `ModifyReplicationConfig` is allowed only while the replication is `created` or `failed`, as its reference states ("As soon as you have initially started a replication with a given configuration, you can't modify that configuration, even if you stop it"). Every `ComputeConfig` member is optional there: the supplied members replace the stored ones and the result is validated. A new source or target endpoint must exist and have the right endpoint type.
- `ProvisionData`, deprovisioning, `ReplicationDeprovisionTime` and the 48-hour resume window are not modeled.

## Pagination, quotas and identity

- Describe operations page in creation order with an opaque `Marker` bound to the Region and the filters; a table statistics `Marker` is also bound to the run it pages, so a later run refuses it with `ValidationException`. `MaxRecords` is 20 to 100 (default 100) as documented, and 20 to 500 for DescribeTableStatistics. DescribeReplicationConfigs, DescribeReplications and DescribeReplicationTableStatistics document no range; the simulator accepts 1 to 100, 1 to 100 and 1 to 500. DescribeReplicationConfigs documents no filter names; the simulator accepts `replication-config-arn` and `replication-config-id`, the names DescribeReplications documents.
- Quotas per account and Region from the quotas page, enforced inside the write transaction with `ResourceQuotaExceededFault`: 60 replication instances, 1000 endpoints, 600 tasks, 200 tasks per replication instance and 100 DMS Serverless replications. The quota of 100 endpoints per replication instance is not enforced.
- Identifiers are unique per Region as written, except replication instance identifiers, which the reference says are stored lowercase. Endpoint, task and replication configuration identifiers are limited to 255 characters, the simulator's limit, because the references state none. `ResourceIdentifier` (up to 31 characters) replaces the generated 26-character ARN suffix.
- Records live in the service's own tables, survive a restart and are isolated per Region; an ARN of another Region or account is `ResourceNotFoundFault`. Each team has its own process, database and token authority.

## Versions and availability

The release notes give the current default replication engine as 3.5.4 and announce 3.6.1 as the next default; they list 3.5.3 (no new instances after February 28, 2026; end of life June 30, 2026) and 3.6.0 (no new instances after April 27, 2026; end of life July 27, 2026), both past their no-new-instance dates at the time of writing, and 3.5.4 with no new instances after January 31, 2027 and end of life March 31, 2027. The simulator therefore creates instances only with 3.5.4 or 3.6.1. No end of support of DMS itself was found in the pages read; the middle part of the release notes was only read as a summary.

## Dependencies

| Dependency | Use | State |
| --- | --- | --- |
| IAM (native) | service access role, trust and identity policy; `iam:PassRole` of the caller | used |
| Amazon S3 (native) | source and target buckets and objects | used |
| KMS, Secrets Manager, VPC, SNS, CloudWatch | endpoint encryption and credentials, networking, notifications, logs | not used; the members that would need them are refused |

## Tests

- Go: `internal/aws/catalog/dms_replication_test.go` and `dms_lifecycle_test.go` (wire shapes, refusals without side effects, quotas, Region isolation, IAM allow, deny and explicit deny, pagination, restart, storage faults swept over every write, concurrency, rows of the previous release) and `internal/aws/dms_bridge_test.go` (the bridge over the native S3 and IAM stores).
- Console: `tools/console/test/dms-replication.test.mjs`.
- SDK: the `dms` fixture of `test/e2e/aws_catalog_fixtures.py` (two teams, a participant without permissions, restart, cleanup) and `test/e2e/dms_full_load.py`, which drives the S3 workflow with a restart. The script is run by hand against the built binary and is not part of CI:

```
SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/dms_full_load.py
```

- Formal: `formal/DMSFullLoadCheckpoint.tla` checks refusal frames, the single first start, per-table rollback, resume and reload coverage and the status rule over two tables and three starts. Bounded model checking is not an implementation proof.
