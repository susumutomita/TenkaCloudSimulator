# AWS Cloud Control API

Cloud Control operates on named Standard String parameters in the team's native Systems Manager Parameter Store. A parameter created through either API appears through the other in the same Region. Each successful value change is visible through SSM's value and version. The simulator implements the eight Cloud Control operations for the registered type `AWS::SSM::Parameter`. [AWS supported resource types](https://docs.aws.amazon.com/cloudcontrolapi/latest/userguide/supported-resources.html) · [Parameter resource schema](https://schema.cloudformation.us-east-1.amazonaws.com/CloudformationSchema.zip)

## Create, read and change a parameter

In the signed-in AWS Console service catalog, select **AWS Cloud Control API** and choose **Create parameter**. Enter a name and a value, submit, then follow the returned request token until the request reaches `SUCCESS`. Select the parameter name to read its properties or edit its value. The request history shows the submitting principal's operations in the selected Region. The API reference includes the corresponding requests. [Local API reference](/_simulator/docs/catalog.html?api=cloudcontrol) · [AWS request monitoring](https://docs.aws.amazon.com/cloudcontrolapi/latest/userguide/resource-operations-manage-requests.html)

For SDK access, use the catalog connection with your team’s simulator access token and configured local boto3 clients `cc` for `cloudcontrol` and `ssm` for `ssm`, with both clients pointed to the same simulator endpoint and Region. Cloud Control uses AWS JSON 1.0 with `CloudApiService` targets and the SigV4 service name `cloudcontrolapi`. The resource model and patches are JSON-encoded strings. [CreateResource](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_CreateResource.html) · [UpdateResource](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_UpdateResource.html)

```python
import json

resource_type = "AWS::SSM::Parameter"
name = "/training/cloud-control/example"
waiter = cc.get_waiter("resource_request_success")

def completed(response):
    token = response["ProgressEvent"]["RequestToken"]
    waiter.wait(RequestToken=token, WaiterConfig={"Delay": 1, "MaxAttempts": 12})
    return cc.get_resource_request_status(RequestToken=token)["ProgressEvent"]

created = completed(cc.create_resource(
    TypeName=resource_type,
    DesiredState=json.dumps({"Name": name, "Type": "String", "Value": "draft"}),
))
assert created["Identifier"] == name
assert ssm.get_parameter(Name=name)["Parameter"]["Version"] == 1

completed(cc.update_resource(
    TypeName=resource_type,
    Identifier=name,
    PatchDocument=json.dumps([
        {"op": "test", "path": "/Value", "value": "draft"},
        {"op": "replace", "path": "/Value", "value": "ready"},
    ]),
))
description = cc.get_resource(TypeName=resource_type, Identifier=name)["ResourceDescription"]
assert json.loads(description["Properties"])["Value"] == "ready"
parameter = ssm.get_parameter(Name=name)["Parameter"]
assert (parameter["Value"], parameter["Version"]) == ("ready", 2)

completed(cc.delete_resource(TypeName=resource_type, Identifier=name))
```

`ListResources` returns the identifiers of eligible native parameters. `GetResource` reads their stored name, type, value, ARN and data type. The type schema marks Description and Tier as write-only, so they are absent from its returned properties. After successful deletion, Cloud Control returns `ResourceNotFoundException` and native SSM returns `ParameterNotFound`. CloudFormation retains ownership of its stack resources. A Cloud Control mutation of a stack-owned parameter fails and leaves the stack's parameter intact. [GetResource](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_GetResource.html) · [ListResources](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_ListResources.html) · [DeleteResource](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_DeleteResource.html)

## Request status, cancellation and retries

Create, update and delete return a `ProgressEvent` with the service-generated `RequestToken`. An accepted request starts as `PENDING` and is persisted before the response. The worker checks the submitter's current policy and commits the parameter change and final status together. Pending work resumes when the simulator restarts. For `FAILED`, read the event's `ErrorCode`. Native SSM reads show whether the parameter exists and which version was saved. [ProgressEvent](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_ProgressEvent.html) · [GetResourceRequestStatus](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_GetResourceRequestStatus.html)

The local worker waits at least one second from submission before starting the mutation. Calling `CancelResourceRequest(RequestToken=...)` while it is pending returns `CANCEL_COMPLETE` and leaves the parameter untouched. The success waiter treats cancellation as a terminal failure. Cancelling an already finished request returns `ConcurrentModificationException` with HTTP 500. `ListResourceRequests` accepts operation and status filters and returns the calling principal's history. [CancelResourceRequest](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_CancelResourceRequest.html) · [ListResourceRequests](https://docs.aws.amazon.com/cloudcontrolapi/latest/APIReference/API_ListResourceRequests.html)

A caller can provide a `ClientToken` to retry a submission. Within the principal and Region, reusing it for the same operation, identifier and document returns the existing event. Changed input returns `ClientTokenConflictException`. Client tokens are retained for 36 hours from submission and finished request history for seven days from the last change. Pending requests retain their tokens. The local queue and history share a limit of 1,024 retained requests per team. List operations accept 1–100 results per page and default to 50. A continuation token is bound to the process, caller, Region, operation and filters for ten minutes. After restart, begin a fresh listing. [AWS Cloud Control API requests](https://docs.aws.amazon.com/cloudcontrolapi/latest/userguide/resource-operations.html)

## Permissions and resource limits

Every Cloud Control operation requires its own `cloudformation:<Operation>` action on `*`. Resource operations also require the permissions below. A named parameter uses `arn:aws:ssm:<region>:000000000000:parameter/<path>`, so the name `/training/example` maps to a resource suffix of `parameter/training/example`. A separate native SSM client needs permission for its own operation. [Cloud Control IAM actions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_cloudcontrol.html) · [Systems Manager IAM actions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_ssm.html)

| Cloud Control operation | Additional SSM permission | IAM resource |
| --- | --- | --- |
| CreateResource, UpdateResource | `ssm:PutParameter`, `ssm:GetParameters` | Parameter ARN |
| GetResource | `ssm:GetParameters`, `ssm:ListTagsForResource` | Parameter ARN |
| DeleteResource | `ssm:DeleteParameter` | Parameter ARN |
| ListResources | `ssm:DescribeParameters` | `*` |

Supply an explicit valid SSM name, `Type: String` and a UTF-8 value of 1–4,096 bytes. Optional Tier is `Standard`, optional DataType is `text`, and optional Description accepts up to 1,024 bytes. Updates accept 1–32 RFC 6902 `test`, `add` or `replace` operations on `/Value`. Renaming, tags, other parameter types and tiers, a separate execution role, explicit type versions, resource model filters, and other CloudFormation resource types are outside this handler. [Systems Manager parameter definition](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-ssm-parameter.html)
