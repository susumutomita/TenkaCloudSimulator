# AWS Systems Manager Incident Manager

The simulator keeps Incident Manager data as control-plane records of the local account `000000000000`. Each team runs its own process, SQLite database and token authority. Thirty-one operations exist in the pinned SDK model (`ssm-incidents`); 26 are served and five return `UnknownOperationException` with HTTP 501. The service is global: its ARNs have no Region, and every simulator Region reads and writes the same records.

**Availability.** The Incident Manager user guide page "AWS Systems Manager Incident Manager availability change" states that AWS stopped accepting new customers on November 7, 2025, that existing customers "will be able to continue using the service as normal in accounts where Incident Manager is already enabled", and that no new features will be added. The page names no end-of-support or shutdown date. The simulator serves the operations as for an account where Incident Manager is already enabled and does not model the new-customer cutoff; whether it should is an open decision for the repository owner.

**Nothing is paged, engaged, posted or run.** A response plan keeps its engagement contact ARNs, its chat channel SNS topic ARNs and its Systems Manager Automation runbook as stored references. `StartIncident` notifies no contact, publishes to no SNS topic, starts no automation, creates no OpsItem and connects no alarm or EventBridge rule. An incident therefore never has `automationExecutions`, and no operation reports an engagement or an automation execution as started.

| Data | Operations | Local state |
| --- | --- | --- |
| Response plan | CreateResponsePlan, GetResponsePlan, ListResponsePlans, UpdateResponsePlan, DeleteResponsePlan | Stored metadata. A plan can be created without a replication set. PagerDuty integrations are refused. `UpdateResponsePlan` changes the display name, chat channel, engagements and actions only and refuses the `incidentTemplate*` members, so the template is fixed when the plan is created. Deleting a missing plan succeeds because the official operation documents no not-found error. |
| Replication set | CreateReplicationSet, GetReplicationSet, ListReplicationSets, UpdateReplicationSet, UpdateDeletionProtection, DeleteReplicationSet | One set per account of one to three simulator Regions, which are the documented quotas. It is `ACTIVE` as soon as it exists. KMS key IDs are recorded and returned, encrypt nothing and are not checked against KMS. `UpdateReplicationSet` adds or removes one Region per request, and a Region can be removed only 24 hours after it was added, measured on the engine clock, as the user guide states. |
| Incident record | StartIncident, GetIncidentRecord, ListIncidentRecords, UpdateIncidentRecord, DeleteIncidentRecord | Built from the response plan's incident template. |
| Timeline event | CreateTimelineEvent, GetTimelineEvent, ListTimelineEvents, UpdateTimelineEvent, DeleteTimelineEvent | Only the `Custom Event` and `Note` events a caller writes, at most 1000 per incident. |
| Related item | UpdateRelatedItems, ListRelatedItems | At most 50 per incident. |
| Tags | TagResource, UntagResource, ListTagsForResource | On response plans, replication sets (also set with `tags` on create) and incident records. Timeline events and related items carry no tags. |
| Not served | BatchGetIncidentFindings, ListIncidentFindings, PutResourcePolicy, GetResourcePolicies, DeleteResourcePolicy | HTTP 501. Findings come from CodeDeploy and CloudFormation, and resource policies share a plan through Resource Access Manager. None of them exists in the simulator. |

## Operations and IAM actions

