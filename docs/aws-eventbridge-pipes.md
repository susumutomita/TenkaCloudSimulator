# Amazon EventBridge Pipes

A pipe in the `RUNNING` state is really polled: a worker inside the simulator receives messages from a native Standard SQS queue, filters them, optionally calls a native Lambda function as enrichment and delivers the result to a native target. Pipes belong to one Region of the local account `000000000000`, live in the team's SQLite database and continue after a restart. The API follows the pinned model (`pipes` 2015-10-07, botocore 1.41.6); all ten operations are implemented.

## Operations

| Operation | IAM action | Behavior |
| --- | --- | --- |
| [CreatePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_CreatePipe.html) | `pipes:CreatePipe` on the pipe, `iam:PassRole` on `RoleArn`, `pipes:TagResource` when tags are sent | At most 100 pipes per Region (simulator bound). A name in use is `ConflictException`. |
| [DescribePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_DescribePipe.html) | `pipes:DescribePipe` | Definition, tags, state and `StateReason`. |
| [ListPipes](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_ListPipes.html) | `pipes:ListPipes` on `*` | All documented filters, `Limit` and `NextToken`. |
| [UpdatePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_UpdatePipe.html) | `pipes:UpdatePipe`, `iam:PassRole` on `RoleArn` | Changes only the members sent; each member of `SourceParameters`, `EnrichmentParameters` and `TargetParameters` is replaced as a whole. The parameters of the old target go when the target changes to another service. An empty `Enrichment` or `InputTemplate` removes it. |
| [StartPipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_StartPipe.html), [StopPipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_StopPipe.html) | `pipes:StartPipe`, `pipes:StopPipe` | Sets `DesiredState`. Messages stay in the queue while a pipe is stopped. |
| [DeletePipe](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_DeletePipe.html) | `pipes:DeletePipe` | The queue, its messages and the target stay. |
| [TagResource](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/eventbridge/latest/pipes-reference/API_ListTagsForResource.html) | the action of the same name | Tags of a pipe. |

Except for ListPipes the resource is `arn:aws:pipes:{region}:000000000000:pipe/{name}`.

A request settles at once, so the states `CREATING`, `UPDATING`, `STARTING` and `STOPPING` never appear. A pipe becomes `RUNNING` only when its queue exists and its role exists, trusts `pipes.amazonaws.com` without a condition and allows `sqs:ReceiveMessage`, `sqs:DeleteMessage` and `sqs:GetQueueAttributes` on that queue. Otherwise the state is `CREATE_FAILED`, `UPDATE_FAILED` or `START_FAILED` with a `StateReason`; correct the cause and call StartPipe.

## What a running pipe does

1. **Poll.** One worker serves all pipes of the process in turn, about four times a second, one batch each, so a slow function delays the other pipes. `BatchSize` is 1 to 10 (default 10). Messages use the visibility timeout of the queue.
2. **Filter.** Up to five [filters](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-pipes-event-filtering.html); a message that matches none is deleted from the queue. Patterns take the same operators as [EventBridge rules](aws-eventbridge.md#event-patterns) here. A JSON `body` is parsed first. A plain-text body never matches a JSON pattern for `body`, and the reverse. The fields that Pipes adds while it polls (`awsRegion`, `eventSource`, `eventSourceARN` and so on) are refused in a pattern.
3. **Enrich.** An optional Lambda function (unqualified ARN) is called once with the JSON array of the batch. Each element it returns is one record for the target. An empty response (`""`, `{}`, `[]`, and here also `null`) ends the batch without calling the target, and the messages are deleted.
4. **Deliver.** See below. The messages are deleted in the transaction that writes to the target.

| Target | Permission of the pipe's role | Applied `TargetParameters` |
| --- | --- | --- |
| Standard SQS queue | `sqs:SendMessage` | `InputTemplate` |
| Standard SNS topic | `sns:Publish`, and `sqs:SendMessage` on each subscribed queue | `InputTemplate` |
| Lambda function | `lambda:InvokeFunction` | `InputTemplate`, `LambdaFunctionParameters.InvocationType` `REQUEST_RESPONSE` |
| Custom event bus | `events:PutEvents`, and what the targets of matching rules need | `InputTemplate`, `EventBridgeEventBusParameters` `Source`, `DetailType`, `Resources`, `Time`, also as a `$.path` into the event |

The enrichment needs `lambda:InvokeFunction` too. All resources are in the pipe's Region and account. Without `Source` and `DetailType` an event has the source `Pipe {name}` and the detail type `Event from aws:sqs`. These two defaults are the simulator's choice: the official pages that were read do not state them.

An [input template](https://docs.aws.amazon.com/eventbridge/latest/userguide/eb-pipes-input-transformation.html) must be a JSON object or array. `<$.path>` uses dot notation with `[n]` indexes; a path that leads nowhere becomes an empty string. The reserved variables are `aws.pipes.pipe-arn`, `pipe-name`, `source-arn`, `enrichment-arn`, `target-arn`, `event.ingestion-time` and `event.json`.

## When the enrichment or the target fails

The messages stay in the queue and return after its visibility timeout. If the queue has a [`RedrivePolicy`](sqs.md), SQS moves a message to the dead-letter queue once it was received `maxReceiveCount` times. Without one it is retried until its retention period ends.

- Without an enrichment each message succeeds or fails alone. With one, the batch does, because the records it returns cannot be assigned to messages.
- A target function can return `batchItemFailures` with the `messageId` of each failed message; only those stay. An unknown identifier fails the whole batch.
- The pipe stays `RUNNING`. `StateReason` names the last failure until a batch succeeds. AWS reports such failures in logs and metrics instead, which the simulator does not have.
- A batch whose pipe is stopped, changed or deleted while a function runs is not delivered; its messages stay. A message that the target function already processed is still deleted. As in AWS, delivery is at least once.

## Refused

These return `ValidationException` (HTTP 400) that names the member, and nothing is stored:

- sources other than Standard SQS (Kinesis, DynamoDB streams, MSK, Kafka, Amazon MQ) and FIFO queues;
- enrichments other than Lambda and every other target (Step Functions, Kinesis, ECS, Batch, API destinations and so on);
- `LogConfiguration`, `KmsKeyIdentifier`, `FIRE_AND_FORGET`, `EndpointId`, FIFO parameters, a `MaximumBatchingWindowInSeconds` other than 0 and a `BatchSize` over 10;
- text and single-path templates, `<aws.pipes.event>`, wildcards and other JSONPath forms.
