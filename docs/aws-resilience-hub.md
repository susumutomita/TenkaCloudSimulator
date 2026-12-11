# AWS Resilience Hub

The simulator stores resiliency policies, applications and application versions for one team, in the team's own SQLite database and Region. A version is a topology template. Nothing reads, resolves or imports an AWS resource, and no assessment runs.

## P0 decisions

Sources read on 2026-12-10: the pinned botocore 1.41.6 model `resiliencehub` (API version 2020-04-30, REST-JSON, 63 operations); the API reference pages of `CreateApp`, `UpdateApp`, `DeleteApp`, `DeleteResiliencyPolicy`, `PutDraftAppVersionTemplate`, `DescribeAppVersionTemplate`, `PublishAppVersion`, `ListAppVersions`, `AppVersionSummary`, `StartAppAssessment` and "Common Error Types"; the user guide pages "AWS Resilience Hub concepts", "Preparing the application", "Running and managing AWS Resilience Hub resiliency assessments", "Modifying your application", "Publishing a new AWS Resilience Hub application version", "Viewing all the AWS Resilience Hub application versions", "Resilience Checks for AWS services" and "Migrating from AWS Resilience Hub"; the general reference page "AWS Resilience Hub endpoints and quotas"; and the service authorization reference (`resiliencehub.json`).

### Why assessments are not simulated

The issue's scope names assessments. The user guide page "Resilience Checks for AWS services" describes an assessment as checks of each resource's live configuration (backup plans, Multi-AZ deployment, replication, versioning and so on) that estimate RTO and RPO per Application Component, and "Migrating from AWS Resilience Hub" calls the engine "static rule-based checks". The rules that turn a configuration into an estimated number of seconds are not published, and a stored template holds no configuration. An assessment result (`compliance`, `currentRtoInSecs`, `resiliencyScore`, `cost`, recommendations) would therefore be invented data. `StartAppAssessment`, `DescribeAppAssessment`, `ListAppAssessments`, `DeleteAppAssessment`, `ListAppComponentCompliances` and every recommendation operation stay unbound and answer HTTP 501 `UnknownOperationException`. This is why the issue is only partly closed.

### Availability

The endpoints page lists the service in 20 commercial Regions and both AWS GovCloud (US) Regions; the simulator serves every Region it is configured with and does not restrict the list. The user guide now has a "Next generation Resilience Hub" part with a `/v2` API (systems, services, failure mode assessments); those operations are not in the pinned model and are not served. The pages read state no end-of-support date for the v1 API implemented here ("v1 results remain accessible through v1 APIs during the transition period").

### Dependencies on other services

None of the bound operations calls another service. `eventSubscriptions[].snsTopicArn`, `permissionModel` role names and `awsApplicationArn` are stored as given and never used: no SNS message is published, no role is assumed and no AppRegistry application is read. `ImportResourcesToDraftAppVersion` (CloudFormation stacks, Resource Groups, Terraform state in S3, EKS) is unbound.

## Operations

| Operation | IAM action and resource | Behavior |
| --- | --- | --- |
| `CreateResiliencyPolicy`, `DescribeResiliencyPolicy`, `UpdateResiliencyPolicy`, `DeleteResiliencyPolicy` | the action of the same name on the policy ARN; see Authorization for the dependent action | Stored policy. Software, Hardware and AZ targets are required, Region is optional. At most 10 per Region. |
| `ListResiliencyPolicies`, `ListApps` | the action of the same name on `*` | Lists with the catalog's page tokens. `ListApps` filters by `name`, `appArn` and `awsApplicationArn`. |
| `CreateApp`, `DescribeApp`, `UpdateApp`, `DeleteApp` | the action of the same name on the application ARN; see Authorization for the dependent actions | Stored application with `status` `Active`. The name is unique in its Region. At most 50 per Region. `DeleteApp` also deletes the draft and all versions. |
| `PutDraftAppVersionTemplate` | `resiliencehub:PutDraftAppVersionTemplate` on the application ARN | Validates `appTemplateBody` and stores it as the draft, replacing the previous one. Answers `appVersion` `draft`. |
| `PublishAppVersion` | `resiliencehub:PublishAppVersion` on the application ARN | Copies the draft into a new immutable version. Answers `appVersion` `release`, the numeric `identifier` and the `versionName` when one was sent. The draft stays. |
| `DescribeAppVersionTemplate` | `resiliencehub:DescribeAppVersionTemplate` on the application ARN | Returns the template of `draft`, `release` (the latest published version) or a published version's decimal identifier, exactly as stored. |
| `ListAppVersions` | `resiliencehub:ListAppVersions` on the application ARN | Lists published versions, oldest first, with `maxResults` 1 to 100, `nextToken`, `startTime` and `endTime`. |
| `TagResource`, `UntagResource`, `ListTagsForResource` | the action of the same name on the resource ARN | Tags of policies and applications. |

### Authorization

The actions were read from `Operations[].AuthorizedActions` of the service authorization reference (`resiliencehub.json`), operation by operation:

