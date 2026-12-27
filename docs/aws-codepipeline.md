# AWS CodePipeline

The simulator serves 15 of the 44 operations of the AWS CodePipeline JSON 1.1 API (target prefix `CodePipeline_20150709`, signing name `codepipeline`): pipeline declarations and their versions, and executions that pass an object of Amazon S3 or a commit of a Git repository from a source action through builds and manual approvals to a deploy action. Issue #139.

## Sources

- The official service model of the pinned botocore 1.41.6 (`codepipeline/2015-07-09`): operations, members, required members, ranges, enumerations, modeled errors and the documentation strings quoted below.
- The AWS service authorization reference, `https://servicereference.us-east-1.amazonaws.com/v1/codepipeline/codepipeline.json`.
- CodePipeline User Guide pages, read on 2026-12-10: "How pipeline executions work", "Stop a pipeline execution in CodePipeline", "Set or change the pipeline execution mode", "Pipeline declaration", "Amazon S3 source action reference", "Amazon S3 deploy action reference", "Add a manual approval action to a stage", "Add a manual approval action to a pipeline in CodePipeline" and "Quotas in AWS CodePipeline".
- CodePipeline API Reference pages, read on 2026-12-10: "Common Error Types", GetPipelineState (sample response), StartPipelineExecution, StopPipelineExecution, PutApprovalResult and UpdatePipeline (error sections).
- CodePipeline User Guide pages, read on 2026-12-27: "[AWS CodeBuild build and test action reference](https://docs.aws.amazon.com/codepipeline/latest/userguide/action-reference-CodeBuild.html)" and "[Variables reference](https://docs.aws.amazon.com/codepipeline/latest/userguide/reference-variables.html)". CodeBuild User Guide, read on the same day: "[Environment variables in build environments](https://docs.aws.amazon.com/codebuild/latest/userguide/build-env-ref-env-vars.html)".
- CodePipeline User Guide pages, read on 2026-12-27: "[CodeStarSourceConnection for Bitbucket Cloud, GitHub, ...](https://docs.aws.amazon.com/codepipeline/latest/userguide/action-reference-CodestarConnectionSource.html)", "[Working with glob patterns in syntax](https://docs.aws.amazon.com/codepipeline/latest/userguide/syntax-glob.html)", "[Configure a stage for automatic retry on failure](https://docs.aws.amazon.com/codepipeline/latest/userguide/stage-retry.html)" and "[Monitoring CodePipeline events](https://docs.aws.amazon.com/codepipeline/latest/userguide/detect-state-changes-cloudwatch-events.html)". Developer Tools console guide, read on the same day: "[Events for notification rules on pipelines](https://docs.aws.amazon.com/dtconsole/latest/userguide/concepts.html)".
- AWS General Reference, "AWS CodePipeline endpoints and quotas".

No other page was read. Where a rule below does not come from one of these, it is marked as a simulator choice or as not verified.

## Operations

