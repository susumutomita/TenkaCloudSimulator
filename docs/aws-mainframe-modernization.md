# AWS Mainframe Modernization

The simulator serves AWS Mainframe Modernization (`m2`, rest-json, botocore 1.41.6) applications with their stored versions and runtime environments whose networking is checked in the native EC2 store. No runtime engine exists, so nothing is deployed, started or run. Issue: #231.

## Availability

The AWS Mainframe Modernization User Guide page "AWS Mainframe Modernization availability change" states that the self-managed experience "is no longer open to new customers" and that the Managed Runtime Environment experience "has stopped accepting new customers", while existing customers continue to use the service. The API reference pages say the Managed Runtime Environment experience "will no longer be open to new customers starting on November 7, 2025". No page read for this change gives an end-of-support or shutdown date; the availability page answers "The service will continue to operate for existing customers". The simulator therefore keeps serving the operations below.

## Operations

| Operation | Behaviour |
| --- | --- |
| CreateApplication | Stores the application and version 1 with its inline definition. |
| GetApplication, ListApplications | Return stored applications. Status stays `Created`. |
| UpdateApplication | Stores the next version: the new definition, or a copy of the previous version's definition when only the description changes. |
| DeleteApplication | Deletes the application and all its versions. |
| ListApplicationVersions, GetApplicationVersion | Return stored versions with status `Available`; GetApplicationVersion returns `definitionContent`. |
| CreateEnvironment | Stores an environment after resolving its subnets and security groups in native EC2. |
| GetEnvironment, ListEnvironments | Return stored environments with status `Available` and the resolved `vpcId`. |
| DeleteEnvironment | Deletes the environment. |
| TagResource, UntagResource, ListTagsForResource | Tags of applications and environments. |

Every other operation of the pinned model answers HTTP 501 `UnknownOperationException`: CreateDeployment, GetDeployment, ListDeployments, DeleteApplicationFromEnvironment, StartApplication, StopApplication, StartBatchJob, CancelBatchJobExecution, GetBatchJobExecution, ListBatchJobExecutions, ListBatchJobDefinitions, ListBatchJobRestartPoints, the data set operations (CreateDataSetImportTask, GetDataSetImportTask, ListDataSetImportHistory, CreateDataSetExportTask, GetDataSetExportTask, ListDataSetExportHistory, GetDataSetDetails, ListDataSets), UpdateEnvironment, ListEngineVersions and GetSignedBluinsightsUrl. Deploying, starting and running an application need a Rocket Software or AWS Blu Age runtime engine, which the simulator does not have; a deployment record reported as succeeded would claim work that never happened.

Because nothing is ever deployed, applications have no environment, deployed version, listener, load balancer or log group; ListApplications with `environmentId` never matches, and DeleteEnvironment is never blocked by a deployed application.

## Applications and versions

- The definition must be inline `content` holding exactly one JSON object (a second value or trailing text is refused). `s3Location` is refused with `ValidationException`: the simulator does not read definitions from Amazon S3.
- Every version keeps the definition and the application description it was created with. A description-only UpdateApplication copies the previous version's definition.
- UpdateApplication with a `currentApplicationVersion` other than the latest answers `ConflictException` and stores nothing; concurrent updates of the same version let one succeed and answer the others `ConflictException`.
- An application keeps at most 25 versions. This is a simulator limit (the quotas page states none) and is refused with `ValidationException`.
- ListApplicationVersions pages with `maxResults` (default 50, a simulator choice; the model documents none) and a `nextToken` that is the last returned version number; any other token is refused with `ValidationException`.
- `kmsKeyId` is refused; control characters in `description` are refused.

## Environments

