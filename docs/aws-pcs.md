# AWS Parallel Computing Service

The simulator serves the AWS PCS control plane as configuration. It stores clusters, compute node groups and queues, validates them against the pinned official model (botocore 1.41.6, API 2023-02-10, AWS JSON 1.0, signing name `pcs`), and reports a lifecycle that follows the engine clock.

**No Slurm scheduler runs and no instance is launched.** There is no Slurm controller, accounting database or REST endpoint, no node and no job. A cluster reports no `endpoints`, `authKey` or `jwtAuth`, and no operation reports a node or a job. `ACTIVE` means that the configuration was accepted under the current rules and its creation interval has elapsed; it does not mean that a scheduler is running. `RegisterComputeNodeGroupInstance` returns `UnknownOperationException` with HTTP 501: the real operation registers a launched node with the scheduler and hands it an endpoint and a shared secret, and none exists.

Eighteen of the 19 operations of the model are bound: `CreateCluster`, `GetCluster`, `ListClusters`, `UpdateCluster`, `DeleteCluster`, `CreateComputeNodeGroup`, `GetComputeNodeGroup`, `ListComputeNodeGroups`, `UpdateComputeNodeGroup`, `DeleteComputeNodeGroup`, `CreateQueue`, `GetQueue`, `ListQueues`, `UpdateQueue`, `DeleteQueue`, `TagResource`, `UntagResource` and `ListTagsForResource`. Only `RegisterComputeNodeGroupInstance` is unbound.

## Lifecycle

| Status | When |
| --- | --- |
| `CREATING` | From creation until 2 seconds have passed on the engine clock. |
| `ACTIVE` | From then on. |

The 2 seconds are a simulator choice: AWS documents that creation takes time and gives no duration. The status is evaluated when a resource is read and stored by the next write to it, so a read never changes stored state. `UPDATING`, `DELETING`, `CREATE_FAILED`, `DELETE_FAILED`, `UPDATE_FAILED`, `SUSPENDING`, `SUSPENDED` and `DELETED` are in the model but are never reported: updates and deletions complete within their request, and nothing fails or is suspended.

Admission rules, each answered with `ConflictException` that names the resource unless stated:

- Only 1 cluster per Region can be `CREATING` (documented in `CreateCluster`): another `CreateCluster` answers `ServiceQuotaExceededException`.
- `CreateComputeNodeGroup` and `CreateQueue` need an `ACTIVE` cluster.
- `UpdateComputeNodeGroup` and `UpdateQueue` need the resource itself to be `ACTIVE`. This is a simulator rule; the model gives no condition for them.
- `UpdateCluster` needs a cluster that is `ACTIVE`, `UPDATE_FAILED` or `SUSPENDED` whose compute node groups and queues are all `ACTIVE` (documented in `UpdateCluster`).
- A cluster with compute node groups or queues cannot be deleted, and a compute node group named by a queue cannot be deleted.

A request that is refused changes nothing. Every rule is checked again in the transaction that writes.

Rows stored by an earlier release (before this lifecycle existed) carry no lifecycle mark, because nothing checked them against these rules: they may hold a scheduler version, subnet, accounting mode or network type that is refused today. They are never promoted and never admit anything, even if a row says `ACTIVE`: they read as stored (`CREATING` for every row an earlier release wrote), accept no update and no child, and do not count against the limit of one `CREATING` cluster per Region. They can be tagged and deleted (delete the queues and groups first, then the cluster), and a queue can still be detached from its groups with an `UpdateQueue` that carries only an empty `computeNodeGroupConfigurations` list (the one update an earlier-release queue takes). Recreate them to get an `ACTIVE` configuration.

## Scheduling limits

Every value below is stored and readable through the operations that return the resource.

| Setting | Rule | Source |
| --- | --- | --- |
| `scheduler` | Type `SLURM`, version 23.11, 24.05 or 24.11. | `CreateCluster` documentation (valid values). |
| `size` | `SMALL` (32 compute nodes, 256 jobs), `MEDIUM` (512, 8192) or `LARGE` (2048, 16384). | `Cluster.size` documentation. These are configuration limits, not allocated nodes or job throughput. |
| `slurmConfiguration.scaleDownIdleTimeInSeconds` | 1 to 10000000; stored as 600 when a new cluster does not set it. | Model range and documented default. |
| `slurmConfiguration.accounting`, `slurmRest` | When present, `mode` must be sent and be `NONE`, because `slurmdbd` and `slurmrestd` do not run (the model documents STANDARD as the default of `mode`, so an object without `mode` would mean STANDARD). `accounting.defaultPurgeTimeInDays` is -1 to 10000 and not 0. | Model range; the restriction to `NONE` is a simulator limit. |
| `slurmConfiguration.slurmCustomSettings` (cluster, group, queue) | Distinct non-empty `parameterName` values, at most 50 per list. Names are not checked against the Slurm settings PCS supports. | The 50-setting bound is a simulator limit; AWS documents the supported settings only in its user guide. |
| `scalingConfiguration` of a group | `minInstanceCount` is 0 and not above `maxInstanceCount`. The sum of `maxInstanceCount` over the groups of a cluster is at most the node count of its size (`ServiceQuotaExceededException`). | A positive minimum would need running instances, which do not exist. That the node count bounds the sum of maximums is the simulator's reading of the documented size. |
| `networking.subnetIds` of a cluster | Exactly 1, as documented. `networkType` is `IPV4` (the default); `IPV6` is refused. | `NetworkingRequest` documentation. |
| Resource counts | 20 clusters per Region, 50 compute node groups and 50 queues per cluster. | Simulator limits, not AWS defaults. |

