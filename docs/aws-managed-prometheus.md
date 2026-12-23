# Amazon Managed Service for Prometheus

The simulator serves workspaces, rule groups namespaces and alert manager definitions through the pinned botocore 1.41.6 `amp` model (SigV4 service `aps`), and a bounded workspace data plane at the official Prometheus-compatible paths: remote write ingestion, instant queries, and alerting rules evaluated on read. There is no external Prometheus, Alertmanager or notification. Each team keeps its own workspaces, definitions and samples in its SQLite database.

## Operations

| Operation | IAM actions checked | Behaviour |
| --- | --- | --- |
| `CreateWorkspace`, `DescribeWorkspace`, `ListWorkspaces`, `UpdateWorkspaceAlias`, `DeleteWorkspace` | `aps:<Operation>`; `CreateWorkspace` with tags also `aps:TagResource` | Workspaces are `ACTIVE` when created and have no `prometheusEndpoint`. Deleting a workspace deletes its rule groups namespaces, alert manager definition, series and samples in the same transaction. 25 workspaces per Region (documented quota). |
| `CreateRuleGroupsNamespace`, `DescribeRuleGroupsNamespace`, `ListRuleGroupsNamespaces`, `PutRuleGroupsNamespace`, `DeleteRuleGroupsNamespace` | `aps:<Operation>`; create with tags also `aps:TagResource` | The rules file is checked as described below. |
| `CreateAlertManagerDefinition`, `DescribeAlertManagerDefinition`, `PutAlertManagerDefinition`, `DeleteAlertManagerDefinition` | `aps:<Operation>` on the workspace ARN | One definition per workspace. Create answers `ConflictException` (409) when one exists, unless the `clientToken` and data equal the stored ones, in which case it replays. Put, Describe and Delete answer `ResourceNotFoundException` (404) when there is none. Create and Put answer 202 with status `ACTIVE`; Delete answers 202 with an empty body. |
| `TagResource`, `UntagResource`, `ListTagsForResource` | `aps:<Operation>` | Workspaces and rule groups namespaces. |
| `POST /workspaces/{id}/api/v1/remote_write` | `aps:RemoteWrite` | Ingestion, below. |
| `GET` or `POST /workspaces/{id}/api/v1/query` | `aps:QueryMetrics` | Instant query, below. |
| `GET /workspaces/{id}/api/v1/rules`, `GET /workspaces/{id}/api/v1/alerts` | `aps:ListRules`, `aps:ListAlerts` | Rule evaluation on read, below. |

Every other operation of the model (logging and query logging configuration, scrapers, anomaly detectors, resource policies, workspace configuration, default scraper configuration) answers HTTP 501 `UnknownOperationException`. The data-plane paths `query_range`, `series`, `labels`, `label/{name}/values`, `metadata` and the Alertmanager API under `alertmanager/api/v2/` answer HTTP 501 with a Prometheus error body.

Authorization is evaluated on the workspace ARN `arn:aws:aps:<Region>:<account>:workspace/<id>` (or the namespace ARN for namespace operations) before the workspace is read, so a denied caller cannot tell whether a workspace exists. A refused call changes nothing. The IAM actions per operation follow the AWS service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/aps/aps.json`, read 2026-12-10). The data-plane operations are listed in the [Prometheus-compatible API reference](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-APIReference-Prometheus-Compatible-Apis.html). Requests with foreign (non-`TCSIM`) credentials answer 403 `AccessDeniedException`, and requests with `X-Amz-Security-Token` or for an unsupported Region answer 400, on the data plane as on the control plane. Those pages do not document error codes for the data plane; the simulator answers 400 `bad_data`, 403 `AccessDeniedException`, 404 with `X-Amzn-ErrorType: ResourceNotFoundException`, 405, 413, 415, 422 `execution`, 429 and 501 as stated here, and this mapping is the simulator's own.

## Rules files

A rules file has [the Prometheus rules file format](https://docs.aws.amazon.com/prometheus/latest/userguide/AMP-ruler-rulesfile.html): one UTF-8 YAML document with a `groups` list. Groups need unique names; `interval` is a Prometheus duration of at least 30 seconds (the documented minimum evaluation interval) and defaults to one minute. Each rule has exactly one of `record` (a valid metric name) or `alert`, a non-empty `expr`, and on alerting rules optional `for`, `labels` and `annotations`. Unknown keys, `limit`, `query_offset`, group `labels`, `keep_firing_for` and templates (`{{`) in labels or annotations are refused with `ValidationException`, because the evaluator would ignore them. Expressions are stored as written; one the evaluator cannot run is reported on read. The documented 1,000,000-byte file quota is never reached: the catalog limits request bodies to 256 KiB and keeps a namespace in its 64 KiB stored description (`ServiceQuotaExceededException`). The quota of 2,000 rules per workspace is not enforced.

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

Simulator limits: a team stores at most 10,000 series, 250,000 samples and 4 MiB of series labels in total, across all workspaces and Regions (HTTP 429); together they keep a team's sample data near 16 MiB. Samples older than the 150-day default retention are skipped on read and deleted on the next write to any workspace of the team. The ingestion rate and active series quotas are not enforced.

## Queries

`query` evaluates one instant query at `time` (Unix seconds or RFC 3339; default the engine clock) with a 5-minute lookback, and accepts no other parameters (`timeout` and the sample-threshold parameters are refused). The PromQL subset is: number literals; instant vector selectors with `=`, `!=`, `=~` and `!~`, which need one matcher that does not match the empty string; `sum`, `min`, `max`, `avg` and `count` with `by` or `without`; unary minus; and `+ - * /` and comparison operators, with optional `bool`, where at least one side is a scalar. Arithmetic drops the metric name; a comparison filter keeps it. Functions, range vectors, `offset` and `@`, set operators, vector matching, other aggregations, `^` and `%` are refused with HTTP 400 `bad_data`. Results are sorted by label set.

Three simulator limits keep one query or rule from holding the process: the text is at most 4,096 bytes; its regular expressions compile to at most 10,000 instructions together, which only counted repetition such as `.{0,1000}` (about 2,000) can exceed (HTTP 400 `bad_data`); and the search for the series it selects stops after 5 seconds (HTTP 503 `timeout`). A rule over a limit reports health `err`.

## Rules and alerts

`rules` and `alerts` take no parameters. Alerting rules are evaluated on read against the engine clock, with no background task: each group is replayed at multiples of its interval, starting from the first one after the namespace was last written and ending at the engine clock, at most 1,440 evaluations back, so `activeAt` is never earlier than that window. An alert is `firing` once its series has stayed in the result for the rule's `for` duration, otherwise `pending`. Resolved alerts are not listed, and nothing is sent to an alert manager. Recording rules are listed with health `unknown` and are not evaluated, so their series do not exist. A rule outside the PromQL subset reports health `err` with the reason. The group `file` is the namespace name, which is not verified against the service.

## Console

**Service catalog → Amazon Managed Service for Prometheus** keeps the generic workspace and rule groups namespace views and adds a **Prometheus workspace** panel: choose a workspace (all pages of `ListWorkspaces` are read), create, update or delete its alert manager definition, run an instant query and load its alerts.

## Not verified

The end-of-support and deprecation pages were not checked for this service. The order of alerts and groups, the group `file` value, the exact data-plane error bodies and the evaluation alignment of rule groups are the simulator's choices. The SDK flow `test/e2e/amp_workspace.py` is run by hand (`SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/amp_workspace.py` from `test/e2e`), not by CI.
