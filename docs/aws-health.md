# AWS Health

AWS Health events, event types and affected entities are data that AWS owns, and no operation of the API lets a caller author them. The simulator therefore has no events of its own. The operator supplies them, as synthetic data, in a JSON file named at start-up. The simulator answers the account-level read operations from that file, evaluating visibility and status against the simulator account and the engine clock on every request. Nothing is written to the team's database. The scope of [issue #198](https://github.com/susumutomita/TenkaCloudSimulator/issues/198) is these synthetic events with their limits by account and Region. The organizational view is outside that scope and is not served, and no event comes from AWS.

Six of the fourteen operations of the pinned official model (botocore 1.41.6, API version 2016-08-04, JSON 1.1, `X-Amz-Target: AWSHealth_20160804.<Operation>`) are served: `DescribeEvents`, `DescribeEventDetails`, `DescribeAffectedEntities`, `DescribeEntityAggregates`, `DescribeEventAggregates` and `DescribeEventTypes`. The organizational view answers HTTP 501 `UnknownOperationException`: `EnableHealthServiceAccessForOrganization`, `DisableHealthServiceAccessForOrganization`, `DescribeHealthServiceStatusForOrganization`, `DescribeAffectedAccountsForOrganization`, `DescribeAffectedEntitiesForOrganization`, `DescribeEntityAggregatesForOrganization`, `DescribeEventDetailsForOrganization` and `DescribeEventsForOrganization`.

## Operator-supplied events

```
tenkacloud-simulator --health-events-file events.json
```

The file is one JSON document, at most 1 MiB, a regular file (not a link or device), read once at start-up. It is validated whole, and a bad file stops the start before the state database is opened; nothing is half loaded. Without the flag a fresh process has no events: every list is empty, `DescribeEventDetails` reports each ARN in `failedSet` and `DescribeEntityAggregates` returns no aggregate.

```json
{"eventTypes": [
  {"service": "EC2", "code": "AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED", "category": "scheduledChange",
   "actionability": "ACTION_REQUIRED", "personas": ["OPERATIONS"]}],
 "events": [
  {"arn": "arn:aws:health:us-east-1::event/EC2/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED_ONE",
   "availabilityZone": "us-east-1a",
   "startTime": "2026-11-10T00:00:00Z", "endTime": "2026-11-11T00:00:00Z", "lastUpdatedTime": "2026-11-01T00:00:00Z",
   "eventScopeCode": "ACCOUNT_SPECIFIC", "affectedAccounts": ["000000000000"],
   "description": "Synthetic retirement", "metadata": {"key": "value"},
   "entities": [
    {"entityValue": "i-0123456789abcdef0", "awsAccountId": "000000000000", "statusCode": "IMPAIRED",
     "lastUpdatedTime": "2026-11-01T00:00:00Z", "entityUrl": "https://example.invalid/i-0123", "metadata": {"key": "value"}}]}]}
```

The reader walks the file strictly: a member name must be exact (a different letter case is refused), appear once per object and belong to its object, and exactly one JSON document may follow. Metadata objects take any key, still once each, and string values only.

