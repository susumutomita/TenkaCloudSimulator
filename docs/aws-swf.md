# Amazon Simple Workflow Service

The simulator serves all 39 operations of the Amazon SWF JSON 1.0 API (target prefix `SimpleWorkflowService`, signing name `swf`) against its own SQLite tables. Domains, workflow and activity types, domain tags, workflow executions, history events, decision tasks and activity tasks are stored per Region in the team's database and survive a restart. A real decider or activity worker written with boto3 can run a workflow end to end. Nothing runs on the simulator's behalf: the deciders and workers are the caller's own processes.

Sources read for this contract: the official service model of the pinned botocore 1.41.6 (operations, members, errors, enumerations and the documentation strings it carries) and the AWS service authorization reference for `swf` (`https://servicereference.us-east-1.amazonaws.com/v1/swf/swf.json`). The developer guide and API reference pages themselves were not read, so any rule that only they state is listed below as unverified.

## Operations

| Area | Operations |
| --- | --- |
| Domains | RegisterDomain, DescribeDomain, ListDomains, DeprecateDomain, UndeprecateDomain |
| Tags (domains) | TagResource, UntagResource, ListTagsForResource |
| Types | Register, Describe, List, Deprecate, Undeprecate and Delete for WorkflowType and ActivityType |
| Executions | StartWorkflowExecution, DescribeWorkflowExecution, GetWorkflowExecutionHistory, ListOpenWorkflowExecutions, ListClosedWorkflowExecutions, CountOpenWorkflowExecutions, CountClosedWorkflowExecutions, SignalWorkflowExecution, RequestCancelWorkflowExecution, TerminateWorkflowExecution |
| Tasks | PollForDecisionTask, RespondDecisionTaskCompleted, PollForActivityTask, RecordActivityTaskHeartbeat, RespondActivityTaskCompleted, RespondActivityTaskFailed, RespondActivityTaskCanceled, CountPendingDecisionTasks, CountPendingActivityTasks |

No official operation is left unbound, so none answers HTTP 501 `UnknownOperationException`. The limits are in what each operation accepts, listed here.

## Lifecycle

A started execution records `WorkflowExecutionStarted` and `DecisionTaskScheduled`. A poll on the decision task list records `DecisionTaskStarted` and returns the history. `RespondDecisionTaskCompleted` records `DecisionTaskCompleted` and then its decisions:

* `ScheduleActivityTask` records `ActivityTaskScheduled`, or `ScheduleActivityTaskFailed` with the documented cause (`ACTIVITY_TYPE_DOES_NOT_EXIST`, `ACTIVITY_TYPE_DEPRECATED`, `ACTIVITY_ID_ALREADY_IN_USE`, `OPEN_ACTIVITIES_LIMIT_EXCEEDED`, `DEFAULT_TASK_LIST_UNDEFINED`, `DEFAULT_SCHEDULE_TO_CLOSE_TIMEOUT_UNDEFINED`, `DEFAULT_SCHEDULE_TO_START_TIMEOUT_UNDEFINED`, `DEFAULT_START_TO_CLOSE_TIMEOUT_UNDEFINED`) and a new decision task.
* `RecordMarker` records `MarkerRecorded`.
* `CompleteWorkflowExecution`, `FailWorkflowExecution` and `CancelWorkflowExecution` close the execution (`COMPLETED`, `FAILED`, `CANCELED`). While a decision task is open, a signal or an activity result is held and a new decision task follows the completion of the open one. A close decision made while an event is held records `CompleteWorkflowExecutionFailed`, `FailWorkflowExecutionFailed` or `CancelWorkflowExecutionFailed` with cause `UNHANDLED_DECISION` and the execution stays open.
* Every other decision type (`StartTimer`, `CancelTimer`, child workflows, external signals and cancellations, `ContinueAsNewWorkflowExecution`, `ScheduleLambdaFunction`, `RequestCancelActivityTask`), a sticky `taskList` and `taskListScheduleToStartTimeout` make the whole call fail with `ValidationException`; nothing is recorded and the task token stays valid. A close decision that is not the last decision is refused the same way.

Activity tasks are served by `PollForActivityTask`, answered by the three `RespondActivityTask*` operations and kept alive by `RecordActivityTaskHeartbeat`. A task token answers once. Answering a token that completed, timed out or whose execution closed returns `UnknownResourceFault`. `cancelRequested` in a heartbeat is always false because `RequestCancelActivityTask` is unsupported.

Polls never hold the connection. When nothing is queued they return the documented empty result at once: an empty `taskToken` and `startedEventId` 0. A worker loop therefore polls without the 60 second wait.

## Timeouts and retention

There is no background worker. Deadlines are applied, oldest first and recorded at their own timestamp, when the execution, its domain or its task is next read or written: the execution timeout (`WorkflowExecutionTimedOut`, at most one year), the decision task start-to-close timeout (`DecisionTaskTimedOut`, then a new decision task) and the activity schedule-to-start, schedule-to-close, start-to-close and heartbeat timeouts (`ActivityTaskTimedOut`, then a decision task). `NONE` disables a timeout where the model allows it. The decision schedule-to-start timeout is not enforced. A heartbeat timeout applies only when the activity type or the decision sets one. A closed execution stays readable for the domain's `workflowExecutionRetentionPeriodInDays` after closing; `NONE` or `0` removes it with its history the moment it closes.

## Errors

