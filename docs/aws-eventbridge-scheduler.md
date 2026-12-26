# Amazon EventBridge Scheduler

Schedules and schedule groups are stored in the team's SQLite database, and a worker inside the simulator invokes the target of a schedule when its time comes. All 12 operations of the pinned model (`scheduler` 2021-06-30, botocore 1.41.6) are served. State belongs to one Region of the local account `000000000000` and survives a restart.

## Operations

| Operation | IAM action | Resource |
| --- | --- | --- |
| [CreateSchedule](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_CreateSchedule.html), [UpdateSchedule](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_UpdateSchedule.html) | the action of the same name, and `iam:PassRole` on `Target.RoleArn` | `schedule/{group}/{name}` |
| [GetSchedule](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_GetSchedule.html), [DeleteSchedule](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_DeleteSchedule.html) | the action of the same name | `schedule/{group}/{name}` |
| [ListSchedules](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_ListSchedules.html), [ListScheduleGroups](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_ListScheduleGroups.html) | the action of the same name | `*` |
| [CreateScheduleGroup](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_CreateScheduleGroup.html), [GetScheduleGroup](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_GetScheduleGroup.html) | the action of the same name; `scheduler:TagResource` too when a group is created with tags | `schedule-group/{name}` |
| [DeleteScheduleGroup](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_DeleteScheduleGroup.html) | `scheduler:DeleteScheduleGroup`, and `scheduler:DeleteSchedule` on every schedule in the group | `schedule-group/{name}` |
| [TagResource](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_ListTagsForResource.html) | the action of the same name | `schedule-group/{name}` (schedules have no tags) |

Every Region has the group `default`, which is used when a schedule names no group and cannot be deleted. An update replaces the whole schedule: an optional member that is left out returns to its default. The console therefore sends every current value, so an edit of any field needs `iam:PassRole` on `Target.RoleArn`.

## When a schedule runs

