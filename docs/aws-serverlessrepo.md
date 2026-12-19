# AWS Serverless Application Repository

The simulator stores applications, their versions and their sharing policies for one team, in the team's own SQLite database and Region. Nothing is deployed, no S3 object is read or written, and the CloudFormation service of the simulator is not called.

## Operations

| Operation | IAM action and resource | Behavior |
| --- | --- | --- |
| `CreateApplication` | `serverlessrepo:CreateApplication` on `*` | Creates an application. `SemanticVersion` with `TemplateBody` also creates its first version in the same transaction; either both are sent or neither. AWS marks `SemanticVersion` optional; the simulator refuses a `TemplateBody` or `SourceCodeUrl` sent without it rather than invent a version. |
| `CreateApplicationVersion` | `serverlessrepo:CreateApplicationVersion` on the application ARN | Adds a version from `SemanticVersion` and `TemplateBody`, with an optional `SourceCodeUrl`. |
| `GetApplication` | `serverlessrepo:GetApplication` on the application ARN | Returns the application and its most recently created version, or the version named by `SemanticVersion`. |
| `ListApplicationVersions` | `serverlessrepo:ListApplicationVersions` on the application ARN | Lists version summaries in creation order, `MaxItems` 1 to 100 (without `MaxItems` the simulator returns up to 100, its own choice: the model states no default), with a `NextToken` bound to the application and Region. |
| `ListApplicationDependencies` | `serverlessrepo:ListApplicationDependencies` on the application ARN | Lists the nested applications recorded for the latest version, or for the version named by `SemanticVersion`. See [Nested applications](#nested-applications). |
| `UnshareApplication` | `serverlessrepo:UnshareApplication` on the application ARN | Removes the team's own organization from the application policy and records that the application cannot be shared with it again. See [Unsharing from an organization](#unsharing-from-an-organization). |
| `UpdateApplication`, `DeleteApplication`, `ListApplications`, `PutApplicationPolicy`, `GetApplicationPolicy` | the action of the same name | As in the earlier release; `UpdateApplication` also returns the latest version. Deleting an application deletes its versions, its policy and its unshare records. `PutApplicationPolicy` refuses an organization the application was unshared from. |

The IAM actions and resources were read from the AWS service authorization reference (`serverlessrepo.json`, version v1.5, read again on 2026-12-13): every operation is authorized on the `applications` resource, and the reference lists no dependent actions for any of them. Every operation is authorized before anything is read, so a denied caller gets `AccessDeniedException` (HTTP 403) whether or not the application exists. `CreateCloudFormationChangeSet`, `CreateCloudFormationTemplate` and `GetCloudFormationTemplate` answer HTTP 501 `UnknownOperationException`.

A write whose request is cancelled (the client disconnects or its deadline passes) before its write transaction begins stores nothing, and a request whose body ends before its announced length is refused before anything is read or written.

## Why there is no hand-off to CloudFormation

The simulator's CloudFormation accepts only `CreateStack`, `DescribeStacks`, `DescribeStackEvents`, `DeleteStack` and `ValidateTemplate`, an inline `TemplateBody`, and a fixed list of resource types. It has no change sets, no SAM transform (`AWS::Serverless::*` resources are not among its types) and serves no template URL.

- `CreateCloudFormationChangeSet` returns the ARN of a CloudFormation change set and the ID of its stack. Without change sets and the SAM transform in the simulator's CloudFormation, those identifiers would name something nothing created.
- `CreateCloudFormationTemplate` and `GetCloudFormationTemplate` return `TemplateUrl`, documented as "a link to the template that can be used to deploy the application using AWS CloudFormation", with a status of `PREPARING`, `ACTIVE` or `EXPIRED` (templates expire one hour after creation). The simulator keeps no template body and serves no link to one, so a template record would have no usable link.

The three operations therefore stay refused, and the issue's hand-off of templates to CloudFormation is not delivered. Delivering it needs either change sets and the SAM transform in the simulator's CloudFormation, or a simulator-served template link plus a stored template body; both are outside this service.

## Template and version rules

- `TemplateBody` is JSON or YAML of 1 to 51,200 bytes (the CloudFormation limit, chosen here by the simulator): one document, no byte-order mark, no anchors or aliases, at most 64 nesting levels, a `Resources` mapping of 1 to 500 resources each with a `Type`, and only the usual top-level sections. Anything else is refused with `BadRequestException` and stores nothing. The body is reduced to the derived members below and not kept.
- `TemplateUrl`, `SourceCodeArchiveUrl`, `LicenseBody`, `LicenseUrl`, `ReadmeBody` and `ReadmeUrl` are refused: the simulator reads no S3 object and serves no URL. A version therefore has no `TemplateUrl` and no `ResourcesSupported` (the official shape requires both; the simulator cannot determine Regional resource support).
- `SemanticVersion` follows semver.org, up to 255 characters; build metadata is refused because the service's treatment of it is not documented. A version that exists answers `ConflictException`. An unknown application, including one deleted while the version is added, answers `BadRequestException` for `CreateApplicationVersion` (it declares no `NotFoundException`) and `NotFoundException` for the reads.
- At most 100 versions exist per application and 50 applications per Region (local limits). `SourceCodeUrl` is 1 to 1,024 characters, counted as characters rather than bytes (local limit).
- `GetApplication` and `UpdateApplication` report the most recently created version. The documentation does not say whether the service orders by creation or by semantic precedence; the simulator uses creation order.

## Derived members

`ParameterDefinitions` come from `Parameters`: `Type` String, Number, `List<Number>` or CommaDelimitedList; `Default`, `Description` (up to 4,000 characters), `AllowedValues`, `AllowedPattern`, `ConstraintDescription`, `NoEcho` and `MinLength`, `MaxLength`, `MinValue`, `MaxValue` as whole numbers from -2,147,483,648 to 2,147,483,647 (the model's 32-bit `__integer`); any other attribute or type, or a wider bound, is refused with `BadRequestException`. `ReferencedByResources` lists the resources that name the parameter with `Ref` or an `Fn::Sub` placeholder; other functions and conditions are not followed.

`RequiredCapabilities` follow the official member documentation: `CAPABILITY_IAM`, or `CAPABILITY_NAMED_IAM` when a resource sets `GroupName`, `InstanceProfileName` or `RoleName`, for `AWS::IAM::Group`, `InstanceProfile`, `Policy` and `Role`; `CAPABILITY_RESOURCE_POLICY` for `AWS::Lambda::Permission`, `AWS::IAM::Policy`, `AWS::ApplicationAutoScaling::ScalingPolicy`, `AWS::S3::BucketPolicy`, `AWS::SQS::QueuePolicy` and `AWS::SNS::TopicPolicy`; `CAPABILITY_AUTO_EXPAND` for `AWS::Serverless::Application`. The rules read the template as submitted, before the SAM transform: an `AWS::Serverless::Function` without `Role` adds no capability here, although the transform creates an `AWS::IAM::Role` for it, so AWS can report `CAPABILITY_IAM` where the simulator reports none. These derivations were not compared with the service itself, and the simulator's own choice of which custom-name members count is unverified.

## Nested applications

A version records, when it is created, the nested applications its template names: every `AWS::Serverless::Application` resource whose `Location` is a mapping of exactly `ApplicationId` and `SemanticVersion`, the form the AWS SAM resource reference documents for an application published to the repository.

- `ApplicationId` must be an application ARN (`arn:<partition>:serverlessrepo:<region>:<12-digit account>:applications/<name>`, the resource ARN of the authorization reference with the documented name rule). `SemanticVersion` is 1 to 255 characters without control characters.
- A `Location` given as text (a template URL or a local path) names no repository application and adds nothing.
- A nested application without `Properties` or `Location`, or with a `Location` of any other form (a list, a number, an intrinsic function such as `!FindInMap` or `Fn::If`, a mapping with other members), is refused with `BadRequestException` and stores nothing. This is stricter than the earlier release, which accepted such templates without reading `Location`.
- Each application and version pair is listed once, in logical-ID order. The order AWS uses is not documented; this order is the simulator's choice.
- Only the nesting written in that template is listed. The named applications are not looked up: one in another account, Region or partition, or one that does not exist, is listed as written. Whether AWS lists nested applications transitively is not documented.

`ListApplicationDependencies` reads the latest version unless `SemanticVersion` names another; an unknown version answers `NotFoundException`, and an application without versions lists none. `MaxItems` is 1 to 100 (the model's range; without it the simulator returns up to 100, its own choice because no default is documented). `NextToken` is bound to the application and the version it was issued for; if a newer version is created between the pages of a request without `SemanticVersion`, the token is refused with `BadRequestException`.

A version stored by the earlier release recorded no nested applications (its row has no value in the new `dependencies` column, which start-up adds to an existing table). Listing it answers `BadRequestException` asking for a new version, instead of an empty list the simulator could not vouch for. Every other operation reads such versions as before.

## Unsharing from an organization

The developer guide documents two facts about `UnshareApplication`: it "can be called only from the organization's management account", and "when an application is unshared from an AWS Organization with the 'unshare application' operation, it cannot be shared with AWS Organization again". The simulator implements both:

- `OrganizationId` must match `o-[a-z0-9]{10,32}`, the AWS Organizations ID pattern; anything else is refused with `BadRequestException` before authorization.
- The team's own account must be the active management account of that organization in the team's AWS Organizations ledger (`CreateOrganization` of the simulator's Organizations service). Otherwise the request is refused with `ForbiddenException` (HTTP 403). The API reference names no error for this case; `ForbiddenException` is listed for `UnshareApplication` by the pinned model, although the reference describes it only as "The client is not authenticated." The choice was not compared with the service. A team without an organization, an organization that was deleted, an organization of another team, or a ledger in which the account is only a member are all refused this way.
- The guide does not say how the policy changes. The simulator removes the organization from `PrincipalOrgIDs` of every statement and removes any statement left without an organization, because keeping its `Principals` alone could share the application more widely than before (for example `Principals: *` would become public). Statements without `PrincipalOrgIDs` are kept as they are.
- If no statement names the organization, the request answers `NotFoundException`, which the API reference describes as "the resource (for example, an access policy statement) specified in the request doesn't exist". Nothing is recorded.
- After a successful unshare, `PutApplicationPolicy` refuses with `BadRequestException` any policy that names that organization in `PrincipalOrgIDs`. The record is kept until the application is deleted; an application created again with the same name starts without it.

The developer guide also says that a policy that shares an application with an organization must include the `UnshareApplication` action, and that only the organization the account belongs to can be named. `PutApplicationPolicy` does not check either rule, as in the earlier release; the stored policy still shares nothing.

## Compatibility with the earlier release

- Start-up adds the nullable `dependencies` column to `aws_sar_versions` and creates `aws_sar_unshared`. Applications, versions and policies stored by the earlier release load, list, update and delete as before.
- `ListApplicationDependencies` and `UnshareApplication` no longer answer HTTP 501.
- `CreateApplication` and `CreateApplicationVersion` now refuse a template with an `AWS::Serverless::Application` resource whose `Location` cannot be read as described above.

## Verification

Go tests in `internal/aws/catalog/serverlessrepo_versions_test.go` cover wire shapes, refusals without side effects, limits counted in characters, 32-bit parameter bounds, pagination, Region isolation, authorization, an application deleted while a version is added, storage faults, restart, a database written by the earlier release and damaged rows. `internal/aws/catalog/serverlessrepo_sharing_test.go` covers nested applications (logical-ID order, deduplication, pinned and unknown versions, Region isolation, page tokens including a forged one, every refused `Location` form, versions written by the earlier release, damaged rows) and `UnshareApplication` (statement editing, the refusal to share again, management, member and missing organizations, input validation before authorization, allow, deny and explicit deny, a replaced application, a cancelled request, concurrent writes, storage faults, damaged policies and restart).

The finite model `formal/ServerlessRepoVersions.tla` covers versions and, since this change, sharing with and unsharing from two organizations; it is bounded model checking, not a proof of the implementation.

`test/e2e/serverlessrepo_versions.py` drives the SDK across a restart with two teams. `test/e2e/serverlessrepo_teams.py` runs two teams in separate processes with separate databases and tokens through nested applications, unsharing, a participant identity with allow, explicit deny and default deny, two requests whose connection closes before the body ends, a restart, a Scalar "Send" readback of `ListApplicationDependencies` and `GetApplicationPolicy`, and the console at 1440x960 and 390x844. No CI step runs either script, so they are run by hand. In the console, the application detail page shows the versions table and the nested applications of the latest version.