Documented faults use the official names: `UnknownResourceFault`, `DomainAlreadyExistsFault`, `DomainDeprecatedFault`, `TypeAlreadyExistsFault`, `TypeDeprecatedFault`, `TypeNotDeprecatedFault`, `WorkflowExecutionAlreadyStartedFault`, `DefaultUndefinedFault`, `TooManyTagsFault` and `LimitExceededFault`, all HTTP 400. Malformed input returns `ValidationException`. An IAM denial returns `OperationNotPermittedFault` (every operation models it for a caller without sufficient permissions) with HTTP 400, the status the API reference lists for these faults and changes nothing. Names (domain, type name and version, task list, workflowId, activityId) must not contain `:`, `/`, `|` or control characters and must not be the string `arn`; domain names must not start or end with whitespace.

## Authorization

Each operation is authorized as `swf:<OperationName>`, the action set the service authorization reference lists, on the domain. The domain is evaluated under both published ARN forms: `arn:aws:swf::ACCOUNT:/domain/NAME` (the service authorization reference, no Region) and `arn:aws:swf:REGION:ACCOUNT:/domain/NAME` (the Developer Guide). An Allow on the Region form for the request's Region, or on the Region-less form, grants the domain; an explicit deny on either form wins. A policy that names a Region in the ARN therefore grants only that Region. The Region-less form names no Region, so an Allow on it grants the domain in every Region; that is the simulator's reading of the authorization reference and was not verified against AWS. The `arn` that `DescribeDomain` returns is the Region-less form: neither the pinned model nor the API reference documents a format for it, so the current format is kept. The data stays isolated per Region. `RegisterDomain` is authorized on the domain being registered and `ListDomains` on `.../domain/*` in both forms, or on the pinned model's own form `arn:aws:swf::ACCOUNT:domain/*`; the reference lists no resource for either, so a policy with Resource `*` also allows them. Task-token operations are authorized on the domain that issued the token, and an unknown token is authorized on `.../domain/*` before `UnknownResourceFault` is reported, so a caller learns nothing about domains it may not use.

`RespondDecisionTaskCompleted` also evaluates the action of each decision (`swf:ScheduleActivityTask`, `swf:RecordMarker`, `swf:CompleteWorkflowExecution`, `swf:FailWorkflowExecution`, `swf:CancelWorkflowExecution`) on the domain, before the transaction starts. A refused decision does not run: it records the matching failed event (`ScheduleActivityTaskFailed`, `RecordMarkerFailed`, `CompleteWorkflowExecutionFailed`, `FailWorkflowExecutionFailed`, `CancelWorkflowExecutionFailed`) with cause `OPERATION_NOT_PERMITTED` and a new decision task is scheduled. The condition keys `swf:name`, `swf:taskList.name`, `swf:workflowType.*`, `swf:activityType.*`, tag filters and `aws:RequestTag` are not evaluated. `RegisterDomain` with tags and the tag operations check only their own action.

## Limits

The quotas used are 100 domains per Region, 10000 workflow types and 10000 activity types per domain, 25000 history events per execution, 1000 open activity tasks per execution and 50 tags per domain (the `TagResource` documentation in the pinned model). The values match the AWS quotas page as re-read by the reviewer: 100 domains, 10,000 types per kind (deprecated ones included), 25,000 events, 1,000 open activities, 50 tags and 100,000 open executions per domain. AWS documents 100,000 open executions per domain; the simulator instead keeps at most 5000 executions per domain, counting retained closed executions as well (a simulator choice). At the 25000th event an execution is terminated with `WorkflowExecutionTerminated` cause `EVENT_LIMIT_EXCEEDED` and the event that would have exceeded the limit is not recorded; the call that reached the limit still returns success and the other executions of the domain are unaffected. How AWS answers the call that reaches the limit, and whether it drops the triggering event, is unverified. A refused write returns `LimitExceededFault` (or `ValidationException` where the operation models no such fault) and changes nothing. Pagination tokens are bound to the operation, Region and filters, expire after 24 hours with `Specified token has exceeded its maximum lifetime`, are not signed, and a page holds at most 1000 items; the default page size is also 1000. A decision task history is paged with `nextPageToken` on `PollForDecisionTask`, which returns the same task.

## Choices the official sources do not settle

* Deprecating a domain makes every type report `DEPRECATED`; undeprecating it restores each type's own status. Registering a type in a deprecated domain answers `ValidationException`.
* `lambdaRole` and `childPolicy` are stored and returned but have no effect, since no child workflow or Lambda task can start.
* A second `RequestCancelWorkflowExecution` on an execution that already has a cancel request records nothing new.
* `CancelWorkflowExecution` is accepted whether or not a cancel was requested.
* A timeout of `0` expires at the instant its clock starts.
* `TerminateWorkflowExecution` records no `cause`.
* Visibility reads are exact instead of eventually consistent, and counts are never truncated.

## Console and tests

Open **AWS service catalog**, select **Amazon Simple Workflow Service**. The panel lists domains and executions (following every page token), registers a domain, starts an execution of a registered type, shows its history and terminates an open execution, through the same native API as boto3. `test/e2e/swf_workflow.py` runs a decider and a worker through a restart and is run by hand: `python3 -B test/e2e/swf_workflow.py`. `test/e2e/catalog_fixtures/swf.json` exercises every operation through `test/e2e/aws_catalog_fixtures.py`, including a restart and a second team's process. The finite model `formal/SimpleWorkflowExecution.tla` checks the open-execution, held-event and task-token rules and is not a proof of the Go code.
