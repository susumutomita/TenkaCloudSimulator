# AWS App Runner services

A service whose container is one Python server answers HTTP requests. Its program runs in the simulator's own Python 3.12.16, the one that [AWS Batch](aws-batch.md) and [Amazon ECS](aws-ecs.md) use. The simulator fetches no image and has no container runtime: every other service fails its deployment and says why. Services, their operation history and their configuration are kept in the simulator's own SQLite state.

## A service that runs

`source.json`:

```json
{"ImageRepository": {
  "ImageIdentifier": "public.ecr.aws/docker/library/python:3.12",
  "ImageRepositoryType": "ECR_PUBLIC",
  "ImageConfiguration": {
    "Port": "8080",
    "StartCommand": "python3 -c 'from wsgiref.simple_server import make_server; make_server(\"\", 8080, lambda request, start: (start(\"200 OK\", []), [b\"hello\"])[1]).serve_forever()'"}}}
```

```sh
aws apprunner create-service --endpoint-url "$ENDPOINT" --service-name hello --source-configuration file://source.json
curl -H "X-Simulator-Token: $TOKEN" -H 'X-Simulator-Service: apprunner' "$ENDPOINT/_apprunner/$SERVICE_URL/any/path?q=1"
```

* **Image.** The official `python:3.12` image, for example `public.ecr.aws/docker/library/python:3.12` or its `-slim` tag.
* **StartCommand.** `python3 -c '<source>' [argument...]` in one line, the documented form of the member ([ImageConfiguration](https://docs.aws.amazon.com/apprunner/latest/api/API_ImageConfiguration.html)). It is split into words with the quotes of a POSIX shell. A character that needs a shell for more, such as `|` or `$` outside single quotes, fails the deployment. App Runner does not document how it reads the command.
* **Server.** The program starts `http.server` or `wsgiref.simple_server`, from the standard library, on `Port` and on all addresses. Sockets do not exist in the sandbox: the simulator hands the server one request where it would accept a connection. `asyncio` servers do not run. When the request is answered, the interpreter ends where the program would accept the next connection, so its `finally` and `except` blocks do not run.
* **No process stays.** Every request and every health check runs the program from its start. What it keeps in memory is gone after the request. App Runner itself does not guarantee state beyond one request and asks for [stateless applications](https://docs.aws.amazon.com/apprunner/latest/dg/develop.html).
* **Environment.** `RuntimeEnvironmentVariables` and `PORT`, which App Runner reserves ([environment variables](https://docs.aws.amazon.com/apprunner/latest/dg/env-variable.html)); CreateService and UpdateService refuse a variable of that name. At most 50 variables and 7 KiB together, `PORT` included.
* **No credentials.** `RuntimeEnvironmentSecrets` and `InstanceRoleArn` fail the deployment, because the program would not get what they promise.

### Requests

`/_apprunner/{ServiceUrl}/{path}` is the local way to a service; `ServiceUrl` itself is a generated name that resolves nowhere. It needs the simulator token and the header `X-Simulator-Service: apprunner`, and for another Region than `us-east-1` also `X-Simulator-Region`. No IAM action applies, because a public App Runner service does not authenticate its callers. A service with `IsPubliclyAccessible` false is reached only through a [VPC ingress connection](https://docs.aws.amazon.com/apprunner/latest/dg/network-pl.html), which the simulator does not have, and is refused with 403.

The program gets the method, path, query, body and headers. Cookies, AWS signatures and the headers of the simulator are taken out. An `Authorization` header of the service's own, such as `Bearer <key>`, reaches the program when the caller presents the simulator token in `X-Simulator-Token` or a console session. It never replaces them. It is taken out when it contains that token, and a caller who signs with SigV4 cannot send one. The answer is always a download, so it never runs as a page of the simulator's origin: of its headers only `ETag`, `Content-Language` and `X-App-*` are kept.

| Status | The simulator's own reasons, also in `X-Simulator-App-Runner-Reason` |
| --- | --- |
| 404 | No such service in the Region, or a deleted one |
| 503 | The service is paused or never had a healthy version |
| 413, 431 | A body over 128 KiB; a request line with headers over 16 KiB |
| 429 | Eight requests are being answered already |
| 502 | The program gave no answer, a malformed one or one over 128 KiB |
| 504 | No answer within 30 seconds, the wait for a sandbox included. App Runner allows 120 seconds |

Two programs run at a time, together with Lambda functions, Batch jobs and ECS tasks. The auto scaling configuration changes nothing.

### Logs

The output of the program goes to the documented [log groups](https://docs.aws.amazon.com/apprunner/latest/dg/monitor-cwl.html) without a permission of the caller: `/aws/apprunner/{name}/{service ID}/application`, stream `instance/{ID}`. The result of a deployment, with the reason of a failure, goes to `/aws/apprunner/{name}/{service ID}/service`, stream `deployment/{ID}`. The `events` stream is not written. A run keeps at most 500 lines and 64 KiB. All groups of App Runner together are at most 40, a group has at most 5 streams, 1,000 events and 1 MiB; the oldest make room. When CloudWatch Logs is delegated to another backend, the output is not kept. The reason of a failed deployment that finds no room there or is not kept goes to the process log of the simulator.

## Operations

Operations are served on the AppRunner JSON 1.0 API (`X-Amz-Target: AppRunner.<Operation>`), signed as `apprunner`. The botocore model pinned by `tools/awsmodels/extract.py` (1.41.6) is the source of every shape, member and error. [API reference](https://docs.aws.amazon.com/apprunner/latest/api/Welcome.html)

| Operation | Behaviour |
| --- | --- |
| CreateService | Stores the service and starts the `CREATE_SERVICE` operation. Quota 30 services per Region (the documented default, `ServiceQuotaExceededException`). Names are unique among services whose deletion has not finished. |
| DescribeService, ListServices | Return the service at the engine clock. A deleted service stays describable with `Status` `DELETED` and `DeletedAt`; ListServices omits it. Without `MaxResults` every service is returned in one response, as the API documents; `MaxResults` is 1 to 20 and `NextToken` continues. |
| UpdateService, PauseService, ResumeService, DeleteService, StartDeployment | Each records one operation. Allowed statuses: update from `RUNNING` or `CREATE_FAILED`; deployment and pause from `RUNNING`; resume from `PAUSED`; delete from `RUNNING`, `PAUSED` or `CREATE_FAILED`. Any other status answers `InvalidStateException` (`InvalidRequestException` for StartDeployment, which models no state exception). A paused service refuses UpdateService and StartDeployment and still accepts DeleteService and tags, as the [pause guide](https://docs.aws.amazon.com/apprunner/latest/dg/manage-pause.html) says. |
| ListOperations | Newest first, with `MaxResults` 1 to 20 and `NextToken`. The simulator keeps the newest 100 operations per service. |
| TagResource, UntagResource, ListTagsForResource | The generic catalog tag operations; a deleted service is not found. Tag keys sent to TagResource, CreateService and the auto scaling, observability, connection and VPC connector creates must be present, unique and not start with `aws:` (the model's key pattern), or the request answers `InvalidRequestException`. |

Deleted services and their operation records (up to 100 each) are never removed, so repeated create and delete grows the SQLite file until the metadata budget refuses new writes.

AWS has closed App Runner to new customers ([availability change](https://docs.aws.amazon.com/apprunner/latest/dg/apprunner-availability-change.html)); existing customers keep using it. The simulator implements the API as documented and makes no claim about availability in any account or Region.

Everything else (custom domains, VPC ingress connections, `ListServicesForAutoScalingConfiguration`, `UpdateDefaultAutoScalingConfiguration`) returns `UnknownOperationException` with HTTP 501.

## State model

`CREATE_SERVICE`, `UPDATE_SERVICE`, `RESUME_SERVICE` and `START_DEPLOYMENT` are deployments. They stay `IN_PROGRESS` until a worker has run the health check of the new version, one deployment at a time and the oldest first. The worker finds accepted deployments again after a restart and repeats one that a stop interrupted.

* **Health check.** Over TCP the program must accept connections on the port. Over HTTP `GET` of `Path` must answer 200 within `Timeout` seconds, `HealthyThreshold` times in a row before `UnhealthyThreshold` failures in a row. ([HealthCheckConfiguration](https://docs.aws.amazon.com/apprunner/latest/api/API_HealthCheckConfiguration.html)) The checks follow each other without waiting for `Interval`, in one run of at most 30 seconds. The page does not name the status that counts as healthy; 200 is the simulator's choice.
* **Success.** The operation is `SUCCEEDED`, the service is `RUNNING` and requests go to the new version.
* **Failure.** The operation is `FAILED`. A service that never had a healthy version is `CREATE_FAILED` ([Service](https://docs.aws.amazon.com/apprunner/latest/api/API_Service.html)): it answers nothing, counts towards the quota, and can be deleted or [rebuilt](https://docs.aws.amazon.com/apprunner/latest/dg/manage-rebuild.html) with UpdateService, with or without a change. Otherwise the last healthy version answers all the time and DescribeService shows its configuration again; the service is `RUNNING`, or `PAUSED` after a failed resume. The `ROLLBACK_` statuses of operations never occur, because the live version was never replaced; the API lists them without a description.
* `PAUSE_SERVICE` and `DELETE_SERVICE` are `IN_PROGRESS` for 3 seconds of the engine clock, the simulator's choice, and `SUCCEEDED` afterwards. Requests are refused at once. `DELETE_FAILED` never occurs.
* **Services of an earlier version of the simulator** that read `RUNNING` never ran. They read `CREATE_FAILED` now, although their old operations stay `SUCCEEDED`. UpdateService without a change deploys such a service. A paused one stays `PAUSED` and is deployed by ResumeService.

## Source and configuration

* Only `ImageRepository` sources are accepted. `CodeRepository` is refused with `InvalidRequestException` because it would need a Git fetch and a build. `ConnectionArn` is therefore refused as well.
* The image identifier is checked against the official pattern and must match `ImageRepositoryType` (`public.ecr.aws/` for `ECR_PUBLIC`, `<account>.dkr.ecr.<region>.amazonaws.com/` for `ECR`). Only the official Python image runs; any other is accepted and fails its deployment, because the simulator cannot pull it. `AccessRoleArn` is required for `ECR`, as the model documents. Role, KMS key and secret ARNs are stored, not checked or used. A description of more than 30 KiB does not run.
* `AutoDeploymentsEnabled` defaults as documented: true for an ECR repository of the service's own account, false otherwise. `ImageConfiguration.Port` defaults to `8080` only when an `ImageConfiguration` is sent, and must be 1 to 65535 (the simulator's check).
* `InstanceConfiguration` defaults to `1 vCPU` and `2 GB` and must be one of the eleven combinations of the [architecture page](https://docs.aws.amazon.com/apprunner/latest/dg/architecture.html); both numeric and `vCPU`/`GB` notations are accepted.
* `HealthCheckConfiguration` defaults to TCP, path `/`, interval 5, timeout 2, healthy threshold 1, unhealthy threshold 5; `Path` is accepted with any protocol, stored and echoed, and used only for HTTP checks (a describe-then-update round trip works). `NetworkConfiguration` defaults to `DEFAULT` egress, public ingress and `IPV4`; `EgressType` `VPC` needs `VpcConnectorArn` and `DEFAULT` refuses it; `ObservabilityConfigurationArn` is required exactly when `ObservabilityEnabled` is true.
* `AutoScalingConfigurationArn`, the VPC connector and the observability configuration must name an active configuration of this account and Region, by name, name and revision, or full ARN. Without an auto scaling ARN, or with the ARN of the built-in `DefaultConfiguration` that DescribeService reports (by name, name and revision, or full ARN), the summary of that default is served from code; the default itself is not stored, so DescribeAutoScalingConfiguration does not return it. The pinned model no longer reserves the name `DefaultConfiguration`: once a configuration of that name is stored, a name or name-and-revision reference binds the stored configuration (a name means its latest revision), and only the built-in default's full ARN still names the built-in default. The official delete operations refuse a configuration a live service uses (`InvalidRequestException`), during an update also those of the version that still answers, and `HasAssociatedService` reports that use.
* UpdateService replaces each configuration member it supplies as a whole and refuses a request that changes nothing, except for a service in `CREATE_FAILED`. Both rules, and delete while an operation is in progress being refused, are the simulator's and are not verified against AWS. The name and the encryption configuration cannot be changed.

## Authorization

CreateService is authorized on `arn:aws:apprunner:<region>:<account>:service/<name>/*` and on each auto scaling, VPC connector and observability configuration ARN the request names; UpdateService on the service and on each such ARN; the other operations on the service ARN; ListServices on `*`. The actions listed by the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/apprunner/apprunner.json) are the only ones checked. Condition keys such as `apprunner:VpcConnectorArn` are not evaluated. Authorization precedes every lookup, so a denial discloses nothing, and a refused call changes nothing.

## Verification

`go test ./internal/aws/catalog -run TestAppRunner` covers the states, requests, refusals, authorization, restart and rows of the previous release with a stand-in for the interpreter. `test/e2e/catalog_fixtures/apprunner.json` runs a real program in `aws_catalog_fixtures.py`: a health check over HTTP, requests, logs, a failed update that keeps the healthy version, pause and restart. `test/e2e/apprunner_service.py` drives the lifecycle through three restarts with boto3; it is run by hand and no CI step runs it. `formal/AppRunnerServiceLifecycle.tla` is a bounded model of the transition table, delete finality, configuration protection and Region isolation. It knows no failed deployment and is not a proof of the implementation.

Open **AWS service catalog**, select **AWS App Runner**. The panel lists services (following `NextToken`), shows their operations, creates an image-based service with its start command and offers pause, resume, deployment and delete according to the status.
