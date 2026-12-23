# AWS Control Tower and AWS Control Catalog

AWS Control Tower applies controls from the AWS-owned Control Catalog to organizational units of an AWS Organizations organization. Enabling a control in AWS deploys service control policies, AWS Config rules or CloudFormation hooks into the member accounts. The simulator does none of that. It keeps **enabled controls as governance records** in the team's SQLite database, against organizational units of the team's native [AWS Organizations](aws-organizations.md) store, using controls that the **operator supplies as synthetic data**. A **landing zone is a governance record** too: it is created, read, updated, deleted and tagged, and each operation reports what the simulator did not set up. Baselines are not served, because each of their operations deploys resources across the organization ([issue #195](https://github.com/susumutomita/TenkaCloudSimulator/issues/195)).

Sources: the pinned botocore 1.41.6 models `controltower` (2018-05-10, REST JSON) and `controlcatalog` (2018-05-10, REST JSON), their documentation strings, the API references for [EnableControl](https://docs.aws.amazon.com/controltower/latest/APIReference/API_EnableControl.html), [DisableControl](https://docs.aws.amazon.com/controltower/latest/APIReference/API_DisableControl.html), [UpdateEnabledControl](https://docs.aws.amazon.com/controltower/latest/APIReference/API_UpdateEnabledControl.html), [ListEnabledControls](https://docs.aws.amazon.com/controltower/latest/APIReference/API_ListEnabledControls.html), [GetControl](https://docs.aws.amazon.com/controlcatalog/latest/APIReference/API_GetControl.html) and [ListControls](https://docs.aws.amazon.com/controlcatalog/latest/APIReference/API_ListControls.html), the [limitations page](https://docs.aws.amazon.com/controltower/latest/userguide/limits.html), for landing zones the [manifest schemas](https://docs.aws.amazon.com/controltower/latest/userguide/landing-zone-schemas.html), the [launch guide](https://docs.aws.amazon.com/controltower/latest/userguide/lz-api-launch.html), the [prerequisites](https://docs.aws.amazon.com/controltower/latest/userguide/lz-api-prereques.html) and the [version 4.0 changes](https://docs.aws.amazon.com/controltower/latest/userguide/key-changes-lz-v4.html), the [service quotas](https://docs.aws.amazon.com/general/latest/gr/controltower.html) and the service authorization references for [controltower](https://servicereference.us-east-1.amazonaws.com/v1/controltower/controltower.json) and [controlcatalog](https://servicereference.us-east-1.amazonaws.com/v1/controlcatalog/controlcatalog.json).

## Operator-supplied controls

```
tenkacloud-simulator --controlcatalog-controls-file controls.json
```

The file is one JSON document, at most 1 MiB, a regular file (not a link or device), read once at start-up. It holds `{"controls": [...]}`; each element has the official `GetControl` output shape:

```json
{"controls": [{
  "Arn": "arn:aws:controlcatalog:::control/synthetic1",
  "Name": "Synthetic control", "Description": "Synthetic", "Behavior": "PREVENTIVE", "Severity": "HIGH",
  "RegionConfiguration": {"Scope": "REGIONAL", "DeployableRegions": ["us-east-1"]},
  "Implementation": {"Type": "AWS::Config::ConfigRule", "Identifier": "SYNTHETIC_RULE"},
  "Parameters": [{"Name": "AllowedRegions"}], "CreateTime": "2024-05-01T00:00:00Z"}]}
```

Every element is validated against the pinned model (required members, enums, patterns, lengths, unknown members) and the rules the documentation states: the ARN has the global form `arn:aws:controlcatalog:::control/<id>` that `ListControls` returns and is unique; a `REGIONAL` control lists its `DeployableRegions` and a `GLOBAL` control has none; parameter names and Regions do not repeat. A repeated key, trailing data or nesting deeper than 16 levels is refused. A bad file stops the start; nothing is half loaded. At most 500 elements per list (a local limit). Without the flag a process has no controls: `ListControls` is empty, `GetControl` and `EnableControl` answer `ResourceNotFoundException`. Every control in the file is synthetic data chosen by the operator, never an AWS control definition.

The file may also hold the hierarchy above the controls. AWS publishes no list of its domains, objectives and common controls with their ARNs and dates, so the simulator has none of its own. The optional lists `domains`, `objectives` and `commonControls` have the official `DomainSummary`, `ObjectiveSummary` and `CommonControlSummary` shapes. An objective names a domain of the file, and a common control an objective of the file and that objective's domain, each by `Arn` and `Name`; anything else stops the start.

```json
{"controls": [],
 "domains": [{"Arn": "arn:aws:controlcatalog:::domain/d1", "Name": "Synthetic domain", "Description": "Synthetic",
   "CreateTime": "2024-05-01T00:00:00Z", "LastUpdateTime": "2024-05-01T00:00:00Z"}],
 "objectives": [{"Arn": "arn:aws:controlcatalog:::objective/o1", "Name": "Synthetic objective", "Description": "Synthetic",
   "Domain": {"Arn": "arn:aws:controlcatalog:::domain/d1", "Name": "Synthetic domain"},
   "CreateTime": "2024-05-01T00:00:00Z", "LastUpdateTime": "2024-05-01T00:00:00Z"}]}
```

## Operations

| Service | Operation | Simulated behaviour |
| --- | --- | --- |
| controlcatalog | ListControls | The operator's controls ordered by ARN, filtered by `Filter.Implementations.Types` and `.Identifiers` (AND across the two). `MaxResults` 1 to 100, default 20 (simulator choice); `NextToken` is bound to the Region and filter. |
| controlcatalog | GetControl | A control by its Control Catalog ARN. The Control Tower form `arn:aws:controltower:<region>::control/<id>` answers `ValidationException`: AWS maps it, the simulator holds no mapping. |
| controlcatalog | [ListDomains](https://docs.aws.amazon.com/controlcatalog/latest/APIReference/API_ListDomains.html), [ListObjectives](https://docs.aws.amazon.com/controlcatalog/latest/APIReference/API_ListObjectives.html), [ListCommonControls](https://docs.aws.amazon.com/controlcatalog/latest/APIReference/API_ListCommonControls.html) | The operator's lists ordered by ARN; empty without them. `ObjectiveFilter.Domains` and `CommonControlFilter.Objectives` take one ARN; more answer `ValidationException`, because the reference says they are not supported. Paging as in ListControls. |
| controltower | EnableControl | `controlIdentifier` names a control of the file (Control Catalog ARN form only) that is deployable in the request Region. `targetIdentifier` is `arn:aws:organizations::<account>:ou/<org>/<ou>` of a live OU of the team's organization managed by the simulator account (another form, a root or an account answers `ValidationException`; a missing OU `ResourceNotFoundException`). `parameters` keys must be parameter names of the control and appear once; values are any JSON; at most 100 parameters and 32 KiB of JSON (local limits). Tags are stored. A control already enabled on the target in the Region answers `ValidationException` (400) with a message containing "already enabled". The API reference does not name this error; the [AWS SDK code library examples for EnableControl](https://docs.aws.amazon.com/code-library/latest/ug/controltower_example_controltower_EnableControl_section.html) (Python, Java, .NET) catch a `ValidationException` whose message contains "already enabled" and treat it as an already enabled control, so clients written from them work unchanged. |
| controltower | GetEnabledControl | Details with `statusSummary.status` `SUCCEEDED`, the last operation, `driftStatusSummary.driftStatus` `UNKNOWN` and the parameters. |
| controltower | ListEnabledControls | Enabled controls of the Region in creation order; `targetIdentifier` must be a live OU, `includeChildren` adds the OUs below it. Filters `controlIdentifiers`, `statuses` and `driftStatuses` match the reported values; `parentIdentifiers`, `inheritanceDriftStatuses` and `resourceDriftStatuses` match nothing because none is reported. `maxResults` 1 to 200, default 100 (simulator choice). |
| controltower | UpdateEnabledControl | Replaces the parameters. Parameters equal to the current ones answer `ValidationException`, because the reference says a `SUCCEEDED` control does not accept them. |
| controltower | DisableControl | By `enabledControlIdentifier`, or by both `controlIdentifier` and `targetIdentifier`; another combination answers `ValidationException` (simulator choice, the reference marks all three optional). Removes the record and its tags. |
| controltower | GetControlOperation, ListControlOperations | `ENABLE_CONTROL`, `DISABLE_CONTROL` and `UPDATE_ENABLED_CONTROL` of the Region for 90 days ("The operation is available for 90 days"), newest first, with every documented filter. `maxResults` 1 to 100, default 100 (simulator choice). |
| controltower | TagResource, UntagResource, ListTagsForResource | On enabled controls of the Region, at most 200 tags each (a local limit equal to the model's per-request maximum; `ValidationException`). Also on the landing zone. Enabled baseline ARNs never exist and answer `ResourceNotFoundException`. TagResource and UntagResource answer 204. |

Every control operation completes when it is answered: the operation reports `SUCCEEDED` with equal start and end times, and an enabled control's status `SUCCEEDED` means only that the record was stored. `IN_PROGRESS`, `FAILED` and `UNDER_CHANGE` are never reported because no asynchronous work exists. Operation records are evaluated against the engine clock on every read; older ones are deleted by later writes, and at most 10,000 are kept per Region, oldest removed first (a local limit). Enabled controls do not expire. Timestamps are ISO 8601 strings, as the model's `iso8601` timestamp format specifies; the simulator writes them with milliseconds (its choice, the model does not require a precision).

Not served (HTTP 501 `UnknownOperationException`): `ResetEnabledControl`, `ResetLandingZone` (it repairs deployed resources, and there are none), every baseline operation (`ListBaselines`, `GetBaseline`, `EnableBaseline`, `DisableBaseline`, `GetEnabledBaseline`, `ListEnabledBaselines`, `UpdateEnabledBaseline`, `ResetEnabledBaseline`, `GetBaselineOperation`), and Control Catalog's `ListControlMappings` (the file holds no mapping between controls and frameworks or common controls).

## Landing zones

| Operation | Simulated behaviour |
| --- | --- |
| [CreateLandingZone](https://docs.aws.amazon.com/controltower/latest/APIReference/API_CreateLandingZone.html) | Stores the version, manifest, `remediationTypes` and tags in the request Region, which becomes the home Region. |
| [GetLandingZone](https://docs.aws.amazon.com/controltower/latest/APIReference/API_GetLandingZone.html) | By ARN or identifier, in the home Region. The manifest is returned as stored (`{}` when none was given); `latestAvailableVersion` is 4.0. |
| [ListLandingZones](https://docs.aws.amazon.com/controltower/latest/APIReference/API_ListLandingZones.html) | The one landing zone of the account, [from every Region](https://docs.aws.amazon.com/controltower/latest/userguide/lz-api-list.html). |
| [UpdateLandingZone](https://docs.aws.amazon.com/controltower/latest/APIReference/API_UpdateLandingZone.html) | Replaces the version and, when given, the manifest and `remediationTypes`; what the request leaves out stays (simulator choice). A lower version answers `ValidationException`. |
| [DeleteLandingZone](https://docs.aws.amazon.com/controltower/latest/APIReference/API_DeleteLandingZone.html) | Removes the record and its tags. Enabled controls stay. |
| [GetLandingZoneOperation](https://docs.aws.amazon.com/controltower/latest/APIReference/API_GetLandingZoneOperation.html), [ListLandingZoneOperations](https://docs.aws.amazon.com/controltower/latest/APIReference/API_ListLandingZoneOperations.html) | `CREATE`, `UPDATE` and `DELETE` of the Region for 90 days, newest first, filtered by type and status. |

**What an operation reports.** The simulator creates no account, organizational unit, role, stack, log bucket or service integration. Every operation ends when it is answered, and its result follows from the manifest alone:

- Each part of the manifest except `governedRegions` is something AWS would set up, unless its `enabled` flag is `false` (`backup` of version 3 is off by default). When there is such a part, the operation is `FAILED`, its `statusMessage` names the parts that were not set up, and the landing zone's status is `FAILED`. The record is stored and can be updated, tagged and deleted.
- Version 4.0 allows a landing zone [without any service integration](https://docs.aws.amazon.com/controltower/latest/userguide/key-changes-lz-v4.html): no manifest, or one with every integration disabled. It asks for no part to be set up, so the operation is `SUCCEEDED` and the status `ACTIVE`, which means only that the record is stored. AWS also [establishes a trusted relationship with Organizations](https://docs.aws.amazon.com/controltower/latest/userguide/controls-dedicated-env-notes.html) for drift detection and for tracking accounts and OUs; the simulator does not.
- Version 3 requires organizational units and security roles, so its operations always end `FAILED`.
- `DELETE` ends `SUCCEEDED`.

`IN_PROGRESS` and `PROCESSING` are never reported, and `driftStatus` is left out because drift is not checked.

**What is refused** with `ValidationException`: a version other than 3.1, 3.2, 3.3 and 4.0 (the ones with a published schema); a manifest that does not match the schema of its version; a version 3 landing zone without a manifest; in version 4.0, `securityRoles` enabled without `config`, or `accessManagement` or `backup` enabled without `securityRoles`; a landing zone without a native organization managed by the simulator account. A second landing zone in any Region answers `ConflictException` (409, simulator choice: the reference does not name the error).

Differences: `customLoggingBucket` is accepted in version 4.0 as the launch guide shows it, although the published schema leaves it out, and unknown members of `config.configurations`, which that schema lets pass, are refused. The accounts, KMS keys, buckets and Regions that a manifest names are not looked up. Landing zone identifiers are 16 lowercase letters or digits. AWS lists the governed accounts through [ListEnabledBaselines](https://docs.aws.amazon.com/controltower/latest/userguide/types-of-baselines.html) with `includeChildren`; baselines are not served, so nothing here lists them. The accounts are in the Organizations store. Deleting the organization does not remove the landing zone.

## Differences from AWS

- Nothing is deployed, enforced or checked. Drift is never computed, so it is `UNKNOWN`; `targetRegions`, `parentIdentifier` and drift types are not reported.
- AWS requires a landing zone and a registered OU before a control can be enabled; the simulator requires neither and checks only that the OU exists in the team's organization. Deleting the OU in Organizations does not remove its enabled controls; they stay listed and can be disabled.
- AWS permits only Strongly recommended and Elective controls (plus the Region deny control); the catalog file has no guidance member, so this is not checked.
- The concurrency quotas of the limitations page (100 control operations, 10 in progress) cannot be reached because every operation finishes at once. The 500 enabled controls per Region, 200 tags, 100 parameters, 32 KiB parameters and 10,000 operation records are simulator limits; AWS documents no such quotas.
- Enabled control identifiers are 16 uppercase letters or digits (simulator choice).
- A parameter `value` is a document. Its numbers are stored and returned exactly as written: `1.50` stays `1.50`, and digits beyond the precision of a double are kept. A number beyond the range of a double, such as `1e400`, answers `ValidationException`. This is a simulator rule for every document member of the catalog; whether AWS accepts such a number was not verified.

## IAM

Authorization precedes every lookup, so a denied caller cannot tell whether a resource exists, and a refused call changes nothing. The checked actions follow the `Operations[].AuthorizedActions` list of the service authorization references, including the legacy guardrail actions it names:

| Operation | Actions checked (resource) |
| --- | --- |
| EnableControl | `controltower:EnableControl` (new enabled control ARN), `controltower:EnableGuardrail` (`*`), `controltower:TagResource` (new ARN, only with tags) |
| DisableControl | `controltower:DisableGuardrail` (`*`), `controltower:DisableControl` (by pair first on `arn:aws:controltower:<region>:<account>:enabledcontrol/*`, then on the found ARN) |
| GetEnabledControl | `controltower:DescribeGuardrailForTarget` (`*`), `controltower:GetEnabledControl` (ARN) |
| ListEnabledControls | `controltower:ListEnabledControls`, `controltower:ListGuardrailsForTarget` (`*`) |
| UpdateEnabledControl, TagResource, UntagResource, ListTagsForResource | their own action (ARN) |
| GetControlOperation, ListControlOperations | their own action (`*`) |
| GetControl | `controltower:DescribeGuardrail` (`*`), `controlcatalog:GetControl` (control ARN) |
| ListControls | `controlcatalog:ListControls`, `controltower:ListGuardrails` (`*`) |
| ListDomains, ListObjectives, ListCommonControls | their own action (`*`) |
| CreateLandingZone | `controltower:CreateLandingZone` (`*`), `controltower:TagResource` (new ARN, only with tags) |
| GetLandingZone, UpdateLandingZone, DeleteLandingZone | their own action (landing zone ARN) |
| ListLandingZones, GetLandingZoneOperation, ListLandingZoneOperations | their own action (`*`) |

For the landing zone operations the service authorization reference also names legacy console actions such as `controltower:SetupLandingZone`. They are not checked: the policy in the [API prerequisites](https://docs.aws.amazon.com/controltower/latest/userguide/lz-api-prereques.html), which AWS describes as the permissions needed to call the landing zone APIs, does not contain them.

Condition keys (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`) are not evaluated. Errors use the statuses of the API reference: `AccessDeniedException` 403, `ValidationException` 400, `ResourceNotFoundException` 404, `ServiceQuotaExceededException` 402. `ConflictException` (409) is answered for a second landing zone; control operations never answer it, because each completes at once and no concurrent change is in progress.

## Storage

Tables `aws_ct_enabled_controls`, `aws_ct_tags`, `aws_ct_operations` and `aws_ct_landing_zone_operations` of the team database; the landing zone and its tags are a row of the catalog store. Start-up creates them and writes no row. Records are per Region and survive a restart; a restart without the controls file keeps every enabled control and its stored parameter names, so updates and disables still work. A damaged stored row answers HTTP 500 and is left as it was. A database of an earlier release gets the new table at the next start and keeps its rows.

## Console and SDK

Open **AWS service catalog** and select **AWS Control Tower**. The panel lists enabled controls of the selected Region (ten per page, following `nextToken`), enables a control chosen from the operator's catalog (it follows every `NextToken` of `ListControls`) on an OU ARN with optional parameters given as a JSON object, disables a control after confirmation and shows the newest operations. Each list keeps its own error. It calls the same API as boto3. The panel does not show landing zones; use an SDK, the AWS CLI or the API reference page.

`test/e2e/catalog_fixtures/controltower.json` and `controlcatalog.json` run with the catalog fixtures (`test/e2e/aws_catalog_fixtures.py`, with the synthetic file of `test/e2e/control_tower.py`). `test/e2e/control_tower_workflow.py` drives the SDK and the console through a restart; it is run by hand, no CI step runs it.

The finite model `formal/ControlTowerEnabledControls.tla` checks catalog-only controls, live targets, one enabled control per Region, control and target, Region isolation of disables, the per-Region limit and the 90-day visibility of operations. It does not prove the Go implementation.
