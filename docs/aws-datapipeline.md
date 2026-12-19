# AWS Data Pipeline

The simulator serves AWS Data Pipeline pipelines whose only work is one bounded copy: the current version of one local S3 object is copied to another key of a local bucket in the same Region. The pipeline definition, run history and S3 bytes live in the team's SQLite database. Nothing leaves the process: there is no EC2 or EMR resource, task runner, schedule, precondition, parameter, expression, shell command, notification or retry.

AWS no longer accepts new Data Pipeline customers (announced 2024-07-25) and adds no features. The service is not on the full-shutdown list as of the pinned reading. This page records what the pinned official model (botocore 1.41.6, API version 2012-10-29, AWS JSON 1.1, target prefix `DataPipeline`, signing name `datapipeline`) and the AWS documentation fix, what the simulator decides for itself, and what could not be checked.

## Operations

| Operation | Status | Notes |
| --- | --- | --- |
| CreatePipeline | Served | `name` and `uniqueId` are required. A repeat with the same Region, name and uniqueId returns the first `pipelineId` and changes nothing; the pair is free again after DeletePipeline. Tags are refused with `InvalidRequestException`. |
| ValidatePipelineDefinition, PutPipelineDefinition | Served | Validation problems are returned with `errored: true` and the messages per object id. Put keeps an errored definition as the latest version, so it can be corrected and resubmitted; validation stores nothing. The active definition and the run history are never changed by a Put. |
| GetPipelineDefinition | Served | `version` is `latest` (default) or `active`. `active` is the definition of the last successful activation; a never-activated pipeline answers `InvalidRequestException` (the behaviour of AWS here is not documented). |
| DescribePipelines | Served | Up to 25 ids. Fields: `@pipelineState`, `@accountId`, `uniqueId`; description when set. |
| ListPipelines | Served | 25 pipelines per page and a `marker`; the marker is bound to the Region. |
| ActivatePipeline | Served | Re-validates the latest definition and records one run. Returns an empty body. |
| DeactivatePipeline | Served | `cancelActive` defaults to true. |
| QueryObjects, DescribeObjects | Served | COMPONENT, INSTANCE and ATTEMPT objects. |
| DeletePipeline | Served | Removes the pipeline, definitions and run history; S3 objects stay. |
| AddTags, RemoveTags, EvaluateExpression, GetAccountLimits, PollForTask, PutAccountLimits, ReportTaskProgress, ReportTaskRunnerHeartbeat, SetStatus, SetTaskStatus | HTTP 501 `UnknownOperationException` | Task-runner and tag operations are not part of the bounded copy. |

IAM follows the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/datapipeline/datapipeline.json): one `datapipeline:<Operation>` action per served operation, on `arn:aws:datapipeline:<region>:<account>:pipeline/<pipelineId>`; CreatePipeline and ListPipelines use `*`. The reference lists no dependent actions, but the Developer Guide (the tag-policy examples) grants `iam:PassRole` on the roles that Data Pipeline needs, and this simulator already enforces `iam:PassRole` for Lambda, Firehose and ECS. As the simulator's reading of that guide, `PutPipelineDefinition` and `ActivatePipeline` therefore also require `iam:PassRole` on the role named by the Default object's `role` field (`arn:aws:iam::<account>:role/<name>`), evaluated before any write and outside the store transaction. A refusal is `AccessDeniedException` and nothing is stored or run; an explicit deny wins. `ValidatePipelineDefinition` and a Put that is not saved (see validation below) do not check it. The role is also checked when the pipeline is defined, activated and run (see below). Authorization is evaluated before the pipeline is looked up, so a denied caller cannot tell an existing pipeline from a missing one.

## Errors

| Situation | Response |
| --- | --- |
| Invalid, unsupported or refused request (tags, parameters, fields with both or neither value, a bad marker, a bad query, no pipeline id, a refused activation) | `InvalidRequestException`, HTTP 400 |
| Unknown pipeline in the Region | `PipelineNotFoundException`, HTTP 400 |
| Missing IAM permission | `AccessDeniedException`, HTTP 403 |
| Storage failure | `InternalServiceError`, HTTP 500 |

`PipelineDeletedException` is modeled but never returned: a deleted pipeline is gone and answers `PipelineNotFoundException`. The HTTP status codes follow the JSON 1.1 convention of the pinned model; `AccessDeniedException` is the AWS common error and is not modeled per operation.

## The definition this simulator runs

A definition is exactly four objects. Field values are strings or references, never both. Any other object type, field, value or reference is a validation error, never silently ignored.

| Object | Required fields | Rules |
| --- | --- | --- |
| `Default` (id and name `Default`) | `scheduleType` = `ondemand`; `role` | `role` names a local native IAM role whose trust policy allows `datapipeline.amazonaws.com`. |
| S3DataNode (two) | `type`, `filePath`, `s3EncryptionType` = `NONE` | `filePath` is `s3://bucket/key` naming one object; `compression` can only be `none`; optional `parent` must refer to `Default`. The local S3 does not encrypt, so AWS's default server-side encryption cannot be honoured and the explicit `NONE` is required. |
| CopyActivity (one) | `type`, `input`, `output`, `workerGroup` = `local-copy` | `input` and `output` refer to two different S3DataNode objects with different paths; every node must be referenced; optional `parent` must refer to `Default`. |

