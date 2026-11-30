# Local CloudFormation custom-resource callbacks

CloudFormation provider code can issue a one-shot response capability for a
single Lambda invocation. The shipped Python `cfnresponse` module delivers the
response to the team's SQLite database over the existing WASI exchange. An
ordinary Lambda invocation has no callback authority. Stack-level dispatch,
rollback and deletion of custom resources are tracked in [issue #44](https://github.com/susumutomita/TenkaCloudSimulator/issues/44).

## Host lifecycle

1. Open `cfncallback.New` on the team's simulator database. In a short host
   transaction call `Issue` with the local stack ARN, request ID, invocation ID,
   logical ID, request type and deadline. Include the existing physical ID for
   Update and Delete. Persist the same request reference with the orchestration
   checkpoint and commit before invoking the function.
2. Put `sink.ResponseURL()` in the event, supply the trusted SDK module files,
   and wrap the Lambda's existing saved-role exchange with `sink.Exchange`.
   The URL is an opaque nonce with no network destination. The exchange checks
   the host binding and consumes at most one response. Other SDK operations go
   through the function's saved role as usual.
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
The module defaults NoEcho to false. On failure, pass `cfnresponse.FAILED` and
an optional `reason`; the module supplies a generic reason when omitted. The
internal receipt preserves the exact payload, including NoEcho data, so
orchestrators must keep that payload out of public diagnostics.

A successful Update may propose a different physical ID. The internal receipt
retains both the original and proposed identities for host reconciliation. On
Delete, an omitted physical ID acknowledges the physical ID from the event.
Delete takes an empty data object and the default NoEcho value. On Create or
Update an omitted ID uses the Lambda log stream when provided. Local invocations
without a log stream fall back to the existing physical ID or the host request ID.

The callback store touches only its own SQLite rows. It never removes an S3
object, version, delete marker or bucket. A terminal Delete response records the
provider's acknowledgement. Checking resource ownership and observing successful
physical cleanup are responsibilities of the stack lifecycle.

[AWS custom-resource request and response reference](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/crpg-ref-responses.html)
and [AWS Python cfn-response interface](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/cfn-lambda-function-code-cfnresponsemodule.html).
