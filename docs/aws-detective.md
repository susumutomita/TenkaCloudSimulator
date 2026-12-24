# Amazon Detective

The simulator keeps one Amazon Detective **behavior graph** per Region and the **member accounts** its administrator account invites, as records in each team's SQLite database. An **investigation** reads the CloudTrail events that the simulator recorded since the graph was created, and the GuardDuty findings made from them. VPC Flow Logs, EKS audit logs and Security Hub findings are not read, and there are no entity profiles or finding groups. The behaviour below follows the pinned botocore 1.41.6 model (API version 2018-10-26, 29 operations, `rest-json`) and the official pages named in each section. Where an official text does not decide a case, this page says so.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Behavior graph | CreateGraph, ListGraphs, DeleteGraph | The simulator account (`000000000000`) is the administrator account. CreateGraph in a Region that already has a graph returns the ARN of that graph and changes nothing, tags included: the operation documents that it "always returns the same behavior graph ARN" and "does not create a new behavior graph". Whether AWS applies the tags of such a repeated call is not documented. DeleteGraph removes the graph, its members and its investigations at once, where AWS "queues it to be deleted". A graph ARN is never reused. |
| Members | CreateMembers, GetMembers, ListMembers, DeleteMembers | See "Members" below. |
| Investigations | StartInvestigation, GetInvestigation, ListInvestigations, UpdateInvestigationState, ListIndicators | See "Investigations" below. |
| Tags | TagResource, UntagResource, ListTagsForResource | The behavior graph, by ARN. CreateGraph and TagResource accept only tag keys of the official pattern `^(?!aws:)[a-zA-Z+-=._:/]+$` (in the class, `+-=` is the range from `+` to `=`), 1 to 128 characters, at most 50 tags. UntagResource does not apply the pattern: the previous release stored any key, such a key stays listed after the upgrade, and it must remain removable. |

The other 14 operations of the pinned model return `UnknownOperationException` with HTTP 501 and reach neither authorization nor storage:

| Operations | Why they are refused |
| --- | --- |
| AcceptInvitation, RejectInvitation, DisassociateMembership, ListInvitations | They are called by an invited member account. A simulator process hosts one account, the administrator account, so no caller is a member account. |
| StartMonitoringMember | It applies to a member in `ACCEPTED_BUT_DISABLED`, a status no local member reaches. |
| ListDatasourcePackages, UpdateDatasourcePackages, BatchGetGraphMemberDatasources, BatchGetMembershipDatasources | The optional packages are EKS audit logs and Security Hub findings, which the simulator does not have. |
| EnableOrganizationAdminAccount, DisableOrganizationAdminAccount, ListOrganizationAdminAccounts, DescribeOrganizationConfiguration, UpdateOrganizationConfiguration | The organization behavior graph and delegated administration are not modeled. |

A name that the pinned model does not define is not a Detective operation here; such a request is answered by the catalog as an unknown route, not with 501.

## Members

The page "Managing invited member accounts in Detective" describes the flow: the administrator gives an account identifier and root user email address, Detective validates that the address belongs to the account, sends the invitation, and the member account accepts or declines.