- `engineVersion` is required by the simulator, which has no engine version catalog; AWS chooses a version when it is omitted, which the simulator cannot reproduce.
- `subnetIds` and `securityGroupIds` are required by the simulator, which does not choose a default VPC. Every subnet and security group must exist in the native EC2 store of the request's Region and lie in one VPC, which is returned as `vpcId`; duplicates are refused. Availability Zones, IPv6 addressing for `networkType` `dual`, instance types and engine versions are not checked against AWS. The user guide's advice on the number of subnets per pattern is not enforced.
- `preferredMaintenanceWindow` must have the documented format `ddd:hh24:mi-ddd:hh24:mi` and be shorter than 24 hours. When it is omitted AWS assigns a random window; the simulator assigns none.
- `highAvailabilityConfig.desiredCapacity` is between 1 and 100 (model documentation); above the documented quota of 12 instances per high availability environment it answers `ServiceQuotaExceededException` (HTTP 402).
- `kmsKeyId` and `storageConfigurations` (Amazon EFS and FSx) are refused.
- Names are unique within the account across Regions, as the model documents for CreateEnvironment `name`.
- An environment is `Available` as soon as it is created and is deleted at once; `actualCapacity`, `loadBalancerArn` and `pendingMaintenance` are never reported.
- A CreateEnvironment `clientToken` is remembered for one hour, as the model documents ("The token expires after one hour"); a CreateApplication token for 24 hours (the catalog default; its documentation gives no lifetime).

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Applications per Region | 20 | Max Applications Per AWS Account, AWS General Reference "AWS Mainframe Modernization endpoints and quotas" |
| Environments per Region | 20 | Max Environments Per AWS Account, same page |
| Instances per high availability environment | 12 | Max Instances Per High Availability Environment, same page |
| Versions per application | 25 | Simulator choice |
| Default page of ListApplicationVersions | 50 | Simulator choice |

The application and environment quotas answer `ServiceQuotaExceededException` with HTTP 402.

## IAM

Actions follow the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/m2/m2.json`):

- CreateApplication checks `m2:CreateApplication` on `*`, `iam:PassRole` on `roleArn` when it is given and `m2:TagResource` on the new application when tags are given.
- CreateEnvironment checks `m2:CreateEnvironment` on `*` and `m2:TagResource` on the new environment when tags are given.
- GetApplicationVersion and ListApplicationVersions check their action on the application ARN before anything is read, so a denied caller learns nothing about whether the application exists.
- Get, Update and Delete operations check their action on the resource ARN; ListApplications and ListEnvironments on `*`.
- AccessDeniedException answers HTTP 403, as the API reference lists for every operation.

Tag keys that start with `aws:` in any letter case are refused on create and on TagResource; the model's TagKey pattern uses a lookahead that the Go regular expression engine cannot compile, so the simulator applies the rule itself.

## Errors

`ValidationException` (400), `ResourceNotFoundException` (404), `ConflictException` (409), `ServiceQuotaExceededException` (402) and `AccessDeniedException` (403). DeleteApplication and DeleteEnvironment do not model `ResourceNotFoundException`, so deleting a missing application or environment answers `ValidationException`. Versions created by the earlier simulator release, which did not keep definitions, answer `ResourceNotFoundException` from GetApplicationVersion.

## Upgrade

Applications stored by the earlier catalog release keep loading. Their versions were stored without definitions: ListApplicationVersions does not list them, GetApplicationVersion answers `ResourceNotFoundException`, and UpdateApplication needs a definition until a version with content exists. That release stored no environments.

## Wire and console

Unsigned first-party requests to `/applications` and `/environments` are not routed without `X-Simulator-Service: m2`, so the API reference marks the header required. The console lists applications and environments through the catalog pages and adds an "Application versions" panel that pages through versions and shows each version's definition.

## Verification

- Go tests: `internal/aws/catalog/m2_test.go`, `internal/aws/catalog/services_migration_test.go`, `internal/aws/m2_references_test.go`.
- SDK fixture: `test/e2e/catalog_fixtures/m2.json`, run by `test/e2e/aws_catalog_fixtures.py`.
- `test/e2e/m2_environments.py` drives two teams, native EC2 networking, environments, versions, Region isolation, identity allow and deny, 501 deployments, a restart and cleanup with boto3. CI does not run it; it is run by hand.
- Console unit test: `tools/console/test/m2-versions.test.mjs`.
- Finite model: `formal/M2ApplicationVersions.tla`. Bounded model checking is not a proof of the implementation.
