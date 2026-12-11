# AWS Firewall Manager

The simulator serves the AWS Firewall Manager default administrator account, Shield Advanced policies over the load balancers and CloudFront distributions that exist in the simulator, and their compliance, for the local account `000000000000`. State is kept in the team's SQLite database and survives a restart. Twenty-four of the 42 operations of the pinned model (`fms` 2018-01-01, botocore 1.41.6) are bound; the other 18 answer `UnknownOperationException` with HTTP 501. Nothing leaves the process: no AWS WAF web ACL, security group, network firewall or DNS firewall is created, no AWS Config recorder is read, and no member account is touched. The Firewall Manager Scalar reference is at `/_simulator/docs/catalog.html?api=fms`.

| Data | Operations | Local state |
| --- | --- | --- |
| Default administrator | [AssociateAdminAccount](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_AssociateAdminAccount.html), [GetAdminAccount](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_GetAdminAccount.html), [DisassociateAdminAccount](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_DisassociateAdminAccount.html) | One association for the account, the same in every Region. |
| Policies | [PutPolicy](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_PutPolicy.html), [GetPolicy](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_GetPolicy.html), [ListPolicies](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_ListPolicies.html), [DeletePolicy](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_DeletePolicy.html) | `SHIELD_ADVANCED` policies per Region, at most 50. |
| Compliance | [ListComplianceStatus](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_ListComplianceStatus.html), [GetComplianceDetail](https://docs.aws.amazon.com/fms/2018-01-01/APIReference/API_GetComplianceDetail.html) | Nothing stored: evaluated on every read. |
| Lists and resource sets | PutAppsList, GetAppsList, ListAppsLists, DeleteAppsList, PutProtocolsList, GetProtocolsList, ListProtocolsLists, DeleteProtocolsList, PutResourceSet, GetResourceSet, ListResourceSets, DeleteResourceSet | Configuration metadata that no policy uses. |
| Tags | TagResource, UntagResource, ListTagsForResource | Policy, list and resource set ARNs, up to 50 tags per resource (a simulator limit). |

## Prerequisites

Firewall Manager needs an organization and an administrator, and a Shield Advanced policy needs a subscription. In the simulator these are the local services:

1. Create the organization with [AWS Organizations](aws-organizations.md) (`CreateOrganization`). The local account `000000000000` is its management account.
2. Call `AssociateAdminAccount` with `AdminAccount` `000000000000`.
3. Call `CreateSubscription` of [AWS Shield](aws-shield.md).

AWS also requires AWS Config to record the protected resources ("Viewing compliance information for an AWS Firewall Manager policy" in the AWS WAF Developer Guide). The simulator reads its own stores directly and neither needs nor consults AWS Config.

## Default administrator

`AssociateAdminAccount` succeeds only while a local organization exists and only for its management account `000000000000`, the one account every local caller acts as. Without an organization it answers `InvalidOperationException`. An account ID that is an active member of the local organization answers `InvalidOperationException`, because no simulator caller is in a member account and such an administrator could never manage a policy or revoke itself. Any other account ID answers `InvalidInputException`. Associating the account that is already the administrator answers `InvalidOperationException`, the example the API reference gives for that exception. `GetAdminAccount` returns the account with `RoleStatus` `READY` immediately; the asynchronous `CREATING` and deletion states of AWS are never returned. Without an administrator `GetAdminAccount` and `DisassociateAdminAccount` answer `ResourceNotFoundException`.

`DisassociateAdminAccount` deletes every Firewall Manager policy of the account in all Regions, as "Changing the default Firewall Manager administrator account" documents ("all Firewall Manager policies created by that account are deleted"). Shield Advanced protections, lists and resource sets stay.

The association records the organization it was made in. After that organization is deleted, the association is not in force: `GetAdminAccount` and `DisassociateAdminAccount` answer `ResourceNotFoundException` and policy operations are refused. A later organization does not inherit it; the next `AssociateAdminAccount` replaces it and removes the policies left from the earlier organization.

Not checked against AWS:

- The API reference of `AssociateAdminAccount` says the account "must be a member account of the organization in AWS Organizations whose resources you want to protect". Whether AWS refuses the organization's management account could not be checked. The simulator accepts it because it is the only account with local callers and resources.
- The error AWS returns when an organization is missing, and the error for an account outside the organization.
- The API reference names no Region restriction for these three operations; the simulator serves them in every Region.

## Policies

`PutPolicy` creates a policy when `PolicyId` and `PolicyUpdateToken` are both omitted, and updates one when both are sent. The token must be the `PolicyUpdateToken` of the current version, which `GetPolicy` returns; each successful `PutPolicy` replaces it. An update stores the policy as sent: an optional member that is omitted is removed, not kept. Whatever `GetPolicy` returns is accepted by `PutPolicy`.

Only this policy is served:

| Member | Accepted |
| --- | --- |
| `SecurityServicePolicyData.Type` | `SHIELD_ADVANCED` |
| `SecurityServicePolicyData.ManagedServiceData` | Omitted, or one JSON object with `type` `SHIELD_ADVANCED` and optionally `automaticResponseConfiguration` with `automaticResponseStatus` `IGNORED` (the documented default) and `automaticResponseAction` `BLOCK` or `COUNT`, `overrideCustomerWebaclClassic` false and `optimizeUnassociatedWebACL` false. Each member appears once: a JSON parser keeps the last of two equal names, so an object such as `{"optimizeUnassociatedWebACL":true,"optimizeUnassociatedWebACL":false}` would be judged by one value and stored with both. The string is stored and returned as sent. It must not contain a line break, which the model's pattern excludes; the sequences `\n` and `\r`, which the pattern also excludes, cannot occur in an object accepted here. |
| `ResourceType` | `AWS::ElasticLoadBalancingV2::LoadBalancer`: the Application Load Balancers of the Region. `AWS::CloudFront::Distribution`: every distribution, in `us-east-1` only (the Global Region of "Setting up AWS Firewall Manager AWS Shield Advanced policies"). |
| `IncludeMap`, `ExcludeMap` | `ACCOUNT` keys with 12-digit account IDs, at most 200 per map (the quota "Explicitly included or excluded accounts per policy per Region"). An `IncludeMap` that names accounts decides alone, as documented; otherwise every account is in scope except those of the `ExcludeMap`. |
| `ExcludeResourceTags`, `ResourceTagLogicalOperator` | Stored and returned; without resource tags they change nothing. `ResourceTagLogicalOperator` is `AND` when omitted, the documented default. |
| `RemediationEnabled` | See the next section. |
| `PolicyStatus` | `ACTIVE`, which is what every policy returns. |
| `TagList` | Tags added to the policy, on create and on update. Keys that start with `aws:` are accepted here and by `TagResource`; the Firewall Manager API reference pages `Tag`, `TagResource` and `PutPolicy` do not mention the prefix, and whether AWS refuses it was not checked. |

Refused with `InvalidInputException`, before anything is read or stored: every other policy type and resource type (including the Shield Advanced types without a local store, `AWS::ElasticLoadBalancing::LoadBalancer` and `AWS::EC2::EIP`), a non-empty `ResourceTypeList`, `ResourceTags` or `ResourceSetIds`, `PolicyOption`, `ORG_UNIT` scope keys, `DeleteUnusedFMManagedResources` true (which the API reference says is not available for Shield Advanced policies), `PolicyStatus` `OUT_OF_ADMIN_SCOPE`, `automaticResponseStatus` `ENABLED` or `DISABLED`, either web ACL option true, a `ManagedServiceData` object that names a member twice, and a `PolicyId` without `PolicyUpdateToken` or the reverse.

A `SecurityServicePolicyData.Type` outside the model's list of types also answers `InvalidInputException`, where `PutPolicy` models `InvalidTypeException`. This is a difference from AWS: the simulator checks every input against the model's enums before the service code runs, and that shared check answers `InvalidInputException` for this service.

Other answers:

| Condition | Error |
| --- | --- |
| No default administrator in force | `InvalidOperationException` (`ListComplianceStatus`, which does not model it, answers `ResourceNotFoundException`) |
| No Shield Advanced subscription in force (`PutPolicy` only) | `InvalidOperationException` |
| `PolicyUpdateToken` is not the current one | `InvalidInputException` |
| The policy does not exist in the Region | `ResourceNotFoundException` |
| A 51st policy in a Region ("Firewall Manager policies per organization per Region: 50") or more than 200 accounts in a scope map | `LimitExceededException` |
| More than 50 tags on a policy | `LimitExceededException` |
| `ListPolicies` with an unknown `NextToken` or a `MaxResults` outside 1 to 100 | `ValidationException`, because the operation models no `InvalidInputException` |

The error codes AWS uses for a caller that is not an administrator, for a missing subscription and for a stale token were not checked: the API reference lists the exceptions of each operation without these conditions, and no Firewall Manager examples were found in the AWS SDK code examples library (the page `fms_code_examples.html` does not exist and redirects to the library index, which does not name the service). Policy names need not be unique; whether AWS requires that was not checked either. `ListPolicies` returns up to `MaxResults` policies in creation order, or 100 when it is omitted (a simulator choice: the API reference states no default), with a `NextToken` bound to the operation and Region. All modeled exceptions answer HTTP 400 and `AccessDeniedException` HTTP 403, as the API reference and its Common Error Types page list them.

`DeletePolicy` removes the policy and its tags. `DeleteAllPolicyResources` is accepted with either value and changes nothing more: the API reference describes its cleanup for Shield Advanced policies as removing web ACLs, and the simulator never creates one. The Shield Advanced protections stay.

## Applying a policy

With `RemediationEnabled` true and the account in scope, `PutPolicy` creates a Shield Advanced protection for each local resource of the policy's type that has none. This happens in the same transaction that stores the policy, so a failure leaves neither. The protections are ordinary rows of the local AWS Shield service: `ListProtections`, `DescribeProtection` and `DeleteProtection` serve them. They are named `FMManagedShieldProtection-<PolicyId>`; that name is a simulator choice.

Differences from AWS, all of them limits of this implementation:

- Remediation runs only inside `PutPolicy`. AWS applies a policy to new resources automatically. Here a resource created later is reported as noncompliant until `PutPolicy` is called again.
- No AWS WAF web ACL is created or associated. "Using AWS Shield Advanced policies in Firewall Manager" documents that AWS associates an empty web ACL with each in-scope resource that has none; the local AWS WAF service cannot be associated with a load balancer or a distribution.
- At most 1,000 resources per type are protected, the Shield Advanced quota the local Shield service enforces. Resources beyond it stay noncompliant.
- AWS subscribes member accounts to Shield Advanced. The simulator has one account and requires its subscription to exist.

## Compliance

`ListComplianceStatus` and `GetComplianceDetail` evaluate the policy when they are called, at the engine clock:

- The resources are those in the simulator's Elastic Load Balancing store for the Region, or in its CloudFront store.
- A resource is compliant when a Shield Advanced protection names its ARN and the subscription is in force.
- While no subscription is in force (never created, or ended with `AutoRenew` DISABLED), every in-scope resource is a violator and `IssueInfoMap` carries `AWSSHIELD_ADVANCED`.

Only the account `000000000000` holds resources, so it is the only account ever reported. `ListComplianceStatus` returns one entry for it while it is in the scope of the policy and an empty list otherwise; it never returns a `NextToken` and refuses one that is sent with `ValidationException`. `GetComplianceDetail` answers `ResourceNotFoundException` for any other `MemberAccount` and while the account is out of scope. `EvaluationResults` holds one result with `ViolatorCount`; `Violators` holds at most 100 entries with `ViolationReason` `RESOURCE_MISSING_SHIELD_PROTECTION`, and `EvaluationLimitExceeded` is true beyond 100, as the model documents. `LastUpdated` is the time of the read. `ExpiredAt` and violator `Metadata` are never returned. `ResourceId` is the resource ARN; the form AWS uses was not checked.

## Lists and resource sets

Applications lists, protocols lists and resource sets are stored and returned but no policy uses them. The Put operations only create: `ListId`, `Id`, update tokens, previous list versions and `ResourceSetStatus` are refused, so delete and recreate a resource to change it. Managed default lists are not served. The documented quotas apply: 10 custom application lists and 10 custom protocol lists per account, 20 resource sets, 50 applications per list and 5 protocols per list, each per Region ("AWS Firewall Manager endpoints and quotas"); one more answers `LimitExceededException`.

## IAM

Every operation is authorized before any state is read, and a refused call changes nothing. The actions and resources follow the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsfirewallmanager.html):

