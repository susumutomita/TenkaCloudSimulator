# Amazon ElastiCache

Amazon ElastiCache in the simulator keeps cache configuration with a lifecycle, and serves the caches with the engine redis or valkey to [Redis clients](#redis-clients) on `127.0.0.1`. The commands are the simulator's own: it runs no Valkey, Redis OSS or Memcached engine. Memcached clusters and serverless caches are configuration records without an endpoint.

The service uses the Query protocol of the pinned botocore model (botocore 1.41.6, API version 2015-02-02) with the IAM prefix `elasticache`. Each team keeps its own process, SQLite database and token authority, and Regions are isolated.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Cache clusters | CreateCacheCluster, DescribeCacheClusters, ModifyCacheCluster, DeleteCacheCluster | Stored configuration with the status `creating`, `available`, `modifying` or `snapshotting`. |
| Replication groups | CreateReplicationGroup, DescribeReplicationGroups, ModifyReplicationGroup, DeleteReplicationGroup | Stored configuration with the same statuses; a group has one node group and no member clusters. |
| Snapshots | CreateSnapshot, DescribeSnapshots, DeleteSnapshot | The stored configuration of the source when the snapshot was taken; no data file. |
| Serverless caches | CreateServerlessCache, DescribeServerlessCaches, ModifyServerlessCache, DeleteServerlessCache | Stored configuration that stays `creating` (unchanged by this issue). |
| Parameter groups, subnet groups, users | CreateCacheParameterGroup, DescribeCacheParameterGroups, DeleteCacheParameterGroup, CreateCacheSubnetGroup, DescribeCacheSubnetGroups, ModifyCacheSubnetGroup, DeleteCacheSubnetGroup, CreateUser, DescribeUsers, ModifyUser, DeleteUser | Stored configuration. |
| Tags | AddTagsToResource, RemoveTagsFromResource, ListTagsForResource | The seven resource kinds, by ARN. |

Every other operation of the pinned model answers HTTP 501 `UnknownOperationException`, among them CopySnapshot, RebootCacheCluster, TestFailover, IncreaseReplicaCount, DecreaseReplicaCount, the serverless cache snapshot operations, the user group operations, DescribeEvents and DescribeCacheEngineVersions. An action the model does not have answers HTTP 400 `InvalidAction`.

## Lifecycle

Status is evaluated on every read against the engine clock; no background goroutine writes it, and a restart changes nothing.

| Trigger | Status | Lasts |
| --- | --- | --- |
| CreateCacheCluster, CreateReplicationGroup | `creating` | 3 seconds |
| ModifyCacheCluster, ModifyReplicationGroup | `modifying` | 3 seconds |
| CreateSnapshot (on the source) | `snapshotting` | 3 seconds |
| otherwise | `available` | until the next write |
| CreateSnapshot, FinalSnapshotIdentifier (on the snapshot) | `creating`, then `available` | 3 seconds |

The status names are those the pinned model documents for `CacheClusterStatus`, `ReplicationGroup.Status` and `SnapshotStatus`; the 3 seconds are a simulator choice, not an AWS duration. The statuses `deleted`, `incompatible-network`, `rebooting cluster nodes`, `restore-failed`, `create-failed`, `restoring` and `copying` are never reported.

Modify, Delete and CreateSnapshot need an `available` source and otherwise answer `InvalidCacheClusterState` or `InvalidReplicationGroupState` (HTTP 400) without changing anything; the model documents both faults as "not in the available state", and DeleteCacheCluster documents that it is not valid for "a cluster that is not in the available state". Of concurrent Modify or CreateSnapshot requests for one resource, one wins and the others receive the same fault; of concurrent deletes, one wins and the others find the resource gone. A tag operation (AddTagsToResource, RemoveTagsFromResource) that races a delete or another write of the same resource can lose in either direction: the loser answers `InvalidParameterValue` ("The resource changed concurrently; read it again before retrying.") and changes nothing.

- **Modify** applies every change at once, whatever ApplyImmediately says, because no maintenance window ever occurs in the simulator; `PendingModifiedValues` is never returned. AWS defers some changes when ApplyImmediately is false.
- **Delete** removes the cluster or group in the same request and returns it with status `deleting`. No `deleting` period can be observed afterwards and the identifier can be reused immediately. `RetainPrimaryCluster` true is refused (`InvalidParameterValue`): a replication group has no primary cluster to retain.
- **FinalSnapshotIdentifier** stores the final snapshot in the transaction that deletes the source. If the snapshot is refused (name taken, quota, Memcached), nothing is deleted.

## Redis clients

A cache cluster or replication group with the engine redis or valkey accepts Redis clients on a [local port](local-ports.md), which also describes sign-in, TLS and the limits of connections. DescribeCacheClusters returns the endpoint of a cluster in `CacheNodes` when ShowCacheNodeInfo is true. DescribeReplicationGroups returns `PrimaryEndpoint`, or `ConfigurationEndpoint` for a group with ClusterMode `enabled`. When a modification changes TLS, the engine or its version, or switches cluster mode on or off, the open connections end and the port keeps its number.

```python
import redis
node = elasticache.describe_cache_clusters(CacheClusterId='app', ShowCacheNodeInfo=True)['CacheClusters'][0]['CacheNodes'][0]
cache = redis.Redis(node['Endpoint']['Address'], node['Endpoint']['Port'], password=TOKEN)
cache.set('greeting', 'hello', ex=60)
```

- **Sign-in.** `AUTH` or `HELLO … AUTH` is always needed, with a credential of the simulator as [Local ports](local-ports.md#sign-in) describes. The identity needs `elasticache:Connect` on the cache cluster or replication group. AWS defines this action for users of a user group, and lets a cache without a user group or an auth token accept anyone in its network; the simulator has no such network, so it asks every client. A signed-in client may run every command, because user groups do not exist.
- **TLS.** A cache with TransitEncryptionEnabled has a TLS port, also with TransitEncryptionMode `preferred`, for which AWS accepts both.
- **Commands.** APPEND, DBSIZE, DECR, DECRBY, DEL, DISCARD, ECHO, EXEC, EXISTS, EXPIRE, EXPIREAT, FLUSHALL, FLUSHDB, GET, GETDEL, GETRANGE, GETSET, HDEL, HEXISTS, HGET, HGETALL, HINCRBY, HKEYS, HLEN, HMGET, HMSET, HSCAN, HSET, HSETNX, HVALS, INCR, INCRBY, KEYS, LINDEX, LLEN, LPOP, LPUSH, LRANGE, LREM, LTRIM, MGET, MSET, MULTI, PERSIST, PEXPIRE, PEXPIREAT, PING, PSETEX, PTTL, QUIT, READONLY, READWRITE, RENAME, RPOP, RPUSH, SADD, SCAN, SCARD, SELECT, SET, SETEX, SETNX, SISMEMBER, SMEMBERS, SREM, SSCAN, STRLEN, TTL, TYPE, UNLINK, UNWATCH, WATCH, ZADD, ZCARD, ZCOUNT, ZINCRBY, ZPOPMAX, ZPOPMIN, ZRANGE, ZRANGEBYSCORE, ZRANK, ZREM, ZREVRANGE, ZREVRANGEBYSCORE, ZREVRANK, ZSCAN and ZSCORE, with ACL WHOAMI, CLIENT ID, GETNAME, SETNAME and SETINFO, CLUSTER INFO, KEYSLOT, MYID, NODES, SHARDS and SLOTS, COMMAND, COMMAND COUNT and INFO, and INFO. ZRANGE has no BYLEX. INFO always returns its few fields and ignores a section name. Every other command, for example EVAL, SUBSCRIBE, BLPOP and XADD, answers `ERR unknown command`.
- **Cluster mode.** A group with ClusterMode `enabled` answers as a cluster whose one node holds all 16,384 slots, and refuses commands and transactions with keys of two slots as a cluster does. ClusterMode `compatible` is served like `disabled`.
- **Data.** Keys are stored in the simulator's database, outlive a restart and are deleted with the cache. A cache created again under the same name is empty. A snapshot holds configuration only, without keys. INFO reports the engine version of the cache, or 7.1.0 when the record names none.
- **Limits of the simulator.** 1 MB per command and per key with its value, 10,000 keys and 16 MB per cache, 40,000 keys and 64 MB for all caches together (`OOM`, no key is evicted), 10,000 arguments per command, 1,000 commands and 4 MB per MULTI (each argument counts 48 bytes more, each watched key 96), 32 MB of values that one command or EXEC reads and writes, a reply of 64 MB and 2 seconds. A command or EXEC that exceeds one of the last three answers an error and changes nothing.

## Snapshots

A snapshot copies the members of the official `Snapshot` shape that the source holds: for a cluster CacheClusterId, CacheNodeType, Engine, EngineVersion, NumCacheNodes, PreferredAvailabilityZone, CacheClusterCreateTime, PreferredMaintenanceWindow, TopicArn, CacheParameterGroupName, CacheSubnetGroupName, AutoMinorVersionUpgrade, SnapshotRetentionLimit and SnapshotWindow; for a replication group ReplicationGroupId, ReplicationGroupDescription, CacheNodeType, Engine, AutoMinorVersionUpgrade, SnapshotRetentionLimit, SnapshotWindow, AutomaticFailover and DataTiering. `SnapshotSource` is always `manual`: no automatic snapshot is taken, whatever SnapshotRetentionLimit says. `NodeSnapshots`, `Port`, `VpcId`, `NumNodeGroups` and `KmsKeyId` are never returned. A later change of the source does not change the snapshot, and a snapshot outlives its source.

| Request | Answer |
| --- | --- |
| Neither or both of CacheClusterId and ReplicationGroupId | `InvalidParameterCombination` |
| Source does not exist in the Region | `CacheClusterNotFound`, `ReplicationGroupNotFoundFault` (404) |
| Source is not `available` | `InvalidCacheClusterState`, `InvalidReplicationGroupState` |
| Memcached cluster, or node type `cache.t1.micro` | `SnapshotFeatureNotSupportedFault` (both cases are in the fault's documentation) |
| Cluster stored without an Engine | `InvalidParameterValue` (simulator rule: it cannot tell that the cluster runs Valkey or Redis OSS) |
| Name already used in the Region | `SnapshotAlreadyExistsFault` |
| 100 snapshots already exist in the Region | `SnapshotQuotaExceededFault` |
| KmsKeyId | `InvalidParameterValue`: nothing is encrypted and no key is checked |
| DeleteSnapshot of a snapshot that is still `creating` | `InvalidSnapshotState` (the model declares the fault without listing states) |
| DescribeSnapshots or DeleteSnapshot of an unknown name | `SnapshotNotFoundFault` (404) |

DeleteSnapshot removes the snapshot at once and returns it with status `deleting`. DescribeSnapshots filters by SnapshotName, CacheClusterId, ReplicationGroupId and SnapshotSource (`user` or `system`; `system` lists nothing), pages with `Marker` and MaxRecords 20 to 50 (default 50, as documented) and refuses `ShowNodeGroupConfig` true. A cluster or group identifier that has no snapshots lists none; it is not checked for existence, because snapshots outlive their source.

The pinned model states no constraint for a snapshot name. The simulator accepts 1 to 255 letters, digits or hyphens that start with a letter and neither end with a hyphen nor contain two consecutive hyphens, keeps the case, and refuses anything else with `InvalidParameterValue`. This is a simulator rule; AWS's own rule was not confirmed from an official page.

## IAM

Each operation is authorized as the action of its name before any state is read; a denied caller receives `AccessDenied` (HTTP 403) whether or not the resource exists. The resources and dependent actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/elasticache/elasticache.json):

| Operation | Checks |
| --- | --- |
| Create operations (all seven kinds) | the Create action on the new resource; with tags, also `elasticache:AddTagsToResource` on it |
| CreateSnapshot | `elasticache:CreateSnapshot` on the source cluster or replication group and on the new snapshot; with tags, also `elasticache:AddTagsToResource` on the snapshot |
| DeleteCacheCluster, DeleteReplicationGroup | the Delete action on the cluster or group; with FinalSnapshotIdentifier also the Delete action on the final snapshot and `elasticache:CreateSnapshot` on the source and on the final snapshot |
| Describe operations | the action on `arn:aws:elasticache:<region>:<account>:<type>:*` |
| Modify, DeleteSnapshot | the action on the resource |

The reference lists further resource types for some actions (parameter group, security group, subnet group for CreateCacheCluster, for example); those are not checked because the simulator does not resolve them. Condition keys are not evaluated.

## Quotas

From "Amazon ElastiCache endpoints and quotas" (AWS General Reference): 300 nodes per Region, 40 serverless caches, 300 parameter groups, 300 subnet groups, 2,000 users per Region and 20 subnets per subnet group. The node quota is the sum of NumCacheNodes over the Region's cache clusters, counted inside the write transaction; a cluster that names no NumCacheNodes counts as one node; exceeding it answers `NodeQuotaForCustomerExceeded` on CreateCacheCluster and ModifyCacheCluster. The page's other node quotas (60 per Memcached cluster, 90 per cluster mode enabled cluster, 6 per shard) are not applied: NumCacheNodes keeps the 1 to 40 range of its member documentation, and a replication group has one node.

Simulator limits, which that page does not list: 50 replication groups per Region (`ClusterQuotaForCustomerExceeded`) and 100 snapshots per Region (`SnapshotQuotaExceededFault`).

## Not checked against AWS

- Engine versions, node types, parameter group families beyond the documented list, maintenance and snapshot windows are stored as given. Engine version end-of-life schedules are not applied, and AWS's ElastiCache end-of-life pages were not read for this change.
- Subnets, security groups, SNS topics, parameter groups and subnet groups named by a cluster are not resolved.
- Tags follow "Tagging your ElastiCache resources" (ElastiCache user guide): at most 50 per resource, unique keys of at most 128 characters that do not start with `aws:`, values of at most 256 characters. The character set of keys and values is not restricted, as that page says of ElastiCache itself.
- Tag operations work in any lifecycle state; AWS documents that ListTagsForResource fails while a cluster is not available.

## Upgrade

Cache clusters and replication groups stored by the previous release (a stored status of `creating`, a creation time and no transition) load unchanged. Their stored status is ignored: the creation time decides, so they are `available` once 3 seconds have passed since creation. They count toward the node quota as they are, and a Region that already holds more than 300 nodes keeps its clusters: a modification that adds no node, a reduction and a delete are accepted, and only a request that adds a node is refused until the Region is below the quota. Start-up writes no row. A row whose creation time or transition cannot be read answers HTTP 500 `InternalFailure` on every operation that would evaluate it and is left as it is.

## Console and checks

Open **AWS service catalog**, select **Amazon ElastiCache**. The **Cache lifecycle** panel lists the Region's cache clusters, replication groups and snapshots with the status and the endpoint the API reports, through DescribeCacheClusters, DescribeReplicationGroups and DescribeSnapshots; each list loads, pages (20 per page, following `Marker`) and reports errors on its own. The panel is read-only. The tabs below it create, modify and delete clusters and groups and create and delete snapshots through the same HTTP API as the SDK.

`test/e2e/catalog_fixtures/elasticache.json` runs in CI through `test/e2e/aws_catalog_fixtures.py`. `test/e2e/elasticache_snapshots.py` (two teams, a participant policy, a restart during a snapshot, final snapshots) is run by hand; no CI step runs it. `internal/server/redis_test.go` drives a cache over its port: the commands, transactions, limits, TLS, cluster mode, sign-in and IAM, a restart and a deletion. The bounded model `formal/ElastiCacheSnapshotLifecycle.tla` checks the lifecycle, refused-write, snapshot-name and final-snapshot rules; it does not prove the implementation.
