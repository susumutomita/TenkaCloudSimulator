# AWS CloudTrail

The simulator serves ten operations of the pinned botocore 1.41.6 `cloudtrail` model (AWS JSON 1.1): `CreateTrail`, `GetTrail`, `DescribeTrails`, `ListTrails`, `UpdateTrail`, `DeleteTrail`, `StartLogging`, `StopLogging`, `GetTrailStatus` and `LookupEvents`. The other 50 operations of that model answer HTTP 501 `UnknownOperationException`. Each team runs its own process, SQLite database and token authority, so trails and events are never shared between teams.

## Event history

AWS keeps an event history of the management events of the last 90 days in each Region, independent of any trail ([Working with CloudTrail event history](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/view-cloudtrail-events.html)). The simulator records its own activity in the same way. The table describes these recorded events; [supplied evidence](#supplied-evidence) follows its own rules.

| Topic | Local behaviour |
| --- | --- |
| What is recorded | One event for every request the catalog engine executes for one of its services, and for the [native calls](#native-calls) listed below, stored before the response is sent. A request refused with a 4xx error is recorded with the `errorCode` that was returned, including `AccessDeniedException`. `errorMessage` is the returned message when the engine's common error writer produced the response; a service that writes its own error envelope records the code only. The response body is never read. |
| What is not recorded | Every request to a simulator service outside the catalog engine that is not listed under [native calls](#native-calls), for example Amazon S3 object requests, `Invoke` of AWS Lambda, AWS KMS and Amazon SQS. Requests refused before an operation is resolved and decoded: an unknown or unimplemented operation (HTTP 501), a wrong Region or credential scope, an unreadable body. Responses with a 5xx status. A request whose handler panics before it writes the response status. A handler of a catalog operation that panics after writing it has already stored its event; a native call whose handler panics is never recorded. Requests to the Kinesis Video Streams media, CloudSearch domain, Amazon Managed Service for Prometheus workspace and VPC Lattice service traffic endpoints, and the MQTT messages of `/mqtt`, which are served outside the catalog operations. An event that cannot be stored is dropped and the response of the operation is unchanged. |
| Event record | `eventVersion` 1.11, `eventType` `AwsApiCall`, `eventCategory` `Management`, `managementEvent` true, `eventTime` in whole seconds of the simulator clock, `eventSource`, `eventName`, `awsRegion`, `sourceIPAddress`, `userAgent` (at most 1 KB), `eventID`, `requestID`, `readOnly`, `recipientAccountId`, and `errorCode` and `errorMessage` (at most 1 KB each) for a refused request. Field names follow [CloudTrail record contents](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-event-reference-record-contents.html). |
| Never copied | Request and response bodies are not written to the event history. `responseElements` is always `null`. For a catalog request `requestParameters` is `null` and `Resources` is empty; a native call adds only the values in its table. The one exception is `errorMessage` of a catalog request: it is the error message that was returned, and such a message can repeat a value of the refused request, for example the name of a trail that does not exist. |
| Identity | `userIdentity.type` is `Unknown`. `principalId` and `userName` are the name of the local identity that made the request, and `accessKeyId` is the key ID of a signed request. The name alone does not say whether it is an IAM user or a role, so no ARN is reported. A [role session](sts-native.md) is recorded in the same way, under the name of its role; its access key ID tells it apart from another session of that role. AWS records such a session as `AssumedRole` with its session ARN ([userIdentity element](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-event-reference-user-identity.html)). |
| Simulator classifications | `eventSource` is the endpoint prefix of the service model followed by `.amazonaws.com`. `readOnly` is true for read, list and list-tags operations and for other operations whose name starts with `Get`, `List`, `Describe`, `Lookup`, `Search` or `BatchGet`. Services the simulator serves as global are recorded in `us-east-1`. AWS uses a different event source for some services, logs some global services in another Region, logs some operations only as data events or not at all, and assigns `readOnly` per operation. None of that was checked per service. |
| Retention | A lookup returns events from the 90 days before the simulator clock. The first event a process stores in a Region, and every 256th event after it, removes that Region's events older than 90 days and all but its newest 10,000 events, so up to 10,255 recorded events can be stored between prunings, also across restarts. The 10,000 bound and the interval are simulator limits, not AWS quotas. |
| Cost per request | Storing an event adds one SQLite write to every executed catalog request, including reads. Measured on the built binary with 600 `ListTrails` calls over one connection: median 0.23 ms without the event history (the commit before this change) and 1.0 to 1.3 ms with it, the same with an empty history and with 1,000, 5,000, 10,000 and 12,000 stored events. The pruning statements are answered from indexes; a test checks their query plans. |

### Native calls

AWS Lambda, IAM, Amazon S3 and AWS Systems Manager are served outside the catalog engine. Their own handlers record these calls, with the outcome they returned.

| Call | `eventSource` and `eventName` | Region of the event | Recorded values (`requestParameters`) | `Resources` |
| --- | --- | --- | --- | --- |
| Lambda `UpdateFunctionCode`, and **Deploy code** in the console | `lambda.amazonaws.com`, `UpdateFunctionCode20150331v2` | Region of the function | `functionName` | `AWS::Lambda::Function` |
| IAM `UpdateAccessKey` | `iam.amazonaws.com`, `UpdateAccessKey` | `us-east-1` | `userName`, `accessKeyId`, `status` | `AWS::IAM::User`, `AWS::IAM::AccessKey` |
| S3 `PutPublicAccessBlock` on a bucket | `s3.amazonaws.com`, `PutBucketPublicAccessBlock` | Region of the bucket, or of the request when the bucket does not exist | `bucketName`, `PublicAccessBlockConfiguration` with its four settings | `AWS::S3::Bucket` |
| S3 `DeletePublicAccessBlock` on a bucket | `s3.amazonaws.com`, `DeleteBucketPublicAccessBlock` | as above | `bucketName` | `AWS::S3::Bucket` |
| Systems Manager `PutParameter` | `ssm.amazonaws.com`, `PutParameter` | Region of the parameter | `name`, `type` when the request sent it, `overwrite` when it is true | `AWS::SSM::Parameter` |

- The Lambda and S3 names are the ones AWS logs, not the API names: see [Logging Lambda API calls](https://docs.aws.amazon.com/lambda/latest/dg/logging-using-cloudtrail.html) and [CloudTrail events for Amazon S3](https://docs.aws.amazon.com/AmazonS3/latest/userguide/cloudtrail-logging-s3-info.html). The function code is left out, as AWS does.
- AWS logs the control plane operations of Systems Manager as [management events](https://docs.aws.amazon.com/systems-manager/latest/userguide/monitoring-cloudtrail-logs.html). The value and the description of a parameter are left out here; how a record from AWS shows them was not checked.
- `AWS::S3::Bucket` is the form used in the AWS [examples for `lookup-events`](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/view-cloudtrail-events-cli.html). The other type names follow the same form; the AWS pages that were read do not show them. The member names of `requestParameters` for IAM, S3 and Systems Manager were not checked against a record from AWS either.
- A function, user, access key, bucket or parameter is recorded only when it exists, with its stored name. Any other name is left out, because a caller can put anything there, also a secret in the wrong field. A parameter that the call itself creates is recorded with its new name. An event without a name is therefore a call on something that did not exist when the request arrived, or an `UpdateAccessKey` that named no user. This also means that an identity that may call `LookupEvents` can find out whether a name it guesses exists: its own refused call on that name is recorded with the name, and a bucket event also with the Region of the bucket. `status` is recorded when it is `Active` or `Inactive`, and the public access settings once they have been read without an error.
- The event names the identity whose permissions decided the call: the local identity that the operator selected, the one of a session, else `simulator-admin`.
- **Deploy code** saves inline code through a route of the simulator that also needs `lambda:GetFunction`. A save that is refused because that permission is missing is recorded as a refused `UpdateFunctionCode`.
- `errorCode` is recorded for a refused call. `errorMessage` is not, because it could repeat other values of the request.
- `requestID` is the request ID of the response: `x-amz-request-id` for S3, `x-amzn-RequestId` for Lambda, IAM and Systems Manager. It is random, so it does not repeat after a restart. The simulator sends the Lambda and Systems Manager headers only when it keeps the event history.
- A request that is refused before its handler knows the call is not recorded: an invalid signature, a session token on a service that does not accept one, an unsupported field or query parameter.
- Not recorded: the same changes made by an AWS CloudFormation stack, account-wide public access settings (not implemented), and every other call of the four services.
- `GetObject`, `PutObject` and the other object requests are data events. AWS does not log them in the event history ([CloudTrail events for Amazon S3](https://docs.aws.amazon.com/AmazonS3/latest/userguide/cloudtrail-logging-s3-info.html)), and the simulator does not collect them anywhere, so an investigation here cannot tell whether an object was read.

### Supplied evidence

An investigation exercise starts with events from before the player arrives: past times, a leaked key ID, an unfamiliar address. No local call can produce them. The team operator adds them with `POST /_simulator/v1/cloudtrail/events`, which is not an AWS API:

```json
{"synthetic": true, "region": "us-east-1", "events": [{
  "eventTime": "2026-11-06T11:20:00Z", "eventSource": "lambda.amazonaws.com", "eventName": "UpdateFunctionCode20150331v2",
  "principalArn": "arn:aws:iam::000000000000:user/operations", "accessKeyId": "SIMK0123456789ABCDEF", "sourceIPAddress": "203.0.113.77",
  "requestParameters": {"functionName": "controller"},
  "resources": [{"ResourceType": "AWS::Lambda::Function", "ResourceName": "controller"}]}]}
```

- Only the operator acting as the administrator may call it. A participant token, a role session, an embedded console and an operator who selected an exercise identity are refused.
- It only adds: no operation edits or deletes an event. A Region holds at most 1,000 supplied events; a request beyond that is refused with HTTP status 409. They do not count toward the 10,000 recorded events of [Retention](#event-history), so supplied and recorded events never push each other out. A supplied event leaves 90 days after its `eventTime`, like a recorded one.
- Every supplied record holds `"additionalEventData": {"synthetic": true}`. A recorded call never does.
- `principalArn` is an IAM user or an assumed-role session of the local account. `userIdentity.type`, `userIdentity.userName` of a user and the `Username` of a lookup come from it; for a session, `Username` is the session name.
- `accessKeyId` is optional and must have the form of a key ID of the local IAM (`SIMK` and 16 hexadecimal digits); it is not checked that the key exists. Such a key signs no request, and the ID of a real AWS key is refused.
- `sourceIPAddress` must be an address reserved for documentation ([RFC 5737](https://www.rfc-editor.org/rfc/rfc5737), [RFC 3849](https://www.rfc-editor.org/rfc/rfc3849)), so no real host is named.
- `eventTime` is in whole seconds, not in the future and at most 90 days ago. `readOnly`, `requestParameters`, `responseElements` and `resources` are optional. The two parameter members are JSON objects, stored with their values unchanged and not checked against AWS, so leave secrets out.
- One request takes at most 50 events and 64 KiB. A refusal names the event that is wrong and stores none of the request. The response lists the event IDs in the order of the request. Sending the same request again adds the events again.
- Only `LookupEvents` and the console page return supplied events. Amazon GuardDuty, Amazon Detective, AWS Audit Manager and Amazon Security Lake read recorded events only, so a supplied event neither makes nor hides a finding, an indicator, evidence or a data lake record.

## LookupEvents

Rules are from [LookupEvents](https://docs.aws.amazon.com/awscloudtrail/latest/APIReference/API_LookupEvents.html) and the pinned model.

| Input | Local behaviour |
| --- | --- |
| `LookupAttributes` | At most one attribute. `EventId`, `EventName`, `EventSource`, `ReadOnly`, `Username` and `AccessKeyId` match the stored value exactly and case-sensitively. `ResourceType` and `ResourceName` are refused with `InvalidLookupAttributesException`: only the native calls record resources, so the result of such a lookup would be incomplete. A second attribute, and a value longer than 2000 characters when underscore, space, comma and newline count twice, are refused with the same error. |
| `StartTime`, `EndTime` | Both bounds are inclusive. A `StartTime` after `EndTime` returns `InvalidTimeRangeException`. |
| `EventCategory` | `insight` returns no events: Insights cannot be enabled on a local trail. |
| `MaxResults`, `NextToken` | 50 events per page by default and at most 50, newest first. A `MaxResults` outside 1 to 50 returns `InvalidMaxResultsException`. A token is valid only for the same Region and the same lookup parameters; anything else returns `InvalidNextTokenException`. |
| Other invalid input | An `EventCategory` other than `insight` returns `InvalidEventCategoryException`; an unknown `AttributeKey` or an empty or over-long `AttributeValue` returns `InvalidLookupAttributesException`. A malformed `StartTime`, `EndTime` or `NextToken`, or an unknown member, returns the common `ValidationException`; which error AWS returns for those was not checked. |
| Not enforced | The documented rate limit of two lookups per second. |

Every listed error has HTTP status 400. `AccessDeniedException` has HTTP status 403, as the CloudTrail [Common Error Types](https://docs.aws.amazon.com/awscloudtrail/latest/APIReference/CommonErrors.html) page lists it.

## Trails

A trail is stored configuration. No log file, digest file or notification is delivered to Amazon S3, Amazon SNS or CloudWatch Logs, and the named bucket, topic, log group, role and KMS key are not checked. The quota of 5 trails per Region is from [Quotas in AWS CloudTrail](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/WhatIsCloudTrail-Limits.html).

| Operation | Local behaviour |
| --- | --- |
| `StartLogging`, `StopLogging` | Store the logging state and the time of the call. Both can be repeated. A trail created through the API is not logging until `StartLogging` is called ([Creating a trail with the AWS CLI](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-create-and-update-a-trail-by-using-the-aws-cli-create-trail.html)). The logging state does not change what the event history records. |
| `GetTrailStatus` | Returns `IsLogging`, and `StartLoggingTime` and `StopLoggingTime` once they exist. The delivery members are never returned because nothing is delivered. |
| `Name` | A trail name or a trail ARN of the requested Region. A name that breaks the trail-name rules returns `InvalidTrailNameException`, a malformed ARN returns `CloudTrailARNInvalidException`, and any other trail returns `TrailNotFoundException`. An ARN of another account also returns `CloudTrailARNInvalidException`; that is a simulator choice, and the error AWS returns for it was not checked. |
| Not implemented | Tag operations (tags given to `CreateTrail` are stored), event selectors, Insights, shadow trails of a multi-Region trail, organization trails, CloudTrail Lake, channels, dashboards and resource policies. |

A trail stored by an earlier release has no logging state and reads as not logging.

## Authorization

The actions and resource types are from the [service authorization reference for AWS CloudTrail](https://servicereference.us-east-1.amazonaws.com/v1/cloudtrail/cloudtrail.json). `LookupEvents` is checked as `cloudtrail:LookupEvents` on `*`. `StartLogging`, `StopLogging` and `GetTrailStatus` are checked on the trail ARN `arn:aws:cloudtrail:<region>:000000000000:trail/<name>` before the trail is read, so a caller without permission cannot learn whether a trail exists. A refused request changes no trail.

## Console and checks

The **CloudTrail** page of the console is open to every signed-in identity, except in an embedded console that is bound to one resource. Each part needs its own permission: an identity that may only call `cloudtrail:LookupEvents` sees the event history and an error in place of the trails. The page lists the trails of the selected Region, shows and changes the logging state of a selected trail, and shows the event history, with the resources of each event, one optional lookup attribute and page navigation. The name of an event opens its full record, the same JSON that `LookupEvents` returns in `CloudTrailEvent`. A host that [embeds the console](../tools/console/README.md#optional-browser-embedding-build) can offer the event history alone, without the trails. It calls the same operations as the SDK.

The AWS CLI and any other unchanged SDK client read the same events, for example with `aws cloudtrail lookup-events`. They identify themselves with their signature: use the [temporary HTTPS SDK profile](aws-service-routing.md#temporary-https-sdk-profile) of the operator, or the credentials of a [role session](sts-native.md), whose policy has to allow `cloudtrail:LookupEvents`. `LookupEvents` is the only CloudTrail operation that a signature admits; any other returns `UnsupportedOperation` with HTTP status 400 and changes nothing. The HTTP listener accepts the same signatures.

`test/e2e/catalog_fixtures/cloudtrail.json` runs with the catalog fixtures. `test/e2e/cloudtrail_events.py` drives event capture, lookups, pagination, logging state, two teams and a restart with boto3; no CI step runs it, so it is run by hand against `dist/tenkacloud-simulator`. `test/e2e/cloudtrail_native_events.py` makes three of the native changes with boto3 and reads them with boto3 and in the console, with two teams, a reader without permission and a restart, and reads them again with signatures only; the browser E2E runs it. `formal/CloudTrailEventHistory.tla` is a bounded model of which requests store an event, the Region and retention filters and refused logging changes; it is not a proof of the Go code.
