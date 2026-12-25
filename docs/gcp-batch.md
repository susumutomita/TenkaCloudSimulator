# Google Cloud Batch

Issue [#319](https://github.com/susumutomita/TenkaCloudSimulator/issues/319). A job runs one Python script per task, for real, in the contained CPython 3.12 WebAssembly interpreter that Lambda functions also use. The states, times and exit codes of jobs and tasks come from those runs. There is no VM, container, shell or network, and the output of a script is not stored.

The endpoint is `/_simulator/providers/gcp/batch/v1/`. Names, members and states follow `batch.v1`, revision 20260723, of `google-api-python-client` 2.199.0.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`projects.locations.jobs.create`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.jobs/create) | `batch.jobs.create` |
| [`projects.locations.jobs.get`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.jobs/get) | `batch.jobs.get` |
| [`projects.locations.jobs.list`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.jobs/list) | `batch.jobs.list` |
| [`projects.locations.jobs.delete`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.jobs/delete) | `batch.jobs.delete` |
| [`projects.locations.jobs.cancel`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.jobs/cancel) | The [permission reference](https://docs.cloud.google.com/iam/docs/roles-permissions/batch) names none for it |
| [`projects.locations.jobs.taskGroups.tasks.get`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.jobs.taskGroups.tasks/get) | `batch.tasks.get` |
| [`projects.locations.jobs.taskGroups.tasks.list`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.jobs.taskGroups.tasks/list) | `batch.tasks.list` |
| [`projects.locations.operations.get`](https://docs.cloud.google.com/batch/docs/reference/rest/v1/projects.locations.operations/get), to follow a cancellation or deletion | `batch.operations.get` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method, and any other identity receives `403 PERMISSION_DENIED` with the name of the permission before the simulator looks for the job. The locations are `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.

## Create and read a job

```json
{"taskGroups": [{"taskCount": "2", "taskSpec": {
  "maxRetryCount": 1, "maxRunDuration": "10s",
  "runnables": [{"script": {"text": "#!/usr/bin/env python3\nimport os\nprint('task', os.environ['BATCH_TASK_INDEX'])\n"}}]}}]}
```

- The job has one task group, `group0`, with one `script.text` runnable. Its first line must name Python 3: `#!/usr/bin/env python3`, `#!/usr/bin/python3` or `#!/usr/local/bin/python3`. [Batch runs a script without such a line with `/bin/sh`](https://docs.cloud.google.com/batch/docs/create-run-basic-job), which the simulator does not have.
- It also reads `priority`, `taskCount`, `parallelism`, `schedulingPolicy`, `maxRetryCount`, `maxRunDuration`, `timeout` and the `environment.variables` of the task and of the runnable. A script finds [`BATCH_TASK_INDEX`, `BATCH_TASK_COUNT` and `BATCH_TASK_RETRY_ATTEMPT`](https://docs.cloud.google.com/batch/docs/create-run-basic-job#predefined-environment-variables) in its environment.
- The exit status of the script decides the task. A failed task is [retried up to `maxRetryCount` times](https://docs.cloud.google.com/batch/docs/automate-task-retries). The job fails at the first task without a retry left, and its remaining tasks become `UNEXECUTED`.
- `parallelism` is stored, but one task of the whole simulator runs at a time, in the order of the task index. A started job ends before the next one starts. Of the queued jobs, the one with the highest `priority` starts first, and then the oldest.

Besides the status of the script, an attempt can end with an [exit code that Batch reserves](https://docs.cloud.google.com/batch/docs/troubleshooting):

| Exit code | Reason in the simulator |
| --- | --- |
| `50005` | The attempt ran over `maxRunDuration`, `timeout` or the local limit of 30 seconds |
| `50003` | The simulator stopped during the run |
| `50000` | The job was cancelled or deleted during the run, or the sandbox stopped it for its output or a fault |

The job and its tasks are saved in the transaction that accepts them, so queued work continues after a restart with `--state`. An attempt that a stop interrupts is recorded as failed with `50003` and follows the retry rule.

## Limits

| Item | Limit |
| --- | --- |
| Stored jobs, tasks of a job | 100, 20 |
| Request body | 64 KiB |
| Environment variables of a job | 32, with 4 KiB in all |
| One attempt | 30 seconds with the start of the interpreter, 128 MiB of memory (beyond it Python raises `MemoryError`, which ends the script with exit code 1 unless it is handled), 256 KiB each of standard output and standard error |
| Kept operations | The newest 1,000 of the project |

The process has two sandboxes for Lambda functions and Batch together. The runs that no client waits for (Batch, AWS Batch, Amazon ECS, the deployments of AWS App Runner, EventBridge Scheduler and Pipes, CloudFormation custom resources) take turns and use at most one of them. The wait is not part of the run time of a task, and the task stays `PENDING` until it has the sandbox.

## What is refused

A member that the simulator does not read is refused with `400 INVALID_ARGUMENT` and its path, for example `job.taskGroups[0].taskSpec.runnables[0].container`. This covers containers, shell scripts, `script.path`, barriers, background and always-run runnables, `ignoreExitStatus`, volumes, compute resources, GPUs, `allocationPolicy`, `logsPolicy`, `lifecyclePolicies`, secret and encrypted variables, `taskEnvironments`, notifications and `labels`. The query parameters `requestId`, `filter` and `reason` are refused too. Other methods, including `operations.list`, return `501 UNIMPLEMENTED`.

Tasks have no state `ASSIGNED`, because no VM is assigned. Jobs stay until they are deleted; Batch deletes them 60 days after they end.

## Console

Select **Google Cloud → Batch** as the project owner. The page lists the jobs of a location, creates a job from a script, and shows the tasks, exit codes and events of a job. **Cancel job** and **Delete job** use the methods above. The page does not refresh by itself; choose **Refresh**. The [API reference](/_simulator/docs/gcp-batch.html) can send the same requests.
