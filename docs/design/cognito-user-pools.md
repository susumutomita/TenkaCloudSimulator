# Local Cognito user pools

The default AWS Cognito surface supports pool and directory management, a public
password app client, administrator-confirmed registration and revocable sessions.
Each team owns its SQLite directory and signing keys. The management operations
require verified local SigV4 credentials signed for `cognito-idp` in one configured region.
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
pool rows, not continuations. Deleting a pool also deletes its groups, users and memberships in the same SQLite transaction.

Other fields and operations are explicit errors, including active deletion
protection, group IAM roles, managed login, MFA, triggers and CloudFormation resources.
Use signed SDK requests for pool and directory management. The [participant Console and Scalar reference](#application-user-console-and-api-reference) provide the application session operations.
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
optional field stays absent in the response. Administrator-owned memberships are described below. Group IAM role assignment remains unsupported.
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

## Administrator-created users and group membership

Each operation uses signed Cognito JSON 1.1 and checks its own IAM action on the exact parent pool ARN. Each team stores its own directory. Users have a service-generated UUID `sub`, an immutable username, creation time, enabled flag and `FORCE_CHANGE_PASSWORD` status. Administrative lookups accept a native username or its `sub`. Deleting and recreating a username produces a new subject. The pool retains its issued subject IDs until the pool is deleted, so a retired ID cannot later select a different user as a literal username. Other UUID-shaped usernames are accepted.

| Operation | Local contract |
| --- | --- |
| [AdminCreateUser](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_AdminCreateUser.html) | Requires `UserPoolId`, `Username` and `MessageAction=SUPPRESS`. Accepts an optional temporary password. The returned `User.Attributes` contains the generated `sub`. A nonempty supplied attribute list, resend, delivery settings and trigger metadata are unsupported. |
| [AdminGetUser](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_AdminGetUser.html) | Returns the saved user with `UserAttributes`, status, enabled flag and timestamps. |
| [AdminDeleteUser](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_AdminDeleteUser.html) | Removes that subject and all its memberships. |
| [AdminAddUserToGroup](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_AdminAddUserToGroup.html) | Requires an existing group and user in this pool. An existing membership succeeds without changing the row. A user may belong to 100 groups. The local 101st distinct addition returns HTTP 400 `InvalidParameterException`. |
| [AdminRemoveUserFromGroup](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_AdminRemoveUserFromGroup.html) | Removes a membership. A repeated removal succeeds while both endpoints still exist. |
| [AdminListGroupsForUser](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_AdminListGroupsForUser.html) | Returns full current group records for the selected subject, sorted by group name. |
| [ListUsersInGroup](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_ListUsersInGroup.html) | Returns full current users with `Attributes`, sorted by username. Removing a group removes its memberships while retaining its users. |

Names use the same 1–128-character rules as group names. A supplied temporary password must contain 8–256 characters, including an ASCII uppercase letter, lowercase letter, digit and punctuation character, without whitespace. If the password is omitted, the simulator generates one. Creation stores an individual random salt and a PBKDF2-SHA256 verifier. The management profile delivers no message or password. Invited accounts require a password-change challenge, which this implementation does not serve. The public registration flow below creates a separate kind of account. AdminCreateUser accepts up to 32 KiB of signed JSON.

Both membership lists accept `Limit=0..60`, defaulting to 60. Zero returns an empty list after authorization and resource lookup. An opaque continuation binds the current caller, process, scope, operation, page size and physical user or group. A new process or a same-name replacement requires a fresh first page. A missing user returns `UserNotFoundException`. A missing pool or group returns `ResourceNotFoundException`. A duplicate username returns `UsernameExistsException`. User and membership deletes return empty HTTP 200 on success.

## Password registration, sign-in and revocation

A signed administrator creates a public app client in an existing pool with
`CreateUserPoolClient`. Provide `ClientName` and both `ALLOW_USER_PASSWORD_AUTH`
and `ALLOW_REFRESH_TOKEN_AUTH` in `ExplicitAuthFlows`. The local profile accepts an
ASCII client name of 1–128 characters, optional `GenerateSecret=false`,
`EnableTokenRevocation=true`, and `PreventUserExistenceErrors` set to `ENABLED` or
the default `LEGACY`. `DescribeUserPoolClient`, `DeleteUserPoolClient` and
`AdminConfirmSignUp` each require their own IAM action on the same pool ARN.
Deleting a password client removes its refresh families. A federation-only client
ID returns `UnknownOperationException` for this delete operation. [CreateUserPoolClient](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_CreateUserPoolClient.html) · [DescribeUserPoolClient](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_DescribeUserPoolClient.html) · [DeleteUserPoolClient](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_DeleteUserPoolClient.html)

SignUp, InitiateAuth, GetUser and RevokeToken use unsigned JSON 1.1 requests within the local team's session at its numeric loopback listener. AdminConfirmSignUp requires the administrator's signed request on the same user pool.

| Operation | Request and observable state |
| --- | --- |
| [SignUp](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_SignUp.html) | Supply the app client ID, username and password. The password follows the directory complexity rules above. Returns the persistent subject and `UserConfirmed=false`. Delivery, custom attributes and confirmation codes are unavailable. |
| [AdminConfirmSignUp](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_AdminConfirmSignUp.html) | A signed administrator confirms the existing self-registered subject. `AdminGetUser` then reports `CONFIRMED`. |
| [InitiateAuth](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_InitiateAuth.html) | `USER_PASSWORD_AUTH` verifies the confirmed user's saved password and returns access, ID and refresh tokens. `REFRESH_TOKEN_AUTH` uses the original refresh token to issue new access and ID tokens in the same family. |
| [GetUser](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_GetUser.html) | Verifies the access token and checks its current family, app client and subject. Returns the saved username and subject. |
| [RevokeToken](https://docs.aws.amazon.com/cognito-user-identity-pools/latest/APIReference/API_RevokeToken.html) | The matching client ID and opaque refresh token revoke the original and refreshed access tokens from that login. A second independent login remains valid. |

The one-hour access and ID tokens use separate pool-owned RSA signing keys.
Verify each RS256 signature using the public keys served at the trusted local
issuer's `/.well-known/jwks.json`. The issuer is the numeric listener origin
followed by `/_simulator/cognito/pools/{UserPoolId}`. Reopening the database on
the same listener preserves the issuer and keys. A different listener changes
the issuer. Access tokens carry `client_id` and `aws.cognito.signin.user.admin`;
ID tokens carry `aud`. Group claims reflect current membership at issuance.
SQLite retains a digest of each refresh token and its original 30-day expiry.
An access token issued just before the refresh deadline retains its own one-hour lifetime, subject to explicit revocation and its client and subject remaining active. An unknown client or mismatched refresh secret returns HTTP 400 `UnauthorizedException` on revocation. A supplied ID or access JWT returns `UnsupportedTokenTypeException`. Offline signature verification alone cannot establish current online revocation.
[Verifying JWTs](https://docs.aws.amazon.com/cognito/latest/developerguide/amazon-cognito-user-pools-using-tokens-verifying-a-jwt.html) · [Token revocation](https://docs.aws.amazon.com/cognito/latest/developerguide/token-revocation.html)

### Application user Console and API reference

In an authenticated simulator on numeric loopback, open **Amazon Cognito** from Console Home. Enter the public app client ID supplied by the pool administrator, a username and a password. The client ID selects its pool and region. **Sign up** returns the pending user's subject. A pool administrator confirms that username with the signed `AdminConfirmSignUp` operation. **Sign in to application** then calls `InitiateAuth` followed by `GetUser` and displays the verified username and subject.

**Refresh session** uses the original refresh token and checks the new access token with `GetUser`. **Revoke session** submits the current family's refresh token and verifies that Cognito refuses its former access token. **Discard local credentials** clears the form's retained credentials. Closing the view or switching Console scope also clears them. Each manual action checks the advertised participant capability and the authenticated simulator identity before it sends application credentials. The simulator team session continues to govern access to the simulator itself.

The panel links to `/_simulator/docs/cognito-password.html`. The reference sends the same four unsigned AWS JSON 1.1 operations through the authenticated simulator session. Choose a matching target and example. Enter the client, username and one-use password in the fields above Scalar. Each Send replaces the displayed placeholders in the native request. The reference displays token type and lifetime from a successful authentication and keeps the access and refresh values in page memory for explicit subsequent Sends. Changing the selection or leaving the page discards that state. A transport failure can leave a write outcome unknown. Check the existing subject or contact the pool administrator before starting again.
