# Amazon DevOps Guru

The simulator serves the DevOps Guru resource collection, insights, recommendations, events and insight feedback. It performs no DevOps Guru analysis: insights are the output of AWS machine-learning analysis of CloudWatch metrics, CloudTrail and CodeDeploy events, no API operation lets a caller author one, and the simulator has none of its own. The insights, their recommendations and their events come only from a JSON file the operator names with `--devopsguru-insights-file`; every value in it is operator-supplied synthetic data. The resource collection, deleted insights and feedback live in the team's SQLite database. Nothing leaves the process.

This page records what the pinned official model (botocore 1.41.6, API version 2020-12-01, REST-JSON, signing name `devops-guru`) and the AWS documentation fix, what the simulator decides for itself, and what could not be checked. Pages read on 2026-12-11: the API reference pages of the ten served operations, `CommonErrors`, `TagCollection`, `UpdateTagCollectionFilter`, `SearchInsightsFilters`, `ListInsightsStatusFilter`, `ListEventsFilters`, `EventTimeRange` and `InsightFeedback`; the user guide pages "Amazon DevOps Guru end of support", "Quotas for Amazon DevOps Guru", "Choose your DevOps Guru analysis coverage", "Working with insights", "Use tags to identify resources in your DevOps Guru applications" and "Use AWS CloudFormation stacks to identify resources in your DevOps Guru applications"; and the general reference page "Amazon DevOps Guru endpoints and quotas".

## End of support

The user guide page "Amazon DevOps Guru end of support" states that DevOps Guru stopped accepting new customers on October 29, 2026, that current customers can continue to use it until September 30, 2027, and that after that date the console, the resources and the API operations are no longer available and previously generated insights are no longer retrievable. The page names no time zone and no error code.

- A process started with the operator file models an existing customer: the file is that account's insight history.
- Without the file the account is a new customer. `UpdateResourceCollection` with `Action` `ADD` answers `ValidationException` (HTTP 400) once the engine clock reaches 2026-10-29T00:00:00Z, unless a resource collection is already stored in any Region of the team's database. Reads still answer (empty).
- From 2027-10-01T00:00:00Z every DevOps Guru operation answers `ValidationException` (HTTP 400).
- UTC midnight and `ValidationException` are the simulator's choices.

## Operations