| Operation | IAM action and resource | What it does |
| --- | --- | --- |
| [CreatePipeline](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_CreatePipeline.html) | `codepipeline:CreatePipeline` on the pipeline ARN; `iam:PassRole` on `roleArn` and on the `RoleArn` of a CloudFormation action; `codestar-connections:PassConnection` on the `ConnectionArn` of a `CodeStarSourceConnection` action; `codepipeline:TagResource` when tags are sent | Stores the declaration as version 1 |
| [UpdatePipeline](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_UpdatePipeline.html) | `codepipeline:UpdatePipeline`, `iam:PassRole` and `codestar-connections:PassConnection` as above | Replaces the declaration, adds 1 to the version, cancels executions |
| [GetPipeline](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_GetPipeline.html) | `codepipeline:GetPipeline` on the pipeline ARN | Current or earlier version, with `metadata` (`pipelineArn`, `created`, `updated`) |
| [ListPipelines](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_ListPipelines.html) | `codepipeline:ListPipelines` on `*` | Name, version, type, mode and dates |
| [DeletePipeline](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_DeletePipeline.html) | `codepipeline:DeletePipeline` on the pipeline ARN | Removes the pipeline, its versions and its history |
| [StartPipelineExecution](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_StartPipelineExecution.html) | `codepipeline:StartPipelineExecution` on the pipeline ARN | Starts an execution of the current version |
| [StopPipelineExecution](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_StopPipelineExecution.html) | `codepipeline:StopPipelineExecution` on the pipeline ARN | Stop and wait, or stop and abandon |
| [GetPipelineExecution](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_GetPipelineExecution.html) | `codepipeline:GetPipelineExecution` on the pipeline ARN | Status, version, artifact revisions, trigger |
| [ListPipelineExecutions](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_ListPipelineExecutions.html) | `codepipeline:ListPipelineExecutions` on the pipeline ARN | History, newest first |
| [GetPipelineState](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_GetPipelineState.html) | `codepipeline:GetPipelineState` on the pipeline ARN | Latest and inbound execution of each stage, latest run of each action |
| [ListActionExecutions](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_ListActionExecutions.html) | `codepipeline:ListActionExecutions` on the pipeline ARN | Action runs with input, output artifacts and variables |
| [PutApprovalResult](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_PutApprovalResult.html) | `codepipeline:PutApprovalResult` on `<pipeline ARN>/<stage>/<action>` | Approves or rejects an open approval |
| [TagResource](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/codepipeline/latest/APIReference/API_ListTagsForResource.html) | the action of the same name on the pipeline ARN | Pipeline tags |

Each operation name links to its page of the CodePipeline API Reference. Of those pages only GetPipelineState, StartPipelineExecution, StopPipelineExecution, PutApprovalResult and UpdatePipeline were read; members, ranges and errors of the others come from the pinned model. The actions are the ones the service authorization reference lists for each operation. It lists `iam:PassRole` for CreatePipeline and UpdatePipeline with the services `codepipeline.amazonaws.com`, `cloudformation.amazonaws.com` and `codebuild.amazonaws.com`; the simulator checks it on the pipeline role and on the role a CloudFormation action passes to CloudFormation. Which role of a declaration is passed to CodeBuild was not verified, so no check is made for it. Authorization comes before any read: a denied caller gets HTTP 403 `AccessDeniedException` (the status "Common Error Types" gives) whether or not the pipeline exists, and a denied request changes nothing.

The other 29 operations of the model answer HTTP 501 `UnknownOperationException`: AcknowledgeJob, AcknowledgeThirdPartyJob, CreateCustomActionType, DeleteCustomActionType, DeleteWebhook, DeregisterWebhookWithThirdParty, DisableStageTransition, EnableStageTransition, GetActionType, GetJobDetails, GetThirdPartyJobDetails, ListActionTypes, ListDeployActionExecutionTargets, ListRuleExecutions, ListRuleTypes, ListWebhooks, OverrideStageCondition, PollForJobs, PollForThirdPartyJobs, PutActionRevision, PutJobFailureResult, PutJobSuccessResult, PutThirdPartyJobFailureResult, PutThirdPartyJobSuccessResult, PutWebhook, RegisterWebhookWithThirdParty, RetryStageExecution, RollbackStage and UpdateActionType.

## Declarations and versions

CreatePipeline and UpdatePipeline validate the official input shape and then the structure rules of "Pipeline declaration" and "Quotas in AWS CodePipeline":

| Rule | Error (HTTP 400) |
| --- | --- |
| Exactly one of `artifactStore` and `artifactStores` | `InvalidStructureException` |
| 2 to 50 stages | `InvalidStructureException` |
| Source actions only in the first stage, and only source actions there | `InvalidStructureException` |
| Unique stage names, 1 to 50 actions in a stage | `InvalidStageDeclarationException` |
| Unique action names in a stage; action owner `AWS` (a simulator limit: `ThirdParty` and `Custom` actions need OAuth or job workers) | `InvalidActionDeclarationException` |
| A second pipeline of the same name in the Region | `PipelineNameInUseException` |
| More than 1,000 pipelines in a Region (the documented quota) | `LimitExceededException` |

