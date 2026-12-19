# Amazon ECS tasks and services

Clusters and task definitions were already stored by the catalog. Issue #112 adds tasks and services. They are rows of the same `aws_catalog_resources` table in each team's SQLite database: kind `task` or `service`, with the cluster name as parent. The ECS JSON 1.1 protocol is shared by boto3, Scalar and the console. The shapes come from the pinned botocore 1.41.6 model.

The simulator has no container runtime, and the single-binary architecture allows no Docker. No image is pulled and no container is started. A task is never `PENDING` or `RUNNING`. It stops with stopCode `TaskFailedToStart`, and its stoppedReason says that no runtime exists. A service keeps `desiredCount` 0. Starting containers would need a real container engine, so issue #112 is only partly met. "Run bounded local tasks" is recorded and reported as a failed start, never as a run.

## Operations

| Operation | IAM (checked before any lookup) | Behaviour |
| --- | --- | --- |
| [RunTask](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_RunTask.html) | `ecs:RunTask` on the resolved revision ARN (`family:*` when the family has no ACTIVE revision). `iam:PassRole` for `overrides.taskRoleArn` and `overrides.executionRoleArn`. `ecs:TagResource` on each new task ARN when `tags` is given. | Records 1 to 10 tasks. The revision must be ACTIVE and list FARGATE in `requiresCompatibilities`. The task is `PROVISIONING` with desiredStatus `RUNNING` for 2 s, then `STOPPED` / `TaskFailedToStart`. |
| [StopTask](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_StopTask.html) | `ecs:StopTask` on the task ARN | Before the failure: `STOPPED` / `UserInitiated` with the given reason, and the task's tags are deleted (as the API documents). A stopped task is returned unchanged. |
| [DescribeTasks](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_DescribeTasks.html) | `ecs:DescribeTasks` on each task ARN | 1 to 100 IDs or ARNs. Unknown, expired, invalid or other-cluster identifiers are `MISSING` failures. Tags only with `include: [TAGS]`. |
| [ListTasks](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_ListTasks.html) | `ecs:ListTasks` on `*` | desiredStatus defaults to `RUNNING` (provisioning tasks). `STOPPED` lists stopped tasks, and `PENDING` matches nothing, as documented. `startedBy` must be the only filter. `family`, `launchType`, `serviceName` and `containerInstance` filter; a service or container instance never has a task. maxResults 1 to 100, default 100. |
| [CreateService](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_CreateService.html) | `ecs:CreateService` on the service ARN, `ecs:TagResource` with tags | `desiredCount` is required for REPLICA and must be 0. One PRIMARY deployment (`ecs-svc/` plus 19 digits), rolloutState `COMPLETED`. |
| [DescribeServices](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_DescribeServices.html) | `ecs:DescribeServices` on each service ARN | 1 to 10 names or ARNs, `MISSING` failures, tags with `include: [TAGS]`. |
| [ListServices](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_ListServices.html) | `ecs:ListServices` on `*` | ACTIVE services. maxResults 1 to 100, default 10. Every service is REPLICA and customer managed. |
| [UpdateService](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_UpdateService.html) | `ecs:UpdateService` on the service ARN | taskDefinition, networkConfiguration, platformVersion and forceNewDeployment start a new deployment. desiredCount (0 only), deploymentConfiguration, capacityProviderStrategy, propagateTags and availabilityZoneRebalancing do not. |
| [DeleteService](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_DeleteService.html) | `ecs:DeleteService` on the service ARN | The service is `INACTIVE` at once. The API reference uses `DRAINING` only while tasks need cleanup, and a simulator service has none. `force` therefore changes nothing. |

Every other operation of the pinned model that is not listed in the catalog spec returns HTTP 501 `UnknownOperationException`. That includes StartTask, task sets, container instances, attributes, account settings, capacity provider CRUD, service deployments and revisions, ECS Exec, Express gateway services and task protection. The IAM actions are those that the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/ecs/ecs.json) lists for each operation. `iam:PassRole`, which that reference lists for CreateService and UpdateService, never arises: the members that pass a role (`role`, load balancers, EBS volume configurations, VPC Lattice) are refused.

## Changes to existing operations

- DeleteCluster answers `ClusterContainsServicesException` while an ACTIVE service exists. It answers `ClusterContainsTasksException` while a task has not stopped. Otherwise it deletes the cluster's INACTIVE services and stopped tasks together with the cluster. AWS may keep tagged tasks of a deleted cluster visible; the simulator does not.
- DescribeClusters reports `activeServicesCount` from stored services. `runningTasksCount` and `pendingTasksCount` stay 0 because no task is ever RUNNING or PENDING.
- TagResource, UntagResource and ListTagsForResource reach tasks and services by ARN. They answer not found once a task or service is past its retention.

## Placement and inputs

