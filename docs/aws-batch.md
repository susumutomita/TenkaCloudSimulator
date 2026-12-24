# AWS Batch

Issue [#105](https://github.com/susumutomita/TenkaCloudSimulator/issues/105). A submitted job runs for real in the contained CPython 3.12.16 WebAssembly interpreter that Lambda functions also use. Its states, times, exit codes and output come from that run. There is no container runtime, instance, cluster or network. Names, members and states follow the `batch` model of botocore 1.41.6.

## Which jobs run

| Job | What happens |
| --- | --- |
| Definition with `platformCapabilities` `["FARGATE"]`, an image `python:3.12` or `python:3.12.16` (also with `-slim`, `-bookworm`, `-trixie`, `-slim-bookworm`, `-slim-trixie` or `-alpine`, and from `library/`, `docker.io/library/` or `public.ecr.aws/docker/library/`), and a command `["python3", "-c", "<source>", "<argument>"...]` | It runs, and its exit status decides between `SUCCEEDED` and `FAILED` |
| The same with another image or another command | `FAILED` without an attempt; `statusReason` names the image or the command |
| Definition for `EC2`, which is also the default | It stays `RUNNABLE`; `statusReason` says that there are no instances |
| No compute environment of the queue is usable | It stays `RUNNABLE` with a `statusReason`. The texts for an `INVALID` environment and for too few `maxvCpus` are those of [the user guide](https://docs.aws.amazon.com/batch/latest/userguide/job_stuck_in_runnable.html) |
| A member that the simulator does not read | The request is refused with `ClientException` and the name of the member |

The command is the one after overrides and [`Ref::` substitution](https://docs.aws.amazon.com/batch/latest/userguide/job_definition_parameters.html#parameters). `python` and `python3.12` work like `python3`. The image is a statement about the Python version: nothing is pulled, and only the standard library of the interpreter is there.

## Compute environments

| Environment | `status` |
| --- | --- |
| `MANAGED`, `FARGATE` or `FARGATE_SPOT`, with `subnets` and `securityGroupIds` | `VALID`. The subnets and groups are not looked up, so an ID that does not exist is not noticed |
| The same without one of the two, or with a member that [does not apply to Fargate](https://docs.aws.amazon.com/batch/latest/APIReference/API_ComputeResource.html), such as `minvCpus` | `INVALID` with a `statusReason` |
| `EC2`, `SPOT`, EKS and `UNMANAGED` | `CREATING` with a `statusReason`, because no instance or node exists |

A job takes the first environment, by `order`, that is `ENABLED` and `VALID` and whose `maxvCpus` covers its `VCPU`. Environments stored by an earlier version follow the same rule.

## Operations

| Operation | IAM action and resource |
| --- | --- |
| [RegisterJobDefinition](https://docs.aws.amazon.com/batch/latest/APIReference/API_RegisterJobDefinition.html) | `batch:RegisterJobDefinition` on the definition, and `iam:PassRole` on an `executionRoleArn` |
| [SubmitJob](https://docs.aws.amazon.com/batch/latest/APIReference/API_SubmitJob.html) | `batch:SubmitJob` on the queue and on the definition [with its revision](https://docs.aws.amazon.com/batch/latest/userguide/iam-example-restrict-job-submission.html). With `tags` also `batch:TagResource` on the job |
| [DescribeJobs](https://docs.aws.amazon.com/batch/latest/APIReference/API_DescribeJobs.html), [ListJobs](https://docs.aws.amazon.com/batch/latest/APIReference/API_ListJobs.html) | The action on `*` |
| [CancelJob](https://docs.aws.amazon.com/batch/latest/APIReference/API_CancelJob.html), [TerminateJob](https://docs.aws.amazon.com/batch/latest/APIReference/API_TerminateJob.html) | The action on the job |

- Only a request that names an `executionRoleArn`, which was refused before, needs `iam:PassRole`. No request that worked before needs more.
- The [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsbatch.html) also lists the job as a resource of `batch:SubmitJob`. The simulator does not require it, because the example policies of the user guide grant only the queue and the definition.
- It lists environments and scheduling policies as resources of CreateJobQueue and UpdateJobQueue too. The simulator checks only the queue, as before.

## From SubmitJob to the end

- The job is saved in the transaction that accepts it. A job with `dependsOn` is `PENDING` until those jobs have ended, and fails if one did not succeed. After a restart with `--state` the work continues. An attempt that the stop interrupted is recorded as failed and follows the retry rule.
- One job of the whole simulator runs at a time: from the queue with the highest `priority`, the oldest `RUNNABLE` job. A job that no environment can take blocks its queue until it is cancelled or an environment fits.
- `retryStrategy` gives up to 10 attempts, with `evaluateOnExit`. A failed attempt that matches no condition is retried, as documented. The pattern `*` also matches a reason that is absent, as the [example with `AGENT`](https://docs.aws.amazon.com/batch/latest/userguide/job_retries.html) needs.
- An attempt has 30 seconds, which include the start of the interpreter. AWS allows no timeout under 60 seconds, so `attemptDurationSeconds` is checked and stored but this limit always comes first. A job that reaches it is not retried.
- The program finds the variables of the definition and the overrides, and `AWS_BATCH_JOB_ID`, `AWS_BATCH_JOB_ATTEMPT`, `AWS_BATCH_JQ_NAME` and `AWS_BATCH_CE_NAME`.
- CancelJob ends a job that has not started. A `PENDING` job ends when the jobs it waits for have ended. For a started job it succeeds and changes nothing. TerminateJob also stops a running job, which then is `FAILED` with the reason of the request.
- DescribeJobs leaves out an unknown ID. ListJobs shows `RUNNING` jobs unless `jobStatus` or one filter says otherwise. The filter takes one value of `JOB_NAME`, `JOB_DEFINITION`, `BEFORE_CREATED_AT` or `AFTER_CREATED_AT`.

## Output

Each attempt gets a log stream `<definition>/default/<id>` in the log group `/aws/batch/job` of the simulator's CloudWatch Logs, and `logStreamName` names it. The stream is written with the `executionRoleArn`: the role must exist, trust `ecs-tasks.amazonaws.com` without a condition, and allow `logs:CreateLogStream` and `logs:PutLogEvents`. Otherwise the attempt fails with `ResourceInitializationError`, as a Fargate task does.

Each line that is not empty is one event, first standard output and then standard error, with the time at which the attempt ended. At most 64 KiB and 500 lines are kept; `container.reason` says when output is missing. When CloudWatch Logs is delegated to another backend, jobs have no log stream and their output is not kept.

## Limits

| Item | Limit |
| --- | --- |
| Jobs of a queue | 100. A new job replaces the oldest ended one on which neither it nor an unfinished job depends; without one, SubmitJob is refused |
| Definition, overrides and parameters of a job | 40 KiB |
| Environment variables | 50, with 7 KiB in all |
| Dependencies of a job | 20 |
| Log streams of attempts | 100, over all queues and Regions. Beyond that, a new attempt removes the oldest stream with its events. The job still names it in `logStreamName`, but GetLogEvents answers `ResourceNotFoundException`. AWS keeps the streams. A stream with another form of name in the same group stays |
| Log events of an attempt | 500 lines, within the first 64 KiB of output |
| CloudWatch Logs of the simulator | 1,000 log streams and 100,000 events (64 MiB) for everything that the team runs. Jobs take at most 100 streams and 50,000 events of them. When the others have used up the streams, an attempt fails with `ResourceInitializationError`; when they have used up the events, the job ends as usual and `container.reason` says that its output was not stored |
| One attempt | 128 MiB of memory, 256 KiB each of standard output and standard error. `VCPU` and `MEMORY` must be a Fargate size but do not change this |

## Console

- The form for a job definition makes a Fargate definition that runs the Python program in the form, with the image `python:3.12` and an execution role. For EC2 it stores the image name, vCPUs and memory; such a job does not run.
- The form for a job queue takes a name, a priority and one to three compute environments in their order. Only an environment that is `ENABLED` and `VALID` can be added; the others are shown with the reason why they take no jobs. The SDK also creates a queue without an environment, with a scheduling policy, with time limits or with service environments.
- The page of the job queues has a panel with the same choice for a queue that exists. It saves with UpdateJobQueue. An environment that the queue already names stays in the list, also when it takes no jobs. While an order is not saved, the other actions of the page are off; another page or Region drops it.
- To delete a queue, set its state to `DISABLED` with Edit, then use Delete.

## What is not done

- Refused by name in SubmitJob: `arrayProperties`, `dependsOn.type`, `nodeOverrides`, `ecsPropertiesOverride`, `eksPropertiesOverride`, `consumableResourcePropertiesOverride`, `shareIdentifier`, `schedulingPriorityOverride`, `propagateTags`, and `instanceType`, `vcpus` and `memory` of `containerOverrides`. A queue with a scheduling policy or service environments accepts no jobs.
- Refused by name in RegisterJobDefinition: `secrets`, `jobRoleArn`, `volumes`, `mountPoints`, `logConfiguration`, `networkConfiguration`, `fargatePlatformConfiguration`, `runtimePlatform`, `tags` and every other member that is not in the first table or the notes above.
- Service jobs, GetJobQueueSnapshot, ListJobsByConsumableResource and UpdateConsumableResource answer HTTP 501 `UnknownOperationException`. `jobStateTimeLimitActions` of a queue are stored and not executed.
- Deleting a `DISABLED` queue stops its running job and deletes the records of its jobs. AWS Batch terminates the jobs and keeps the records for a time.
- The console lists and submits jobs with the general forms of the service catalog. It has no buttons for CancelJob and TerminateJob; use the SDK or the API reference.
