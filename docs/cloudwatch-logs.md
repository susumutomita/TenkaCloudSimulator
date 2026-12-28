# CloudWatch Logs: bounded native API

> Integration status (2026-11-05): See the
> [service backlog acceptance record](acceptance/backlog-services.md) for the
> integrated scope and required gates. Branch-specific status, receipts,
> model/control counts and E2E totals below are historical records of their
> named inputs. They do not establish the current integration's final CI
> or merge status.

For the separate native custom metric ingestion and statistics workflow, see
[CloudWatch custom metrics](cloudwatch-metrics.md).

This increment adds CloudWatch **Logs**, not CloudWatch metrics or alarms. Its API
and console use provider-owned SQLite tables. [Lambda functions](#lambda-functions)
write their output here. It does not provision an agent or claim visual
parity with an authenticated AWS console. The Cloudscape console calls the same
existing seven native operations; DeleteLogStream and the retention operations are additionally available through native SDK/API as SDK clients.

## Native protocol and supported operations

Use the authenticated AWS provider root endpoint, JSON 1.1 POST, and
`X-Amz-Target: Logs_20140328.<operation>`. The signing service is `logs`. Only
dummy `TCSIM` credentials or unsigned simulator requests are accepted, alongside
the local/team access token. Real AWS credential keys and session-token headers are rejected; dummy
signature bytes are routing data, not real AWS authentication. Region comes from the trusted Gateway's regional scope and must be one
of the simulator's four supported regions.

| Operation | Request subset | IAM resource |
| --- | --- | --- |
| CreateLogGroup | logGroupName, optional logGroupClass=STANDARD | group ARN |
| DescribeLogGroups | logGroupNamePrefix, logGroupClass=STANDARD, limit, nextToken | `*` |
| DeleteLogGroup | logGroupName | group ARN |
| DeleteLogStream | logGroupName, logStreamName | stream ARN |
| PutRetentionPolicy | logGroupName, retentionInDays | group ARN |
| DeleteRetentionPolicy | logGroupName | group ARN |
| CreateLogStream | logGroupName, logStreamName | stream ARN |
| DescribeLogStreams | logGroupName, logStreamNamePrefix, orderBy, descending, limit, nextToken | group ARN |
| PutLogEvents | logGroupName, logStreamName, logEvents, optional ignored sequenceToken | stream ARN |
| GetLogEvents | logGroupName, logStreamName, startTime, endTime, startFromHead, limit, nextToken, unmask=false | stream ARN |

Group IAM resource is `arn:aws:logs:<region>:000000000000:log-group:<name>`;
stream resource appends `:log-stream:<stream>`. DescribeLogGroups returns both
`logGroupArn` without a suffix and the legacy `arn` ending in `:*`. IAM uses the
service authorization reference's resource form. The existing limited identity
policy evaluator applies; tags/conditions, resource policies, cross-account
access and full AWS IAM are not implemented. Permission errors remain distinct
from database/policy infrastructure failures. Pagination reauthorizes every call.

Unknown operations return 501. Unsupported fields, nulls, duplicate keys and
incorrect field types return an explicit InvalidParameterException. Resource
absence/duplicates return AWS-style 400 ResourceNotFoundException or
ResourceAlreadyExistsException; explicit IAM denial returns 403; internal state
failures return a sanitized 500 ServiceUnavailableException. Successful create
and delete operations return an empty HTTP 200 body.

## Delete a stream

DeleteLogStream removes the named stream and its events in one SQLite transaction.
The group, siblings and other regions remain unchanged. Missing groups/streams
return ResourceNotFoundException (400); success is HTTP 200 with an empty body.
Authorization uses `logs:DeleteLogStream` on the exact stream ARN before checking
existence. Strict field/name admission and the existing four-region scope apply.
A recreated name gets a new generation and rejects previous event cursors.
Stored-byte/event/stream quota is released immediately. SQL/cascade failures or
cancellation roll back and do not acknowledge deletion. Host-owned SQL damage is
reported as a sanitized 500, not as a missing resource or successful cleanup.

This addition has no new service dependency or console button. Metrics/alarms
remain unsupported. AWS's general rate limits and concurrent-update error taxonomy are not simulated.

Primary contracts checked 2026-11-10:
[DeleteLogStream](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_DeleteLogStream.html)
and [Logs IAM actions/resources](https://docs.aws.amazon.com/service-authorization/latest/reference/list_logs.html).

## Ingestion and retrieval

Minimal local SDK example (the token stays in its private file; dummy AWS
credentials are deliberate):

```python
import time
from pathlib import Path
import boto3
from botocore.config import Config

token = Path("simulator-token").read_text().strip()
logs = boto3.client("logs", endpoint_url="http://127.0.0.1:14566",
                    region_name="us-east-1", aws_access_key_id="TCSIMLOCAL",
                    aws_secret_access_key="dummy",
                    config=Config(retries={"max_attempts": 0}))
logs.meta.events.register("before-sign", lambda request, **kwargs:
                          request.headers.add_header("X-Simulator-Token", token))
logs.create_log_group(logGroupName="/aws/example")
logs.create_log_stream(logGroupName="/aws/example", logStreamName="application")
logs.put_log_events(logGroupName="/aws/example", logStreamName="application",
                    logEvents=[{"timestamp": int(time.time() * 1000),
                                "message": "Hello from the local simulator"}])
page = logs.get_log_events(logGroupName="/aws/example",
                           logStreamName="application", startFromHead=True)
assert page["events"][0]["message"] == "Hello from the local simulator"
logs.delete_log_group(logGroupName="/aws/example")
```

Group names use the AWS ASCII character set and cannot start with `aws/` (the
usual `/aws/` prefix is valid). Stream names contain 1–512 Unicode characters and
exclude `:`, `*` and, as a documented simulator restriction, NUL. Groups are
STANDARD. KMS, tags, deletion protection, other
classes, identifiers/ARN selectors, linked accounts, data protection/unmask,
filters, subscriptions, Insights queries and exports are rejected or unsupported.

PutLogEvents accepts 1–10000 events, at most 1048576 bytes calculated as UTF-8
message bytes plus 26 bytes per event. Each message is nonempty. Events within a
batch must be chronological. Events older than 14 days or more than two hours in
the future are individually rejected with `rejectedLogEventsInfo`; valid events
are inserted atomically and may span at most 24 hours. Events that are already
older than the [retention](#retention) of the group are left out in the same way,
with `expiredLogEventEndIndex`. The deprecated
sequenceToken is ignored, including intentionally incorrect tokens. Repeating a
batch therefore inserts duplicates, matching current AWS behavior. The entire
request fails without inserting valid events if structural/order/size/span,
storage quota or SQL errors occur.

GetLogEvents uses inclusive startTime and **exclusive** endTime. Stored ingestion
time is returned unchanged on subsequent reads/restarts. Selection is by event
time then persistent insertion ID; responses present the selected page in
ascending chronological order. startFromHead=false selects the latest page.
Each page is bounded by 10000 events and 1 MiB including local 26-byte overhead.
Forward/backward cursors point beyond the selected page; a forward cursor
requires startFromHead=true. An exhausted direction returns the same token,
including empty pages. A forward token can observe later events beyond its
ordering boundary. Reversing after an empty boundary page includes the first/last
boundary event. A subsequently ingested event before that boundary requires
a fresh query. This is an ordering cursor, not a snapshot or live-tail stream.

Tokens expire 24 hours after issuance. A page that advances issues new tokens;
an exhausted direction preserves the input token and its existing expiry. They bind the query's region,
resource names, time filters, stream generation and direction using a
database-specific persisted HMAC key. Changing the page limit is permitted;
changing query filters is not. Tokens survive restart but cannot be reused in
another team's database or against a deleted/recreated stream. Group/stream
listings use name order (or LastEventTime with stream-name tie breaking).
Concurrent mutations between listing pages are not a snapshot. Local stream
event metadata updates immediately; AWS LastEventTime metadata can be eventual.

Local per-database quotas are 100 groups, 1000 streams, 100000 events and 64 MiB
message storage. These are simulator bounds, not AWS account quotas. JSON
transport is capped at 8 MiB to allow escaped messages in a valid 1 MiB batch.
DeleteLogGroup atomically cascades all streams/events, including rollback if a
database failure occurs. Team isolation requires separate process/database/token
authorities; selecting a principal is not tenant authentication.

## Integration handoff and validation

`NewCloudWatchLogsStore(db)` owns schema/key initialization. Its HTTP method takes
`(writer, request, region, authorize func(action, resource string) error)`;
the Gateway owns identity resolution and IAM decision headers. `CreateGroupTx`
and `DeleteGroupTx` use a caller's short SQL transaction. A future CloudFormation
adapter must maintain its own ownership claims and reject cross-adoption; these
methods alone do not implement a CloudFormation resource.

Focused tests cover restart/order/cursor convergence, scoped/expired/stale
tokens, timestamp rejection, atomic insert/delete faults, regional boundaries,
strict JSON and infrastructure error preservation. The lifecycle model abstracts
SQL atomicity, time and bytes; it is not a refinement proof. Actual binary SDK,
two-team, UI, source coverage, license and registered formal gates are required
at integration. Until they run, source presence is not a completion claim.

## Sources and reuse

Current AWS references: [PutLogEvents](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_PutLogEvents.html),
[GetLogEvents](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_GetLogEvents.html),
[DescribeLogGroups](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_DescribeLogGroups.html),
[DescribeLogStreams](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_DescribeLogStreams.html),
[CreateLogGroup](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_CreateLogGroup.html),
[CreateLogStream](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_CreateLogStream.html),
[DeleteLogGroup](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_DeleteLogGroup.html),
[service authorization](https://docs.aws.amazon.com/service-authorization/latest/reference/list_logs.html).

The former selected wire-shape/lifecycle adaptation is historical / superseded
(`metadataHistorical`), with its pinned MIT source and full existing license retained.
Current code explicitly projects protocol values, including optional zero indices
and timestamps, admits group/stream creation from one transactional catalog snapshot,
and plans a chronological accepted event window without mutating the input batch.
Existing schema, checked SQL writes, ingestion timestamps, HMAC/cursors and read SQL
remain provider-owned and unchanged by this replacement. Kumo is a useful
registry/protocol/SDK-endpoint/service-wiring design reference, not an adopted engine;
this is not clean-room, authorship, legal or whole-CI certification. Kumo's retrieval-time ingestion timestamps, random
nonconverging page tokens and inclusive endTime were not copied. LocalStack's
archived Apache source was reviewed; its moto-backed Python implementation was
not imported. Exact paths, revisions and changes are recorded in
`third_party/kumo-cloudwatch-logs.json`.

The public [log group/stream console guide](https://docs.aws.amazon.com/AmazonCloudWatch/latest/logs/Working-with-log-groups-and-streams.html)
was checked again on 2026-12-23 for the names and the order of the pages:
**CloudWatch → Log management → log group → log stream → events**. The
breadcrumbs follow this order, and each item leads back to its page. In a new
tab, the item of a group or a stream opens the list of log groups.

- **Log management** lists the log groups.
- A **log group** page shows its ARN, creation time, class and retention,
  and lists its log streams.
- The **events** page shows at most 100 events of a stream at a time, the oldest
  first. A closed row runs the lines of its message together on one line. Open
  the row to read the whole message and its ingestion time.
- **Time range** takes a relative or an absolute range in UTC, to the second.
  GetLogEvents applies it to the whole stream, also for **Next events**. A
  relative range starts from the time of the request; refresh to move it.
- **Filter the shown events** finds exact text in the shown page only. It sends
  no request. Filter patterns and a search across streams are not supported.

Text mode and local time zones are UI gaps. No authenticated AWS screen was
accessed, so pixel/layout identity has not been verified. The explicit ingestion
helper is labeled simulator-only and does not invent an AWS console flow.
The [browser embedding build](../tools/console/README.md#optional-browser-embedding-build)
uses the same component and leaves out the controls that write.
At a narrow viewport the event table scrolls inside its own container; the page
itself does not overflow. Message columns retain a readable minimum width.

## Retention

[`PutRetentionPolicy`](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_PutRetentionPolicy.html)
takes the days that AWS lists, from 1 to 3653. `DescribeLogGroups` and the console
show them, and a group without a policy keeps its events. The simulator removes
older events when it starts and then every minute; AWS usually needs up to 72
hours. The age counts from the timestamp of the event. Empty log streams stay.

## Log groups of a CloudFormation stack

`AWS::Logs::LogGroup` takes `LogGroupName`, `RetentionInDays` and the class
`STANDARD`. Without a name the stack makes one. `Ref` is the name, and
`Fn::GetAtt` has `Arn`, which ends in `:*` as on AWS. The caller needs
`logs:CreateLogGroup`, `logs:PutRetentionPolicy` when it sets the days, and
`logs:DeleteLogGroup`. A stack refuses a name that exists, and deletes its group
with all events. The name identifies a group, so this includes a group that
somebody, or a run of a function, created again under it. Tags, KMS keys, data protection and other properties are refused.

## Lambda functions

Every run of a [Lambda function](lambda.md) writes what it printed, whatever
started it. The log needs the permissions of the execution role, as on AWS:

- `logs:CreateLogGroup` while the group does not exist
- `logs:CreateLogStream` while the stream does not exist
- `logs:PutLogEvents`

Without them the function runs in the same way and has no log. The group is
`/aws/lambda/<function>`, or the `LogGroup` of the function's `LoggingConfig`.
One stream holds one revision of the function for one day and one process of the
simulator: `<year>/<month>/<day>/[$LATEST]<32 digits>`, and
`<year>/<month>/<day>/<function>[$LATEST][<32 digits>]` in a
[group that the function names](https://docs.aws.amazon.com/lambda/latest/dg/monitoring-cloudwatchlogs-loggroups.html).

The events are `START`, one event for each line that is not empty, `END` and
`REPORT` in the text format. They are written when the run ends:

- Standard output comes before standard error, and both have the time of the end.
- `REPORT` has no `Max Memory Used`, because the simulator does not measure it.
- An exception adds `[ERROR] <type>: <message>` without its traceback.
- A run at its time limit adds `Task timed out after … seconds`.
- A run also ends when its caller stops waiting, for example API Gateway after 29
  seconds. The log then has `Simulator: the caller stopped waiting after … seconds`.
  On AWS the function goes on.
- A run has at most its first 1,000 lines and 64 KiB; one more event says so.

All functions together keep their newest 20,000 events, 16 MiB and 200 streams,
which leaves most of the store to the team. They create groups only while the
simulator has fewer than 50. When CloudWatch Logs is delegated to another backend,
functions have no log. As on AWS, a function whose role lacks a permission has no
log and nothing tells why. Any other log that cannot be stored is a line in the
output of the simulator. It never changes the answer of the function.

## Integration and validation boundary

This slice normally incorporates main `fcf8e702b45953cdeeba49883a238e638af725e8`
into the existing public PR407 ancestry. It retains the separate Azure/GCP
providers, authenticated actor mapping, raw provider paths, startup/logout and
all existing AWS services. The registry preserves all eighteen main models and
ninety-four required sensitivity controls and adds only CloudWatchLogsLifecycle
and CloudWatchLogsViewEpoch: twenty models and one hundred and one controls in total.
Those bounded abstractions do not prove Go, SQLite, token cryptography, HTTP
parsing or complete AWS console fidelity.

The protocol reference retains all sixty-one main OpenAPI operation IDs and
adds seven named Logs root-POST examples with typed request schemas and required
JSON1.1 target/service headers. Capabilities expose exactly seven native Logs
operations. Metrics/alarms remain unsupported.

All twenty-six main mandatory Conformance method bodies remain unchanged; the
Logs SDK and console wrappers add two mandatory cases. The original Logs SDK,
console, native tests and both finite model inputs remain present. Historical
PR407 validation applies to its recorded source only. Current-main integration
requires canonical asset generation, whole-module race/vet/build and both
unchanged ninety-percent coverage floors from one fresh profile, full twenty-eight
case E2E/start, exact-head twenty-model/one-hundred-and-one-control validation, cross
builds and accessibility review. None of those new-head runtime results is
inferred from the source merge. At the initial source checkpoint, generated
JavaScript and bundle metadata retain the main baseline pending canonical build.

This work introduces no new Kumo engine, copied upstream implementation or
runtime dependency. Existing pinned MIT attribution and license remain intact.

## Host-owned database fault boundary

Pure SQLite `BEFORE INSERT ... SELECT RAISE(IGNORE)` can return no Exec error
without inserting a row. A native regression reproduced the old false200 for
group/stream writes and a partly retained event batch. The implementation now
requires exactly one affected row for each group/stream/event insert and rolls
back the complete operation if any acknowledgment is missing. Public HTTP errors
remain sanitized ServiceUnavailableException500, distinct from IAM denial. A nil
database passed to the trusted Go constructor returns a configuration error.

The real SQLite fixtures cover all three insert frames, a second-event batch
rollback, exact existing graph preservation, successful repaired retries and
owned-only cleanup. They do not delete a BEFORE trigger's target row or rely on
undefined BEFORE UPDATE/DELETE behavior. These are host-owned DB fault tests,
not a claim that HTTP callers can install SQL triggers or a proof against all
host/filesystem/trigger tampering. SQL/driver fault semantics remain outside the
finite lifecycle model; native regression evidence is separate.
