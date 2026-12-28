# Conditions of identity policies

The identity-policy evaluator supports `StringEquals`, `StringLike`, `ArnEquals`
and `ArnLike` on these single-valued keys:

| Key | Who supplies it |
| --- | --- |
| `aws:userid` | requests signed with a local key to IAM, STS, Lambda, S3, CloudWatch, Cognito, SimpleDB, Support and Systems Manager, except `DeleteParameters`, and to EC2 for the rules of security groups; no other service knows it |
| `iam:PermissionsBoundary` | the IAM operations on the boundary, the inline policies and the attached policies of a role, and `CreateRole` |
| `iam:PolicyARN` | `AttachRolePolicy` and `DetachRolePolicy` |
| `iam:PassedToService` | `lambda:CreateFunction` and `AddRoleToInstanceProfile`, which pass a role |
| `aws:ResourceTag/<key>`, `ssm:resourceTag/<key>` | the providers that read the tags of their own resources |
| `aws:ResourceTag/<key>`, `ec2:ResourceTag/<key>` | the EC2 operations that change the rules of a security group, for that group |
| `aws:RequestTag/<key>` | no native operation yet |

Multiple operators and keys are ANDed; values for one key are alternatives. Values
are case-sensitive; key names are case-insensitive. `StringLike` supports `*` and
`?`; `StringEquals` is literal. `ArnEquals` and `ArnLike` are the same: they compare
the six parts of an ARN one by one, and each part can contain wildcards. A value
without six parts is refused, because it could never match. Unknown
operators and keys, null values, duplicate clauses and unsupported variables are
rejected. This is not complete AWS IAM condition support.

## What an unknown key means

A provider passes the keys that it knows, and names those that the request does
not have. Every other key is unknown to it. Each statement is decided by itself:

- A statement whose action, resource or known keys do not fit does not apply,
  whatever else it contains.
- An `Allow` that an unknown key decides grants nothing.
- A `Deny` that an unknown key decides is `explicitDeny`.
- An absent key does not match, as in AWS.

So an allowed request is allowed for every value of what is unknown, and one
conditional statement does not switch the others of its policy off. An Allow in a
resource policy or a KMS grant can override `implicitDeny`, so such a Deny must
not be reported as one. `boundaryDeny` says that the permissions boundary of the
role does not allow the action: only a resource policy for everyone (`*`) can
still allow it, not one that names the role, and not a KMS grant. A variable that cannot be evaluated matches any text in a
Deny and nothing in an Allow.

Providers must read resource tags from their own persisted state and user/session
identity from authenticated session state, in the same authorization snapshot as
the operation. Request headers, body fields and guest claims are not trusted
context, except where the key is about the request itself, such as the boundary in
`CreateRole`. `Evaluate` knows no key. A non-nil context in `EvaluateWithContext`
is complete: keys that are not in it are absent.
Parsing a condition does not establish that every API supplies its context.

`${aws:userid}` is the only supported variable in resource and condition values.
It requires an available, nonempty user identity and is substituted as literal
data, never as injected wildcard syntax. Variables are not accepted in Action.
An unresolved variable never grants access. Explicit matching Deny still wins.
The evaluator's context map is a caller contract, not an authentication mechanism.

Official behavior references:
- https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_elements_condition_operators.html
- https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_policies_variables.html
- https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsidentityandaccessmanagementiam.html

Focused tests cover absent keys, exact and wildcard values, AND/OR combinations,
explicit deny, template-style session correlation, unresolved variables, null and
duplicate restrictions. Provider integration and end-to-end participant access
must be tested separately; evaluator tests are not a Battle acceptance result.
