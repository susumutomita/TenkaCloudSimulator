# AWS User Notifications

The simulator serves the AWS User Notifications REST JSON API (pinned botocore 1.41.6 model `notifications` 2018-05-10) for notification configurations, event rules, channel associations and the notifications that actual simulator events produce. Each team runs its own process, SQLite database and token authority. [API reference](https://docs.aws.amazon.com/notifications/latest/APIReference/Welcome.html) · [User Guide](https://docs.aws.amazon.com/notifications/latest/userguide/what-is-service.html)

## Operations

| Data | Operations | Local behaviour |
| --- | --- | --- |
| Notification configurations | CreateNotificationConfiguration, GetNotificationConfiguration, UpdateNotificationConfiguration, DeleteNotificationConfiguration, ListNotificationConfigurations, TagResource, UntagResource, ListTagsForResource | Account-wide ARNs `arn:aws:notifications::000000000000:configuration/<27 characters>`, subtype `ACCOUNT`. `status` is derived on every read from the event rules (below). The list is newest first, 20 per page by default, and filters by `status`, `subtype`, `eventRuleSource` and `channelArn`. Deleting a configuration deletes its event rules, channel associations and notifications in one transaction. |
| Event rules | CreateEventRule, GetEventRule, UpdateEventRule, DeleteEventRule, ListEventRules | ARN `<configuration ARN>/rule/<27 characters>`. `eventPattern` must be an Amazon EventBridge event pattern and is stored as given (empty when omitted). UpdateEventRule changes `eventPattern` and `regions`. `managedRules` is always empty because no EventBridge rule is created. The list is newest first, 20 per page by default. |
| Channels | AssociateChannel, DisassociateChannel, ListChannels | Channel ARNs of Amazon Q Developer in chat applications, the Console Mobile Application or `notifications-contacts` of the simulator account. The association is recorded and listed in association order. Associating an associated channel again changes nothing; disassociating one that is not associated returns ResourceNotFoundException. |
| Notifications | GetNotificationEvent, ListNotificationEvents | Notifications stored in the Region the request is sent to, newest first, 20 per page by default, filtered by `startTime`, `endTime` and `source`. |

Every other operation of the model (notification hubs, managed notifications and their events and channel associations, organization access, organizational units, member accounts) returns `UnknownOperationException` with HTTP 501.

## Which events produce notifications

The only AWS service event the simulator produces is the documented CodeCommit EventBridge event `CodeCommit Repository State Change` from source `aws.codecommit`, with `detail.event` `referenceCreated` or `referenceUpdated`, when the simulator's CodeCommit PutFile creates or moves a branch or CreateBranch creates one. The event detail carries `repositoryName`, `repositoryId`, `referenceType`, `referenceName`, `referenceFullName`, `commitId` and, for an update, `oldCommitId`. [CodeCommit events](https://docs.aws.amazon.com/codecommit/latest/userguide/monitoring-events.html)

Inside the transaction that records the branch change, every event rule with that source and event type whose `regions` contain the Region of the change, whose configuration has `aggregationDuration` `NONE` and whose `eventPattern` (if any) matches the event stores one notification per configuration in that Region. If storing fails, the branch change fails too.

A notification has schema version `v1.0`, `notificationType` `INFORMATIONAL`, `eventStatus` `HEALTHY` and `aggregationEventType` `NONE`, an en_US headline, summary, description and repository, branch and commit dimensions, the repository as related resource and no media. These values are simulator choices: AWS does not document how it renders a CodeCommit notification.

## Status

The status of each Region of an event rule is `ACTIVE` only when the rule's source and event type are the CodeCommit event above, the Region is served by the simulator and the configuration's aggregation is `NONE`. Otherwise it is `INACTIVE`, and `reason` says which condition is missing. A configuration is `ACTIVE` when every Region of every rule is active, `PARTIALLY_ACTIVE` when some are, and `INACTIVE` otherwise, including when it has no rule. Changes apply at once, so `CREATING`, `UPDATING` and `DELETING` are never reported.

## Decisions and limits

- Aggregation: the simulator does not aggregate notifications, and neither the API reference nor the CloudFormation resource documents the default for an omitted `aggregationDuration`. CreateNotificationConfiguration therefore requires `NONE` and UpdateNotificationConfiguration accepts only `NONE`; anything else is a ValidationException (HTTP 400). Configurations stored by the previous release with `SHORT`, `LONG` or no preference keep loading unchanged; their rules stay `INACTIVE` until the configuration is updated to `NONE`.
- Quotas from the [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/notifications.html), none adjustable: 50 notification configurations per account, 20 configurations with rules for one service, 10 for one service and event type, 10 event rules and 50 channels per configuration. Exceeding one returns ServiceQuotaExceededException with HTTP 402, as the model declares. The rate quota of one source event per second is not enforced.
- Retention: "notifications expire 90 days after they are generated" ([notification hubs](https://docs.aws.amazon.com/notifications/latest/userguide/nhr-add-remove.html)). Reads hide expired notifications against the engine clock; expired rows of a Region are removed when a new notification is stored there. The simulator also keeps at most 10,000 notifications per Region and removes the oldest first; this cap is a simulator limit.
- Regions: User Notifications stores notifications in registered notification hubs and in the Region of the source event rule. Notification hubs are not simulated, so a notification exists only in the Region of the change, and GetNotificationEvent and ListNotificationEvents read only the Region of the request. The configuration data itself is account-wide.
- Locale: notifications have en_US text only. A `locale` other than `en_US` is a ValidationException.
- `aggregateNotificationEventArn` and `organizationalUnitId` filters match nothing and `includeChildEvents` changes nothing, because the simulator produces no aggregate, child or organizational notification.
- Channels are not checked for existence and nothing is sent to them: no email, chat or mobile message leaves the process.
- Deleting a configuration together with its notifications is a simulator choice; the AWS documentation does not state what happens to earlier notifications.
- Notification hubs: the User Guide says "You must select at least one notification hub before you create any notification configurations." ([notification hubs](https://docs.aws.amazon.com/notifications/latest/userguide/notification-hubs.html)) The simulator has no hubs and creates configurations without one.
- Event rule Regions must be Regions that User Notifications serves, as listed for its endpoints in the pinned botocore 1.41.6 `endpoints.json` (34 commercial Regions), and must not repeat; otherwise CreateEventRule and UpdateEventRule return ValidationException and store nothing. The API reference documents only the Region pattern, so both rules are simulator choices.
- Configuration names may repeat: neither the API reference nor the CloudFormation resource documents a uniqueness rule, and each configuration has its own ARN.
- ResourceNotFoundException and ConflictException carry only the required `resourceId` (the model gives them no `resourceType`). ServiceQuotaExceededException carries the required `resourceType`: `NotificationConfiguration` for the account and per-service limits, `EventRule` and `Channel` for the per-configuration limits. For an event rule or channel limit its `resourceId` is the configuration ARN; the account limit on CreateNotificationConfiguration has no `resourceId`. The type names are simulator choices; the model leaves the member a free string. AccessDeniedException carries only the message.
- The notification headline is cut to 256 characters, the maximum of the ListNotificationEvents summary, ending with `...` when a long branch or repository name does not fit.
- Pagination tokens are bound to the operation, the Region of the request and the filters; a token from another list is a ValidationException.

## Authorization

Each operation checks exactly the IAM actions the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/notifications/notifications.json) lists, on the documented resource, before anything is read or written: configuration operations, TagResource, UntagResource, AssociateChannel, DisassociateChannel and ListChannels on the configuration ARN; GetEventRule, UpdateEventRule and DeleteEventRule on the event rule ARN; GetNotificationEvent on the notification ARN; CreateNotificationConfiguration, ListNotificationConfigurations, CreateEventRule, ListEventRules, ListNotificationEvents and ListTagsForResource on `*`. A create with tags also needs `notifications:TagResource`. A denied request returns AccessDeniedException with HTTP 403 and changes nothing.

## Console and SDK

Open **AWS service catalog** and select **AWS User Notifications**. The panel lists configurations page by page, creates and deletes them, shows the event rules of the selected configuration with their status by Region, creates and deletes rules, associates and disassociates channels, and lists the notifications of the selected Region with their details. It calls the same API as boto3 and the API reference.

`test/e2e/catalog_fixtures/notifications.json` runs in the catalog fixture suite. `test/e2e/notifications_codecommit.py` drives a CodeCommit change into a notification with boto3, checks Region isolation and a restart, and is run by hand against `dist/tenkacloud-simulator`; no CI step runs it.

The finite model `formal/UserNotificationsDelivery.tla` checks matching, Regional reads, retention, cascade, the rule quota and refused writes for one configuration, two Regions and a three-tick clock. It does not prove the Go implementation.
