# Amazon CodeGuru Profiler

The simulator serves CodeGuru Profiler profiling groups and the agent data path. An agent reads its configuration and posts JSON profiles. A caller lists the aggregated profiles and reads them. Recommendations, anomalies and findings are never computed. Each team keeps its own groups and aggregates in its SQLite database, and nothing leaves the process. The operations, members, enums and errors below come from the botocore 1.41.6 model that `tools/awsmodels/extract.py` pins.

## Amazon CodeGuru today

| Service | Status | Simulator |
| --- | --- | --- |
| CodeGuru Profiler | Current. The [endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/codeguru-profiler.html) lists ten Regions and a default quota of 500 profiling groups per account and Region. | Served, as described on this page. |
| CodeGuru Reviewer | The [availability change page](https://docs.aws.amazon.com/codeguru/latest/reviewer-ug/codeguru-reviewer-availability-change.html) says: "As of November 7, 2025, you can't create new repository associations in Amazon CodeGuru Reviewer. You can only use CodeGuru Reviewer with existing repository associations." | Served for existing associations, which the simulator operator supplies. See [CodeGuru Reviewer](aws-codeguru-reviewer.md). |
| CodeGuru Security | The [AWS CLI reference](https://docs.aws.amazon.com/cli/latest/reference/codeguru-security/index.html) says: "On November 20, 2025, AWS will discontinue support for Amazon CodeGuru Security. After November 20, 2025, you will no longer be able to access the /codeguru/security console, service resources, or documentation." The Security user guide and API reference now return HTTP 404. | Not served. |

## Operations

| Operation | IAM action and resource | Behaviour |
| --- | --- | --- |
| CreateProfilingGroup, DescribeProfilingGroup, ListProfilingGroups, UpdateProfilingGroup, DeleteProfilingGroup, TagResource, UntagResource, ListTagsForResource | `codeguru-profiler:<Operation>`; the group ARN, or `*` for Create and List | Stored records. The 501st group in a Region is refused with ServiceQuotaExceededException (HTTP 402). Deleting a group also deletes its aggregates and profile tokens. |
| [ConfigureAgent](https://docs.aws.amazon.com/codeguru/latest/profiler-api/API_ConfigureAgent.html) | `codeguru-profiler:ConfigureAgent` on the group ARN | Returns `shouldProfile` from the group's `agentOrchestrationConfig.profilingEnabled`, or true when that setting was never stored. `periodInSeconds` is 300, which is the simulator's choice. The response has no `agentParameters`. The call records `profilingStatus.latestAgentOrchestratedAt`. `fleetInstanceId` and `metadata` are validated against the model but not stored. |
| [PostAgentProfile](https://docs.aws.amazon.com/codeguru/latest/profiler-api/API_PostAgentProfile.html) | `codeguru-profiler:PostAgentProfile` on the group ARN | Merges one JSON profile into the group's five-minute aggregate (see below) and records `profilingStatus.latestAgentProfileReportedAt`. Returns HTTP 204. |
| [ListProfileTimes](https://docs.aws.amazon.com/codeguru/latest/profiler-api/API_ListProfileTimes.html) | `codeguru-profiler:ListProfileTimes` on the group ARN | Lists the start of every retained aggregate of the requested period (`PT5M`, `PT1H` or `P1D`) that starts at or after `startTime` and before `endTime`. The default order is `TimestampDescending`. `maxResults` pages the list with an opaque `nextToken` bound to the request and the caller. The token names the last time returned, and the next page continues after it, so an aggregate created between pages neither repeats nor shifts a row. Without `maxResults`, every match is returned. |
| [GetProfile](https://docs.aws.amazon.com/codeguru/latest/profiler-api/API_GetProfile.html) | `codeguru-profiler:GetProfile` on the group ARN | Returns the aggregate of a time range as JSON (see below). |

IAM actions and resource types follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/codeguru-profiler/codeguru-profiler.json). It lists no dependent action for these operations. Each operation is authorized on `arn:aws:codeguru-profiler:<region>:000000000000:profilingGroup/<name>` before the group is read. A denied caller therefore gets AccessDeniedException (HTTP 403) whether or not the group exists, and nothing changes.

The following operations return `UnknownOperationException` with HTTP 501:

- Analysis operations: GetRecommendations, ListFindingsReports, GetFindingsReportAccountSummary, BatchGetFrameMetricData and SubmitFeedback.
- Notification operations: AddNotificationChannels, GetNotificationConfiguration and RemoveNotificationChannel.
- Resource-policy operations: PutPermission, GetPolicy and RemovePermission.

The two agent timestamps of `profilingStatus` are stored beside the group, not in its record. Agent traffic therefore never makes UpdateProfilingGroup, DeleteProfilingGroup or the tag operations fail with a conflict. DescribeProfilingGroup, ListProfilingGroups and UpdateProfilingGroup report them. CreateProfilingGroup never does, including when it replays a client token.

## Agent profiles

PostAgentProfile reads the JSON format that the `ProfileEncoder` of the [AWS CodeGuru Profiler Python agent](https://github.com/aws/amazon-codeguru-profiler-python-agent/blob/main/codeguru_profiler_agent/sdk_reporter/profile_encoder.py) writes. The API reference does not document this format.

- **Top level.** The members are `start` and `end` (integer epoch milliseconds, with start no later than end), `callgraph`, and the `agentMetadata` and `debugInfo` objects. The last two are accepted but not aggregated.
- **Call-graph node.** A node can hold `counts` (sample-type names of 1 to 64 letters or underscores, each mapped to an integer from 0 to 10^12), `file`, `line` (one or two line numbers) and `children` (keyed by frame name, 1 to 1,024 bytes).

The following requests are refused with ValidationException (HTTP 400), and nothing is stored:

- Content-Type `application/x-amzn-ion`, or any type other than `application/json`.
- A gzip body or a body that is not valid UTF-8.
- Unknown members, control characters, fractional or negative counts, or trailing data after the JSON object.
- A profile with more than 5,000 nodes or more than 1,000 levels.

A request body may be at most 256 KiB, the catalog request bound.

A profile is merged into the stored aggregate of the UTC-aligned five-minute bucket in which it is received. The `start` and `end` values it reports are not used for bucketing.

The `profileToken` query member deduplicates posts for 24 hours:

- The same token with the same body is accepted again without being stored twice.
- The same token with a different body is refused with ValidationException.

Simulator limits, which are not AWS quotas:

- A five-minute aggregate holds at most 20,000 nodes.
- A team stores at most 64 MiB of aggregates.
- A group keeps at most 10,000 tokens from the last 24 hours.

A post that would exceed any of these limits is refused whole with ValidationException.

## Aggregation and retention

The GetProfile API reference documents the aggregation periods and how long each aggregate is retained:

> Aggregated profiles are available with aggregation periods of 5 minutes, 1 hour, and 1 day, aligned to UTC. [...] If the aggregation period is 5 minutes, the aggregated profile is retained for 15 days. If the aggregation period is 1 hour, the aggregated profile is retained for 60 days. If the aggregation period is 1 day, the aggregated profile is retained for 3 years.

The simulator stores five-minute aggregates and computes hourly and daily aggregates from them on read. Retention is evaluated against the engine clock on every read, so no background work runs. Five-minute aggregates older than the daily retention are deleted on the group's next PostAgentProfile.

GetProfile needs `Accept: application/json`; with boto3, pass `accept='application/json'`. A request without it, or with Amazon Ion, is refused with ValidationException.

The time range comes from one or two of `startTime`, `endTime` and `period`:

- All three together, `startTime` alone, `endTime` alone, or none of them is refused.
- `period` alone ends with the current five-minute bucket.
- `period` is an ISO 8601 duration of weeks, days, hours, minutes and seconds with up to millisecond precision. Years and months are refused.
- The range is at most 7 days.

Each five-minute aggregate is counted once. It is counted through the finest period whose aggregate is still retained and lies wholly inside the range. This follows the reference's example, in which a request from 00:00 to 00:20 over aggregates at 00:15 and 00:25 returns 00:15 to 00:20.

The response has `start` and `end` (epoch milliseconds of the first and last aggregate used) and a `callgraph` in the agent's format:

- Counts are summed per sample type.
- `file` and `line` come from the first profile that reported the frame.
- Frames deeper than `maxDepth` are dropped together with their counts.

The AWS aggregated JSON format is not documented, so this output format is the simulator's own. A range with no retained aggregate returns an empty call graph with the requested start and end, which is also a simulator choice.

## Console

Open **AWS service catalog** and select **Amazon CodeGuru Profiler**. The **Aggregated profiles** panel works as follows:

- It lists the Region's profiling groups through ListProfilingGroups, following `nextToken`.
- It shows the group's latest agent configuration and latest profile time.
- It lists the profile times of the last seven days for the chosen period, 20 per page, with Previous and Next buttons. The seven-day window is fixed when the group or period is chosen, so every page is requested with the window that issued its token.
- It reads the selected aggregate with GetProfile and shows its 50 hottest frames by inclusive sample count.

The profiling group table below the panel creates, edits, tags and deletes groups.

## Verification

- `go test ./internal/aws/catalog -run TestCodeGuruProfiler` covers:
  - wire shapes, including ISO 8601 timestamps;
  - aggregation, retention and paging;
  - refusals without side effects and limits;
  - IAM allow, explicit deny and implicit deny;
  - Region isolation, restart and concurrency;
  - storage faults and rows stored by the previous release.
- `test/e2e/catalog_fixtures/codeguruprofiler.json` runs in `test/e2e/aws_catalog_fixtures.py`.
- `test/e2e/codeguruprofiler_agent.py` drives the agent workflow through the built binary with boto3, including a restart, another Region and a second team. No CI step runs it, so run it by hand: `python -B test/e2e/codeguruprofiler_agent.py` with the pinned boto3 and `dist/tenkacloud-simulator`.
- `formal/CodeGuruProfilerAggregates.tla` is a bounded model with two Regions, two buckets and one token. It checks refused-post rollback, token deduplication, cascade on delete, Region isolation, retained reads and denied reads. It is not a proof of the implementation.
