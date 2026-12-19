# Amazon Aurora DSQL

The simulator keeps Aurora DSQL clusters as control-plane records of the local account `000000000000`. Each team runs its own process, SQLite database and token authority. Eleven operations use the Aurora DSQL REST JSON protocol of the pinned SDK model, and each of the four simulator Regions keeps its own clusters. No PostgreSQL-compatible database runs. A cluster has no SQL endpoint: `GetCluster` returns no `endpoint`, no client can connect, and no authentication token is issued. `GetVpcEndpointServiceName` is not implemented and returns HTTP 501 `UnknownOperationException`. [Pinned SDK model](https://github.com/boto/botocore/blob/1.41.6/botocore/data/dsql/2018-05-10/service-2.json)

| Data | Operations | Local state |
| --- | --- | --- |
| Cluster | CreateCluster, GetCluster, ListClusters, UpdateCluster, DeleteCluster | The identifier is 26 lowercase letters and digits. `deletionProtectionEnabled` defaults to true, and deleting a protected cluster returns `ValidationException` with reason `deletionProtectionEnabled`. A Region holds at most 20 clusters. [Single-Region clusters with the AWS CLI](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/single-region-aws-cli.html) · [DeleteCluster](https://docs.aws.amazon.com/aurora-dsql/latest/APIReference/API_DeleteCluster.html) |
| Encryption | CreateCluster, UpdateCluster | `kmsEncryptionKey` accepts `AWS_OWNED_KMS_KEY`, or the key ID or key ARN of an enabled key of the same account and Region in the simulator's own KMS. A missing, disabled or pending-deletion key and an alias are refused. Nothing is encrypted. `kms:*` permissions on the key are not evaluated: a caller that is allowed `dsql:CreateCluster` or `dsql:UpdateCluster` can assign any enabled key of the same account and Region, and the refusal message distinguishes a missing key from a disabled or pending-deletion key. [Data encryption](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/data-encryption.html) |
| Multi-Region peering | CreateCluster, UpdateCluster, DeleteCluster | Two clusters in two Regions name each other and share a witness Region. The three Regions must differ. [Multi-Region clusters with the AWS CLI](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/multi-region-aws-cli.html) · [UpdateCluster](https://docs.aws.amazon.com/aurora-dsql/latest/APIReference/API_UpdateCluster.html) |
| Resource-based policy | PutClusterPolicy, GetClusterPolicy, DeleteClusterPolicy | One policy document per cluster with a version. The policy is stored and returned. It is never evaluated when the simulator authorizes a request. [Resource-based policies](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/resource-based-policies.html) · [Adding and editing policies](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/rbp-attach-policy.html) · [PutClusterPolicy](https://docs.aws.amazon.com/aurora-dsql/latest/APIReference/API_PutClusterPolicy.html) · [GetClusterPolicy](https://docs.aws.amazon.com/aurora-dsql/latest/APIReference/API_GetClusterPolicy.html) |
| Tags | TagResource, UntagResource, ListTagsForResource | Keys and values follow the lengths and patterns of the model. A cluster holds at most 50 tags, although the model allows 200. |

## Cluster lifecycle

A single-Region cluster is `CREATING` when it is created and `ACTIVE` two seconds later. An accepted `UpdateCluster` on an `ACTIVE` cluster makes it `UPDATING` for two seconds. `DeleteCluster` makes it `DELETING`, and two seconds later `GetCluster` returns `ResourceNotFoundException`. A customer managed key that `UpdateCluster` assigns has `encryptionStatus` `UPDATING` for the same two seconds. A key given to `CreateCluster`, and `AWS_OWNED_KMS_KEY` in either operation, is `ENABLED` at once.

AWS documents no duration for these steps. Two seconds is a simulator choice, equal to the polling delay of the `cluster_active` and `cluster_not_exists` waiters in the pinned SDK. No background task runs: the simulator applies the steps that are due when the next Aurora DSQL request arrives, so the state is the same after a restart. The statuses `IDLE`, `INACTIVE`, `FAILED` and `DELETED` are never produced. `encryptionStatus` is never `ENABLING`, and it never becomes `KMS_KEY_INACCESSIBLE`, because the key is checked only when it is assigned.

`UpdateCluster` and `DeleteCluster` return `ConflictException` while the cluster is `CREATING` or `UPDATING`. An `UpdateCluster` that names no change returns `ValidationException`. Both are simulator choices. A client token on CreateCluster, UpdateCluster, DeleteCluster, PutClusterPolicy or DeleteClusterPolicy replays the stored result for the same input for 24 hours and returns `ConflictException` for a different input. A client token is scoped to the Region and the operation, not to the calling principal: a principal that is allowed to call the operation and repeats another principal's token with the same input receives the stored result, including the cluster's identifier and ARN. When the token budget of the simulator is exhausted, `CreateCluster` returns 402 `ServiceQuotaExceededException` and the other operations that take a token return `ValidationException`.

## Multi-Region peering

1. Create a cluster with `multiRegionProperties.witnessRegion`. It is `PENDING_SETUP`.
2. Create the second cluster in another Region with the same witness Region. It may name the first cluster in `multiRegionProperties.clusters`.
3. Update each cluster that does not yet name its peer. When both name each other, both become `CREATING` and, two seconds later, `ACTIVE`.

The peer must be a cluster ARN of the same account in another simulator Region. It must exist, be `PENDING_SETUP`, use the same witness Region and name no other cluster. The simulator peers exactly two clusters. `multiRegionProperties` can change only while the cluster is `PENDING_SETUP`. A single-Region cluster has no `multiRegionProperties` and is not affected.

Deleting one `ACTIVE` peer makes it `PENDING_DELETE`. It stays readable until the other peer is deleted too. Both are then `DELETING` after two seconds and removed after two more. Deletion protection applies to each cluster separately.

Peers and the witness may be any of the simulator Regions `us-east-1`, `us-west-2`, `ap-northeast-1` and `eu-west-1`. AWS lists all four among the Regions that support multi-Region clusters. The simulator does not keep that list. No data is replicated, and the witness Region holds nothing. [Multi-Region cluster availability](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/what-is-aurora-dsql.html)

## Resource-based policy

`PutClusterPolicy` stores the document and returns `policyVersion`. The first version is `1`, and every later put adds one. `DeleteClusterPolicy` removes the document and returns the version it removed. The counter continues if a policy is attached again, and it ends with the cluster. `GetClusterPolicy` and `DeleteClusterPolicy` return `ResourceNotFoundException` when no policy is attached. AWS documents `policyVersion` as a string and gives no example value, so the numbering is a simulator choice.

Send the version you read as `expectedPolicyVersion`. If the policy changed in the meantime, the request returns `ConflictException` and changes nothing.

The simulator applies these rules to a policy document, also to the `policy` member of CreateCluster:

- It is a JSON object of at most 20,480 characters with `Version` `2012-10-17`.
- Each statement has `Effect`, `Principal`, `Action` and `Resource`. Service principals, `NotPrincipal` and `NotResource` are refused, as AWS documents.
- `NotAction`, policy variables, principal types other than `AWS`, and an `Allow` statement for every principal are refused. AWS analyses whether a policy grants public access. The simulator has no such analysis and refuses these forms instead.
- The lockout safety check refuses a policy whose `Deny` statements cover the caller for both `dsql:PutClusterPolicy` and `dsql:DeleteClusterPolicy`. A condition on such a statement counts as met, so an account-boundary statement (`Deny`, `Principal` `*`, `Action` `dsql:*`, `Condition` `StringNotEquals` `aws:PrincipalAccount` with the account's own ID) is refused unless the bypass flag is sent. `bypassPolicyLockoutSafetyCheck` set to true skips this check only.

[Blocking public access](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/rbp-block-public-access.html) · [Removing policies](https://docs.aws.amazon.com/aurora-dsql/latest/userguide/rbp-remove-policy.html)

## Errors and permissions

A malformed request returns HTTP 400 `ValidationException` with a `reason`. A missing cluster or policy returns 404 `ResourceNotFoundException` with `resourceId` and `resourceType`. A conflict returns 409 `ConflictException`. A twenty-first cluster in a Region returns 402 `ServiceQuotaExceededException`, which carries only `message` here, not the quota members of the model. A refused request leaves clusters, policies and tags unchanged.

Each operation needs its `dsql:` IAM action on the cluster ARN `arn:aws:dsql:<region>:000000000000:cluster/<identifier>`. The simulator evaluates it before it reads the cluster, so a denied caller receives 403 `AccessDeniedException` whether or not the cluster exists. CreateCluster also needs `dsql:TagResource` when it sends tags and `dsql:PutClusterPolicy` when it sends a policy. Multi-Region properties need `dsql:PutMultiRegionProperties` and `dsql:PutWitnessRegion` on the cluster ARN, `dsql:AddPeerCluster` on the cluster ARN and on each newly named peer ARN, and `dsql:RemovePeerCluster` on each removed peer ARN. The simulator does not evaluate `dsql:PutWitnessRegion` a second time in the witness Region, the `dsql:WitnessRegion` condition key, or `dsql:GetCluster` on UpdateCluster.

## Differences from AWS

- AWS shows `UPDATING` in the response of an `UpdateCluster` that names a peer. The simulator returns the status it stored: `PENDING_SETUP` while only one cluster names the other, and `CREATING` when the peering is complete.
- The error codes for a refused peer, for an update or delete during `CREATING` or `UPDATING`, and for a policy operation on a cluster without a policy are simulator choices. AWS documents the error shapes but not which one each case returns.
- Whether AWS requires `dsql:PutClusterPolicy` for a policy sent with CreateCluster is not documented in the pages read. The simulator requires it.
- A customer managed key that is disabled after it was assigned keeps `encryptionStatus` `ENABLED`.
- A repeated `DeleteCluster` on a `DELETING` or `PENDING_DELETE` cluster returns its current state and changes nothing.
- A record written by the earlier descriptor-only version of the simulator, which is stored as `CREATING` with no scheduled step, reads as `ACTIVE`.
- More than 50 tags are refused with `ValidationException`, and so is an exhausted client-token budget, except that `CreateCluster` returns 402 `ServiceQuotaExceededException` for the token budget.

### Changed from the earlier simulator version

`kmsEncryptionKey` given as a key ARN is now checked against the simulator's KMS: a `CreateCluster` or `UpdateCluster` that names an ARN of a key that does not exist locally is refused. Deletion protection now defaults to on.

## Console

Open **AWS service catalog**, select **Amazon Aurora DSQL** and choose a cluster. **Cluster state** shows the status, deletion protection, encryption, witness Region and peer clusters that `GetCluster` returns, and states that the cluster has no SQL endpoint in the simulator. **Resource-based policy** shows the attached document with the version that was read. **Save policy** sends that version as `expectedPolicyVersion` and reads the policy again. **Delete policy** sends it too, after confirmation. The catalog's **Edit** form changes deletion protection, the key and the multi-Region properties with the same `UpdateCluster` an SDK uses.

## Verification

`internal/aws/catalog/dsql_cluster_test.go` covers the lifecycle on an injected clock, the guards, peering, policy versions, the lockout check, authorization before disclosure, Region isolation and restart. `test/e2e/dsql_clusters.py` runs the same flows with the pinned boto3 against a built simulator. `formal/DSQLClusterPeering.tla` is a bounded model of peering, paired deletion, refusals and policy versions. It does not prove the implementation.
