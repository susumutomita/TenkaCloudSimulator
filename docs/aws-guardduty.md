# Amazon GuardDuty findings, suppression rules and member accounts

The simulator serves GuardDuty detectors, filters, sample findings and member accounts through the official REST JSON API (`guardduty`, API version 2017-11-28, botocore 1.41.6). State is stored in the team's SQLite database, survives restarts, and is separate per Region. The console page **Service catalog → Amazon GuardDuty** lists, generates and archives findings and adds and deletes member accounts against the same API.

Nothing is detected. GuardDuty has no API that accepts events, and the simulator reads no CloudTrail, VPC Flow Logs, DNS, EKS, runtime, S3 or malware data. Every finding is a sample finding created by `CreateSampleFindings`. Nothing is published to EventBridge, Security Hub, Detective or S3, and no service-linked role is created.

## Operations

| Operation | Behaviour |
| --- | --- |
| `CreateDetector`, `GetDetector`, `ListDetectors`, `UpdateDetector`, `DeleteDetector` | One enabled detector per Region (quota: 1 detector per account per Region). `Enable` false, `DataSources` and `Features` are refused with `BadRequestException`. Deleting a detector deletes its filters, findings and members. |
| `CreateFilter`, `GetFilter`, `ListFilters`, `UpdateFilter`, `DeleteFilter` | At most 100 filters per detector (documented quota). `FindingCriteria` must contain 1 to 50 attributes that the simulator can evaluate (below). |
| `CreateSampleFindings` | Creates one finding for each listed type (duplicates once). `FindingTypes` is required; see the supported types below. |
| `ListFindings` | Evaluates `FindingCriteria`, sorts by `SortCriteria`, pages with `MaxResults` (1 to 50, default 50) and `NextToken`. |
| `GetFindings` | Returns the retained findings of the detector among the listed IDs; unknown IDs are omitted. |
| `ArchiveFindings`, `UnarchiveFindings`, `UpdateFindingsFeedback` | Change every listed finding, or none when one ID is not a retained finding of the detector (`BadRequestException`). `Comments` is stored and returned by no operation. |
| `CreateMembers`, `GetMembers`, `ListMembers`, `DeleteMembers` | Members of the detector's administrator account (below). |
| `TagResource`, `UntagResource`, `ListTagsForResource` | Detectors and filters. |

Every other official GuardDuty operation, including `GetFindingsStatistics`, `InviteMembers`, `DisassociateMembers`, `GetMemberDetectors`, `UpdateMemberDetectors`, `StartMonitoringMembers`, `StopMonitoringMembers`, invitations, IP and threat sets, publishing destinations, malware protection, coverage, usage and organization operations, returns HTTP 501 `UnknownOperationException`.

Missing detectors and filters, invalid input and simulator limits return HTTP 400 `BadRequestException`, the only client error the official model defines for these operations. Authorization runs before the detector is looked up, so a denied caller learns nothing about it.

## IAM

Each operation checks the action of the same name, for example `guardduty:ListFindings`. The [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonguardduty.html) lists no resource type for the findings and member actions, so they are evaluated against `*`. The detector and filter operations that the reference ties to the `detector` or `filter` resource type use that ARN. Two differences from the reference remain from before this change: `CreateDetector`, `ListDetectors` and `ListFilters`, for which the reference lists no resource type, are checked against the new detector's ARN, `arn:aws:guardduty:<region>:<account>:detector/*` and `<detector ARN>/filter/*`, so a policy that allows them only on `*` still works but one scoped to other ARNs can differ; and the reference also lists `guardduty:TagResource` for `CreateDetector` and `CreateFilter`, which the simulator does not check.

## Sample findings

