# Amazon Aurora

Amazon Aurora is managed through the Amazon RDS API (Query protocol, `Version 2014-10-31`, signing name `rds`, `rds:` IAM actions) and queried through the RDS Data API (`rds-data`, rest-json, `POST /Execute`). The simulator serves both from the pinned botocore 1.41.6 models in each team's own process and SQLite database. It runs no MySQL or PostgreSQL engine: an Aurora DB cluster is a record with a lifecycle, and `ExecuteStatement` runs one statement of a small SQL subset that the simulator parses and executes itself over rows it stores per DB cluster. No endpoint, address or port exists and nothing leaves the process. Issue: #122. [Pinned RDS model](https://github.com/boto/botocore/blob/1.41.6/botocore/data/rds/2014-10-31/service-2.json) · [Pinned RDS Data API model](https://github.com/boto/botocore/blob/1.41.6/botocore/data/rds-data/2018-08-01/service-2.json)

## Operations

| Operation | Local behaviour |
| --- | --- |
| CreateDBCluster (Engine `aurora-mysql` or `aurora-postgresql`) | Needs `MasterUsername` (1 to 16 letters or numbers, first a letter, as the CreateDBCluster reference states). `EngineMode` must be omitted or `provisioned` (Aurora Serverless v2 also uses it) and is returned as `provisioned`; `serverless`, `global`, `multimaster` and `parallelquery` are refused with `InvalidParameterValue`. `HttpEndpointEnabled` is `false` unless `EnableHttpEndpoint` is true. Passwords, managed master secrets and ports stay refused as for every RDS record. [CreateDBCluster](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_CreateDBCluster.html) |
| DescribeDBClusters | `Status` is `creating` for 3 seconds after creation, then `available`, evaluated on every read against the engine clock. `DBClusterMembers` lists the Aurora DB instances that name the cluster, oldest first; the oldest is the writer (`IsClusterWriter` true). Responses of writes list no members. |
| ModifyDBCluster | Needs an `available` cluster (`InvalidDBClusterStateFault`). `EngineVersion` cannot change (`InvalidParameterValue`): upgrades and their documented paths are not simulated. `DeletionProtection` true keeps the cluster from being deleted (`InvalidParameterCombination`), but not its instances. `EnableHttpEndpoint` true needs a Data API engine version (below). |
| DeleteDBCluster | Refused with `InvalidDBClusterStateFault` ("Cluster cannot be deleted, it still contains DB instances in non-deleting state.") while DB instances name the cluster, as the DeleteDBCluster reference requires each instance to be deleted first (its newer `DeleteDBInstances` member is not in the pinned model). State `SkipFinalSnapshot` true or name a `FinalDBSnapshotIdentifier` (1 to 255 characters), not both and not neither (`InvalidParameterValue`). The final snapshot needs an `available` cluster and is stored with the SQL data in the transaction of the delete: when its name exists (`DBClusterSnapshotAlreadyExistsFault`) or a limit is reached (`SnapshotQuotaExceeded`), or the `KmsKeyId` of the cluster is not usable (`KMSKeyNotAccessibleFault`, see [Encryption](#restore-and-copy-of-a-snapshot)), the cluster and its data stay. `SkipFinalSnapshot` true deletes such a cluster. The cluster's SQL tables are deleted in the same transaction. IAM: `rds:DeleteDBCluster` on the cluster, and with a final snapshot also on the snapshot, and `rds:CreateDBClusterSnapshot` on both. [DeleteDBCluster](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DeleteDBCluster.html) |
| CreateDBInstance (Aurora engine) | Must name an existing Aurora DB cluster of the same engine in `DBClusterIdentifier` (`InvalidParameterValue` without it or for another engine, `DBClusterNotFoundFault` for a missing one). A cluster holds at most 16 instances: one writer and the 15 Aurora Replicas of "Replication with Amazon Aurora" (`InstanceQuotaExceeded`). No instance of another engine may name an Aurora DB cluster. The instance is `creating` for 3 seconds, then `available`. |
| DescribeDBInstances, ModifyDBInstance, RebootDBInstance, DeleteDBInstance | ModifyDBInstance needs an `available` Aurora instance (`InvalidDBInstanceState`) and cannot change its `EngineVersion`; `NewDBInstanceIdentifier` [renames](aws-rds.md) it and reboots it. RebootDBInstance needs one too and makes it `rebooting` for 3 seconds; the Data API answers `DatabaseUnavailableException` while the writer reboots. DeleteDBInstance follows the existing RDS rules. |
| CreateDBClusterSnapshot | Takes a manual snapshot of an `available` Aurora DB cluster under the lifecycle (`InvalidDBClusterStateFault` otherwise, also for every other DB cluster). The snapshot keeps the cluster's engine, engine mode and version, master user name, creation time, encryption and storage settings, and a copy of every table and row of the [SQL subset](#the-sql-subset) as they are when the request is served; later statements do not reach it. A cluster with `CopyTagsToSnapshot` true gives its tags to a snapshot whose request has no tags. It is `creating` (`PercentProgress` 0) for 3 seconds, then `available` (`PercentProgress` 100). Identifiers are 1 to 63 letters, digits or hyphens, start with a letter, neither end with a hyphen nor contain two consecutive hyphens, and are stored in lowercase. A duplicate is `DBClusterSnapshotAlreadyExistsFault`. [CreateDBClusterSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_CreateDBClusterSnapshot.html) |
| DescribeDBClusterSnapshots | Filters by `DBClusterIdentifier` (whether or not the cluster still exists) or names one `DBClusterSnapshotIdentifier`, not both (`InvalidParameterValue`, as the reference says). `SnapshotType` `manual` lists the snapshots; `automated`, `shared` and `public` list nothing because only manual snapshots exist. `IncludeShared` and `IncludePublic` are accepted; nothing is shared or public. `DbClusterResourceId` is refused. Pages with `MaxRecords` 20 to 100 and `Marker`. An unknown snapshot name is `DBClusterSnapshotNotFoundFault`. |
| DeleteDBClusterSnapshot | Needs an `available` snapshot (`InvalidDBClusterSnapshotStateFault`) and removes its SQL data with it. Snapshots outlive their cluster until they are deleted. |
| RestoreDBClusterFromSnapshot | Creates a new cluster with the data of a snapshot. See [Restore and copy](#restore-and-copy-of-a-snapshot). [RestoreDBClusterFromSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_RestoreDBClusterFromSnapshot.html) |
| CopyDBClusterSnapshot | Copies a snapshot with its data. See [Restore and copy](#restore-and-copy-of-a-snapshot). [CopyDBClusterSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_CopyDBClusterSnapshot.html) |
| ExecuteStatement (`rds-data`) | Runs one statement of the SQL subset below. [ExecuteStatement](https://docs.aws.amazon.com/rdsdataservice/latest/APIReference/API_ExecuteStatement.html) |

RestoreDBClusterToPointInTime serves [Amazon DocumentDB](aws-documentdb.md#snapshots-restore-and-clones) clusters only and answers `InvalidParameterValue` for an Aurora cluster. The snapshot attribute operations, FailoverDBCluster, EnableHttpEndpoint, DisableHttpEndpoint, global clusters, and the Data API operations BatchExecuteStatement, BeginTransaction, CommitTransaction, RollbackTransaction and ExecuteSql answer HTTP 501 `UnknownOperationException`. Use `ModifyDBCluster` with `EnableHttpEndpoint` to turn the Data API on or off. StartDBCluster and StopDBCluster serve Amazon DocumentDB and Neptune clusters only; for an Aurora cluster they answer HTTP 400 `InvalidDBClusterStateFault`, because its database keeps running (a simulator limit; AWS can stop an Aurora cluster).

## Restore and copy of a snapshot

RestoreDBClusterFromSnapshot creates an Aurora DB cluster that is `creating` for 3 seconds, then `available`.

- From the snapshot: the tables and rows, `MasterUsername`, `DatabaseName`, `EngineVersion`, `BackupRetentionPeriod` ("Uses existing setting" in the reference) and the encryption settings.
- From the request, or the default of a new cluster: parameter, option, subnet and security groups, tags, Availability Zones, `StorageType`, `EnableIAMDatabaseAuthentication`, `CopyTagsToSnapshot` and the other settings.
- The new cluster has no DB instance, as the reference states ("This operation only restores the DB cluster, not the DB instances for that DB cluster"), and its Data API is off, because the request has no member for it. Create an instance with CreateDBInstance and send ModifyDBCluster with `EnableHttpEndpoint` before ExecuteStatement can read the data.
- Refused with `InvalidParameterValue`: an `Engine`, `EngineVersion` or `DatabaseName` other than that of the snapshot (AWS restores to some newer versions and renames the database), `KmsKeyId`, `Port`, and everything CreateDBCluster refuses. An existing cluster name is `DBClusterAlreadyExistsFault`.

CopyDBClusterSnapshot copies a snapshot inside its Region and account. The copy is `creating` for 3 seconds, reports `SourceDBClusterSnapshotArn`, and takes the tags of the source when `CopyTags` is true. `KmsKeyId` and `PreSignedUrl` are refused with `InvalidParameterValue`, so an unencrypted snapshot cannot become an encrypted copy.

Both operations:

- take the name or the ARN of a DB cluster snapshot of this Region and account. Another ARN, such as that of a DB snapshot, is `InvalidParameterValue`; an unknown name is `DBClusterSnapshotNotFoundFault` (HTTP 404).
- answer `InvalidDBClusterSnapshotStateFault` for a snapshot that is still `creating`, for one that holds no data (stored by an earlier release, or of a Neptune cluster), and for a damaged one. A snapshot is stored with the size and the SHA-256 of its data, and both are compared again before the data is used.
- change nothing when they fail.

**Encryption.** `StorageEncrypted` and `KmsKeyId` are settings. The simulator encrypts no SQL data, neither of a cluster nor of a snapshot. A snapshot that names a `KmsKeyId` is restored or copied, and the final snapshot of a cluster that names one is taken, only while that key ID, key ARN, alias name or alias ARN leads to an enabled key of the simulator's KMS in this Region; otherwise the answer is `KMSKeyNotAccessibleFault`. `alias/aws/rds`, the AWS managed key, is always usable. CreateDBCluster and CreateDBClusterSnapshot store the key without checking it, as before, so enable the key or create the alias before you restore. An alias is resolved again at each use. `kms:*` permissions are not evaluated.

| Operation | IAM actions, checked before anything is read ([reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonrds.html)) |
| --- | --- |
| RestoreDBClusterFromSnapshot | `rds:RestoreDBClusterFromSnapshot` on the new cluster, the snapshot and each subnet, cluster parameter and option group the request names; `rds:AddTagsToResource` on the cluster with tags; `iam:PassRole` on `MonitoringRoleArn` |
| CopyDBClusterSnapshot | `rds:CopyDBClusterSnapshot` on the source and the target; `rds:AddTagsToResource` on the target with tags. The reference lists the snapshot type once and does not say which of them it means. |

Not done: point-in-time restore, automated snapshots, restore from Amazon S3 or from a DB snapshot, copies to another Region or account, sharing (snapshot attributes) and exports.

## Data API preconditions

The checks run in this order, and each answers the modeled error of the Data API reference:

1. `rds-data:ExecuteStatement` on `resourceArn`, then `secretsmanager:GetSecretValue` on `secretArn`. The service authorization reference lists only the cluster resource for ExecuteStatement; the second check follows "Authorizing access to RDS Data API": "Both Data API and AWS Secrets Manager authorize users. If you don't have permissions for all actions defined in a policy, you get an AccessDeniedException error." Both run before anything is read, so a denied caller gets HTTP 403 `AccessDeniedException` whether or not the cluster exists.
2. `resourceArn` must be an Aurora DB cluster of this account and Region with `HttpEndpointEnabled` true; otherwise `HttpEndpointNotEnabledException` ("HttpEndpoint isn't enabled for cluster ..."), the message the Data API troubleshooting page gives for a cluster without the Data API or an ARN that does not match a cluster.
3. The cluster must be `available` (`InvalidResourceStateException`); a cluster stored by an earlier simulator release is always refused this way.
4. It must have a DB instance (`DatabaseNotFoundException`, HTTP 404), its writer must be `available` (`DatabaseUnavailableException`, HTTP 504), and the writer must not be a `db.t` class (`InvalidResourceStateException`; the limitations page says "Data API isn't supported on T DB instance classes.").
5. `secretArn` must be the full ARN of a secret in this Region of the simulator's Secrets Manager (`SecretsErrorException` otherwise). Its current `SecretString` must be a JSON object with string `username` and `password` (`InvalidSecretException` otherwise), and `username` must equal the cluster's `MasterUsername` (`DatabaseErrorException` otherwise). The password is not compared: the simulator stores no database password.
6. `database` must be omitted or equal the cluster's `DatabaseName` (`DatabaseErrorException`).

Data API engine versions, from "Supported Regions and Aurora DB engines for RDS Data API": Aurora PostgreSQL 13.11, 14.8, 15.3, 16.1, 17.4, 18.3 or a later minor version of those majors; Aurora MySQL version 3.07 or later, written `8.0.mysql_aurora.3.07.0`. `EnableHttpEndpoint` true at create or modify is refused with `InvalidParameterValue` for any other `EngineVersion`; an omitted version is accepted as the engine default. Aurora MySQL 8.4 is listed by AWS from 8.4.7, but the simulator does not know its version string and refuses it. Other engine versions are stored without being checked against AWS offerings, because the engine version lists could not be verified locally.

## The SQL subset

```
CREATE TABLE t (column type [NOT NULL] [PRIMARY KEY], ...)      type: BIGINT | INT | INTEGER | TEXT | VARCHAR(n) | BOOLEAN | BOOL
DROP TABLE [IF EXISTS] t
INSERT INTO t [(column, ...)] VALUES (value, ...) [, (value, ...)]
SELECT * | column, ... FROM t [WHERE condition] [ORDER BY column [ASC|DESC], ...] [LIMIT n]
UPDATE t SET column = value, ... [WHERE condition]
DELETE FROM t [WHERE condition]
condition: column op value [AND ...] | column IS [NOT] NULL      op: = <> != < <= > >=
value:     integer | 'string' ('' escapes a quote) | TRUE | FALSE | NULL | :parameter
```

- One statement per call, optionally ended by `;`. A second statement is refused ("Multi-statements aren't supported.", the troubleshooting page's wording).
- Keywords are case-insensitive. Identifiers are unquoted ASCII letters, digits and `_`, not starting with a digit, at most 63 characters, folded to lowercase, and may not be a keyword of the subset.
- Joins, functions, expressions, `OR`, aliases, quoted identifiers, comments, `DEFAULT`, `RETURNING`, transactions and every other SQL text answer `DatabaseErrorException` with a simulator message such as `syntax error at or near "x"`.
- Values are typed strictly: a string is never converted to a number, `BOOLEAN` compares only with `=` and `<>`, and a comparison with `NULL` matches nothing. Text compares byte by byte for both engines (MySQL's default collation would compare case-insensitively). `ORDER BY` puts `NULL` last in ascending order for `aurora-postgresql` and first for `aurora-mysql`; ties keep insertion order. A `PRIMARY KEY` column is unique and not null.
- Each statement runs in one SQLite transaction and commits when it succeeds; any failure leaves every table as it was. `transactionId` answers `TransactionNotFoundException` ("Transaction ... isn't found").
- `parameters` take `name` and one value of `isNull` (true), `booleanValue`, `longValue` or `stringValue`; names are case-insensitive. `doubleValue`, `blobValue`, `arrayValue`, `typeHint` and nameless parameters answer `BadRequestException`. `schema` answers `BadRequestException` ("Schema parameter isn't supported"). A `NUL` character in `sql` or a parameter is refused.

### Results

- `records`: one list of fields per row: `longValue`, `stringValue`, `booleanValue` or `isNull`. `resultSetOptions.longReturnType` `STRING` returns `BIGINT` values as `stringValue`; `decimalReturnType` is accepted and has no effect because the subset has no decimal type.
- `includeResultMetadata` adds `columnMetadata` with `name`, `label`, `typeName` (`BIGINT`, `TEXT`, `VARCHAR` or `BOOLEAN`), `type` (java.sql.Types -5, 12 or 16), `nullable` (0 or 1), `isSigned`, `tableName` and an empty `schemaName`. These are the simulator's values, not what MySQL or PostgreSQL would report.
- `formatRecordsAs` `JSON` returns `formattedRecords` instead: an array of objects keyed by column name in select order, as "Processing RDS Data API query results in JSON format" describes; `NULL` is `null`, booleans are `true`/`false` and `BIGINT` is a number (a string with `longReturnType` `STRING`).
- `numberOfRecordsUpdated` counts inserted, updated or deleted rows and is 0 for other statements. `generatedFields` is never returned. `continueAfterTimeout` is accepted: no statement runs long enough to reach the documented 45-second timeout.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| DB clusters per Region | 40 | Quotas for Amazon Aurora |
| DB instances per Region | 40 | Quotas for Amazon Aurora (20 in ap-south-1, not simulated) |
| Instances per DB cluster | 16 (writer and 15 Aurora Replicas) | Replication with Amazon Aurora |
| Manual DB cluster snapshots per Region | 100 (`SnapshotQuotaExceeded`) | Quotas for Amazon Aurora |
| Data API result | 1 MiB (`UnsupportedResultException`, "Database response exceeded size limit") | Data API limitations |
| SQL statement | 65,536 characters | Pinned model |
| Tables per DB cluster, columns per table, rows per table | 32, 32, 1000 | Simulator choice |
| Text value and VARCHAR length | 16,384 bytes / characters | Simulator choice |
| Row data per DB cluster and per DB cluster snapshot | 8 MiB, counted in bytes | Simulator choice |
| Row data of all DB cluster snapshots of a team, all Regions | 64 MiB (`SnapshotQuotaExceeded`) | Simulator choice |
| Creating period of clusters, instances and snapshots, rebooting period of instances | 3 seconds | Simulator choice |

Simulator limits of a statement answer `DatabaseErrorException`. Earlier releases counted characters instead of bytes, so a cluster can hold more than 8 MiB: its next INSERT or UPDATE and its snapshots are refused until rows are deleted. Data API request rates and concurrency quotas are not enforced. A statement reads and rewrites rows of its table inside one transaction on the team's single store connection, so it holds that connection for its duration: an INSERT took about 5 ms on an empty cluster and about 75 ms near the 8 MiB row-data limit in a review measurement. A snapshot or a restore of a cluster at that limit took about 0.17 seconds in a measurement of the built binary. The limits above bound that cost.

## State, isolation and upgrades

Records live in `aws_catalog_resources`; SQL tables and rows live in `aws_aurora_sql_tables` and `aws_aurora_sql_rows`, keyed by the internal sequence number of the cluster or snapshot record that owns them, so a new cluster with a deleted cluster's name starts empty. A snapshot, a copy and a restore copy these rows in the transaction that stores the new record. Everything survives a restart. Each Region keeps its own clusters, snapshots and tables: a cluster ARN of another Region sent to this Region's endpoint is not a cluster here. Each team has its own process, database and token. Lifecycle times are stored in the record and evaluated on read; no background work runs.

Aurora records stored by an earlier release have no lifecycle time. They keep their stored status (`creating`), list no members, take no new instances or snapshots (`InvalidDBClusterStateFault`), are refused by the Data API (`InvalidResourceStateException`) and stay modifiable and removable under the earlier rules (`SkipFinalSnapshot` true). Aurora snapshots stored by an earlier release hold no SQL data: they are listed and deleted as before and cannot be restored or copied. A record whose lifecycle time cannot be read answers HTTP 500 and is not rewritten.

## Console

Open **AWS service catalog**, select **Amazon RDS Data API**. The panel lists the Aurora DB clusters of the Region through DescribeDBClusters (following `Marker`), with status, Data API state and members. Selecting a cluster lists its snapshots, can take a snapshot, and runs a statement with a secret ARN. Changing the selection aborts the previous cluster's snapshot load and drops a statement answer for it; each section keeps its own error. Snapshots can also be listed, copied and deleted, and a cluster restored, through the RDS API; the panel has no control for copy and restore.

## Tests

- `go test -run 'TestAurora|TestRDS' ./internal/aws/catalog/`: wire shapes, lifecycle on the engine clock with millisecond timestamps, refusals without side effects, the SQL grammar and types, limits, IAM allow and explicit deny for every checked action, Region isolation, restart, records of the earlier release, damaged records, concurrency, paging and HTTP 501 for unbound operations. `TestAuroraSnapshotHoldsAndRestoresTheSQLData` follows the data through a snapshot, a copy, two restores and a final snapshot, with refused, denied, encrypted, damaged and older snapshots.
- `go test -run TestLocalAuroraSecret ./internal/aws/`: the Secrets Manager bridge reads only the current value of a full ARN in its Region.
- `test/e2e/catalog_fixtures/rds.json` and `rds-data.json` (run by `test/e2e/aws_catalog_fixtures.py`): boto3 against the built binary, a denied participant, a second team, a restart and cleanup.
- `test/e2e/aurora_data_api.py`: a boto3 workflow with a restart. No CI step runs it; it was run by hand.
- `node --test tools/console/test/aurora.test.mjs`: the console helpers.
- `formal/AuroraClusterData.tla`: a finite model of authorization, refusal frames, Region isolation, the Data API preconditions, cluster deletion, snapshots and earlier-release records. It does not model the data a snapshot holds, copies or restores. It is not a proof of the implementation.
