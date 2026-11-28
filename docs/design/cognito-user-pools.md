# Bounded local Cognito user-pool metadata

Scope for [#253](https://github.com/susumutomita/TenkaCloudSimulator/issues/253):
the default AWS Cognito pool and group operations below. The default
surface creates no identity, credential, session, signing key, app client,
or login endpoint. It contacts no external service.

The ordinary local simulator binary accepts only its already verified local
SigV4 credentials, signed for `cognito-idp` in one configured simulator region.
Use a numeric loopback endpoint and POST AWS JSON 1.1 to `/` with target
`AWSCognitoIdentityProviderService.<operation>`. A cookie, an unsigned local
header token, dummy signing header, or upstream issuer JWT is not a Cognito
management credential. The simulator selects its own account, and the
verified signing region scopes all storage. Request fields cannot select
another owner, account or region. The pinned botocore 1.41.6 service model
and its real requests use `application/x-amz-json-1.1`. Older API reference
samples showing JSON 1.0 do not describe this local protocol profile.

| Native action | Bounded input | Local policy resource |
| --- | --- | --- |
| [CreateUserPool](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_CreateUserPool.html) | `PoolName`, optional `DeletionProtection=INACTIVE` | `*` |
| [DescribeUserPool](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_DescribeUserPool.html) | `UserPoolId` | exact regional user-pool ARN |
| [ListUserPools](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_ListUserPools.html) | `MaxResults` 1–60, optional `NextToken` | `*` on every page |
| [DeleteUserPool](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_DeleteUserPool.html) | `UserPoolId`; empty HTTP 200 response on success | exact regional user-pool ARN |

The action prefix and resource type follow the
[AWS Cognito IAM reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_cognito-idp.html).
This limited slice stores the local pool ID, friendly name, and creation time
in the team's SQLite database. Create and describe return the name, ID,
ARN, dates, and inactive deletion protection. List returns summaries, not
authentication settings. Storage is capped at 100 pools per configured
account/region. Names are 1–128 ASCII wire characters (blank names are not
accepted). Requests for the four pool operations are capped at 4 KiB.

ListUserPools uses an opaque signed keyset continuation. It is tied to the current
server process, scope, authenticated and exercise identities, and page size.
Continuations are not a snapshot of concurrent changes. Restart preserves
pool rows, not continuations. Deleting a pool also deletes its groups in the same SQLite transaction.

Other fields and operations are explicit errors, including active deletion
protection, app clients, users, group membership, group IAM roles, metadata/IdP configuration, OAuth/SAML,
token issuance, managed login, MFA, triggers and CloudFormation resources.
There is no browser, console, Scalar, or ProtoShip compatibility claim.
The explicit local management opt-in is documented separately in
[bounded federation configuration](cognito-federation-configuration.md);
it does not enable a login flow.


## Pool groups

| Operation | Accepted request and response |
| --- | --- |
| [CreateGroup](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_CreateGroup.html) | An existing `UserPoolId`, `GroupName`, optional `Description` and optional `Precedence`. Returns the saved group with creation and modification dates. |
| [GetGroup](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_GetGroup.html) | Pool ID and group name. Returns the selected group. |
| [UpdateGroup](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_UpdateGroup.html) | Pool ID and group name, optional description and precedence. Omitted fields and the original creation time are preserved. |
| [ListGroups](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_ListGroups.html) | Pool ID, optional `Limit` and `NextToken`. Returns `Groups` in SQLite binary name order, with a continuation if a positive-size page has more entries. |
| [DeleteGroup](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_DeleteGroup.html) | Pool ID and group name. Removes that group, returning an empty HTTP 200 response. |

Each action, including listing, requires its own permission on the exact parent pool ARN.
The limit is 10,000 groups per pool. Names accept 1–128 Unicode letters, combining marks,
symbols, numbers or punctuation. A description can be empty or up to 2,048 characters,
and precedence can be zero or another nonnegative signed 32-bit integer. CreateGroup and UpdateGroup accept up to 32 KiB of signed JSON so escaped Unicode values fit. Other group requests accept up to 4 KiB. A missing
optional field stays absent in the response. Groups have no membership or role assignment in this profile.
[Service authorization](https://docs.aws.amazon.com/service-authorization/latest/reference/list_cognito-idp.html) · [Service quotas](https://docs.aws.amazon.com/cognito/latest/developerguide/quotas.html)

ListGroups accepts limits from zero to 60. The local default is 60. Zero returns an
empty list without a continuation after checking the current policy and parent. A
positive-size continuation is tied to the process, caller, pool and page size.
Later changes can affect subsequent pages. Restart preserves groups and invalidates
continuations. Group creation refuses duplicates with `GroupExistsException`.
An absent pool or group returns `ResourceNotFoundException`, an unsupported field
(including `RoleArn`) returns `InvalidParameterException`, and creating a new group
in a full pool returns `LimitExceededException`. These errors are HTTP 400.
The signed caller's policy can refuse an operation with HTTP 403 `AccessDeniedException`.
