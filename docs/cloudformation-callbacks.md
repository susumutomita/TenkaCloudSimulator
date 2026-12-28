# CloudFormation custom resources and their callbacks

A template can declare `AWS::CloudFormation::CustomResource` or `Custom::Name`
with the ARN of a local Lambda function as `ServiceToken`. The simulator calls
the function, waits for its answer to the `ResponseURL` and carries the stack on.
Nothing leaves the simulator.

## A stack with custom resources

1. `CreateStack` creates the native resources in one transaction, as for every
   other stack, and returns with the stack in `CREATE_IN_PROGRESS`. Follow it with
   `DescribeStacks` or the `stack_create_complete` waiter of an SDK.
2. The simulator sends `Create` to one custom resource after the other, in
   dependency order. Each function runs under its own execution role.
3. Every answer is `SUCCESS`: the outputs appear and the stack is
   `CREATE_COMPLETE`.
4. One request fails: the resource is `CREATE_FAILED` with the reason, the
   functions that got a `Create` get a `Delete` in reverse order, also the one
   that failed, and the native resources are removed. A resource whose function
   never got its `Create`, because the function does not exist, cannot use its
   role or did not start, or because its properties cannot be resolved or are too
   large, gets no `Delete`. The stack ends as
   `ROLLBACK_COMPLETE` without resources, or as `ROLLBACK_FAILED` with a reason.
5. `DeleteStack` also returns at once (`DELETE_IN_PROGRESS`). The functions get
   `Delete` in reverse order, then all native resources go in one transaction. A
   refusal leaves the stack in `DELETE_FAILED` with everything that was not yet
   deleted. Call `DeleteStack` again after the repair; a function that already
   answered is not called again.

`DescribeStacks` returns `StackStatusReason` and `DescribeStackEvents` returns
`ResourceStatusReason`, at most 1,024 bytes each.

A function whose `Delete` can never succeed blocks its stack. In
`DELETE_FAILED`, `DeleteStack` with `RetainResources` skips the named custom
resources. Native resources cannot be retained this way. `DeletionPolicy: Retain`
on a custom resource skips its `Delete` from the start.

### S3 versions written by a custom resource

In a versioned bucket, [DeleteObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_DeleteObject.html)
without a version ID adds a delete marker. The previous version still exists.
The simulator can remove this hidden history when deleting or rolling back a
stack, under the following conditions.

- The stack created the bucket and recorded its generation. Recreating a bucket
  with the same name does not give the stack ownership of the replacement.
- The function wrote the object directly through its saved execution role.
  The host records the stack, logical resource and request against the exact
  version in the same transaction as each write. A direct Lambda invocation or
  another function called through an API does not inherit this ownership.
- For every key and logical resource, the last remaining write is a delete
  marker created by a successful `Delete` request. Retaining the resource,
  returning success without deleting the object, or adding a marker in a
  failed attempt leaves the corresponding history protected.
- No other writer's versions or delete markers, live objects or unfinished
  multipart uploads remain. The stack checks the full bucket before committing.
  If any native resource cannot be removed, the transaction restores all
  bucket history to its state after the functions ran.

