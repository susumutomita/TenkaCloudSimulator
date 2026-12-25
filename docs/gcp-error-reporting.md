# Google Cloud Error Reporting

The local v1beta1 service accepts ordinary application errors in the configured
global project. Reporting an error writes its original Cloud Logging entry and
updates its derived error group in one SQLite transaction. The project owner can
inspect both APIs, triage a group and remove derived occurrences. Each team runs
its own process, database and token authority.

## Report and inspect an error

Open **Google Cloud → Error Reporting → Error groups**. The API reference
includes an executable `projects.events.report` request with a service,
single-line message and explicit `context.reportLocation.functionName`. Use
**Test Request → Send** on the local endpoint, then refresh the error groups
view. Open the message to read individual occurrences. Change the resolution
status and select **Save status** to update the same group returned by the SDK.

| Native method | Local behavior |
| --- | --- |
| `projects.events.report` | Records one ERROR source log and normally one derived occurrence. The response is an empty JSON object. A muted group receives the source log only. A recurrence reopens a resolved group. |
| `projects.groupStats.list` | Counts matching occurrences, distinct affected users and service versions. Returns first/last occurrence and a representative event. |
| `projects.events.list` | Requires one group ID. Lists its events from newest to oldest. |
| `projects.groups.get` and `update` | Reads or replaces the group's OPEN, ACKNOWLEDGED, RESOLVED or MUTED status and up to five tracking URLs. Its resource name must match the path. |
| `projects.deleteEvents` | Removes derived occurrences in the selected project and resets counts. It preserves source logs and group metadata, and reopens resolved groups. |
| Cloud Logging `entries.list` | Reads the actual `reported_errors` log among the other entries of the project. A `logName` filter selects it. [Cloud Logging](gcp-logging.md) describes the method and its filters. |

The host's GCP provider prefix is `/_simulator/providers/gcp`. Point the Google
discovery client's local `api_endpoint` at the prefix plus
`/clouderrorreporting/` or `/logging/`. With an authenticated local transport,
these ordinary SDK calls read the reporting and logging sides separately:

```python
parent = "projects/tenkacloud-local"
errors.projects().events().report(projectName=parent, body={
    "serviceContext": {"service": "batch", "version": "1"},
    "message": "Batch processing failed",
    "context": {"reportLocation": {"functionName": "prepare", "filePath": "worker.py", "lineNumber": 7}},
}).execute()
groups = errors.projects().groupStats().list(projectName=parent).execute()
log_name = parent + "/logs/clouderrorreporting.googleapis.com%2Freported_errors"
entries = logging.entries().list(body={
    "resourceNames": [parent], "filter": 'logName="' + log_name + '"',
}).execute()
```

## Scope and persistence

The API uses the trusted GCP exercise actor and the persisted project owner.
A different actor or project receives 403. The production IAM permissions for
these operations include `errorreporting.errorEvents.create`, `list` and
`delete`, `errorreporting.groups.list`, `errorreporting.groupMetadata.get` and
`errorreporting.groupMetadata.update`, and
`logging.logEntries.list`. The local authorization boundary is the configured
owner. Organization/folder inheritance, API keys, service enablement, CMEK,
notifications, routed log buckets and non-global location APIs are outside
this implementation. [Google Cloud Error Reporting IAM](https://cloud.google.com/error-reporting/docs/iam)

For a plain message, the simulator derives an opaque group ID from the function
name and the first three letter tokens of the message. It accepts no multi-line
stack traces. Events may have an explicit RFC 3339 timestamp between 30 days
in the past and 24 hours in the future. The source log records the event and
receipt times independently. Requests are bounded to 32 KiB, messages to 8 KiB,
with at most 1,024 retained source entries and 256 distinct groups per project.
Lazy expiry removes source entries and derived occurrences older than 30 days.
Capacity exhaustion returns 429. [Grouping rules](https://cloud.google.com/error-reporting/docs/grouping-errors) · [Official source log](https://cloud.google.com/error-reporting/docs/formatting-error-messages)

Lists accept pages of 1–100 entries (default 20), a documented time-range enum
(default one day), service/version filters, and count/last-seen/created/affected-user
ordering for group statistics. The signed page token binds the query, time
window, read operation and project engine. A mutation or service restart
invalidates it. The persisted events, groups and original logs remain readable
by a new query. Unsupported query options, aggregation buckets and transport
routes return explicit errors. Original logs can be disposed of with the
isolated team's database after shutdown. [Manage group state and delete events](https://cloud.google.com/error-reporting/docs/managing-errors)

The SDK wire shapes come from the GCP Error Reporting v1beta1 discovery
document bundled with the pinned Google API Python client, revision 20260529.
The console follows the public Error Groups workflow. No real Google Cloud
project, sign-in, billing or log ingestion is used for acceptance.