| Member | Behavior |
| --- | --- |
| [ScheduleExpression](https://docs.aws.amazon.com/scheduler/latest/UserGuide/schedule-types.html) | `at(yyyy-mm-ddThh:mm:ss)`, `rate(value minutes\|hours\|days)` and the six-field `cron(...)` with `, - * ? / L W #`. A day of a rate is 24 hours. |
| `ScheduleExpressionTimezone` | A name of the IANA database, UTC when absent. A local time that clocks skip in spring is not invoked (`at` at such a time is refused); one they show twice in autumn is invoked once, at the second. |
| `StartDate`, `EndDate` | Bound `rate` and `cron`, both inclusive. A rate counts from StartDate, or from the creation, which is then the first invocation. `at` ignores them. |
| `FlexibleTimeWindow` | The target is invoked at a random moment of the window. |
| `State` | A `DISABLED` schedule is not invoked. Enabling or updating plans the next time after that moment and drops an invocation that is waiting for its window or a retry. |
| `ActionAfterCompletion` | `DELETE` removes the schedule after its last invocation has ended, retries included. |

The worker looks once per second, within the documented precision of 60 seconds. A time that came while the simulator was stopped or its host suspended is not replayed: it is recorded as `SKIPPED` and the schedule goes on with its next time. A schedule whose last time was skipped is kept; updating it while it is enabled invokes a skipped `at` time at once.

The worker makes at most 100 attempts per second, new times before retries; 10 of them are kept for retries, so that these always end. Under more load a time is invoked late and never skipped, as AWS [describes for its invocation quota](https://docs.aws.amazon.com/scheduler/latest/UserGuide/scheduler-quotas.html).

## Targets

| Target ARN | Permission the execution role needs |
| --- | --- |
| `arn:aws:sqs:{region}:000000000000:{queue}` (Standard) | `sqs:SendMessage` |
| `arn:aws:sns:{region}:000000000000:{topic}` (Standard) | `sns:Publish`, and `sqs:SendMessage` on every subscribed queue, as for a [Publish](sns.md) call |
| `arn:aws:lambda:{region}:000000000000:function:{name}` | `lambda:InvokeFunction` |
| `arn:aws:events:{region}:000000000000:event-bus/{custom bus}` with `EventBridgeParameters`, whose `Source` must not begin with `aws.` | `events:PutEvents`, and what the [targets of the matching rules](aws-eventbridge.md) need |

The role must exist and trust `scheduler.amazonaws.com`, without a condition, both when the schedule is written and at every invocation. The target is looked up only at the invocation. `Input` is delivered as given, after the [context attributes](https://docs.aws.amazon.com/scheduler/latest/UserGuide/managing-schedule-context-attributes.html) `<aws.scheduler.schedule-arn>`, `<aws.scheduler.scheduled-time>`, `<aws.scheduler.execution-id>` and `<aws.scheduler.attempt-number>` are replaced. It must be JSON for a Lambda function and a JSON object for an event bus. Without `Input` the target receives `{}`.

A Lambda function counts as invoked once Lambda accepts the event. The event is stored in the same transaction, and its function runs afterwards, one at a time and in turn with those of EventBridge Pipes, the jobs of AWS Batch, the tasks of Amazon ECS, the deployments of AWS App Runner and the tasks of Google Cloud Batch; an error of the function is written to the attempt record but not retried, and its output is not kept. The event stays stored until the function has ended: one that a stop or crash of the simulator interrupts runs again at the next start, because an [asynchronous invocation](https://docs.aws.amazon.com/lambda/latest/dg/invocation-async.html) can reach a function more than once. An event that waited for more than 6 hours, the Lambda default, is discarded and recorded so. At most 1000 events wait; beyond that the attempt fails with `TooManyRequestsException` and is retried.

## Retries and the dead-letter queue

A refused permission, a missing target or any other error of the target is retried under [RetryPolicy](https://docs.aws.amazon.com/scheduler/latest/APIReference/API_RetryPolicy.html) (185 retries within 86400 seconds when absent), after 1, 2, 4 ... seconds up to 10 minutes. When the retries are exhausted, the input goes to the Standard queue of `DeadLetterConfig` with the [documented message attributes](https://docs.aws.amazon.com/scheduler/latest/UserGuide/configuring-schedule-dlq.html), if the role may send to it.

## Attempts

The team operator reads the newest 100 attempts of a Region; the newest 1000 are kept.

```bash
curl -X POST "$ENDPOINT/_simulator/v1/scheduler/invocations" \
  -H "X-Simulator-Token: $OPERATOR_TOKEN" -H 'Content-Type: application/json' \
  -d '{"region": "us-east-1"}'
```

Each has `scheduleArn`, `targetArn`, `executionId`, `scheduledTime`, `attempt`, `at`, `status` (`DELIVERED`, `FAILED` or `SKIPPED`) and `detail`, the message ID or the reason.

## Not implemented

- [Universal targets](https://docs.aws.amazon.com/scheduler/latest/UserGuide/managing-targets-universal.html) (`arn:aws:scheduler:::aws-sdk:...`), the templated targets of other services, the default event bus, FIFO queues and topics, function versions and aliases, and targets of another Region or account. They are refused by name when the schedule is written, as are `EcsParameters`, `KinesisParameters`, `SageMakerPipelineParameters`, `SqsParameters` and `KmsKeyArn`.
- A Region holds 500 groups and a group 1000 schedules, each at most 64 KiB including its input. AWS allows 10,000,000 schedules per Region and an input of 256 KB.
- A group is deleted at once with its schedules; it is never seen as `DELETING`.
- The retries that Lambda itself makes for asynchronous events, CloudWatch metrics of Scheduler, and the permission-only action `ListSchedulesByTarget`.

## Decisions that are not sourced from an official page

- An `at` time that is already past when an enabled schedule is written is invoked at once. The [troubleshooting page](https://docs.aws.amazon.com/scheduler/latest/UserGuide/troubleshooting.html) says so for enabling again, so enabling a disabled schedule after its time invokes it even when it was invoked before. Changing the time to another past one does the same. Any other update of an invoked schedule leaves it completed.
- Every error of a target is retried; the documentation does not list errors that are not.
- The contents of the default notification without `Input` are not documented; `{}` is what the Lambda guide describes.
- The lengths of the waits between retries.
- `ClientToken` makes only creations repeatable: a repeated DeleteSchedule answers `ResourceNotFoundException`.
