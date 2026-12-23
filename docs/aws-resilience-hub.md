# AWS Resilience Hub

The simulator stores resiliency policies, applications and application versions for one team, in the team's own SQLite database and Region. A version is a topology template. An assessment compares a published version with the policy by a few rules of the simulator, not of AWS. Nothing reads, resolves or imports an AWS resource.

## P0 decisions

Sources read on 2026-12-10: the pinned botocore 1.41.6 model `resiliencehub` (API version 2020-04-30, REST-JSON, 63 operations); the API reference pages of `CreateApp`, `UpdateApp`, `DeleteApp`, `DeleteResiliencyPolicy`, `PutDraftAppVersionTemplate`, `DescribeAppVersionTemplate`, `PublishAppVersion`, `ListAppVersions`, `AppVersionSummary`, `StartAppAssessment` and "Common Error Types" (the pages of the assessment operations, linked below, were read on 2026-12-23); the user guide pages "AWS Resilience Hub concepts", "Preparing the application", "Running and managing AWS Resilience Hub resiliency assessments", "Modifying your application", "Publishing a new AWS Resilience Hub application version", "Viewing all the AWS Resilience Hub application versions", "Resilience Checks for AWS services" and "Migrating from AWS Resilience Hub"; the general reference page "AWS Resilience Hub endpoints and quotas"; and the service authorization reference (`resiliencehub.json`).

### Assessments are the simulator's own

AWS describes an assessment as checks of each resource's live configuration that estimate RTO and RPO per Application Component ("Resilience Checks for AWS services"), and does not publish the rules that turn a configuration into seconds. The simulator does not imitate them. Its assessment applies a few rules of its own to the stored topology and policy, and every result says so; see [Assessments](#assessments).

### Availability

The endpoints page lists the service in 20 commercial Regions and both AWS GovCloud (US) Regions; the simulator serves every Region it is configured with and does not restrict the list. The user guide now has a "Next generation Resilience Hub" part with a `/v2` API (systems, services, failure mode assessments); those operations are not in the pinned model and are not served. The pages read state no end-of-support date for the v1 API implemented here ("v1 results remain accessible through v1 APIs during the transition period").

### Dependencies on other services

None of the bound operations calls another service. `eventSubscriptions[].snsTopicArn`, `permissionModel` role names and `awsApplicationArn` are stored as given and never used: no SNS message is published, no role is assumed and no AppRegistry application is read. `ImportResourcesToDraftAppVersion` (CloudFormation stacks, Resource Groups, Terraform state in S3, EKS) is unbound.

## Operations