Quotas from the [Data Pipeline limits](https://docs.aws.amazon.com/general/latest/gr/datapipeline.html): 100 pipelines per Region, 100 objects per pipeline (more are a validation error and nothing is saved), 256 bytes per object id and name (a validation error), 50 fields per object and 15,360 UTF-8 bytes per object (validation errors), 10,240 bytes per field value and 256 bytes per field name (the model). The per-object instance and per-5-minutes limits of AWS are not reproduced.

## Runs

* ActivatePipeline stores the latest definition as the active one and records run `n` (the instance `@<CopyActivity id>_run<n>`). It starts 2 seconds later (the simulator's choice). There is no background worker: the first `DescribePipelines`, `QueryObjects`, `DescribeObjects`, `ActivatePipeline`, `DeactivatePipeline` or `DeletePipeline` of that pipeline at or after that time runs the copy, evaluated against the engine clock, in the same SQLite transaction as the run record. `GetPipelineDefinition` and `ListPipelines` do not run it. Repeated reads copy once. `DeletePipeline` runs a run that is already due before it removes the history; only a run that has not started yet is dropped.
* The copy reads the whole current version of the input object and writes it as the new current version of the output key, honouring the bucket's versioning and the local store quotas. Content type is kept. It runs with the permissions of the Default role only: `s3:GetObject` on the input object and `s3:PutObject` on the output object must be allowed by the role's own policy at run time, and the role must still exist, trust the Data Pipeline service and be the same role (same id) as at activation.
* Only single-part objects of at most 8 MiB (the local S3 limit) holding UTF-8 text without NUL bytes and without CR bytes are copied, so the output is byte-identical (an empty object is copied as an empty object). The copy runs inside a savepoint: on any refusal it is rolled back, so a FAILED run (including one refused by a full local store) leaves the output object, its versions and its current view exactly as they were. Anything else, a missing or deleted input, a bucket that does not exist or is in another Region, a denied permission, a role problem or a full local store marks the run FAILED with the reason in the attempt's `errorMessage` and leaves the output exactly as it was.
* States: pipeline `PENDING` (never activated), `SCHEDULED` (activated; stays so after a run ends, as an on-demand pipeline can be activated again), `DEACTIVATING` (deactivated with `cancelActive=false` while its run has not executed yet), `INACTIVE`. `FINISHED` is not served. Instances and attempts: `SCHEDULED`, `FINISHED`, `FAILED`, `CANCELED`; `RUNNING` is never observed because the copy is one transaction. An attempt `@<activity>_run<n>_Attempt=1` exists once the run executed. Data nodes have no instances.
* Reactivating a pipeline cancels a run that has not started and records a new one. `DeactivatePipeline` with `cancelActive` true cancels it; with false it executes when due. Deactivating a never-activated pipeline is `InvalidRequestException`; deactivating an inactive one succeeds. A pipeline keeps at most 100 runs (the simulator's bound); the 101st activation is refused until the pipeline is deleted. `startTimestamp` of ActivatePipeline is accepted and ignored: AWS does not use it for on-demand pipelines. Non-empty `parameterValues` are refused.
* QueryObjects takes at most ten selectors: `name` and `@status` with `EQ`, `@componentParent` and `@instanceParent` with `REF_EQ`, each with exactly one value. Others are refused. `limit` defaults to 100. DescribeObjects takes at most 25 ids; an unknown id is refused; `evaluateExpressions` has no effect because definitions hold no expressions.

## Validation

`PutPipelineDefinition` follows its reference: an empty string value or more than 100 objects is returned as a validation error (`errored: true`) and the definition is not saved. Every other problem is also returned with `errored: true` but the definition is saved as the latest version so it can be corrected. A pipeline-level error (for example the object count) has no `id`, because `ValidationError.id` is optional. A field holding both or neither of `stringValue` and `refValue` is a malformed request and answers `InvalidRequestException`. The copy runs under the Default object's `role` field; AWS runs a CopyActivity in a Task Runner or with `resourceRole` on an EC2 resource, which this simulator does not have, so `resourceRole` is refused as an unsupported field.

## Not verified against AWS

The behaviour of AWS is not documented, so these are the simulator's choices: the identifier format (`df-` and 19 characters), the page size of ListPipelines, `GetPipelineDefinition` of a never-activated pipeline, the response to an unknown object id in DescribeObjects, deactivation of a never-activated pipeline, the exact wording of validation messages, the choice that object size and field-count overruns are validation errors, and the `@`-fields of instances and attempts. `@userId` is not returned. These pipelines were not run against AWS.

## Verification

* `go test ./internal/aws/catalog -run TestDataPipeline` (wire shapes, refusals without side effects, limits, restart, Region isolation, authorization, pagination, concurrency) and `go test ./internal/aws -run TestDataPipeline` (the S3 and IAM bridge on the real tables).
* The catalog fixture `test/e2e/catalog_fixtures/datapipeline.json` runs the whole SDK lifecycle, a restart and a second team through `test/e2e/aws_catalog_fixtures.py datapipeline`.
* `node --test tools/console/test/datapipeline.test.mjs` checks the console panel's helpers and its selection rule: while a detail load or a write runs, the table's rows cannot be selected, so a definition is never shown or saved under another pipeline.
* `test/e2e/datapipeline_copy.py` drives a copy through the SDK and the Cloudscape console and checks it after a restart. It needs Playwright and is run by hand; CI does not run it.
* The finite model `formal/DataPipelineCopyRun.tla` checks the activation, due-time, cancellation, write-once and permission rules; it is bounded model checking, not an implementation proof.
