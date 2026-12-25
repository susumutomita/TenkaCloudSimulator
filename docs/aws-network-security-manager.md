# AWS Network Security Manager

The simulator serves rules, templates, policies, scopes and deployments of AWS Network Security Manager for the local account `000000000000`, with their drafts and versions. A published deployment acts: its policies are merged by priority, and the result becomes the web ACL that the simulator's [AWS WAF](wafv2.md) evaluates for the requests to the REST API stages in its scope. State is in the team's SQLite database and survives a restart. 43 of the 48 operations of the official model (`network-security-manager` 2025-10-30, botocore 1.45.8) are bound; the other 5 answer `UnknownOperationException` with HTTP 501. The API reference is at `/_simulator/docs/catalog.html?api=network-security-manager`. The pinned SDK of `scripts/requirements-test.txt` is older than this service; use `test/e2e/requirements-newer-models.txt`.

## What it does to a request

1. A rule holds one web ACL setting, a template a list of rules, a policy a list of rules and templates with a priority. A scope selects stages. A deployment joins one or two policies with one scope.
2. For every stage, the simulator collects the policies whose published deployments select it. The policy with the **lowest priority number** that sets a value decides that value, setting by setting. AWS documents this strategy for each of the settings below. Within one policy the first rule in the list decides (a simulator choice).
3. When a covering policy has `remediationEnabled`, the stage gets a web ACL with the merged settings. The first such policy in priority order decides what happens to a web ACL that the customer associated.
4. An invocation of the stage meets that web ACL like any other: `DefaultAction` `Block` answers HTTP 403 before the integration runs.

| `existingCustomerWebACLResolution` | A web ACL of the customer on the stage |
| --- | --- |
| `NO_REMEDIATION` | Stays as it is. The synchronization status shows what differs. |
| `RETROFIT` | Stays associated; only the settings that the policies set are changed in it, its rules stay. |
| `OVERRIDE_ASSOCIATION` | The stage gets the web ACL of the service instead. The customer's web ACL is kept, unassociated. |

A stage without a web ACL gets the one of the service in all three cases. The service makes one web ACL for each set of policies, with the name `NetworkSecurityManager-` and an ID (AWS does not document its names). It holds the merged settings and nothing else: a setting that leaves the policies leaves the web ACL, and a rule that somebody adds with `UpdateWebACL` is removed at the next evaluation. It is deleted when no stage uses it, and only web ACLs that the service made are ever deleted.

When the policies of a stage change, its web ACL of the service changes with them. When none of the policies that are left has `remediationEnabled`, the stage loses the web ACL that was made for the former ones. Turning `remediationEnabled` off for all policies of a stage that stay deployed leaves its web ACL as it is, no longer corrected, and so does the deployment of one more policy without it (a simulator choice).

The association that was replaced and the values that were changed in a customer's web ACL are not restored when the deployment ends; whether AWS restores them is not documented.

The evaluation runs in the transaction of every create, publish and delete, for the operations that report synchronization and coverage, and once a second for stages and associations that change later. AWS works asynchronously through AWS Config; the simulator reads its own stores and needs no AWS Config recorder. The rate at which AWS repairs a change is not documented.

## What can be published

Only what the simulator's AWS WAF keeps can be published. Everything else is `ValidationException` when `isPublished` is true (or omitted, which only a create allows), and is accepted in a draft, because a draft has no effect.

| Part | Published |
| --- | --- |
| Rule | `firewallType` `WAF`, `ruleType` `CONFIGURATION`, `configuration` with exactly one of `DefaultAction` (`Allow` or `Block`, without custom responses or headers), `VisibilityConfig` and `Description`, valid for the simulator's AWS WAF. `VisibilityConfig` is recorded in the web ACL only: no metric or sampled request is delivered. |
| Template | `firewallType` `WAF`. |
| Policy | `firewallType` `WAF`, 1 to 100 rules and templates with at most 2 templates, `resourcesCleanUp` true, `wafConfig`. |
| Scope | `AWS::ApiGateway::Stage`, or no resource type, which the deployment reports as a warning. The stages are selected by `includeAll`, or by `explicitArns` of REST API stages in the request's Region under `include` or `exclude`. |