- **Verification.** The only accounts a simulator process knows besides its own are those of its local [AWS Organizations](aws-organizations.md) ledger, created with Organizations `CreateAccount` in the same team. CreateMembers looks each account up there, in the same transaction that stores the member. An account whose identifier and email address match a ledger account is stored as `INVITED` with `InvitedTime`. Any other account is stored as `VERIFICATION_FAILED` without `InvitedTime`, as the documented meaning of that status is that "the account and email address provided for the member account do not match". The ledger compares email addresses without regard to case; whether AWS does is not documented. The account does not have to be a current member of the organization. Verification is immediate, so `VERIFICATION_IN_PROGRESS` is never reported.
- **No email.** The simulator sends no invitation email. CreateMembers therefore requires `DisableEmailNotification` to be `true` and refuses `Message`, both with `ValidationException`. This is stricter than AWS, where `DisableEmailNotification` defaults to `false`; accepting the default would claim an email that is never sent.
- **No answer.** No local caller is a member account, so a member stays `INVITED` or `VERIFICATION_FAILED` until DeleteMembers or DeleteGraph removes it. `ENABLED` and `ACCEPTED_BUT_DISABLED` are never reported. A member that failed verification is not verified again later; remove it and invite it again.
- **Unprocessed accounts.** CreateMembers returns in `UnprocessedAccounts`, and leaves unchanged, an account that is already a member (documented), an account repeated in the same request and the administrator account. GetMembers and DeleteMembers report there the accounts that are not members, and the administrator account (the operation documents that it "cannot use DeleteMembers to remove their own account"). The `Reason` texts are the simulator's own: the documentation defines `Reason` as a string and lists no values.
- **Response members.** A member reports `AccountId`, `EmailAddress` (as supplied), `GraphArn`, `AdministratorId`, the deprecated `MasterId`, `Status`, `InvitationType` `INVITATION`, `UpdatedTime` and, when invited, `InvitedTime`. It reports no `DisabledReason`, `DatasourcePackageIngestStates`, `VolumeUsageByDatasourcePackage` or deprecated volume member, because no data source package or data volume is modeled. Timestamps are ISO 8601 strings with milliseconds, the format the model declares. DeleteMembers leaves `AccountIds` out when it removed no account, because the official list holds at least one identifier; whether AWS returns an empty list instead is not documented.
- **Input rules.** `Accounts` and `AccountIds` hold 1 to 50 entries, an account identifier is 12 digits, and an email address is 1 to 64 characters and follows the official pattern (a local part, then domain labels of letters, digits and inner hyphens, then a top-level label of 2 to 63 letters). The local part may not contain a line break, which the pattern's `.` excludes: CR, LF, U+0085, U+2028 and U+2029, the characters a Java `.` does not match (an ECMAScript `.` matches U+0085; which of the two AWS applies was not checked). Nor may it contain any other ASCII control character (U+0000 to U+001F and U+007F), which is the simulator's own rule: the pattern would allow them, and the simulator stores and compares the address as text. Such an address is refused with `ValidationException` and nothing of the request is stored.

## Investigations

AWS states that an investigation "uses machine learning models and threat intelligence". It publishes the indicator types, but not how it detects them or how it rates the severity. The simulator does not imitate either. It reports what recorded events prove, by the rules below, which are its own.

