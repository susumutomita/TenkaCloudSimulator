# Amazon SageMaker projects and domains

The simulator stores SageMaker project and domain records as metadata. Nothing is provisioned and nothing runs: no AWS Service Catalog product, template provider, Studio application, user profile, space, Amazon EFS volume or compute exists, and no operation reports that it does. The decisions below come from the botocore 1.41.6 model that `tools/awsmodels/extract.py` pins, and from the AWS service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/sagemaker/sagemaker.json`). The official API pages themselves were not read; where a rule could not be checked it is listed under "Not verified".

Each team runs its own process, SQLite database and token authority. Records are scoped to the signing Region and account, so another Region lists, reads and deletes none of them. SQLite keeps them across a restart. SageMaker uses the JSON 1.1 protocol with the `SageMaker` target prefix; the same HTTP API serves the console, Scalar and the SDK.

## Operations

| Resource | Operations | Behaviour |
| --- | --- | --- |
| Project | CreateProject, DescribeProject, ListProjects, UpdateProject, DeleteProject | The ARN is `arn:aws:sagemaker:<region>:<account>:project/<name>`, `ProjectId` is `p-` plus 12 lowercase letters or digits, and `ProjectStatus` is `CreateCompleted` because there is nothing to provision. Update changes `ProjectDescription` and `LastModifiedTime` only. Delete removes the record at once. |
| Domain | CreateDomain, DescribeDomain, ListDomains, UpdateDomain, DeleteDomain | The ARN is `arn:aws:sagemaker:<region>:<account>:domain/<DomainId>`, `DomainId` is `d-` plus 12 lowercase letters or digits, and `Status` is `InService`. The stored connection metadata is `VpcId`, `SubnetIds`, `AppNetworkAccessType`, `AppSecurityGroupManagement` and `DefaultUserSettings` with only `ExecutionRole` and `SecurityGroups`. `AppNetworkAccessType` defaults to `PublicInternetOnly` and `TagPropagation` to `DISABLED`; `VpcOnly` needs `VpcId` and `SubnetIds` when the domain is created and after every update. Otherwise both are optional. That is the simulator's choice: the pinned model states it only for `PublicInternetOnly` domains created from SageMaker Unified Studio. Update replaces each member it receives (so a `DefaultUserSettings` sent without `SecurityGroups` drops the stored ones), applies at once, may add a `VpcId` to a domain that has none and never changes an existing one. Delete accepts `RetentionPolicy` (no file system exists to retain or delete) and removes the record. |
| Tags | AddTags, DeleteTags, ListTags | Work on project and domain ARNs as on the other SageMaker records. `Tags` on CreateProject and CreateDomain are stored. |

Every other SageMaker operation, including CreatePresignedDomainUrl, user profiles, spaces, apps, training, processing, transform, tuning and labeling jobs, models, endpoints, notebook instances, pipelines, feature groups and the model registry, returns HTTP 501 `UnknownOperationException`.

## Refusals

A request the simulator would have to ignore is refused with HTTP 400 `ValidationException` before anything is stored:

- Projects: `ServiceCatalogProvisioningDetails`, `ServiceCatalogProvisioningUpdateDetails`, `TemplateProviders` and `TemplateProvidersToUpdate` (no product or template is provisioned), and `Tags` on UpdateProject (use AddTags and DeleteTags).
- Domains: `AuthMode` `SSO` (there is no IAM Identity Center), `DomainSettings`, `DomainSettingsForUpdate`, `DefaultSpaceSettings`, `KmsKeyId`, `HomeEfsFileSystemKmsKeyId`, `TagPropagation` `ENABLED`, and every `DefaultUserSettings` member other than `ExecutionRole` and `SecurityGroups`. Those members would configure Studio applications, encryption or propagation that nothing performs.
- Lists: `NameContains`, `CreationTimeAfter` and `CreationTimeBefore` on ListProjects, and `SortBy` or `SortOrder` other than the defaults `CreationTime` and `Ascending`, and a `MaxResults` below 1 or a token that belongs to another operation, Region or request.

Responses never carry members the simulator cannot back: no `ServiceCatalogProvisionedProductDetails`, `TemplateProviderDetails`, `CreatedBy`, `Url`, `HomeEfsFileSystemId` or IAM Identity Center member.

The VPC, subnets, security groups, execution role and KMS references are stored as given and are not checked against Amazon EC2 or IAM. A project is found by `ProjectName` only and a domain by `DomainId` only, never by another identifier or an ARN, so a resource whose name equals another's ID cannot shadow it. A duplicate project name returns `ConflictException`, which CreateProject does not model. A missing project returns `ResourceNotFoundException` and a missing domain returns `ResourceNotFound`, both with HTTP 400. Domain names need not be unique. At most 500 projects and 10 domains per Region return `ResourceLimitExceeded` beyond it; these come from the SageMaker endpoints and quotas page as quoted in review, not read here, and the 2-domain quota some Regions have is not applied. Lists return pages in creation order with the simulator's own `NextToken`. The ListDomains default page size is 10 as the pinned model states (equal to the domain limit); ListProjects has no documented default, so its pages hold up to 100, the simulator's choice, capped by the model's `MaxResults` maximum where it has one.

## Authorization

Each operation is checked as `sagemaker:<Operation>` before any record is read or written, against the resource ARNs the authorization reference lists: `project/<ProjectName>` for project operations and `domain/<DomainId>` for domain operations. ListProjects and ListDomains name no resource type and are checked against `*`. CreateProject and CreateDomain check only their own action (the reference lists the request tag condition keys for them, not a separate tagging action). An explicit deny wins. A refused call changes nothing.

## Console

Open **AWS service catalog**, select **Amazon SageMaker**. The **Projects and domains** panel follows the list tokens, describes each domain and shows project status and the domain connection metadata (VPC, subnets, app network access). The resource tabs below it use the same API. English and Japanese are supported.

## Not verified

- The real error code for a duplicate project name, and whether a project must carry provisioning details or template providers. The model requires only `ProjectName`.
- Whether `VpcId` and `SubnetIds` are required for a `PublicInternetOnly` domain that is not created from SageMaker Unified Studio. The pinned model makes them optional only for Unified Studio domains; the simulator accepts their absence for every `PublicInternetOnly` domain.
- How UpdateDomain merges `DefaultUserSettings`; the simulator replaces it as sent.
- Whether SageMaker keeps the case of a project name in its ARN; the simulator does.
- The domain quota of 2 in some Regions.

## Checks

`go test -race ./internal/aws/catalog -run 'TestSageMaker'` covers wire shapes, refusals, limits, pagination, Region isolation, IAM, restart and concurrent writers. `test/e2e/catalog_fixtures/sagemaker.json` runs in `test/e2e/aws_catalog_fixtures.py`. `test/e2e/sagemaker_studio.py` drives the SDK workflow including a restart; run it by hand against the built binary because no CI step runs it. `formal/SageMakerStudio.tla` checks the finite model of record identity; a bounded model is not a proof of the implementation.
