# AWS App Runner services

App Runner services, their operation history and the pause, resume, update, deployment and delete lifecycle run against the simulator's own SQLite state. **This is control-plane state only.** The simulator fetches no image, builds nothing and runs no container, so a service that reports `RUNNING` serves nothing and its `ServiceUrl` is a generated name that resolves nowhere.

Operations are served on the AppRunner JSON 1.0 API (`X-Amz-Target: AppRunner.<Operation>`), signed as `apprunner`. The botocore model pinned by `tools/awsmodels/extract.py` (1.41.6) is the source of every shape, member and error. [API reference](https://docs.aws.amazon.com/apprunner/latest/api/Welcome.html)

| Operation | Behaviour |
| --- | --- |
| CreateService | Stores the service and starts the `CREATE_SERVICE` operation. Quota 30 services per Region (the documented default, `ServiceQuotaExceededException`). Names are unique among services whose deletion has not finished. |
| DescribeService, ListServices | Return the service at the engine clock. A deleted service stays describable with `Status` `DELETED` and `DeletedAt`; ListServices omits it. Without `MaxResults` every service is returned in one response, as the API documents; `MaxResults` is 1 to 20 and `NextToken` continues. |
| UpdateService, PauseService, ResumeService, DeleteService, StartDeployment | Each records one operation. Allowed statuses: update and deployment from `RUNNING`; pause from `RUNNING`; resume from `PAUSED`; delete from `RUNNING` or `PAUSED`. Any other status answers `InvalidStateException` (`InvalidRequestException` for StartDeployment, which models no state exception). A paused service refuses UpdateService and StartDeployment and still accepts DeleteService and tags, as the [pause guide](https://docs.aws.amazon.com/apprunner/latest/dg/manage-pause.html) says. |
| ListOperations | Newest first, with `MaxResults` 1 to 20 and `NextToken`. The simulator keeps the newest 100 operations per service. |
| TagResource, UntagResource, ListTagsForResource | The generic catalog tag operations; a deleted service is not found. Tag keys sent to TagResource, CreateService and the auto scaling, observability, connection and VPC connector creates must be present, unique and not start with `aws:` (the model's key pattern), or the request answers `InvalidRequestException`. |

Deleted services and their operation records (up to 100 each) are never removed, so repeated create and delete grows the SQLite file until the metadata budget refuses new writes.

AWS has closed App Runner to new customers ([availability change](https://docs.aws.amazon.com/apprunner/latest/dg/apprunner-availability-change.html)); existing customers keep using it. The simulator implements the API as documented and makes no claim about availability in any account or Region.

Everything else (custom domains, VPC ingress connections, `ListServicesForAutoScalingConfiguration`, `UpdateDefaultAutoScalingConfiguration`) returns `UnknownOperationException` with HTTP 501.

## State model

Each operation (`CREATE_SERVICE`, `UPDATE_SERVICE`, `PAUSE_SERVICE`, `RESUME_SERVICE`, `DELETE_SERVICE`, `START_DEPLOYMENT`) is `IN_PROGRESS` for a fixed 3 seconds of the engine clock and `SUCCEEDED` afterwards. The window is the simulator's choice; the official API documents no duration. Nothing runs in the background: the service status is derived on every read from the newest operation, so a restart or a long gap changes nothing, and the behaviour repeats identically in every later period. `OPERATION_IN_PROGRESS` becomes `RUNNING`, `PAUSED` or `DELETED`. `CREATE_FAILED`, `DELETE_FAILED` and the `FAILED` and rollback operation statuses never occur.

## Source and configuration

* Only `ImageRepository` sources are accepted. `CodeRepository` is refused with `InvalidRequestException` because it would need a Git fetch and a build. `ConnectionArn` is therefore refused as well.
* The image identifier is checked against the official pattern and must match `ImageRepositoryType` (`public.ecr.aws/` for `ECR_PUBLIC`, `<account>.dkr.ecr.<region>.amazonaws.com/` for `ECR`). It is never resolved. `AccessRoleArn` is required for `ECR`, as the model documents. Role, KMS key and secret ARNs are stored, not checked or used.
* `AutoDeploymentsEnabled` defaults as documented: true for an ECR repository of the service's own account, false otherwise. `ImageConfiguration.Port` defaults to `8080` only when an `ImageConfiguration` is sent, and must be 1 to 65535 (the simulator's check).
* `InstanceConfiguration` defaults to `1 vCPU` and `2 GB` and must be one of the eleven combinations of the [architecture page](https://docs.aws.amazon.com/apprunner/latest/dg/architecture.html); both numeric and `vCPU`/`GB` notations are accepted.
* `HealthCheckConfiguration` defaults to TCP, path `/`, interval 5, timeout 2, healthy threshold 1, unhealthy threshold 5; `Path` is accepted with any protocol, stored and echoed, and used only for HTTP checks (a describe-then-update round trip works). `NetworkConfiguration` defaults to `DEFAULT` egress, public ingress and `IPV4`; `EgressType` `VPC` needs `VpcConnectorArn` and `DEFAULT` refuses it; `ObservabilityConfigurationArn` is required exactly when `ObservabilityEnabled` is true.
* `AutoScalingConfigurationArn`, the VPC connector and the observability configuration must name an active configuration of this account and Region, by name, name and revision, or full ARN. Without an auto scaling ARN, or with the ARN of the built-in `DefaultConfiguration` that DescribeService reports (by name, name and revision, or full ARN), the summary of that default is served from code; the default itself is not stored, so DescribeAutoScalingConfiguration does not return it. The pinned model no longer reserves the name `DefaultConfiguration`: once a configuration of that name is stored, a name or name-and-revision reference binds the stored configuration (a name means its latest revision), and only the built-in default's full ARN still names the built-in default. The official delete operations refuse a configuration a live service uses (`InvalidRequestException`), and `HasAssociatedService` reports that use.
* UpdateService replaces each configuration member it supplies as a whole and refuses a request that changes nothing. Both rules, and delete while an operation is in progress being refused, are the simulator's and are not verified against AWS. The name and the encryption configuration cannot be changed.

## Authorization

CreateService is authorized on `arn:aws:apprunner:<region>:<account>:service/<name>/*` and on each auto scaling, VPC connector and observability configuration ARN the request names; UpdateService on the service and on each such ARN; the other operations on the service ARN; ListServices on `*`. The actions listed by the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/apprunner/apprunner.json) are the only ones checked. Condition keys such as `apprunner:VpcConnectorArn` are not evaluated. Authorization precedes every lookup, so a denial discloses nothing, and a refused call changes nothing.

## Verification

`go test ./internal/aws/catalog -run TestAppRunner` covers the wire shapes, refusals, quota, Region isolation, authorization, pagination tokens, restart, rows of the previous release, concurrency and storage faults. `test/e2e/catalog_fixtures/apprunner.json` runs in `aws_catalog_fixtures.py`. `test/e2e/apprunner_service.py` drives the lifecycle through three restarts with boto3; it is run by hand and no CI step runs it. `formal/AppRunnerServiceLifecycle.tla` is a bounded model of the status derivation, transition table, delete finality, configuration protection and Region isolation; it is not a proof of the implementation.

Open **AWS service catalog**, select **AWS App Runner**. The panel lists services (following `NextToken`), shows their operations, creates an image-based service and offers pause, resume, deployment and delete according to the status.