| Operation | Status | Notes |
| --- | --- | --- |
| GetResourceCollection | Served | `AWS_CLOUD_FORMATION` answers the stack names, `AWS_TAGS` the tag key and its values, in insertion order, 500 per page with a UUID `NextToken` (no page size is documented). An empty collection answers an empty list. `AWS_SERVICE` answers `ValidationException`: the reference does not say what it returns. |
| UpdateResourceCollection | Served | See "Resource collection". Answers HTTP 200 with an empty body. |
| ListInsights | Served | `StatusFilter` takes exactly one of `Ongoing`, `Closed` (with `EndTimeRange`) or `Any` (with `StartTimeRange`); the reference says "You can specify one status filter". Only the requested `Type` list is returned. |
| SearchInsights | Served | `StartTimeRange` and `Type` are required. `Filters` are joined with AND, as `SearchInsightsFilters` states. |
| DescribeInsight | Served | `ReactiveInsight` or `ProactiveInsight` with `Description` and `SsmOpsItemId` from the file. |
| DeleteInsight | Served | Removes the insight, its recommendations, events and feedback. The reference states no condition, so an ongoing insight can be deleted too. HTTP 200 with an empty body. |
| ListRecommendations | Served | Every recommendation in one page (the model's list holds at most 10). `Locale` is accepted only as `EN_US` (see "Limits"). |
| ListEvents | Served | `Filters` are combined with AND (the reference does not say how; the simulator's choice). `InsightId` must name an existing insight. |
| PutFeedback | Served | Requires `InsightFeedback` with `Id` and `Feedback`; replaces earlier feedback of the same insight. HTTP 200 with an empty body. |
| DescribeFeedback | Served | With `InsightId`, that insight's feedback or no member; without, the most recent feedback in the account and Region, as the reference describes ("Returns the most recent feedback submitted in the current AWS account and Region"). |
| AddNotificationChannel, DescribeAccountHealth, DescribeAccountOverview, DescribeAnomaly, DescribeEventSourcesConfig, DescribeOrganizationHealth, DescribeOrganizationOverview, DescribeOrganizationResourceCollectionHealth, DescribeResourceCollectionHealth, DescribeServiceIntegration, GetCostEstimation, ListAnomaliesForInsight, ListAnomalousLogGroups, ListMonitoredResources, ListNotificationChannels, ListOrganizationInsights, RemoveNotificationChannel, SearchOrganizationInsights, StartCostEstimation, UpdateEventSourcesConfig, UpdateServiceIntegration | HTTP 501 `UnknownOperationException` | Anomalies, health and overview figures, cost estimates and monitored resources would be analysis results the simulator does not compute; notification channels would deliver nothing; organization views need an organization-wide DevOps Guru setup. |

IAM follows the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/devops-guru/devops-guru.json): one `devops-guru:<Operation>` action per served operation, on `*` (none of the served operations names a resource type), with no dependent actions. Authorization comes before anything is read, so a denied caller cannot tell an existing insight from a missing one. The condition key `devops-guru:ServiceNames` (ListAnomaliesForInsight, SearchInsights) is not evaluated. `AccountId` (DescribeInsight, ListRecommendations, ListEvents) must be the simulator account or the request answers `ValidationException`.

## Errors

The status codes are those of each operation's "Errors" section.

| Situation | Response |
| --- | --- |
| Invalid or unsupported input, a bad page token, end of support, a refused new customer | `ValidationException`, HTTP 400 |
| Insight missing, deleted, not started yet or in another Region | `ResourceNotFoundException`, HTTP 404, with `ResourceId` (the insight ID) and `ResourceType` `Insight` |
| Missing IAM permission | `AccessDeniedException`, HTTP 403 |
| Operation not served | `UnknownOperationException`, HTTP 501 |

`ConflictException` (DeleteInsight, PutFeedback, UpdateResourceCollection) is never returned: its reference text, "An exception that is thrown when a conflict occurs.", does not say what conflicts. The "Common Errors" page gives `ThrottlingException` as HTTP 400 while the operation pages give 429; the simulator does not throttle.

## Insight state

- Insight status is evaluated on every read against the engine clock, without a background process. An insight exists from its `InsightTimeRange.StartTime`, is `ONGOING` until its `EndTime` and `CLOSED` from then on. `EndTime` is reported only once the insight is closed. An insight whose start is in the future answers `ResourceNotFoundException`. The documentation does not say when AWS closes an insight; the file's `EndTime` decides it.
- An event is listed from its `Time`.
- Insights are ordered by `StartTime`, newest first, then by `Id`; events by `Time`, newest first, then by `Id` (the reference states no order).
- Insights are not filtered by the stored resource collection: the operator file states what the analysis found.
- `ListInsights` and `SearchInsights` `MaxResults` is 1 to 100 (the model) and defaults to 100; `ListEvents` is 1 to 200 and defaults to 200. The defaults are the simulator's choice; the reference states none. A page token is a UUID, as the model's `UuidNextToken` pattern requires, bound to the operation, Region and filters (not `MaxResults`); it stops being valid if the item it follows is deleted.
- Time ranges are inclusive and `FromTime` must not be after `ToTime` (`ValidationException`).
- `SearchInsights`: the values of one filter match with OR and an empty filter list matches everything; `ResourceCollection` matches an insight that shares a stack name, or the tag key and a value; `ServiceCollection` matches one that shares a service name. This is the simulator's interpretation; the reference only says the filter types are joined with AND. `ListEvents` `ResourceCollection` matches the same way.
- A deleted insight ID is kept per Region (`aws_devopsguru_deleted`) for as long as the team database exists, so the insight stays deleted after a restart; the row holds only the Region, ID and deletion time.

## Resource collection

- One collection per Region: CloudFormation stack names, or one tag key with its values, never both. The user guide offers stacks, tags, all account resources or none as separate choices and says "If you use AWS tags to specify which resources to analyze, you can use tags with only one key". A request naming both kinds, a second tag key, or the kind the Region does not use answers `ValidationException`. The API reference itself states no such rule, so the error code is the simulator's choice.
- At most 1,000 stacks per account and Region: the quota "Maximum number of AWS CloudFormation stacks you can specify" on the quotas page (the model's documentation strings still say 500). At most 100 stack names or tag values per request (the model's `UpdateStackNames` and `UpdateTagValues`). At most 1,000 stored tag values per Region (a simulator limit; no quota is documented).
- `AppBoundaryKey` must begin with `Devops-guru-` in any letter case. The model's documentation string says "The string used for a key in a tag that you use to define your resource coverage must begin with the prefix Devops-guru-" and that the case can be whatever you choose; the HTML reference pages read on 2026-12-11 did not repeat the rule. Keys are otherwise case-sensitive (`TagCollection`: "Tag keys are case-sensitive"). Patterns and lengths are those of the model (stack name `^[a-zA-Z*]+[a-zA-Z0-9-]*$`, 1 to 128 characters; tag key 1 to 128; tag value 0 to 256).
- `ADD` with a key and no values stores the key alone. `REMOVE` removes the named values, or the key with all its values when no value is named. Removing a stack, key or value that is not stored answers `ValidationException`; repeated names in one request count once.
- `*` as a stack name or tag value is stored as written. Its meaning is not documented and it selects nothing in the simulator.
- The API reference says UpdateResourceCollection "also creates the IAM role required for you to use DevOps Guru". The simulator creates no role.

## Operator file

```json
{"Insights": [
  {"Region": "us-east-1", "Type": "REACTIVE", "Id": "orders-errors", "Name": "Lambda errors in orders", "Severity": "HIGH",
   "Description": "Synthetic insight.", "SsmOpsItemId": "oi-1",
   "InsightTimeRange": {"StartTime": "2026-11-01T00:00:00Z", "EndTime": "2026-11-02T00:00:00Z"},
   "ResourceCollection": {"CloudFormation": {"StackNames": ["orders"]}},
   "ServiceCollection": {"ServiceNames": ["LAMBDA"]},
   "AssociatedResourceArns": ["arn:aws:lambda:us-east-1:111122223333:function:orders"],
   "Recommendations": [{"Name": "Raise concurrency", "Description": "Increase reserved concurrency."}],
   "Events": [{"Id": "e1", "Time": "2026-11-01T00:05:00Z", "EventSource": "lambda.amazonaws.com", "Name": "UpdateFunctionCode",
               "DataSource": "AWS_CLOUD_TRAIL", "EventClass": "DEPLOYMENT"}]}
]}
```

- One top-level member `Insights`. Each entry names `Region` (a Region the simulator serves) and `Type` (`REACTIVE` or `PROACTIVE`), and takes the members of the official summary shape (`ReactiveInsightSummary` or `ProactiveInsightSummary`: `Id`, `Name`, `Severity`, `InsightTimeRange`, `PredictionTimeRange` for proactive insights only, `ResourceCollection`, `ServiceCollection`, `AssociatedResourceArns`), `Description` and `SsmOpsItemId`, a list of official `Recommendation` objects and a list of official `Event` objects. Every member is validated against its official shape: names are exact, enums, patterns and lengths apply. `Status` is refused because it is computed from the clock.
- `Id`, `Name`, `Severity` and `InsightTimeRange.StartTime` are required; an event needs `Id` (at most 100 characters) and `Time`. Insight IDs are unique in the file; event IDs are unique per Region. `EndTime` must not be before `StartTime`.
- Timestamps are RFC 3339 text or epoch seconds, with at most millisecond precision, between 1970 and 9999.
- Local bounds (the simulator's choices): at most 1 MiB, 500 insights, 50 events per insight, nesting depth 16, 2,048 characters per text value; no control characters (U+0000 to U+001F and U+007F) anywhere; duplicate keys and a second document are refused.
- The file must be a regular file. It is validated whole at start-up (a bad file stops the start), read once, and cannot change while the process runs. Deletions and feedback refer to insight IDs, so an insight removed from the file is no longer listed and its stored feedback is not reported.

## Limits

- No analysis, anomalies, metrics, log groups, notifications, Systems Manager OpsItems, cost estimates, organizations or service integrations.
- Recommendations are returned as written in the file, so `ListRecommendations` accepts `Locale` only as `EN_US`; any other locale answers `ValidationException`.
- DevOps Guru is offered in 16 Regions (general reference); the simulator's four Regions (us-east-1, us-west-2, ap-northeast-1, eu-west-1) are among them. Each Region has its own collection, deletions and feedback; an insight is visible only in the Region its entry names.
- Each team runs its own process and database: the operator file is per process, and the state of one team is not visible to another.

## Console

The catalog page of Amazon DevOps Guru shows the insights of the chosen type and status one page at a time (Previous and Next follow `NextToken`), the selected insight with its recommendations, events (every page) and feedback, feedback and deletion of the selected insight, and the resource collection (every page of stacks and tag values) with Add and Remove. A selection change aborts the previous insight's load and drops its result; writes are sent only for the insight whose detail is shown.

## Tests and evidence

- Go: `go test -race -count=1 -run TestDevOpsGuru ./internal/aws/catalog/` (wire shapes and timestamp types, clock-evaluated status, filters, page tokens, IAM allow, implicit and explicit deny with no side effect, Region isolation, restart, quotas, the operator file's validation, storage faults with atomic rollback, concurrent writes, 501 for unbound operations, end-of-support dates) and `go test -run TestDevOpsGuruInsightsFileIsValidatedAtStartUp ./cmd/simulator/`.
- SDK: `test/e2e/catalog_fixtures/devops-guru.json` runs with the catalog fixtures (`python -B test/e2e/aws_catalog_fixtures.py devops-guru`, started with the synthetic file of `test/e2e/devops_guru.py`, a second team without it, and a restart). `test/e2e/devops_guru_workflow.py` drives paging, Region isolation, feedback, deletion and a restart with boto3; no CI step runs it, so it is run by hand.
- Console: `node --test tools/console/test/devops-guru.test.mjs`.
- Formal: `formal/DevOpsGuruInsights.tla` (registered in `formal/models.json` with its mutants). Bounded model checking is not an implementation proof.
- The fixture and the workflow script use real time: they assume the clock is before 2027-10-01, when every operation is refused.
