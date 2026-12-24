# Amazon MemoryDB

Amazon MemoryDB in the simulator is a local record of clusters, access control lists (ACLs), users, subnet groups and parameter groups with a clock-evaluated lifecycle, and serves each cluster to [Redis clients](#redis-clients) on `127.0.0.1`. The commands are the simulator's own: no Redis OSS or Valkey engine runs, and one node holds every slot whatever the shard and replica counts say.

The service uses the JSON 1.1 protocol of the pinned botocore model (1.41.6, API version 2021-01-01, target prefix `AmazonMemoryDB`) with the IAM prefix `memorydb`. Each team keeps its own process, SQLite database and token authority, and Regions are isolated: every resource, the built-in ACL's cluster list and the node quota belong to one Region.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Clusters | CreateCluster, DescribeClusters, UpdateCluster, DeleteCluster | Native. ARN `arn:aws:memorydb:<region>:<account>:cluster/<name>`; the name is stored in lowercase, as the API reference states. |
| ACLs | CreateACL, DescribeACLs, UpdateACL, DeleteACL | Native. ARN `arn:aws:memorydb:<region>:<account>:acl/<name>`. |
| Users | CreateUser, DescribeUsers, UpdateUser, DeleteUser | CreateUser and UpdateUser are generic catalog operations; DescribeUsers and DeleteUser are native because they read and change ACL membership. |
| Subnet groups | CreateSubnetGroup, DescribeSubnetGroups, UpdateSubnetGroup, DeleteSubnetGroup | Generic; DeleteSubnetGroup refuses a group a cluster names. |
| Parameter groups | CreateParameterGroup, DescribeParameterGroups, DeleteParameterGroup | Generic; DeleteParameterGroup refuses a group a cluster names. |
| Tags | TagResource, UntagResource, ListTags | Every stored resource, clusters and ACLs included. |

Every other operation of the pinned model answers HTTP 501 `UnknownOperationException`: BatchUpdateCluster, CopySnapshot, CreateMultiRegionCluster, CreateSnapshot, DeleteMultiRegionCluster, DeleteSnapshot, DescribeEngineVersions, DescribeEvents, DescribeMultiRegionClusters, DescribeMultiRegionParameterGroups, DescribeMultiRegionParameters, DescribeParameters, DescribeReservedNodes, DescribeReservedNodesOfferings, DescribeServiceUpdates, DescribeSnapshots, FailoverShard, ListAllowedMultiRegionClusterUpdates, ListAllowedNodeTypeUpdates, PurchaseReservedNodesOffering, ResetParameterGroup, UpdateMultiRegionCluster and UpdateParameterGroup.

## Sources

- Operations, members, required members, enums and the error list of each operation: the pinned botocore model.
- HTTP status: the API reference "Errors" sections (for example "CreateCluster") give HTTP 400 for every modeled fault, and "Common Error Types" gives AccessDeniedException HTTP 403. The JSON protocol answers both that way.
- IAM: the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/memorydb/memorydb.json`), read on 2026-12-11.
- Quotas: "Amazon MemoryDB endpoints and quotas" (Nodes per Region 300, Nodes per cluster per instance type 90, Nodes per shard 6, Parameter groups per Region 150, Subnet groups per Region 150, Subnets per subnet group 20).
- "Authenticating users with Access Control Lists (ACLs)": naming rules, the default user, the open-access ACL, the TLS rule and empty ACLs.
- "Supported node types", "Engine versions", "Getting started with MemoryDB" (default engine versions) and "Engine specific parameters" (parameter group families).

## Clusters

- **Lifecycle.** A cluster is `creating` for 2 seconds after CreateCluster and `updating` for 2 seconds after an UpdateCluster that changes something, then `available`. The 2 seconds are a simulator choice. Status is evaluated against the engine clock on every read; no background goroutine writes it. UpdateCluster outside `available` answers `InvalidClusterStateFault`. An UpdateCluster that changes nothing returns the cluster unchanged and `available`; the model also lists `NoOperationFault` for UpdateCluster, which the simulator never answers (a simulator choice). DeleteCluster is accepted in any state: it removes the cluster and its tags at once and answers with the last description and status `deleting`, so a later DescribeClusters answers `ClusterNotFoundFault`. The model lists `InvalidClusterStateFault` for DeleteCluster too; the simulator never answers it (a simulator choice).
- **Names.** Cluster, ACL and user names are 1 to 40 letters, digits or hyphens, begin with a letter, and contain no two consecutive hyphens and no trailing hyphen ("Authenticating users with ACLs" and the getting-started guide). A violation is `InvalidParameterValueException`.
- **Node type.** One of the types in "Supported node types": db.r7g.large to db.r7g.16xlarge, db.r6g.large to db.r6g.16xlarge, db.r6gd.xlarge to db.r6gd.8xlarge and db.t4g.small and db.t4g.medium. `DataTiering` must be true for r6gd types ("This parameter must be set when using r6gd nodes") and is refused as true for every other type (`InvalidParameterCombinationException`). The response reports DataTiering `true` for r6gd clusters and `false` otherwise. UpdateCluster cannot move a cluster between r6gd and other types, because DataTiering cannot be changed.
- **Engine.** `redis` with EngineVersion 6.2, 7.0 or 7.1, or `valkey` with 7.2, as MAJOR.MINOR values (a full patch version is rejected, as "Engine versions" states for 6.2). Version 7.3 is documented for Multi-Region clusters and is refused. An omitted EngineVersion takes the default the getting-started guide documents (6.2 for Redis OSS, 7.2 for Valkey). An omitted Engine is inferred from EngineVersion; with neither, the simulator chooses valkey 7.2, because the API reference documents no default. UpdateCluster upgrades to a newer version or from redis to valkey ("you can't downgrade"; "You can also upgrade from an existing MemoryDB with Redis OSS engine to a Valkey engine"); a downgrade or valkey to redis is `InvalidParameterValueException`. EnginePatchVersion is never reported.
- **Shards and replicas.** NumShards and NumReplicasPerShard default to 1 (documented). Replicas are 0 to 5 (documented maximum; 6 nodes per shard). A cluster holds at most 90 nodes (`NodeQuotaForClusterExceededFault`) and a Region at most 300 nodes across its clusters (`NodeQuotaForCustomerExceededFault`), counted inside the write transaction. UpdateCluster ReplicaConfiguration and ShardConfiguration change the counts at once; no resharding, slot migration or PendingUpdates is reported. ReplicaCount and ShardCount are optional members of those structures, so the simulator reads a configuration without its count as no change.
- **Network and security.** TLSEnabled is true when omitted (a simulator assumption; the API reference states no default). A cluster without TLS must use the open-access ACL ("Clusters that do not have TLS enabled must use the open-access ACL"); otherwise `InvalidParameterCombinationException`. NetworkType defaults to `ipv4` (documented); IpDiscovery must match it (`ipv4` for ipv4, `ipv6` for ipv6, either for dual_stack). SecurityGroupIds are stored unchecked and reported as SecurityGroups without a membership status. MaintenanceWindow uses `ddd:hh24:mi-ddd:hh24:mi` and spans at least 60 minutes (documented), wrapping around the week.
- **References.** ACLName must name the open-access ACL or an existing ACL that is `active` (`ACLNotFoundFault`, `InvalidACLStateFault`). SubnetGroupName and ParameterGroupName must name existing groups of the Region (`SubnetGroupNotFoundFault`, `ParameterGroupNotFoundFault`). For redis 6.2 the parameter group family must be `memorydb_redis6` and for valkey 7.2 `memorydb_valkey7` ("Engine specific parameters"); families of redis 7.0 and 7.1 are not documented there and are not checked. Without ParameterGroupName or SubnetGroupName no group is reported: default parameter groups and the default VPC subnet group are not modeled.
- **Refused members.** Port, SnapshotName, SnapshotArns, SnapshotWindow, a SnapshotRetentionLimit other than 0, SnsTopicArn, SnsTopicStatus, KmsKeyId, MultiRegionClusterName, FinalSnapshotName and ShowShardDetails true are refused with `InvalidParameterValueException`, because they need a chosen port, a node of a shard, a snapshot, an SNS topic, a KMS key or a Multi-Region cluster that the simulator does not provide. Shards, AvailabilityMode, ParameterGroupStatus and SnsTopicStatus are never reported; ClusterEndpoint is reported while the cluster's port is open.

## ACLs, users and the built-ins

- The account's **default user** (access string `on ~* &* +@all`, authentication `no-password`) and the immutable **open-access ACL** that contains it exist in every Region ("MemoryDB automatically configures a default user per account"; "An immutable open-access ACL will be created for every account"). They are served from code and never stored. DescribeUsers and DescribeACLs list them first. They cannot be created, modified, deleted or tagged (`InvalidParameterValueException`, or `ACLAlreadyExistsFault` for CreateACL open-access); ListTags returns an empty list for them. The default user cannot join another ACL ("This is the only ACL the default user can be a member of").
- **ACL lifecycle.** An ACL is `creating` for 2 seconds after CreateACL and `modifying` for 2 seconds after an UpdateACL that changes members, then `active` (simulator duration). UpdateACL outside `active` answers `InvalidACLStateFault`. ACLs may be empty ("ACLs can be created with no users"). An unknown user is `UserNotFoundFault`; a user listed twice or added again is `DuplicateUserNameFault`; a user both added and removed is `InvalidParameterCombinationException`; removing a user who is not a member is `InvalidParameterValueException`. Clusters lists the clusters of the Region that use the ACL. At most 100 ACLs exist per Region (simulator choice; the quotas page states none), refused with `ACLQuotaExceededFault`.
- **Deletion.** DeleteACL refuses an ACL that a cluster uses (`InvalidACLStateFault`; "The ACL must first be disassociated from the cluster"), removes it from the ACLNames of its users and answers status `deleting`; the row is removed at once. DeleteUser removes the user from every ACL ("The user will be removed from all ACLs") and answers status `deleting`.
- **Users.** Users must use `iam` authentication; password authentication is refused so that no password is stored. A user reports status `active`, its ACLNames and no MinimumEngineVersion. Access strings are stored without parsing. At most 100 users exist per Region (simulator choice).

## Subnet groups and parameter groups

Subnet groups hold at most 20 subnets (`SubnetQuotaExceededFault`) and report no VPC, Availability Zone or network types; subnet IDs are not checked against EC2. At most 150 subnet groups and 150 parameter groups exist per Region (documented quotas). Parameter group families are stored without validation, and parameter values are not implemented. DescribeSubnetGroups and DescribeParameterGroups return an empty list for an unknown name.

## Pagination and errors

DescribeClusters, DescribeACLs and DescribeUsers return at most 100 items per page (the catalog's page size; the API reference states none), or MaxResults when smaller; MaxResults below 1 is refused. NextToken is bound to the operation and Region; a token of another operation or Region is refused (`InvalidParameterValueException` for DescribeClusters and `InvalidParameterCombinationException` for DescribeACLs and DescribeUsers, which model only that validation fault). A name that does not exist answers `ClusterNotFoundFault`, `ACLNotFoundFault` or `UserNotFoundFault`. The Filters member of DescribeUsers is refused.

## IAM

Every operation checks exactly the actions the service authorization reference lists for it, before it reads or reveals any resource:

| Operation | Action | Resources checked |
| --- | --- | --- |
| CreateCluster | memorydb:CreateCluster | the ACL, and the subnet group and parameter group when named (the reference lists acl, parametergroup and subnetgroup; snapshot and multiregioncluster inputs are refused) |
| DescribeClusters | memorydb:DescribeClusters | the named cluster, or `cluster/*` |
| UpdateCluster | memorydb:UpdateCluster | the cluster, and the ACL and parameter group when named |
| DeleteCluster | memorydb:DeleteCluster | the cluster (memorydb:CreateSnapshot is only needed for a final snapshot, which is refused) |
| CreateACL | memorydb:CreateAcl | each named user, or `*` without users (the reference lists the user type only) |
| DescribeACLs | memorydb:DescribeAcls | the named ACL, or `acl/*` |
| UpdateACL | memorydb:UpdateAcl | the ACL and each added or removed user |
| DeleteACL | memorydb:DeleteAcl | the ACL |
| DescribeUsers, DeleteUser | memorydb:DescribeUsers, memorydb:DeleteUser | the named user, or `user/*` |

CreateCluster, CreateACL, CreateUser, CreateSubnetGroup and CreateParameterGroup also need memorydb:TagResource on the new resource when they carry tags; without tags TagResource is not evaluated. At most 50 tags exist per resource (`TagQuotaPerResourceExceeded`). Every write that stores tags (the five creates and TagResource) refuses a key with the `aws:` prefix, which "Tagging your MemoryDB resources" reserves for AWS use ("The aws: prefix is reserved for AWS use"), and a control character in a key or a value. The second rule is a simulator choice: the same page says "MemoryDB allows for any character in its tags". Both answer `InvalidParameterValueException`, except CreateSubnetGroup, which models no such exception and answers `ValidationException`. A denial answers `AccessDeniedException` with HTTP 403 and changes nothing.

## Redis clients

DescribeClusters returns the `ClusterEndpoint` of a cluster, a [local port](local-ports.md) that is TLS unless TLSEnabled is false. The commands, the storage of keys and the limits are those of [Amazon ElastiCache](aws-elasticache.md#redis-clients). A MemoryDB cluster always answers in cluster mode, so use a cluster client; its only database is 0.

| ACL of the cluster | Sign-in | Allowed commands and keys |
| --- | --- | --- |
| `open-access` | a credential of the simulator, as [Local ports](local-ports.md#sign-in) describes | all, as the default user's access string says |
| any other | the name of a user of the ACL and an IAM authentication token as the password | those of the user's access string |

- **IAM authentication token.** The token is the one ["Authenticating with IAM"](https://docs.aws.amazon.com/memorydb/latest/devguide/auth-iam.html) describes: a presigned `connect` request for the cluster name and the user, signed for the service `memorydb` with a session of the simulator's STS or the operator's key, and valid for up to 15 minutes. It needs engine version 7.0 or later. A connection ends 12 hours after its last AUTH or HELLO with a token, and AUTH inside MULTI is refused.
- **IAM.** The identity needs `memorydb:Connect` on the cluster and on the user (`user/default` for the open-access ACL).
- **Access strings.** CreateUser and UpdateUser store the string without checking it; it is evaluated at sign-in and for every command. These rules are evaluated, in order: `on`, `off`, `~pattern`, `allkeys`, `resetkeys`, `+command`, `-command`, `+@category`, `-@category`, `allcommands` and `nocommands`, and `&pattern`, `allchannels` and `resetchannels`, which decide nothing because no command uses a channel. A string without `on` is switched off. A user whose string has any other rule, for example `%R~pattern`, a selector in parentheses or `+client|id`, cannot sign in, and AUTH names the rule. A rule for a command that the simulator does not serve has no effect.
- **Changes.** An access string, a member removed from the ACL or another ACL of the cluster applies to the next command of every open connection.

```python
from botocore.auth import SigV4QueryAuth
from botocore.awsrequest import AWSRequest
request = AWSRequest('GET', 'http://orders/', params={'Action': 'connect', 'User': 'app'})
SigV4QueryAuth(session.get_credentials(), 'memorydb', 'us-east-1', expires=900).add_auth(request)
password = request.prepare().url.removeprefix('http://')
```

## Console

The AWS service catalog page for Amazon MemoryDB shows a clusters and ACLs panel above the generic tabs. It reads every page of DescribeClusters and DescribeACLs (the first request without a token, each later one with the returned NextToken), keeps the error of each list apart, and deletes a selected cluster after confirmation. Parameter groups, subnet groups and users use the generic catalog tabs; the users tab lists through the native DescribeUsers.

## What is not implemented

- Snapshots, Multi-Region clusters, reserved nodes, service updates, events, engine version and node type listings, parameter values and FailoverShard (HTTP 501).
- Default parameter groups, the default subnet group and VPC, and the shards and nodes of a cluster.

## End of support

The pages read for this change ("Engine versions") list no end-of-support date for MemoryDB engine versions 6.2, 7.0, 7.1 or 7.2. No discontinuation page for MemoryDB was found.

## Tests

- Go: `internal/aws/catalog/memorydb_test.go` (lifecycle against the clock with millisecond boundaries and a second period, built-ins, ACL membership, names, settings, engine upgrade paths, node quotas, pagination, Region isolation, restart, rows of the previous release, damaged rows, allow, explicit deny and implicit deny per operation, TagResource on create, HTTP 501, concurrent writes) and `memorydb_faults_test.go` (every native operation rerun with each storage operation failing; writes stay atomic and a retry recovers).
- E2E: `test/e2e/catalog_fixtures/memorydb.json` runs in `test/e2e/aws_catalog_fixtures.py` against the built binary, with a second team and a restart. `test/e2e/memorydb_workflow.py` drives the whole workflow with boto3, including a restart and pagination; no CI step runs it, it is run by hand.
- Redis clients: `internal/server/redis_test.go` (IAM tokens, access strings and changes to open connections).
- Console: `tools/console/test/memorydb-clusters.test.mjs`.
- Formal: `formal/MemoryDBClusterACL.tla` (bounded model; not a proof of the implementation).
