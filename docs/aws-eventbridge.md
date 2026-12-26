# Amazon EventBridge

The simulator keeps custom event buses, rules and targets in the team's SQLite database, matches `PutEvents` entries against the rules of a bus and delivers matched events inside the process. Thirty of the 57 operations of the pinned model (`events` 2015-10-07, botocore 1.41.6) are implemented; the other 27 return HTTP 501 `UnknownOperationException`. State belongs to one Region of the local account `000000000000` and survives a restart.

## Routing

| Step | What the simulator does |
| --- | --- |
| PutEvents | Takes at most 10 entries (the model's limit). Every entry needs `Source`, `DetailType` and `Detail` (a JSON object); `DetailType` is at most 128 characters. An invalid entry fails on its own with `ErrorCode` `InvalidArgument` or `MalformedDetail`; valid entries of the same request are still routed. `EventBusName` is required and must name a custom bus; `TraceHeader` and `EndpointId` are refused. The simulator's own request body limit of 256 KiB applies, which is stricter than the current PutEvents page (an entry plus all others under 1 MB in total): a larger request is refused with HTTP 400 and nothing is published. The size formula of that page is not applied separately. |
| Matching | Each valid entry becomes the standard event object (`version`, `id`, `detail-type`, `source`, `account`, `time`, `region`, `resources`, `detail`) and is matched against every `ENABLED` rule of its bus. A `DISABLED` rule never routes. |
| Delivery | For each matched rule, each target is delivered in the same SQLite transaction as the request. A queue target really receives a message (`ReceiveMessage` returns it). A response plan of [Incident Manager](aws-incident-manager.md#eventbridge-rules) starts an incident. A bus target receives the event unchanged and routes it again on that bus, but only one hop: as in AWS, an event received from a sender bus is not routed to a third bus, and that attempt is recorded as `FAILED`. |
| Record | Every attempt is stored as `DELIVERED` or `FAILED` with the reason. A failed attempt is never reported as delivered and never writes a message. |
| Atomicity | If storage fails, or one request would need more than 2000 delivery attempts, the request fails and nothing is published and nothing is recorded. |

Delivery attempts are listed, newest 100 first, at `GET /_simulator/v1/events/{region}/deliveries` (operator token only) and in the console panel of the service. The newest 1000 records per Region are kept.

## Event patterns

PutRule, CreateArchive, UpdateArchive and TestEventPattern accept this subset of the [content filtering operators](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-event-patterns-content-based-filtering.html) and refuse everything else with `InvalidEventPatternException`, so a stored pattern is never silently ignored.

| Form | Meaning |
| --- | --- |
| nested object | The same object in the event. An event array of objects matches when one element matches every field of the nested pattern, including objects inside nested arrays. An `exists: false` leaf below such an array is checked as [event-ruler](https://github.com/aws/event-ruler) checks it: only against the element chosen by the value matches of keys that sort before it by flattened path (`items.code` before `items.color`, `items.meta-x` before `items.meta.k`), and, while no such match has chosen an element, the key counts as present if any element has it. So `{"items": {"color": [{"exists": false}]}}` does not match `{"items": [{"code": "a"}, {"code": "b", "color": "red"}]}`, `{"items": {"code": ["a"], "color": [{"exists": false}]}}` does, and `{"items": {"tier": [1], "color": [{"exists": false}]}}` does not match `{"items": [{"tier": 1}, {"tier": 2, "color": "red"}]}` because `color` is checked before `tier` chooses an element. A scalar, null or an array that holds no object has no field below it, so only the `exists: false` leaves of the nested pattern match there (an event with `"status": "PAID"` has no `status.x` field); beside an object in the same array, a scalar adds no field. |
| `[a, b]` | Alternatives (OR). All fields of a pattern must match (AND). An event array matches when any element matches; nested arrays are flattened at any depth, so `["x"]` matches `[["x"]]`. |
| `"x"`, `1`, `true`, `null`, `""` | Exact value. Strings are case sensitive. Numbers compare as binary64 (`150` matches `150.0`). `null` does not match `""`. |
| `{"prefix": "x"}`, `{"suffix": "x"}` | String prefix or suffix. |
| `{"equals-ignore-case": "x"}` | Case-insensitive string equality. |
| `{"anything-but": x}` | `x` is a string, a number, or a list of strings or of numbers. The field must exist. An event array matches when at least one element is not excluded. |
| `{"numeric": [op, n]}` or `[lower, n, upper, n]` | `op` is `=`, `<`, `<=`, `>` or `>=`. A range is a lower bound then an upper bound. Only numbers within +/-2^53 are accepted, and event values outside it never match. |
| `{"exists": true}`, `{"exists": false}` | Presence of a leaf field. An object value is not a leaf, and neither is an array that holds only objects (Ruler treats an array's objects as the field's value), so both count as absent. A missing parent object matches `exists: false` leaves. An empty array holds no leaf: inside an array of objects it counts as absent, in the element being matched and in the other elements alike, as event-ruler 2.3.0 treats it; elsewhere it counts as present. The documentation does not say how the service treats an empty array. |

Refused: `$or`, `cidr`, `wildcard`, the nested forms of `prefix`, `suffix` and `anything-but`, more than 100 values in one array, nesting deeper than 10 objects and patterns over 2048 characters.

Rules stored by an earlier release may use operators that are now refused (`wildcard`, `cidr`, `$or`). They still load, can be described, listed and deleted, and never break the bus: an event that reaches such a rule is not evaluated, and each of its targets gets a `FAILED` record saying so, while the other rules of the bus keep routing.

## Targets

PutTargets accepts `Id`, `Arn`, `Input`, `InputPath` and `InputTransformer` only, at most 10 per request and 5 per rule. The target ARN must be a Standard SQS queue (`arn:aws:sqs:{region}:000000000000:{name}`, no FIFO), another custom event bus of the same Region and account (`arn:aws:events:{region}:000000000000:event-bus/{name}`), or a response plan of Incident Manager (`arn:aws:ssm-incidents::000000000000:response-plan/{name}`); a rule cannot target its own bus. Any other ARN (Lambda, SNS, Kinesis, Step Functions, CloudWatch Logs, API destinations) and any other member (`RoleArn`, `DeadLetterConfig`, `RetryPolicy`, `SqsParameters` and so on) is refused with HTTP 400 and nothing is stored. Target existence is not checked when a target is added; a missing queue or response plan makes that delivery `FAILED`. A response plan also needs `ssm-incidents:StartIncident` of the caller of PutTargets, and one PutEvents request makes at most [50 starts of incidents](aws-incident-manager.md#starting-an-incident).

| Member | Behavior at delivery |
| --- | --- |
| none | The whole event as JSON. |
| `Input` | The JSON text as given. |
| `InputPath` | The JSON encoding of the value at the path. Paths use dot notation from `$`, with optional `[n]` indexes. A path that does not resolve makes the delivery `FAILED`. |
| `InputTransformer` | `InputTemplate` must be a JSON object or array. `<name>` placeholders refer to `InputPathsMap` keys (at most 100) or to `aws.events.rule-arn`, `aws.events.rule-name`, `aws.events.event.ingestion-time`, `aws.events.event` and `aws.events.event.json`. Outside a string a placeholder becomes the value's JSON; inside a string it becomes the string (other values as JSON text without double quotes). The result must be valid JSON, or the delivery is `FAILED`. A variable that does not resolve is not created and does not appear in the output (its placeholder becomes empty text); if that leaves the template invalid JSON the delivery is `FAILED`. |

Bus and response plan targets refuse the input members. An event that arrived from another bus is never forwarded again ([bus-to-bus documentation](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-bus-to-bus.html)); the attempt is recorded as `FAILED`.

Because the simulator has no resource policies or target roles, delivery requires the identity that called PutEvents to be allowed `sqs:SendMessage` on the queue, `events:PutEvents` on the target bus, or `ssm-incidents:StartIncident` on the response plan; otherwise the attempt is `FAILED` with `AccessDenied`. This differs from AWS in both directions: it is stricter, because AWS authorizes the delivery with the queue policy or the target role and not with the caller's own permissions, and it is looser, because AWS needs a queue policy that allows EventBridge (or a sender `RoleArn`) while here a caller that is allowed to send (an administrator, for example) delivers without either. It mirrors the SNS to SQS fanout.

## Other operations

RemoveTargets, ListTargetsByRule and ListRuleNamesByTarget work on the stored targets (`Limit` and `NextToken` page the results; a rule has at most 5 targets). DeleteRule is refused with `ValidationException` while a rule has targets. Tagging works on rules and event buses.

## Not implemented

- Scheduled rules: `ScheduleExpression` is refused (AWS supports it only on the default bus). A schedule of [EventBridge Scheduler](aws-eventbridge-scheduler.md) can put events on a custom bus at a time.
- The default event bus and partner event buses; every operation requires a custom bus name or ARN.
- API destinations, connections that call endpoints (connections are stored as configuration and reported `AUTHORIZED` without contact), partner event sources and endpoints. Pipes and custom schema registries are services of their own: [Amazon EventBridge Pipes](aws-eventbridge-pipes.md) and [EventBridge Schemas](aws-eventbridge-schemas.md).
- Archives store configuration only: no event is archived, `StartReplay` and the other replay operations return 501.
- Dead-letter queues, retry policies and managed rules.

## Decisions that are not sourced from an official page

These were chosen locally and are not verified against AWS:

- The per-request entry count (10) follows the botocore model of PutEvents; the quota page lists 1 to 100 for the newer bus type.
- The 256 KiB request body limit is a simulator limit, not the page's 1 MB.
- The use of `InvalidEventPatternException` for an invalid test event, and the text of messages. (The failed-entry codes `InvalidArgument` and `MalformedDetail` are documented by PutEventsResultEntry.)
- RemoveTargets of an unknown target Id succeeds without a failed entry.
- A rule limit of 100 per bus is kept from the existing specification; the quota page lists 300 for Classic buses.
- The default page size of ListTargetsByRule and ListRuleNamesByTarget is 100, the model's maximum.
- How an unresolved `InputPath` behaves in AWS; the simulator fails that delivery.
- ListRuleNamesByTarget is authorized on `*`, because the service authorization reference lists no resource type for it.
- SQS message bodies are the JSON text with keys in sorted order.
