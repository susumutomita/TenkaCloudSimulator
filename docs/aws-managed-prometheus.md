# Amazon Managed Service for Prometheus

The simulator serves workspaces, rule groups namespaces and alert manager definitions through the pinned botocore 1.41.6 `amp` model (SigV4 service `aps`), and a bounded workspace data plane at the official Prometheus-compatible paths: remote write ingestion, instant and range queries, and recording and alerting rules evaluated on read. There is no external Prometheus, Alertmanager or notification. Each team keeps its own workspaces, definitions and samples in its SQLite database.

## Operations

| Operation | IAM actions checked | Behaviour |
| --- | --- | --- |
| `CreateWorkspace`, `DescribeWorkspace`, `ListWorkspaces`, `UpdateWorkspaceAlias`, `DeleteWorkspace` | `aps:<Operation>`; `CreateWorkspace` with tags also `aps:TagResource` | Workspaces are `ACTIVE` when created and have no `prometheusEndpoint`. Deleting a workspace deletes its rule groups namespaces, alert manager definition, series, samples and rule state in the same transaction. 25 workspaces per Region (documented quota). |
| `CreateRuleGroupsNamespace`, `DescribeRuleGroupsNamespace`, `ListRuleGroupsNamespaces`, `PutRuleGroupsNamespace`, `DeleteRuleGroupsNamespace` | `aps:<Operation>`; create with tags also `aps:TagResource` | The rules file is checked as described below. |
| `CreateAlertManagerDefinition`, `DescribeAlertManagerDefinition`, `PutAlertManagerDefinition`, `DeleteAlertManagerDefinition` | `aps:<Operation>` on the workspace ARN | One definition per workspace. Create answers `ConflictException` (409) when one exists, unless the `clientToken` and data equal the stored ones, in which case it replays. Put, Describe and Delete answer `ResourceNotFoundException` (404) when there is none. Create and Put answer 202 with status `ACTIVE`; Delete answers 202 with an empty body. |
| `TagResource`, `UntagResource`, `ListTagsForResource` | `aps:<Operation>` | Workspaces and rule groups namespaces. |
| `POST /workspaces/{id}/api/v1/remote_write` | `aps:RemoteWrite` | Ingestion, below. |
| `GET` or `POST /workspaces/{id}/api/v1/query` and `/query_range` ([QueryMetrics](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-APIReference-QueryMetrics.html)) | `aps:QueryMetrics` | Instant and range query, below. |
| `GET /workspaces/{id}/api/v1/rules`, `GET /workspaces/{id}/api/v1/alerts` | `aps:ListRules`, `aps:ListAlerts` | The rules and what their last evaluation gave, below. |

Every other operation of the model (logging and query logging configuration, scrapers, anomaly detectors, resource policies, workspace configuration, default scraper configuration) answers HTTP 501 `UnknownOperationException`. The data-plane paths `series`, `labels`, `label/{name}/values`, `metadata` and the Alertmanager API under `alertmanager/api/v2/` answer HTTP 501 with a Prometheus error body.

