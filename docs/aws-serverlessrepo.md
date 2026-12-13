# AWS Serverless Application Repository

The simulator stores applications, their versions and their sharing policies for one team, in the team's own SQLite database and Region. Nothing is deployed, no S3 object is read or written, and the CloudFormation service of the simulator is not called.

## Operations

| Operation | IAM action and resource | Behavior |
| --- | --- | --- |
| `CreateApplication` | `serverlessrepo:CreateApplication` on `*` | Creates an application. `SemanticVersion` with `TemplateBody` also creates its first version in the same transaction; either both are sent or neither. AWS marks `SemanticVersion` optional; the simulator refuses a `TemplateBody` or `SourceCodeUrl` sent without it rather than invent a version. |
| `CreateApplicationVersion` | `serverlessrepo:CreateApplicationVersion` on the application ARN | Adds a version from `SemanticVersion` and `TemplateBody`, with an optional `SourceCodeUrl`. |
| `GetApplication` | `serverlessrepo:GetApplication` on the application ARN | Returns the application and its most recently created version, or the version named by `SemanticVersion`. |
| `ListApplicationVersions` | `serverlessrepo:ListApplicationVersions` on the application ARN | Lists version summaries in creation order, `MaxItems` 1 to 100 (without `MaxItems` the simulator returns up to 100, its own choice: the model states no default), with a `NextToken` bound to the application and Region. |
| `UpdateApplication`, `DeleteApplication`, `ListApplications`, `PutApplicationPolicy`, `GetApplicationPolicy` | the action of the same name | As in the earlier release; `UpdateApplication` also returns the latest version. Deleting an application deletes its versions and policy. |

The IAM actions and resources were read from the AWS service authorization reference (`serverlessrepo.json`, 2026-12-10). `CreateCloudFormationChangeSet`, `CreateCloudFormationTemplate`, `GetCloudFormationTemplate`, `ListApplicationDependencies` and `UnshareApplication` answer HTTP 501 `UnknownOperationException`.

## Why there is no hand-off to CloudFormation

The simulator's CloudFormation accepts only `CreateStack`, `DescribeStacks`, `DescribeStackEvents`, `DeleteStack` and `ValidateTemplate`, an inline `TemplateBody`, and a fixed list of resource types. It has no change sets and serves no template URL. A stack, change set or template identifier returned by this service would name something nothing created, so the three hand-off operations stay refused. This is why the issue is only partly closed.

## Template and version rules

- `TemplateBody` is JSON or YAML of 1 to 51,200 bytes (the CloudFormation limit, chosen here by the simulator): one document, no byte-order mark, no anchors or aliases, at most 64 nesting levels, a `Resources` mapping of 1 to 500 resources each with a `Type`, and only the usual top-level sections. Anything else is refused with `BadRequestException` and stores nothing. The body is reduced to the derived members below and not kept.
- `TemplateUrl`, `SourceCodeArchiveUrl`, `LicenseBody`, `LicenseUrl`, `ReadmeBody` and `ReadmeUrl` are refused: the simulator reads no S3 object and serves no URL. A version therefore has no `TemplateUrl` and no `ResourcesSupported` (the official shape requires both; the simulator cannot determine Regional resource support).
- `SemanticVersion` follows semver.org, up to 255 characters; build metadata is refused because the service's treatment of it is not documented. A version that exists answers `ConflictException`. An unknown application, including one deleted while the version is added, answers `BadRequestException` for `CreateApplicationVersion` (it declares no `NotFoundException`) and `NotFoundException` for the reads.
- At most 100 versions exist per application and 50 applications per Region (local limits). `SourceCodeUrl` is 1 to 1,024 characters, counted as characters rather than bytes (local limit).
- `GetApplication` and `UpdateApplication` report the most recently created version. The documentation does not say whether the service orders by creation or by semantic precedence; the simulator uses creation order.

## Derived members

`ParameterDefinitions` come from `Parameters`: `Type` String, Number, `List<Number>` or CommaDelimitedList; `Default`, `Description` (up to 4,000 characters), `AllowedValues`, `AllowedPattern`, `ConstraintDescription`, `NoEcho` and `MinLength`, `MaxLength`, `MinValue`, `MaxValue` as whole numbers from -2,147,483,648 to 2,147,483,647 (the model's 32-bit `__integer`); any other attribute or type, or a wider bound, is refused with `BadRequestException`. `ReferencedByResources` lists the resources that name the parameter with `Ref` or an `Fn::Sub` placeholder; other functions and conditions are not followed.

`RequiredCapabilities` follow the official member documentation: `CAPABILITY_IAM`, or `CAPABILITY_NAMED_IAM` when a resource sets `GroupName`, `InstanceProfileName` or `RoleName`, for `AWS::IAM::Group`, `InstanceProfile`, `Policy` and `Role`; `CAPABILITY_RESOURCE_POLICY` for `AWS::Lambda::Permission`, `AWS::IAM::Policy`, `AWS::ApplicationAutoScaling::ScalingPolicy`, `AWS::S3::BucketPolicy`, `AWS::SQS::QueuePolicy` and `AWS::SNS::TopicPolicy`; `CAPABILITY_AUTO_EXPAND` for `AWS::Serverless::Application`. The rules read the template as submitted, before the SAM transform: an `AWS::Serverless::Function` without `Role` adds no capability here, although the transform creates an `AWS::IAM::Role` for it, so AWS can report `CAPABILITY_IAM` where the simulator reports none. These derivations were not compared with the service itself, and the simulator's own choice of which custom-name members count is unverified.

## Verification

Go tests in `internal/aws/catalog/serverlessrepo_versions_test.go` cover wire shapes, refusals without side effects, limits counted in characters, 32-bit parameter bounds, pagination, Region isolation, authorization, an application deleted while a version is added, storage faults, restart, a database written by the earlier release and damaged rows. The finite model `formal/ServerlessRepoVersions.tla` is bounded model checking, not a proof of the implementation. `test/e2e/serverlessrepo_versions.py` drives the SDK across a restart with two teams; no CI step runs it, so it is run by hand. In the console, the application detail page shows the versions table.
