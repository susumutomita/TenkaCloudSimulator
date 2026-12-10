# Amazon MWAA (Managed Workflows for Apache Airflow)

The simulator stores Amazon MWAA environments as configuration metadata in the team's SQLite database. It does not run Apache Airflow. Every environment stays `CREATING`, because nothing provisions a scheduler, worker, web server, VPC endpoint or log group, and the DAG, plugin, requirement and startup-script paths in S3 are never read. This page records what the pinned official model (botocore 1.41.6, API version 2020-07-01) and the AWS documentation fix, and what the simulator decides for itself.

## Operations

The REST JSON service signs as `airflow`; its IAM prefix is `airflow` and an environment ARN is `arn:aws:airflow:<region>:<account>:environment/<name>`. The pinned SDK prepends `api.` to the host, so clients must set `inject_host_prefix=False` to reach the loopback endpoint.

| Operation | Status | Notes |
| --- | --- | --- |
| CreateEnvironment, GetEnvironment, ListEnvironments, UpdateEnvironment, DeleteEnvironment | Served | Rules below. A refused call changes nothing. Authorization is evaluated before the environment is looked up, so a denied caller learns nothing about it. |
| TagResource, UntagResource, ListTagsForResource | Served | An environment holds 1 to 50 tags (model limit). |
| CreateCliToken, CreateWebLoginToken, InvokeRestApi, PublishMetrics | HTTP 501 `UnknownOperationException` | They need a running Airflow web server. The simulator never returns a `WebserverUrl`, token or REST API result that nothing produced. |

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/airflow/airflow.json): one `airflow:<Operation>` action per served operation on the environment ARN (`ListEnvironments` on `*`). The reference also lists tag condition keys (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`) and the `rbac-role` resource of the two data-plane operations, which are not served.

## DAG run metadata

The issue asks for "environments and DAG run metadata". The official MWAA API has no operation that creates or lists DAG runs. DAG runs belong to Airflow and are reachable only through `InvokeRestApi`, which executes the Airflow REST API. Storing DAG runs here would be invented data, so the simulator stores none and the issue stays open for the Airflow execution capability. This pull request therefore says "Part of #81".

## Rules fixed from the official model

| Member | Rule | Source |
| --- | --- | --- |
| Name | 1 to 80 characters, `[a-zA-Z][0-9a-zA-Z-_]*`, unique per Region | model |
| ExecutionRoleArn, SourceBucketArn, DagS3Path, NetworkConfiguration | required on create | model |
| NetworkConfiguration | `SubnetIds`: exactly 2; `SecurityGroupIds`: 1 to 5 | model |
| AirflowVersion | one of 2.7.2, 2.8.1, 2.9.2, 2.10.1, 2.10.3, 2.11.0, 3.0.6 (the current CreateEnvironment and UpdateEnvironment API reference; the pinned botocore model lists an older set, 1.10.12 to 2.10.3, so a version the pinned model knows but the reference no longer lists is refused, and later deprecations cannot be told apart); 3.0.6, the latest of this list, when omitted. The user guide lists newer versions (3.3.1, 3.2.1, 2.11.2) that this reference does not; the simulator follows the API reference and refuses them. An update may change the version only within its major version, up or down ([user guide](https://docs.aws.amazon.com/mwaa/latest/userguide/airflow-versions.html)); any listed version of the same major version is accepted | API reference, user guide |
| EnvironmentClass | one of mw1.micro, mw1.small, mw1.medium, mw1.large, mw1.xlarge, mw1.2xlarge; no documented default, so it stays absent when omitted | model documentation |
| Schedulers | at least 1; 2 to 5 on a larger-than-micro class; 1 on mw1.micro, which has one scheduler; stored default 1 on mw1.micro and 2 on another class, only when the class is given | model documentation, [environment class](https://docs.aws.amazon.com/mwaa/latest/userguide/environment-class.html) |
| MinWebservers, MaxWebservers | 2 to 5 on a larger-than-micro class; 1 on mw1.micro | model documentation, environment class |
| MinWorkers, MaxWorkers on mw1.micro | 1: the class does not auto-scale | environment class |
| MinWorkers, MaxWorkers | whole numbers of at least 1; the minimum must not exceed the maximum | model |
| WeeklyMaintenanceWindowStart, WebserverAccessMode, EndpointManagement, LogLevel | the model's patterns and enumerations | model |
| ListEnvironments | `MaxResults` 1 to 25; opaque `NextToken` | model |
| Environments per Region | 10 small, medium or large environments; the simulator counts every environment against 10 and does not enforce the separate quota of 5 mw1.xlarge or mw1.2xlarge environments | [service quotas](https://docs.aws.amazon.com/general/latest/gr/mwaa.html) |
| Workers per environment, web servers per environment | 25 and 5, the default quotas, which AWS can raise; the simulator keeps the defaults | [service quotas](https://docs.aws.amazon.com/general/latest/gr/mwaa.html) |

Create and update apply a rule to the members the request supplies. A row written by an earlier release of the simulator, which did not enforce these rules, therefore stays readable and updatable, and is returned exactly as stored.

## What the simulator decides for itself

- `Status` is `CREATING` and never changes: elapsed time does not make an environment `AVAILABLE`, because nothing would be running. Delete removes the row at once instead of passing through `DELETING`.
- `UpdateEnvironment` stores the new values and records `LastUpdate` with `CreatedAt` and the supplied `WorkerReplacementStrategy`. It reports no `LastUpdate.Status`, because nothing applies the update. `NetworkConfiguration` cannot be updated (the official input carries only `SecurityGroupIds`, which would need the stored subnets to be merged).
- `KmsKey` must name an enabled customer managed key of the account and Region in the native KMS service, by key ID, `key/<id>` or key ARN, in the create transaction. Aliases are refused, and a key is refused when native KMS is not connected.

## Not verified or not checked

- The documentation does not state the default `EnvironmentClass`, so none is stored. The pinned model states `UPDATING` and `CREATING_SNAPSHOT` as the statuses of an update in progress; the simulator never enters them because nothing applies an update.
- The documentation says a plugins or requirements path needs its object version; the simulator does not enforce it, since the SDK model marks the versions optional.
- The larger-environment quota (5 `mw1.xlarge` or `mw1.2xlarge` environments per Region) is not enforced; every environment counts against 10.
- `ExecutionRoleArn`, `SourceBucketArn`, subnets and security groups are checked for shape only, not against the native IAM, S3 or EC2 stores. No service-linked role, VPC endpoint service or Celery queue is created, and `KmsKey` grants are not modelled.
- `PluginsS3Path`, `RequirementsS3Path`, `StartupScriptS3Path` and `DagS3Path` are stored and never read.

## Console and checks

Open **AWS service catalog**, select **Amazon Managed Workflows for Apache Airflow**, then choose an environment. The generic form creates, edits and deletes environments, and the **Worker capacity** panel changes `MinWorkers`, `MaxWorkers` and the replacement strategy with the same limits as the API. The panel refuses an empty value, a non-integer, a value above 25 and an inverted range before sending, and shows the error the API returns.

Evidence: `go test ./internal/aws/catalog -run TestMWAA`, `node --test tools/console/test/mwaa-environment.test.mjs`, the fixture `test/e2e/catalog_fixtures/mwaa.json` (run by `test/e2e/aws_catalog_fixtures.py mwaa`), and the finite model `formal/MWAAEnvironmentRules.tla` with ten mutants. `test/e2e/mwaa_environment.py` drives the SDK workflow, a participant policy, two teams and a restart against the built binary; no CI step runs it, so it is run by hand. The finite model is not a proof of the implementation.
