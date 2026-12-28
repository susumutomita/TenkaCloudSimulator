# Amazon RDS: DB instance states, settings, events and DB snapshots

Issue #130. This page covers stopping, starting, rebooting, renaming and protecting a DB instance, its manual DB snapshots, the values of a DB parameter group, `Filters` and DescribeEvents. DB instances, groups and tags in general are described in the Amazon RDS row of [the catalog table](aws-catalog-services.md); clusters in [Aurora](aws-aurora.md), [DocumentDB](aws-documentdb.md) and [Neptune](aws-neptune.md); the optional local PostgreSQL process in [its own page](design/rds-owned-workload.md).

No SQL engine runs behind a Db2, MariaDB, MySQL, Oracle, PostgreSQL or SQL Server instance that the RDS API creates; the PostgreSQL instance of [a CloudFormation stack with a virtual machine](#a-database-in-a-cloudformation-stack) is the exception. Such an instance is therefore never `available`, no response carries an endpoint, address or port, and a snapshot holds the configuration of the instance and no data.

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
| [ModifyDBInstance](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_ModifyDBInstance.html) | As before. While the instance is stopped, only its class, option group and DB parameter group change ([Stopping a DB instance](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_StopInstance.html)). | InvalidDBInstanceState for any other member while stopped | `rds:ModifyDBInstance` on db; with a new name also on the new db |
| [DeleteDBInstance](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DeleteDBInstance.html) | As before, and `FinalDBSnapshotIdentifier` now stores the snapshot in the same transaction. Leaving out both snapshot members still skips it. | InvalidParameterValue for the name with `SkipFinalSnapshot` true, for `false` without a name, and for an instance of a DB cluster; InvalidParameterCombination while [deletion protection](#deletion-protection) is on | `rds:DeleteDBInstance` on db; with a snapshot `rds:CreateDBSnapshot` on db and snapshot |
| [CreateDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_CreateDBSnapshot.html) | Stores the configuration of an instance in any state. The snapshot is `creating` for 3 seconds, then `available`. | DBSnapshotAlreadyExists, SnapshotQuotaExceeded (100 per Region), DBInstanceNotFound | `rds:CreateDBSnapshot` on db and snapshot |
| [CopyDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_CopyDBSnapshot.html) | Copies an available snapshot inside its Region and account, with its tags when `CopyTags` is true. | InvalidDBSnapshotState; InvalidParameterValue for a source elsewhere, a KMS key, an option group, a snapshot target or zone | `rds:CopyDBSnapshot` on both snapshots |
| [DescribeDBSnapshots](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DescribeDBSnapshots.html) | Filters by instance, `DbiResourceId`, snapshot and type and pages with `Marker`. Only `manual` snapshots exist. | DBSnapshotNotFound; InvalidParameterValue for an [unknown filter](#filters) | `rds:DescribeDBSnapshots` on `snapshot:*` |
| [DeleteDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DeleteDBSnapshot.html) | Removes an available snapshot. | InvalidDBSnapshotState, DBSnapshotNotFound | `rds:DeleteDBSnapshot` on snapshot |
| [RestoreDBInstanceFromDBSnapshot](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_RestoreDBInstanceFromDBSnapshot.html) | Creates an instance record from an available snapshot; it stays `creating`. | InvalidDBSnapshotState; InvalidParameterValue for another engine, less storage, `AllocatedStorage` with SQL Server, `DBName` unless Oracle or SQL Server, a zone with Multi-AZ, and a DB cluster snapshot | `rds:RestoreDBInstanceFromDBSnapshot` on db, snapshot and every subnet, parameter and option group named |

Creating, copying or restoring with tags also needs `rds:AddTagsToResource` on the new resource.

A restored instance takes storage, engine, version, license, class, encryption, backup retention, master user name and database name from the snapshot unless the request states them. Groups, Multi-AZ and the Availability Zone are not taken over ([Restoring to a DB instance](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_RestoreFromSnapshot.html)). Without tags in the request it gets the tags the source instance had when the snapshot was taken. A snapshot copies the tags of an instance with `CopyTagsToSnapshot` true unless the request has a tag ([Tagging](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_Tagging.html)).

## Parameter values

| Operation | What it does here | IAM |
| --- | --- | --- |
| [ModifyDBParameterGroup](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_ModifyDBParameterGroup.html) | Stores the value and the `ApplyMethod` of 1 to 20 parameters. | `rds:ModifyDBParameterGroup` on `pg:<name>` |
| [ResetDBParameterGroup](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_ResetDBParameterGroup.html) | Forgets the named parameters (at most 20), or all without a list or with `ResetAllParameters` true. | `rds:ResetDBParameterGroup` on `pg:<name>` |
| [DescribeDBParameters](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DescribeDBParameters.html) | Lists **only the values that ModifyDBParameterGroup set**, by name, with `Source` `user`. | `rds:DescribeDBParameters` on `pg:<name>` |

The simulator has no list of the parameters of an engine, of their default values or of which are static. A group that nobody changed therefore lists nothing, where AWS lists hundreds of parameters. The `Description` of each parameter says this, and `Source` `system` and `engine-default` answer InvalidParameterValue instead of an empty list. An empty list has no place for such a note. Names and values are stored without checking them, and none is applied to a database, those of Aurora, DocumentDB and Neptune included.

A group holds at most 200 changed parameters, with names of 1 to 255 and values of at most 2,048 characters. An unknown group is DBParameterGroupNotFound.

## Deletion protection

With `DeletionProtection` true, a DB instance or a DB cluster of any engine cannot be deleted until ModifyDBInstance or ModifyDBCluster sets it to false ([Deleting a DB instance](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_DeleteInstance.html)). A refused delete changes nothing: no final snapshot is kept, and the local PostgreSQL process goes on. An instance of a DB cluster cannot have the setting (InvalidParameterValue), because the cluster holds it, and the instances of a protected cluster can be deleted. A restored instance or cluster is protected only when the request says so.

The DB instance of a CloudFormation stack cannot be protected, because it ends with the virtual machine of the stack.

## A database in a CloudFormation stack

A stack can declare one PostgreSQL DB instance next to its `AWS::EC2::Instance` when [virtual machines](../test/battle/README.md) are available. PostgreSQL 15 then runs in the virtual machine of that instance, as a service of its own that listens on an address of the DB subnet group. The programs of the instance connect to the endpoint as they do on AWS:

```yaml
  DatabaseSubnets:
    Type: AWS::RDS::DBSubnetGroup
    Properties:
      DBSubnetGroupDescription: Subnets of the database
      SubnetIds: [!Ref SubnetA, !Ref SubnetB]
  Database:
    Type: AWS::RDS::DBInstance
    DeletionPolicy: Delete
    Properties:
      Engine: postgres
      DBInstanceClass: db.t3.micro
      AllocatedStorage: "20"
      DBName: app
      MasterUsername: appadmin
      MasterUserPassword: !Ref DatabasePassword
      DBSubnetGroupName: !Ref DatabaseSubnets
      VPCSecurityGroups: [!Ref DatabaseGroup]
      PubliclyAccessible: false
```

`Ref` gives the name. `Fn::GetAtt` gives `Endpoint.Address`, `Endpoint.Port` and `DBInstanceArn` of the DB instance. The endpoint is `<name>.<12 hexadecimal digits>.<Region>.rds.simulator.invalid`; only the instance of the stack resolves it.

| | In the simulator |
| --- | --- |
| Start | The DB instance is `creating` until PostgreSQL accepts connections. It then becomes `available` with its endpoint and the version that runs. PostgreSQL is ready before the UserData runs, and the stack is `CREATE_COMPLETE` only after that; as on AWS, it does not wait for the UserData. A machine that reports no PostgreSQL within two minutes after its guest agent answers fails the stack; a [bundle](../test/battle/README.md#guest-image) built before PostgreSQL was part of it does so. |
| Sign-in | The master user signs in with the password over TLS. A connection without TLS is refused, as with [`rds.force_ssl`](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/PostgreSQL.Concepts.General.SSL.html) in PostgreSQL 15 on Amazon RDS. The certificate is self-signed, so `sslmode=verify-ca` and `verify-full` fail. The master user belongs to `rds_superuser`, can create roles and databases, and is no superuser. The roles `pg_execute_server_program`, `pg_read_server_files` and `pg_write_server_files` do not exist, so SQL reaches no file or program of the machine. |
| Security groups | A connection works only when a rule of the security groups of the DB instance admits the instance. Otherwise it gets no answer and times out, as on AWS. The rules are read once, when the machine starts. |
| Data | Data is in the disk of the machine and goes with the stack. `AllocatedStorage`, `StorageEncrypted`, `BackupRetentionPeriod`, `DBInstanceClass` and the other settings are recorded and have no effect. |
| RDS API | Reading and tagging work. StopDBInstance, StartDBInstance, RebootDBInstance, ModifyDBInstance, DeleteDBInstance and CreateDBSnapshot answer `InvalidDBInstanceState`: only the stack changes its DB instance. |

These templates are refused before anything is created:

- a DB instance without an `AWS::EC2::Instance` in the same stack, or a second DB instance
- an engine other than `postgres`, or an `EngineVersion` other than 15 and its minor versions
- `PubliclyAccessible` left out or true. AWS decides by the subnets when it is left out, but outside the machine nothing reaches the database.
- `MultiAZ` or `DeletionProtection` true, no `DBSubnetGroupName`, or not one to five different `VPCSecurityGroups` of the stack
- a dynamic reference (`{{resolve:...}}`) in a property of the DB instance: pass the password in a parameter with `NoEcho`
- no `DeletionPolicy`, or one other than `Delete`. AWS keeps a snapshot of a DB instance without a `DeletionPolicy`, and the simulator has no snapshot with data.
- a DB subnet group with subnets of another stack or in a single Availability Zone
- a custom resource that needs the DB instance, because custom resources run before the machine starts

A participant with root rights in the machine can see and stop PostgreSQL there, which AWS does not allow. The status then stays `available`, as that of a stopped machine does. Port 5432, or the one in `Port`, is taken in the machine: a PostgreSQL that a participant starts there needs another port.

Creating the stack needs `rds:CreateDBSubnetGroup` and `rds:CreateDBInstance`, with `rds:AddTagsToResource` for tags; deleting it needs `rds:DeleteDBSubnetGroup` and `rds:DeleteDBInstance`.

## New name

ModifyDBInstance with `NewDBInstanceIdentifier` and `ApplyImmediately` true renames an instance ([Renaming a DB instance](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_RenameInstance.html)). Without `ApplyImmediately` AWS waits for the maintenance window; the simulator has none and answers InvalidParameterValue.

- The identifier and the ARN change together, and the old name is free at once. A used name is DBInstanceAlreadyExists.
- Tags, settings and the place in the DB cluster stay; the writer of a cluster stays the writer.
- Snapshots stay and keep the name they were taken from. `DbiResourceId` never changes and is on the instance and on its snapshots, so it finds them after a rename. Instances and snapshots of an earlier release have none.
- An Aurora, DocumentDB or Neptune instance must be `available` and is `rebooting` for 3 seconds. Another instance keeps its status, because nothing runs that could reboot.
- A stopped instance and the one that runs the local PostgreSQL process are not renamed (InvalidDBInstanceState). DB clusters cannot be renamed.
- The edit form of the console does not offer the new name, because it cannot set `ApplyImmediately`. Use an SDK or the CLI.

## Filters

| Operation | Filters |
| --- | --- |
| DescribeDBInstances | `db-cluster-id`, `db-instance-id`, `dbi-resource-id`, `engine` |
| DescribeDBClusters | `db-cluster-id`, `engine` |
| DescribeDBSnapshots | `db-instance-id`, `db-snapshot-id`, `dbi-resource-id`, `snapshot-type`, `engine` |
| DescribeDBClusterSnapshots | `db-cluster-id`, `db-cluster-snapshot-id`, `snapshot-type`, `engine` |
| DescribeDBParameters | `parameter-name` |

A record must match every filter with one of its values. Values are case-sensitive and have no wildcards; `db-instance-id` and `db-cluster-id` also take the ARN. The documented filters `domain`, `clone-group-id` and `db-cluster-resource-id` are refused, because no record has such a value, and so is every filter on the other operations.

## Events

[DescribeEvents](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DescribeEvents.html) lists what the RDS operations of the simulator did, oldest first. Messages and categories are those of [Amazon RDS event categories and event messages](https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_Events.Messages.html) and [of Aurora](https://docs.aws.amazon.com/AmazonRDS/latest/AuroraUserGuide/USER_Events.Messages.html).

| Operation | Events |
| --- | --- |
| Create an Aurora, DocumentDB or Neptune instance or cluster, or restore a cluster | "DB instance created." / "DB cluster created." when it is `available` |
| RebootDBInstance, or a new name for an instance that reboots | "DB instance shutdown.", then "DB instance restarted." |
| StopDBInstance | "DB instance stopped.", and after seven days "DB instance is being started due to it exceeding the maximum allowed time being stopped." |
| StopDBCluster, StartDBCluster | "DB cluster stopped." / "DB cluster started." when the transition ends, and the same notice after seven days |
| DeleteDBInstance, DeleteDBCluster (Aurora, DocumentDB, Neptune) | "DB instance deleted." / "DB cluster deleted." |
| A DB snapshot, also of a stop or a delete | "Creating manual snapshot.", "Manual snapshot created.", "Deleted user snapshot.", "Restored from snapshot *name*." |
| A DB cluster snapshot, also a final one | "Creating manual cluster snapshot.", "Manual cluster snapshot created." |
| ModifyDBParameterGroup | "Updated parameter *name* to *value* with apply method *method*." for each parameter |

Nothing is stored where the pages have no text of their own for what happened (a new name, a parameter reset, the deletion of a cluster snapshot or of a Multi-AZ DB cluster), where the text is unclear (a snapshot copy), or where the event never happens here: an instance of another engine is never created or started completely, and changed settings are not applied.

Without times the last 60 minutes are listed. `Duration` is 1 to 20,160 minutes and cannot be combined with `StartTime`. `SourceIdentifier` needs `SourceType`. Events older than 14 days are never listed ([DescribeEvents](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_DescribeEvents.html)), and a Region keeps at most 1,000 (a limit of the simulator). An event keeps the name and the ARN that its resource had. The operation needs `rds:DescribeEvents` on `*`.

## Choices of the simulator

- The API reference names no error for a delete that deletion protection refuses. InvalidParameterCombination is one of the common errors, and what callers of AWS report.
- A new name also needs `rds:ModifyDBInstance` on the new ARN; the reference does not say which `db` it means. This keeps a permission for some names from taking another one.

- AWS stops and snapshots only an available instance. An instance that the RDS API creates here never is, so both work in the states it can have.
- The 3 seconds of `creating` and `rebooting` are not an AWS duration.
- The instance that runs the [optional local PostgreSQL process](design/rds-owned-generation.md) refuses every snapshot, because its data could not be restored. StopDBInstance stops that process and removes its data directory, where AWS would keep the storage, and nothing starts it again. A restored instance never runs one.
- Requesting a copy checks `rds:CopyDBSnapshot` on the source as well as on the target; the reference lists the snapshot type once and does not say which of them it means.

## Not done

SQL and a reachable endpoint outside [a stack with a virtual machine](#a-database-in-a-cloudformation-stack), data in snapshots, automated backups and point-in-time restore, copies to another Region or account, KMS, sharing (snapshot attributes), ModifyDBSnapshot, exports, read replicas, renaming a DB cluster, DB cluster parameter values, option values, event categories and event subscriptions. These operations answer HTTP 501 `UnknownOperationException`.

## Check

`internal/aws/catalog/rds_instances_test.go`, `rds_settings_test.go` and `internal/aws/rds_cloudformation_unix_test.go`, and `rds.json`, `docdb.json` and `neptune.json` in `test/e2e/catalog_fixtures` through boto3.