- Only Fargate capacity exists. The request may name launchType `FARGATE` or a strategy of the `FARGATE` and `FARGATE_SPOT` capacity providers associated with the cluster. Without either, the cluster's default strategy applies. If the cluster has none, the EC2 launch type applies. EC2 and EXTERNAL answer InvalidParameterException "No Container Instances were found in your cluster." MANAGED_INSTANCES is refused.
- A strategy has at most 20 items. It allows one base and needs a positive weight when it has several providers, as the `CapacityProviderStrategyItem` documentation states. Tasks are assigned base first and then by weight. A weight-0 provider receives only its base.
- `networkConfiguration.awsvpcConfiguration` is required, with 1 to 16 subnets and at most 5 security groups. The IDs are stored but not resolved, and no network interface attachment is reported.
- `platformVersion` accepts `LATEST` (the default) and `1.4.0`. Other values answer `PlatformUnknownException`. Which other platform versions AWS currently accepts was not checked.
- The following answer InvalidParameterException before anything is written:
  - Refused members: placement constraints and strategies, volume configurations, `referenceId`, `enableExecuteCommand: true`, `enableECSManagedTags: true` and `propagateTags: SERVICE` on RunTask.
  - Malformed values: a `startedBy` other than 1 to 128 letters, numbers, hyphens, forward slashes and underscores, and a `clientToken` outside the documented length or the ASCII range 33 to 126. Control characters in any string are refused too.
  - Overrides: overrides longer than 8192 characters (measured as compact JSON), container overrides that name no container of the task definition or carry `environmentFiles`, and inference accelerator overrides (Elastic Inference is no longer available).
  - Tags: a tag key or value starting with `aws:` in any letter case, and duplicate tag keys.
- Services also require the ECS deployment controller, the REPLICA strategy (Fargate does not support DAEMON) and ROLLING deployments. `deploymentConfiguration` defaults to maximumPercent 200 and minimumHealthyPercent 100, the documented REPLICA defaults. The deployment circuit breaker is stored. Alarms, bake time, lifecycle hooks, and linear and canary configurations are refused.
- Load balancers, service registries, Service Connect, placement, EBS volumes, VPC Lattice, `role`, `healthCheckGracePeriodSeconds`, ECS Exec and ECS managed tags are refused for services. An empty list is accepted.
- UpdateService changes a capacity provider strategy only to another non-empty Fargate strategy. The documented transitions do not include changing a Fargate launch type to a Fargate capacity provider.

## Time, retention, idempotency and limits

- Nothing runs in the background. A task's state is derived on every read from its stored creation time and the engine clock. The 2-second provisioning window is a simulator choice; AWS documents no duration.
- A stopped task is visible for exactly one hour after it stopped. DescribeTasks documents "at least one hour". After that the task is deleted by the next RunTask in its cluster. An INACTIVE service stays describable for one hour, a simulator choice: DeleteService says only that INACTIVE services may be purged in the future. Its name can be reused at any time, which replaces the record.
- A RunTask `clientToken` replays the tasks it created while any of them is retained. Reusing it with other parameters answers `ConflictException`, with those task ARNs in `resourceIds`. A CreateService `clientToken` (up to 36 characters) with the same parameters returns the existing ACTIVE service. A duplicate ACTIVE name otherwise answers InvalidParameterException.
- Quotas from [Amazon ECS endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/ecs-service.html): 10 tasks per RunTask, 5,000 services per cluster (InvalidParameterException beyond) and 50 tags per resource. The simulator also keeps at most 1,000 retained tasks per cluster.
- Denials: RunTask, CreateService and UpdateService list AccessDeniedException in their API reference Errors sections. The [RunTask page](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_RunTask.html) gives it HTTP 400, and the simulator answers 400 for all three. The other operations do not model it and answer the common error's HTTP 403 ([Common Error Types](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/CommonErrors.html)). The served API reference documents the same split.
- Regions are isolated. A cluster, task or service ARN of another Region or account is not found or `MISSING`, and is never changed.

## Task lifecycle source

The [task lifecycle](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-lifecycle-explanation.html) page lists `PROVISIONING`, `PENDING`, `ACTIVATING`, `RUNNING`, `DEACTIVATING`, `STOPPING`, `DEPROVISIONING`, `STOPPED` and `DELETED`. It gives no state sequence for a task that fails to start. The simulator goes from `PROVISIONING` directly to `STOPPED` and uses the documented stop codes `TaskFailedToStart` and `UserInitiated`. The pages on stopped task errors list `TaskFailedToStart` as a category; the stoppedReason text is the simulator's own.

## Console and tests

Open **AWS service catalog** and select **Amazon Elastic Container Service**. The **ECS tasks and services** panel lists clusters and loads the RUNNING and STOPPED tasks and the ACTIVE services of the selected cluster. It follows every `nextToken` and describes the tasks in batches of 100 and the services in batches of 10. It can run a Fargate task, stop the selected task, create a desiredCount 0 service and delete the selected service.

`test/e2e/catalog_fixtures/ecs.json` runs the operations through `test/e2e/aws_catalog_fixtures.py`, part of `make e2e`, which hosted CI runs on release tags and manual runs. `test/e2e/ecs_tasks_services.py` drives replay, conflict, stop, a restart and the failure after it, service deployment and deletion against the built binary. No CI step runs that script; run it by hand with `python3 -B test/e2e/ecs_tasks_services.py`. `formal/ECSTaskServiceLifecycle.tla` is a finite model of the lifecycle, the refusal frame and the cluster deletion guard; it is not a proof of the implementation.