The [sample findings page](https://docs.aws.amazon.com/guardduty/latest/ug/sample_findings.html) says that `CreateSampleFindings` generates a sample finding matching a finding type and that samples carry `"sample": true` in `additionalInfo`. The simulator generates only these types, taken from the [IAM](https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_finding-types-iam.html) and [S3](https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_finding-types-s3.html) finding-type references, all with resource type `AccessKey`:

| Finding type | Documented default severity | Simulator value |
| --- | --- | --- |
| `Policy:IAMUser/RootCredentialUsage` | Low | 2 |
| `Stealth:IAMUser/CloudTrailLoggingDisabled` | Low | 2 |
| `UnauthorizedAccess:IAMUser/ConsoleLoginSuccess.B` | Medium | 5 |
| `Policy:S3/BucketBlockPublicAccessDisabled` | Low | 2 |
| `Policy:S3/BucketAnonymousAccessGranted` | High | 8 |
| `Policy:S3/BucketPublicAccessGranted` | High | 8 |
| `Stealth:S3/ServerAccessLoggingDisabled` | Low | 2 |

The [severity page](https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_findings-severity.html) gives ranges (Low 1.0 to 3.9, Medium 4.0 to 6.9, High 7.0 to 8.9); the number inside the range is the simulator's choice. `Stealth:IAMUser/PasswordPolicyChange` is not served because its documented severity depends on the change. An omitted or empty `FindingTypes`, which AWS documents as all supported types, is refused because the simulator does not generate every AWS type.

A finding has `AccountId`, `Arn` (`<detector ARN>/finding/<32 hex characters>`), `CreatedAt` and `UpdatedAt` (ISO 8601 with milliseconds), `Id`, `Partition` `aws`, `Region`, `Resource.ResourceType`, `SchemaVersion` `2.0`, `Severity`, `Type` and `Service` (`Archived`, `Count` 1, `DetectorId`, `EventFirstSeen`, `EventLastSeen`, `ServiceName` `guardduty`, `UserFeedback` once given, and `AdditionalInfo.Value` `{"sample":true}` as provenance). No official page read gives an example value for `SchemaVersion`, `Partition` or the finding ARN; these are unverified. `Title`, `Description`, `Confidence` and resource details are not set: the simulator does not invent placeholder resources. Archiving and feedback do not change `UpdatedAt`.

Findings are retained for the documented 90 days after creation ([quotas](https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_limits.html)). Retention is evaluated against the engine clock on every read; an expired finding is no longer listed, returned or changed, and its row is deleted by the next `CreateSampleFindings` on the detector or with the detector. A detector keeps at most 1000 retained findings (a simulator budget).

## Suppression rules and finding criteria

The [suppression rules page](https://docs.aws.amazon.com/guardduty/latest/ug/findings_suppression-rule.html) says that new findings matching a rule are archived automatically. A filter with `Action` `ARCHIVE` archives a matching finding when `CreateSampleFindings` creates it. Existing findings are not changed when a rule is created or updated (the page does not say otherwise). `Rank` is stored and has no effect.

`FindingCriteria` of filters and `ListFindings`, and `SortCriteria.AttributeName`, accept these attributes from the documented list:

| Attribute | Operators |
| --- | --- |
| `accountId`, `region`, `id`, `type`, `resource.resourceType` | `Eq`/`Equals`, `Neq`/`NotEquals` |
| `service.archived` | `Eq`/`Equals`, `Neq`/`NotEquals` with `true` or `false` |
| `severity` | `Eq`/`Equals`, `Neq`/`NotEquals` with the whole numbers `1` to `10`, compared with the integer part of the severity as in the [filter guide](https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_filter-findings.html); `Gt`, `Gte`, `Lt`, `Lte`, `GreaterThan`, `GreaterThanOrEqual`, `LessThan`, `LessThanOrEqual` |
| `updatedAt` | the greater-than and less-than operators with epoch milliseconds |

The official model types `Gt`, `Gte`, `Lt` and `Lte` as 32-bit `Integer` and `GreaterThan`, `GreaterThanOrEqual`, `LessThan` and `LessThanOrEqual` as 64-bit `Long`, so an epoch-millisecond `updatedAt` bound needs a `Long` operator; a value outside the 32-bit range in a short operator is refused.

Attributes are combined with AND; values of one `Eq` are alternatives. An operator takes at most 50 values. Any other attribute, operator or value is refused with `BadRequestException`; `service.additionalInfo.sample` is not supported. Without `SortCriteria` findings are listed in creation order; `OrderBy` defaults to `ASC`.

Filters stored before this version accepted any criteria. They still load and can be read, listed, updated and deleted. While such a filter has `Action` `ARCHIVE` and criteria the simulator cannot evaluate, `CreateSampleFindings` refuses with `BadRequestException` naming the filter, rather than skipping it; update its criteria or action to continue.

## Member accounts

`CreateMembers` takes 1 to 50 account IDs (12 digits) with email addresses that follow the rules in the official `AccountDetail` documentation; an invalid entry refuses the whole request. A new member has `RelationshipStatus` `Created`, which the [relationship page](https://docs.aws.amazon.com/guardduty/latest/ug/administrator_member_relationships.html) describes as added but not yet active. No invitation or email is sent, and no other account exists in the simulator to accept one. The administrator's own account (an account cannot be an administrator and a member at the same time) and an existing member are returned in `UnprocessedAccounts`; the `Result` texts are the simulator's. The [quotas page](https://docs.aws.amazon.com/guardduty/latest/ug/guardduty_limits.html) gives 5000 member accounts associated with an administrator account by invitation. No simulator member is ever associated, so the simulator applies the 5000 to every stored member of the detector instead, and refuses a request that would exceed it.

`GetMembers` and `DeleteMembers` return accounts that are not members in `UnprocessedAccounts`, and refuse the request with `BadRequestException` when an ID is not 12 digits, as `CreateMembers` does (AWS's behaviour for such IDs is not documented). `OnlyAssociated` accepts only the lowercase text `true` or `false`; other spellings are refused. `ListMembers` pages with `MaxResults` (1 to 50, default 50). The default of `OnlyAssociated` is not documented; the simulator treats an omitted value as `true`, and since `Created` members are not associated, they are listed only with `OnlyAssociated=false`. `InvitedAt` and the member's `DetectorId` are not set.

## Pages, Regions and verification

A `NextToken` is bound to the operation, Region, caller and request, and signed with a key stored in the database, so it remains valid after a restart. Each team's simulator process has its own database.

Tests: `internal/aws/catalog/guardduty_findings_test.go` and `guardduty_members_test.go` cover the wire shapes, refusals that store nothing, suppression, criteria, sorting and pages, all-or-nothing updates, retention across two periods, the budget and quota, IAM allow and explicit deny before disclosure, Region isolation, restart, detector deletion, concurrent requests, storage faults and filters written by the previous release. `test/e2e/catalog_fixtures/guardduty.json` runs in the catalog fixture suite. `test/e2e/guardduty_findings.py` drives the workflow with stock boto3 against the built binary, including a restart; no CI step runs it, it is run by hand. `formal/GuardDutyFindings.tla` is a finite model of refusal frames, Region isolation, suppression at creation, the retained-finding budget, retention, detector cascade and member rules; it is not a proof of the implementation.
