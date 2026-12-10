# AWS Systems Manager Incident Manager

The simulator keeps Incident Manager data as control-plane records of the local account `000000000000`. Each team runs its own process, SQLite database and token authority. Thirty-one operations exist in the pinned SDK model (`ssm-incidents`); 26 are served and five return `UnknownOperationException` with HTTP 501. The service is global: its ARNs have no Region, and every simulator Region reads and writes the same records.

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
- The limit of 200 incidents per response plan per month and per-second API quotas are not enforced. The quotas of 50 related items, 1000 timeline events, three Regions and one replication set are enforced.
- Operations whose official error list lacks the natural exception answer `ValidationException` instead of a name the model does not declare: for example exceeding 50 related items on `UpdateRelatedItems`, or a missing incident on the list operations.

## Console and SDK

The Incident Manager panel of the catalog console shows the replication set, the incident records, the selected incident's timeline and related items, and offers resolving an incident and adding a note. It calls the same HTTP API as the SDK. Nothing in the panel contacts anyone.

References: [Incident Manager API reference](https://docs.aws.amazon.com/incident-manager/latest/APIReference/Welcome.html), [Incident Manager quotas](https://docs.aws.amazon.com/general/latest/gr/incident-manager.html).
