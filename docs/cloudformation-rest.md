# CloudFormation REST API → Lambda example

`examples/cloudformation-rest-lambda.json` creates a local SSM parameter, one
inline-policy IAM role, a Python Lambda, Regional REST API/resource/method,
immutable deployment, stage and bounded Lambda permission. It is a runnable
learning example, not a completed Challenge problem or a real AWS deployment.
The Go binary embeds all runtime dependencies; boto3 is only a development client.

Start the simulator as described in README. Use an explicit local endpoint,
dummy TCSIM SDK credentials and the operator token hook in `test/e2e/check.py`.
Then create the stack with the example's TemplateBody and `CAPABILITY_IAM`:

```python
from pathlib import Path
import boto3
from botocore.config import Config
endpoint = 'http://127.0.0.1:4566'
token = Path('simulator-token').read_text().strip()
cloudformation = boto3.client('cloudformation', endpoint_url=endpoint,
    region_name='us-east-1', aws_access_key_id='TCSIMLOCAL',
    aws_secret_access_key='dummy', config=Config(retries={'max_attempts': 0}))
cloudformation.meta.events.register('before-sign.cloudformation',
    lambda request, **kwargs: request.headers.add_header('X-Simulator-Token', token))
created = cloudformation.create_stack(StackName='rest-practice',
    TemplateBody=Path('examples/cloudformation-rest-lambda.json').read_text(),
    Parameters=[{'ParameterKey': 'Value', 'ParameterValue': 'safe-dummy'}],
    Capabilities=['CAPABILITY_IAM'])
stack = cloudformation.describe_stacks(StackName=created['StackId'])['Stacks'][0]
outputs = {item['OutputKey']: item['OutputValue'] for item in stack['Outputs']}
# GET endpoint + outputs['LocalPath'], using the local host access token/session.
# The response is a non-executing attachment containing JSON value/path fields.
cloudformation.delete_stack(StackName=created['StackId'])
```

No automatic public AWS URL exists. `LocalPath` is the authenticated simulator
route. `/config` returns the saved-role SSM value; asking for `/private/dummy`
through `?name=` returns the function's403 because its policy only permits the
example's `/cfn-rest/public`. Two teams need separate process/SQLite/token
instances. IAM identity selection alone does not isolate participants.

## Validate an inline template

Call `cloudformation.validate_template(TemplateBody=...)` before supplying
stack parameters. The simulator accepts one YAML or JSON document of up to
51,200 bytes and uses the same resource-type allowlist as `CreateStack`. It
checks declarations and parameter defaults and returns the template description,
parameter keys, descriptions, public defaults, and required IAM capabilities.
A required parameter may omit its default. The response omits defaults marked
`NoEcho`. The caller needs `cloudformation:ValidateTemplate` on `*`.