The actions below are copied from the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/ssm-incidents/ssm-incidents.json`, version v1.5, read on 2026-12-11). That reference lists `iam:PassRole` with the condition `iam:PassedToService` = `ssm-incidents.amazonaws.com`. The simulator evaluates the listed actions, each only when the request carries the member it concerns. Its IAM evaluator does not accept the `iam:PassedToService` condition key. The local `iam:PassRole` check is scoped to the supplied role ARN; the role is stored but never assumed. `TagResource`, `UntagResource` and `ListTagsForResource` accept response plans, replication sets and incident records, as the reference's resource types do.

| Operation | API reference | Actions in the service authorization reference | Resource types | Simulator |
| --- | --- | --- | --- | --- |
| BatchGetIncidentFindings | [BatchGetIncidentFindings](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_BatchGetIncidentFindings.html) | `ssm-incidents:BatchGetIncidentFindings` | incident-record, response-plan | HTTP 501 `UnknownOperationException` |
| CreateReplicationSet | [CreateReplicationSet](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_CreateReplicationSet.html) | `ssm-incidents:CreateReplicationSet`, `ssm-incidents:TagResource` | * | Checks `ssm-incidents:CreateReplicationSet`. `TagResource` on the new set, only when `tags` is sent. |
| CreateResponsePlan | [CreateResponsePlan](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_CreateResponsePlan.html) | `ssm-incidents:CreateResponsePlan`, `iam:PassRole`, `ssm-incidents:TagResource` | * | Checks `ssm-incidents:CreateResponsePlan`. `TagResource` on the new plan only when `tags` is sent; `iam:PassRole` on the `actions` Automation role only when one is sent. |
| CreateTimelineEvent | [CreateTimelineEvent](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_CreateTimelineEvent.html) | `ssm-incidents:CreateTimelineEvent` | incident-record, response-plan | Checks `ssm-incidents:CreateTimelineEvent`. |
| DeleteIncidentRecord | [DeleteIncidentRecord](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_DeleteIncidentRecord.html) | `ssm-incidents:DeleteIncidentRecord` | incident-record | Checks `ssm-incidents:DeleteIncidentRecord`. |
| DeleteReplicationSet | [DeleteReplicationSet](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_DeleteReplicationSet.html) | `ssm-incidents:DeleteReplicationSet` | replication-set | Checks `ssm-incidents:DeleteReplicationSet`. |
| DeleteResourcePolicy | [DeleteResourcePolicy](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_DeleteResourcePolicy.html) | `ssm-incidents:DeleteResourcePolicy` | response-plan | HTTP 501 `UnknownOperationException` |
| DeleteResponsePlan | [DeleteResponsePlan](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_DeleteResponsePlan.html) | `ssm-incidents:DeleteResponsePlan` | response-plan | Checks `ssm-incidents:DeleteResponsePlan`. |
| DeleteTimelineEvent | [DeleteTimelineEvent](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_DeleteTimelineEvent.html) | `ssm-incidents:DeleteTimelineEvent` | incident-record | Checks `ssm-incidents:DeleteTimelineEvent`. |
| GetIncidentRecord | [GetIncidentRecord](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_GetIncidentRecord.html) | `ssm-incidents:GetIncidentRecord` | incident-record, response-plan | Checks `ssm-incidents:GetIncidentRecord`. |
| GetReplicationSet | [GetReplicationSet](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_GetReplicationSet.html) | `ssm-incidents:GetReplicationSet` | replication-set | Checks `ssm-incidents:GetReplicationSet`. |
| GetResourcePolicies | [GetResourcePolicies](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_GetResourcePolicies.html) | `ssm-incidents:GetResourcePolicies` | response-plan | HTTP 501 `UnknownOperationException` |
| GetResponsePlan | [GetResponsePlan](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_GetResponsePlan.html) | `ssm-incidents:GetResponsePlan` | response-plan | Checks `ssm-incidents:GetResponsePlan`. |
| GetTimelineEvent | [GetTimelineEvent](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_GetTimelineEvent.html) | `ssm-incidents:GetTimelineEvent` | incident-record, response-plan | Checks `ssm-incidents:GetTimelineEvent`. |
| ListIncidentFindings | [ListIncidentFindings](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_ListIncidentFindings.html) | `ssm-incidents:ListIncidentFindings` | incident-record, response-plan | HTTP 501 `UnknownOperationException` |
| ListIncidentRecords | [ListIncidentRecords](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_ListIncidentRecords.html) | `ssm-incidents:ListIncidentRecords` | * | Checks `ssm-incidents:ListIncidentRecords`. |
| ListRelatedItems | [ListRelatedItems](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_ListRelatedItems.html) | `ssm-incidents:ListRelatedItems` | incident-record, response-plan | Checks `ssm-incidents:ListRelatedItems`. |
| ListReplicationSets | [ListReplicationSets](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_ListReplicationSets.html) | `ssm-incidents:ListReplicationSets` | * | Checks `ssm-incidents:ListReplicationSets`. |
| ListResponsePlans | [ListResponsePlans](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_ListResponsePlans.html) | `ssm-incidents:ListResponsePlans` | * | Checks `ssm-incidents:ListResponsePlans`. |
| ListTagsForResource | [ListTagsForResource](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_ListTagsForResource.html) | `ssm-incidents:ListTagsForResource` | incident-record, replication-set, response-plan | Checks `ssm-incidents:ListTagsForResource`. |
| ListTimelineEvents | [ListTimelineEvents](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_ListTimelineEvents.html) | `ssm-incidents:ListTimelineEvents` | incident-record, response-plan | Checks `ssm-incidents:ListTimelineEvents`. |
| PutResourcePolicy | [PutResourcePolicy](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_PutResourcePolicy.html) | `ssm-incidents:PutResourcePolicy` | response-plan | HTTP 501 `UnknownOperationException` |
| StartIncident | [StartIncident](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_StartIncident.html) | `ssm-incidents:StartIncident` | response-plan | Checks `ssm-incidents:StartIncident`. |
| TagResource | [TagResource](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_TagResource.html) | `ssm-incidents:TagResource` | incident-record, replication-set, response-plan | Checks `ssm-incidents:TagResource`. |
| UntagResource | [UntagResource](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UntagResource.html) | `ssm-incidents:UntagResource` | incident-record, replication-set, response-plan | Checks `ssm-incidents:UntagResource`. |
| UpdateDeletionProtection | [UpdateDeletionProtection](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateDeletionProtection.html) | `ssm-incidents:UpdateDeletionProtection` | replication-set | Checks `ssm-incidents:UpdateDeletionProtection`. |
| UpdateIncidentRecord | [UpdateIncidentRecord](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateIncidentRecord.html) | `ssm-incidents:UpdateIncidentRecord` | incident-record, response-plan | Checks `ssm-incidents:UpdateIncidentRecord`. |
| UpdateRelatedItems | [UpdateRelatedItems](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateRelatedItems.html) | `ssm-incidents:UpdateRelatedItems` | incident-record, response-plan | Checks `ssm-incidents:UpdateRelatedItems`. |
| UpdateReplicationSet | [UpdateReplicationSet](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateReplicationSet.html) | `ssm-incidents:UpdateReplicationSet` | replication-set | Checks `ssm-incidents:UpdateReplicationSet`. |
| UpdateResponsePlan | [UpdateResponsePlan](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateResponsePlan.html) | `iam:PassRole`, `ssm-incidents:TagResource`, `ssm-incidents:UpdateResponsePlan` | response-plan | Checks `ssm-incidents:UpdateResponsePlan`. `iam:PassRole` on the `actions` Automation role only when one is sent. `TagResource` is never evaluated, because `incidentTemplateTags` is refused with `ValidationException`. |
| UpdateTimelineEvent | [UpdateTimelineEvent](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateTimelineEvent.html) | `ssm-incidents:UpdateTimelineEvent` | incident-record, response-plan | Checks `ssm-incidents:UpdateTimelineEvent`. |

## Dependencies on other services

No other service is required: the replication set, which Incident Manager owns, is the only prerequisite. Every dependency below is optional, and none is called.

| Service | Used by | Simulator | Issue |
| --- | --- | --- | --- |
| Incident Manager Contacts (`ssm-contacts`) | `engagements` of a response plan | Stored ARN; no contact is paged or engaged | No dedicated issue found |
| Amazon SNS | `chatChannel.chatbotSns` and `notificationTargets` | Stored topic ARNs; nothing is published | #49 (closed) |
| Amazon Q Developer in chat applications (AWS Chatbot) | Chat channel behind the SNS topics | Not connected | #189 (open) |
| AWS Systems Manager Automation and OpsCenter | `actions.ssmAutomation` runbooks; OpsItems | Stored runbook and role; `iam:PassRole` is evaluated; no automation runs and no OpsItem is created | #54 (closed) |
| AWS IAM | Automation role of a response plan | The simulator's policy evaluation for `iam:PassRole`; the role is not assumed | Simulator core |
| AWS KMS | `sseKmsKeyId` of replication set Regions | Recorded key ID; not checked and nothing is encrypted | #117 (closed) |
| Amazon CloudWatch alarms | Incidents started by an alarm | Not connected; `triggerDetails` is refused | #58 (closed) |
| Amazon EventBridge | Incidents started by an event rule | Not connected; `triggerDetails` is refused | #79 (open) |
| AWS CodeDeploy and AWS CloudFormation | Incident findings | Findings operations answer HTTP 501 | #138 (open) for CodeDeploy; no dedicated CloudFormation service issue found |
| AWS Resource Access Manager | Resource policies that share a response plan | Resource policy operations answer HTTP 501, and a [resource share](aws-resource-access-manager.md#shared-resources) cannot hold a response plan | #265 covers resource shares, not response plans |
| PagerDuty (third party) | Plan integrations and PagerDuty related items | Refused with `ValidationException` | Not an AWS service |

## Replication set prerequisite

Incident Manager needs a replication set before it can be used. In the simulator `StartIncident` returns `ResourceNotFoundException` and changes nothing until `CreateReplicationSet` has succeeded. `CreateReplicationSet` with `tags` also needs `ssm-incidents:TagResource` on the new replication set's ARN, as the service authorization reference lists both actions and gives the replication set as the resource of `TagResource`. A second `CreateReplicationSet` returns `ServiceQuotaExceededException`, except that the same client token with the same request returns the first set's ARN; such a replay evaluates `TagResource` on that existing set's ARN. If the set is deleted between that evaluation and the write, the request answers `ConflictException` and changes nothing, and a retry is evaluated on the set it creates. `UpdateReplicationSet` cannot remove the final Region; use `DeleteReplicationSet`. If the stored time a Region was added is missing or unreadable, removing that Region is refused with `InternalServerException`, saying that the stored replication set cannot be read, and nothing changes.

`DeleteReplicationSet` deletes all Incident Manager data of the account, as the operation's documentation states: the set, response plans, incidents, timeline events, related items and tags. It is refused while `UpdateDeletionProtection` has set `deletionProtected`, and the refusal changes nothing.

## Starting an incident

`StartIncident` reads the response plan and creates an `OPEN` incident with the template's title, impact, summary and notification targets, and the plan's chat channel. A `title` or `impact` in the request replaces the template's value, as the model documents. The template's `incidentTags` become the incident's tags. The service authorization reference lists only `StartIncident` for this operation, so no `TagResource` permission is needed. The ARN is `arn:aws:ssm-incidents::<account>:incident-record/<plan name>/<uuid>`. `createdBy` and `lastModifiedBy` are the calling principal, `source` is `aws.ssm-incidents.custom`, and related items given at start are stored with the incident. `triggerDetails` is refused, because no alarm or event reaches the simulator.

**Deduplication.** If the template has a `dedupeString` and an `OPEN` incident of the account has the same `dedupeString`, `StartIncident` returns that incident's ARN and creates nothing: no incident, related item or timeline event. A `RESOLVED` incident absorbs nothing. Without a template string the incident's `dedupeString` is its own ID, so it never absorbs another incident. The simulator does not deduplicate by alarm or event.

A client token replays: the same token with the same request returns the same incident ARN, and the same token with a different request returns `ConflictException`. The token is stored with the incident the request created, so it is remembered as long as that incident exists. A start that was deduplicated into an existing incident creates nothing and stores no token, so repeating it after that incident is resolved starts a new incident. Tokens on other operations are accepted and not replayed; those updates are idempotent when repeated with the same values.

## Updating and resolving

`UpdateIncidentRecord` changes the title, summary, impact, notification targets, chat channel and status. The `empty` chat channel removes the channel. `status` `RESOLVED` sets `resolvedTime` from the engine clock, and `lastModifiedTime` and `lastModifiedBy` change on every update. Resolving a resolved incident keeps the first `resolvedTime`. Reopening a resolved incident with `OPEN` is refused with `ValidationException`. `DeleteIncidentRecord` removes the incident with its timeline events and related items and succeeds for a missing incident.

## Timeline events

All timestamps come from the engine clock, so a timeline is reproducible with a fixed clock. `eventUpdatedTime` is the clock at the last write and `eventTime` is what the caller sent. Incident Manager records its own timeline events in AWS, but the documentation lists no event types, so the simulator records none: an incident's timeline holds only the events a caller wrote. `eventType` must be `Custom Event` or `Note`. `UpdateTimelineEvent` replaces `eventReferences` as a whole, as documented, and accepts both types although the operation text names only `Custom Event` and its `eventType` text names both. A reference is a resource ARN or the `generatedId` of a related item of the same incident. `ListTimelineEvents` sorts by `eventTime`, ascending unless `sortOrder` is `DESCENDING`, and ties keep creation order.

## Lists, filters and pages

`maxResults` is at most 100 and defaults to 100. A page token is bound to the operation, Region and request, so it is refused for another request. Filters are ANDed and the values of one filter are ORed, as documented. Supported keys: `creationTime` (`after`, `before`), `impact` (`equals.integerValues`), `status` and `createdBy` (`equals.stringValues`) for incident records; `eventTime` (`after`, `before`), `eventType` and `eventReference` (`equals.stringValues`) for timeline events. Other keys and condition kinds are refused with `ValidationException`. Incident records list in creation order.

## Related items

`UpdateRelatedItems` adds or removes one item. The value holds one of `arn`, `url` or `metricDefinition`; PagerDuty incident details are refused. The `generatedId` has the documented form `related-item/<TYPE>/<32 upper-case hex digits>`.

## Decisions not confirmed by AWS documentation

The pinned SDK model and the API reference say nothing, or are ambiguous, about these points. Each is a simulator choice.

- The error for `StartIncident` without a replication set (`ResourceNotFoundException`), and that response plans need no set.
- What `StartIncident` returns for a duplicate (the existing incident's ARN) and that nothing is added to the existing incident. Whether "contain the same string" means equality, which is what the simulator implements.
- The `dedupeString` of an incident with no template string (its own ID), and the default `source` (taken from the API reference's sample).
- That a replication set is `ACTIVE` at once, that adding an existing Region or removing an absent one is a `ValidationException`, that the final Region cannot be removed with `UpdateReplicationSet`, the effect of deletion protection (`DeleteReplicationSet` is refused), and that deleting the set deletes response plans too.
- That `ConflictException` is the answer when a client token is reused with different input, and that a token on a deduplicated start is not remembered.
- That `ListIncidentRecords` returns incidents in creation order.
- That a timeline event's reference to a related item that was later removed is kept as it is.
- The error for deleting a Region within 24 hours of adding it (`ConflictException`); the user guide says only that the deletion fails.
- That a resolved incident cannot be reopened, and that updating a resolved incident's other members is allowed.
- Which event types the service records itself (none are recorded), what `after` and `before` compare (strictly later and earlier), the per-key condition kinds above, the default page size and the default sort direction.
- Adding a related item that is already present (`ConflictException`) and removing one that is absent (`ResourceNotFoundException`).
- Operations whose official error list lacks the natural exception answer `ValidationException` instead of a name the model does not declare: for example exceeding 50 related items on `UpdateRelatedItems`, or a missing incident on the list operations.

## Quotas

The page "AWS Systems Manager Incident Manager endpoints and quotas" lists these non-adjustable quotas: 1 replication set per account, 3 Regions per replication set, 50 related items per incident, 1,000 timeline events per incident and 200 incidents per response plan per month. The simulator enforces the first four. It does not enforce the 200 incidents per response plan per month: the page does not say what happens when that limit is reached, and the user guide page on incident creation does not either, so the error and the month boundary (calendar month or rolling, and in which time zone) are not documented. Whether to enforce it, and how, is an open decision for the repository owner. The adjustable per-second request quotas on the same page are not enforced.

## Console and SDK

The Incident Manager panel of the catalog console shows the replication set, the incident records, the selected incident's timeline and related items, and offers resolving an incident and adding a note. It calls the same HTTP API as the SDK. Nothing in the panel contacts anyone.

The embedded API reference marks the `X-Simulator-Service: ssm-incidents` header as required with that default, so its "Send" button routes an unsigned request to Incident Manager. Before this, the header was optional without a default, Scalar sent none, and a request such as `POST /listIncidentRecords` reached the S3 path-style router and answered `InvalidBucketName`.

`test/e2e/ssm_incidents_workflow.py` drives the workflow through the built binary with boto3 and runs `test/e2e/ssm_incidents_console.cjs` in Chromium for the console and the API reference. No CI step runs them; run them by hand:

```
SIMULATOR_BINARY=$PWD/dist/tenkacloud-simulator PLAYWRIGHT_MODULE=<absolute path of the Node playwright module> \
  <python with boto3 1.42.0 and botocore 1.41.6> -B test/e2e/ssm_incidents_workflow.py
```

The script starts two teams with separate processes, databases and tokens; refuses a start without a replication set; replays a client token and refuses it with a different request; deduplicates into the open incident; lists with pages of two and filters; writes timeline events and a related item; refuses a response plan whose Automation role the caller may not pass, or whose tags it may not set, and creates it once `iam:PassRole` is allowed on that role; checks a participant identity (an explicit deny on one incident, a missing allow, an allowed update) and that refused requests change nothing; cuts a `StartIncident` body short and closes the connection, then checks nothing was stored; resolves the incident and adds a note in the panel at 1440x960, checks the panel at 390x844 without page overflow, and reads the resolved incident back with Scalar "Send", comparing its status and `resolvedTime` with the SDK's value; checks that a resolved incident absorbs no new start; restarts the process; checks that another simulator Region reads the same global records and that the other team sees nothing and refuses the first team's token; and deletes everything with the replication set after deletion protection refused it.

References: [Incident Manager API reference](https://docs.aws.amazon.com/incident-manager/latest/APIReference/Welcome.html), [Incident Manager quotas](https://docs.aws.amazon.com/general/latest/gr/incident-manager.html), [Incident Manager availability change](https://docs.aws.amazon.com/incident-manager/latest/userguide/incident-manager-availability-change.html).