Refused when published: `INSPECTION` rules, all other web ACL settings, `SHIELD_ADVANCED` and `IGW_FIREWALL`, the other resource types, `expression` (the simulator's stages have no tags to match) and `specializedScopeType`. `accountFilter` is refused in drafts too: it is for the administrator of an organization, and the simulator has one account.

A web ACL of the service needs `DefaultAction` and `VisibilityConfig`. The synchronization status has `remediationIssues` when there can't be one; the names of the issue types are the simulator's.

| `issueType` | When | The stage |
| --- | --- | --- |
| `INCOMPLETE_CONFIGURATION` | The merged policies lack `DefaultAction` or `VisibilityConfig`. | Loses the web ACL of the service. One of the customer stays. |
| `WEB_ACL_REFUSED` | AWS WAF refuses a new web ACL, for example at the simulator's limit of 100. | Keeps the web ACL that it has, and is `OUT_OF_SYNC` where that differs. |

## Drafts, versions and references

- `isPublished` false on create or update stores a draft over the published description. `Get` returns the draft with `status` `DRAFT` and `hasPublishedVersion`; an ARN with `:DRAFT` asks for it by name. `isPublished` is required on an update; true publishes the draft with the changes of the request.
- `Create...Snapshot` freezes the published description under `<arn>:<number>`. A reference may name the resource, which follows its published description, or a version, which never changes. The number of a version is not used again. `version` of the resource itself is the number that its next version gets (a simulator choice).
- An update needs the current `updateToken`; another one is a `ConflictException`.
- What a published resource or a version refers to can't be deleted (`ConflictException`). Deleting a resource deletes its versions; an ARN with a number deletes that version. A resource that does not exist is a `ValidationException`, because the delete operations model no `ResourceNotFoundException`.
- Two policies of a Region can't have the same priority, in published descriptions, drafts or versions (`ConflictException`). A policy and its own versions may share one.

## Synchronization and coverage

`ListResourceSynchronizationStatuses` compares each stage of a deployment with the settings of that deployment alone, so a deployment that a policy with a higher priority overrides is `OUT_OF_SYNC` with the expected and the actual value. `ListAggregateResourceSynchronizationStatuses` compares with the merged settings of all deployments. `ListEntityCoverages` lists the stages that a policy covers and `ListProtectedResourceCoverages` the policies that cover a stage, in the order in which they decide. All are computed for the request, so `updatedAt` and `evaluatedAt` are its time.

## IAM

Actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/network-security-manager/network-security-manager.json): the operation on the resource and on every resource that the request refers to; `CreateRule`, `CreateScope`, the lists of resources and `ListProtectedResourceCoverages` on `*`. A create or `Create...Snapshot` that sends `tags` needs `network-security-manager:TagResource` too. The condition keys of the service (`aws:RequestTag`, `aws:TagKeys`, `aws:ResourceTag`, `network-security-manager:ProtectedResourceArn`) have no value here, as in the rest of the catalog. The caller needs no `wafv2` permission for the changes to web ACLs, because AWS makes them with a service-linked role. The simulator creates no such role.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Rules per Region | 200 | [quotas](https://docs.aws.amazon.com/network-security-manager/latest/devguide/quotas.html) |
| Templates, policies, scopes, deployments per Region | 100 each | quotas |
| Versions per resource | 10 | quotas |
| Rules per template | 1 to 50 | official model |
| Policies and scopes per deployment | 1 or 2 policies, 1 scope | official model |
| Tags per resource | 200 | official model |
| Description of a resource with its draft | 64 KiB | simulator |
| Web ACLs | 100 in the simulator | [Regional WAFv2](wafv2.md) |

## Console and checks

The page of the service in the AWS service catalog lists, creates (published, or as a draft) and deletes the five kinds of resources. Two read-only panels under it show the synchronization status of the stages, with what differs and why the service could not correct it, and the versions of a resource. Updates, new versions and coverage need an SDK or the API reference.

`go test ./internal/aws/catalog ./internal/aws -run TestNetworkSecurityManager` covers drafts, versions, references, permissions and the web ACLs of two stages. `test/e2e/network_security_manager.py` sends requests to a stage of the built binary and checks IAM, a second team and a restart, and the fixture `test/e2e/catalog_fixtures/network-security-manager.json` calls every served operation. Both need the newer SDK, which a step of its own installs in the manual full CI run ([CI](ci.md)). `formal/NetworkSecurityManager.tla` is a finite model of which policy decides, not a proof of the implementation.

## Not served or not checked

- `GenerateRuleConfiguration`, `PutAdminAccount`, `GetAdminAccount`, `ListAdminAccounts` and `DeleteAdminAccount` answer HTTP 501. `ListTemplates` with `templateOwner` `AWS` is empty: the AWS managed templates are not copied.
- `enableCrossAccountVisibility` is recorded and has no effect in a single account.
- A stage under a web ACL that a customer associated can't be deleted, as before. A web ACL of the service doesn't keep a stage, its API or its stack from being deleted, not even when it replaced a web ACL association of that stack.
- `ListResourceSynchronizationStatuses` takes the ARN of a deployment, not of one of its versions (`ValidationException`); whether AWS takes one was not checked.
- `RETROFIT` changes the lock token of the customer's web ACL. CloudFormation in the simulator then sees a web ACL of a stack as changed outside the stack.
- The CLI example of the user guide omits `conflictResolution`, which the official model requires; the simulator follows the model.
- Which error AWS gives for a used priority, a missing reference, a used resource or a missing one was not checked against AWS.