The documented quota of 1,000 actions in a pipeline cannot be reached: a request holds at most 4,096 decoded values (a simulator bound, answered with `ValidationException`), which a declaration exceeds first. Action configuration keys and values follow the model (1 to 50 and 1 to 1,000 characters), `timeoutInMinutes` is 5 to 86,400.

Tags of CreatePipeline and TagResource follow the "Pipeline tag key names" and "Pipeline tag values" rows of the quotas page: Unicode letters, numbers, spaces and `+ - = . _ : / @`, not beginning with `aws:` in any case, not only spaces and not ending with a space, at most 50 per pipeline; each key once in a request; a violation answers `InvalidTagsException`. Lengths follow the model (key 1 to 128, value 0 to 256).

Action configuration keys must not contain characters below U+0020 or the noncharacters U+FFFE and U+FFFF. Values follow the same rule except that they may contain tab, line feed and carriage return, so a multi-line value such as the JSON of CloudFormation `ParameterOverrides` is accepted. The `S3ObjectKey` and `ObjectKey` of an `S3` action must be a key the local S3 store accepts: printable UTF-8 of at most 1,024 bytes. A violation answers `InvalidActionDeclarationException`. These are simulator rules that keep every object an action writes readable and deletable through S3; what AWS answers for such text was not verified. The same text rule applies to the `reason` of StopPipelineExecution and the `summary` of PutApprovalResult (`ValidationException`).

A declaration is stored whatever its action providers are. Storing it contacts no bucket, role or provider.

"A new pipeline always has a version number of 1. This number is incremented when a pipeline is updated." (model, `PipelineDeclaration.version`). UpdatePipeline ignores a `version` sent in the declaration, keeps `created` and sets `updated`. `executionMode` is `SUPERSEDED` when omitted (model: "The default mode is SUPERSEDED"). GetPipeline returns the current version, or an earlier one by number; a number that is not stored answers `PipelineVersionNotFoundException`. The simulator keeps the 100 most recent earlier versions of a pipeline (a simulator bound). The model declares no not-found error for UpdatePipeline, so updating a pipeline that does not exist answers `ValidationException`; what AWS answers was not verified. DeletePipeline keeps the behaviour it had before this change.

## What an execution runs

StartPipelineExecution runs the current declaration only if every part of it has a local effect. Otherwise it answers `ValidationException` with the reason and records nothing. A runnable declaration has:

