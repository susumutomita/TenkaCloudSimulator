# Amazon Augmented AI

The simulator serves the human loop lifecycle of the pinned Amazon Augmented AI Runtime model (botocore 1.41.6, `sagemaker-a2i-runtime`, REST-JSON, signing name `sagemaker`) against the team's SQLite database, on top of the SageMaker human task UIs and flow definitions that the catalog already stores. It has no worker portal, no work team and no human reviewer. A loop stays `InProgress` until the team operator completes it with synthetic reviewer answers through a simulator control that is not an AWS API. Completion writes the documented `output.json` to the flow definition's S3 output path in the local S3 store.

Scope: issue #161 asks for "human task UIs, flow definitions and human loops; start/inspect/stop with explicit synthetic reviewer completion". All of that is served, with the limits below.

The SageMaker developer guide pages read for this work mark Amazon Augmented AI as "no longer open to new customers". The simulator serves it for existing exercises and does not model that restriction.

## Sources

Read on 2026-12-11:

- The pinned botocore 1.41.6 `sagemaker-a2i-runtime` model: operations, members, patterns, lengths, enumerations, errors and their documentation strings.
- The API reference pages [StartHumanLoop](https://docs.aws.amazon.com/augmented-ai/2019-11-07/APIReference/API_StartHumanLoop.html), [StopHumanLoop](https://docs.aws.amazon.com/augmented-ai/2019-11-07/APIReference/API_StopHumanLoop.html), [DeleteHumanLoop](https://docs.aws.amazon.com/augmented-ai/2019-11-07/APIReference/API_DeleteHumanLoop.html), [DescribeHumanLoop](https://docs.aws.amazon.com/augmented-ai/2019-11-07/APIReference/API_DescribeHumanLoop.html), [ListHumanLoops](https://docs.aws.amazon.com/augmented-ai/2019-11-07/APIReference/API_ListHumanLoops.html) and [Common Errors](https://docs.aws.amazon.com/augmented-ai/2019-11-07/APIReference/CommonErrors.html).
- The SageMaker developer guide pages [Start a human loop](https://docs.aws.amazon.com/sagemaker/latest/dg/a2i-start-human-loop.html), [Monitor and manage your human loop](https://docs.aws.amazon.com/sagemaker/latest/dg/a2i-monitor-humanloop-results.html) and [Output data](https://docs.aws.amazon.com/sagemaker/latest/dg/a2i-output-data.html).
- The [Amazon A2I endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/a2i.html) of the AWS General Reference.
- The service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/sagemaker/sagemaker.json`. Its operation-to-action map and the `human-loop` and `flow-definition` ARN formats were read verbatim. The resource each action lists was read from a summary of the file, not verbatim; it is stated under Authorization below.

Every page loaded. No separate A2I limits page exists; the quotas are on the General Reference page.

## Operations

| Operation | Behaviour |
| --- | --- |
| StartHumanLoop | Validate, authorize on the flow definition ARN, then in one transaction check the flow definition, the name and the quota, and store the loop as `InProgress`. Returns `HumanLoopArn`. |
| DescribeHumanLoop | Return the loop's name, ARN, flow definition ARN, status, `CreationTime` and, once completed, `HumanLoopOutput.OutputS3Uri`. |
| ListHumanLoops | Page through the Region's loops of one flow definition. Summaries carry name, status, `CreationTime` and the flow definition ARN. |
| StopHumanLoop | `InProgress` becomes `Stopped` at once. |
| DeleteHumanLoop | Remove a `Completed` or `Stopped` loop. |

The SageMaker operations `CreateHumanTaskUi`, `DescribeHumanTaskUi`, `ListHumanTaskUis`, `DeleteHumanTaskUi`, `CreateFlowDefinition`, `DescribeFlowDefinition`, `ListFlowDefinitions` and `DeleteFlowDefinition` are served by the SageMaker catalog service as stored metadata. With this change `CreateFlowDefinition` also checks `iam:PassRole` on `RoleArn`, and both create operations check `sagemaker:AddTags` when tags are sent, as the service authorization reference lists.

## Start

- The flow definition must be a SageMaker flow definition of the request Region and account. A missing one, or an ARN of another Region or account, is `ValidationException`, the error `StartHumanLoop` models for an invalid request.
- Only custom task types are served. A flow definition with `HumanLoopRequestSource` (an Amazon Textract or Amazon Rekognition built-in task type) is refused with `ValidationException`. The start guide says that for built-in types "the corresponding AWS service creates and starts a human loop on your behalf". The simulator has no AI service response to evaluate activation conditions against, so it does not start such loops. The guide does not say that `StartHumanLoop` is forbidden for a built-in flow definition; the refusal is the simulator's.
- `OutputConfig.S3OutputPath` must be an `s3://` URI with a valid bucket name, and `OutputConfig.KmsKeyId` must be absent: the simulator cannot apply a KMS key to the output and does not pretend to.
- `HumanLoopInput.InputContent` must be one complete JSON value of at most 3145728 characters, as the model documents. Trailing text after the value is refused.
- `DataAttributes.ContentClassifiers` is validated against the model enumeration and stored. The guides do not say when it is required, so it is not required.
- Repeating a start with the same name, flow definition, input and data attributes while the loop is `InProgress` returns the same `HumanLoopArn` and changes nothing. Any other reuse of a name that exists in the Region is `ConflictException` (HTTP 409). The API reference describes the conflict as a loop with "same name as another active human loop but has different input data"; that the same input is answered with the same ARN is the simulator's choice.
- The quota page allows 5,000 in-flight loops per flow definition for a private or vendor work team and 1,000 for the Mechanical Turk work team ("in-flight" is `InProgress` or `Stopping`). A start beyond the limit is `ServiceQuotaExceededException` (HTTP 402). The public workforce is recognised by `:workteam/public-crowd/` in `WorkteamArn`.

## Synthetic reviewer completion

The operator control `POST /_simulator/v1/a2i/human-loops` completes one loop. It is not an AWS API. Only the team operator acting as the administrator may call it; a participant token, or an operator who selected a participant identity, gets 403, and a console session cannot reach it.

```json
{"region": "us-east-1", "humanLoopName": "review-1",
 "answers": [{"workerId": "reviewer-1", "answerContent": {"label": "approve"}}]}
```

- Exactly the flow definition's `TaskCount` answers are required (otherwise 400). Each `answerContent` is a JSON object of at most 1 MiB. `workerId` is at most 256 characters without control characters; it defaults to `synthetic-reviewer-<n>`.
- The loop must be `InProgress` and its flow definition must still exist and be valid (otherwise 409). An unknown loop is 404, an unserved Region 400. The body is at most 4 MiB, strict JSON with no unknown fields, and no query is accepted.
- The output is written to `<S3OutputPath>/<flow definition name>/<YYYY>/<MM>/<DD>/<hh>/<mm>/<ss>/<human loop name>/output.json`, using the loop's creation time in UTC, as the output data guide documents. A key over 1024 bytes is refused with 409.
- `output.json` holds `flowDefinitionArn`, `humanAnswers` (each with `answerContent`, `submissionTime` and `workerId`), `humanLoopName` and `inputContent`. `workerMetadata` is omitted because there is no identity provider, and `acceptanceTime` and `timeSpentInSeconds` are omitted because no worker took the task.
- The object is written with the permissions of the flow definition's `RoleArn`. The role must be a local IAM role of the account, must trust `sagemaker.amazonaws.com`, and its identity policies must allow `s3:PutObject` on the key. The bucket must exist in the Region, and the object must fit the local S3 store's limits. Any refusal is 409 with the reason; nothing is written and the loop stays `InProgress`.
- The write and the status change to `Completed` commit in one transaction. The response is `{"HumanLoopName", "HumanLoopArn", "HumanLoopStatus": "Completed", "OutputS3Uri"}`.

The SDK script `test/e2e/a2i_human_loops.py` drives the whole flow against the built binary: IAM role and policy, S3 bucket, task UI and flow definition, start, idempotent start, conflict, completion through the control, reading the output from S3, restart, stop and delete.

## Stop, delete and status

- `StopHumanLoop` moves an `InProgress` loop to `Stopped` at once. `Stopping` never occurs, because no worker holds the task. Stopping a `Stopped` loop succeeds and changes nothing. Stopping a `Completed` loop is `ValidationException`. The API pages state no status rule for stopping; both answers are the simulator's choice.
- `DeleteHumanLoop` removes a `Completed` or `Stopped` loop. The monitor guide allows deleting a loop "for which the status equals Failed, Completed, or Stopped". An `InProgress` loop is `ValidationException`. A deleted loop is `ResourceNotFoundException` (HTTP 404) for every operation, and its name can be used again. Its `output.json` stays in S3.
- A loop never expires. `TaskAvailabilityLifetimeInSeconds` and `TaskTimeLimitInSeconds` are stored with the flow definition but not applied, so `Failed`, `FailureCode` and `FailureReason` never occur.
- No retention rule for stopped or completed loops is documented. Loops are kept until deleted.

## Lists

- `FlowDefinitionArn` is required. A loop is listed under the flow definition ARN it was started with, whether or not the flow definition still exists. An ARN of another Region or account lists nothing.
- `CreationTimeAfter` is inclusive and `CreationTimeBefore` exclusive (the references do not say; the simulator's choice). Loops are in creation order: `SortOrder` `Ascending` by default (the simulator's choice), `Descending` reverses it.
- `MaxResults` is 1 to 100, as the model allows; 100 when omitted (the simulator's choice).
- `NextToken` is opaque and bound to the Region and the other parameters. Any other token is `ValidationException`.

## Authorization

Every operation is authorized before any lookup, so a denied caller learns nothing about whether a loop exists. A denial is `AccessDeniedException` with HTTP 403, as the Common Errors page lists.

| Operation | Action | Resource |
| --- | --- | --- |
| StartHumanLoop | `sagemaker:StartHumanLoop` | `arn:aws:sagemaker:<region>:<account>:flow-definition/<name>` |
| DescribeHumanLoop | `sagemaker:DescribeHumanLoop` | `arn:aws:sagemaker:<region>:<account>:human-loop/<name>` |
| StopHumanLoop | `sagemaker:StopHumanLoop` | `arn:aws:sagemaker:<region>:<account>:human-loop/<name>` |
| DeleteHumanLoop | `sagemaker:DeleteHumanLoop` | `arn:aws:sagemaker:<region>:<account>:human-loop/<name>` |
| ListHumanLoops | `sagemaker:ListHumanLoops` | `*` |

The reference lists no dependent actions for these operations. The SageMaker side adds `iam:PassRole` on `RoleArn` for `CreateFlowDefinition`, and `sagemaker:AddTags` for `CreateFlowDefinition` and `CreateHumanTaskUi` when tags are sent.

## Errors

| Error | HTTP | When |
| --- | --- | --- |
| ValidationException | 400 | Invalid input; missing, foreign, built-in or KMS-encrypted flow definition; stop of a completed loop; delete of an in-progress loop; foreign `NextToken`. |
| AccessDeniedException | 403 | Denied by IAM. |
| ResourceNotFoundException | 404 | Describe, stop or delete of an unknown loop. |
| ConflictException | 409 | Start with a name that exists in the Region with other parameters or another status. |
| ServiceQuotaExceededException | 402 | In-flight quota of the flow definition reached. |
| InternalServerException | 500 | A stored flow definition the simulator cannot read. |

`ThrottlingException` is never returned.

## State and isolation

Loops are stored in the table `aws_a2i_human_loops` with a unique name per Region. They survive a restart and are isolated by Region. Times are evaluated when read; there is no background worker.

## Console

The catalog page for Amazon Augmented AI Runtime lists the Region's flow definitions (following `NextToken`, at most 20 pages), the selected flow definition's loops with Previous and Next paging, a start form, and the selected loop's details with Stop and Delete. A new selection aborts the earlier request and drops its answer. Completion is not offered in the console: only the operator control completes a loop.

## Formal model

`formal/A2IHumanLoops.tla` is a bounded TLA+ model: two loop names in one Region, each started at most twice; a second Region with one fixed loop that is only read; two inputs; one flow definition that can be deleted; a quota of one; and a task count of two. It checks these properties:

- Refused starts and completions change nothing.
- A replayed start changes nothing.
- A loop is stored only after authorization and with its flow definition present.
- Output exists exactly for completed loops, written only from `InProgress` with the task count of answers.
- The stop and delete rules hold.
- The quota holds.
- Reads are Region-scoped.

Each property is broken by a registered mutant. It is not a proof of the implementation.

## Not served

- Built-in task types (Textract `AnalyzeDocument`, Rekognition `DetectModerationLabels` with `HumanLoopConfig`) and activation conditions.
- Worker portals, work teams, the Mechanical Turk and vendor workforces, worker task templates rendered for a worker, task expiry, and `Failed` loops.
- KMS encryption of the output, Amazon EventBridge status events, and CloudWatch metrics.
- The 100 flow definition and 100 task UI quotas are not enforced on the SageMaker side.
