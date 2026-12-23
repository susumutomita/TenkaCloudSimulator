# Amazon SageMaker AI

The simulator trains and hosts Linear Learner models ([Training and inference](#training-and-inference)) and stores project and domain records as metadata. Nothing is provisioned for a project or a domain: no AWS Service Catalog product, template provider, Studio application, user profile, space, Amazon EFS volume or compute exists, and no operation reports that it does. The decisions about projects and domains come from the botocore 1.41.6 model that `tools/awsmodels/extract.py` pins, and from the AWS service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/sagemaker/sagemaker.json`). The official API pages themselves were not read; where a rule could not be checked it is listed under "Not verified".

Each team runs its own process, SQLite database and token authority. Records are scoped to the signing Region and account, so another Region lists, reads and deletes none of them. SQLite keeps them across a restart. SageMaker uses the JSON 1.1 protocol with the `SageMaker` target prefix; the same HTTP API serves the console, Scalar and the SDK.

## Project and domain operations

| Resource | Operations | Behaviour |
| --- | --- | --- |
| Project | CreateProject, DescribeProject, ListProjects, UpdateProject, DeleteProject | The ARN is `arn:aws:sagemaker:<region>:<account>:project/<name>`, `ProjectId` is `p-` plus 12 lowercase letters or digits, and `ProjectStatus` is `CreateCompleted` because there is nothing to provision. Update changes `ProjectDescription` and `LastModifiedTime` only. Delete removes the record at once. |
| Domain | CreateDomain, DescribeDomain, ListDomains, UpdateDomain, DeleteDomain | The ARN is `arn:aws:sagemaker:<region>:<account>:domain/<DomainId>`, `DomainId` is `d-` plus 12 lowercase letters or digits, and `Status` is `InService`. The stored connection metadata is `VpcId`, `SubnetIds`, `AppNetworkAccessType`, `AppSecurityGroupManagement` and `DefaultUserSettings` with only `ExecutionRole` and `SecurityGroups`. `AppNetworkAccessType` defaults to `PublicInternetOnly` and `TagPropagation` to `DISABLED`; `VpcOnly` needs `VpcId` and `SubnetIds` when the domain is created and after every update. Otherwise both are optional. That is the simulator's choice: the pinned model states it only for `PublicInternetOnly` domains created from SageMaker Unified Studio. Update replaces each member it receives (so a `DefaultUserSettings` sent without `SecurityGroups` drops the stored ones), applies at once, may add a `VpcId` to a domain that has none and never changes an existing one. Delete accepts `RetentionPolicy` (no file system exists to retain or delete) and removes the record. |
| Tags | AddTags, DeleteTags, ListTags | Work on project and domain ARNs as on the other SageMaker records. `Tags` on CreateProject and CreateDomain are stored. |

Every other SageMaker operation, including CreatePresignedDomainUrl, user profiles, spaces, apps, processing, transform, tuning and labeling jobs, inference components, notebook instances, pipelines, feature groups and the model registry, returns HTTP 501 `UnknownOperationException`.

## Training and inference

A Linear Learner model can be trained on CSV files in the local Amazon S3, hosted on an endpoint and called through Amazon SageMaker Runtime (`sagemaker-runtime`, signed as `sagemaker`).

**The numbers come from the simulator's own trainer.** AWS documents the hyperparameters, data formats and responses of [Linear Learner](https://docs.aws.amazon.com/sagemaker/latest/dg/linear-learner.html), but not its numerics. The weights, metrics and scores here therefore differ from those of AWS for the same data. No container and no instance runs.

| Operations | IAM actions | Behaviour |
| --- | --- | --- |
| [CreateTrainingJob](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_CreateTrainingJob.html) | `sagemaker:CreateTrainingJob` and, with tags, `sagemaker:AddTags` on `training-job/<name>`; `iam:PassRole` on `RoleArn` | Stores the job as `InProgress`. A worker reads the channels, trains, and writes `<S3OutputPath>/<name>/output/model.tar.gz`. |
| [DescribeTrainingJob](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DescribeTrainingJob.html), [ListTrainingJobs](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_ListTrainingJobs.html), [StopTrainingJob](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_StopTrainingJob.html), [DeleteTrainingJob](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DeleteTrainingJob.html) | the action on `training-job/<name>`; the list on `*` | A stop is accepted for an `InProgress` job, a deletion in a terminal state only (`ResourceInUse`). |
| [CreateModel](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_CreateModel.html) | `sagemaker:CreateModel` and `sagemaker:AddTags` on `model/<name>`; `iam:PassRole` on `ExecutionRoleArn` | Stores the image and `ModelDataUrl`. The artifact is read when an endpoint loads it. |
| [CreateEndpointConfig](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_CreateEndpointConfig.html) | `sagemaker:CreateEndpointConfig` and `sagemaker:AddTags` on `endpoint-config/<name>` | 1 to 10 variants, each with an existing model. |
| [CreateEndpoint](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_CreateEndpoint.html), [UpdateEndpoint](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_UpdateEndpoint.html) | the action on `endpoint/<name>` and on `endpoint-config/<name>`; `sagemaker:AddTags` with tags | `Creating` or `Updating`, then `InService` once the artifact of every variant is loaded with the role of its model, else `Failed` with `FailureReason`. A failed update leaves the earlier variants serving, and DescribeEndpoint returns them. |
| [DescribeModel](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DescribeModel.html), [ListModels](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_ListModels.html), [DeleteModel](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DeleteModel.html), [DescribeEndpointConfig](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DescribeEndpointConfig.html), [ListEndpointConfigs](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_ListEndpointConfigs.html), [DeleteEndpointConfig](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DeleteEndpointConfig.html), [DescribeEndpoint](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DescribeEndpoint.html), [ListEndpoints](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_ListEndpoints.html), [DeleteEndpoint](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DeleteEndpoint.html) | the action on the resource; the lists on `*` | An `InService` endpoint keeps its loaded models when the artifact, model or configuration is deleted. |
| [InvokeEndpoint](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_runtime_InvokeEndpoint.html) | `sagemaker:InvokeEndpoint` on `endpoint/<name>` | Answers from the loaded model, also while the endpoint is `Updating` and after a failed update. |

### Image

The image is `<registry>.dkr.ecr.<region>.amazonaws.com/linear-learner:1`, with the registry of the Region as the [SageMaker Python SDK](https://github.com/aws/sagemaker-python-sdk/blob/v2.232.0/src/sagemaker/image_uri_config/linear-learner.json) lists it: `382416733822` (us-east-1), `174872318107` (us-west-2), `351501993468` (ap-northeast-1), `438346466558` (eu-west-1). Every other image and `AlgorithmName` is refused with `ValidationException`, and nothing is stored.

### Training

- Channels: `train` (required), `validation` and `test`, as `text/csv` without a header and with the label in the first column. `ContentType` must be given, `TrainingInputMode` is `File` and `S3DataType` is `S3Prefix`.
- The role must trust `sagemaker.amazonaws.com` and allow `s3:ListBucket`, `s3:GetObject` and `s3:PutObject`. The buckets must be in the Region of the job.
- Trainer: mini-batch gradient descent in the order of the rows, on the logistic loss (`binary_classifier`) or the squared loss (`regressor`). The learning rate is constant. `auto` means `adam`, `learning_rate` 0.1, `l1` 0 and `wd` 0. The best epoch on `validation`, or else on `train`, is kept. With fewer rows than `mini_batch_size` (1000 by default) an epoch is a single step, so give a small table a small `mini_batch_size`.
- [Hyperparameters](https://docs.aws.amazon.com/sagemaker/latest/dg/ll_hyperparameters.html): `predictor_type`, `feature_dim`, `epochs`, `mini_batch_size`, `learning_rate`, `optimizer` (`auto`, `adam`, `sgd`), `l1`, `wd`, `beta_1`, `beta_2`, `loss` (`auto`, `logistic`, `squared_loss`), `normalize_data`, `normalize_label`, `use_bias`, `early_stopping_patience`, `early_stopping_tolerance`, `num_models` (`auto`, `1`). Every other hyperparameter or value, including `multiclass_classifier`, is refused.
- `FinalMetricDataList` holds `objective_loss` and `mse` or `binary_classification_accuracy` for each channel. AWS documents these [names](https://docs.aws.amazon.com/sagemaker/latest/dg/linear-learner-tuning.html) for `validation:` and `test:`; `train:` is the simulator's addition.
- The artifact holds `linear-learner.json`, a format of the simulator. AWS writes a serialized MXNet object, so neither side can load the other's artifact.
- A problem with the role, the data or the output is `Failed` with `FailureReason`, and so is a metric that is not a finite 32-bit number. `MaxRuntimeInSeconds` ends a job as `Stopped` with `MaxRuntimeExceeded`. Neither leaves an artifact. A job or endpoint whose result cannot be stored also ends as `Failed`, and its work is not repeated.
- Jobs run one after another. A job or endpoint that a stop of the simulator interrupts starts again with it.

### Inference

- Request: `text/csv` rows of features, or `application/json` as `{"instances": [{"features": [1, 2]}]}`. Response: `application/json` in the [documented format](https://docs.aws.amazon.com/sagemaker/latest/dg/LL-in-formats.html). `predicted_label` is 1 from a score of 0.5; the threshold is not calibrated.
- Without `TargetVariant` the weights of the variants decide at random.
- A body the model cannot read, such as one with an empty cell or a `null` feature, is `ModelError` (HTTP 424) with `OriginalStatusCode` 400, another content type 415, another `Accept` 406. A missing endpoint, or one that serves nothing, is `ValidationError`.

### Limits of the simulator

| Limit | Value |
| --- | --- |
| Input of one training job | 8 MiB, 100 objects and 100,000 rows per channel, 1,000 features |
| Training | 1,000 epochs, 60 seconds |
| Artifact | 1 MiB |
| Description of a training job or endpoint | 48 KiB, so that its outcome fits |
| InvokeEndpoint body | 256 KiB, 5,000 rows (AWS: 6,291,456 bytes) |
| Training jobs, models, endpoint configurations, endpoints | 100 each per Region |

### Not done

- Other algorithms, own containers, recordIO-protobuf, Pipe and FastFile input, multi-instance, spot, warm pools, checkpoints, VPC, KMS, debugger and profiler. Send `ProfilerConfig` with `DisableProfiler` true, or none; the SageMaker Python SDK needs `disable_profiler=True` and `debugger_hook_config=False`.
- Pipelines of containers, multi-model, serverless, asynchronous and streaming inference, shadow variants, data capture, deployment and rollback settings, UpdateEndpointWeightsAndCapacities.
- Instance counts of an endpoint and `BillableTimeInSeconds` are not returned, because no instance runs.
- Lists sort by `CreationTime` only. AWS documents the default page of 10 for ListEndpoints; the simulator uses it for all four.

## Refusals

A request the simulator would have to ignore is refused with HTTP 400 `ValidationException` before anything is stored:

- Projects: `ServiceCatalogProvisioningDetails`, `ServiceCatalogProvisioningUpdateDetails`, `TemplateProviders` and `TemplateProvidersToUpdate` (no product or template is provisioned), and `Tags` on UpdateProject (use AddTags and DeleteTags).
- Domains: `AuthMode` `SSO` (there is no IAM Identity Center), `DomainSettings`, `DomainSettingsForUpdate`, `DefaultSpaceSettings`, `KmsKeyId`, `HomeEfsFileSystemKmsKeyId`, `TagPropagation` `ENABLED`, and every `DefaultUserSettings` member other than `ExecutionRole` and `SecurityGroups`. Those members would configure Studio applications, encryption or propagation that nothing performs.
- Lists: `NameContains`, `CreationTimeAfter` and `CreationTimeBefore` on ListProjects, and `SortBy` or `SortOrder` other than the defaults `CreationTime` and `Ascending`, and a `MaxResults` below 1 or a token that belongs to another operation, Region or request.

Responses never carry members the simulator cannot back: no `ServiceCatalogProvisionedProductDetails`, `TemplateProviderDetails`, `CreatedBy`, `Url`, `HomeEfsFileSystemId` or IAM Identity Center member.

The VPC, subnets, security groups, execution role and KMS references are stored as given and are not checked against Amazon EC2 or IAM. A project is found by `ProjectName` only and a domain by `DomainId` only, never by another identifier or an ARN, so a resource whose name equals another's ID cannot shadow it. A duplicate project name returns `ConflictException`, which CreateProject does not model. A missing project returns `ResourceNotFoundException` and a missing domain returns `ResourceNotFound`, both with HTTP 400. Domain names need not be unique. At most 500 projects and 10 domains per Region return `ResourceLimitExceeded` beyond it; these come from the SageMaker endpoints and quotas page as quoted in review, not read here, and the 2-domain quota some Regions have is not applied. Lists return pages in creation order with the simulator's own `NextToken`. The ListDomains default page size is 10 as the pinned model states (equal to the domain limit); ListProjects has no documented default, so its pages hold up to 100, the simulator's choice, capped by the model's `MaxResults` maximum where it has one.

## Authorization

Each project and domain operation is checked as `sagemaker:<Operation>` before any record is read or written, against the resource ARNs the authorization reference lists: `project/<ProjectName>` for project operations and `domain/<DomainId>` for domain operations. ListProjects and ListDomains name no resource type and are checked against `*`. CreateProject and CreateDomain check only their own action (the reference lists the request tag condition keys for them, not a separate tagging action). An explicit deny wins. A refused call changes nothing.

## Console

Open **AWS service catalog**, select **Amazon SageMaker**. The **Projects and domains** panel follows the list tokens, describes each domain and shows project status and the domain connection metadata (VPC, subnets, app network access). The resource tabs below it use the same API. English and Japanese are supported.

## Not verified

- The real error code for a duplicate project name, and whether a project must carry provisioning details or template providers. The model requires only `ProjectName`.
- Whether `VpcId` and `SubnetIds` are required for a `PublicInternetOnly` domain that is not created from SageMaker Unified Studio. The pinned model makes them optional only for Unified Studio domains; the simulator accepts their absence for every `PublicInternetOnly` domain.
- How UpdateDomain merges `DefaultUserSettings`; the simulator replaces it as sent.
- Whether SageMaker keeps the case of a project name in its ARN; the simulator does.
- The domain quota of 2 in some Regions.
- The error of AWS for a duplicate or missing model, endpoint configuration or endpoint, which the API model does not name. The simulator answers `ValidationException` and `ResourceNotFoundException`.
- What InvokeEndpoint does on an endpoint that is `Failed` after an update. The [DescribeEndpoint page](https://docs.aws.amazon.com/sagemaker/latest/APIReference/API_DescribeEndpoint.html) says "DeleteEndpoint is the only operation that can be performed on a failed endpoint", and no page read names InvokeEndpoint or the old variants. The simulator applies the sentence to changes: it refuses UpdateEndpoint, and InvokeEndpoint keeps answering from the earlier variants. `EndpointConfigName` then names the configuration of the failed update, which is also not verified.

## Checks

`go test ./internal/aws/catalog -run 'TestSageMakerTrains|TestSageMakerWork'` covers training, hosting, inference and work whose result cannot be stored. `go test ./internal/aws -run TestSageMakerTraining` covers the execution role and a restart in the middle of a training job. `go test -race ./internal/aws/catalog -run 'TestSageMaker'` covers wire shapes, refusals, limits, pagination, Region isolation, IAM, restart and concurrent writers. `test/e2e/catalog_fixtures/sagemaker.json` and `sagemaker-runtime.json` run in `test/e2e/aws_catalog_fixtures.py`. `test/e2e/sagemaker_studio.py` drives the SDK workflow including a restart; run it by hand against the built binary because no CI step runs it. `formal/SageMakerStudio.tla` checks the finite model of record identity; a bounded model is not a proof of the implementation.
