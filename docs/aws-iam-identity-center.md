# AWS IAM Identity Center

The simulator serves 23 operations of the IAM Identity Center administration API (`sso-admin`, JSON 1.1, target prefix `SWBExternalService`, signing name `sso`) from the pinned botocore 1.41.6 model: one instance, its permission sets, account assignments in the simulator account, the status of assignment requests, and tags. Each team runs its own process, SQLite database and token authority. Every other operation of the model answers HTTP 501 `UnknownOperationException`.

## What an assignment is here

An account assignment is recorded state only. No identity store, user, group, AWS access portal, sign-in, SAML provider or IAM role exists, so an assignment gives nobody access to anything, and `IdentityStoreId` is never returned.

The simulator serves no SSO token. It has no `sso-oidc` service (RegisterClient, StartDeviceAuthorization, CreateToken) and no portal `sso` service (GetRoleCredentials, ListAccounts, ListAccountRoles, Logout). A request to either is not recognized as IAM Identity Center and returns no token or credential, so `aws sso login` and `aws configure sso` cannot complete. Checked by hand against the built binary with boto3: `sso-oidc` RegisterClient was answered with HTTP 405 and `sso` ListAccounts with HTTP 501, both by the simulator's default S3-compatible handler; no test pins those two answers. Local callers keep using the simulator's own access tokens. The repository's `local-sso` Cognito and Entra sample is a separate feature and has nothing to do with this service.

## Stated deviation: the instance

On AWS, `CreateInstance` creates an account instance, and the user guide page "Account instances of IAM Identity Center" says: "Account instances do not support permission sets and therefore do not support access to AWS accounts." Permission sets and account assignments belong to an organization instance, which has no creation operation in this API. The simulator has one account and no organization instance, so its instance, created with `CreateInstance`, carries permission sets and account assignments. This lets the administration workflow run locally; it is not how an AWS account instance behaves. `ListAccountAssignmentsForPrincipal`, which the API reference says "is not valid for account instances", is served under the same deviation.

`CreateInstance` documents "one instance per account and across all AWS Regions". A second `CreateInstance` in any Region is refused with `ServiceQuotaExceededException` while an instance exists (the reference states the refusal, not its code). The instance is visible only in the Region it was created in. A database written by the previous release may hold one instance per Region; those keep working, and no further instance can be created until none is left.

## Operations

| Operation | IAM resources checked, in order | Behaviour |
| --- | --- | --- |
| [CreateAccountAssignment](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_CreateAccountAssignment.html) | account, instance, permission set | Stores the assignment and a creation request. Required: InstanceArn, TargetId, TargetType (`AWS_ACCOUNT`), PermissionSetArn, PrincipalType (`USER` or `GROUP`), PrincipalId. |
| [DeleteAccountAssignment](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_DeleteAccountAssignment.html) | account, instance, permission set | Marks the assignment for removal and stores a deletion request. Same members. |
| [DescribeAccountAssignmentCreationStatus](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_DescribeAccountAssignmentCreationStatus.html), [DescribeAccountAssignmentDeletionStatus](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_DescribeAccountAssignmentDeletionStatus.html) | instance | One request of that kind by its RequestId. |
| [ListAccountAssignmentCreationStatus](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_ListAccountAssignmentCreationStatus.html), [ListAccountAssignmentDeletionStatus](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_ListAccountAssignmentDeletionStatus.html) | instance | Requests of that kind in creation order; `Filter.Status` selects IN_PROGRESS or SUCCEEDED, and FAILED selects nothing. |
| [ListAccountAssignments](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_ListAccountAssignments.html) | account, instance, permission set | Assignments of one permission set in the account. |
| [ListAccountAssignmentsForPrincipal](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_ListAccountAssignmentsForPrincipal.html) | instance | Assignments of one principal; `Filter.AccountId` keeps that account's. |
| [ListAccountsForProvisionedPermissionSet](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_ListAccountsForProvisionedPermissionSet.html) | instance, permission set | The simulator account when the permission set has a listed assignment, otherwise nothing. |
| [ListPermissionSetsProvisionedToAccount](https://docs.aws.amazon.com/singlesignon/latest/APIReference/API_ListPermissionSetsProvisionedToAccount.html) | account, instance | Each permission set with a listed assignment, once. |
| CreateInstance, DescribeInstance, ListInstances, UpdateInstance, DeleteInstance | instance (`*` for ListInstances) | One ACTIVE instance. UpdateInstance changes Name. DeleteInstance deletes its permission sets, assignments and request records in one transaction. |
| CreatePermissionSet, DescribePermissionSet, UpdatePermissionSet, DeletePermissionSet | instance, permission set | Name, Description, SessionDuration (PT1H to PT12H, default PT1H) and RelayState. |
| ListPermissionSets | instance | Permission set ARNs. |
| TagResource, UntagResource, ListTagsForResource | the tagged instance or permission set | Tags; `InstanceArn` and `NextToken` are refused. |

Authorization uses the action named like the operation (`sso:CreateAccountAssignment`) on the resource types the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/sso/sso.json) lists for that action: `arn:aws:sso:::account/<AccountId>`, the instance ARN and the permission set ARN. Every listed resource must be allowed; the first one that is not allowed refuses the request. The ARNs come from the request, and they are evaluated before any row is read, so a refused caller cannot learn whether an instance, permission set, assignment or request exists. `CreateInstance` and `CreatePermissionSet` with `Tags` also need `sso:TagResource` on the new resource, as the reference lists for those operations.

