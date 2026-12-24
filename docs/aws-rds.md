# Amazon RDS: DB instance states and DB snapshots

Issue #130. This page covers stopping, starting and rebooting a DB instance and its manual DB snapshots. DB instances, groups and tags in general are described in the Amazon RDS row of [the catalog table](aws-catalog-services.md); clusters in [Aurora](aws-aurora.md), [DocumentDB](aws-documentdb.md) and [Neptune](aws-neptune.md); the optional local PostgreSQL process in [its own page](design/rds-owned-workload.md).

No SQL engine runs behind a Db2, MariaDB, MySQL, Oracle, PostgreSQL or SQL Server instance. Such an instance is therefore never `available`, no response carries an endpoint, address or port, and a snapshot holds the configuration of the instance and no data.

Names, members and errors come from the pinned botocore 1.41.6 `rds` model (API version 2014-10-31, Query protocol). IAM actions and resources come from the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_rds.html); `db` is `arn:aws:rds:<region>:<account>:db:<name>` and `snapshot` is `arn:aws:rds:<region>:<account>:snapshot:<name>`.

## Status of a DB instance

| Status | When | Leaves it |
| --- | --- | --- |
| `creating` | after CreateDBInstance or RestoreDBInstanceFromDBSnapshot | only by StopDBInstance or DeleteDBInstance |
| `stopped` | at once after StopDBInstance: nothing is left to shut down | StartDBInstance, or seven days later (`AutomaticRestartTime`) |
| `starting` | after a start | only by StopDBInstance or DeleteDBInstance, because no engine comes up |

An Aurora, DocumentDB or Neptune instance follows its own lifecycle and can also be `rebooting`.

## Operations

| Operation | What it does here | Refusals | IAM |
| --- | --- | --- | --- |
| [StopDBInstance](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_StopDBInstance.html) | Makes the instance `stopped`. With `DBSnapshotIdentifier` the snapshot is stored first, in the same transaction. | InvalidDBInstanceState when it is stopped already, or for SQL Server with Multi-AZ; InvalidParameterValue for an instance of a DB cluster | `rds:StopDBInstance` on db and on the named snapshot; with a snapshot `rds:CreateDBSnapshot` on both |
| [StartDBInstance](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_StartDBInstance.html) | Makes a stopped instance `starting`. | InvalidDBInstanceState unless stopped; InvalidParameterValue for an instance of a DB cluster | `rds:StartDBInstance` on db |
| [RebootDBInstance](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_RebootDBInstance.html) | An available Aurora, DocumentDB or Neptune instance is `rebooting` for 3 seconds, then `available`. | InvalidDBInstanceState unless available, so always for the engines above; InvalidParameterValue for `ForceFailover` true | `rds:RebootDBInstance` on db |
| [ModifyDBInstance](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_ModifyDBInstance.html) | As before. While the instance is stopped, only its class, option group and DB parameter group change ([Stopping a DB instance](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_StopInstance.html)). | InvalidDBInstanceState for any other member while stopped | `rds:ModifyDBInstance` on db |
| [DeleteDBInstance](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DeleteDBInstance.html) | As before, and `FinalDBSnapshotIdentifier` now stores the snapshot in the same transaction. Leaving out both snapshot members still skips it. | InvalidParameterValue for the name with `SkipFinalSnapshot` true, for `false` without a name, and for an instance of a DB cluster | `rds:DeleteDBInstance` on db; with a snapshot `rds:CreateDBSnapshot` on db and snapshot |
| [CreateDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_CreateDBSnapshot.html) | Stores the configuration of an instance in any state. The snapshot is `creating` for 3 seconds, then `available`. | DBSnapshotAlreadyExists, SnapshotQuotaExceeded (100 per Region), DBInstanceNotFound | `rds:CreateDBSnapshot` on db and snapshot |
| [CopyDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_CopyDBSnapshot.html) | Copies an available snapshot inside its Region and account, with its tags when `CopyTags` is true. | InvalidDBSnapshotState; InvalidParameterValue for a source elsewhere, a KMS key, an option group, a snapshot target or zone | `rds:CopyDBSnapshot` on both snapshots |
| [DescribeDBSnapshots](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DescribeDBSnapshots.html) | Filters by instance, snapshot and type and pages with `Marker`. Only `manual` snapshots exist. | DBSnapshotNotFound; InvalidParameterValue for `DbiResourceId` and a non-empty `Filters` | `rds:DescribeDBSnapshots` on `snapshot:*` |
| [DeleteDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DeleteDBSnapshot.html) | Removes an available snapshot. | InvalidDBSnapshotState, DBSnapshotNotFound | `rds:DeleteDBSnapshot` on snapshot |
| [RestoreDBInstanceFromDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_RestoreDBInstanceFromDBSnapshot.html) | Creates an instance record from an available snapshot; it stays `creating`. | InvalidDBSnapshotState; InvalidParameterValue for another engine, less storage, `AllocatedStorage` with SQL Server, `DBName` unless Oracle or SQL Server, a zone with Multi-AZ, and a DB cluster snapshot | `rds:RestoreDBInstanceFromDBSnapshot` on db, snapshot and every subnet, parameter and option group named |

Creating, copying or restoring with tags also needs `rds:AddTagsToResource` on the new resource.

A restored instance takes storage, engine, version, license, class, encryption, backup retention, master user name and database name from the snapshot unless the request states them. Groups, Multi-AZ and the Availability Zone are not taken over ([Restoring to a DB instance](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_RestoreFromSnapshot.html)). Without tags in the request it gets the tags the source instance had when the snapshot was taken. A snapshot copies the tags of an instance with `CopyTagsToSnapshot` true unless the request has a tag ([Tagging](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_Tagging.html)).

## Choices of the simulator

- AWS stops and snapshots only an available instance. An instance here never is, so both work in the states it can have.
- The 3 seconds of `creating` and `rebooting` are not an AWS duration.
- The instance that runs the [optional local PostgreSQL process](design/rds-owned-generation.md) refuses every snapshot, because its data could not be restored. StopDBInstance stops that process and removes its data directory, where AWS would keep the storage, and nothing starts it again. A restored instance never runs one.
- Requesting a copy checks `rds:CopyDBSnapshot` on the source as well as on the target; the reference lists the snapshot type once and does not say which of them it means.

## Not done

SQL and any reachable endpoint, data in snapshots, automated backups and point-in-time restore, copies to another Region or account, KMS, sharing (snapshot attributes), ModifyDBSnapshot, exports, read replicas, and parameter and option values. These operations answer HTTP 501 `UnknownOperationException`.

## Check

`internal/aws/catalog/rds_instances_test.go`, and `rds.json`, `docdb.json` and `neptune.json` in `test/e2e/catalog_fixtures` through boto3.