`UpdateCluster` merges its `slurmConfiguration` into the stored one. Members it does not mention keep their values, nested structures such as `accounting` are merged member by member, and `slurmCustomSettings` replaces the stored list as a whole. It changes no networking: the model's operation takes only `slurmConfiguration`. `UpdateComputeNodeGroup` and `UpdateQueue` replace each member they name as a whole.

## References

| Reference | Checked | Where |
| --- | --- | --- |
| Cluster subnet | Exists in the Region in the native EC2 store. | `CreateCluster` |
| Cluster security groups | Each exists in the Region and lies in the VPC of the subnet. | `CreateCluster` |
| Group subnets | Each exists in the Region and lies in the VPC of the cluster's subnet. | `CreateComputeNodeGroup`, and `UpdateComputeNodeGroup` when `subnetIds` is named |
| `iamInstanceProfileArn` | A native IAM instance profile of this account that carries a role whose name starts with `AWSPCS` (the documented rule also allows the path `/aws-pcs/`; native IAM roles have only the path `/`). | `CreateComputeNodeGroup`, and `UpdateComputeNodeGroup` when it is named |
| Queue's `computeNodeGroupId` | Exists in the same cluster. | `CreateQueue`, `UpdateQueue` |

All checks run in the transaction that writes. If the native stores are not connected, a write that names a subnet or a profile is refused rather than accepted unchecked.

The checks run only when PCS writes. EC2 `DeleteSubnet` and `DeleteSecurityGroup` still succeed while an ACTIVE cluster or group names the subnet or group; AWS answers `DependencyViolation` because PCS holds a network interface there. This is a difference, and a cluster whose subnet is deleted keeps its stored identifiers.

Not checked, and stored as given: the launch template (`customLaunchTemplate` id and version; the simulator has no EC2 launch template store), the AMI, instance types, the permissions of the profile's role (`pcs:RegisterComputeNodeGroupInstance`), free addresses in the subnet, and whether the Spot options suit the instance types. Nothing is launched from any of them.

## Idempotency and tokens

`CreateComputeNodeGroup` and `CreateQueue` honor `clientToken`: the same token and parameters within the retention window return the stored resource, and the same token with other parameters is refused. `CreateCluster` does the same. `clientToken` on `UpdateCluster`, `UpdateComputeNodeGroup`, `UpdateQueue` and the delete operations is accepted but not replayed. This differs from AWS, where a retry with the same token has no additional effect: here a token reused with other parameters is applied, and a delete retried with the same token answers `ResourceNotFoundException`. The issue's recorded contract asks that `UpdateCluster` bind the complete original request and token; it is not implemented.

## Authorization

IAM follows the official action and resource table (see [PCS queue associations](pcs-queue-associations.md)); `UpdateCluster` authorizes the exact cluster ARN. `iam:PassRole` for the instance profile and `pcs:TagResource` on tagged creation are not evaluated.

## Console

In **AWS service catalog**, **AWS Parallel Computing Service**, open a cluster. **Scheduling limits and configuration** shows the status, scheduler, size and its documented node and job limits, the sum of the maximum instance counts of its groups, the Slurm settings, and the names and statuses of its groups and queues. Lists follow `nextToken` for up to 5 pages of 100 and say when they are truncated. **Update Slurm configuration** sends `UpdateCluster` with the scale-down time only. The panel and the SDK show the same stored state.

## Differences from the recorded contract of issue #109

The issue's comment of 2026-11-28 records a contract for the earlier increment. This change departs from it in three points, and the issue stays open (`Part of #109`):

- It says no metadata rewrite or timer may call resources provisioned. Here a timer on the engine clock makes a resource `ACTIVE`, because the assignment asked for lifecycle states evaluated against the engine clock. `ACTIVE` is defined above as configuration accepted; no controller, node, endpoint or key exists, and rows that were not validated are never promoted.
- It says a launch template cannot be accepted as a live dependency and no arbitrary identifier may stand in for it. Here the launch template is stored unchecked because the model requires it and no native EC2 launch template store exists.
- It says `UpdateCluster` must bind the complete original request and token. Here the token is not replayed (see Idempotency and tokens).

Also open from the issue: P3 requires `make before-commit`, the relevant `make e2e` and `make formal` recorded on the exact commit, and there is no scheduler, instance or job.

## Not verified

- The creation interval of 2 seconds, and that update and delete statuses are never visible.
- That a CREATING group or queue refuses updates, and that a group can be updated only while ACTIVE.
- That the documented node count of a size bounds the sum of maximum instance counts.
- The supported Slurm parameter names, the service quotas of AWS (5 clusters per Region are documented by AWS; the simulator allows 20) and the exact AWS error for each refusal above. Refusals use the exceptions the operation declares in the model.
- Behavior of AWS for `iam:PassRole` and tag-on-create permissions.
- The merge rules of `UpdateCluster` (nested members merged, `slurmCustomSettings` replaced as a whole), that `parameterName` values must be distinct, and that an `UpdateCluster` without a `slurmConfiguration` member is refused.
- The default page size of the list operations: the model documents 10 for `ListClusters`; the simulator applies its shared catalog default, and the console asks for 100.
- That a CREATING resource can be deleted, and that a resource of any status can be tagged.

References: [PCS API reference](https://docs.aws.amazon.com/pcs/latest/APIReference/Welcome.html), [PCS endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/pcs.html), [launch templates for PCS](https://docs.aws.amazon.com/pcs/latest/userguide/working-with_launch-templates.html).

Run `python3 -B test/e2e/pcs_queue_associations.py` against `dist/tenkacloud-simulator` for an SDK walk through EC2, IAM and PCS with a restart; CI does not run it.
