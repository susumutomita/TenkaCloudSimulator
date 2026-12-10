# AWS X-Ray

The simulator stores X-Ray trace segments in the team's SQLite database and reads them back through the X-Ray REST JSON API. Traces, groups and sampling rules belong to one Region of the local account `000000000000` and survive a restart. Fifteen of the 38 operations of the pinned model (`xray` 2016-04-12, botocore 1.41.6) are implemented. No sampling decision, service map, insight or telemetry is produced.

| Data | Operations | Local state |
| --- | --- | --- |
| Segments | PutTraceSegments | Each document of the request is checked on its own. A valid document is stored as sent; a refused one is listed in `UnprocessedTraceSegments` and stores nothing. The request still returns HTTP 200. Sending the same `trace_id` and `id` again replaces the stored segment, which is how an in-progress segment is completed. [PutTraceSegments](https://docs.aws.amazon.com/xray/latest/api/API_PutTraceSegments.html) |
| Traces | BatchGetTraces | Returns the stored documents of one to five trace IDs, ordered by segment ID and not merged. `Duration` is present once a segment has ended. An ID that is unknown, expired or not in trace ID form is listed in `UnprocessedTraceIds`. An empty ID or one longer than the model's 35 characters fails the whole request, as does `NextToken`. [BatchGetTraces](https://docs.aws.amazon.com/xray/latest/api/API_BatchGetTraces.html) |
| Summaries | GetTraceSummaries | Lists the traces of a window of at most six hours, newest first, 100 per page. [GetTraceSummaries](https://docs.aws.amazon.com/xray/latest/api/API_GetTraceSummaries.html) |
| Sampling rules | CreateSamplingRule, GetSamplingRules, UpdateSamplingRule, DeleteSamplingRule | Stored configuration. Every Region always has the `Default` rule. [CreateSamplingRule](https://docs.aws.amazon.com/xray/latest/api/API_CreateSamplingRule.html) · [GetSamplingRules](https://docs.aws.amazon.com/xray/latest/api/API_GetSamplingRules.html) · [UpdateSamplingRule](https://docs.aws.amazon.com/xray/latest/api/API_UpdateSamplingRule.html) · [DeleteSamplingRule](https://docs.aws.amazon.com/xray/latest/api/API_DeleteSamplingRule.html) |
| Groups | CreateGroup, GetGroup, GetGroups, UpdateGroup, DeleteGroup | Stored metadata. A filter expression is saved without being parsed, and no trace is assigned to a group. |
| Tags | TagResource, UntagResource, ListTagsForResource | Work on a group ARN and on a custom sampling rule ARN, up to 50 tags per resource. The built-in `Default` rule refuses tags. |

## Segment documents

A document must be one JSON object without a repeated member name, nested at most 64 levels. The simulator checks these members and stores every other member unread. [Segment documents](https://docs.aws.amazon.com/xray/latest/devguide/xray-api-segmentdocuments.html)

| Member | Rule |
| --- | --- |
| `id` | 16 lowercase hexadecimal digits. |
| `trace_id` | `1-`, 8 lowercase hexadecimal digits of epoch seconds, `-`, 24 lowercase hexadecimal digits. |
| `name` | A string of 1 to 200 characters. |
| `start_time` | A number of epoch seconds, not negative. |
| `end_time`, `in_progress` | Either `end_time` not before `start_time`, or `in_progress: true` without `end_time`. |
| `parent_id` | Optional, 16 lowercase hexadecimal digits. |
| `fault`, `error`, `throttle` | Optional booleans. |
| `user` | Optional non-empty string. |
| `annotations` | Optional object whose values are strings, numbers or booleans. |
| `http` | Optional object. `request.url`, `request.method`, `request.user_agent` and `request.client_ip` are strings and `response.status` is an integer. |

`UnprocessedTraceSegments` carries `ErrorCode`, `Message` and, when the document has a readable `id` of at most 64 characters, `Id`. The official model leaves `ErrorCode` free-form, so these values are defined by the simulator: `SegmentTooLarge`, `ParseError`, `UnsupportedDocument`, `InvalidId`, `InvalidTraceId`, `InvalidName`, `InvalidStartTime`, `InvalidEndTime`, `InvalidParentId`, `InvalidMember`, `TraceIdTimeOutOfRange`, `SegmentLimitExceeded`, `TraceLimitExceeded` and `StorageLimitExceeded`.

AWS also accepts an independent subsegment document (`"type": "subsegment"`) and a JSON array of subsegments. The simulator refuses both. Subsegments nested inside their segment are stored and returned, but nothing reads them.

## Limits

These are simulator limits, not AWS quotas. A document beyond a limit is refused; older data is never evicted to make room.

| Limit | Value |
| --- | --- |
| Segment document | 64 KiB |
| Segments in one trace | 100. Replacing a stored segment is always allowed. |
| Traces in one Region | 10,000 |
| Segment documents in one Region | 16 MiB in total |
| Trace ID time | At most 30 days old and at most 5 minutes ahead of the simulator clock. AWS does not validate this time; the simulator does, because it expires traces by it. |
| Retention | A trace is no longer returned once its trace ID time is more than 30 days old. Its rows are deleted by the next PutTraceSegments request in the same Region that carries a valid document. Reads never delete. |
| Trace IDs in BatchGetTraces | 1 to 5 |
| GetTraceSummaries window | `EndTime` after `StartTime`, at most 6 hours apart |
| Custom sampling rules in one Region | 25 |
| Groups in one Region | 25 |

## Trace summaries

`TimeRangeType` is `TraceId` (the default, the time in the trace ID) or `Event` (the time the simulator last stored a segment of the trace). `Service` is refused, as are `Sampling: true`, `SamplingStrategy` and a non-empty `FilterExpression`; each returns `InvalidRequestException` instead of an unfiltered result. `NextToken` is valid only for the same Region, time range type and window. With `TimeRangeType` `Event` the page key is the trace's last update time, so a trace that receives a segment between two page requests can be returned twice or skipped.

A summary carries only what the stored segments say:

- `Id`, `StartTime` (the earliest segment start) and `IsPartial` (a segment is still in progress).
- `Duration`, once a segment has ended.
- `HasFault`, `HasError`, `ResponseTime` and `Http` from the root segment, which is the stored segment without `parent_id` that started first. They are omitted while no root segment is stored. The flags are the segment's own `fault` and `error` members; the HTTP status is not interpreted.
- `HasThrottle`, which is true when any segment sets `throttle`, and `Users` and `Annotations` collected from all segments.

Every other member is omitted because it is not computed: service IDs, the entry point, resource ARNs, instance IDs, availability zones, root causes, the revision and the matched event time. `TracesProcessedCount` is the number of summaries on the page. `ApproximateTime` is the time of the oldest trace on a page that is followed by another, and the requested `StartTime` on the last page.

## Sampling rules

Nothing consumes sampling rules: `GetSamplingTargets` returns HTTP 501 and no segment is ever sampled out. The `Default` rule has priority 10000, a fixed rate of 0.05, a reservoir of 1 and `*` for every matching field. It cannot be deleted, and only its `FixedRate` and `ReservoirSize` can be updated. The rule is built in: a Region stores nothing for it until its first update. Its `CreatedAt` is the Unix epoch, as in the AWS CLI example for [get-sampling-rules](https://docs.aws.amazon.com/cli/latest/reference/xray/get-sampling-rules.html), and its `ModifiedAt` is the Unix epoch until that first update. `TagResource`, `UntagResource` and `ListTagsForResource` refuse the Default rule's ARN with `InvalidRequestException`.

`CreateSamplingRule` requires `RuleName` (up to 32 letters, digits, `_`, `.` or `-`) and `Version` 1 and refuses `RuleARN`. `Attributes`, `SamplingRateBoost` and `Tags` are stored and returned as sent. The rule ARN is `arn:aws:xray:<region>:000000000000:sampling-rule/<name>`. `UpdateSamplingRule` and `DeleteSamplingRule` address a rule by exactly one of `RuleName` and `RuleARN`, return the rule record, and answer `InvalidRequestException` for an unknown rule. An update without a member to change is refused. `GetSamplingRules` returns every rule in one page, ordered by `Priority` and then `RuleName`. The 26th custom rule returns `RuleLimitExceededException`.

## Authorization and errors

Each operation is evaluated as `xray:<Operation>` before any state is read. The three trace operations and `GetSamplingRules` use resource `*`. Sampling rule writes use the rule ARN, and `CreateSamplingRule` without a name is evaluated on `sampling-rule/*`. A denied request returns HTTP 403 `AccessDeniedException` and changes nothing. `TagResource` and `UntagResource` on the Default rule's ARN are refused with HTTP 400 `InvalidRequestException` before the policy is evaluated, because the answer depends only on the ARN text. Invalid input returns HTTP 400 `InvalidRequestException`. A storage failure returns HTTP 500 and rolls the request back. [IAM actions for X-Ray](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awsx-ray.html)

## Not simulated

The other 23 operations of the model return `UnknownOperationException` with HTTP 501:

- Sampling: `GetSamplingTargets`, `GetSamplingStatisticSummaries`.
- Graphs and statistics: `GetServiceGraph`, `GetTraceGraph`, `GetTimeSeriesServiceStatistics`.
- Insights: `GetInsight`, `GetInsightEvents`, `GetInsightImpactGraph`, `GetInsightSummaries`.
- Trace retrieval: `StartTraceRetrieval`, `ListRetrievedTraces`, `GetRetrievedTracesGraph`, `CancelTraceRetrieval`.
- Segment destination and indexing: `GetTraceSegmentDestination`, `UpdateTraceSegmentDestination`, `GetIndexingRules`, `UpdateIndexingRule`.
- Encryption, telemetry and resource policies: `GetEncryptionConfig`, `PutEncryptionConfig`, `PutTelemetryRecords`, `PutResourcePolicy`, `ListResourcePolicies`, `DeleteResourcePolicy`.

The simulator does not run the X-Ray daemon protocol, does not receive OpenTelemetry data and does not create traces for requests made to its other services.

## Console

Open **AWS service catalog** and select **AWS X-Ray**. **Stored traces** lists the traces whose ID time is within the last six hours through `GetTraceSummaries`. Choosing a trace ID reads its segments through `BatchGetTraces` and shows each parent before its children. The panel is read-only and uses the selected principal, so a principal without `xray:GetTraceSummaries` sees the refusal. Groups are managed in the table below the panel. Sampling rules are available through the SDK and the API reference.