Authorization is evaluated on the workspace ARN `arn:aws:aps:<Region>:<account>:workspace/<id>` (or the namespace ARN for namespace operations) before the workspace is read, so a denied caller cannot tell whether a workspace exists. A refused call changes nothing. The IAM actions per operation follow the AWS service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/aps/aps.json`, read 2026-12-10). The data-plane operations are listed in the [Prometheus-compatible API reference](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-APIReference-Prometheus-Compatible-Apis.html). Requests with foreign (non-`TCSIM`) credentials answer 403 `AccessDeniedException`, and requests with `X-Amz-Security-Token` or for an unsupported Region answer 400, on the data plane as on the control plane. Those pages do not document error codes for the data plane; the simulator answers 400 `bad_data`, 403 `AccessDeniedException`, 404 with `X-Amzn-ErrorType: ResourceNotFoundException`, 405, 413, 415, 422 `execution`, 429 and 501 as stated here, and this mapping is the simulator's own.

## Rules files

A rules file has [the Prometheus rules file format](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-ruler-rulesfile.html): one UTF-8 YAML document with a `groups` list. Groups need unique names; `interval` is a Prometheus duration of at least 30 seconds (the documented minimum evaluation interval) and defaults to one minute. Each rule has exactly one of `record` (a valid metric name) or `alert`, a non-empty `expr`, and on alerting rules optional `for`, `labels` and `annotations`. Unknown keys, `limit`, `query_offset`, group `labels`, `keep_firing_for` and templates (`{{`) in labels or annotations are refused with `ValidationException`, because the evaluator would ignore them. Expressions are stored as written; one the evaluator cannot run is reported on read. The documented 1,000,000-byte file quota is never reached: the catalog limits request bodies to 256 KiB and keeps a namespace in its 64 KiB stored description (`ServiceQuotaExceededException`). A file that takes a workspace over the quota of 2,000 rules is accepted; the groups over it, in the order the namespaces were created, are not evaluated and their rules report health `err`.

Namespaces stored by the previous release, which only looked for a line starting with `groups:`, still load and can be read, updated and deleted; the rules view skips one that no longer parses and names it in `warnings`.

## Alert manager definitions

The definition is one YAML document with an `alertmanager_config` string and optional `template_files` map ([format](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-alertmanager-config.html)). The configuration needs a root `route` that names a defined receiver, and receivers with unique names. Receivers may only use `sns_configs`: the service documents Amazon SNS as the only supported receiver and rejects others. The documented quotas of 100 templates (entries of `template_files`), 100 inhibition rules and 100 nodes in the routing tree (the root route and every nested route) are enforced with `ValidationException`. The other Alertmanager quotas (alerts, alert payload size, aggregation group size, silences, label set limits) are not enforced. Unknown top-level configuration keys are refused. The 256 KiB request body bound is below the documented 1,000,000-byte file quota, which is therefore never reached. No notification is ever sent, templates are not rendered and SNS topics are not checked.

## Ingestion

`remote_write` takes a snappy-compressed [remote write 1.0](https://prometheus.io/docs/specs/prw/remote_write_spec/) `WriteRequest` with `Content-Encoding: snappy`, `Content-Type: application/x-protobuf` and, if sent, `X-Prometheus-Remote-Write-Version: 0.1.x`. Only float samples are accepted; metadata, exemplars and native histograms are refused, so a Prometheus agent must not send metadata. Following the [quotas page](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP_quotas.html):

- the request is at most 1 MiB ("1 MB"); the simulator also bounds the decoded body to 8 MiB;
- every series needs a metric name; labels must be valid names, non-empty, not repeated, at most 150 per series and at most 7,168 bytes in total ("7 KB");
- samples older than one hour are refused, as are samples older than the series' newest sample by more than the default 60-second out-of-order window; a repeated timestamp is accepted with the same value and refused with another;
- samples more than 10 minutes ahead of the engine clock are refused. AWS documents no future bound; 10 minutes is the default create grace period of Cortex, on which the service is built, and is unverified for this service. Without a bound, one sample far in the future would make every current sample of its series out of order;
- the service does not partially accept requests, and neither does the simulator: a refused request stores nothing.

Simulator limits: a team stores at most 10,000 series, 250,000 samples and 4 MiB of series labels in total, across all workspaces and Regions (HTTP 429); together they keep a team's sample data near 16 MiB. Samples of recording rules have bounds of their own ([below](#recording-rules)) and never take room from written ones. Samples older than the 150-day default retention are skipped on read and deleted on the next write to any workspace of the team. The ingestion rate and active series quotas are not enforced.

## Queries

Every query first has the due [rules](#rules-and-alerts) of the workspace evaluated. `query` evaluates one instant query at `time` (Unix seconds or RFC 3339; default the engine clock) with a 5-minute lookback, and accepts no other parameters (`timeout` and the sample-threshold parameters are refused). The PromQL subset is: number literals; instant vector selectors with `=`, `!=`, `=~` and `!~`, which need one matcher that does not match the empty string; `sum`, `min`, `max`, `avg` and `count` with `by` or `without`; unary minus; and `+ - * /` and comparison operators, with optional `bool`, where at least one side is a scalar. Arithmetic drops the metric name; a comparison filter keeps it. Functions, range vectors, `offset` and `@`, set operators, vector matching, other aggregations, `^` and `%` are refused with HTTP 400 `bad_data`. Results are sorted by label set.

Three simulator limits keep one query or rule from holding the process: the text is at most 4,096 bytes; its regular expressions compile to at most 10,000 instructions together, which only counted repetition such as `.{0,1000}` (about 2,000) can exceed (HTTP 400 `bad_data`); and the search for the series it selects stops after 5 seconds (HTTP 503 `timeout`). A rule over a limit reports health `err`.

`query_range` evaluates the same expressions at `start` and at every `step` up to `end` and answers a `matrix`; a number gives one series without labels. `start` and `end` are Unix seconds or RFC 3339, `step` is a duration such as `30s` or a number of seconds. All of them are required, and no other parameter is accepted. Bounds:

- `end` before `start`, a step below one millisecond, and more than 11,000 steps are refused with HTTP 400 `bad_data`, as [Prometheus does](https://prometheus.io/docs/prometheus/latest/querying/api/#range-queries), as is a range over the documented quota of 95 days;
- a query whose evaluation at all steps would take too much work is refused before it starts, with HTTP 422 `execution`: the work grows with the steps, the operators and the selected series with their labels, and the bound is about three seconds of one core (simulator limit);
- the answer is at most 4 MiB, counted while the points are computed and before the answer is built (HTTP 422 `execution`; simulator limit).

## Rules and alerts

The service evaluates rule groups [at regular intervals](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-Ruler.html). The simulator has no background task for them. Instead, every request that reads a workspace (`query`, `query_range`, `rules`, `alerts` and the [Grafana panel](aws-managed-grafana.md#metrics-panel)) first makes up for the evaluations that became due since the last such request, in time order, and stores what they gave. `PutRuleGroupsNamespace` and `DeleteRuleGroupsNamespace` do the same before they change anything, so the old file is evaluated up to the change. A request that is cancelled meanwhile, or while it waits for another one's evaluations, stores none. Each group is evaluated once at every multiple of its interval on the engine clock, starting with the first one after its namespace was last written; writing the file again, also unchanged, starts its groups and alerts anew.

- Within a group the rules run in the order of the file, and a rule reads what the rules before it have just recorded. A rule that stands before the one it reads from sees the value of the previous evaluation. AWS promises no order between groups; the simulator runs groups that are due at the same time in the order of their creation and of the file.
- An evaluation reads the samples that are stored when it runs. A sample that is written later, with a timestamp before an evaluation that has been made, does not change it.
- At most the newest 1,440 due evaluations of a group are made, so after a longer time without a request the recorded series have a gap. Alerts end at a gap and start again with the next evaluation, so `activeAt` is not earlier.
- The work of one request is bounded. The missed evaluations of all groups may take about three seconds of one core; when they need more, the rest is left out, also as a gap, and the request goes on with the newest evaluation of each group. For those it has the same time again, and a rule that does not fit reports health `err`. All searches for the series of the rules share the 5 seconds of a query.
- When the engine clock goes back, a group pauses: it is evaluated again once the clock passes its last stored evaluation. What it has stored stays.

A rule reports health `unknown` before its first evaluation, `ok`, or `err` with the reason in `lastError`: an expression outside the PromQL subset, `vector contains metrics with the same labelset after applying rule labels` (or `alert labels`), a label AWS would not ingest, or a limit. The other rules of the group go on. A failed evaluation records nothing and ends no alert. A number is one result without labels, as in Prometheus.

`rules` and `alerts` take no parameters. The group `file` is the namespace name, which is not verified against the service.

### Recording rules

A [recording rule](https://prometheus.io/docs/prometheus/latest/configuration/recording_rules/) stores each result under the name in `record`, with the labels of the expression and those in `labels`; an empty value removes a label. The sample has the time of the evaluation. When the rule stops returning a series, the series gets a staleness marker and ends at once for queries. The samples can be read as any other series, by `query`, `query_range`, other rules and the Grafana panel. When a written sample has the same labels and time but another value, the written one counts and the rule reports `duplicate sample for timestamp`.

A team keeps the newest 50,000 recorded samples, for at most 150 days, in at most 2,000 series with 1 MiB of labels, across all workspaces and Regions (simulator limits). The oldest recorded samples make room for new ones, and a series without samples is removed; written samples are never removed for this. A rule that needs more series fails with health `err` and records nothing. There is no operation that deletes recorded samples, as for written ones; deleting the workspace does. After its rule or namespace is gone, a series stays readable and ends five minutes after its last sample, without a marker.

### Alerting rules

An alert is `firing` once its series has stayed in the result for the rule's `for` duration, otherwise `pending`. The duration counts up to the last evaluation that did not fail, so a `pending` alert does not fire while its rule reports `err`. Resolved alerts are not listed, and nothing is sent to an alert manager. The state of the rules of a team, mainly the labels of the active alerts, is at most 8 MiB; a rule over it reports health `err`. The `ALERTS` series that the service [makes for each alert](https://docs.aws.amazon.com/prometheus/latest/userguide/troubleshoot-rule-evaluations.html) are not recorded: read `alerts`.

## Console

**Service catalog → Amazon Managed Service for Prometheus** keeps the generic workspace and rule groups namespace views and adds a **Prometheus workspace** panel: choose a workspace (all pages of `ListWorkspaces` are read), create, update or delete its alert manager definition, run an instant query and load its alerts. Range queries have no form there; the **Metrics panel** of Amazon Managed Grafana draws them, also for recorded series.

## Not verified

The end-of-support and deprecation pages were not checked for this service. The order of alerts and groups, the group `file` value, the exact data-plane error bodies, the error of a range over 95 days and the evaluation alignment of rule groups are the simulator's choices. The SDK flow `test/e2e/amp_workspace.py` is run by hand (`SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/amp_workspace.py` from `test/e2e`), not by CI.
