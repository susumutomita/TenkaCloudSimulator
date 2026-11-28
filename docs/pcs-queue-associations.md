# PCS queue associations

The local PCS catalog stores cluster, compute node group and queue metadata.
Resources remain `CREATING`. No Slurm controller, compute instances, scheduler,
job submission, or provisioned network is available.

Native `CreateComputeNodeGroup`, `UpdateComputeNodeGroup`, `CreateQueue`, and
association-adding `UpdateQueue` refuse an unprovisioned parent with HTTP 400
`ConflictException`, naming the actual authorized cluster. The backend cannot
produce an `ACTIVE` scheduler. A stored `ACTIVE` label is not a provisioning
witness and is refused as unavailable; no status toggle enables admission.

Earlier saved group and queue configurations remain readable. Their group IDs
resolve within the same Region and persisted parent cluster; names and ARNs are
not ID aliases. An explicit empty `UpdateQueue` association list remains an
owner-authorized cleanup operation on an existing queue. It removes the old
associations in one transaction. Other group/queue admission is not enabled by
this cleanup exception. Invalid or missing references are refused without a
partial replacement. The simulator requires an ID in every configuration entry;
the official member is optional, so this is a local bound.

The lower-level persistence component retains its association validation,
transactional reference checks, cancellation rollback and idempotency tests on
historical configuration. Those tests do not demonstrate a successful current
AWS PCS admission or a running scheduler.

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

When `CreateCluster` supplies nonempty tags, the caller also needs
`pcs:TagResource` on the actual cluster ARN. One captured policy evaluates both
that dependent action and `pcs:CreateCluster` on `*`. A token replay checks the
saved physical ARN before comparing the request fingerprint, then checks the
immutable saved cluster name against the original request; revoking that
grant refuses both identical and changed requests without disclosing the saved
response. Retiring a cluster does not let its old receipt recreate it. A new
token can create a distinct physical cluster with the same name. Changed-body
and retired-resource token replays use the existing mismatch/conflict mapping
to the `CreateCluster` modeled HTTP 400 `ConflictException`, with its required
message and the previously authorized physical cluster ID and type `cluster`.
This names the local replay conflict rather than claiming every AWS conflict
condition is reproduced. Omitting tags
retains the primary-action-only path; an explicit empty tag map remains invalid
under the pinned input shape.

Tagged fresh creation checks the stored resource, create receipt and sequence
before commit. Unexpected or missing physical writes refuse acknowledgement;
request cancellation or a deadline observed before commit rolls back staged
state. An interruption after commit still requires reading or replaying the
original intent rather than assuming rollback. This is not a provisioning or
scheduler readiness check.

The bounded `PCSTaggedCreateAdmission` model checks 832 normalized inputs and a
single admission step over two physical identities and a populated peer. Its ten
literal controls distinguish captured policy, saved-resource authorization,
conflicting/retired receipts, failed/canceled publication and peer preservation.
It assumes Boolean IAM decisions and atomic storage outcomes, not Go, SQL,
policy parsing, deadline timing, restart or protocol correctness. The retired
receipt is an input, not a modeled Delete transition. The invalid-receipt class
represents a malformed or foreign-scope ARN. Canonical wrong-name rejection is
a separate native guard after dependent authorization and matching fingerprint;
its precedence is not modeled. Native transaction tests
and the stock SDK fixture remain separate evidence.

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

`UpdateCluster` remains unsupported. The official operation permits only
`ACTIVE`, `UPDATE_FAILED`, or `SUSPENDED` clusters with `ACTIVE` child resources;
these local configuration records do not reach those lifecycle states. Other
stored dependencies, including subnets, instance profiles and launch templates,
are not provisioned or resolved by this association check.

Primary references:

