# AWS CloudTrail

The simulator serves ten operations of the pinned botocore 1.41.6 `cloudtrail` model (AWS JSON 1.1): `CreateTrail`, `GetTrail`, `DescribeTrails`, `ListTrails`, `UpdateTrail`, `DeleteTrail`, `StartLogging`, `StopLogging`, `GetTrailStatus` and `LookupEvents`. The other 50 operations of that model answer HTTP 501 `UnknownOperationException`. Each team runs its own process, SQLite database and token authority, so trails and events are never shared between teams.

## Event history

AWS keeps an event history of the management events of the last 90 days in each Region, independent of any trail ([Working with CloudTrail event history](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/view-cloudtrail-events.html)). The simulator records its own activity in the same way.

| Topic | Local behaviour |
| --- | --- |
| What is recorded | One event for every request the catalog engine executes for one of its services, stored before the response is sent. A request refused with a 4xx error is recorded with the `errorCode` that was returned, including `AccessDeniedException`. `errorMessage` is the returned message when the engine's common error writer produced the response; a service that writes its own error envelope records the code only. The response body is never read. |
| What is not recorded | Requests to simulator services outside the catalog engine (for example Amazon S3, IAM, AWS KMS, Amazon SQS and AWS Lambda). Requests refused before an operation is resolved and decoded: an unknown or unimplemented operation (HTTP 501), a wrong Region or credential scope, an unreadable body. Responses with a 5xx status. A request whose handler panics before it writes the response status; a handler that panics after writing it has already stored its event. Requests to the Kinesis Video Streams media, CloudSearch domain, Amazon Managed Service for Prometheus workspace and VPC Lattice service traffic endpoints, which are served outside the catalog operations. An event that cannot be stored is dropped and the response of the operation is unchanged. |
| Event record | `eventVersion` 1.11, `eventType` `AwsApiCall`, `eventCategory` `Management`, `managementEvent` true, `eventTime` in whole seconds of the simulator clock, `eventSource`, `eventName`, `awsRegion`, `sourceIPAddress`, `userAgent` (at most 1 KB), `eventID`, `requestID`, `readOnly`, `recipientAccountId`, and `errorCode` and `errorMessage` (at most 1 KB each) for a refused request. Field names follow [CloudTrail record contents](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/cloudtrail-event-reference-record-contents.html). |
| Never copied | `requestParameters` and `responseElements` are always `null`, and `Resources` is always empty. Request and response bodies are not written to the event history. The one exception is `errorMessage`: it is the error message that was returned, and such a message can repeat a value of the refused request, for example the name of a trail that does not exist. |
| Identity | `userIdentity.type` is `Unknown`. `principalId` and `userName` are the name of the local identity that made the request, and `accessKeyId` is the key ID of a signed request. Local identities are not IAM users or roles, so no IAM ARN is reported. |
| Simulator classifications | `eventSource` is the endpoint prefix of the service model followed by `.amazonaws.com`. `readOnly` is true for read, list and list-tags operations and for other operations whose name starts with `Get`, `List`, `Describe`, `Lookup`, `Search` or `BatchGet`. Services the simulator serves as global are recorded in `us-east-1`. AWS uses a different event source for some services, logs some global services in another Region, logs some operations only as data events or not at all, and assigns `readOnly` per operation. None of that was checked per service. |
| Retention | A lookup returns events from the 90 days before the simulator clock. The first event a process stores in a Region, and every 256th event after it, removes that Region's events older than 90 days and all but its newest 10,000 events, so up to 10,255 events can be stored between prunings, also across restarts. The 10,000 bound and the interval are simulator limits, not AWS quotas. |
| Cost per request | Storing an event adds one SQLite write to every executed catalog request, including reads. Measured on the built binary with 600 `ListTrails` calls over one connection: median 0.23 ms without the event history (the commit before this change) and 1.0 to 1.3 ms with it, the same with an empty history and with 1,000, 5,000, 10,000 and 12,000 stored events. The pruning statements are answered from indexes; a test checks their query plans. |

## LookupEvents

Rules are from [LookupEvents](https://docs.aws.amazon.com/awscloudtrail/latest/APIReference/API_LookupEvents.html) and the pinned model.

| Input | Local behaviour |
| --- | --- |
| `LookupAttributes` | At most one attribute. `EventId`, `EventName`, `EventSource`, `ReadOnly`, `Username` and `AccessKeyId` match the stored value exactly and case-sensitively. `ResourceType` and `ResourceName` are refused with `InvalidLookupAttributesException` because no resources are recorded. A second attribute, and a value longer than 2000 characters when underscore, space, comma and newline count twice, are refused with the same error. |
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

The **CloudTrail** page of the console (operator sessions) lists the trails of the selected Region, shows and changes the logging state of a selected trail, and shows the event history with one optional lookup attribute and page navigation. It calls the same operations as the SDK.

`test/e2e/catalog_fixtures/cloudtrail.json` runs with the catalog fixtures. `test/e2e/cloudtrail_events.py` drives event capture, lookups, pagination, logging state, two teams and a restart with boto3; no CI step runs it, so it is run by hand against `dist/tenkacloud-simulator`. `formal/CloudTrailEventHistory.tla` is a bounded model of which requests store an event, the Region and retention filters and refused logging changes; it is not a proof of the Go code.
