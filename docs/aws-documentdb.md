# Amazon DocumentDB (with MongoDB compatibility)

Amazon DocumentDB in the simulator has instance-based clusters: DB clusters, DB instances and manual cluster snapshots with a clock-evaluated lifecycle, stop and start, and a final snapshot on delete. MongoDB clients can connect to a cluster on `127.0.0.1` and keep documents in it, with [a subset of the MongoDB wire protocol](#mongodb-clients) (issue #124). A [snapshot](#snapshots-restore-and-clones) holds the documents of its moment and can be copied and restored into a new cluster. What is missing is listed at the end.

## MongoDB clients

A docdb cluster gets [a local port](local-ports.md) while it has an instance and is not stopped. DescribeDBClusters shows it as `Endpoint` and `Port` once the cluster and one of its instances are `available`, and DescribeDBInstances shows it as the `Endpoint` of the writer. The port uses TLS always. Connect with the certificate that `GET /_simulator/v1/local-ports/ca.pem` returns:

```python
import pymongo

client = pymongo.MongoClient(
    '127.0.0.1', 41234,  # Endpoint and Port of DescribeDBClusters
    username='TCSIMOPERATOR', password='<the access token of the operator>',
    tls=True, tlsCAFile='local-ports-ca.pem', retryWrites=False,
    directConnection=True)  # or replicaSet='rs0'
client.shop.people.insert_one({'name': 'Ada'})
```

### Sign in

- The user name is an access key ID of the simulator, and the password is its secret access key. `TCSIMOPERATOR` with the operator's access token is one, and AssumeRole of STS gives others. The simulator does not store the password or anything made from it. The only mechanism is SCRAM-SHA-256, which drivers choose by themselves; a client that is told to use SCRAM-SHA-1 is refused (error 301), as in AWS for a user without that mechanism. AWS offers SCRAM-SHA-256 from 5.0.1 and 8.0.1 on; the simulator, for every version. A wrong password and an unknown user get the same answer (error 18), but it can take slightly longer for a name that exists. A connection has one try: the simulator closes it after a refused sign-in and after a second `saslStart`.
- `MasterUsername` is not a user of the database, and `MasterUserPassword` stays refused. The commands for users and roles are missing, and so is sign-in with IAM (MONGODB-AWS).
- The identity needs `rds:ModifyDBCluster` on the ARN of the cluster. This is a choice of the simulator: AWS has no IAM action for connections with a password. There, whoever has `rds:ModifyDBCluster` can set the password of the primary user, and so can read and write everything. The simulator gives the same access to the same identities. It checks the credential and the policy again for each command.
- A client that did not sign in can only ask `hello`, `isMaster`, `buildInfo` and `ping`, in messages of at most 16 KiB. A driver keeps one such connection to watch the cluster. The simulator closes it after 90 seconds without a message. It keeps 30 of them, and closes every other connection that does not sign in within 10 seconds.

### Versions

| `EngineVersion` | `buildInfo` | `maxWireVersion` | Retryable writes |
| --- | --- | --- | --- |
| 3.6.x | as given | 6 | error 301 |
| 4.0.x | as given | 7 | error 301 |
| 5.0.x | as given | 13 | error 301 |
| 8.0.0, 8.0.1 | as given | 25 | error 301 |
| 8.0.2 and later, 8.0, or none | as given, or 8.0.2 | 25 | yes, for single documents |

The numbers are those that MongoDB [gave to its releases](https://github.com/mongodb/specifications/blob/master/source/wireversion-featurelist/wireversion-featurelist.md) of the same version. What a DocumentDB cluster answers was not checked. Current drivers refuse old numbers: PyMongo 4.20 needs 9 or more, and so a 5.0 or 8.0 cluster. Another `EngineVersion` gets no port. Apart from this table, all versions behave the same.

[Retryable writes](https://docs.aws.amazon.com/documentdb/latest/devguide/retryable-writes.html) came to DocumentDB with 8.0.2. The simulator remembers the last write of a session for an hour, for the 100 newest sessions of a cluster. A reply of more than 64 KiB is not remembered, and the second try then gets error 217.

### Commands

| Area | Commands | Served |
| --- | --- | --- |
| Connection | hello, isMaster, ping, buildInfo, saslStart, saslContinue, endSessions | OP_MSG, and OP_QUERY for hello and isMaster. Compression, load balancer mode and the Stable API are refused. |
| Reads | find, getMore, killCursors, count, distinct, aggregate | find takes filter, projection (0, 1 and nested), sort, skip, limit, batchSize and singleBatch; count takes query, skip and limit; distinct takes key and query; aggregate takes pipeline and cursor. |
| Writes | insert, update, delete, findAndModify | Ordered and unordered batches. An update takes q, u, multi and upsert, a delete q and limit. findAndModify takes query, sort, fields, update, remove, new and upsert. |
| Collections | create, drop, dropDatabase, listCollections, listDatabases | create takes no options. An insert or upsert creates the collection. drop and dropDatabase end the cursors of what they delete. |
| Indexes | createIndexes, listIndexes, dropIndexes | Keys with 1 and -1, `unique` and `sparse`. |

- Query operators: `$eq $ne $gt $gte $lt $lte $in $nin $exists $type $size $all $elemMatch $not $regex $options $mod $and $or $nor $comment`. A regular expression runs with [RE2](https://github.com/google/re2/wiki/Syntax), without lookaround and backreferences, and with the options `i`, `m` and `s`.
- Update operators: `$set $unset $inc $mul $min $max $push $addToSet $pull $pop $setOnInsert`, with `$each` for `$push` and `$addToSet`.
- Aggregation stages: `$match $sort $skip $limit $project $group $count`. `$group` has `$sum $avg $min $max $first $last $push $addToSet`. An expression is a field path, `$$ROOT`, `$$CURRENT`, `$literal`, a constant, a document or an array.
- Types: every BSON type that DocumentDB [documents as supported](https://docs.aws.amazon.com/documentdb/latest/devguide/mongo-apis.html), so not DBPointer, JavaScript, Symbol and Undefined. Values compare and sort in [the order of MongoDB](https://www.mongodb.com/docs/manual/reference/bson-type-comparison-order/). Decimal128 values are kept and compared, but `$inc`, `$mul`, `$sum` and `$avg` refuse them.
- A unique index really refuses a second document, also for each element of an array. A missing field counts as null there. An empty array is another value, and error 11000 shows it as null: MongoDB shows Undefined, which DocumentDB does not have. A sparse one skips documents without the fields. Any other index is only checked and listed: it changes no result, and no query is faster.
- Everything else is refused with [a code of DocumentDB](https://docs.aws.amazon.com/documentdb/latest/devguide/error-codes.html): an unknown command with 59, a stage with 304, an accumulator with 306, a projection operator with 305 and another option or operator with 303. This covers transactions, change streams, text and vector search, collation, `$where`, `$expr`, `$lookup`, positional updates (`$`, `$[]`), updates with a pipeline, capped collections, validators, views and TTL, partial, text, hashed and geospatial indexes.
- A field that a command requires and that is missing or null gets 40414, as in MongoDB: a delete without `q` never means every document.
- These options are accepted, and a command ignores no other option:
  - `readPreference`, the read concerns `local`, `available` and `majority` of commands that read, and the write concerns 0, 1 and `majority`, because there is one copy. Another write concern gets error 96, and `readConcern` of a write 303.
  - `j` and `wtimeout` of a write concern change nothing: every write is saved before its reply, and none waits for other copies. DocumentDB also [ignores `wtimeout`](https://docs.aws.amazon.com/documentdb/latest/devguide/how-it-works.html).
  - `background` and `v` (1 to 3) of an index change nothing: an index is ready when the reply comes, and listIndexes shows `v` 3 for each. A definition of the `_id` index takes only `key`, `name` and `v` (error 197), as in MongoDB.
  - `maxTimeMS` makes the [time of a command](#limits-of-mongodb-clients) shorter. `comment` and `allowDiskUse` have no effect.
  - hello, isMaster, buildInfo, saslStart, saslContinue and, before the sign-in, ping are not in this list: they ignore fields that they do not know, because drivers describe themselves there.
- The name of a stored field must not start with `$`, also not in a DBRef (error 52).
- An upsert starts its document with the values that the query wants fields to equal. Two rules of MongoDB are missing: a query with conditions on a field and on a part of it, such as `{x: {}, "x.y": 1}`, is not always refused, and a regular expression given with `$eq` is not stored.
- Each command is one transaction. When it is refused, nothing of it stays, and no cursor is closed. The exception is a batch of writes, as in MongoDB: the writes before a refused one stay, and after it an unordered batch goes on. One write of a batch changes all of its documents or none.
- There is no failover and no `ReaderEndpoint`, because the port of a cluster takes reads and writes. For the same reason a replica instance shows no endpoint.

### Data

Documents are stored with the cluster in the database of the simulator. They outlive a restart and a stop. When the cluster is deleted, they are deleted with it, and open connections end. A new cluster with the same name starts empty.

### Snapshots, restore and clones

CreateDBClusterSnapshot, and DeleteDBCluster with `FinalDBSnapshotIdentifier`, copy the databases of the cluster: collections, documents and indexes. The copy is part of the transaction that stores the snapshot, so it is the state of one moment, and a snapshot that cannot be stored leaves nothing. Later writes do not reach it. Clusters and snapshots never share documents: deleting one changes no other, and deleting a snapshot deletes its documents.

- RestoreDBClusterFromSnapshot makes a new cluster from an available snapshot. "This operation only restores the DB cluster, not the DB instances": create an instance with CreateDBInstance, and MongoDB clients can read the documents. `MasterUsername`, `EngineVersion`, `BackupRetentionPeriod` and the encryption settings come from the snapshot, everything else from the request. Refused with `InvalidParameterValue`: another `Engine` or `EngineVersion` than that of the snapshot, and `KmsKeyId`.
- CopyDBClusterSnapshot copies an available snapshot in its Region and account, with its tags when `CopyTags` is true. `KmsKeyId` and `PreSignedUrl` are refused.
- Both answer `InvalidDBClusterSnapshotStateFault` for a snapshot that is `creating` and for one that an earlier release stored without documents.
- RestoreDBClusterToPointInTime makes a new cluster from another docdb cluster that is `available`. The simulator keeps no earlier state, so the only point in time is now: `UseLatestRestorableTime` must be true, and `RestoreToTime` is refused with `InvalidParameterValue`. With `RestoreType` `copy-on-write` the source needs an instance (`InvalidDBClusterStateFault`), as the [cloning guide](https://docs.aws.amazon.com/documentdb/latest/devguide/db-cluster-cloning.html) says. The result is the same as with `full-copy`, because the simulator always copies, and no `CloneGroupId` is reported. The new cluster keeps the settings of its source that the request leaves out, except tags. The cluster parameter group, security groups, `StorageType`, `CopyTagsToSnapshot`, IAM database authentication and monitoring start with their defaults, as the [API reference](https://docs.aws.amazon.com/AmazonRDS/latest/APIReference/API_RestoreDBClusterToPointInTime.html) says. For Aurora and Neptune clusters the operation is refused.
- A customer managed key that the snapshot or the cluster names must be an enabled key of the simulator's KMS, also for a final snapshot (`KMSKeyNotAccessibleFault`). The documents themselves are not encrypted.
- The replies that the simulator keeps for retried writes stay with the cluster the client sent them to.
- Other requests of the team wait while a copy is made. With the built binary on a busy machine that was 0.1 to 0.2 seconds for a cluster with 16 MiB of documents, and 1.3 to 2.1 seconds for 10,000 documents with 20 unique indexes, which is near the most that the limits below allow.

IAM: the restore checks `rds:RestoreDBClusterFromSnapshot` on the new cluster and the snapshot, the copy `rds:CopyDBClusterSnapshot` on both snapshots, and the restore to a point in time `rds:RestoreDBClusterToPointInTime` on the new cluster and its source. The restores also check their action on each subnet, cluster parameter and option group that the request names. Tags need `rds:AddTagsToResource` on what is made, and `MonitoringRoleArn` needs `iam:PassRole`.

### Limits of MongoDB clients

These are limits of the simulator, and `hello` tells drivers the first three:

| What | Limit |
| --- | --- |
| Document | 1 MiB (DocumentDB: 16 MiB) |
| Message | 4 MiB |
| Writes in a batch | 1,000 (drivers split larger ones) |
| Documents of a cluster, with the keys of unique indexes and 64 bytes for each key | 10,000 and 16 MiB |
| Documents of all clusters | 40,000 and 64 MiB; a restore beyond it answers `StorageQuotaExceeded` |
| Documents of all snapshots | 40,000 and 64 MiB; a snapshot or copy beyond it answers `SnapshotQuotaExceeded` |
| Collections of a cluster | 200, with 1,000 indexes in all of at most 4,096 bytes each |
| Open cursors | 30 for a cluster, 32 MiB for all clusters, closed after 10 minutes without use or at a restart; those of a cluster that was deleted or stopped do not count |
| Documents between two stages of an aggregation | 16 MiB |
| Reply | 3 MiB of documents (a cursor has the rest), and as much for `distinct` |
| Work of a command | 64 MiB of documents and fields to read or compare, where each document counts 500 bytes more and each element of a computed list 32, and 2 seconds |

A command beyond the last limit gets error 39 and changes nothing. A full cluster answers 14031. The quotas of 200 nested levels, 64 indexes for a collection, 32 fields and 2,048 bytes for an index key, and 500 stages are those of [Amazon DocumentDB](https://docs.aws.amazon.com/documentdb/latest/devguide/limits.html).

## Wire API

DocumentDB has no API of its own: the boto3 `docdb` client sends RDS Query actions (pinned botocore 1.41.6, API version 2014-10-31, signing name and endpoint prefix `rds`), and the IAM actions and ARNs are those of Amazon RDS (`rds:` actions, `arn:aws:rds:<region>:<account>:cluster:<id>`, `db:<id>`, `cluster-snapshot:<id>`). The simulator therefore serves DocumentDB through its Amazon RDS catalog service (`internal/aws/catalog/services_data.go`), and the lifecycle below applies to records whose `Engine` is `docdb`. Amazon Neptune Database records (`neptune`) share this lifecycle, because their guide documents the same rules ([Neptune](aws-neptune.md)); Aurora has a lifecycle of its own, and records of the other RDS engines stay `creating`.

Each team keeps its own process, SQLite database and token authority, and Regions are isolated.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Clusters | CreateDBCluster, DescribeDBClusters, ModifyDBCluster, DeleteDBCluster | A docdb cluster is `creating` for 3 seconds after creation, then `available`. DescribeDBClusters lists the docdb instances that name the cluster as `DBClusterMembers`, oldest first, the oldest as the writer. Delete needs an available cluster without instances and takes a final snapshot when `FinalDBSnapshotIdentifier` is given. A cluster with `DeletionProtection` true cannot be deleted (`InvalidParameterCombination`); its instances can, and a cluster restored from it is not protected. |
| Stop and start | StopDBCluster, StartDBCluster | Stop needs an available cluster with at least one available instance; the cluster and its instances are `stopping` for 3 seconds, then `stopped`. Start needs a stopped cluster; it is `starting` for 3 seconds, then `available`. Seven days after the stop completed, a stopped cluster starts on its own. |
| Instances | CreateDBInstance, DescribeDBInstances, ModifyDBInstance, RebootDBInstance, DeleteDBInstance | A docdb instance must name an existing docdb cluster. It is `creating` for 3 seconds, then `available`, and reports the stop phase of its cluster. RebootDBInstance makes an available instance `rebooting` for 3 seconds. At most 16 instances per cluster. |
| Cluster snapshots | CreateDBClusterSnapshot, DescribeDBClusterSnapshots, DeleteDBClusterSnapshot, CopyDBClusterSnapshot, RestoreDBClusterFromSnapshot, RestoreDBClusterToPointInTime | A manual snapshot of an available docdb cluster is `creating` for 3 seconds (`PercentProgress` 0), then `available` (100). It copies the [documents](#snapshots-restore-and-clones), the cluster's engine, engine version, master user name, creation time, encryption flag, key, Availability Zones and storage type, and the cluster's tags when its `CopyTagsToSnapshot` is true and the request has no tags. Snapshots outlive their cluster. |
| Groups and tags | the DB subnet group, DB cluster parameter group and tag operations | As for every RDS record; see the Amazon RDS bounds in [the catalog table](aws-catalog-services.md). |
| Events, filters, new name | DescribeEvents, `Filters` of the Describe operations, ModifyDBInstance with `NewDBInstanceIdentifier` | As for every RDS record; see [Amazon RDS](aws-rds.md). A renamed instance is `rebooting` for 3 seconds. |

Every other operation of the docdb model answers HTTP 501 `UnknownOperationException`, among them FailoverDBCluster, ModifyDBClusterSnapshotAttribute, DescribeDBClusterSnapshotAttributes, DescribeDBEngineVersions, DescribeOrderableDBInstanceOptions, DescribeCertificates, DescribePendingMaintenanceActions, ApplyPendingMaintenanceAction, the global cluster operations, the event subscription operations, DescribeEventCategories and the cluster parameter operations. Elastic clusters (the `docdb-elastic` API) are not served.

## Decisions taken from the official model and documentation

- Members, required members, error shapes and their HTTP status come from the pinned botocore `rds` model, which the RDS catalog binds; the docdb model is a subset of it. The `docdb` model documents `DBClusterSnapshotIdentifier` as 1 to 63 letters, digits or hyphens, first a letter, no trailing or double hyphen, stored in lowercase; `FinalDBSnapshotIdentifier` as 1 to 255 under the same rule (the user guide's "Deleting an Amazon DocumentDB cluster" page says 1 to 63 for the final snapshot; the simulator follows the model); that `DBClusterIdentifier` and `DBClusterSnapshotIdentifier` of DescribeDBClusterSnapshots cannot be combined; the four SnapshotType values `automated`, `manual`, `shared` and `public`; MaxRecords 20 to 100; and that StopDBCluster needs an available cluster.
- API reference pages read: [CreateDBClusterSnapshot](https://docs.aws.amazon.com/documentdb/latest/developerguide/API_CreateDBClusterSnapshot.html) (DBClusterNotFoundFault 404, DBClusterSnapshotAlreadyExistsFault, InvalidDBClusterStateFault, SnapshotQuotaExceeded, InvalidDBClusterSnapshotStateFault, all 400), [DeleteDBClusterSnapshot](https://docs.aws.amazon.com/documentdb/latest/developerguide/API_DeleteDBClusterSnapshot.html) (the snapshot must be `available`; InvalidDBClusterSnapshotStateFault 400, DBClusterSnapshotNotFoundFault 404), [DescribeDBClusterSnapshots](https://docs.aws.amazon.com/documentdb/latest/developerguide/API_DescribeDBClusterSnapshots.html) (DBClusterSnapshotNotFoundFault 404), [StopDBCluster](https://docs.aws.amazon.com/documentdb/latest/developerguide/API_StopDBCluster.html) and [StartDBCluster](https://docs.aws.amazon.com/documentdb/latest/developerguide/API_StartDBCluster.html) (DBClusterNotFoundFault 404, InvalidDBClusterStateFault 400, InvalidDBInstanceState 400).
- User guide pages read: "[Monitoring an Amazon DocumentDB cluster's status](https://docs.aws.amazon.com/documentdb/latest/developerguide/monitoring_docdb-cluster_status.html)" and "[Monitoring an Amazon DocumentDB instance's status](https://docs.aws.amazon.com/documentdb/latest/developerguide/monitoring_docdb-instance_status.html)" give the status values. The cluster page lists `available`, `creating`, `deleting` and others but not `stopping`, `stopped` or `starting`; the instance page lists those three. The simulator reports them on the cluster as well, as the RDS API does for a stopped cluster; this was not checked against DocumentDB. "[Stopping and starting an Amazon DocumentDB cluster](https://docs.aws.amazon.com/documentdb/latest/developerguide/db-cluster-stop-start.html)": the cluster must have one or more available instances to be stopped and must be stopped to be started; DocumentDB starts a cluster again after seven days; while stopped, "neither the cluster nor its instances can be modified in any way", including adding or removing instances and deleting the cluster. "[Deleting an Amazon DocumentDB cluster](https://docs.aws.amazon.com/documentdb/latest/developerguide/db-cluster-delete.html)": the cluster must be available and must not have any instances, and the caller names a final snapshot or skips it. "[Creating a manual cluster snapshot](https://docs.aws.amazon.com/documentdb/latest/developerguide/backup_restore-create_manual_cluster_snapshot.html)": the cluster "must exist and be available".
- Quotas from "[Amazon DocumentDB quotas](https://docs.aws.amazon.com/documentdb/latest/developerguide/limits.html)": 40 clusters and 40 instances per Region (the existing RDS limits), 100 manual cluster snapshots per Region, 15 read replicas per cluster (so 16 instances with the primary), 50 tags per resource. The cluster and instance identifier rules on the same page are the RDS ones the simulator already applied.
- IAM: the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/rds/rds.json) lists the `cluster` and `cluster-snapshot` resources for CreateDBClusterSnapshot and DeleteDBCluster, `cluster-snapshot` for DeleteDBClusterSnapshot and `cluster` for StartDBCluster and StopDBCluster. The [service authorization page](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonrds.html) was only partly readable; the parts read give `rds:AddTagsToResource` as a dependent action of CreateDBClusterSnapshot and `rds:CreateDBClusterSnapshot` of DeleteDBCluster. The simulator checks:
  - CreateDBClusterSnapshot: `rds:CreateDBClusterSnapshot` on the cluster ARN and on the snapshot ARN, and `rds:AddTagsToResource` on the snapshot ARN only when the request carries tags;
  - DeleteDBCluster: `rds:DeleteDBCluster` on the cluster ARN, and with a final snapshot also `rds:DeleteDBCluster` on the snapshot ARN and `rds:CreateDBClusterSnapshot` on both ARNs;
  - StopDBCluster, StartDBCluster, DeleteDBClusterSnapshot: their own action on the cluster or snapshot ARN.

  Every check comes before any read, so a denied caller learns nothing about whether the cluster or snapshot exists. A denial answers `AccessDenied` with HTTP 403 (the RDS Query error; the DocumentDB "Common Error Types" page lists `AccessDeniedException` with HTTP 403). CreateDBInstance and CreateDBCluster keep the existing RDS checks: the cluster ARN named by an instance and the `iam:PassRole` and `rds:AddTagsToResource` dependent actions those pages list are not checked.
- End of support: the "Amazon DocumentDB engine version support" page could not be read (it returned no content), so the RDS API refuses and defaults no engine version and stores `EngineVersion` as given. [MongoDB clients](#versions) can use the versions of the table above. The EngineVersion of a docdb cluster or instance cannot be changed (InvalidParameterValue), because major and minor upgrade paths are not simulated.

## Not checked, omitted or chosen by the simulator

- The 3-second transitions are a simulator choice, not an AWS duration. Status is evaluated on every read from the stored transition and its start against the engine clock; no background work writes a row.
- ModifyDBCluster and ModifyDBInstance save their changes at once, with no `modifying` period; ApplyImmediately changes nothing, except that a new instance name needs it.
- A docdb instance must name its cluster (InvalidParameterValue without `DBClusterIdentifier`, DBClusterNotFoundFault for a missing one, InvalidParameterValue for a cluster of another engine). An instance of another engine may not name a docdb cluster. The `docdb` model has no `CopyTagsToSnapshot`; the RDS model has, and it follows the rule Amazon Neptune documents: a request with at least one tag copies none from the cluster. A full cluster answers `InstanceQuotaExceeded`.
- An instance may be deleted while `creating` (the RDS model declares InvalidDBInstanceState for DeleteDBInstance, but no page read says which states refuse it). ModifyDBInstance needs an available instance (InvalidDBInstanceState).
- An instance that is still `creating` when its cluster is stopped reports the cluster's stop phase.
- Only DescribeDBClusters lists `DBClusterMembers` and only DescribeDBInstances combines an instance's status with its cluster's stop phase. The responses of CreateDBCluster, ModifyDBCluster, StopDBCluster, StartDBCluster, CreateDBInstance and ModifyDBInstance list no members and report the record's own status, so that a write never reads other rows after it has committed.
- The writer is the oldest member; no failover exists. `IsClusterWriter` and `PromotionTier` are the only member fields; `DBClusterParameterGroupStatus` is omitted.
- DescribeDBClusterSnapshots filters by `DBClusterIdentifier` whether or not that cluster still exists; the model says it "must match the identifier of an existing DBCluster", but no error for a missing one is documented. `IncludeShared` and `IncludePublic` are accepted; no snapshot is ever shared or public, and no automated snapshot is taken, so those types list nothing. `DbClusterResourceId` is refused.
- The snapshot response omits `Port` and `VpcId`: the port belongs to the cluster, and no VPC exists.
- DeleteDBClusterSnapshot returns the snapshot as it was (`available`), and the row is removed at once.
- A cluster with a snapshot in `creating` can be stopped or deleted; the snapshot is unaffected.
- `MasterUserPassword` and the other credential members stay refused, as for every RDS record: clients [sign in](#sign-in) with credentials of the simulator, and it stores no password of a cluster.
- The `tls` parameter of a cluster parameter group cannot be changed: a port without TLS does not exist.

## State and upgrade

Records live in `aws_catalog_resources` under the RDS service; the lifecycle members `SimulatorDocDBState` and `SimulatorDocDBSince` are stored beside the official members and never returned. State survives a restart. Start-up writes no row. DocumentDB records written by the previous release have no lifecycle members: they keep their stored status (`creating`), are never promoted to `available`, list no members, cannot be stopped or snapshotted (InvalidDBClusterStateFault), and stay removable under the earlier rules (`SkipFinalSnapshot` true; an instance delete is allowed). Such an instance that names a cluster created later is listed as its member and never counts as available. A record whose lifecycle members cannot be read answers `InternalFailure` with HTTP 500 and is left unchanged. Neither of them gets a port. Documents are in the tables `aws_docdb_*`, and belong to the row of their cluster or snapshot. Snapshots of the previous release have no documents: they are listed and deleted as before, and cannot be copied or restored.

## Console and checks

Open **AWS service catalog** and select **Amazon Relational Database Service**: the **DocumentDB and Neptune lifecycle** panel lists DB clusters (with their members), DB instances and cluster snapshots with the status the API reports, each section with its own Refresh, Marker paging and error, and stops, starts or snapshots the selected docdb or neptune cluster. Creating, modifying and deleting clusters, instances and snapshots uses the generic RDS tabs below it, through the same HTTP API as the SDK and Scalar.

- Go: `internal/aws/catalog/docdb_lifecycle_test.go` (wire shapes, lifecycle over the clock including two automatic starts, refusals without side effects, quotas, paging, Region isolation, IAM allow, explicit and implicit deny, restart, rows of the previous release, damaged rows, concurrent writes, 501 for unbound operations; `TestDocDBSnapshotsHoldDocuments` follows documents and indexes through a snapshot, a copy, restores and a final snapshot).
- MongoDB protocol: `internal/server/docdb_wire_test.go` (sign-in and refusals, IAM, damaged messages, what each operation makes of values and options, unique indexes, retries, cursors, limits, restart, stop and deletion) and `internal/aws/catalog/docdb_bson_test.go` (random and damaged BSON, waiting connections, memory for messages, idle cursors and statements that take too long). `test/e2e/documentdb_wire.py` does the same with PyMongo 4 against the built binary; no CI job runs it.
- Console: `tools/console/test/docdb-lifecycle.test.mjs`.
- SDK: `test/e2e/catalog_fixtures/rds.json` and `docdb.json` run through `test/e2e/aws_catalog_fixtures.py`, whose CI job runs only on release tags and manual dispatch; `test/e2e/docdb_lifecycle.py` (once with the `docdb` client and once with `neptune`: two teams, a participant identity policy, a restart while a cluster is stopping, the final snapshot) also reads the cluster in the console and through the API reference. The `service-scripts` job of a manual CI run starts it. All three need `dist/tenkacloud-simulator` and the pinned boto3; `docdb_lifecycle.py` also needs the pinned Playwright and Chromium.
- Formal: `formal/DocDBClusterLifecycle.tla` checks that only allowed attempts whose documented guard held change state, the snapshot quota and instance cap, the stop span and automatic start, that snapshots outlive their cluster and a final snapshot commits with its delete, and that a request for another Region changes nothing. It is a finite model, not a proof of the implementation.

## What is missing for issue #124

- The commands, operators and options that [MongoDB clients](#mongodb-clients) get an error for, and users and roles of the database.
- Restore to an earlier point in time, automated snapshots, sharing of snapshots, and copies to another Region or account.
- Failover, replicas with their own endpoint and engine version upgrades.
