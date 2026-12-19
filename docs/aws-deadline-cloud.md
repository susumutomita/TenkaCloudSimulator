# AWS Deadline Cloud

The simulator serves the farm, queue, fleet, job, step and task workflow of the pinned AWS Deadline Cloud model (botocore 1.41.6, REST-JSON, signing name `deadline`) against the team's SQLite database. It has no worker, no session and no render engine. A submitted job is compiled from its Open Job Description template into steps and tasks, which can be inspected, requeued, suspended, canceled, marked succeeded or failed, and archived through the documented update operations. No task is ever run: a task changes status only when a caller changes it.

Scope: issue #218 asks for "farms, fleets, queues, jobs and tasks; submit/cancel/inspect a bounded local render-task lifecycle". Farms, queues and fleets are stored resources. Jobs are submitted from templates, inspected with their steps and tasks, and moved through the documented task lifecycle. The lifecycle is bounded: a task never runs or renders, so the statuses a worker would set (`ASSIGNED`, `STARTING`, `SCHEDULED`, `INTERRUPTING`, `RUNNING`) never occur.

## Sources

Read on 2026-12-13:

- The pinned botocore 1.41.6 `deadline` model: operations, members, patterns, enumerations, errors and their documentation strings.
- The API reference pages [CreateJob](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_CreateJob.html), [UpdateJob](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_UpdateJob.html), [UpdateStep](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_UpdateStep.html), [UpdateTask](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_UpdateTask.html), [GetJob](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_GetJob.html), [GetTask](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_GetTask.html), [ListJobs](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_ListJobs.html), [ListSteps](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_ListSteps.html), [ListTasks](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_ListTasks.html), [JobSummary](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_JobSummary.html), [StepSummary](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_StepSummary.html), [TaskSummary](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_TaskSummary.html), [JobParameter](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/API_JobParameter.html) and [Common Errors](https://docs.aws.amazon.com/deadline-cloud/latest/APIReference/CommonErrors.html).
- The Developer Guide pages [Modify a job in Deadline Cloud](https://docs.aws.amazon.com/deadline-cloud/latest/developerguide/build-jobs-modifying.html) and [Schedule jobs in Deadline Cloud](https://docs.aws.amazon.com/deadline-cloud/latest/developerguide/build-jobs-scheduling.html).
- The User Guide pages [Deadline Cloud jobs](https://docs.aws.amazon.com/deadline-cloud/latest/userguide/deadline-cloud-jobs.html), [Processing Deadline Cloud jobs](https://docs.aws.amazon.com/deadline-cloud/latest/userguide/jobs-processing.html) and [Quotas](https://docs.aws.amazon.com/deadline-cloud/latest/userguide/deadline-cloud-quotas.html).
- The [AWS Deadline Cloud endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/deadlinecloud.html) of the AWS General Reference.
- The service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/deadline/deadline.json`, read in full.
- The Open Job Description [2023-09 template schemas](https://github.com/OpenJobDescription/openjd-specifications/wiki/2023-09-Template-Schemas). Its first section was read verbatim; the step and task parameter sections were read from a summary.

The User Guide's start page and a page named `service-quotas.html` returned only their title. No end-of-support or discontinuation notice was found on any page read.

## Operations

| Operation | Behaviour |
| --- | --- |
| CreateFarm, GetFarm, ListFarms, UpdateFarm, DeleteFarm | Stored farm records. |
| CreateQueue, GetQueue, ListQueues, UpdateQueue, DeleteQueue | Stored queue records. DeleteQueue also deletes the queue's jobs, steps and tasks, as its documentation says. |
| CreateFleet, GetFleet, ListFleets, UpdateFleet, DeleteFleet | Stored fleet records; no worker ever joins a fleet. |
| Storage profiles, limits, budgets and the tag operations | Stored records, unchanged by this work except where noted below. |
| CreateJob | Compile the template into steps and tasks and store the job. HTTP 201 with `jobId`. |
| GetJob, ListJobs | The job with its lifecycle status, a task run status summary and the count of tasks per status. |
| GetStep, ListSteps | Steps in template order, with their task counts, dependency counts, parameter space and required capabilities. |
| GetTask, ListTasks | Tasks in parameter order, with their parameter values and run status. |
| UpdateJob, UpdateStep, UpdateTask | Change task run statuses as described below; UpdateJob also changes priority, maxFailedTasksCount, maxRetriesPerTask and maxWorkerCount, and archives. |

Every other operation of the model, including CreateWorker, UpdateWorkerSchedule, the session operations, CreateQueueFleetAssociation, CreateQueueEnvironment, the Search operations and the Assume*Role operations, answers HTTP 501 `UnknownOperationException`.

## Job templates

CreateJob takes an Open Job Description template of `specificationVersion` `jobtemplate-2023-09`, as JSON or YAML (`templateType`), of at most 1,000,000 characters (the model's limit).

- **Accepted members.** `name`, `description`, `parameterDefinitions`, `jobEnvironments` and `steps` at the top level. On a step: `name`, `description`, `script`, `parameterSpace`, `dependencies`, `hostRequirements` and `stepEnvironments`. A step needs `script.actions.onRun.command`. Scripts and environments are stored and never run.
- **Job parameters.** Types STRING, PATH, INT and FLOAT, with `default`, `minValue`, `maxValue`, `minLength`, `maxLength` and `allowedValues` applied to the value CreateJob sends (`{"Name": {"int": "5"}}`) or to the default. A parameter without a default must be sent, and a parameter the template does not define is refused.
- **Task parameters.** Types INT, FLOAT, STRING and PATH. A range is a list of 1 to 1024 values, or, for INT, a range expression of comma-separated items `a`, `a-b` or `a-b:s` (for example `1-10:2`); a value that repeats is refused (the simulator's choice). The tasks of a step are every combination of its task parameters' values, the first parameter varying slowest. A step without parameters has one task.
- **Expressions.** `{{Param.<name>}}` references are resolved in the job name and in task parameter ranges. Any other expression there is refused; expressions inside scripts are stored as written.
- **Refused features.** `combination` expressions, `CHUNK[INT]` task parameters, template `extensions`, job attachments and other parameter types are refused with `ValidationException`, because the simulator does not implement them.
- **Dependencies.** `dependencies: [{dependsOn: <step>}]` must name another step of the job. A circular dependency stores the job with `lifecycleStatus` `CREATE_FAILED` and no steps, as the Schedule jobs page documents.
- **Host requirements.** `hostRequirements` amounts (`name`, `min`, `max`) and attributes (`name`, `anyOf`, `allOf`) are returned as `requiredCapabilities`, but they are never matched against fleets, so `NOT_COMPATIBLE` never occurs.

`sourceJobId` copies the template of a job in the same queue, which must still exist, and checks the new parameters against it. `template` and `sourceJobId` cannot both be sent. `storageProfileId` must name a storage profile of the farm. `attachments` is refused.

## Task lifecycle

A new task is READY, or PENDING in a step with dependencies, or SUSPENDED when the job is created with `targetTaskRunStatus` SUSPENDED. No worker exists, so a task changes only through these operations, with the effects the page "Modify a job in Deadline Cloud" documents:

| Target on UpdateJob or UpdateStep | Effect on the job's or step's tasks |
| --- | --- |
| READY | Every task switches to READY, or PENDING in a step whose dependencies have not all succeeded (requeue). |
| PENDING | The same requeue. The page's "Requeue a step" example uses PENDING; the simulator treats it the same on UpdateJob too. |
| CANCELED | Tasks that are not SUCCEEDED or FAILED become CANCELED. |
| FAILED | Tasks that are not SUCCEEDED become FAILED. |
| SUCCEEDED | Every task becomes SUCCEEDED. |
| SUSPENDED | Tasks that are not SUCCEEDED, CANCELED or FAILED become SUSPENDED. |

UpdateTask switches the one task to exactly the requested status ("the task switches to the specified status").

After every change, the dependency rules of the Schedule jobs page apply:
- When every dependency of a step has succeeded, its PENDING tasks become READY.
- When a dependency fails or is canceled, the step's PENDING, READY and SUSPENDED tasks become CANCELED, and the cancellation reaches that step's consumers in turn.
- Requeuing only the dependency does not restore the canceled consumers. Requeuing a consumer whose dependency has not succeeded makes it PENDING.

A job's or step's `taskRunStatus` is the simulator's summary of its tasks: SUCCEEDED when every task succeeded, otherwise the first of READY, PENDING, SUSPENDED, FAILED and CANCELED that any task has. The pages do not state this rule.

`lifecycleStatus` is CREATE_COMPLETE, CREATE_FAILED (circular dependency) or ARCHIVED.
- **Archive.** Accepted only when the job is FAILED, CANCELED, SUCCEEDED, SUSPENDED or NOT_COMPATIBLE, as the Modify a job page says.
- **Refused changes.** An archived job ("can't be scheduled or modified") refuses every update with `ConflictException` (`reason` STATUS_CONFLICT). A job whose creation failed refuses status changes the same way. The choice of error is the simulator's.

Values that are stored and returned but never applied, because no worker runs a task:
- `priority`, `maxFailedTasksCount`, `maxRetriesPerTask` and `maxWorkerCount`. `maxWorkerCount` defaults to -1 and 0 is refused, as the model documents.
- `taskFailureRetryCount` and `failureRetryCount`, which stay 0.

`startedAt`, `endedAt` and `latestSessionActionId` are never reported.

## Lists, idempotency and retention

- **Lists.** ListJobs returns jobs in creation order, ListSteps steps in template order, and ListTasks tasks in parameter order. When `maxResults` is omitted, a page holds 100 items; the order and the default are the simulator's choice. `nextToken` is bound to the operation and its queue, job or step; any other token is `ValidationException`. The `principalId` filter of ListJobs is refused because the simulator has no job members.
- **Idempotency.** A CreateJob with a `clientToken` already used in the queue returns the first job's ID when the request is the same, and is `ValidationException` when it differs. CreateJob models no conflict error. The token is kept as long as the job. The `clientToken` of UpdateJob, UpdateStep and UpdateTask is accepted; those updates set a target, so a retry has the same effect.
- **Retention.** Jobs are removed 120 days after they were submitted, as the User Guide page Processing Deadline Cloud jobs states. The UpdateJob reference says archived jobs are deleted 120 days after archiving; the simulator applies the earlier removal. An expired job is not found at once, and its rows are deleted by the next CreateJob of the Region.

## Quotas

From the Deadline Cloud quotas page:

| Quota | Value |
| --- | --- |
| Farms per Region | 2 |
| Queues per farm | 20 |
| Fleets per farm | 5 |
| Storage profiles per farm | 50 |
| Limits per farm | 50 |
| Jobs per farm | 100,000 |
| Steps per job | 200 |
| Tasks per step | 10,000 |
| Tasks per job | 10,000 |
| Step dependencies per step | 128 |
| Step consumers per step | 32 |

The open job description schema limits a template to 50 job parameters and 16 task parameters per step, and names to 128 characters for the job and 64 for a step.

A quota answers `ServiceQuotaExceededException` (HTTP 402) with `reason`, `resourceType` and `serviceCode`. `quotaCode` is left out because the simulator does not know the Service Quotas codes. The simulator also has two limits of its own:
- 50 budgets per farm;
- 200,000 tasks of live jobs per Region, a storage bound.

## Authorization

Every job, step and task operation is authorized before any lookup, so a denied caller gets the same answer whether or not the job exists. The service authorization reference lists the job resource type for each of these actions.

| Operation | Checked |
| --- | --- |
| CreateJob | `deadline:CreateJob` on the new job's ARN; with `sourceJobId`, also `deadline:GetJobTemplate` on the source job |
| GetJob, UpdateJob, GetStep, ListSteps, UpdateStep, GetTask, ListTasks, UpdateTask | The operation's action on `arn:aws:deadline:<region>:<account>:farm/<farm>/queue/<queue>/job/<job>` |
| ListJobs | `deadline:ListJobs` on the queue's `.../job/*` |
| CreateFarm, CreateQueue, CreateFleet | The operation's action, then `deadline:TagResource` on the new resource when tags are sent |
| CreateQueue, CreateFleet, UpdateQueue, UpdateFleet | `iam:PassRole` on the `roleArn` sent |

The reference also lists `deadline:TagResource` for CreateJob. The model's CreateJob has no tags member, so it is never needed. A denial is `AccessDeniedException` with HTTP 403, as the Common Errors page lists.

Tag keys starting with `aws:` in any letter case are refused on CreateFarm, CreateQueue, CreateFleet and TagResource. UntagResource still removes them, so a key stored by an older release can be cleaned up. Jobs are not taggable resources of the simulator.

## Errors

| Error | HTTP | When |
| --- | --- | --- |
| ValidationException (`reason`) | 400 | Invalid input or template, a refused feature, a reused client token, a foreign page token. |
| AccessDeniedException | 403 | Denied by IAM. |
| ResourceNotFoundException (`resourceId`, `resourceType`) | 404 | Unknown queue, job, step, task, storage profile or source job. |
| ConflictException (`reason`, `resourceId`, `resourceType`) | 409 | Update of an archived job, status change of a job whose creation failed, archive of an unsettled job. |
| ServiceQuotaExceededException (`reason`, `resourceType`, `serviceCode`) | 402 | A quota above. |

`ThrottlingException` is never returned.

## State and Regions

Jobs, steps and tasks live in the tables `aws_deadline_jobs`, `aws_deadline_steps` and `aws_deadline_tasks`. They survive a restart and are isolated by Region: the same farm, queue and job IDs sent to another Region are not found. The endpoints page lists ten Regions (us-east-1, us-east-2, us-west-2, ap-northeast-1, ap-northeast-2, ap-southeast-1, ap-southeast-2, eu-central-1, eu-west-1 and eu-west-2); the simulator does not refuse its other Regions. Time-dependent state (retention) is evaluated when read; there is no background worker.

## Console

A queue's detail page shows the panel "Deadline Cloud jobs":
- the queue's jobs, with Previous and Next paging;
- the selected job's summary, with buttons for each UpdateJob target and for the archive;
- its steps, and the selected step's tasks, with paging;
- a form that submits a JSON or YAML template.

A new selection aborts the earlier request and drops its answer.

## Tests

- Go tests: `internal/aws/catalog/deadline_jobs_test.go` and `deadline_template_test.go`.
- Console tests: `tools/console/test/deadline-jobs.test.mjs`.
- Catalog fixture: `test/e2e/catalog_fixtures/deadline.json`.
- SDK script: `test/e2e/deadline_jobs.py` drives farms, queues, fleets, a YAML job, task, step and job updates, a denied participant, another Region, a restart and deleting the queue against the built binary. It is run by hand, not by CI:

```
SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/deadline_jobs.py
```

## Formal model

`formal/DeadlineTaskLifecycle.tla` is a bounded TLA+ model: one job with a step A of two tasks and a step B of one task that depends on A. It checks these properties:

- Denied calls and changes to an archived job change nothing.
- Every change is authorized.
- An archived job is frozen, and was archived only from a settled state.
- Cancel, fail and suspend keep the tasks the page names.
- A job requeue holds the dependent step PENDING.
- A dependent step is released when its dependency succeeds, and canceled when the dependency newly fails or is canceled.

Each property is broken by a registered mutant. It is not a proof of the implementation.