| Operation | Local behaviour |
| --- | --- |
| [StartInvestigation](https://docs.aws.amazon.com/detective/latest/APIReference/API_StartInvestigation.html) | Investigates one IAM user or role, the entity types that Detective investigates. The [scope time](https://docs.aws.amazon.com/detective/latest/userguide/run-investigations.html) is 3 hours to 30 days, as documented. A scope that ends in the future is refused (a simulator rule). The result is computed and stored at once, with `Status` `SUCCESSFUL`. Later events do not change it. |
| [GetInvestigation](https://docs.aws.amazon.com/detective/latest/APIReference/API_GetInvestigation.html) | Returns every member except `Severity`. |
| [ListInvestigations](https://docs.aws.amazon.com/detective/latest/APIReference/API_ListInvestigations.html) | "Lists all active Detective investigations": archived ones appear only when `FilterCriteria.State` is `ARCHIVED`. Also filters by `Status`, `EntityArn` and `CreatedTime`. Newest first unless `SortOrder` is `ASC` (the default order is the simulator's choice). |
| [UpdateInvestigationState](https://docs.aws.amazon.com/detective/latest/APIReference/API_UpdateInvestigationState.html) | Sets `ACTIVE` or `ARCHIVED`. AWS [keeps archived investigations for 90 days](https://docs.aws.amazon.com/detective/latest/userguide/archive-investigation.html); the simulator keeps them until the graph is deleted. |
| [ListIndicators](https://docs.aws.amazon.com/detective/latest/APIReference/API_ListIndicators.html) | Returns the stored indicators, or those of one `IndicatorType`. |

**Events of a graph.** Detective [begins ingesting source data when it is enabled](https://docs.aws.amazon.com/detective/latest/userguide/detective-source-data-about.html), so only events of the graph's Region that were recorded after CreateGraph count. Events carry whole seconds; in the second of the creation, the last recorded `CreateGraph` event decides what came before. The [event history](aws-cloudtrail.md#event-history) is bounded, so an event it dropped is no longer seen. A graph created by an earlier release works the same way.

**Entity.** An event belongs to the entity when its `userName` is the last part of the ARN. Local identities are names, so the user and the role of one name are the same activity. When the graph holds no event of the entity up to the end of the scope, StartInvestigation returns `ResourceNotFoundException`. The error AWS returns in that case is not documented.

| Indicator | Simulator rule |
| --- | --- |
| `TTP_OBSERVED` | A recorded CloudTrail `StopLogging` (rule `trail-logging-stopped`) or `DeleteTrail` (`trail-deleted`), counted by source address in `APISuccessCount` and `APIFailureCount`. `Procedure` names the rule and the first event. The tactic and technique are those of [MITRE ATT&CK T1685.002](https://attack.mitre.org/techniques/T1685/002/), whose text names disabling a CloudTrail trail. |
| `NEW_USER_AGENT` | The entity used a user agent in the scope that none of its earlier events in the graph carries. An entity without an event before the scope has nothing to compare with and gets no such indicator. `IsNewForEntireAccount` is true when no event of any identity before the scope carries it. |
| `RELATED_FINDING` | A GuardDuty finding made from one of the entity's events in the scope (see [GuardDuty](aws-guardduty.md#findings-from-recorded-events)). Sample findings have no event, and [suppressed findings are not sent to Detective](https://docs.aws.amazon.com/guardduty/latest/ug/findings_suppression-rule.html); every archived finding is left out, because GuardDuty here does not record which rule archived it. While a stored GuardDuty suppression rule cannot be evaluated, new events have no known finding, so StartInvestigation is refused with `ValidationException` that names the rule. |

`IMPOSSIBLE_TRAVEL`, `FLAGGED_IP_ADDRESS`, `NEW_GEOLOCATION`, `NEW_ASO` and `RELATED_FINDING_GROUP` need geolocation, network ownership, threat intelligence or finding groups. They are never reported, and ListIndicators answers `ValidationException` for them instead of an empty list. `Severity` is left out of every answer, and a `Severity` filter or an order by `SEVERITY` is refused with `ValidationException`.

## Limits and pagination

- A graph holds at most 500 investigations, each with at most 64 KiB of stored data. Both are simulator bounds; past them StartInvestigation returns `ValidationException`. The API has no operation that deletes an investigation.
- ListInvestigations and ListIndicators return at most `MaxResults` (1 to 100) items, 100 without it. A `NextToken` is bound to the operation, Region and the rest of the request, and does not expire after the documented 24 hours.

- A behavior graph holds at most **1,200 member accounts**, the quota "Number of member accounts" of the page "Amazon Detective Regions and quotas". Every stored member counts, whatever its status. A CreateMembers request that would pass the quota is refused whole with `ServiceQuotaExceededException` (HTTP 402) and stores nothing; accounts that would be unprocessed do not count. The error carries no `Resources` member, because the documentation lists no values for it. The data volume quotas of the same page do not apply: no data volume is measured.
- One behavior graph per Region and account, as the page "Enabling Detective" states.
- ListMembers returns members in invitation order. A page holds at most `MaxResults` (1 to 200) and 200 without it; the documentation states the maximum but no default, so the default is the simulator's choice. `NextToken` is bound to the operation, Region and graph that issued it; any other token returns `ValidationException`. A member removed between two pages is skipped. ListGraphs uses the catalog's generic list with the same members.

## Authorization

Each operation checks the `detective:` actions that the machine-readable [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/detective/detective.json) lists for it under `Operations[].AuthorizedActions`: its own action and, for CreateGraph, also `TagResource`. The simulator checks `TagResource` only when the call carries `Tags`, on the ARN of the graph the call would create. A principal with these actions sees what the graph derives from recorded CloudTrail events and GuardDuty findings without permission for those services, as in AWS. The human-readable action table of the reference could not be read from this environment, so its "dependent actions" column was not compared.

- CreateGraph and ListGraphs: `*`. The reference lists no resource type for them.
- Every other bound operation: the behavior graph ARN given in the request, as written.

Authorization comes before any read, so a denied caller cannot tell a missing graph from an existing one. `AccessDeniedException` is HTTP 403, as the Errors section of each operation's API reference page states. A graph of another Region or account answers `ResourceNotFoundException` (HTTP 404). A refused call changes nothing.

## Errors

| Case | Error | HTTP |
| --- | --- | --- |
| Malformed input, a refused scope time, entity, filter or indicator type, `Message`, `DisableEmailNotification` not `true`, an invalid tag key, an invalid `NextToken` | `ValidationException` | 400 |
| IAM denial | `AccessDeniedException` | 403 |
| No such behavior graph in the Region, no such investigation, no recorded activity of the entity, or no such resource for a tag operation | `ResourceNotFoundException` | 404 |
| Member quota | `ServiceQuotaExceededException` | 402 |
| Unbound operation | `UnknownOperationException` | 501 |
| Storage failure, damaged stored row | `InternalServerException` | 500 |

The served API reference lists 200, 400, 403 and 404 for CreateMembers; the 402 of the member quota is not listed there, because the shared reference generator has no entry for it.

CreateGraph models no `ValidationException`; malformed CreateGraph input is still answered with that code and HTTP 400. The simulator never returns `ConflictException` or `TooManyRequestsException`.

## Persistence

Graphs are rows of the catalog table; members are rows of `aws_detective_members`, deleted with their graph by a foreign key. Investigations are rows of the catalog table and hold their indicators. State survives a restart, including issued pagination tokens. A graph stored by the previous release (which had no members) is served unchanged and can take members. Start-up writes no row and does not fail on a damaged member row; reading that row answers HTTP 500 and leaves it in place.

## Console and API reference

Open **AWS service catalog → Amazon Detective**. The panel **Behavior graph members** enables Detective when the Region has no graph, lists the members page by page with the API's `NextToken`, invites one account and removes a member. The graph list, the member list and the last change each show their own error. When the graph list fails, the panel shows the error and neither a graph nor members, because it no longer knows whether the graph exists. The Scalar reference is at `/_simulator/docs/catalog.html?api=detective`.

## Verification

- Go tests: `go test -run TestDetective ./internal/aws/catalog/`.
- Console unit tests: `node --test tools/console/test/detective-members.test.mjs` (run by CI).
- SDK fixture, run by `test/e2e/aws_catalog_fixtures.py detective` with boto3 1.42.0 against the built binary.
- `test/e2e/detective_members.py` drives the workflow with boto3 against the built binary, including a local Organizations account, a restart, a second Region and a second team. No CI step runs it; it is run by hand.
- `formal/DetectiveMembership.tla` is a finite model of graph and member state with a quota of one; its invariants observe the authorization decision and the storage outcome of each request. It is not a proof of the Go code.

## Official sources

Read on 2026-12-23 for investigations: the pages linked in that section, the StartInvestigation, SortCriteria, FilterCriteria and IndicatorDetail pages of the API reference and the service authorization reference.

Read on 2026-12-10: the API reference pages of CreateGraph, CreateMembers, DeleteMembers, GetMembers, ListMembers, DeleteGraph, StartInvestigation, UnprocessedAccount and Common Error Types; the user guide pages "Amazon Detective Regions and quotas", "Enabling Detective", "Disabling Amazon Detective", "Managing invited member accounts in Detective", "Inviting individual accounts to a behavior graph", "Viewing the list of accounts", "Removing member accounts from a behavior graph", "Available actions for accounts", "Effect of account actions on behavior graphs", "Detective Investigation", "Running a Detective Investigation" and "Document history"; and "Amazon Detective endpoints and quotas" in the AWS General Reference. The document history lists no end of support for the service or for a bound operation.