The reference's operation list also names further "authorized actions" for some operations, for example `sso:AssociateProfile`, `sso:CreateProfile` and `sso:CreateTrust` for CreateAccountAssignment, `sso:DeleteProfile` for DeleteAccountAssignment and `sso:StartSSO` for DeleteInstance. It does not say when the service evaluates them, and none of them has a resource type. The simulator evaluates only the action named like the operation, plus `sso:TagResource` as above. This was not verified against AWS.

## Request lifecycle

`CreateAccountAssignment` and `DeleteAccountAssignment` answer with `Status` IN_PROGRESS and a `RequestId`. The request is IN_PROGRESS for a fixed 2 seconds of the engine clock and SUCCEEDED afterwards. AWS documents no duration; 2 seconds is the simulator's choice. Nothing runs in the background: each read derives the status from the stored times.

- A new assignment is listed by no operation until its creation request has succeeded.
- An assignment that is being deleted stays listed until its deletion request has succeeded, and can then be created again.
- FAILED never occurs and `FailureReason` is never returned, because every check happens before the request is accepted.
- `CreatedDate` is epoch seconds with milliseconds on the wire.

## Refusals

All refusals answer HTTP 400 and change nothing. The API reference lists HTTP 400 for every modeled client error of this service, including `AccessDeniedException`; the served API reference and the wire agree on that.

| Condition | Code | Source |
| --- | --- | --- |
| The `TargetId` member (CreateAccountAssignment, DeleteAccountAssignment) or the `AccountId` member (ListAccountAssignments, ListPermissionSetsProvisionedToAccount) is not the simulator account | ValidationException | Simulator rule: it holds one account. Accounts of the simulated AWS Organizations service are not accepted as targets. What AWS answers for an account outside the organization was not verified. `Filter.AccountId` of ListAccountAssignmentsForPrincipal is not refused: another account selects nothing, and the answer is HTTP 200 with an empty list. |
| Instance, permission set or request not found; permission set of another instance; instance of another Region | ResourceNotFoundException | Modeled error. |
| Creating an assignment that exists, or one whose creation or deletion is in progress; deleting one whose creation or deletion is in progress | ConflictException | The code is the simulator's choice. The reference describes ConflictException as a conflict with a previous write that has not propagated; it does not say what a repeated CreateAccountAssignment returns. |
| Deleting an assignment that does not exist | ResourceNotFoundException | Simulator's choice; not stated in the reference. |
| 16th creation request while 15 are IN_PROGRESS in the instance | ThrottlingException | The limit is documented: "The CreateAccountAssignment write API has a limit of 15 outstanding asynchronous calls" (user guide, "Quotas and limits in IAM Identity Center", IAM Identity Center throttle limits). The page does not name the error; ThrottlingException is the simulator's choice. |
| More than 1,000 assignments in the instance | ServiceQuotaExceededException | Simulator limit. AWS documents no assignment quota. |
| DeletePermissionSet while the permission set has an assignment, including one being created or deleted | ConflictException | Simulator's choice of code; the reference does not state this case. |
| `ProvisioningStatus` on the two provisioned-list operations | ValidationException | The simulator creates no IAM role and records no provisioned version, so it cannot tell LATEST_PERMISSION_SET_PROVISIONED from LATEST_PERMISSION_SET_NOT_PROVISIONED. |
| NextToken not returned by the same operation for the same parameters (instance, permission set, account, principal type and identifier, `Filter`) | ValidationException | |

## Limits

- `PrincipalId` must match the official pattern. It is compared exactly as sent and is not checked against any user or group, because no identity store exists.
- Lists return creation order. `MaxResults` is 1 to 100 as modeled; without it a page holds 100, which is the simulator's choice.
- A request's status can be read for 24 hours of the engine clock after the request, and only while it is among the newest 1,000 requests of its instance (creations and deletions counted together). Both bounds are the simulator's choice; AWS documents no retention. Older records answer `ResourceNotFoundException`, are left out of the lists, and are removed by the next assignment write. Assignments are not affected.
- Tag keys and values are checked against the pinned model's TagKey and TagValue patterns and lengths only. That pattern has no rule against the `aws:` prefix, so `TagResource` accepts a key such as `aws:x`; whether AWS refuses it for this service was not verified.
- 100 permission sets per instance is the catalog's limit. The documented AWS quotas ("Quotas and limits in IAM Identity Center", AWS account quotas) are 3,500 permission sets in IAM Identity Center and 500 provisioned permission sets per AWS account, so the second can never be reached here.
- "Provisioned" means only that a listed assignment exists. `ProvisionPermissionSet`, `DescribePermissionSetProvisioningStatus` and `ListPermissionSetProvisioningStatus` answer 501, as do inline, AWS managed and customer managed policies, permissions boundaries, applications and their assignments, trusted token issuers and access control attributes.
- Dependencies: none is required. Optional and not connected: AWS Organizations accounts as targets, IAM roles in the target account, and an identity store for principals.

## Console, evidence and model

Open **AWS service catalog**, select **AWS IAM Identity Center**. Instances and permission sets use the generic catalog forms. The **Account assignments** panel lists the assignments of the selected permission set page by page, creates and deletes assignments, and lists the creation and deletion requests; it calls the same API as the SDK.

- Go tests: `internal/aws/catalog/identitycenter_assignments_test.go`.
- SDK fixture, run by `make e2e`: `test/e2e/catalog_fixtures/sso-admin.json`.
- boto3 script, run by hand and by no CI step: `python3 -B test/e2e/identitycenter_assignments.py`.
- Console unit test: `tools/console/test/identitycenter-assignments.test.mjs`.
- Finite model: `formal/IdentityCenterAssignments.tla`. It is a bounded model of the lifecycle rules, not a proof of the Go code.
