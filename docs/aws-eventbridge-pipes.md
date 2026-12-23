# Amazon EventBridge Pipes

A pipe in the `RUNNING` state is really polled: a worker inside the simulator receives messages from a native Standard SQS queue or a [Kinesis stream](kinesis-data-streams.md), filters them, optionally calls a native Lambda function as enrichment and delivers the result to a native target. Pipes belong to one Region of the local account `000000000000`, live in the team's SQLite database and continue after a restart. The API follows the pinned model (`pipes` 2015-10-07, botocore 1.41.6); all ten operations are implemented.

## Operations

| Operation | IAM action | Behavior |
| --- | --- | --- |
| [CreatePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_CreatePipe.html) | `pipes:CreatePipe` on the pipe, `iam:PassRole` on `RoleArn`, `pipes:TagResource` when tags are sent | At most 100 pipes per Region (simulator bound). A name in use is `ConflictException`. |
| [DescribePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_DescribePipe.html) | `pipes:DescribePipe` | Definition, tags, state and `StateReason`. |
| [ListPipes](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_ListPipes.html) | `pipes:ListPipes` on `*` | All documented filters, `Limit` and `NextToken`. |
| [UpdatePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_UpdatePipe.html) | `pipes:UpdatePipe`, `iam:PassRole` on `RoleArn` | Changes only the members sent; each member of `SourceParameters`, `EnrichmentParameters` and `TargetParameters` is replaced as a whole. The parameters of the old target go when the target changes to another service. A stream source keeps its starting position, which the request cannot name. An empty `Enrichment` or `InputTemplate` removes it. |
| [StartPipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_StartPipe.html), [StopPipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_StopPipe.html) | `pipes:StartPipe`, `pipes:StopPipe` | Sets `DesiredState`. Messages stay in the source while a pipe is stopped, and a stream pipe goes on where it stopped. |
| [DeletePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_DeletePipe.html) | `pipes:DeletePipe` | The source, its messages and the target stay; the stored position in a stream goes. |
| [TagResource](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_ListTagsForResource.html) | the action of the same name | Tags of a pipe. |

Except for ListPipes the resource is `arn:aws:pipes:{region}:000000000000:pipe/{name}`.

A request settles at once, so the states `CREATING`, `UPDATING`, `STARTING` and `STOPPING` never appear. A pipe becomes `RUNNING` only when its source and its role exist, and the role trusts `pipes.amazonaws.com` without a condition and allows the actions of the source below. Otherwise the state is `CREATE_FAILED`, `UPDATE_FAILED` or `START_FAILED` with a `StateReason`; correct the cause and call StartPipe.

## What a running pipe does