- `executionMode` `SUPERSEDED` or `QUEUED`. `PARALLEL` is not simulated.
- One `artifactStore` of type `S3` without `encryptionKey`. `artifactStores` is not simulated.
- No `variables`, stage `blockers`, `beforeEntry` or `onSuccess`.
- `onFailure` only for an [automatic retry](#automatic-retry), and `triggers` only as
  [Sources with a connection](#sources-with-a-connection) describes.
- Only these actions, owner `AWS`, version `1`, without `roleArn`, `commands`, `outputVariables`, `environmentVariables`, output artifact `files` or a `region` other than the pipeline's.

| Action | Configuration | Artifacts |
| --- | --- | --- |
| Source / `S3` | `S3Bucket`, `S3ObjectKey` (required), `PollForSourceChanges` must be `false`, `AllowOverrideForS3ObjectKey` `true` or `false` | 0 in, 1 out |
| Source / `CodeStarSourceConnection` | `ConnectionArn`, `FullRepositoryId`, `BranchName` (required), `OutputArtifactFormat` `CODE_ZIP` or `CODEBUILD_CLONE_REF`, `DetectChanges` `true` or `false` | 0 in, 1 out |
| Build / `CodeBuild`, Test / `CodeBuild` | `ProjectName` (required), `EnvironmentVariables`, `BuildspecOverride` (text or a path in the source), `PrimarySource` (the input artifact), `BatchEnabled` and `CombineArtifacts` only `false` | 1 in, 0 or 1 out |
| Deploy / `S3` | `BucketName`, `ObjectKey` (required), `Extract` must be `false` | 1 in, 0 out |
| Approval / `Manual` | optional `CustomData`, `ExternalEntityLink`; optional `timeoutInMinutes` on the action | 0 in, 0 out |

- No namespace is declared twice, and none is `codepipeline` or `variables`.
- Every `#{namespace.key}` in a configuration is `#{codepipeline.PipelineExecutionId}` or belongs to an action in an earlier stage or an earlier `runOrder` of the same stage.
- Every input artifact is the output of an action in an earlier stage or an earlier `runOrder` of the same stage, and no output artifact name is declared twice.

"Amazon S3 source action reference" says that an omitted `PollForSourceChanges` means polling. The simulator does not poll S3 and does not start a pipeline for a new object, so it asks for the explicit `false`. A pipeline with an S3 source starts only with StartPipelineExecution. The trigger of such a start is reported as `StartPipelineExecution` with the caller as `arn:aws:iam::<account>:user/<simulator identity>` (the ARN form is a simulator choice). Its `variables` and non-empty `sourceRevisions` are refused with `ValidationException`. A repeated `clientRequestToken` for the same pipeline returns the execution it started, for as long as that execution is in the history (a simulator reading of "used to identify a unique execution request").

## Sources with a connection

A source action can read a repository on GitHub through a connection of AWS
CodeConnections. Name the connection at the start of the simulator:

```sh
--code-connection example=https://github.com,/run/secrets/github-token
```

This takes the place of the handshake in a browser. Every connection to `GitHub` with
the name `example` is then `AVAILABLE`. All others stay `PENDING`, and an action that
uses one fails with `ConfigurationError`. The simulator reads the repositories below
the address with the `git` command. The file holds an access token. Leave it out for a
public repository. An `http` address is accepted for a loopback address only.

- The pipeline role needs `codeconnections:UseConnection` or
  `codestar-connections:UseConnection` on the connection, and `s3:PutObject` on the
  artifact. An ARN with the earlier name `codestar-connections` needs the action with
  the earlier name.
- `CODE_ZIP` stores the files of the commit as a ZIP. `CODEBUILD_CLONE_REF` stores a
  reference. A build then gets a full clone, for which its own service role needs
  `UseConnection`. AWS does not document the content of the reference.
- The output variables are `AuthorDate`, `BranchName`, `CommitId`, `CommitMessage`,
  `ConnectionArn` and `FullRepositoryName`. The commit is the `revisionId` of the
  artifact.

A pipeline with such a source starts by itself:

| Start | `triggerType` |
| --- | --- |
| When it is created | `CreatePipeline` |
| When its branch gets another commit, unless `DetectChanges` is `false` | `WebhookV2` |
| When a branch or tag that a `push` filter of `triggers` selects changes | `WebhookV2` |

GitHub cannot send a webhook to a simulator on a private address. The simulator
compares the branches and tags every 10 seconds instead, so several commits in that
time start one execution, with the newest. It cannot see a commit message such as
`[skip ci]` of a commit in between. Filters accept `*`, `**`, `?` and `{a,b}`, and need the pipeline type `V2`.
Triggers for pull requests and with `filePaths` are refused at the start.

## Automatic retry

A stage with `onFailure` and the result `RETRY` runs again once after a failure.
`retryMode` `FAILED_ACTIONS` repeats the actions that did not succeed, and `ALL_ACTIONS`
repeats the whole stage. ListActionExecutions lists both attempts. GetPipelineState
reports the retry in `retryStageMetadata`. A second failure ends the execution. Other
results, conditions and the operation RetryStageExecution are not simulated.

## Events and notifications

If CodePipeline belongs to Tenka and EventBridge to the AWS Emulator, each change of
an execution, stage or action becomes an event with the source `aws.codepipeline`. The
emulator accepts no event of an AWS service from outside. So Tenka asks it which rules
of the default bus match, and calls their targets.

- Targets are Lambda functions and SNS topics whose resource policy lets the rule in.
  A target can have `Input`, but not `InputPath` or `InputTransformer`. The log names
  every target that got no event.
- A stack can have an `AWS::CodeStarNotifications::NotificationRule` for a pipeline of
  the same Region, with SNS topics as targets. The API of AWS CodeStar Notifications
  is not served.
- An event is sent after the change is stored. If the emulator does not answer, Tenka
  tries again for 24 hours. A target that fails gets no second attempt.

## Pipelines in a stack

A stack of the AWS Emulator can create, change and delete an
`AWS::CodePipeline::Pipeline`. See [Fill gaps in emulator
stacks](aws-service-routing.md#fill-gaps-in-emulator-stacks).

## Builds

A build runs [in a container](aws-codebuild.md#optional-container-builds), so the
simulator needs `--build-engine`. The projects, the roles and the objects can then
be in the AWS Emulator. Next to it, the [default
policy](aws-service-routing.md#name-the-owners-in-a-policy-file) gives CodePipeline
to Tenka. With your own routes, add `--aws-route codepipeline=tenka`.

1. The pipeline role needs `codebuild:StartBuild` and `codebuild:BatchGetBuilds` on
   the project.
2. The input artifact becomes the source of the build, whatever source the project
   has. The service role of the project reads it, so it needs `s3:GetObject` on the
   artifact bucket.
3. The action stays `InProgress`, and its stage locked, until the build ends. The
   execution then moves on without another request.
4. The files that the buildspec names in `artifacts` become the output artifact, one
   ZIP. The service role of the project writes it with `s3:PutObject`. Without an
   output artifact in the action, nothing is stored.
5. The exported variables of the build become the output variables of the action.
   With a `namespace`, later actions can use them.

The build reports the pipeline as its `initiator`, also in `CODEBUILD_INITIATOR`. If
its input artifact comes from a source action, `resolvedSourceVersion` and
`CODEBUILD_RESOLVED_SOURCE_VERSION` name the revision. A project whose source or
artifacts have the type `CODEPIPELINE` runs only from a pipeline.

ListActionExecutions and GetPipelineState name the build in `externalExecutionId`. A
build that does not succeed fails the action with `JobFailed` and its first failed
phase. StopPipelineExecution never stops a build: it waits for it or, with `abandon`,
leaves it running.

A variable that its action did not produce fails the action that uses it with
`ConfigurationError`. AWS does not document this case. The text of a variable is
inserted as it is, so a quotation mark in it can break the JSON of
`EnvironmentVariables`, which fails the action too.

## Actions and artifacts

Actions run as the pipeline role. The role must exist in the selected IAM store with a trust policy for `codepipeline.amazonaws.com`. For a role of the AWS Emulator, conditions on `aws:SourceArn` (the pipeline), `aws:SourceAccount` and `aws:SecureTransport` are evaluated, and any other condition does not hold. Its policy is evaluated for each step:

| Action | Step | Evaluated on the role's policy |
| --- | --- | --- |
| S3 source | the source bucket must have versioning enabled | `s3:GetBucketVersioning` on the bucket |
| | read the current version of `S3ObjectKey` | `s3:GetObject`, `s3:GetObjectVersion` on the object |
| | write it to the artifact bucket as `<pipeline>/<artifact>/<random>` (the pipeline name cut to 20 characters, the artifact name to 10) | `s3:PutObject` on the artifact key |
| Connection source | use the connection | `codeconnections:UseConnection` or `codestar-connections:UseConnection` on the connection |
| | write the artifact | `s3:PutObject` on the artifact key |
| CodeBuild | start the build and follow it | `codebuild:StartBuild`, `codebuild:BatchGetBuilds` on the project |
| S3 deploy | read the stored artifact from the artifact bucket | `s3:GetObject` on the artifact key |
| | write it to `BucketName`/`ObjectKey`, byte for byte | `s3:PutObject` on the destination key |

The permission set is the part of the service role policies in the two action reference pages that these steps use; the other actions listed there are not evaluated. Buckets belong to the pipeline's Region; a bucket of another Region counts as missing. The artifact key layout follows the sample key `MyFirstPipeline/MyApp/QI8RTZY.zip` of the GetPipelineState page; its exact form is a simulator choice.

The source action reports the artifact with its `s3location`, the output variables `BucketName`, `ObjectKey`, `VersionId` and `ETag` named by the source action reference, and the execution's `artifactRevisions` (`revisionId` is the S3 version ID, `revisionChangeIdentifier` the ETag, `created` the object's modification time) and `sourceRevisions`.

An action that cannot do its step fails, and with it the stage and the execution. `errorDetails.code` is one of the model's `FailureType` values, chosen by the simulator, and the messages are the simulator's:

| Code | When |
| --- | --- |
| `PermissionError` | The role is missing, does not trust CodePipeline, or its policy does not allow the step |
| `ConfigurationError` | StartBuild refuses the build, a variable has no value, a bucket does not exist in the Region, the source bucket is not versioned, the source object does not exist, or the store refuses the object key |
| `JobFailed` | The local S3 store refused the object (size or quota), the stored artifact was removed, an approval was rejected or timed out, or a build did not succeed |

A refused object write leaves the destination object as it was. An infrastructure failure rolls the whole request back. An object that an action already wrote to a bucket of the AWS Emulator stays there.

## Execution flow

All actions of the lowest pending `runOrder` of a stage start together; the next `runOrder` starts when all of them succeeded. S3 actions complete inside the request that starts them, so an execution is `InProgress` across requests only while a manual approval is open, while a repository is read, while a build runs or while it waits in front of a stage.

Following "How pipeline executions work": a stage holds one execution at a time; it stays locked while an approval is open and is released when the stage succeeds, fails or the execution is stopped. In `SUPERSEDED` mode a more recent execution that reaches the same waiting point replaces the one waiting there, which becomes `Superseded`. In `QUEUED` mode waiting executions enter in start order and none is superseded; "Quotas in AWS CodePipeline" gives 50 concurrent executions per pipeline in this mode, so a start while 50 are unfinished answers `ConcurrentPipelineExecutionsLimitExceededException`.

A manual approval gets a token and a deadline. "If no response is submitted within seven days, the action is marked as 'Failed'"; `timeoutInMinutes` (5 to 86,400) replaces the seven days. No background worker watches approvals: the deadline is compared with the engine clock by the next request for that pipeline, read or write, after it has been authorized. That request fails the approval at its deadline, releases the stage and lets a waiting execution enter, in the same transaction.

PutApprovalResult with `Approved` lets the stage continue; `Rejected` fails the action like any failed action. The token of GetPipelineState is required:

| Condition | Error (HTTP 400) |
| --- | --- |
| The token is not the token of an approval of this action | `InvalidApprovalTokenException` |
| The approval was already approved or rejected | `ApprovalAlreadyCompletedException` |
| The approval timed out or was abandoned | `InvalidApprovalTokenException` (a simulator choice: the model says of this error "The approval request already received a response or has expired"; an abandoned approval is not mentioned) |
| No matching token and the stage or action is not in the current declaration | `StageNotFoundException`, `ActionNotFoundException` |

StopPipelineExecution follows "Stop a pipeline execution in CodePipeline". Without `abandon`, an execution with an open approval becomes `Stopping` and is `Stopped` when the approval completes; nothing later starts. With `abandon`, open approvals become `Abandoned` and the execution is `Stopped` at once. A waiting execution is `Stopped` at once. A second stop-and-wait answers `DuplicatedStopRequestException`; an abandon while `Stopping` is accepted. An execution that is finished, or an ID the pipeline does not have, answers `PipelineExecutionNotStoppableException` (the model declares no not-found error for an execution here; what AWS answers for an unknown ID was not verified).

UpdatePipeline cancels executions: "Cancelled: The pipeline's definition was updated before the pipeline execution could be completed" (model). Following the table of "Set or change the pipeline execution mode", waiting executions are `Cancelled` at once and an execution inside a stage after its open approval completes; until then it is reported `InProgress` and keeps its stage (the status in between is a simulator reading).

## Reads

- GetPipelineState lists the stages of the current declaration. Every stage but the first has `inboundTransitionState.enabled` true, as in the sample response of the API reference; no bound operation disables a transition. `latestExecution` is the most recent execution that entered a stage of that name. A waiting execution is `inboundExecution` in `SUPERSEDED` mode and `inboundExecutions` in `QUEUED` mode (which member AWS fills in each mode was not verified). An open approval shows its `token`.
- ListPipelineExecutions and ListActionExecutions return newest first (the order is a simulator choice), 100 to a page by default as the model states, at most 100, with a `nextToken` bound to the operation, Region, pipeline and filter; any other token answers `InvalidNextTokenException`. `filter.succeededInStage` selects executions of the current version whose stage succeeded. `filter.pipelineExecutionId` selects one execution, `PipelineExecutionNotFoundException` if it is not in the history. `filter.latestInPipelineExecution` is refused with `ValidationException`.
- "Pipeline history is limited to the most recent 12 months, based on pipeline execution start times" (model). A finished execution and its action executions leave every read 12 calendar months after its start. The simulator also keeps at most 1,000 finished executions per pipeline, dropping the oldest (a simulator bound).
- Never returned: `currentRevision`, `entityUrl`, `revisionUrl`, `revisionSummary`, `externalExecutionUrl`, `percentComplete`, `logStreamARN`, `statusSummary`, `variables`, `rollbackMetadata` and `pollingDisabledAt`.

## State

Pipelines, versions, executions, stage entries and action executions are rows of the team's SQLite database, isolated by Region, and survive a restart. Start-up writes nothing. A pipeline stored by an earlier release (a declaration at version 1) loads unchanged; if it is not runnable, StartPipelineExecution says why. Deleting a pipeline deletes its versions and history; artifacts stay in the artifact bucket.

## Console

The pipeline detail page of the AWS service catalog adds **Run this pipeline** (start, with the result or the refusal), **Stage and action state** from GetPipelineState with Approve and Reject for open approvals, and **Execution history** from ListPipelineExecutions, ten to a page with Previous and Next, with stop buttons. The panel does not create or update declarations beyond the generic catalog form, and does not list action executions.

## Evidence

- Go tests: `internal/aws/catalog/codepipeline*_test.go` (wire shapes, refusals without side effects, limits, restart, Region isolation, IAM, pagination, storage faults, concurrency, rows of the earlier release) `internal/aws/codepipeline_objects_test.go` (the native S3 and IAM stores) and `internal/aws/codepipeline_delegated_test.go` (the objects of an AWS Emulator).
- boto3: `test/e2e/catalog_fixtures/codepipeline.json` runs in `test/e2e/aws_catalog_fixtures.py`. `test/e2e/codepipeline_release.py` is run by hand; no CI step runs it.
- `formal/CodePipelineExecutions.tla` is a finite model of the stage lock, superseding, queue order, stop, cancel and approval timeouts. It has no automatic retry. A build holds its stage as an approval does, without a timeout of its own. It is not a proof of the Go code.
