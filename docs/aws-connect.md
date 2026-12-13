# Amazon Connect flows and task contacts

The simulator serves Amazon Connect instances, the routing records they own, flows in the Amazon Connect Flow language and task contacts against the team's SQLite database, through the pinned botocore 1.41.6 `connect` model (rest-json, signing name `connect`). A task contact runs its published flow once, inside the request, against stored state: it sets and compares contact attributes, chooses a target queue, queues the task or disconnects it. A queued task stays active until `StopContact` or until its maximum duration ends. No telephony, chat, email, agent, routing profile, recording, transcription or media exists, so no contact is ever answered, dialed or routed to an agent.

This closes the minimal scope of issue #86: "instances, contact flows and contacts; configure a flow and execute one bounded simulated contact transition".

## Sources

Read on 2026-12-13:

- The pinned botocore 1.41.6 `connect` model: operations, members, constraints, enumerations, errors and their documentation strings (including the `StartTaskContact`, `DescribeContactFlow`, `UpdateContactFlowContent`, `DescribeContact` and `StopContact` descriptions).
- The API reference pages [CreateContactFlow](https://docs.aws.amazon.com/connect/latest/APIReference/API_CreateContactFlow.html), [UpdateContactFlowContent](https://docs.aws.amazon.com/connect/latest/APIReference/API_UpdateContactFlowContent.html), [UpdateContactFlowName](https://docs.aws.amazon.com/connect/latest/APIReference/API_UpdateContactFlowName.html), [ListContactFlows](https://docs.aws.amazon.com/connect/latest/APIReference/API_ListContactFlows.html), [StartTaskContact](https://docs.aws.amazon.com/connect/latest/APIReference/API_StartTaskContact.html), [StopContact](https://docs.aws.amazon.com/connect/latest/APIReference/API_StopContact.html), [DisconnectReason](https://docs.aws.amazon.com/connect/latest/APIReference/API_DisconnectReason.html), [GetContactAttributes](https://docs.aws.amazon.com/connect/latest/APIReference/API_GetContactAttributes.html), [UpdateContactAttributes](https://docs.aws.amazon.com/connect/latest/APIReference/API_UpdateContactAttributes.html) and [Contact](https://docs.aws.amazon.com/connect/latest/APIReference/API_Contact.html).
- The Flow language pages of the Administrator Guide: [Actions in the Flow language](https://docs.aws.amazon.com/connect/latest/devguide/flow-language-actions.html), [Example flow](https://docs.aws.amazon.com/connect/latest/devguide/flow-language-example.html), [Flow language concepts](https://docs.aws.amazon.com/connect/latest/devguide/flow-language-concepts.html), [Parameter restrictions](https://docs.aws.amazon.com/connect/latest/devguide/flow-language-actions-parameter-restrictions.html) and the action pages [UpdateContactAttributes](https://docs.aws.amazon.com/connect/latest/devguide/contact-actions-updatecontactattributes.html), [Compare](https://docs.aws.amazon.com/connect/latest/devguide/flow-control-actions-compare.html), [UpdateContactTargetQueue](https://docs.aws.amazon.com/connect/latest/devguide/contact-actions-updatecontacttargetqueue.html), [TransferContactToQueue](https://docs.aws.amazon.com/connect/latest/devguide/contact-actions-transfercontacttoqueue.html), [DisconnectParticipant](https://docs.aws.amazon.com/connect/latest/devguide/participant-actions-disconnectparticipant.html) and [EndFlowExecution](https://docs.aws.amazon.com/connect/latest/devguide/flow-control-actions-endflowexecution.html).
- The [contact record data model](https://docs.aws.amazon.com/connect/latest/adminguide/ctr-data-model.html) (the `DisconnectReason` values by channel and the `InitiationMethod` values; the first two thirds of the page were read verbatim), the [service quotas](https://docs.aws.amazon.com/connect/latest/adminguide/amazon-connect-service-limits.html) and [feature specifications](https://docs.aws.amazon.com/connect/latest/adminguide/feature-limits.html) pages, and the [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/connect_region.html) of the AWS General Reference (its first part only).
- The service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/connect/connect.json`.

No end-of-support or deprecation notice for the operations served here was found on these pages.

## Operations

| Operation | Behaviour |
| --- | --- |
| CreateInstance, DescribeInstance, ListInstances, DeleteInstance | As before, except that a new instance is `ACTIVE` at once, and `InstanceAlias` is checked against the full model pattern `^(?!d-)([\da-zA-Z]+)([-]*[\da-zA-Z])*$` (Go cannot compile the lookahead, so `d-abc` and `a_b` used to be accepted) with `InvalidRequestException`. Deleting an instance deletes its flows and contacts too. |
| Hours of operation, queue, quick connect and agent status operations | Unchanged stored records (see the Bounds of the service). |
| CreateContactFlow | Validates the content (unless `Status` is `SAVED`), stores the flow and returns `ContactFlowId`, `ContactFlowArn` and `FlowContentSha256` (the SHA-256 of the content, in hex). |
| DescribeContactFlow | Returns the flow with `Content`, `Status`, `State` `ACTIVE`, `FlowContentSha256`, `LastModifiedTime` and `LastModifiedRegion`. |
| ListContactFlows | Pages through the instance's flows in creation order; `ContactFlowTypes` keeps the flows of any listed type. |
| UpdateContactFlowName | Changes `Name` and `Description`; a name used by another flow of the instance is `DuplicateResourceException`. |
| UpdateContactFlowContent | Validates the content and publishes it: `Status` becomes `PUBLISHED`. |
| DeleteContactFlow | Deletes the flow. Contacts started on it keep their recorded state. |
| StartTaskContact | Runs the flow and stores the task contact; returns `ContactId`. |
| DescribeContact | Returns the task contact. |
| StopContact | Ends an active task with `DisconnectReason` `API`. |
| GetContactAttributes, UpdateContactAttributes | Read and merge the user-defined attributes of an ongoing or completed contact. |
| Every other official operation, among them StartChatContact, StartOutboundVoiceContact, SearchContacts, TagContact, UpdateContactFlowMetadata, CreateContactFlowVersion and the flow module, user, routing profile, phone number and metrics operations | Not implemented: HTTP 501 `UnknownOperationException`. |

A flow is looked up by its ID or by its own ARN, never by its name; the ARN of a flow in another Region, account or instance answers `ResourceNotFoundException`, and a `:$SAVED` or `:<version>` qualifier on the ID or the ARN answers `InvalidRequestException`. `InstanceId` accepts the instance ID or the instance's ARN in the request Region. An instance ARN of another Region names nothing: `ResourceNotFoundException`.

## Flows

- `Content` is 1 to 256,000 characters, as the API reference documents, and at most 48 KiB, a simulator storage limit (a flow is stored in one catalog row of at most 64 KiB). Both are refused with `InvalidParameterException`. Names and descriptions must not contain control characters (`InvalidParameterException`).
- The API reference documents no default for `Status`. The simulator treats an omitted `Status` as `PUBLISHED`, so the content is validated. A `SAVED` flow is stored without validation, as the reference says ("SAVED does not initiate validation of the content"), and cannot start a task.
- `UpdateContactFlowContent` names the flow by its plain ID. The `DescribeContactFlow` description says that after publication `$SAVED` is needed to view saved content that has not been published, so the plain ID names the published content: the simulator validates the new content and publishes it. The `UpdateContactFlowContent` page itself does not say whether the call publishes. The `$SAVED` alias and `:<version>` qualifiers are refused with `InvalidRequestException`; flow versions are not served.
- Flow names are unique within the instance, compared case-sensitively (`DuplicateResourceException`, HTTP 409). Each instance holds at most 100 flows, the documented default quota "Flows per instance".
- A refused content answers `InvalidContactFlowException` (HTTP 400) with the modeled `problems` list: up to ten problems (a simulator choice), each at most 256 characters as `ProblemDetail` allows.

### The Flow language subset

Published content must be a single JSON object with `Version` `2019-10-30` ("Currently the only supported version is 2019-10-30"), a `StartAction` that names an action, an optional `Metadata` object and 1 to 250 `Actions` ("A single Flow may have no more than 250 Actions defined"). Other top-level members are refused. Each action has a unique `Identifier` of 1 to 50 characters without `% : ( \ / ) = $ , ; [ ] { }` and without the reserved names the actions page lists, a `Type`, optional `Parameters` and a `Transitions` object with `NextAction`, `Errors` (`ErrorType` and `NextAction`) and `Conditions` only. Every transition must name an action of the flow.

Only the five action types the simulator can run against its own state are accepted:

| Type | Parameters | Errors | Simulator behaviour |
| --- | --- | --- | --- |
| UpdateContactAttributes | `Attributes` (non-empty, static values), `TargetContact` `Current` | NoMatchingError | Sets all attributes or none; when the contact would exceed 32,768 bytes of attributes the error branch is taken (UpdateContactAttributes API reference: "when the attributes for a contact exceed 32 KB, the contact is routed down the Error branch of the flow"). |
| Compare | `ComparisonValue` `$.Attributes.<key>` | NoMatchingCondition | Takes the first condition that is true. The eight operators of the Condition table are supported, each with one string operand; the number operators are false when either side is not a decimal number. A missing attribute matches no condition (a simulator choice). |
| UpdateContactTargetQueue | static `QueueId` (queue ID or ARN of the instance) | NoMatchingError | A queue that does not exist takes the error branch. |
| TransferContactToQueue | none | QueueAtCapacity, NoMatchingError | Without a target queue, NoMatchingError. When the queue holds `MaxContacts` active tasks, QueueAtCapacity. Otherwise the task is queued and the run stops; a `NextAction` is therefore refused. The queue's `Status` is not consulted. |
| DisconnectParticipant | none | none | Ends the run; `Transitions` must be an empty object. |

Other action types, JSONPath values, `TargetContact` `Related`, agent queues (`AgentId`), nested conditions and unknown members are reported as problems. As a simulator rule, transitions must never lead back to an action already on the path, so a run visits each action at most once and takes at most 250 steps.

An error that has no branch for its type uses the `NoMatchingError` branch if there is one; otherwise the flow ends. A flow that ends without queueing the task ends the contact, as the EndFlowExecution page describes for a flow that ends before the contact is put into a queue.

## Task contacts

- `StartTaskContact` needs `ContactFlowId` (the flow ID or its ARN) of a `PUBLISHED` flow of type `CONTACT_FLOW` (the inbound flow type; TransferContactToQueue "is supported in inbound contact flows") in an `ACTIVE` instance; anything else is `InvalidRequestException`. `PreviousContactId`, `RelatedContactId`, `References`, `ScheduledTime`, `TaskTemplateId`, `QuickConnectId` and `SegmentAttributes` are refused with `InvalidRequestException`, because linked contacts, references, scheduling, task templates, quick connect transfers and segment attributes are not served.
- `Attributes` keys contain only letters, digits, dash and underscore, and all keys and values together are at most 32,768 UTF-8 bytes, as documented (`InvalidParameterException`). Names, descriptions and attribute values must not contain control characters.
- The contact reports `Channel` `TASK`, `InitiationMethod` `API` ("The contact was initiated with Connect Customer by API"), `InitialContactId` equal to its ID, `Name`, `Description`, `Attributes`, `InitiationTimestamp`, `LastUpdateTimestamp`, and `QueueInfo` (`Id`, `EnqueueTimestamp`) when queued. A contact ended by its flow reports `DisconnectTimestamp` at its start and `DisconnectReason` `CONTACT_FLOW_DISCONNECT` ("Task was disconnected or completed by a flow"). Timestamps leave as epoch seconds with milliseconds.
- `StopContact` ends an active task with `DisconnectReason` `API` ("The StopContact API was called to end the" task). `DisconnectReason` in the request is refused with `InvalidParameterException`: "Only Connect Customer outbound campaigns can provide this field". A contact that has already ended, or that does not exist in an existing instance, answers `ContactNotFoundException` (HTTP 410). The reference describes that error only as "The contact with the specified ID does not exist"; using it for an ended task is the simulator's choice.
- An active task ends with `DisconnectReason` `EXPIRED` 7 days after `InitiationTimestamp`, the documented default "Maximum duration of a task". Nothing runs in the background: the expiry is applied whenever a contact is read, counted or stopped, against the engine clock, and an expired task frees its queue slot.
- `GetContactAttributes` and `UpdateContactAttributes` work for ongoing and completed contacts ("You can create or update user-defined attributes for both ongoing and completed contacts"). An update merges keys and is refused as a whole beyond 32,768 bytes.
- Contacts are deleted 24 months after `InitiationTimestamp` ("Contact information remains available in Amazon Connect for 24 months from the InitiationTimestamp, and then it is deleted"). A contact past that age is not found at once; its row is removed by the next `StartTaskContact` of the instance.
- Each instance holds at most 2,500 active tasks, the documented default quota "Concurrent active tasks per instance" ("All tasks that have not yet ended are considered active"), and at most 10,000 stored contacts, a simulator limit. Both answer `ServiceQuotaExceededException` (HTTP 402).
- `ClientToken` (boto3 fills one in) replays the first contact's `ContactId` without running the flow again while that contact is retained. The same token with other parameters answers `InvalidRequestException`. The reference documents neither the token window nor this error; both are simulator choices.

## Authorization

Actions and resources follow the service authorization reference:

- `connect:CreateContactFlow`, `DescribeContactFlow`, `UpdateContactFlowName`, `UpdateContactFlowContent` and `DeleteContactFlow` on the flow ARN `arn:aws:connect:<region>:<account>:instance/<instance-id>/contact-flow/<flow-id>`; `connect:ListContactFlows` on `instance/<instance-id>/contact-flow/*`.
- Every create with tags (instances, hours of operation, queues, quick connects, agent statuses and flows) also needs `connect:TagResource` on the new resource, the dependent action the reference lists.
- `connect:StartTaskContact` on the flow ARN and on the new contact ARN `instance/<instance-id>/contact/<contact-id>`; `DescribeContact`, `StopContact`, `GetContactAttributes` and `UpdateContactAttributes` on the contact ARN.
- Authorization comes before anything is read: a denied caller gets `AccessDeniedException` (HTTP 403) whether or not the instance, flow or contact exists, and a refused request changes nothing.

Tag keys follow the model pattern `^(?!aws:)[\p{L}\p{Z}\p{N}_.:/=+\-@]*$` with 1 to 128 characters. Go cannot compile the lookahead, so the character class, the length and the `aws:` prefix are checked in code for `TagResource` and every create. Contacts cannot be tagged (`TagContact` returns 501).

## Regions and teams

Instances, flows and contacts belong to the Region of the request; another Region sees none of them. The simulator does not refuse Regions the endpoints page does not list. Each team has its own process, database and token, so one team never sees another team's contacts.

## Verification

- Go tests: `internal/aws/catalog/connect_contacts_test.go` (including storage-fault sweeps that fail each storage operation of StartTaskContact, StopContact and UpdateContactAttributes in turn and require no partial write and a successful retry) and `TestConnectLifecycleOfEveryResource` in `internal/aws/catalog/services_business_test.go`.
- SDK: the Connect catalog fixture `test/e2e/catalog_fixtures/connect.json`, run by `test/e2e/aws_catalog_fixtures.py`, and `test/e2e/connect_tasks.py`, which drives queued and overflow tasks across a restart and checks a second team. No CI step runs `connect_tasks.py`; it is run by hand with `python3 -B test/e2e/connect_tasks.py` after building `dist/tenkacloud-simulator`.
- Console: the "Task contact" panel of the Amazon Connect catalog page, with its unit test `tools/console/test/connect-tasks.test.mjs`.
- Formal model: `formal/ConnectTaskContacts.tla` checks publication of validated content only, authorization, queue capacity, refused-write framing and that StopContact ends only a task that has not expired, on a finite state space. It is a bounded model, not a proof of the implementation.
