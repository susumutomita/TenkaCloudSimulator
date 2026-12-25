# Google Cloud Monitoring

Issue [#374](https://github.com/susumutomita/TenkaCloudSimulator/issues/374). Points of user-defined metrics are written, listed, aligned and reduced here, and they are kept across a restart with `--state`. Alerting policies, notification channels and uptime checks are records of the [Google Cloud catalog](gcp-catalog.md): **nothing evaluates a policy, sends a notification or runs a check**. The other services of the simulator write no metrics.

## Which clients connect

The endpoint is `/_simulator/providers/gcp/monitoring/v3/`. It is the REST mapping of the Cloud Monitoring API v3; names and members follow the public [discovery document](https://monitoring.googleapis.com/$discovery/rest?version=v3), revision 20261210. Every request needs the header `X-Simulator-Token`.

A REST client works, for example `google-api-python-client`. Client libraries that use gRPC, such as `google-cloud-monitoring`, do not connect: the simulator does not have gRPC.

## Operations

| Method, after `projects.` | Google IAM permission |
| --- | --- |
| [`timeSeries.create`](https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/projects.timeSeries/create), [`timeSeries.list`](https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/projects.timeSeries/list) | `monitoring.timeSeries.create`, `list` |
| [`metricDescriptors`](https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/projects.metricDescriptors)`.create`, `get`, `list`, `delete` | `monitoring.metricDescriptors.create`, `get`, `list`, `delete` |
| [`monitoredResourceDescriptors`](https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/projects.monitoredResourceDescriptors)`.get`, `list` | `monitoring.monitoredResourceDescriptors.get`, `list` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method, and any other identity receives `403 PERMISSION_DENIED`.

## Writing points

```json
{"timeSeries": [{"metric": {"type": "custom.googleapis.com/shop/orders", "labels": {"shop": "tokyo"}},
                 "resource": {"type": "global"},
                 "points": [{"interval": {"endTime": "2026-12-25T06:00:00Z"}, "value": {"int64Value": "17"}}]}]}
```

- The type of a metric begins with `custom.googleapis.com/`, `external.googleapis.com/` or `workload.googleapis.com/`. Its kind is `GAUGE` or `CUMULATIVE`, and its values are `INT64`, `DOUBLE`, `DISTRIBUTION` or, for a gauge, `BOOL`. Google does not permit the kind `DELTA` and texts in such metrics either.
- The first point of a metric creates its descriptor, unless `metricDescriptors.create` did. A label that the descriptor does not have is refused; `metricDescriptors.create` adds it. Kind and type of the values cannot change.
- The resource is one of the 12 types for user-defined metrics, with all its labels. `project_id` is added.
- A request has up to 200 time series with one point each. Those that cannot be written do not stop the others: the error has a `CreateTimeSeriesSummary`.
- The points of a time series come in the order of time, at least 5 seconds apart, and end at most 25 hours ago and 5 minutes ahead. A cumulative point has the start time of the one before, or a later one when the counter began again.
- `metricDescriptors.delete` also deletes the points of the metric.

## Reading points

`timeSeries.list` returns the points after `interval.startTime` and up to `interval.endTime`, the latest first. `filter` is a [monitoring filter](https://docs.cloud.google.com/monitoring/api/v3/filters) that selects one metric with `metric.type = "..."`. It can also test `metric.labels.KEY`, `resource.type`, `resource.labels.KEY` and `project`, with `=`, `!=`, `:`, the comparisons of numbers, `AND`, `OR`, parentheses and the functions `starts_with`, `ends_with`, `has_substring`, `one_of` and `monitoring.regex.full_match`. `group.id` and `metadata` are refused. A label that a time series does not have counts as empty.

`aggregation` and `secondaryAggregation` serve every aligner but `ALIGN_PERCENT_CHANGE`, every reducer, and groups by labels of the metric and the resource. Each is refused where the [reference](https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/projects.alertPolicies#Aggregation) does not allow it for the kind of the metric or the type of its values. The public documents leave some details open. The simulator does this:

- Alignment periods end at `interval.endTime` and at whole periods before it. The first one can begin before `interval.startTime`.
- `ALIGN_DELTA` and `ALIGN_RATE` take a counter as growing evenly between two points. A counter whose value falls has begun again. A distribution counts in full for the period of its later point.
- Percentiles of numbers lie between the two nearest values. Those of a distribution take the values of a bucket as evenly spread.
- Standard deviations are those of the whole population.
- Results are computed with doubles, so whole numbers above 2^53 are rounded. Points that are listed without aggregation are exact.

## Limits

The numbers above, 30 labels for a metric, 1,024 bytes for the value of a label, 200 buckets for a distribution and 100,000 points for a page are documented [limits of Cloud Monitoring](https://docs.cloud.google.com/monitoring/quotas), and points go after 24 months. These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Metric descriptors | 500 |
| Time series | 1,000. A new one takes the place of one without a point for 24 hours; if there is none, it is refused with `429 RESOURCE_EXHAUSTED` |
| Points of all time series | 100,000, and 64 MiB with 64 bytes for each point. When there are more, the oldest tenth is deleted |
| Request body | 4 MiB; 256 KiB for a descriptor |
| Filter | 8 KiB, 500 comparisons, 50 levels |
| Fields of a grouping | 50 |
| Alignment period | 60 seconds to 104 weeks, in whole seconds, and 20,000 periods in the interval |
| Reply | About 10 MiB, then `nextPageToken` |
| Work of a request | 256 MiB to read or compute, then `429 RESOURCE_EXHAUSTED`; 10 seconds, then `504 DEADLINE_EXCEEDED` |
| Lists at a time | 2; others wait up to 10 seconds, then `503 UNAVAILABLE` |

## What is refused

- `501 UNIMPLEMENTED`: `timeSeries.query` (MQL, which Google has deprecated), `timeSeries.createService`, groups, snoozes, services and SLOs. PromQL is not served.
- `400 INVALID_ARGUMENT`: exemplars of distributions, and metrics of Google or Prometheus. The simulator has no built-in metrics, so `metricDescriptors.list` returns only those that were created here.