The cleanup is a simulator rule for stack removal. It gives the function no
extra IAM permissions. An explicit version deletion still needs
`s3:DeleteObjectVersion`. In a bucket bound to the stack, a function cannot
remove another writer's version or replace a null version written outside
the stack. In an unversioned bucket, successive functions of the same stack
can still update the same object with an authorized PUT, and a function can
delete every object that its role permits, whoever wrote it. The usual cleanup
function that empties its bucket on `Delete` therefore works. In a versioned
bucket, it only hides the versions of other writers, so the stack stays.
[DeleteObjects](https://docs.aws.amazon.com/AmazonS3/latest/API/API_DeleteObjects.html)
follows the same rules for each of its keys.
Buckets outside the stack and stacks created before this tracking was added
do not qualify for automatic history cleanup.

If unrelated data remains, the stack reports `DELETE_FAILED` or
`ROLLBACK_FAILED`. Use [ListObjectVersions](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectVersions.html)
to review the remaining versions and markers. After the owner has resolved
the conflict, retry `DeleteStack`. A function whose `Delete` already succeeded
does not run again.

`DeleteStack` during creation cancels the request in flight and stops its
function. A later answer to it is refused.

### An instance in the same stack

An `AWS::EC2::Instance` can wait for custom resources with `DependsOn`. The
simulator always starts it after all of them, also without `DependsOn`:

1. `CreateStack` creates the native resources, reserves the instance and answers.
   The network and a target group that names the instance exist from then on.
   `DescribeInstances` does not list the instance yet.
2. The functions run one after the other.
3. The instance starts. The stack is `CREATE_COMPLETE` when it is ready.

`DeleteStack` and a rollback go the other way: the instance stops, then the
functions get `Delete`, then the native resources go. `DeleteStack` during the
start ends the start. In a stack without custom resources `CreateStack` still
answers only when the instance is ready.

A template is refused if a custom resource needs the instance, directly or through
another resource, or if a property of the instance uses a value of a custom
resource. If the instance does not become ready, or does not stop within 15
seconds, the events of the stack say so and the log of the simulator has the cause.
A start that fails before a machine exists leaves nothing to stop: the stack rolls back.

### After a stop of the simulator

The request is saved before its function starts. When the simulator starts again
it continues every unfinished stack:

| Saved state | What happens |
| --- | --- |
| The answer had arrived | It is used. |
| `Create` without an answer | It is not sent again. The resource fails and the stack rolls back. Its function gets a `Delete`, because nothing tells whether it had started. |
| `Delete` without an answer | It is sent again with a new request ID. |
| The instance had not been started | The stack rolls back when its turn comes, because only the process that accepted the stack can start it. |
| The instance was starting or running | Its stack cannot be removed any more: nothing can tell whether the machine has stopped. A stack in creation ends as `ROLLBACK_FAILED`, and `DeleteStack` as `DELETE_FAILED`. |

### What a request holds

`RequestType`, `ResponseURL`, `StackId`, `RequestId`, `ResourceType`,
`LogicalResourceId`, `ResourceProperties`, and for `Delete` `PhysicalResourceId`.
Numbers and booleans of the template arrive as strings. If a failed
`Create` named no physical ID, `Delete` gets one that the simulator chose.
`Data` of an answer is available to `Fn::GetAtt` in other custom resources and in
outputs, for text, numbers and booleans. With `NoEcho` an output shows `*****`.
The caller needs `lambda:InvokeFunction` on the function for `CreateStack` and
`DeleteStack`, and the usual actions for the native resources.

### Limits and choices of the simulator

- There is no `UpdateStack` or change set, so no function gets `Update`.
- `ServiceToken` is a function of the same Region without version or alias. An
  Amazon SNS topic is refused.
- A native resource cannot depend on a custom resource, because native resources
  are created together first. Such a template is refused before anything exists,
  and so is a Service Catalog product with a custom resource. An
  [instance](#an-instance-in-the-same-stack) is the exception.
- `ServiceTimeout` is 1 to 3,600 seconds, 3,600 by default. It counts from the
  start of the function. A request that waits an hour for a sandbox fails.
- A function that ends without an answer fails its request at once, where AWS
  waits for the timeout.
- The stack continues when the function has ended, not at the moment of its answer.
- The resolved properties of one custom resource have at most 192 KiB. The
  parameters and all resolved values of one stack, also of its native resources
  and outputs, have at most 4 MiB together. Both count the values as JSON, where
  `<`, `>` and `&` take six bytes, and also what a function such as `Fn::Select`
  reads. A value that a custom resource, or an output with its answer, refers to
  counts once more, because the stack saves it until then. The simulator counts
  while it resolves, so a short template that repeats a long value is refused
  before the value exists: `CreateStack` answers `ValidationError`, or the stack
  rolls back if its functions already ran.
- The saved state of a stack has at most 8 MiB when it is accepted and 16 MiB
  later. A stack that would outgrow this rolls back.
- [Quotas of AWS](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cloudformation-limits.html)
  that hold for every stack: 200 parameters, 4,096 bytes for the value of one, 200
  outputs, and 51,200 bytes for a template in the request.
- One custom resource of a stack runs at a time, and the functions of all stacks
  take turns in one sandbox. A stack keeps its latest 1,000 events.
- AWS shows a `NoEcho` value in outputs; the simulator masks it.

## Host lifecycle

1. Open `cfncallback.New` on the team's simulator database. In a short host
   transaction call `Issue` with the local stack ARN, request ID, invocation ID,
   logical ID, request type and the deadline for its start. Include the existing
   physical ID for Update and Delete. Persist the same request reference with the orchestration
   checkpoint and commit before invoking the function.
2. Put `sink.ResponseURL()` in the event, supply the trusted SDK module files,
   and wrap the Lambda's existing saved-role exchange with `sink.Exchange`.
   The URL has the form of an S3 URL with a random path, and the simulator never
   connects to it. The exchange answers `cfnresponse.send` and a `PUT` of the
   function's own `urllib` code to that URL, checks the whole URL and the host
   binding, and consumes at most one response. A second or late `PUT` gets 403 and
   an invalid body 400. Other operations go through the saved role as usual.
   Call `Start` with the time for an answer when the function has its sandbox.
3. Use `Inspect` in a short host transaction to reconcile the durable state.
   It returns PENDING, SUCCESS, FAILED, CANCELLED or EXPIRED. The host may
   cancel a pending request by its exact reference. An elapsed deadline is
   recorded on inspection, cancellation or attempted delivery. Awaiting the
   guest leaves the database available for its SDK operations.
4. Apply the terminal result and `Retire` its record in the same transaction.
   Rolling back that transaction retains the response. Reopening the database
   preserves the disposition and original binding. The host can cancel a pending
   invocation after restart without reissuing its authority or rerunning its
   function. The host must allocate fresh identities for any subsequent operation.

Each database can retain 1,024 pending and terminal callbacks in total. The
host may set a deadline up to one hour ahead. The response body is limited to
4,096 bytes and the nonempty physical resource ID to 1,024 UTF-8 bytes.

## Python response

```python
import cfnresponse

def handler(event, context):
    if event["RequestType"] == "Delete":
        cfnresponse.send(event, context, cfnresponse.SUCCESS, {})
        return
    cfnresponse.send(event, context, cfnresponse.SUCCESS, {"written": True},
                     physicalResourceId="evidence/item.json", noEcho=True)
```

Create and Update responses accept a JSON object for Data and a boolean NoEcho.
A `null` for Data or Reason counts as absent, as `None` in Python code.
The module defaults NoEcho to false. On failure, pass `cfnresponse.FAILED` and
an optional `reason`; the module supplies a generic reason when omitted. The
internal receipt preserves the exact payload, including NoEcho data, so
orchestrators must keep that payload out of public diagnostics.

A successful Update may propose a different physical ID. The internal receipt
retains both the original and proposed identities for host reconciliation. On
Delete, an omitted physical ID acknowledges the physical ID from the event.
Data and NoEcho have no use there and are not sent. A handler that sends its own
JSON may include them, or name another physical ID, as the AWS module does; the
stack still deletes the ID that it asked for. On Create or Update an omitted ID
uses the log stream name of the invocation, which is that of the
[function's log](cloudwatch-logs.md#lambda-functions) and can be the same for two requests.

The callback store touches only its own SQLite rows. A terminal Delete response
records the acknowledgement of the function. The stack checks the ownership and
removal of its native resources itself.

## Verification

`test/e2e/cloudformation_custom_resources.py` runs the lifecycle, a restart and
the HTTP of a function against the real binary with boto3. It also checks that an unrelated version or marker survives a refused deletion and that retry succeeds after its owner removes it. No check of a pull
request starts it: run it by hand, or with `test/e2e/service_scripts.py`, which a
full CI run starts. `test/e2e/lambda_bucket_cleanup.py` empties a bucket of 1,503
objects while its stack goes, and runs a function for 40 seconds. Go tests cover the refusals and the queue. The states are modeled in
[CFNCustomResourceStack](../formal/CFNCustomResourceStack.tla) and
[CFNCallbackLifecycle](../formal/CFNCallbackLifecycle.tla).

[AWS custom-resource request and response reference](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/crpg-ref-responses.html)
and [AWS Python cfn-response interface](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-lambda-function-code-cfnresponsemodule.html).
