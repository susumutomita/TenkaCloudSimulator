# Private PCS admission prerequisites

Native EC2 [immutable launch-template version 1](ec2-launch-template-v1.md) is a
real saved-configuration dependency. It does not provision an instance or a PCS
scheduler. The existing PCS wire operations still store `CREATING` metadata;
this admission component is not yet wired into those writes. Original #109
remains open until its genuine dependency-backed lifecycle is demonstrated.

PCS [authorization](https://docs.aws.amazon.com/service-authorization/latest/reference/list_pcs.html)
requires `iam:PassRole` for CreateComputeNodeGroup and UpdateComputeNodeGroup,
with `iam:PassedToService=ec2.amazonaws.com`. The profile belongs to the compute
node group's `iamInstanceProfileArn`, not the launch template. The contained role must also have `pcs:RegisterComputeNodeGroupInstance` on
the specific cluster, and its name must start with `AWSPCS` or its path must be
`/aws-pcs/`, as the [Create](https://docs.aws.amazon.com/pcs/latest/APIReference/API_CreateComputeNodeGroup.html)
and [Update](https://docs.aws.amazon.com/pcs/latest/APIReference/API_UpdateComputeNodeGroup.html)
parameter descriptions require. Native IAM currently supports root paths only,
so this bounded reader accepts the official `AWSPCS` name alternative and
explicitly leaves `/aws-pcs/` unsupported. The trusted AWS
consumer reads the actual current root-path native profile, exactly one bound
current role and their physical IDs in its transaction. It requires explicit
unconditional EC2 service trust with no matching Deny. An unrelated service's
Deny does not deny EC2. Conditional service trust remains unsupported by native
IAM. Old expected identities refuse deletion/recreation under the same name;
a deliberately fresh lookup can admit the new actual identity under fresh
policy authority. It rebuilds current inline and attached default managed policies inside that
same transaction, verifies their native aggregate, and evaluates registration
on the owning transaction's specific canonical cluster ARN. Conditional
contained-role policies remain unsupported and refuse closed. Caller PassRole
and the contained role's registration authority are separate checks. No role
assumption, agent execution or credential issuance occurs here.

Core `DecisionSnapshotWithContext` captures one identity policy and evaluates
provider-derived context. Existing `DecisionSnapshot` retains its signature and
conservative nil-context behavior. `DecisionSnapshotWithContextSupport` additionally
checks only action/resource-relevant conditional keys against a trusted provider's
supported-key predicate. A known unconditional or fully supported matching explicit Deny retains its
classification even beside an uncertain conditional statement. A definite literal
resource or condition-value OR alternative is enough to preserve a known Deny;
another alternative requiring unavailable context does not erase that fact.
All-unevaluable alternatives remain implicit refusal. An unsupported relevant key fails closed; an unrelated
service's conditional statement does not poison an otherwise permitted action.
An unresolved resource variable is conservatively relevant when its action
matches. Known absent values retain positive IAM condition semantics. Duplicate
case-insensitive context keys are rejected. Providers must never construct these
contexts or predicates from caller-selected request attributes.

The newly supported condition is bounded to `StringEquals` on
`iam:PassedToService` with nonempty literal values. Other operators for that key
and policy variables in its values are explicitly unsupported. The owning PCS
consumer supplies only `ec2.amazonaws.com` for the separate PassRole decision on
the actual role ARN. An ordinary PCS action must not receive that service value.
A future wire consumer must construct a trusted base context with only values
it actually derives, using the same captured policy for every dependent decision.
Accepting a policy document alone never grants a new credential or an operation.

`PCSProfileAdmission` enumerates thirty-nine finite capture/read/decision witnesses
with original/replacement profile and role identities, stored policy replacement, supported role naming/registration eligibility, known
Deny classification,
explicit EC2 trust, supported/unsupported context and an independent peer. Its
permission and canonical resource classes are abstract inputs. It is not a
SQL/Go/parser/ARN/signature refinement proof, physical timing proof, native PCS
write path or provisioning model. `IAMConditionEvaluation` remains unchanged;
its generic equality/context/denial scope is separate. Native tests exercise
actual IAM Query setup, current-role trust changes, incarnation replacement,
malformed/unavailable profile state and normal repair, without mutating the
owner or populated peer during admission itself.
