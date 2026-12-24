# Amazon ECS tasks and services

Issues [#112](https://github.com/susumutomita/TenkaCloudSimulator/issues/112) and [#273](https://github.com/susumutomita/TenkaCloudSimulator/issues/273). A Fargate task of one Python container runs for real in the contained CPython 3.12.16 WebAssembly interpreter that Lambda functions also use. Its states, times, exit code and output come from that run. There is no container runtime: no image is pulled, and a task with another container stops with `TaskFailedToStart` and the reason. A service keeps `desiredCount` 0.

Tasks and services are rows of the `aws_catalog_resources` table in each team's SQLite database, like clusters and task definitions: kind `task` or `service`, with the cluster name as parent. The ECS JSON 1.1 protocol is shared by boto3, Scalar and the console. The shapes come from the pinned botocore 1.41.6 model.

## What Fargate support means

AWS Fargate is used through ECS and EKS; the pinned botocore models have no service for it. Here support means only this: a task that RunTask starts on `FARGATE` or `FARGATE_SPOT` and that meets all of these rules runs.

| Part of the task | Rule |
| --- | --- |
| Containers | Exactly one, and it is essential |
| `image` | `python:3.12` or `python:3.12.16`, also with `-slim`, `-bookworm`, `-trixie`, `-slim-bookworm`, `-slim-trixie` or `-alpine`, and from `library/`, `docker.io/library/` or `public.ecr.aws/docker/library/`. It is a statement about the Python version; only the standard library of the interpreter is there |
| `entryPoint` and `command` together | `["python3", "-c", "<source>", "<argument>"...]`, also with `python` or `python3.12` |
| `environment` | At most 50 variables with 7 KiB in all |
| `logConfiguration` | None, or `awslogs` as described under [Output](#output) |
| Other container members | `cpu`, `memory` and `memoryReservation`, which have no effect |
| Other task members | `executionRoleArn`, and a `runtimePlatform` for `LINUX` |
| Overrides | `command` and `environment` of the container, `cpu`, `memory` and `executionRoleArn`. A `command` replaces the one of the definition. Variables are [added or replace one with the same name](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_ContainerOverride.html) |

Any other member, such as `portMappings`, `secrets`, `healthCheck`, `volumes` or `taskRoleArn`, is not ignored: the task stops with `TaskFailedToStart`, and `stoppedReason` names the member. An empty list, `false` and an empty string count as absent. RunTask itself still accepts every request that it accepted before, with the same permissions.

Pods on [EKS Fargate profiles](aws-eks.md#pods) run the same way. Not part of this support: service tasks, more than one container, network interfaces, the task metadata endpoint and credentials for the program.

## From RunTask to the end

- The task is saved in the transaction that accepts it. It goes from `PROVISIONING` to `PENDING` to `RUNNING` to `STOPPED`. One ECS task of the whole simulator runs at a time, the oldest first, and it takes turns with the jobs of AWS Batch and the other background runs. A task that RunTask accepts while another one runs stays `PROVISIONING` until that one has ended; then it is `PENDING` until it has the interpreter.
- When the program ends, `stopCode` is `EssentialContainerExited`, `stoppedReason` is `Essential container in task exited`, and the container has the exit code of the program.
- A run has 30 seconds, which include the start of the interpreter, 128 MiB of memory and 256 KiB each of standard output and standard error. These are limits of the simulator. A program over the limit of time or output is stopped: `EssentialContainerExited` without an exit code, and the reason names the limit. Without memory, Python raises `MemoryError`, which ends the program with exit code 1 if it does not catch it.
- StopTask on a waiting task stops it at once. On a running task, `desiredStatus` is `STOPPED` at once and `lastStatus` when the program has ended. AWS sends SIGTERM and [after 30 seconds SIGKILL](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_StopTask.html); the simulator only ends the program, so there is no exit code.
- After a restart with `--state` a waiting task still runs. A run that the stop interrupted is not repeated: the task is `STOPPED` and the reason says so.
- A task that cannot run is `PROVISIONING` for 2 seconds and then `STOPPED`.

## Output

Without `logConfiguration` the output is not kept. With the log driver `awslogs` it goes to the simulator's CloudWatch Logs, to the stream [`<prefix>/<container>/<task ID>`](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_LogConfiguration.html).

- `awslogs-group`, `awslogs-region` and `awslogs-stream-prefix` are required. The Region must be that of the task; AWS also takes another one. `awslogs-create-group`, `mode` and `max-buffer-size` are accepted; the last two have no effect, because the output is written when the program has ended. `awslogs-datetime-format` and `awslogs-multiline-pattern` are not supported.
- The stream is written with the execution role, not with the permissions of the caller. The role must exist, trust `ecs-tasks.amazonaws.com` without a condition, and allow `logs:CreateLogStream` and `logs:PutLogEvents`, and `logs:CreateLogGroup` when `awslogs-create-group` is `true` and the group is missing. Otherwise the program does not start: `TaskFailedToStart` with `ResourceInitializationError` and the reason.
- Each line that is not empty is one event, first standard output and then standard error, with the time at which the program ended. At most 64 KiB and 500 lines are kept; the `reason` of the container says when output is missing.
- The log group has a stream for each task until it is deleted. The simulator holds 1,000 log streams for everything that the team runs; beyond that a task with `awslogs` does not start.
- A container named `default` with the group `/aws/batch/job` does not start, because its stream would have the name of an [AWS Batch](aws-batch.md#output) stream, of which only the newest are kept.
- When CloudWatch Logs is delegated to another backend, a task with `awslogs` does not start.

## Operations

| Operation | IAM (checked before any lookup) | Behaviour |
| --- | --- | --- |
| [RunTask](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_RunTask.html) | `ecs:RunTask` on the resolved revision ARN (`family:*` when the family has no ACTIVE revision). `iam:PassRole` for `overrides.taskRoleArn` and `overrides.executionRoleArn`. `ecs:TagResource` on each new task ARN when `tags` is given. | Records 1 to 10 tasks. The revision must be ACTIVE and list FARGATE in `requiresCompatibilities`. A task that meets the rules above runs; any other stops with `TaskFailedToStart`. |
| [StopTask](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_StopTask.html) | `ecs:StopTask` on the task ARN | Stops a task that has not stopped, with stopCode `UserInitiated` and the given reason, and deletes its tags (as the API documents). A task that has stopped, or that StopTask is already stopping, is returned unchanged. A reason of a task that can run has at most 1,024 characters. |
| [DescribeTasks](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_DescribeTasks.html) | `ecs:DescribeTasks` on each task ARN | 1 to 100 IDs or ARNs. Unknown, expired, invalid or other-cluster identifiers are `MISSING` failures. Tags only with `include: [TAGS]`. |
| [ListTasks](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_ListTasks.html) | `ecs:ListTasks` on `*` | desiredStatus defaults to `RUNNING`, which includes tasks that wait. `STOPPED` lists stopped tasks and those that StopTask is stopping, and `PENDING` matches nothing, as documented. `startedBy` must be the only filter. `family`, `launchType`, `serviceName` and `containerInstance` filter; a service or container instance never has a task. maxResults 1 to 100, default 100. |
| [CreateService](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_CreateService.html) | `ecs:CreateService` on the service ARN, `ecs:TagResource` with tags | `desiredCount` is required for REPLICA and must be 0. One PRIMARY deployment (`ecs-svc/` plus 19 digits), rolloutState `COMPLETED`. |
| [DescribeServices](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_DescribeServices.html) | `ecs:DescribeServices` on each service ARN | 1 to 10 names or ARNs, `MISSING` failures, tags with `include: [TAGS]`. |
| [ListServices](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_ListServices.html) | `ecs:ListServices` on `*` | ACTIVE services. maxResults 1 to 100, default 10. Every service is REPLICA and customer managed. |
| [UpdateService](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_UpdateService.html) | `ecs:UpdateService` on the service ARN | taskDefinition, networkConfiguration, platformVersion and forceNewDeployment start a new deployment. desiredCount (0 only), deploymentConfiguration, capacityProviderStrategy, propagateTags and availabilityZoneRebalancing do not. |
| [DeleteService](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_DeleteService.html) | `ecs:DeleteService` on the service ARN | The service is `INACTIVE` at once. The API reference uses `DRAINING` only while tasks need cleanup, and a simulator service has none. `force` therefore changes nothing. |

Every other operation of the pinned model that is not listed in the catalog spec returns HTTP 501 `UnknownOperationException`. That includes StartTask, task sets, container instances, attributes, account settings, capacity provider CRUD, service deployments and revisions, ECS Exec, Express gateway services and task protection. The IAM actions are those that the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/ecs/ecs.json) lists for each operation. `iam:PassRole`, which that reference lists for CreateService and UpdateService, never arises: the members that pass a role (`role`, load balancers, EBS volume configurations, VPC Lattice) are refused.

The reference also lists `iam:PassRole` for RunTask. The simulator checks it for the roles of a task definition when the definition is registered, and at RunTask only for roles in `overrides`. So a caller without that permission can still run a registered definition here.

## Changes to existing operations

- DeleteCluster answers `ClusterContainsServicesException` while an ACTIVE service exists. It answers `ClusterContainsTasksException` while a task has not stopped. Otherwise it deletes the cluster's INACTIVE services and stopped tasks together with the cluster. AWS may keep tagged tasks of a deleted cluster visible; the simulator does not.
- DescribeClusters reports `activeServicesCount` from stored services. `runningTasksCount` and `pendingTasksCount` count the tasks in these states. UpdateCluster, UpdateClusterSettings and PutClusterCapacityProviders answer with the same counts.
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

- The state of a task that cannot run is derived on every read from its stored creation time and the engine clock. Its 2 seconds in `PROVISIONING` are a simulator choice; AWS documents no duration.
- A stopped task is visible for exactly one hour after it stopped. DescribeTasks documents "at least one hour". After that the task is deleted by the next RunTask in its cluster. An INACTIVE service stays describable for one hour, a simulator choice: DeleteService says only that INACTIVE services may be purged in the future. Its name can be reused at any time, which replaces the record.
- A RunTask `clientToken` replays the tasks it created while any of them is retained. Reusing it with other parameters answers `ConflictException`, with those task ARNs in `resourceIds`. A CreateService `clientToken` (up to 36 characters) with the same parameters returns the existing ACTIVE service. A duplicate ACTIVE name otherwise answers InvalidParameterException.
- Quotas from [Amazon ECS endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/ecs-service.html): 10 tasks per RunTask, 5,000 services per cluster (InvalidParameterException beyond) and 50 tags per resource. The simulator also keeps at most 1,000 retained tasks per cluster. A task that can run has at most 40 KiB of stored description, or it stops with `TaskFailedToStart`.
- Denials: RunTask, CreateService and UpdateService list AccessDeniedException in their API reference Errors sections. The [RunTask page](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/API_RunTask.html) gives it HTTP 400, and the simulator answers 400 for all three. The other operations do not model it and answer the common error's HTTP 403 ([Common Error Types](https://docs.aws.amazon.com/AmazonECS/latest/APIReference/CommonErrors.html)). The served API reference documents the same split.
- Regions are isolated. A cluster, task or service ARN of another Region or account is not found or `MISSING`, and is never changed.

## Task lifecycle source

The [task lifecycle](https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-lifecycle-explanation.html) page lists `PROVISIONING`, `PENDING`, `ACTIVATING`, `RUNNING`, `DEACTIVATING`, `STOPPING`, `DEPROVISIONING`, `STOPPED` and `DELETED`. It gives no state sequence for a task that fails to start. The simulator uses `PROVISIONING`, `PENDING`, `RUNNING` and `STOPPED`. It leaves out the other states. A task that StopTask is stopping stays `RUNNING` with desiredStatus `STOPPED` until its program has ended. Of the documented stop codes it uses `EssentialContainerExited`, `TaskFailedToStart` and `UserInitiated`. The stoppedReason texts other than `Essential container in task exited` are the simulator's own. Task state changes are not sent to EventBridge.

## Console and tests

Open **AWS service catalog** and select **Amazon Elastic Container Service**. The **ECS tasks and services** panel lists clusters and loads the RUNNING and STOPPED tasks and the ACTIVE services of the selected cluster. It follows every `nextToken` and describes the tasks in batches of 100 and the services in batches of 10. For a stopped task it shows the stop code and the reason. It can run a Fargate task, stop the selected task, create a desiredCount 0 service and delete the selected service.

`test/e2e/catalog_fixtures/ecs.json` runs the operations through `test/e2e/aws_catalog_fixtures.py`, part of `make e2e`, which hosted CI runs on release tags and manual runs. `test/e2e/ecs_tasks_services.py` drives replay, conflict, stop, a restart and the failure after it, service deployment and deletion against the built binary. No CI step runs that script; run it by hand with `python3 -B test/e2e/ecs_tasks_services.py`. `formal/ECSTaskServiceLifecycle.tla` is a finite model of the lifecycle of a task that cannot run, the refusal frame and the cluster deletion guard; it is not a proof of the implementation.
