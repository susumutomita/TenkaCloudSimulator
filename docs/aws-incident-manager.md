# AWS Systems Manager Incident Manager

The simulator starts incidents of the local account `000000000000` from a caller, an EventBridge rule or a CloudWatch alarm, engages the contacts of the response plan inside the process and publishes the updates to local SNS topics. Each team runs its own process, SQLite database and token authority. The pinned SDK model `ssm-incidents` has 31 operations; 26 are served and five return `UnknownOperationException` with HTTP 501. The service is global: its ARNs have no Region, and every simulator Region reads and writes the same records. The second model, `ssm-contacts`, has 39 operations, of which 26 are served; it is regional and described under [Contacts and engagements](#contacts-and-engagements).

**Availability.** The Incident Manager user guide page "AWS Systems Manager Incident Manager availability change" states that AWS stopped accepting new customers on November 7, 2025, that existing customers "will be able to continue using the service as normal in accounts where Incident Manager is already enabled", and that no new features will be added. The page names no end-of-support or shutdown date. The simulator serves the operations as for an account where Incident Manager is already enabled and does not model the new-customer cutoff; whether it should is an open decision for the repository owner.

**No message leaves the simulator.** An engagement creates pages for contact channels, but no text message, voice call or email is sent, and no operation says that one was: a page has no `SentTime`. The team operator reads the pages and the activation codes at a [local address](#messages-for-the-team-operator). A Systems Manager Automation runbook is stored and not run, because the simulator has no Automation; the timeline of the incident says so. An incident has no `automationExecutions`, and no OpsItem is created.

| Data | Operations | Local state |
| --- | --- | --- |
| Response plan | CreateResponsePlan, GetResponsePlan, ListResponsePlans, UpdateResponsePlan, DeleteResponsePlan | Stored metadata. A plan can be created without a replication set. PagerDuty integrations are refused. `UpdateResponsePlan` changes the members that it names and leaves the others of the template; incidents that exist keep their values. Deleting a missing plan succeeds because the official operation documents no not-found error. |
| Replication set | CreateReplicationSet, GetReplicationSet, ListReplicationSets, UpdateReplicationSet, UpdateDeletionProtection, DeleteReplicationSet | One set per account of one to three simulator Regions, which are the documented quotas. It is `ACTIVE` as soon as it exists. KMS key IDs are recorded and returned, encrypt nothing and are not checked against KMS. `UpdateReplicationSet` adds or removes one Region per request, and a Region can be removed only 24 hours after it was added, measured on the engine clock, as the user guide states. |
| Incident record | StartIncident, GetIncidentRecord, ListIncidentRecords, UpdateIncidentRecord, DeleteIncidentRecord | Built from the response plan's incident template. |
| Timeline event | CreateTimelineEvent, GetTimelineEvent, ListTimelineEvents, UpdateTimelineEvent, DeleteTimelineEvent | The `Custom Event` and `Note` events that callers write and the events that the service records, at most 1000 per incident. |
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
| StartIncident | [StartIncident](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_StartIncident.html) | `ssm-incidents:StartIncident` | response-plan | Checks `ssm-incidents:StartIncident`, and `ssm-contacts:StartEngagement` on each contact of the plan. |
| TagResource | [TagResource](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_TagResource.html) | `ssm-incidents:TagResource` | incident-record, replication-set, response-plan | Checks `ssm-incidents:TagResource`. |
| UntagResource | [UntagResource](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UntagResource.html) | `ssm-incidents:UntagResource` | incident-record, replication-set, response-plan | Checks `ssm-incidents:UntagResource`. |
| UpdateDeletionProtection | [UpdateDeletionProtection](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateDeletionProtection.html) | `ssm-incidents:UpdateDeletionProtection` | replication-set | Checks `ssm-incidents:UpdateDeletionProtection`. |
| UpdateIncidentRecord | [UpdateIncidentRecord](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateIncidentRecord.html) | `ssm-incidents:UpdateIncidentRecord` | incident-record, response-plan | Checks `ssm-incidents:UpdateIncidentRecord`. |
| UpdateRelatedItems | [UpdateRelatedItems](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateRelatedItems.html) | `ssm-incidents:UpdateRelatedItems` | incident-record, response-plan | Checks `ssm-incidents:UpdateRelatedItems`. |
| UpdateReplicationSet | [UpdateReplicationSet](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateReplicationSet.html) | `ssm-incidents:UpdateReplicationSet` | replication-set | Checks `ssm-incidents:UpdateReplicationSet`. |
| UpdateResponsePlan | [UpdateResponsePlan](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateResponsePlan.html) | `iam:PassRole`, `ssm-incidents:TagResource`, `ssm-incidents:UpdateResponsePlan` | response-plan | Checks `ssm-incidents:UpdateResponsePlan`. `iam:PassRole` on the `actions` Automation role only when one is sent. `TagResource` on `incident-record/<plan name>/*` only when `incidentTemplateTags` has tags. |
| UpdateTimelineEvent | [UpdateTimelineEvent](https://docs.aws.amazon.com/incident-manager/latest/APIReference/API_UpdateTimelineEvent.html) | `ssm-incidents:UpdateTimelineEvent` | incident-record, response-plan | Checks `ssm-incidents:UpdateTimelineEvent`. |

## Dependencies on other services

No other service is required: the replication set, which Incident Manager owns, is the only prerequisite.

| Service | Used by | Simulator | Issue |
| --- | --- | --- | --- |
| Incident Manager Contacts (`ssm-contacts`) | `engagements` of a response plan | Contacts, escalation plans, engagements and pages inside the simulator; nothing is sent | #211 |
| Amazon SNS | `chatChannel.chatbotSns` and `notificationTargets` | The start and each update are published if the topic policy allows it | #49 (closed) |
| Amazon Q Developer in chat applications (AWS Chatbot) | Chat channel behind the SNS topics | A [chat configuration](aws-chatbot.md) that names the topic receives the published update as local notification | #189 |
| AWS Systems Manager Automation and OpsCenter | `actions.ssmAutomation` runbooks; OpsItems | Not in the simulator: stored runbook and role, `iam:PassRole` is evaluated, no automation runs and no OpsItem is created | #54 (closed) |
| AWS IAM | Automation role of a response plan | The simulator's policy evaluation for `iam:PassRole`; the role is not assumed | Simulator core |
| AWS KMS | `sseKmsKeyId` of replication set Regions | Recorded key ID; not checked and nothing is encrypted | #117 (closed) |
| Amazon CloudWatch alarms | Incidents started by an alarm | An alarm that names the response plan starts an incident | #58 (closed) |
| Amazon EventBridge | Incidents started by an event rule | A rule whose target is the response plan starts an incident | #79 |
| AWS CodeDeploy and AWS CloudFormation | Incident findings | Findings operations answer HTTP 501 | #138 (open) for CodeDeploy; no dedicated CloudFormation service issue found |
| AWS Resource Access Manager | Resource policies that share a response plan | Resource policy operations answer HTTP 501, and a [resource share](aws-resource-access-manager.md#shared-resources) cannot hold a response plan | #265 covers resource shares, not response plans |
| PagerDuty (third party) | Plan integrations and PagerDuty related items | Refused with `ValidationException` | Not an AWS service |

## Replication set prerequisite

Incident Manager needs a replication set before it can be used. In the simulator `StartIncident` returns `ResourceNotFoundException` and changes nothing until `CreateReplicationSet` has succeeded. `CreateReplicationSet` with `tags` also needs `ssm-incidents:TagResource` on the new replication set's ARN, as the service authorization reference lists both actions and gives the replication set as the resource of `TagResource`. A second `CreateReplicationSet` returns `ServiceQuotaExceededException`, except that the same client token with the same request returns the first set's ARN; such a replay evaluates `TagResource` on that existing set's ARN. If the set is deleted between that evaluation and the write, the request answers `ConflictException` and changes nothing, and a retry is evaluated on the set it creates. `UpdateReplicationSet` cannot remove the final Region; use `DeleteReplicationSet`. If the stored time a Region was added is missing or unreadable, removing that Region is refused with `InternalServerException`, saying that the stored replication set cannot be read, and nothing changes.

`DeleteReplicationSet` deletes all Incident Manager data of the account, as the operation's documentation states: the set, response plans, incidents, timeline events, related items and tags, and the contacts, channels, engagements and pages of every Region. It is refused while `UpdateDeletionProtection` has set `deletionProtected`, and the refusal changes nothing.

## Starting an incident

`StartIncident` reads the response plan and creates an `OPEN` incident with the template's title, impact, summary and notification targets, and the plan's chat channel. A `title` or `impact` in the request replaces the template's value, as the model documents. The template's `incidentTags` become the incident's tags. The service authorization reference lists only `StartIncident` for this operation, so no `TagResource` permission is needed. The ARN is `arn:aws:ssm-incidents::<account>:incident-record/<plan name>/<uuid>`. `createdBy` and `lastModifiedBy` are the calling principal, `source` is `aws.ssm-incidents.custom`, and related items given at start are stored with the incident. A caller may send `triggerDetails` with a source of their own, which becomes the `source`, and `triggerArn` the `resourceArn`, of the incident; `timestamp` and `rawData` are checked and not kept. A source that begins with `aws.` belongs to AWS services and is refused.

The user guide says that Incident Manager engages with the permissions of the caller (forward access sessions), so `StartIncident` also needs `ssm-contacts:StartEngagement` on every contact and escalation plan of the plan. The simulator does not evaluate the condition key `aws:CalledViaFirst` and refuses a policy that uses it: leave that condition out of the policy that the user guide shows for this permission. The incident and its engagements begin in one transaction. A contact that cannot be engaged, because it was deleted or its Region has reached a [limit](#contacts-and-engagements), does not stop the incident: its timeline gets an event of the type `Simulator Engagement Start Failure` with the contact and the reason. AWS documents no event for this case, so the type is the simulator's own.

**Deduplication.** If the template has a `dedupeString` and an `OPEN` incident of the account has the same `dedupeString`, `StartIncident` returns that incident's ARN and creates nothing: no incident, related item or timeline event. A `RESOLVED` incident absorbs nothing. Without a template string the incident's `dedupeString` is its own ID, so it never absorbs another incident. The user guide says that incidents of the same alarm or event are deduplicated: such an incident without a template string gets the ARN of the alarm or the rule as `dedupeString`, which absorbs only starts of the same response plan. Each alarm and each rule so has one open incident of each plan at a time.

**Limit of the simulator.** One `PutEvents` request, one step of a pipe and one evaluation of alarms make at most 50 starts, those that an open incident absorbs included, because every other request waits for them. The rest is refused like any other start: the delivery is `FAILED`, or the alarm action has a `failure`, with this reason.

A client token replays: the same token with the same request returns the same incident ARN, and the same token with a different request returns `ConflictException`. The token is stored with the incident the request created, so it is remembered as long as that incident exists. A start that was deduplicated into an existing incident creates nothing and stores no token, so repeating it after that incident is resolved starts a new incident. Tokens on other operations are accepted and not replayed; those updates are idempotent when repeated with the same values.

### CloudWatch alarms

An alarm names response plans in `AlarmActions` ([limits of alarms](cloudwatch-metrics.md#local-metric-alarms)), by the ARN that `CreateResponsePlan` returns (`…:response-plan/<name>`). The `PutMetricAlarm` reference writes `…:responseplan/<name>` instead, which no operation returns and the simulator refuses. When its state changes to `ALARM` and `ActionsEnabled` is true, an incident of each plan starts in the transaction of that change, with the source `aws.cloudwatch` and the alarm as `resourceArn`. No timer evaluates alarms: `PutMetricData`, `DescribeAlarms`, a restart and `ListIncidentRecords` do, and look at the last completed minute only: a breach of one minute that none of them sees during the next minute starts nothing. An action that Incident Manager refuses, for example because the plan was deleted or the metadata budget is exhausted, does not stop the alarm; it stays with its reason at the [operator address](#messages-for-the-team-operator). AWS also takes related items from the dimensions of the metric, which the simulator does not do.

`PutMetricAlarm` needs `ssm-incidents:StartIncident` on each plan. AWS starts these incidents with a service-linked role instead, and so does Incident Manager with the engagements of incidents that a service starts; the simulator checks no `ssm-contacts:StartEngagement` for them.

### EventBridge rules

The ARN of a response plan can be the target of a rule ([targets](aws-eventbridge.md)). A matched event starts an incident with the source `aws.events` and the rule as `resourceArn`, and the `resources` of the event become related items of the type `INVOLVED_RESOURCE`, as the user guide describes. `PutTargets` needs `ssm-incidents:StartIncident` on the plan, so that a rule grants nothing new. The caller of `PutEvents` needs it too; otherwise the delivery is recorded as `FAILED`, like every refused start. Leave out the `RoleArn` of the target, which AWS needs: the simulator assumes no role for a target and refuses the member.

### SNS topics

The start of an incident and each `UpdateIncidentRecord` that names a member are published to the topics of the chat channel and of the notification targets, once per topic. The [topic policy](sns.md#service-topic-policies) must let `ssm-incidents.amazonaws.com` publish; the statement of the user guide, with its condition on `AWS:SourceAccount`, is accepted. A topic that is missing or refuses does not stop the incident. AWS does not document the message; the simulator publishes a JSON object of its own with `event`, `incidentRecordArn`, `title`, `impact`, `status` and `time`.

### Messages for the team operator

`GET /_simulator/v1/incident-manager/sink/<region>/messages` answers the team operator only, never a participant:

| Member | Content |
| --- | --- |
| `messages` | Activation codes that are still open and the pages of engagements, newest first, with channel, address, text and code. `sent` is always `false`. |
| `notifications` | The attempts to publish to SNS topics of the Region, the newest 100 of each incident, with `messageId` or the reason in `failure`. |
| `alarmActions` | The newest 100 incidents that alarms started or failed to start, those of the Region. An `incidentRecordArn` that an earlier action already has means that the open incident absorbed the start. |

## Contacts and engagements

`ssm-contacts` keeps people (`PERSONAL`) with contact channels and escalation plans (`ESCALATION`) over people. `CreateContact` needs the replication set.

1. `CreateContactChannel` creates a channel of the type `EMAIL`, `SMS` or `VOICE` and a six-digit activation code, which `SendActivationCode` replaces. The team operator reads the code at the address above, and `ActivateContactChannel` takes it once; wrong attempts are not limited, as the documentation states no limit. Only an activated channel is paged.
2. `UpdateContact` gives the contact an engagement plan: stages with a duration in minutes and channels.
3. `StartEngagement`, or an incident whose response plan names the contact, works through the stages. A page comes into being at the start of its stage, measured on the engine clock and created when somebody reads or changes engagements. An escalation plan engages each contact with the contact's own plan.
4. `AcceptPage` with the code of the page and `READ` ends the stages of that contact. If the escalation plan marks the contact as essential (`IsEssential`), no later stage of it begins. `StopEngagement` ends all stages.

| Topic | Behavior |
| --- | --- |
| Not served | Contact policies (`PutContactPolicy`, `GetContactPolicy`), which share contacts through Resource Access Manager, and the 11 operations of rotations. The type `ONCALL_SCHEDULE` and `RotationIds` are refused with `ValidationException`. |
| Permissions | Each operation checks the action of its name on the contact, channel, engagement or page; lists without a resource need `*`. `CreateContact` and `UpdateContact` also check `ssm-contacts:AssociateContact` on each contact of an escalation plan, as the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_ssm-contacts.html) lists, and `CreateContact` with tags `ssm-contacts:TagResource`. |
| Quotas of AWS | 1,000 contacts per Region, 10 stages per plan, 10 contact channels per stage. |
| Limits of the simulator | 20 channels per contact. An engagement pages at most 100 channels in all stages, those of its contacts included, as many as the quotas allow one contact; a larger plan is refused when it is stored, and again at the start because the plans of its contacts may have grown. A stage engages a target once, however often it names it. A Region keeps 200 engagements and 2,000 pages, those still to come included. A new engagement replaces the oldest that have ended, with their pages; if too few have ended, `StartEngagement` answers `ValidationException`, and an incident starts without the engagement. All participants of the team share these limits. |
| Giving room back | `StopEngagement` ends an engagement, and `DeleteContact` also deletes the ended engagements of the contact with their pages. Both work when the metadata budget of the simulator is exhausted. |
| Errors | `AccessDeniedException` and `ResourceNotFoundException` are HTTP 400, as the API reference documents. |
| Page text | SMS shows `PublicSubject` and `PublicContent`, other channels `Subject` and `Content`. An incident sends its title, impact and ARN, and a neutral text to SMS. |
| Client tokens | `IdempotencyToken` of `CreateContact`, `CreateContactChannel` and `StartEngagement` replays the first result. |

`test/e2e/ssm_contacts.py` drives this and the three ways to start an incident with boto3 and two teams.

## Updating and resolving

`UpdateIncidentRecord` changes the title, summary, impact, notification targets, chat channel and status. The `empty` chat channel removes the channel. `status` `RESOLVED` sets `resolvedTime` from the engine clock, and `lastModifiedTime` and `lastModifiedBy` change on every update. Resolving a resolved incident keeps the first `resolvedTime`. Reopening a resolved incident with `OPEN` is refused with `ValidationException`. `DeleteIncidentRecord` removes the incident with its timeline events and related items and succeeds for a missing incident.

## Timeline events

All timestamps come from the engine clock. `eventUpdatedTime` is the clock at the last write and `eventTime` is what the caller sent. The service records four kinds of events itself, three with the types that the [AWS CLI examples](https://docs.aws.amazon.com/cli/latest/reference/ssm-incidents/list-timeline-events.html) show: `Custom Event` with the data `"Incident Started"`, `SSM Incident Record Update` with the changed members, and `SSM Automation Execution Start Failure for Incident` for a runbook. The fourth is `Simulator Engagement Start Failure`. The type of a caller's event must be `Custom Event` or `Note`, and only events of these two types, the start included, can be changed or deleted. A full timeline records no further event of the service, and the update itself succeeds. `UpdateTimelineEvent` replaces `eventReferences` as a whole, as documented, and accepts both types although the operation text names only `Custom Event` and its `eventType` text names both. A reference is a resource ARN or the `generatedId` of a related item of the same incident. `ListTimelineEvents` sorts by `eventTime`, newest first unless `sortOrder` is `ASCENDING`, as the CLI example shows; events of one time follow the order of writing in the same direction.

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
- That an alarm or a rule without a template string deduplicates by its ARN within one response plan, and that a caller's `triggerDetails` does not.
- That an incident starts without a contact that cannot be engaged, that resolving an incident does not stop its engagements (`StopEngagement` does), the text of pages, the format of the message to SNS topics, and which changes are published.
- For contacts: the formats of the codes, that `AcceptCodeValidation` defaults to `ENFORCE`, that a changed address needs a new activation, what a second `AcceptPage` does, that `DeleteContact` deletes ended engagements, and the errors where the API reference names no reason.
- That a timeline event's reference to a related item that was later removed is kept as it is.
- The error for deleting a Region within 24 hours of adding it (`ConflictException`); the user guide says only that the deletion fails.
- That a resolved incident cannot be reopened, and that updating a resolved incident's other members is allowed.
- The data of the events that the service records, what `after` and `before` compare (strictly later and earlier), the per-key condition kinds above, and the default page size.
- Adding a related item that is already present (`ConflictException`) and removing one that is absent (`ResourceNotFoundException`).
- Operations whose official error list lacks the natural exception answer `ValidationException` instead of a name the model does not declare: for example exceeding 50 related items on `UpdateRelatedItems`, or a missing incident on the list operations.

## Quotas

The page "AWS Systems Manager Incident Manager endpoints and quotas" lists these non-adjustable quotas: 1 replication set per account, 3 Regions per replication set, 50 related items per incident, 1,000 timeline events per incident and 200 incidents per response plan per month. The simulator enforces the first four. It does not enforce the 200 incidents per response plan per month: the page does not say what happens when that limit is reached, and the user guide page on incident creation does not either, so the error and the month boundary (calendar month or rolling, and in which time zone) are not documented. Whether to enforce it, and how, is an open decision for the repository owner. The adjustable per-second request quotas on the same page are not enforced.

## Console and SDK

The Incident Manager panel of the catalog console shows the replication set, the incident records, the selected incident's timeline and related items, and offers resolving an incident and adding a note. It calls the same HTTP API as the SDK. The generic table of the catalog console shows the contacts. No screen lists engagements and pages; use `ListEngagements` and `ListPagesByEngagement`, or the operator address.

The embedded API reference marks the `X-Simulator-Service: ssm-incidents` header as required with that default, so its "Send" button routes an unsigned request to Incident Manager. Before this, the header was optional without a default, Scalar sent none, and a request such as `POST /listIncidentRecords` reached the S3 path-style router and answered `InvalidBucketName`.

`test/e2e/ssm_incidents_workflow.py` drives the workflow of incidents through the built binary with boto3 and runs `test/e2e/ssm_incidents_console.cjs` in Chromium for the console and the API reference. `test/e2e/service_scripts.py` starts it with the other scripts; run it by hand with:

```
SIMULATOR_BINARY=$PWD/dist/tenkacloud-simulator PLAYWRIGHT_MODULE=<absolute path of the Node playwright module> \
  <python with boto3 1.42.0 and botocore 1.41.6> -B test/e2e/ssm_incidents_workflow.py
```

The script starts two teams with separate processes, databases and tokens; refuses a start without a replication set; replays a client token and refuses it with a different request; deduplicates into the open incident; lists with pages of two and filters; writes timeline events and a related item; refuses a response plan whose Automation role the caller may not pass, or whose tags it may not set, and creates it once `iam:PassRole` is allowed on that role; checks a participant identity (an explicit deny on one incident, a missing allow, an allowed update) and that refused requests change nothing; cuts a `StartIncident` body short and closes the connection, then checks nothing was stored; resolves the incident and adds a note in the panel at 1440x960, checks the panel at 390x844 without page overflow, and reads the resolved incident back with Scalar "Send", comparing its status and `resolvedTime` with the SDK's value; checks that a resolved incident absorbs no new start; restarts the process; checks that another simulator Region reads the same global records and that the other team sees nothing and refuses the first team's token; and deletes everything with the replication set after deletion protection refused it.

References: [incident creation](https://docs.aws.amazon.com/incident-manager/latest/userguide/incident-creation.html), [escalation plans](https://docs.aws.amazon.com/incident-manager/latest/userguide/escalation.html), [Incident Manager API reference](https://docs.aws.amazon.com/incident-manager/latest/APIReference/Welcome.html), [Incident Manager quotas](https://docs.aws.amazon.com/general/latest/gr/incident-manager.html), [Incident Manager availability change](https://docs.aws.amazon.com/incident-manager/latest/userguide/incident-manager-availability-change.html).
