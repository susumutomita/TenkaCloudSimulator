# Amazon EventBridge

The simulator keeps custom event buses, rules and targets in the team's SQLite database, matches `PutEvents` entries against the rules of a bus and delivers matched events inside the process. Thirty of the 57 operations of the pinned model (`events` 2015-10-07, botocore 1.41.6) are implemented; the other 27 return HTTP 501 `UnknownOperationException`. State belongs to one Region of the local account `000000000000` and survives a restart.

## Routing

| Step | What the simulator does |
| --- | --- |
| PutEvents | Takes at most 10 entries (the model's limit). Every entry needs `Source`, `DetailType` and `Detail` (a JSON object); `DetailType` is at most 128 characters. An invalid entry fails on its own with `ErrorCode` `InvalidArgument` or `MalformedDetail`; valid entries of the same request are still routed. `EventBusName` is required and must name a custom bus; `TraceHeader` and `EndpointId` are refused. The request body limit of the simulator (256 KiB) bounds entry and request size. |
| Matching | Each valid entry becomes the standard event object (`version`, `id`, `detail-type`, `source`, `account`, `time`, `region`, `resources`, `detail`) and is matched against every `ENABLED` rule of its bus. A `DISABLED` rule never routes. |
| Delivery | For each matched rule, each target is delivered in the same SQLite transaction as the request. A queue target really receives a message (`ReceiveMessage` returns it). A bus target receives the event unchanged and routes it again. |
| Record | Every attempt is stored as `DELIVERED` or `FAILED` with the reason. A failed attempt is never reported as delivered and never writes a message. |
| Atomicity | If storage fails, or one request would need more than 2000 delivery attempts, the request fails and nothing is published and nothing is recorded. |

Delivery attempts are listed, newest 100 first, at `GET /_simulator/v1/events/{region}/deliveries` (operator token only) and in the console panel of the service. The newest 1000 records per Region are kept.

## Event patterns

PutRule, CreateArchive, UpdateArchive and TestEventPattern accept this subset of the [content filtering operators](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-event-patterns-content-based-filtering.html) and refuse everything else with `InvalidEventPatternException`, so a stored pattern is never silently ignored.

| Form | Meaning |
| --- | --- |
| nested object | The same object in the event. An event array of objects matches when any element does. |
| `[a, b]` | Alternatives (OR). All fields of a pattern must match (AND). An event array matches when any element matches. |
| `"x"`, `1`, `true`, `null`, `""` | Exact value. Strings are case sensitive. Numbers compare as binary64 (`150` matches `150.0`). `null` does not match `""`. |
| `{"prefix": "x"}`, `{"suffix": "x"}` | String prefix or suffix. |
| `{"equals-ignore-case": "x"}` | Case-insensitive string equality. |
| `{"anything-but": x}` | `x` is a string, a number, or a list of strings or of numbers. The field must exist. |
| `{"numeric": [op, n]}` or `[lower, n, upper, n]` | `op` is `=`, `<`, `<=`, `>` or `>=`. A range is a lower bound then an upper bound. Only numbers within +/-2^53 are accepted, and event values outside it never match. |
| `{"exists": true}`, `{"exists": false}` | Presence of the field. A missing parent object matches `exists: false` leaves. |

Refused: `$or`, `cidr`, `wildcard`, the nested forms of `prefix`, `suffix` and `anything-but`, more than 100 values in one array, nesting deeper than 10 objects and patterns over 2048 characters.

## Targets

PutTargets accepts `Id`, `Arn`, `Input`, `InputPath` and `InputTransformer` only, at most 10 per request and 5 per rule. The target ARN must be a Standard SQS queue (`arn:aws:sqs:{region}:000000000000:{name}`, no FIFO) or another custom event bus of the same Region and account (`arn:aws:events:{region}:000000000000:event-bus/{name}`); a rule cannot target its own bus. Any other ARN (Lambda, SNS, Kinesis, Step Functions, CloudWatch Logs, API destinations) and any other member (`RoleArn`, `DeadLetterConfig`, `RetryPolicy`, `SqsParameters` and so on) is refused with HTTP 400 and nothing is stored. Target existence is not checked when a target is added; a missing queue makes that delivery `FAILED`.

| Member | Behavior at delivery |
| --- | --- |
| none | The whole event as JSON. |
| `Input` | The JSON text as given. |
| `InputPath` | The JSON encoding of the value at the path. Paths use dot notation from `$`, with optional `[n]` indexes. A path that does not resolve makes the delivery `FAILED`. |
| `InputTransformer` | `InputTemplate` must be a JSON object or array. `<name>` placeholders refer to `InputPathsMap` keys (at most 100) or to `aws.events.rule-arn`, `aws.events.rule-name`, `aws.events.event.ingestion-time`, `aws.events.event` and `aws.events.event.json`. Outside a string a placeholder becomes the value's JSON; inside a string it becomes the string (other values as JSON text without double quotes). The result must be valid JSON, or the delivery is `FAILED`. A variable that does not resolve makes the delivery `FAILED`. |

Bus targets refuse the input members. Forwarding stops after three buses and never re-enters a bus the event already visited; those attempts are recorded as `FAILED`.

Because the simulator has no resource policies, delivery requires the identity that called PutEvents to be allowed `sqs:SendMessage` on the queue, or `events:PutEvents` on the target bus; otherwise the attempt is `FAILED` with `AccessDenied`. This is stricter than AWS and mirrors the SNS to SQS fanout.

## Other operations

RemoveTargets, ListTargetsByRule and ListRuleNamesByTarget work on the stored targets (`Limit` and `NextToken` page the results; a rule has at most 5 targets). DeleteRule is refused with `ValidationException` while a rule has targets. Tagging works on rules and event buses.

## Not implemented

- Scheduled rules: `ScheduleExpression` is refused (AWS supports it only on the default bus, and the engine has no timer). Nothing fires except through PutEvents.
- The default event bus and partner event buses; every operation requires a custom bus name or ARN.
- API destinations, connections that call endpoints (connections are stored as configuration and reported `AUTHORIZED` without contact), partner event sources, endpoints, and the Pipes, Scheduler and Schemas services.
- Archives store configuration only: no event is archived, `StartReplay` and the other replay operations return 501.
- Dead-letter queues, retry policies and managed rules.

## Decisions that are not sourced from an official page

These were chosen locally and are not verified against AWS:

- The per-request entry count (10) follows the botocore model of PutEvents; the quota page lists 1 to 100 for the newer bus type.
- The 256 KiB request body limit stands in for the entry-size limit; the size formula of the PutEvents page (UTF-8 bytes of source, detail type, detail and resources, plus 14 for time) is not applied separately.
- The error codes of a failed entry (`InvalidArgument`, `MalformedDetail`), the use of `InvalidEventPatternException` for an invalid test event, and the text of messages.
- `anything-but` on an event array matches when no element is excluded.
- RemoveTargets of an unknown target Id succeeds without a failed entry.
- A rule limit of 100 per bus is kept from the existing specification; the quota page lists 300 for Classic buses.
- The default page size of ListTargetsByRule and ListRuleNamesByTarget is 100, the model's maximum.
- How an unresolved `InputPath` or transformer variable behaves in AWS; the simulator fails that delivery.
- The IAM resource ARN of ListRuleNamesByTarget is the event bus ARN.
- SQS message bodies are the JSON text with keys in sorted order.