| Operation | Action | Resource |
| --- | --- | --- |
| AssociateAdminAccount, DisassociateAdminAccount, GetAdminAccount, ListPolicies | `fms:<Operation>` | `*` |
| PutPolicy | `fms:PutPolicy`, and `fms:TagResource` when `TagList` holds a tag | `arn:aws:fms:<region>:000000000000:policy/<PolicyId>` |
| GetPolicy, DeletePolicy, ListComplianceStatus, GetComplianceDetail | `fms:<Operation>` | the policy ARN |
| PutAppsList, PutProtocolsList, PutResourceSet | `fms:<Operation>`, and `fms:TagResource` when `TagList` holds a tag | the new resource ARN |
| TagResource, UntagResource, ListTagsForResource | `fms:<Operation>` | the ARN sent |

Every local caller acts as account `000000000000`, including an identity that the local AWS Organizations binds to a member account. Condition keys are not evaluated.

## Refused operations

`PutAdminAccount`, `GetAdminScope`, `ListAdminAccountsForOrganization`, `ListAdminsManagingAccount`, `ListMemberAccounts`, `GetViolationDetails`, `GetProtectionStatus`, `PutNotificationChannel`, `GetNotificationChannel`, `DeleteNotificationChannel`, `BatchAssociateResource`, `BatchDisassociateResource`, `ListResourceSetResources`, `ListDiscoveredResources`, `AssociateThirdPartyFirewall`, `DisassociateThirdPartyFirewall`, `GetThirdPartyFirewallAssociationStatus` and `ListThirdPartyFirewallFirewallPolicies` answer `UnknownOperationException` with HTTP 501.