- [CreateQueue](https://docs.aws.amazon.com/pcs/latest/APIReference/API_CreateQueue.html)
- [UpdateQueue](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateQueue.html)
- [DeleteComputeNodeGroup](https://docs.aws.amazon.com/pcs/latest/APIReference/API_DeleteComputeNodeGroup.html)
- [ComputeNodeGroupConfiguration](https://docs.aws.amazon.com/pcs/latest/APIReference/API_ComputeNodeGroupConfiguration.html)
- [UpdateCluster](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateCluster.html)
- [PCS IAM actions and resource types](https://docs.aws.amazon.com/service-authorization/latest/reference/list_pcs.html)

## Cluster retirement and retained retries

`DeleteCluster` removes actual local saved configuration after all of its queues
and compute node groups have been removed. It does not cascade through those
children or certify a cloud provisioning state. Both the original successful
request and a retained replay return HTTP 200 with **zero response body octets**;
the stock SDK supplies its normal response metadata.

The input uses the pinned operation's cluster name or ID, not an ARN. Optional
`clientToken` is case-sensitive and 8–100 characters; the CLI/SDK normally
generates it. With a token, deletion and the retained request/physical-ARN
receipt commit together. One captured policy checks `pcs:DeleteCluster` on that
physical cluster. Each replay rechecks current permission on the saved ARN
before comparing the request; a grant on a same-name replacement is not a grant
on the retired cluster. Changing the normalized selector with the same token
returns the modeled HTTP 400 `ConflictException`, including the saved physical
cluster ID, type and message. Name and ID selectors are not canonicalized into
one request for this local fingerprint.

The existing catalog receipt bounds are **local simulator limits**, not published
AWS retention guarantees: 24 hours according to the server clock, with expiry
at equality, and 10,000 shared receipt rows per team database. A live retained
request can replay even when that budget is full. A new token request at the
budget refuses with HTTP 400 `ValidationException` without deleting its resource.
Fresh successful token deletion may prune expired local receipts from other
operations; it preserves live sibling resources, live receipts and the separate
peer database. Any failed or canceled transaction rolls that maintenance back
too. Raw omission of the optional token retains the prior single-action
adapter, writes no receipt and supplies no retained-replay guarantee. Trusted
adapters serving the token path must supply `AuthorizeSnapshot`; the standalone
server supplies it, and unavailable/empty snapshots refuse without a write.

Within the retained window, retrying the same name and token cannot delete a
new physical cluster with that name. **After expiry or removal of the only
receipt, that token is a fresh intent and can delete a new same-name cluster
if currently authorized.** A single receipt ledger cannot detect removal of
its own history. Another team, Region or operation can independently use the
same lexical token for its own resource. For a separate resource lifetime,
use its actual returned physical ID and a fresh token. If an original response
was not observed, check the saved state and reuse the exact original selector
and token while its receipt is retained; changing either is a separate intent.

Native tests verify original/replay bytes, current IAM denials, actual database
reopen, separate child guards, receipt-window boundaries, capacity, detectable
stored inconsistencies and real staged SQLite failure/cancellation/deadline
rollback followed by repair. The stock fixture adds the genuine two-CLI
A→delete→same-name B→reopen flow and passive observation of each original SDK
request/empty response, alongside the existing historical Console cleanup.
No response is mocked or replaced, and this supplies no scheduler execution.

`PCSClusterRetirement` is a separate seeded finite classifier: 22 named inputs
crossed with four captured and four later two-target permission sets (352
inputs). Its 21 literal controls distinguish retained identity, authorization
order, separate child kinds, atomic retirement/receipt, interruption, expiry and
live sibling/peer preservation. The retired/replacement inputs and receipt
classifications are supplied, not derived Delete→Create, SQL, disk restart,
parser, fingerprint collision, clock or wire proofs. Its committed-but-unobserved
case is abstract and is not evidence of empirical network loss. Native and SDK
checks remain separate; the complete standard/formal release gates still apply.

## Interrupted association writes

`CreateQueue`, `UpdateQueue` and `DeleteComputeNodeGroup` use the original
request context when waiting for their write transaction and check it again
before commit. Cancellation or an elapsed deadline before commit refuses the
write and rolls back staged resource, association and sequence changes. An
interruption after commit does not undo a committed write: read the current
resource before retrying. Generic catalog preflight lookups retain their
existing behavior, so this does not promise prompt cancellation at every HTTP
stage.