1. **Poll.** Each pipe reads its source about four times a second, one batch from a queue or from every shard of a stream, independently of the other pipes. The functions of all pipes run one at a time and take turns with those of EventBridge Scheduler, the jobs of AWS Batch, the tasks of Amazon ECS, the deployments of AWS App Runner and the tasks of Google Cloud Batch, so a slow function delays only these. The wait is not part of the timeout of a function.
2. **Filter.** Up to five [filters](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-pipes-event-filtering.html); a message that matches none is deleted from the queue, and in a stream the pipe goes past it. Patterns take the same operators as [EventBridge rules](aws-eventbridge.md#event-patterns) here. A JSON `body` of a queue message is parsed first, and so is the JSON object or array in the base64-encoded `data` of a stream record, also for templates and paths. Plain text never matches a JSON pattern for `body` or `data`, and the reverse; a pattern for `data` must be a JSON object. The fields that Pipes adds while it polls (`awsRegion`, `eventSource`, `eventSourceARN` and so on) are refused in a pattern.
3. **Enrich.** An optional Lambda function (unqualified ARN) is called with the JSON array of the batch. Each element it returns is one record for the target. An empty response (`""`, `{}`, `[]`, and here also `null`) ends the batch without calling the target, and the messages are done.
4. **Deliver.** See below. The messages are deleted, or the position in the shard moves, in the transaction that writes to the target.

**Size of a batch.** The event of one Lambda call, enrichment or target, holds at most 256 KiB here (AWS: 6 MB). As in AWS a batch is closed at the limit: the messages that fit go into one call and the others into the next. Only a message that exceeds the limit by itself fails, alone, with a `StateReason` that names the limit. If the records an enrichment returns do not fit into one call of the target function, the enrichment is called again with half of the messages.

| Source | Permission of the pipe's role | Applied `SourceParameters`, besides `FilterCriteria` |
| --- | --- | --- |
| Standard SQS queue | `sqs:ReceiveMessage`, `sqs:DeleteMessage`, `sqs:GetQueueAttributes` | `SqsQueueParameters.BatchSize` 1 to 10. Messages use the visibility timeout of the queue. |
| Kinesis stream | `kinesis:DescribeStream`, `kinesis:DescribeStreamSummary`, `kinesis:GetRecords`, `kinesis:GetShardIterator`, `kinesis:ListShards` | `KinesisStreamParameters`: `StartingPosition` (required) `TRIM_HORIZON`, `LATEST` or `AT_TIMESTAMP` with `StartingPositionTimestamp`, `BatchSize` 1 to 100, `MaximumRetryAttempts`, `MaximumRecordAgeInSeconds` |

`BatchSize` cannot exceed what the target takes, which is 10 for a queue, a topic or an event bus; the default is the most that both take. The [guide](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-pipes-kinesis.html) also lists `kinesis:ListStreams` and `kinesis:SubscribeToShard` for the role; the simulator does not use them and does not ask for them.

**Position in a stream.** The starting position is resolved in every shard when the pipe first becomes `RUNNING`. From then on the pipe stores its position in the database, and goes on from there after StopPipe, UpdatePipe or a restart. When the stream is deleted and created again, delete the pipe and create a new one.

| Target | Permission of the pipe's role | Applied `TargetParameters` |
| --- | --- | --- |
| Standard SQS queue | `sqs:SendMessage` | `InputTemplate` |
| Standard SNS topic | `sns:Publish`, and `sqs:SendMessage` on each subscribed queue | `InputTemplate` |
| Kinesis stream | `kinesis:PutRecords` | `InputTemplate`, `KinesisStreamParameters.PartitionKey` (required), also as a `$.path` into the event |
| Lambda function | `lambda:InvokeFunction` | `InputTemplate`, `LambdaFunctionParameters.InvocationType` `REQUEST_RESPONSE` |
| Custom event bus | `events:PutEvents`, and what the targets of matching rules need | `InputTemplate`, `EventBridgeEventBusParameters` `Source`, `DetailType`, `Resources`, `Time`, also as a `$.path` into the event |

The enrichment needs `lambda:InvokeFunction` too. All resources are in the pipe's Region and account. Without `Source` and `DetailType` an event has the source `Pipe {name}` and the detail type `Event from aws:sqs` or `Event from aws:kinesis`. These two defaults are the simulator's choice: the official pages that were read do not state them.

An [input template](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-pipes-input-transformation.html) must be a JSON object or array. `<$.path>` uses dot notation with `[n]` indexes; a path that leads nowhere becomes an empty string. The reserved variables are `aws.pipes.pipe-arn`, `pipe-name`, `source-arn`, `enrichment-arn`, `target-arn`, `event.ingestion-time` and `event.json`.

## When the enrichment or the target fails

**Queue.** The messages stay in the queue and return after its visibility timeout. If the queue has a [`RedrivePolicy`](sqs.md), SQS moves a message to the dead-letter queue once it was received `maxReceiveCount` times. Without one it is retried until its retention period ends.

**Stream.** A shard is processed in order, so a failed batch holds up the later records of its shard, not other shards. It is read again after 1 second, then 2 and so on up to 60 seconds; this pause is the simulator's choice. Records before the first failure are done. `MaximumRetryAttempts` discards what failed after that many retries, and `MaximumRecordAgeInSeconds` skips older records without processing them. Both are -1 by default: the pipe retries until the record expires in the stream. There is no dead-letter target for streams (`DeadLetterConfig` is refused), so `StateReason` alone names records discarded after `MaximumRetryAttempts`, until the next batch succeeds. Records skipped for their age are not reported anywhere. A stream with more than 1000 shards is refused (a simulator limit).

- Without an enrichment each message succeeds or fails alone. With one, the batch does, because the records it returns cannot be assigned to messages.
- A target function can return `batchItemFailures` with the `messageId` of each failed message; only those stay. For a stream it is the `eventID`, and the pipe goes on from the first record that failed. An unknown identifier fails the whole batch.
- The pipe stays `RUNNING`. `StateReason` names the last failure until a batch succeeds. AWS reports such failures in logs and metrics instead, which the simulator does not have.
- A batch whose pipe is stopped, changed or deleted while a function runs is not delivered; its messages stay. A queue message that the target function already processed is still deleted; a stream record is read again. As in AWS, delivery is at least once.

## Refused

These return `ValidationException` (HTTP 400) that names the member, and nothing is stored:

- sources other than Standard SQS and Kinesis (DynamoDB streams, MSK, Kafka, Amazon MQ) and FIFO queues;
- enrichments other than Lambda and every other target (Step Functions, ECS, Batch, API destinations and so on);
- `LogConfiguration`, `KmsKeyIdentifier`, `FIRE_AND_FORGET`, `EndpointId`, FIFO parameters, a `MaximumBatchingWindowInSeconds` other than 0 and a `BatchSize` over the limits above;
- for a stream `DeadLetterConfig`, `OnPartialBatchItemFailure` and a `ParallelizationFactor` other than 1;
- text and single-path templates, `<aws.pipes.event>`, wildcards and other JSONPath forms.
