# PCS queue associations

The PCS catalog stores cluster, compute node group and queue configuration; see
[AWS Parallel Computing Service](aws-pcs.md) for the lifecycle, limits and
reference checks. No Slurm controller, compute instance, scheduler or job exists.

A queue is admitted only into an `ACTIVE` cluster and updated only while it is
`ACTIVE`; otherwise the request is refused with HTTP 400 `ConflictException`
naming the actual cluster or queue. Queues stored by an earlier release stay `CREATING`
(see [AWS Parallel Computing Service](aws-pcs.md#lifecycle)) and are updated only
by the cleanup operation below.

Earlier saved group and queue configurations remain readable. Their group IDs
resolve within the same Region and persisted parent cluster; names and ARNs are
not ID aliases. An explicit empty `UpdateQueue` association list, with only
its required identifiers and optional client token, remains an owner-authorized
cleanup operation on an existing queue stored by an earlier release (it is the
only update such a queue takes). It removes the old associations in one
transaction and preserves saved Slurm settings. Requests with additional settings
or with an omitted association list do not qualify. Invalid or missing references
are refused without a partial replacement. The simulator requires an ID in every configuration entry;
the official member is optional, so this is a local bound.

`DeleteComputeNodeGroup` returns `ConflictException` while a live queue in that
cluster names its ID. This check runs in the deleting transaction. Remove all
associations through queue updates or delete the referencing queues before
deleting the group. Multiple queues can name the same group.

PCS IAM uses the official action/resource table:

| Operations | Required policy resources |
| --- | --- |
| `CreateCluster`, `ListClusters`, `ListTagsForResource` | `*` |
| `GetCluster`, `DeleteCluster` | The exact cluster ARN |
| Create or list compute node groups and queues | The exact parent cluster ARN |
| Get, update or delete a compute node group or queue | Both exact parent cluster and child ARNs |
| `TagResource`, `UntagResource` | The actual resource's exact ARN |

New child ARNs are `arn:aws:pcs:<region>:<account>:cluster/<clusterId>/computenodegroup/<groupId>`
and `arn:aws:pcs:<region>:<account>:cluster/<clusterId>/queue/<queueId>`.
Valid earlier flat child ARNs remain in their original stored rows and responses,
including after restart and explicit association cleanup. No migration rewrites them.
Authorization nevertheless evaluates only their canonical hierarchical ARN,
never a flat ARN as an alternate policy grant. ARN-taking tag operations accept
the stored legacy ARN or its exact canonical alias, resolved to the same real
row in the same account, Region and parent cluster. An alias cannot select a
foreign row or a different resource kind. `ListTagsForResource` still requires
policy Resource `*`, even though its request identifies one actual resource.
Resolving a queue's group does not introduce a separate IAM action on that
reference.
Parent and child checks use one immutable policy snapshot for the request;
separate policy revisions cannot contribute one grant each. Trusted catalog
adapters must supply `AuthorizeSnapshot`; compound requests fail closed without
a valid evaluator. The standalone server supplies the shared identity snapshot.

Local identity-policy denials retain the simulator's HTTP 403 boundary. The
PCS API reference also defines a service `AccessDeniedException` with HTTP 400;
those additional service-side failure conditions are not all reproduced here.

`UpdateCluster` is supported for `slurmConfiguration` only; see
[AWS Parallel Computing Service](aws-pcs.md#scheduling-limits). Subnets and
instance profiles are checked in the native EC2 and IAM stores. Launch templates
are not, because the simulator has no EC2 launch template store.

Primary references:

- [CreateQueue](https://docs.aws.amazon.com/pcs/latest/APIReference/API_CreateQueue.html)
- [UpdateQueue](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateQueue.html)
- [DeleteComputeNodeGroup](https://docs.aws.amazon.com/pcs/latest/APIReference/API_DeleteComputeNodeGroup.html)
- [ComputeNodeGroupConfiguration](https://docs.aws.amazon.com/pcs/latest/APIReference/API_ComputeNodeGroupConfiguration.html)
- [UpdateCluster](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateCluster.html)
- [PCS IAM actions and resource types](https://docs.aws.amazon.com/service-authorization/latest/reference/list_pcs.html)

## Interrupted association writes

`CreateQueue`, `UpdateQueue` and `DeleteComputeNodeGroup` use the original
request context when waiting for their write transaction and check it again
before commit. Cancellation or an elapsed deadline before commit refuses the
write and rolls back staged resource, association and sequence changes. An
interruption after commit does not undo a committed write: read the current
resource before retrying. Generic catalog preflight lookups retain their
existing behavior, so this does not promise prompt cancellation at every HTTP
stage.