- `CreateApp`: `resiliencehub:CreateApp`, `resiliencehub:TagResource` and `iam:PassRole` (with `iam:PassedToService` `resiliencehub.amazonaws.com`).
- `CreateResiliencyPolicy`: `resiliencehub:CreateResiliencyPolicy` and `resiliencehub:TagResource`.
- `UpdateApp`: `resiliencehub:UpdateApp` and `iam:PassRole` (same condition).
- The other 14 bound operations: the one action of their own name.

The simulator checks the operation's own action on every request, `resiliencehub:TagResource` on the new ARN when a create carries `tags`, and `iam:PassRole` on `arn:aws:iam::<account>:role/<invokerRoleName>` when `permissionModel.invokerRoleName` is sent. A request without tags or without an invoker role does not evaluate the dependent action. `iam:PassRole` is checked first, before anything is looked up, so a caller who may not pass the role learns nothing about the application; a denied request stores nothing. Not evaluated: the `iam:PassedToService` condition (the local authorizer receives the action and the resource only), and `crossAccountRoleArns`, which name roles of other accounts and are stored as given. The role itself is not required to exist.

Authorization runs before the application is looked up, so a denied caller cannot learn whether it exists. `AccessDeniedException` is HTTP 403, `ResourceNotFoundException` 404, `ConflictException` 409, `ValidationException` 400 and `ServiceQuotaExceededException` 402, as the "Errors" sections of the API reference pages state. The other 46 operations of the pinned model answer HTTP 501 `UnknownOperationException`.

The served API reference (`/_simulator/docs`, generated for all catalog services) lists the statuses 200, 400, 403 and 404 for each bound operation. It does not list 402 (`CreateApp` and `CreateResiliencyPolicy` over the quota), 409 (`CreateApp` with a name in use, and a concurrent change of the same row) or 500.

### Input patterns the Go regexp engine cannot compile

The catalog validates model patterns with Go's regexp package and skips a pattern it cannot compile. Two patterns of this model are skipped, because their repeat counts exceed the engine's limit of 1,000: `Arn` (`...{0,1023}`) and `NextToken` (`\S{1,2000}`). No other pattern of the bound shapes is skipped.

- `Arn`: every input member of that shape (`appArn`, `policyArn`, `awsApplicationArn`, `resourceArn` and `eventSubscriptions[].snsTopicArn`) is checked by the service itself against the same pattern, with the last repeat written as `{0,1000}{0,23}`. Anything else, including the name of a stored application or policy, answers `ValidationException` before authorization and lookup and changes nothing. A well-formed ARN of another service, Region or account answers `ResourceNotFoundException`.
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

## Other limits

- An application reports `assessmentSchedule` `Disabled` when none was set, as the `create-app` example of "Preparing the application" shows. The default is added to the answer and not stored.
- Tag keys follow the model's `TagKey` pattern, which has no `aws:` exclusion, so `aws:x` is accepted by `CreateApp`, `CreateResiliencyPolicy` and `TagResource`. Whether AWS refuses the reserved prefix for this service was not verified.
- Applications report no `complianceStatus`, `resiliencyScore`, `driftStatus`, `rtoInSecs`, `rpoInSecs` or evaluation times, and policies no `estimatedCostTier`: nothing computes them. (The walkthrough shows `NotAssessed` and `0.0` for a new application; the simulator omits the members instead.)
- `assessmentSchedule` `Daily` is refused because nothing would run; `clearResiliencyPolicyArn` is not supported. Deleting a policy does not check the applications that use it. Delete client tokens are accepted without replay. These are unchanged from the earlier release.
- Drafts and versions are stored under the ARN of the application row, never under the text of a request, so no draft can exist under a name; the earlier release had no version table at all. The earlier release accepted a stored name wherever an ARN is expected (for example `DescribeApp` with `appArn` set to the name); such a request is now refused with `ValidationException`.
- Rows written by the earlier release load unchanged. That release allowed 100 policies and applications per Region and duplicate application names; such rows stay readable and usable, and the quotas and the unique name apply to new requests only.

## Verification

Go tests in `internal/aws/catalog/resiliencehub_versions_test.go` cover the wire shapes including epoch-second timestamps, every template refusal and its accepted neighbour, refusals without side effects, the quotas, pagination and time filters, authorization (allow, deny, explicit deny, unknown application), the dependent `TagResource` and `iam:PassRole` checks, ARN validation of every bound operation, an application deleted or replaced between authorization and the write, concurrent publishes, storage faults, restart, Region isolation, cascade on delete, a store written by the earlier release and HTTP 501 for every unbound operation. The finite model `formal/ResilienceHubAppVersions.tla` is bounded model checking, not a proof of the implementation. `test/e2e/catalog_fixtures/resiliencehub.json` runs with the catalog fixtures; `test/e2e/resiliencehub_versions.py` drives the SDK across a restart with two teams and two Regions, and no CI step runs it, so it is run by hand. In the console, the application detail page stores a draft, publishes it and shows the versions and their templates.
