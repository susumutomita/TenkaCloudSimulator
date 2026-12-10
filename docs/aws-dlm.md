# Amazon Data Lifecycle Manager

All eight operations of the Data Lifecycle Manager REST JSON API store lifecycle policies in the team's SQLite database, scoped by Region. The simulator has no EBS volume or snapshot, and the native EC2 implementation has no snapshot support, so **a policy never runs**: no snapshot, EBS-backed AMI or copy is created, retained or deleted, and no policy refers to a snapshot. What the simulator can state truthfully is when each schedule would be due, so that is what it adds.

## Policy validation

`CreateLifecyclePolicy` and `UpdateLifecyclePolicy` check `PolicyDetails` against the pinned official model and then refuse everything the simulator would otherwise accept and ignore. A refused call changes nothing.

| Accepted | Refused with `InvalidRequestException` |
| --- | --- |
| `PolicyType` `EBS_SNAPSHOT_MANAGEMENT` or `IMAGE_MANAGEMENT`; `PolicyLanguage` `STANDARD`; `ResourceTypes`; `ResourceLocations` `CLOUD`; `TargetTags` (they select no resource); one to four `Schedules` | `EVENT_BASED_POLICY`, `Parameters`, `Actions`, `EventSource`, `PolicyLanguage` `SIMPLIFIED`, `ResourceType`, the default-policy members, `ResourceLocations` `OUTPOST` or `LOCAL_ZONE`, a policy without a schedule |
| Schedule `Name`, `RetainRule` (`Count`, or `Interval` with `IntervalUnit`) and `CreateRule` | `TagsToAdd`, `VariableTags`, `CopyTags`, `CrossRegionCopyRules`, `DeprecateRule`, `FastRestoreRule`, `ShareRules`, `ArchiveRule`, `Scripts`, `Location` other than `CLOUD` |
| `CreateRule` with `Interval` 1, 2, 3, 4, 6, 8, 12 or 24, `IntervalUnit` `HOURS` and one `Times` value (`hh:mm`, UTC); or `CronExpression` | `Times` is required with `Interval`. **This narrows earlier behaviour:** the service accepts an `Interval` without `Times` and selects the start time itself, which the simulator cannot choose, so a policy created that way before this change can no longer be created or updated; `Interval` and `CronExpression` together; `Times` with a cron expression |

The interval values and the one-hour window after a `Times` value come from the documentation strings of the pinned botocore model ([CreateRule](https://docs.aws.amazon.com/dlm/latest/APIReference/API_CreateRule.html)). A cron expression is the six-field EventBridge form `cron(minutes hours day-of-month month day-of-week year)` with exactly one `?` in the day fields. The simulator accepts `*`, lists, ranges, steps and month and weekday names, and refuses `L`, `W`, `#` and reversed ranges. It also accepts a `/` step in the day-of-week field (`MON/1`, `SUN-SAT/2`), although the EventBridge cron documentation lists no `/` for day-of-week, while it refuses a step that is not smaller than the span of its field (`1/31` in day-of-month, `*/12` in month, `*/7` in day-of-week). Whether the service accepts or refuses these forms is **unverified**. Because the documented schedule interval is at least one hour, the minutes field must match exactly one minute. The documented upper bound of one year is **not enforced** (unverified against the service). `RetainRule.Count` and `RetainRule.Interval` must be at least 1 because a value of 0 needs an `ArchiveRule`, which the simulator refuses. `UpdateLifecyclePolicy` refuses a change of policy type or resource type, as the model documents. It is unverified whether `IMAGE_MANAGEMENT` may target `VOLUME` (not refused), and unverified whether the service requires a `RetainRule`, unique schedule names or a `TargetTags` entry; the simulator does not require them. A row stored by an earlier version that no longer validates is still returned by the official reads, and the schedule evaluation reports why it cannot be evaluated.

## Schedule evaluation

```
GET /_simulator/v1/dlm/schedules?region=us-east-1&policy=policy-0123456789abcdef0&count=5
```

This is a simulator read, not an AWS API member, so no SDK method exists for it. It needs the team token and the local IAM action `dlm:GetLifecyclePolicy` on the policy ARN, checked before the policy is looked up. For an `ENABLED` policy the response lists, per schedule, the next `count` (1 to 24, default 5) start times strictly after the engine clock, in UTC, and states `"executes": false`. The times are **schedule slots, not run times**: for an interval schedule the service starts the run within one hour after the slot (`windowMinutes`: 60), and the model states no window for cron. The search covers 1830 whole UTC days starting at midnight of the engine clock's day, and `searchedUntil` is the midnight that ends them (at an engine clock of 2026-11-06T12:00Z it is 2031-11-10T00:00Z); a schedule with fewer than `count` times has `horizonReached` set because none lies between its last listed time and that bound. The times are computed on every read from the stored policy; nothing is stored and no background task runs. A `DISABLED` policy lists no schedule. A cron expression with no match inside the search bound returns an empty list. A policy of another Region answers 404.

## Deletion

`DeleteLifecyclePolicy` removes the policy and its tags in one transaction. The policy owns no snapshot or schedule state, so nothing else exists to retain or clean up, and a later evaluation answers 404. Other policies are untouched.

The console panel **Schedule evaluation** in the AWS service catalog reads the same endpoint. The role named by `ExecutionRoleArn` is neither checked nor assumed.