## Rows stored before this implementation

Earlier builds stored only lists and resource sets. Those rows load unchanged. Earlier builds allowed up to 100 of each per Region: rows beyond today's quotas stay readable and deletable, and no new one can be created until the count is below the quota. No administrator or policy is derived from old rows.

## Console

Open **AWS service catalog**, choose **AWS Firewall Manager**. The panel shows the default administrator, lists the policies of the Region through `ListPolicies`, creates a Shield Advanced policy, and shows the compliance and the noncompliant resources of the selected policy. **Apply with remediation** sends the selected policy again with `RemediationEnabled` true.

## Verification

- Go tests in `internal/aws/catalog/fms_*_test.go`, `internal/aws/fms_resources_test.go` and `internal/server/fms_participant_test.go`.
- `test/e2e/catalog_fixtures/fms.json` runs through `test/e2e/aws_catalog_fixtures.py` (part of `make e2e`), in its own pair of processes because it creates the organization and the subscription.
- `test/e2e/fms_shield_policy.py` creates real local load balancers and drives the audit, the remediation, a restart, a participant identity and a second team with boto3. No CI step runs it; it is run by hand against the built binary.
- `formal/FirewallManagerShieldPolicy.tla` is a finite model of the administrator association, policy writes, remediation and the compliance read. It is not a proof of the Go code.
