# AWS Fault Injection Service

The simulator stores experiment templates, starts and stops experiments from them, and applies one real local fault: throttling of local Amazon Kinesis data streams. State lives in the team's SQLite database, survives a restart and is separate per Region. Nothing runs in the background: every read derives the experiment and action states from the schedule stored by StartExperiment and the simulator clock.

Sources: the pinned botocore 1.41.6 model `fis` (API version 2020-12-01), the [service authorization reference for AWS FIS](https://servicereference.us-east-1.amazonaws.com/v1/fis/fis.json) and the user guide and API reference pages linked below, read on 2026-12-10. The model still names the service "AWS Fault Injection Simulator"; AWS documents it today as AWS Fault Injection Service. The [endpoints page](https://docs.aws.amazon.com/general/latest/gr/fis.html) lists all four simulator Regions (us-east-1, us-west-2, ap-northeast-1, eu-west-1). No end-of-support notice was found on the pages read.

## Operations

| Operation | IAM action and resources | Local behavior |
| --- | --- | --- |
| [CreateExperimentTemplate](https://docs.aws.amazon.com/fis/latest/APIReference/API_CreateExperimentTemplate.html), GetExperimentTemplate, ListExperimentTemplates, [UpdateExperimentTemplate](https://docs.aws.amazon.com/fis/latest/APIReference/API_UpdateExperimentTemplate.html), DeleteExperimentTemplate | `fis:<Operation>` on `experiment-template/<id>`; create and update also on `action/<actionId>` of every action in the request, and `iam:PassRole` on the role; create with tags also `fis:TagResource`; list on `*` | Stored metadata. Action identifiers, targets and alarm ARNs are not checked against AWS. Multi-account targeting is refused. |
| [StartExperiment](https://docs.aws.amazon.com/fis/latest/APIReference/API_StartExperiment.html) | `fis:StartExperiment` on `experiment-template/<id>` and on `experiment/<id>`; with tags also `fis:TagResource` on `experiment/<id>` | Checks that the simulator can run the template, resolves the targets, stores the schedule and the fault windows in one transaction. `clientToken` is required. |
| [StopExperiment](https://docs.aws.amazon.com/fis/latest/APIReference/API_StopExperiment.html) | `fis:StopExperiment` on `experiment/<id>` | A running experiment becomes `stopped` at once and its fault ends in the same transaction. |
| [GetExperiment](https://docs.aws.amazon.com/fis/latest/APIReference/API_GetExperiment.html), [ListExperiments](https://docs.aws.amazon.com/fis/latest/APIReference/API_ListExperiments.html) | `fis:GetExperiment` on `experiment/<id>`; `fis:ListExperiments` on `*` | State as of the simulator clock. `experimentTemplateId` filters the list. |
| [ListExperimentResolvedTargets](https://docs.aws.amazon.com/fis/latest/APIReference/API_ListExperimentResolvedTargets.html) | `fis:ListExperimentResolvedTargets` on `experiment/<id>` | One entry per target name and resolved stream; `targetName` filters. |
| TagResource, UntagResource, ListTagsForResource | `fis:<Operation>` on the template or experiment ARN | Tags of templates and experiments. |

The service authorization reference lists dependent actions for three operations, and each is checked: CreateExperimentTemplate needs `iam:PassRole` on its `roleArn` and, when it carries tags, `fis:TagResource` on the new template; UpdateExperimentTemplate needs `iam:PassRole` on the `roleArn` it names (an update without `roleArn` passes no role); StartExperiment with tags needs `fis:TagResource` on the new experiment. A denied request answers `AccessDeniedException` with HTTP 403 (the status on the API reference's Common Error Types page) before anything about the resource is disclosed.

Every other operation of the model answers HTTP 501 `UnknownOperationException`: GetAction, ListActions, GetTargetResourceType, ListTargetResourceTypes, GetSafetyLever, UpdateSafetyLeverState, and the seven target account configuration operations (CreateTargetAccountConfiguration, GetTargetAccountConfiguration, UpdateTargetAccountConfiguration, DeleteTargetAccountConfiguration, ListTargetAccountConfigurations, GetExperimentTargetAccountConfiguration, ListExperimentTargetAccountConfigurations).

## What an experiment can run

StartExperiment answers `ValidationException` and stores nothing unless every part of the template is one of the following. Templates are stored without these checks (as before), so the rules apply when an experiment starts, including to templates stored by an earlier release.

| Part | Supported | Source |
| --- | --- | --- |
| Action `aws:fis:wait` | Parameter `duration` only, no target | [Actions reference](https://docs.aws.amazon.com/fis/latest/userguide/fis-actions-reference.html) |
| Action `aws:kinesis:stream-provisioned-throughput-exception` | Parameters `duration` and `percentage`; one target under the key `KinesisStreams`. `percentage` must be a whole number from 1 to 100 and the simulator accepts only `100`, because it does not sample requests | Actions reference; target key from [Actions](https://docs.aws.amazon.com/fis/latest/userguide/action-sequence.html) |
| `duration` | `PT` followed by whole hours, minutes and seconds (`PT1M`, `PT90S`, `PT1H30M`), from one minute to 12 hours. Other ISO 8601 forms are refused; whether AWS accepts them was not verified | Actions reference |
| Targets | Resource type `aws:kinesis:stream`, one to five `resourceArns`, selection mode `ALL`. `resourceTags`, `filters`, `parameters`, `COUNT(n)` and `PERCENT(n)` are refused | [Targets](https://docs.aws.amazon.com/fis/latest/userguide/targets.html) |
| Stop conditions | Source `none` only. CloudWatch alarms are not evaluated | [Stop conditions](https://docs.aws.amazon.com/fis/latest/userguide/stop-conditions.html) |
| Logging and reports | Templates with `logConfiguration` or `experimentReportConfiguration` are refused | |
| `startAfter` | Names of other actions of the template, without a cycle. An action starts when all of them have ended, otherwise with the experiment | Actions |
| `experimentOptions.actionsMode` | `run-all` (default) or `skip-all` | [Experiment options](https://docs.aws.amazon.com/fis/latest/userguide/experiment-options.html) |

## The fault

While an `aws:kinesis:stream-provisioned-throughput-exception` action is running, GetRecords, GetShardIterator, PutRecord and PutRecords on each resolved stream answer `ProvisionedThroughputExceededException` (HTTP 400); these are the four operations the actions reference names. The whole PutRecords request fails. Other Kinesis operations, other streams and other Regions are unaffected. The fault ends when the action's duration has passed on the simulator clock or when StopExperiment is called, whichever comes first, and leaves no trace on the stream: records written before stay readable. A stream that is deleted and created again under the same name is a new stream and is no longer affected.

The experiment role (`roleArn`) is stored and never assumed. Its existence, its trust policy and the `kinesis:InjectApiError` permission that AWS requires of it are not evaluated: who may inject the fault is decided only by `fis:StartExperiment` on the template and experiment.

## States

The state descriptions are those of [View your experiments](https://docs.aws.amazon.com/fis/latest/userguide/view-experiment-progress.html).

| Reported | When |
| --- | --- |
| Experiment `running` | From StartExperiment until the last action ends |
| Experiment `completed` | All actions ended, or `skip-all` (at once) |
| Experiment `stopped` | After StopExperiment |
| Experiment `failed`, error code `InvalidTarget`, location `Target <name>` | A target ARN is not a Kinesis data stream of this account and Region. The experiment ends when it starts and injects nothing. This happens in both empty target resolution modes, because targets identified by ARN "cannot be skipped" (Experiment options). The error code is from [Troubleshooting](https://docs.aws.amazon.com/fis/latest/userguide/troubleshooting.html) |
| Action `pending`, `running`, `completed` | By the clock, from the stored schedule. The actions of a failed experiment stay `pending` (simulator choice) |
| Action `stopped`, `cancelled` | StopExperiment: an action that was running is `stopped`; one that had not started is `cancelled` |
| Action `skipped` | `skip-all` |

Never reported: experiment `pending`, `initiating`, `stopping`, `cancelled`; action `initiating`, `stopping`, `failed`. Targets are resolved and a stop takes effect inside the request, and safety levers are not implemented. StartExperiment therefore returns `running` where AWS returns `initiating`. Reason strings other than "Experiment is running.", "Experiment completed.", "Initial state" and "Action was completed." (from the AWS CLI examples) are the simulator's wording; AWS says reasons are not for automation.

StopExperiment on an experiment that is not running answers `ValidationException`. What AWS answers was not verified.

ListExperimentResolvedTargets returns `targetInformation` `{"arn": "<stream ARN>"}`. The key is taken from the `aws:ec2:instance` log record on the [Experiment logging](https://docs.aws.amazon.com/fis/latest/userguide/monitoring-logging.html) page; the keys AWS returns for a Kinesis stream were not verified.

## Quotas and limits

From [Quotas and limitations for AWS Fault Injection Service](https://docs.aws.amazon.com/fis/latest/userguide/fis-quotas.html), none adjustable:

| Quota | Value | Checked by | Error |
| --- | --- | --- | --- |
| Experiment templates per Region | 500 | CreateExperimentTemplate | `ServiceQuotaExceededException` (402) |
| Actions per experiment template | 20 | Create and UpdateExperimentTemplate | `ServiceQuotaExceededException` |
| Stop conditions per experiment template | 5 | Create and UpdateExperimentTemplate | `ServiceQuotaExceededException` |
| Active experiments per Region | 5 | StartExperiment, counted in its transaction | `ServiceQuotaExceededException` |
| Parallel actions per experiment | 10 | StartExperiment | `ServiceQuotaExceededException` |
| Experiment duration | 12 hours | StartExperiment, over the whole schedule | `ServiceQuotaExceededException` |
| Action duration | 12 hours | StartExperiment | `ValidationException` |
| Completed experiment data retention | 120 days | Reads stop returning the experiment 120 days after it ended; the next StartExperiment in the Region deletes the row | `ResourceNotFoundException` (404) |

Which error AWS returns for the per-experiment quotas was not verified. A template stored by an earlier release with more than 20 actions or 5 stop conditions is refused by StartExperiment with `ValidationException`.

ListExperiments reads one page through an index of the experiments by Region, template and end time, so one page costs the same however many experiments the Region holds, and StartExperiment counts active experiments and removes expired ones through the same index.

StartExperiment refuses U+0000 in `clientToken` and in tag keys and values with `ValidationException`. Other control characters match the model's patterns (`[\S]+` for the token, `[\s\S]*` for tag values) and are stored. Tag keys starting with `aws:` are accepted on every FIS operation: the FIS model's `TagKey` pattern does not reserve the prefix, and whether AWS refuses it for FIS was not verified.

Simulator choices: `clientToken` replays the same experiment for 24 hours, and answers `ConflictException` (409) for different parameters or when that experiment no longer exists; list operations return 100 results per page by default (the model states only the 1 to 100 range) in creation order; an experiment document is limited to the catalog's 64 KiB, and experiments share the catalog's 32 MiB metadata budget.

## Not implemented

No role is assumed, and no log, experiment report, EventBridge event, CloudWatch metric or AWS Health notification is written. No other AWS FIS action exists locally: nothing is injected into EC2, ECS, EKS, RDS, Lambda, S3, DynamoDB, networking or any service other than the local Kinesis data streams. Multi-account experiments, safety levers and the action and target resource type catalogs are refused as listed above.

## Console

Open **AWS service catalog** and select **AWS Fault Injection Service**. Templates use the generated forms. The **Experiments** tab lists experiments through ListExperiments (following `nextToken`), starts one from a template, shows its actions and resolved targets and stops it. It calls the same API as boto3.

## Verification

`internal/aws/catalog/fis_experiments_test.go` covers the wire shapes, the fault windows on the Kinesis data plane, refusals without side effects, quotas, IAM decisions including the three dependent actions, pagination (one page decodes only its own rows), Region isolation, restart, rows of the previous release, damaged rows, storage faults and concurrent requests. `test/e2e/catalog_fixtures/fis.json` runs in the catalog fixture e2e. `test/e2e/fis_experiment.py` drives the workflow with boto3 against the built binary, including a restart, and reads the experiment in the console and through the API reference; the `service-scripts` job of a manual CI run starts it. `formal/FISExperimentFault.tla` is a bounded model of the fault window and the active-experiment quota; it is not a proof of the Go code.

## Official pages of the operations

Official pages of the bound operations that the sections above do not link:

[DeleteExperimentTemplate](https://docs.aws.amazon.com/fis/latest/APIReference/API_DeleteExperimentTemplate.html), [GetExperimentTemplate](https://docs.aws.amazon.com/fis/latest/APIReference/API_GetExperimentTemplate.html), [ListExperimentTemplates](https://docs.aws.amazon.com/fis/latest/APIReference/API_ListExperimentTemplates.html), [ListTagsForResource](https://docs.aws.amazon.com/fis/latest/APIReference/API_ListTagsForResource.html), [TagResource](https://docs.aws.amazon.com/fis/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/fis/latest/APIReference/API_UntagResource.html).