| Member | Rule |
| --- | --- |
| `eventTypes[].service` | 2 to 30 letters, digits, hyphens or underscores (the model's `[^:/]{2,30}`, narrowed to the characters an event ARN segment allows). |
| `eventTypes[].code` | The model's `[a-zA-Z0-9_-]{3,100}`, unique in the file. |
| `eventTypes[].category` | `issue`, `accountNotification` or `scheduledChange`. The model enum also has `investigation`, which it documents as not supported, so the file cannot use it. |
| `eventTypes[].actionability`, `personas` | Optional: the model enums, each persona at most once. |
| `events[].arn` | `arn:aws:health:<region>::event/<service>/<event type code>/<id>`, the format the Event documentation gives, at most 1,600 characters, unique. The Region, service and event type code are taken from the ARN, and the service and code must name an event type of the file. The Region must be a Region the simulator serves. |
| `events[].availabilityZone` | Optional: the model's pattern, and it must begin with the event Region (the simulator's rule). |
| `startTime`, `endTime`, `lastUpdatedTime` | RFC 3339 timestamps. `startTime` and `lastUpdatedTime` are required; `endTime` is optional and must be after `startTime`. Every timestamp of the file, entities included, is truncated to milliseconds, the precision of the wire, so a time read from a response matches itself in a time-range filter. |
| `eventScopeCode` | `PUBLIC` with no `affectedAccounts`, or `ACCOUNT_SPECIFIC` with 1 to 100 distinct 12-digit account IDs. `NONE` is refused; the model uses it only for an invalid ARN. |
| `description` | Optional, at most 10,000 characters. |
| `metadata` | Optional, at most 20 entries; keys of 1 to 32,766 and values of at most 32,766 characters (the model's limits). |
| `entities[]` | At most 100 per event. `entityValue` has 1 to 1,224 characters; `awsAccountId` is a 12-digit account ID and, for an `ACCOUNT_SPECIFIC` event, one of its affected accounts; an account and value pair appears once per event. `statusCode` is `IMPAIRED`, `UNIMPAIRED`, `UNKNOWN`, `PENDING` or `RESOLVED`; `lastUpdatedTime` is required; `entityUrl` is optional, at most 2,048 characters; `metadata` holds at most 20 entries of at most 1,024 characters (the model's limits). Entity tags are not part of the file, because the model documents that tags are not supported. |

Local limits (the simulator's choice): 100 event types, 500 events, 100 entities per event, 100 affected accounts per event, 20 metadata entries, 10,000 description characters and 2,048 entity URL characters.

## Behaviour

| Operation | Simulated behaviour |
| --- | --- |
| DescribeEvents | The visible events, sorted by `lastUpdatedTime`, most recent first, as the API reference documents, then by ARN. The members of `filter` combine with AND and the values of one member with OR. A time range matches inclusively, as the DateTimeRange documentation states, and needs `from` or `to`. `entityArns` and `entityValues` match only events that have such a visible entity; AWS may also return public events in that case. `tags` filters are refused with `ValidationException` because the model documents that tags are not supported. A filter on the category `investigation` matches nothing. |
| DescribeEventDetails | For each named ARN, a visible event goes to `successfulSet` with its description and metadata. Any other ARN goes to `failedSet` with `errorName` `ResourceNotFoundException`. AWS documents no `errorName` values, so this name is the simulator's choice. |
| DescribeAffectedEntities | The visible entities of the visible named events, in the order of the named ARNs and of the file. Filters: `entityArns`, `entityValues`, `lastUpdatedTimes` and `statusCodes`. `tags` is refused as above. |
| DescribeEntityAggregates | For each named visible event, or for every visible event when `eventArns` is omitted (the simulator's choice), the number of visible entities and the count per entity status. An ARN that is not visible is left out. |
| DescribeEventAggregates | The number of matching events per `eventTypeCategory`, the only documented `aggregateField`. Categories with no event are left out. The filter is the one of DescribeEvents. |
| DescribeEventTypes | The event types of the file in file order (the API reference says "in no particular order"), filtered by `eventTypeCodes`, `services`, `eventTypeCategories`, `actionabilities` and `personas`. |

Visibility is evaluated on every read against the simulator account (`000000000000`) and the engine clock, with no background process.

- A `PUBLIC` event is visible to the account. An `ACCOUNT_SPECIFIC` event is visible only when the account is one of its `affectedAccounts`.
- An affected entity is visible only when its `awsAccountId` is the simulator account, and only under a visible event.
- `statusCode` is derived by the simulator from the clock: `upcoming` before `startTime`, `closed` from `endTime`, otherwise `open`. The API reference does not relate the status to the event times; this rule is the simulator's.
- `lastUpdatedTime` is the latest of the file's `lastUpdatedTime` and the `startTime` and `endTime` the clock has reached.
- A closed event is no longer reported 90 days after its `endTime`. The user guide says events can be viewed "for up to 90 days"; applying the period from `endTime` is the simulator's interpretation. An event without `endTime` stays reported.
- Entity status, entity `lastUpdatedTime`, descriptions and metadata never change.
- `entityArn` is derived in the documented format `arn:aws:health:<event Region>:<account>:entity/<id>`, where the identifier is 32 hexadecimal digits of a SHA-256 digest of the event ARN, account and entity value. Real entity identifiers differ.

Timestamps are epoch seconds on the JSON wire, with milliseconds.

## Paging, locale and errors

`maxResults` is 10 to 100, the model's range. `DescribeEventTypes` returns 30 items by default, as its API reference documents. The other lists return 100 by default; the API reference states no default, so this is the simulator's choice. A `nextToken` is bound to its operation, to the other input members of the request and to the loaded file. A token that does not match answers HTTP 400 `InvalidPaginationToken`, as the API reference documents. Page boundaries follow the order evaluated at each request, so when the clock reorders events between two pages a page can repeat or skip one.

`locale` accepts only `en`: the model documents English as "the default and the only supported value". Any other value answers HTTP 400 `UnsupportedLocale`.

An IAM denial answers HTTP 403 `AccessDeniedException`, as the Health Common Errors page lists it. An input that breaks a model constraint answers HTTP 400 `ValidationException`, as for the other JSON services of the simulator; the Common Errors page names the HTTP 400 input error `ValidationError`, and which name AWS Health returns is not verified. The API requires a Business Support+, Enterprise Support or Unified Operations plan, and an account without one receives `SubscriptionRequiredException`. The simulator models no Support plan and never returns that error.

## Region and IAM

The service is global. The user guide lists the active endpoint (signing Region `us-east-1`), the passive endpoint (signing Region `us-east-2`) and a global endpoint that signs for the active Region. The simulator serves requests signed for `us-east-1`. A request signed for `us-east-2` returns the same data only when the simulator serves that Region, and the shipped Region list does not include it. A request signed for any other Region answers HTTP 400 `ValidationException`. This differs from AWS: an SDK client configured for any Region other than `us-east-2` resolves to the global endpoint, signs for `us-east-1` and succeeds.

IAM follows the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/health/health.json). `health:DescribeEventDetails` and `health:DescribeAffectedEntities` take the `event` resource: each named event ARN is checked before anything is looked up, and a denial of any of them refuses the whole request, whether or not the event exists. AWS's behaviour for a request that names allowed and denied events together is not documented. `DescribeEvents`, `DescribeEventAggregates`, `DescribeEntityAggregates` and `DescribeEventTypes` have no resource and are checked on `*`. The condition keys `health:eventTypeCode`, `health:service`, `aws:RequestTag` and `aws:TagKeys` are not evaluated.

## Console and SDK

Open **AWS service catalog** and select **AWS Health**. The panel lists the visible events ten per page, following `nextToken`. Selecting an event loads its details and every page of its affected entities, each with its own error. Selecting another event clears the previous details at once and abandons the earlier load. The panel calls the same API as boto3.

`test/e2e/catalog_fixtures/health.json` runs with the catalog fixtures (`test/e2e/aws_catalog_fixtures.py`), with the events of `test/e2e/health_events.py` loaded through the flag. It checks a second team without the file and a restart. `test/e2e/health_workflow.py` drives the SDK and the console through a restart and is run by hand.

Official references: [AWS Health API](https://docs.aws.amazon.com/health/latest/ug/health-api.html) · [Concepts](https://docs.aws.amazon.com/health/latest/ug/aws-health-concepts-and-terms.html) · [DescribeEvents](https://docs.aws.amazon.com/health/latest/APIReference/API_DescribeEvents.html) · [DescribeEventDetails](https://docs.aws.amazon.com/health/latest/APIReference/API_DescribeEventDetails.html) · [DescribeAffectedEntities](https://docs.aws.amazon.com/health/latest/APIReference/API_DescribeAffectedEntities.html) · [DescribeEntityAggregates](https://docs.aws.amazon.com/health/latest/APIReference/API_DescribeEntityAggregates.html) · [DescribeEventAggregates](https://docs.aws.amazon.com/health/latest/APIReference/API_DescribeEventAggregates.html) · [DescribeEventTypes](https://docs.aws.amazon.com/health/latest/APIReference/API_DescribeEventTypes.html) · [Common errors](https://docs.aws.amazon.com/health/latest/APIReference/CommonErrors.html) · [Service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/health/health.json)
