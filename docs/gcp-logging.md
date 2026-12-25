# Google Cloud Logging

Issue [#372](https://github.com/susumutomita/TenkaCloudSimulator/issues/372). Log entries are written, listed with the Logging query language and deleted here, and they are kept across a restart with `--state`. Sinks, exclusions, log-based metrics, buckets and views are records of the [Google Cloud catalog](gcp-catalog.md): **they do nothing to the entries**. No entry is routed, excluded or counted.

## Which clients connect

The endpoint is `/_simulator/providers/gcp/logging/v2/`. It is the REST mapping of the Cloud Logging API v2; names and members follow the public [discovery document](https://logging.googleapis.com/$discovery/rest?version=v2), revision 20261213. Every request needs the header `X-Simulator-Token`.

REST clients work, for example `google-api-python-client`, or the Python library `google-cloud-logging` when its client is made with `_use_grpc=False`. Clients that use gRPC do not connect: the simulator does not have it.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`entries.write`](https://docs.cloud.google.com/logging/docs/reference/v2/rest/v2/entries/write) | `logging.logEntries.create` |
| [`entries.list`](https://docs.cloud.google.com/logging/docs/reference/v2/rest/v2/entries/list) | `logging.logEntries.list` |
| [`projects.logs.list`](https://docs.cloud.google.com/logging/docs/reference/v2/rest/v2/projects.logs/list) | `logging.logs.list` |
| [`projects.logs.delete`](https://docs.cloud.google.com/logging/docs/reference/v2/rest/v2/projects.logs/delete) | `logging.logs.delete` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method, and any other identity receives `403 PERMISSION_DENIED`.

## Writing entries

```json
{"logName": "projects/tenkacloud-local/logs/app", "resource": {"type": "global"},
 "entries": [{"severity": "ERROR", "jsonPayload": {"message": "Payment failed", "order": 17}}]}
```

- `logName`, `resource` and `labels` of the request serve the entries that have none. The slashes in the ID of a log are written as `%2F`. The simulator adds the label `project_id` to the resource, a timestamp, the time of receipt and an `insertId` where they are missing.
- An entry has `textPayload`, `jsonPayload` or neither. `protoPayload` is refused.
- Two entries with the same timestamp and `insertId` are one, and the first one stays.
- One entry that is not valid stops the whole request. With `partialSuccess` the others are written, and the error tells for each entry what is wrong. `dryRun` writes nothing.
- As in Cloud Logging, entries older than 30 days or more than 24 hours in the future are accepted and never appear. Others can be listed at once, and go after 30 days.

## Finding entries

`entries.list` reads all entries of the project. `resourceNames` is `projects/{project}`; buckets and views cannot be named. `orderBy` is `timestamp asc`, the default, or `timestamp desc`.

`filter` is the [Logging query language](https://docs.cloud.google.com/logging/docs/view/logging-query-language):

- The operators `=`, `!=`, `<`, `<=`, `>`, `>=`, `:` (has), `=~` and `!~` ([RE2](https://github.com/google/re2/wiki/Syntax)), and `:*` for a field that exists.
- `AND`, `OR`, `NOT`, `-` and parentheses. `NOT` binds most, then `OR`, then `AND`, and `AND` can be left out.
- Names of fields, with quotation marks around parts that have special characters: `labels."k8s.io/app"=web`. A field that a `LogEntry` does not have is refused.
- Lists of values: `severity=(ERROR OR ALERT)`. A value alone is looked for in every field.
- Missing fields: a comparison with a missing field of a payload or a missing label is false, even `!=`. Other fields have their default value.
- The functions `log_id("...")` and `source(projects/...)`. **`SEARCH`, `sample`, `cast`, `regexp_extract` and `ip_in_net` are refused.**

Timestamps keep microseconds. Comparisons of texts ignore the case of letters, but the simulator does not normalize Unicode otherwise. As in Cloud Logging, a page can have fewer entries than `pageSize`, or none, and still a `nextPageToken`: the search stopped after some time, and goes on with the token.

## Entries of other services

[Error Reporting](gcp-error-reporting.md) keeps the log `clouderrorreporting.googleapis.com/reported_errors`. Its entries are listed with the others. That log cannot be deleted. No other service of the simulator writes entries yet.

## Limits

An entry (256 KB), its labels (64), a request to write (10 MB) and a filter (20,000 characters) have the documented [limits of Cloud Logging](https://docs.cloud.google.com/logging/quotas). These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Entries of the project | 100,000, and 64 MiB of JSON with 256 bytes for each entry. When there are more, the tenth that was written first is deleted |
| Entries of a request | 10,000 |
| Label | A key of 512 bytes and a value of 64 KiB. Google cuts longer ones; the simulator refuses them |
| `insertId` | 512 bytes |
| Page of a list | 1,000, 50 if none is given; 10 MiB of entries |
| Filter | 500 values, 50 levels, regular expressions of 1,000 instructions |
| Work of a request | 256 MiB of JSON to read or compare, or 10 seconds. Then the page ends |
| Lists at a time | 2; others wait up to 10 seconds, then `503 UNAVAILABLE` |

## What is refused

`entries.tail`, which is a stream, and `entries.copy` receive `501 UNIMPLEMENTED`. So do folders, organizations and billing accounts, saved and recent queries, and links.