| Operation | IAM action and resource | Behavior |
| --- | --- | --- |
| `CreateResiliencyPolicy`, `DescribeResiliencyPolicy`, `UpdateResiliencyPolicy`, `DeleteResiliencyPolicy` | the action of the same name on the policy ARN; see Authorization for the dependent action | Stored policy. Software, Hardware and AZ targets are required, Region is optional. At most 10 per Region. |
| `ListResiliencyPolicies`, `ListApps` | the action of the same name on `*` | Lists with the catalog's page tokens. `ListApps` filters by `name`, `appArn` and `awsApplicationArn`. |
| `CreateApp`, `DescribeApp`, `UpdateApp`, `DeleteApp` | the action of the same name on the application ARN; see Authorization for the dependent actions | Stored application with `status` `Active`. The name is unique in its Region. At most 50 per Region. `DeleteApp` also deletes the draft, all versions and all assessments. |
| `PutDraftAppVersionTemplate` | `resiliencehub:PutDraftAppVersionTemplate` on the application ARN | Validates `appTemplateBody` and stores it as the draft, replacing the previous one. Answers `appVersion` `draft`. |
| `PublishAppVersion` | `resiliencehub:PublishAppVersion` on the application ARN | Copies the draft into a new immutable version. Answers `appVersion` `release`, the numeric `identifier` and the `versionName` when one was sent. The draft stays. |
| `DescribeAppVersionTemplate` | `resiliencehub:DescribeAppVersionTemplate` on the application ARN | Returns the template of `draft`, `release` (the latest published version) or a published version's decimal identifier, exactly as stored. |
| `ListAppVersions` | `resiliencehub:ListAppVersions` on the application ARN | Lists published versions, oldest first, with `maxResults` 1 to 100, `nextToken`, `startTime` and `endTime`. |
| [`StartAppAssessment`](https://docs.aws.amazon.com/resilience-hub/latest/APIReference/API_StartAppAssessment.html) | `resiliencehub:StartAppAssessment` on the application ARN; `resiliencehub:TagResource` on the assessment ARN when `tags` are sent | Assesses a published version (`release` or its decimal identifier) in the request and stores the result. A `clientToken` returns the stored assessment for 24 hours. |
| [`DescribeAppAssessment`](https://docs.aws.amazon.com/resilience-hub/latest/APIReference/API_DescribeAppAssessment.html) | `resiliencehub:DescribeAppAssessment` on the application ARN | The assessment with its policy, the compliance per disruption type and the overall `complianceStatus`. |
| [`ListAppAssessments`](https://docs.aws.amazon.com/resilience-hub/latest/APIReference/API_ListAppAssessments.html) | `resiliencehub:ListAppAssessments` on `*` | Lists assessments, oldest first, filtered by `appArn`, `assessmentName`, `complianceStatus` and `invoker`. |
| [`ListAppComponentCompliances`](https://docs.aws.amazon.com/resilience-hub/latest/APIReference/API_ListAppComponentCompliances.html) | `resiliencehub:ListAppComponentCompliances` on the application ARN | The compliance of each Application Component, in template order, with `maxResults` 1 to 100 and `nextToken`. |
| [`DeleteAppAssessment`](https://docs.aws.amazon.com/resilience-hub/latest/APIReference/API_DeleteAppAssessment.html) | `resiliencehub:DeleteAppAssessment` on the application ARN | Deletes the assessment. |
| `TagResource`, `UntagResource`, `ListTagsForResource` | the action of the same name on the resource ARN | Tags of policies, applications and assessments. |

### Authorization

The actions were read from `Operations[].AuthorizedActions` of the service authorization reference (`resiliencehub.json`), operation by operation:

- `CreateApp`: `resiliencehub:CreateApp`, `resiliencehub:TagResource` and `iam:PassRole` (with `iam:PassedToService` `resiliencehub.amazonaws.com`).
- `CreateResiliencyPolicy`: `resiliencehub:CreateResiliencyPolicy` and `resiliencehub:TagResource`.
- `UpdateApp`: `resiliencehub:UpdateApp` and `iam:PassRole` (same condition).
- `StartAppAssessment`: `resiliencehub:StartAppAssessment` and `resiliencehub:TagResource`.
- The other 18 bound operations: the one action of their own name.

The simulator checks the operation's own action on every request, `resiliencehub:TagResource` on the new ARN when a create carries `tags`, and `iam:PassRole` on `arn:aws:iam::<account>:role/<invokerRoleName>` when `permissionModel.invokerRoleName` is sent. A request without tags or without an invoker role does not evaluate the dependent action. `iam:PassRole` is checked first, before anything is looked up, so a caller who may not pass the role learns nothing about the application; a denied request stores nothing. Not evaluated: the `iam:PassedToService` condition (the local authorizer receives the action and the resource only), and `crossAccountRoleArns`, which name roles of other accounts and are stored as given. The role itself is not required to exist.

The reference lists the application, not the assessment, as the resource of the assessment actions, and no resource for `ListAppAssessments`. An assessment that does not exist belongs to no application, so its own ARN is authorized instead.

Authorization runs before the application is looked up, so a denied caller cannot learn whether it exists. `AccessDeniedException` is HTTP 403, `ResourceNotFoundException` 404, `ConflictException` 409, `ValidationException` 400 and `ServiceQuotaExceededException` 402, as the "Errors" sections of the API reference pages state. The other 41 operations of the pinned model answer HTTP 501 `UnknownOperationException`.

The served API reference (`/_simulator/docs`, generated for all catalog services) lists the statuses 200, 400, 403 and 404 for each bound operation. It does not list 402 (`CreateApp`, `CreateResiliencyPolicy` and `StartAppAssessment` over the quota), 409 (`CreateApp` with a name in use, and a concurrent change of the same row) or 500.

### Input patterns the Go regexp engine cannot compile

The catalog validates model patterns with Go's regexp package and skips a pattern it cannot compile. Two patterns of this model are skipped, because their repeat counts exceed the engine's limit of 1,000: `Arn` (`...{0,1023}`) and `NextToken` (`\S{1,2000}`). No other pattern of the bound shapes is skipped.

- `Arn`: every input member of that shape (`appArn`, `assessmentArn`, `policyArn`, `awsApplicationArn`, `resourceArn` and `eventSubscriptions[].snsTopicArn`) is checked by the service itself against the same pattern, with the last repeat written as `{0,1000}{0,23}`. Anything else, including the name of a stored application or policy, answers `ValidationException` before authorization and lookup and changes nothing. A well-formed ARN of another service, Region or account answers `ResourceNotFoundException`.
- `NextToken`: not checked against the pattern. Every list operation accepts only a token it issued for the same request and refuses any other text with `ValidationException`.

## The topology template

`appTemplateBody` is the JSON document the `PutDraftAppVersionTemplate` reference describes: `resources` (each with `logicalResourceId`, `type`, `name`, `additionalInfo`), `appComponents` (each with `name`, `type`, `resourceNames`, `additionalInfo`), `excludedResources.logicalResourceIds`, `version` and `additionalInfo`. The simulator stores and returns it byte for byte.

Refused with `ValidationException`, storing nothing:

- text that is not exactly one JSON object, a repeated object key, or a character outside the model's `AppTemplateBody` pattern;
- a member the reference does not list, at any level;
- a resource without `logicalResourceId.identifier`, `type` or `name`, or an Application Component without `name` or `type`. The reference does not say which members are required; these follow the required members of the API's `LogicalResourceId`, `PhysicalResource` and `AppComponent` shapes;
- `resourceNames` that is not an array of strings. The reference documents "Array of strings", while the second component of its own sample writes a string (`"[testResourceName]"`); the simulator follows the documented type and refuses that form;
- an excluded resource that names more than one of `logicalStackName`, `resourceGroupName`, `terraformSourceName` and `eksSourceName` (the reference: "You can configure only one of the following fields"); `null` and `""` count as not named, as in the sample;
- an `additionalInfo` that is not an object whose values are strings or lists of strings;
- a `version` that is not a number;
- more than 51,200 bytes, 400 resources, 200 Application Components, or a resource named by more than 5 Application Components. These are the default quotas "Template size in bytes", "Number of resources per application", "Number of Application Components per application" and "Number of Application Components per resource" of the endpoints and quotas page. `PutDraftAppVersionTemplate` declares no `ServiceQuotaExceededException`, so they answer `ValidationException`.

Not checked: that `resourceNames` name entries of `resources`, that resource or component names are unique, the values of `type`, and the content of `additionalInfo`. AWS may refuse templates the simulator stores.

## Versions

- A new application has no draft. `DescribeAppVersionTemplate` for `draft` answers `ResourceNotFoundException` and `PublishAppVersion` answers `ValidationException` until a template is stored. What AWS returns for an application nothing was imported into was not verified; the simulator does not invent an initial template.
- `identifier` counts from 1 per application. `ListAppVersions` names the latest published version `release` and earlier ones by their decimal identifier, and does not list the draft. `DescribeAppVersionTemplate` accepts the same names; any other `appVersion` answers `ResourceNotFoundException`. The API reference states none of this (it documents the members only, and the walkthrough shows `draft` and `release`), so the numbering, the names of superseded versions and the absence of the draft are simulator choices.
- `startTime` and `endTime` are inclusive and compared at millisecond precision; a finer bound is truncated. The reference calls them the lower and upper limit and does not say whether they are inclusive. Without `maxResults` a page holds up to 100 versions; the reference states the maximum of 100 and no default.
- `versionName` is optional and not required to be unique.
- Simulator limits, not AWS quotas: 100 published versions per application and 32 MiB of templates across all applications. A publish or a draft beyond either answers `ValidationException` and changes nothing.

## Assessments

`StartAppAssessment` evaluates the template of the version and the policy of the application in one transaction, so the answer already reads `Success`; `startTime` and `endTime` are the same moment. The assessment keeps the version's identifier and a copy of the policy: later drafts, versions and policy changes do not alter it. `ListAppComponentCompliances` evaluates that version and that copy again.

Every `message`, `rtoDescription` and `rpoDescription` starts with `Simulator rule, not an AWS estimate:` and names the resource that decided the result. `rtoReferenceId` and `rpoReferenceId` name the rule.

| Rule (`tenkacloud-simulator:`) | Applies to | Counted RTO | Counted RPO |
| --- | --- | --- | --- |
| `several-zones` | Hardware and AZ disruption of a [DynamoDB table](https://docs.aws.amazon.com/amazondynamodb/latest/developerguide/disaster-recovery-resiliency.html), an [S3 bucket](https://docs.aws.amazon.com/AmazonS3/latest/userguide/DataDurability.html) or a [Lambda function](https://docs.aws.amazon.com/lambda/latest/dg/security-resilience.html), which AWS documents to use several Availability Zones | 0 s | 0 s |
| `second-resource` | Hardware disruption of an EC2 instance whose Application Component has another one | 0 s | 0 s |
| `rebuild` | any other disruption of an EC2 instance or a Lambda function | 3600 s | 0 s |
| `restore` | any other disruption of a resource that holds data (DynamoDB table, S3 bucket, EBS volume, RDS DB instance) whose Application Component names an `AWS::Backup::BackupPlan` | 3600 s | 86400 s |
| `no-backup` | the same without a backup plan in the Application Component | no recovery | no recovery |

The 3600 seconds to rebuild or restore and the 86400 seconds between backups are assumptions of the simulator, not measurements. For each disruption type of the policy, an Application Component counts its worst resource and the application its worst Application Component:

- `PolicyBreached`: the counted RTO or RPO is over the objective, or there is no recovery (`currentRtoInSecs` and `currentRpoInSecs` are then absent).
- `NotApplicable`: nothing is breached, but something is not assessed, and `message` says what: a Region objective (a template names no resource of another Region), a resource type outside the table, a resource in no Application Component, an Application Component without a resource, or a name in `resourceNames` that is no resource of the template.
- `PolicyMet`: every resource is assessed and within the objective.
- `MissingPolicy`: the application has no policy, or its policy was deleted.

A status of the whole is the first of these that any part has. What the template does not show counts as absent: it holds no configuration, so a DB instance counts as a single instance even if it would be Multi-AZ, and its automated backups do not count. Resources in `excludedResources` are left out (by the same source, or by the identifier alone when the exclusion names no source).

Limits:

- A `draft` is refused with `ValidationException`, because it can change afterwards; an unknown version answers `ResourceNotFoundException`.
- At most 200 assessments are kept per Region (`ServiceQuotaExceededException`). This is a simulator limit in place of the AWS quota of 200 per application and month, and assessments do not expire after 365 days.
- `ListAppAssessments` refuses `assessmentStatus` (every stored assessment is `Success`) and `reverseOrder` with `ValidationException`.
- Not reported: cost, `resiliencyScore`, achievable RTO and RPO, resource errors, the AI summary and recommendations. `driftStatus` is always `NotChecked`. `DescribeApp` and `ListApps` do not repeat the result of an assessment.
- Assessments run only on request; `assessmentSchedule` `Daily` stays refused.

## Other limits

- An application reports `assessmentSchedule` `Disabled` when none was set, as the `create-app` example of "Preparing the application" shows. The default is added to the answer and not stored.
- Tag keys follow the model's `TagKey` pattern, which has no `aws:` exclusion, so `aws:x` is accepted by `CreateApp`, `CreateResiliencyPolicy` and `TagResource`. Whether AWS refuses the reserved prefix for this service was not verified.
- Applications report no `complianceStatus`, `resiliencyScore`, `driftStatus`, `rtoInSecs`, `rpoInSecs` or evaluation times, and policies no `estimatedCostTier`; read the result of an assessment with `DescribeAppAssessment`. (The walkthrough shows `NotAssessed` and `0.0` for a new application; the simulator omits the members instead.)
- `assessmentSchedule` `Daily` is refused because nothing would run; `clearResiliencyPolicyArn` is not supported. Deleting a policy does not check the applications that use it. Delete client tokens are accepted without replay. These are unchanged from the earlier release.
- Drafts and versions are stored under the ARN of the application row, never under the text of a request, so no draft can exist under a name; the earlier release had no version table at all. The earlier release accepted a stored name wherever an ARN is expected (for example `DescribeApp` with `appArn` set to the name); such a request is now refused with `ValidationException`.
- Rows written by the earlier release load unchanged. That release allowed 100 policies and applications per Region and duplicate application names; such rows stay readable and usable, and the quotas and the unique name apply to new requests only.

## Verification

Go tests in `internal/aws/catalog/resiliencehub_versions_test.go` cover the wire shapes including epoch-second timestamps, every template refusal and its accepted neighbour, refusals without side effects, the quotas, pagination and time filters, authorization (allow, deny, explicit deny, unknown application), the dependent `TagResource` and `iam:PassRole` checks, ARN validation of every bound operation, an application deleted or replaced between authorization and the write, concurrent publishes, storage faults, restart, Region isolation, cascade on delete, a store written by the earlier release and HTTP 501 for every unbound operation. The finite model `formal/ResilienceHubAppVersions.tla` is bounded model checking, not a proof of the implementation. `internal/aws/catalog/resiliencehub_assessments_test.go` covers the assessment rules, refusals, authorization, paging and the deletion with the application. `test/e2e/catalog_fixtures/resiliencehub.json` runs with the catalog fixtures; `test/e2e/resiliencehub_versions.py` drives the SDK across a restart with two teams and two Regions, and no CI step runs it, so it is run by hand. In the console, the application detail page stores a draft, publishes it and shows the versions and their templates.