Validation does not read SSM parameters, create a stack, or run workloads.
`CreateStack` also checks concrete parameter values, resolves references,
validates resource properties, and authorizes provisioning. The local API
rejects external transforms. `CreateStack` and `ValidateTemplate` accept one kind of
`TemplateURL`: the unexpired `TemplateUrl` that `CreateCloudFormationTemplate` of the
local [Serverless Application Repository](aws-serverlessrepo.md#handing-a-version-to-cloudformation)
returned. Any other location is refused, also one in a local S3 bucket. See the [AWS Query API reference](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_ValidateTemplate.html).

## Read the template back, and repeat a deletion

`GetTemplate` takes a stack name or ID and returns the exact text that
`CreateStack` received, comments included, or the template that its
`TemplateURL` led to. The simulator refuses transforms, so
`TemplateStage` `Original` and `Processed` return the same text. The caller needs
`cloudformation:GetTemplate` on the stack. Exercise participants are refused, as
they are for stack outputs, because a template can hold an answer. A stack that
an older version created has no saved text: the call fails and says so. Deleted
stacks and change sets are not supported.

`DeleteStack` accepts `ClientRequestToken`. Repeating a request with the same
token succeeds and deletes nothing more, not even a newer stack of the same
name. Tokens are kept for the latest 100 deletions.
This also holds while a stack with [custom resources](cloudformation-callbacks.md)
is being deleted in the background. After `DELETE_FAILED`, the next request
starts the deletion again, with the same token or another one.

The `aws_cloudformation_stack` resource of Terraform needs both: it reads the
template after it creates a stack, and it takes the `ValidationError` for a
refused token as proof that the stack is already gone. `DescribeStacks` still
omits ordinary parameters and there is no `UpdateStack`, so after `apply` another
`plan` proposes an update that the simulator cannot make. Create and destroy work.

References: [GetTemplate](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_GetTemplate.html),
[DeleteStack](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_DeleteStack.html).

## Supported resources and boundaries

The existing S3 Bucket, SSM Parameter, IAM Role and inline Python Lambda Function
remain supported. This slice adds exactly:

| Type | Supported properties/behavior |
| --- | --- |
| AWS::ApiGateway::RestApi | Name/Description/Tags, explicit EndpointConfiguration.Types:[REGIONAL]; Ref gives API ID, GetAtt RootResourceId |
| AWS::ApiGateway::Resource | RestApiId, ParentId, PathPart; same-stack API only, Ref gives resource ID |
| AWS::ApiGateway::Method | NONE, supported HTTP method, optional greedy-proxy binding, POST AWS_PROXY local Lambda integration; no API keys |
| AWS::ApiGateway::Deployment | RestApiId/Description; explicit DependsOn on methods; immutable snapshot |
| AWS::ApiGateway::Stage | RestApiId/DeploymentId/StageName/Variables; Ref gives stage name |
| AWS::Lambda::Permission | Local function name/ARN and the same grants as [AddPermission](apigateway.md#resource-permissions-and-safe-responses): a local service with its bounded SourceArn, or everyone for a function URL |
| AWS::Lambda::Url | TargetFunctionArn, AuthType NONE, InvokeMode BUFFERED; Ref and GetAtt FunctionArn give the function ARN, GetAtt FunctionUrl the [URL](lambda.md#関数url) |

Native API/CFN use the same transaction-aware primitives and SQLite rows. Create
is atomic; cleanup runs in reverse dependency order. API children must belong to
an API created in the same stack. Deployment ordering must be explicit where a
reference alone cannot express dependency on methods. A template that declares
unsupported fields fails rather than producing a partially represented resource.
The section [`Metadata`](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/metadata-section-structure.html)
of a template is an object that nothing reads; `GetTemplate` returns it as written.
A stack can also have [log groups](cloudwatch-logs.md#log-groups-of-a-cloudformation-stack),
and a function names one with `LoggingConfig`.

Per-row fingerprints protect native drift: changed/new/unowned API rows block
DeleteStack; already removed unchanged owned rows do not strand cleanup. A
missing stack grant may be cleaned up without deleting another statement added
to the same function policy. An altered replacement grant, or another function URL in
place of the one of the stack, is preserved and blocks cleanup. Store/SQL read
failures are not interpreted as missing resources.

The caller still needs cloudformation actions and underlying API Gateway
POST/PUT/DELETE, Lambda AddPermission/RemovePermission, Lambda Create/Delete,
iam:PassRole, SSM Put/Delete and IAM role/inline-policy actions. CAPABILITY_IAM
acknowledges role creation; it does not grant permissions. Native role trust
validation is unchanged. Existing one-inline CFN roles retain their documented
legacy metadata-only trust behavior unless selected by an active same-template
instance profile; persisted legacy records are never migrated. The bounded
[native IAM role/profile composition](cloudformation-iam-profiles.md) also supports
new zero-inline service-trust roles and AWS::IAM::InstanceProfile with Ref/Arn.
Native compositions share IAM GetRole/ListRoles/GetInstanceProfile state;
legacy identities remain absent from those native views. Native compositions can
attach one of the [pinned builtins](iam-ssm-managed-policy.md); legacy references
remain metadata-only. No general AWS-managed policy catalog is provided.
API Gateway, Lambda and SSM resources continue to
share their actual native SQLite state and existing console views.

[Regional Web ACLs](wafv2.md#cloudformation) can protect an API Gateway REST
stage or an Application Load Balancer.

[Custom resources](cloudformation-callbacks.md) run a local Lambda function for a
stack. A stack that has one is created and deleted in the background.

No UpdateStack/change sets, authorizers, API Gateway v2, active browser
application hosting or full problem grading is supported. Native stage edits and
method deletion remain unsupported. A function reaches the bounded saved-role
SSM/S3 SDK and, over HTTP, only [the stages of this simulator](lambda.md#関数内http).

## Verification

`test/e2e/cloudformation_rest.py`, registered in the normal E2E suite, runs real
binaries/SDKs in two team environments: CreateStack → native API/grant inspection
→ actual local HTTP → saved-role SSM access/denial → DeleteStack/native cleanup.
It checks cross-team token rejection, persistence across process restart and
preservation of unrelated SSM state. It does not return fabricated grading flags.
The Go adapter tests additionally cover rollback, foreign native children/policy
statements, missing owned state and immutable deployment behavior.

## Parameters and conditions

[Local SSM value parameters](cloudformation-ssm-parameters.md) additionally resolve
String and EC2 Image ID carriers from existing local String values with explicit
source permission and immutable saved key/value snapshots. No public AWS lookup
or EC2 execution is implied.

The local compiler accepts String and Number parameters with bounded defaults,
AllowedValues, String AllowedPattern/MinLength/MaxLength, and Number MinValue/
MaxValue. Every definition and default is checked, even when a supplied value
replaces that default. Unknown supplied parameters fail. The local String length
unit is bytes, not a claim of AWS Unicode-length parity. Number comparison uses
bounded exact decimal rational values (at most 128 text bytes, exponent −308…308);
it is not general AWS parameter-type or numeric compatibility.

Conditions support `Fn::Equals` over literals or parameter/pseudo-parameter references,
`Fn::Not` with one predicate, `Fn::And` with 2–10 predicates and named condition
aliases. Every operand and alias must be valid, including unused conditions.
Unknown names, cycles, and unsupported operators such as `Fn::Or` fail validation
during stack compilation. The compiler limits conditions to 100 definitions,
32 levels of nesting and 10,000 predicate nodes. Strings and the template body
are each bounded to 51,200 bytes, the value of a parameter to 4,096 bytes. A
template has at most 200 parameters and 200 outputs. See
[the limits of a whole stack](cloudformation-callbacks.md#limits-and-choices-of-the-simulator).

A template may also declare up to 100 parameter rules. Each rule accepts an
optional `RuleCondition` and 1–100 assertions. Rule conditions and assertions
support `Fn::Equals`, `Fn::Not` and `Fn::And` over literals and references to
declared String or Number inputs. `ValidateTemplate` checks their structure and
references. `CreateStack` evaluates assertions against submitted values and
defaults whenever the rule condition is true or absent. A rejected assertion
identifies the rule and assertion number. No stack or native resources are
created. The [local admission model](../formal/CFNParameterRuleAdmission.tla)
checks the validation and creation outcomes for a two-location example with
two assertions. [AWS template rules](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/rules-section-structure.html)

A resource or output may have a named Condition. `Fn::If` selects only the chosen
value; direct `AWS::NoValue` arms remove a map property or list member. Both arms
must have supported syntax and known Ref/GetAtt/Sub symbols. Only selected active
links may require active resources. Disabled declarations still undergo resource
kind/attribute/property validation and do not authorize unsupported types. This
is validation before native state mutation (SSM-backed parameters read a local
authorized snapshot); it adds no UpdateStack or host problem-specific behavior.

The exact original catalog fixture is retained at
`test/fixtures/crypto-battle-a749/template.yaml` with its Apache-2.0 license and
SHA-256 `fb2af9be3ba67619b80de0ad8f00dc102aaade740742aea5861c9039d8bd09e6`.
Its default-disabled ScoreSteal condition omits the optional SSM item/permissions
and conditioned outputs. A new enabled stack adds the SSM item and matching
inline permissions. `test/e2e/cloudformation_crypto.py` is the real-CLI/boto3
acceptance of this template: unchanged fixture, two separate DB/token environments,
defaults and enabled mode, actual SSM permissions/refusals, invalid-input and late
name-conflict rollback, restart and cleanup. At `2d76646` the helper passed against a regular embedded CLI: 73 SDK logical
calls/sends/raw HTTP responses/parsed responses, plus nine auxiliary HTTP pairs,
across four CLI process incarnations. This dated result is not the new combined
61-case E2E after the normal main139eb merge. Those checks subsequently passed at docs-only `414c902` (980.726 seconds), including reflow/start. The full 429-case formal gate passed at `c298972`; this is not host grading acceptance.
It is not a game or grading acceptance; `test/platform/crypto-lifecycle.ts` is. The standalone final DeleteStack ACK
correction from `7d56d9d` is now integrated as source: exactly one selected stack
row must be deleted and both selected stack and owned-claim records must be
absent before commit. A refusal rolls back the transaction. The new finite model
covers only these final records; it assumes physical resource handlers succeed
and does not prove their individual DELETE acknowledgement. Combined native,
The dated checks passed at `c298972` (Go/profile/full429) and docs-only `414c902` (61 E2E/start). These are source-specific receipts; the latest publication HEAD still requires its hosted gates.
The alias-depth cache correction additionally validates structural depth
independently of sorted-name/memoization order; native regressions cover both
naming directions, shared cached children and cycles. The separate
CFNConditionMemoDepth model is now registered with twelve properties and nine
controls. Its scoped `cca79267` run passed; the broad admission model is not its
proof, and neither model proves arbitrary Go graphs or unbounded-depth behavior.
The final-ACK CFG has an explicitly reviewed formatting-only adaptation to the
repository grammar: the same five invariants each use a named INVARIANT line;
its standalone TLA body, constants and finite bounds are unchanged.

`NoEcho` is accepted only as Boolean metadata, not implemented parameter masking
or a secret-storage guarantee. Dummy values can persist in the private SQLite
stack record and resource properties. DescribeStacks does not expose a Parameters
list or raw template, and GetTemplate returns the template without parameter values; explicit outputs can contain parameter-derived values and
are operator-only. AWS NoEcho itself also excludes Outputs from masking; see the
[official parameter documentation](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/parameters-section-structure.html).
Legacy participant tokens are host-issued local role-bound credentials, not STS;
native CFN rejects their stack-output reads. Separately, bounded native STS
sessions use SigV4 and the actual assumed role policy; the original Hello World
viewer role has no stack-output or event-history permission. Legacy CFN roles
retain the legacy aggregate model and remain absent from native
IAM GetRole/ListRoles. Native role/profile compositions share native IAM state
and can attach the exact read-only builtin
`arn:aws:iam::aws:policy/AmazonSSMManagedInstanceCore` pinned to default v2.
Legacy ManagedPolicyArns references remain metadata-only. Neither path grants
AWS sign-in, federation or external-account authority. The builtin permission
document adds no EC2 runtime, SSM agent, commands or Session Manager execution.
See [the bounded builtin contract](iam-ssm-managed-policy.md). Host coordination,
private-output filtering and the scoring of crypto-battle belong to TenkaCloud and
TenkaCloudChallenge. The development run `test/platform/crypto-lifecycle.ts` plays the
original Battle with two teams through their own code and two simulators; see
[its section](../test/platform/README.md#crypto-battle-the-optional-score-item-from-import-to-cleanup)
for what it proves and what it does not.

A separate candidate check now verifies every selected SSM parameter (region/name) and S3 bucket (global name) is absent at the very end of the same deletion transaction, after all resource, ownership and stack cleanup writes. It detects ignored physical DELETEs and late reinsertion, rolling back on failure. Existing missing-resource and nonempty-bucket behavior is preserved. This does not change the standalone native S3 DeleteBucket API or promise acknowledgement checks for other resource types. The 196 native/scoped model receipts are historical inputs; the current combined 429-case formal suite passed at `c298972`; 61 E2E/start checks subsequently passed at docs-only `414c902`; exact-head hosted CI for this publication candidate remains pending.

## Native deployment event history

`DescribeStackEvents` requires a stack name or exact stack ID. It returns up to
100 events newest-first, with a generation- and region-bound `NextToken` for
older events. A live stack name resolves to its current generation. Deleted
stacks require their exact ARN; the latest 100 deleted generations are retained
globally in addition to all live generations.

Existing non-instance create/delete transitions remain in the same SQLite
transaction as the actual operation. The explicitly configured local EC2 runtime
is the exception described below: readiness happens outside SQLite and cannot
be reported as complete merely because resource metadata was saved. Failed
atomic operations return their API error and roll back event writes. A stack with
custom resources records each step when it happens and keeps failures visible. Existing pre-upgrade stacks do not acquire
invented create history; deleting one can begin its actual recorded history.

Events expose timestamps, IDs, resource types and statuses, never resource
properties, parameter/output values or client request tokens. A failed
[custom resource](cloudformation-callbacks.md) shows the `Reason` that its function
sent, or how the function ended. `cloudformation:DescribeStackEvents` is evaluated for the exact stack
ARN. Legacy exercise participants remain blocked from host event history; native
SDK assumed roles use their actual role permission snapshot. The original
hello-world viewer role does not have this permission. The host may present a
separate authorized, sanitized per-team projection.

## Bounded value intrinsics

`Select`, `Join`, `Split`, synthetic local `GetAZs`, `Base64` and scalar `Sub` literal
escapes are available in properties and outputs. See the [operand limits, local-zone contract
and original Battle acceptance boundary](cloudformation-intrinsics.md). This adds
no full Battle support on its own.


## Local VPC state and configured instance lifecycle

The bounded network subset is IPv4 VPC/Subnet, InternetGateway and attachment,
RouteTable, an explicit `0.0.0.0/0` gateway route and subnet association, and TCP
ingress SecurityGroup rules from a CIDR block or from another group of the stack
(`SourceSecurityGroupId`). `SecurityGroupEgress` can only be the default rule, all
traffic to `0.0.0.0/0`, because nothing filters outbound traffic. These are actual owned SQLite resources, not
host network or AWS provisioning. Network-only stacks remain atomic. Unsupported
resource properties, IPv6, other route targets and non-TCP rules are rejected.

An `AWS::EC2::Instance` requires an operator-installed, qualified local runtime.
Without one, creation is rejected before stack/network changes. It supports one
instance per stack, a native same-stack instance profile, a pinned local image
alias and unchanged bounded UserData. It does not download AMIs or launch AWS.
`SubnetId` and `SecurityGroupIds` place it, or one entry of `NetworkInterfaces`
with `DeviceIndex` 0, `SubnetId`, `GroupSet` and `AssociatePublicIpAddress`. The
subnet decides about the public address, so `AssociatePublicIpAddress` has to agree
with its `MapPublicIpOnLaunch`; the stack is refused otherwise. `DeleteOnTermination`
can only be `true`: the interface goes with the instance.
IAM admission checks the concrete image, instance, subnet, security groups and
implicit local NIC/root-disk resource identities, plus the profile's actual role
via `iam:PassRole`; tags require `ec2:CreateTags`. Implicit NIC/disk identities do
not expose independent EC2 management APIs.

A stack can put an [Application Load Balancer](elb.md#cloudformation) in front of
its instance, and [prepare it with custom resources](cloudformation-callbacks.md#an-instance-in-the-same-stack)
and give it a [PostgreSQL database](aws-rds.md#a-database-in-a-cloudformation-stack).

Creation first commits `CREATE_IN_PROGRESS`, then obtains actual backend readiness
outside SQL. Only the same still-live stack incarnation may become
`CREATE_COMPLETE`. Launch failure records `CREATE_FAILED`; a restart does not
replay or adopt an unfinished launch.

[DeleteStack](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_DeleteStack.html)
stops the retained instance and waits for process exit. Normal shutdown also
records that wait against the VM UUID. After a restart, deletion checks the
stack generation, instance claim, runtime plan, held lease, preparation and
network records. A completed launch without an exit receipt (including
v0.2.0–v0.3.7) requires a check for the exact QEMU `-uuid` on the original
machine. Run the simulator as the same user, in the same PID namespace with
full process visibility. Do not move the database or use an isolated process
view for recovery. The original supervisor requests termination on owner loss.
If the VM remains, verify the UUID in the error on that host, stop the
corresponding QEMU process and retry. The simulator never signals a PID found
by scanning. Incomplete visibility or inconsistent launch evidence blocks
cleanup. Neither `seal_pending` nor `locally_drained` proves exit.

Deletion removes the matching runtime, lease, backend, NIC and attachment
records with the native resources in one transaction. Normal deleted stack
event history and IAM generation tombstones remain. This does not sweep
orphan rows or delete disk images from a guessed directory.

A `.simulator.invalid` hostname is a reserved local alias resolved only against an
actual retained Host receipt, never public DNS or an external HTTP fallback.

The physical backend gets its ports and routes when the guest starts. Therefore live
SG/route mutations are rejected **before** changing state or sealing that backend. The
exception is `RevokeSecurityGroupIngress`, which [the running guest
follows](ec2-vpc-security-group-rules.md#groups-of-a-cloudformation-stack). Stack deletion intentionally seals/joins the owner.
Low-level policy/lease tests do not demonstrate live networking or guest recovery.
The unchanged full Battle template remains a separate acceptance target: its
participant policy conditions, Host registration, real nginx stop/recovery and
scoring must all work before calling the Battle usable.
