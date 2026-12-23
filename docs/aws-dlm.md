# Amazon Data Lifecycle Manager

All eight operations of the Data Lifecycle Manager REST JSON API store lifecycle policies in the team's SQLite database, scoped by Region. An enabled policy for EBS volumes **runs on the simulator clock**: it snapshots the [volumes](aws-ebs.md) that have a target tag, tags the snapshots and deletes the old ones. Policies for instances and `IMAGE_MANAGEMENT` policies are stored but never run, because no instance has an attached volume and the simulator creates no AMI.

## Runs

| Step | Behavior |
| --- | --- |
| Start | Within seconds of each slot; AWS starts it [within one hour](https://docs.aws.amazon.com/ebs/latest/userguide/snapshot-ami-policy.html#snapshot-considerations). A slot whose hour passed while the simulator was stopped is recorded as `SKIPPED` and not replayed. |
| Role | The simulator acts as `ExecutionRoleArn`. The role must trust `dlm.amazonaws.com` and be allowed `ec2:DescribeVolumes` and `ec2:DescribeSnapshots` on `*`, `ec2:CreateSnapshot` on the volume and the snapshot, `ec2:CreateTags` and `ec2:DeleteSnapshot` on the snapshot. |
| Targets | Every volume of the Region with at least one of the `TargetTags`, case sensitive. |
| Snapshot | One per volume and slot. When several schedules start together, it has the tags of all of them and the longest retention. |
| Tags | `dlm:managed`, `aws:dlm:lifecycle-policy-id`, `aws:dlm:lifecycle-schedule-name`, `TagsToAdd`, the tags of the volume with `CopyTags`, and `aws:dlm:expirationTime` with an age rule. |
| Retention | Applied at each run. `Count` keeps the newest snapshots of each volume and schedule. An age rule deletes expired snapshots but keeps the last one. |
| Lost target | A volume without its target tags is not managed any more. Of a deleted volume, only an age rule still deletes, up to the last snapshot. |
| Refused role | The policy moves to `ERROR` with a `StatusMessage`, and creates and deletes nothing until `UpdateLifecyclePolicy` sets `State` to `ENABLED`. Which failures AWS answers with `ERROR` is not documented in full; this is the simulator's rule. |
| Other failure | A volume that EC2 refuses to snapshot, for example at the [snapshot limit](aws-ebs.md#storage-and-limits), fails alone; the run is `FAILED` and the policy stays enabled. |

One transaction stores the snapshots, the deletions, the record of the run and the next slot, so a restart neither repeats nor loses a run.

**`iam:PassRole`.** AWS lists it for creating a policy. The simulator did not check it while policies never ran, and the request still succeeds without it, but the policy runs only when the caller that set `ExecutionRoleArn` was allowed it. A policy stored before the simulator ran policies starts after an update of `ExecutionRoleArn`. The schedule evaluation says so in `notExecuted`.

## Policy validation

`CreateLifecyclePolicy` and `UpdateLifecyclePolicy` check `PolicyDetails` against the pinned official model and then refuse everything the simulator would otherwise accept and ignore. A refused call changes nothing.

| Accepted | Refused with `InvalidRequestException` |
| --- | --- |
| `PolicyType` `EBS_SNAPSHOT_MANAGEMENT` or `IMAGE_MANAGEMENT`; `PolicyLanguage` `STANDARD`; `ResourceTypes`; `ResourceLocations` `CLOUD`; `TargetTags`; one to four `Schedules` | `EVENT_BASED_POLICY`, `Parameters`, `Actions`, `EventSource`, `PolicyLanguage` `SIMPLIFIED`, `ResourceType`, the default-policy members, `ResourceLocations` `OUTPOST` or `LOCAL_ZONE`, a policy without a schedule |
| Schedule `Name`, `RetainRule` (`Count` up to 1000, or `Interval` with `IntervalUnit` up to 100 years) and `CreateRule`; for snapshots of volumes also `TagsToAdd` and `CopyTags` | `VariableTags`, `CrossRegionCopyRules`, `DeprecateRule`, `FastRestoreRule`, `ShareRules`, `ArchiveRule`, `Scripts`, `Location` other than `CLOUD` |
| `CreateRule` with `Interval` 1, 2, 3, 4, 6, 8, 12 or 24, `IntervalUnit` `HOURS` and one `Times` value (`hh:mm`, UTC); or `CronExpression` | `Times` is required with `Interval`. **This narrows earlier behaviour:** the service accepts an `Interval` without `Times` and selects the start time itself, which the simulator cannot choose, so a policy created that way before this change can no longer be created or updated; `Interval` and `CronExpression` together; `Times` with a cron expression |

The interval values and the one-hour window after a `Times` value come from the documentation strings of the pinned botocore model ([CreateRule](https://docs.aws.amazon.com/dlm/latest/APIReference/API_CreateRule.html)). A cron expression is the six-field EventBridge form `cron(minutes hours day-of-month month day-of-week year)` with exactly one `?` in the day fields. The simulator accepts `*`, lists, ranges, steps and month and weekday names, and refuses `L`, `W`, `#` and reversed ranges. It also accepts a `/` step in the day-of-week field (`MON/1`, `SUN-SAT/2`), although the EventBridge cron documentation lists no `/` for day-of-week, while it refuses a step that is not smaller than the span of its field (`1/31` in day-of-month, `*/12` in month, `*/7` in day-of-week). Whether the service accepts or refuses these forms is **unverified**. Because the documented schedule interval is at least one hour, the minutes field must match exactly one minute. The documented upper bound of one year is **not enforced** (unverified against the service). `RetainRule.Count` and `RetainRule.Interval` must be at least 1 because a value of 0 needs an `ArchiveRule`, which the simulator refuses. `UpdateLifecyclePolicy` refuses a change of policy type or resource type, as the model documents. It is unverified whether `IMAGE_MANAGEMENT` may target `VOLUME` (not refused), and unverified whether the service requires a `RetainRule`, unique schedule names or a `TargetTags` entry; the simulator does not require them. A row stored by an earlier version that no longer validates is still returned by the official reads, and the schedule evaluation reports why it cannot be evaluated.

## Schedule evaluation

```
GET /_simulator/v1/dlm/schedules?region=us-east-1&policy=policy-0123456789abcdef0&count=5
```

This is a simulator read, not an AWS API member, so no SDK method exists for it. It needs the team token and the local IAM action `dlm:GetLifecyclePolicy` on the policy ARN, checked before the policy is looked up. For an `ENABLED` policy the response lists, per schedule, the next `count` (1 to 24, default 5) start times strictly after the engine clock, in UTC, states in `executes` whether they will run and in `notExecuted` why not, and lists the last 20 of up to 100 stored runs in `runs`, each with its slot, status and the numbers of snapshots created and deleted. The times are **schedule slots, not run times**: for an interval schedule the service starts the run within one hour after the slot (`windowMinutes`: 60), and the model states no window for cron. The search covers 1830 whole UTC days starting at midnight of the engine clock's day, and `searchedUntil` is the midnight that ends them (at an engine clock of 2026-11-06T12:00Z it is 2031-11-10T00:00Z); a schedule with fewer than `count` times has `horizonReached` set because none lies between its last listed time and that bound. The times are computed on every read from the stored policy; nothing is stored and no background task runs. A `DISABLED` policy lists no schedule. A cron expression with no match inside the search bound returns an empty list. A policy of another Region answers 404.

## Deletion

`DeleteLifecyclePolicy` removes the policy, its tags, its next slot and its runs in one transaction, and a later evaluation answers 404. The snapshots it made stay, with their tags, until you delete them.

The console panel **Schedule evaluation** in the AWS service catalog reads the same endpoint.
