# AWS Compute Optimizer

Compute Optimizer recommendations are the result of an AWS analysis of CloudWatch metrics. No operation of the API takes utilization data or lets a caller author a recommendation, so the simulator has none of its own and runs no analysis. The operator supplies EC2 instance recommendations and the utilization samples behind them, as synthetic data with a stated provenance, in a JSON file named at start-up. The enrollment (opt-in) status is a real stored record of the team's SQLite database, and recommendations are served only while a Region is opted in.

Three of the 28 operations of the pinned official model (botocore 1.41.6, API version 2019-11-01, JSON 1.0, target prefix `ComputeOptimizerService`, signing name `compute-optimizer`) are served: `GetEnrollmentStatus`, `UpdateEnrollmentStatus` and `GetEC2InstanceRecommendations`. Every other operation of the model answers HTTP 501 `UnknownOperationException`.

## Decisions fixed from the official sources

| Subject | Source read | Decision |
| --- | --- | --- |
| Operations, members, enumerations, `maxResults` 0 to 1,000 | Pinned botocore model | Input is validated against the model; members the simulator would ignore are refused. |
| `status` values | [UpdateEnrollmentStatus](https://docs.aws.amazon.com/compute-optimizer/latest/APIReference/API_UpdateEnrollmentStatus.html): "The `Pending` and `Failed` options cannot be used to update the enrollment status of an account" | `Active` and `Inactive` are accepted; `Pending` and `Failed` answer `InvalidParameterValueException`. |
| Opt-out with member accounts | [Opting out of Compute Optimizer](https://docs.aws.amazon.com/compute-optimizer/latest/ug/account-opt-out.html): "If you specify this parameter when opting out with this command, an error occurs" | `Inactive` with `includeMemberAccounts` true answers `InvalidParameterValueException` (the page does not name the error code). |
| Repeating the current status | None found. The "You can opt in again" note of [Opting in to AWS Compute Optimizer](https://docs.aws.amazon.com/compute-optimizer/latest/ug/account-opt-in.html) is about re-enabling trusted access for an organization with `--include-member-accounts`, which the simulator refuses; neither that page nor [UpdateEnrollmentStatus](https://docs.aws.amazon.com/compute-optimizer/latest/APIReference/API_UpdateEnrollmentStatus.html) says what repeating an account's current status does. | Simulator choice: repeating the current status succeeds and changes nothing. |
| HTTP status of errors | The "Errors" section of [GetEC2InstanceRecommendations](https://docs.aws.amazon.com/compute-optimizer/latest/APIReference/API_GetEC2InstanceRecommendations.html) and [GetEnrollmentStatus](https://docs.aws.amazon.com/compute-optimizer/latest/APIReference/API_GetEnrollmentStatus.html) | `AccessDeniedException` 403, `OptInRequiredException` 403, `InvalidParameterValueException` 400, `InternalServerException` 500. |
| One account per request | GetEC2InstanceRecommendations, `accountIds`: "Only one account ID can be specified per request" | More than one entry answers `InvalidParameterValueException`. |
| Statistic of utilization metrics | [UtilizationMetric](https://docs.aws.amazon.com/compute-optimizer/latest/APIReference/API_UtilizationMetric.html): the API returns "utilization metrics using only the `Maximum` statistic, which is the highest value observed during the specified period" | Each metric is the highest of the file's samples, with statistic `Maximum`. |
| Projected metrics | Pinned model, `InstanceRecommendationOption`: "The `Cpu` and `Memory` metrics are the only projected utilization metrics returned" | An option's projected samples may name only `Cpu` and `Memory`. |
| Finding classifications | [Viewing EC2 instance recommendations](https://docs.aws.amazon.com/compute-optimizer/latest/ug/view-ec2-recommendations.html), "Finding classifications" | The file check below. |
| Filter values | [Filter](https://docs.aws.amazon.com/compute-optimizer/latest/APIReference/API_Filter.html) | `Finding`, `RecommendationSourceType`, `FindingReasonCodes`, `InferredWorkloadTypes` with the listed values. |
| IAM | [Service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/compute-optimizer/compute-optimizer.json) | `compute-optimizer:<Operation>` on `*`; it lists no resource type and no dependent action for the three operations. |
| Quotas | [AWS Compute Optimizer endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/compute-optimizer.html) | The only quota listed is 5 API calls per second per account in each Region. The simulator does not throttle. |
| Availability | The same endpoints page lists regional endpoints. No end-of-support notice for the service was found on the pages read. | Served in the simulator's Regions. |

Not stated by the pages read, so chosen by the simulator and not verified against AWS: whether enrollment is kept per Region or per account (the simulator keeps it per Region), whether a repeated status changes `lastUpdatedTimestamp` (it does not), what `includeMemberAccounts` true does for an account that is not an organization management account (refused), the default page size (100), what `maxResults` 0 means (the default), how filters combine (AND across filters, OR across the values of one), the codes of the `errors` list (the list is always empty), and the answer for another account's ID in `accountIds` (`InvalidParameterValueException`).

Dependencies: on AWS the service reads CloudWatch metrics and EC2 configuration, creates a service-linked role on opt-in and can use AWS Organizations and Cost Explorer. The simulator connects to none of them: it reads no local EC2, CloudWatch, IAM, Organizations or Cost Explorer state, creates no role, and returns no savings estimate.

## Operator-supplied recommendations

```
tenkacloud-simulator --compute-optimizer-recommendations-file recommendations.json
```

The file is one JSON document, at most 1 MiB, a regular file (not a link or device), read once at start-up. It is validated whole and a bad file stops the start with an error; nothing is half loaded. At start-up the simulator prints the number of recommendations, the stated provenance and the SHA-256 of the file. The official response shapes have no member for provenance, so it is not part of any API response. Without the flag an opted-in Region lists no recommendation.

```json
{"provenance": {"source": "Synthetic data for the rightsizing exercise", "generatedBy": "operations team"},
 "instanceRecommendations": [{
  "instanceArn": "arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef0",
  "instanceName": "web-1", "currentInstanceType": "m5.xlarge", "instanceState": "running",
  "finding": "Overprovisioned", "findingReasonCodes": ["CPUOverprovisioned"],
  "currentPerformanceRisk": "VeryLow", "inferredWorkloadTypes": ["Nginx"], "lookBackPeriodInDays": 14,
  "utilizationSamples": [{"name": "Cpu", "values": [12.5, 40.125, 33]}],
  "recommendationOptions": [{"instanceType": "m5.large", "rank": 1, "performanceRisk": 1.5,
    "migrationEffort": "VeryLow", "platformDifferences": [],
    "projectedUtilizationSamples": [{"name": "Cpu", "values": [25, 80.25]}]}]}]}
```

The reader walks the file strictly: a member name must be exact (a different letter case is refused), appear once per object and belong to the file's format, no value may be `null` (leave an optional member out instead; a `null` sample would otherwise read as 0), and exactly one JSON document may follow. Checks:

- `provenance.source` and `provenance.generatedBy` are required, 1 to 255 printable ASCII characters.
- `instanceArn` is `arn:aws:ec2:<region>:<12-digit account>:instance/i-<8 or 17 hexadecimal digits>`, unique in the file, in the simulator's account and in a Region the simulator serves (otherwise the start stops).
- `currentInstanceType` and each option's `instanceType` look like `m5.large`. They are not checked against a list of EC2 instance types.
- `finding` is `Underprovisioned`, `Overprovisioned` or `Optimized`. As the user guide defines them, an under-provisioned instance needs at least one `...Underprovisioned` reason code, an over-provisioned one needs at least one `...Overprovisioned` code and no under-provisioned one, and an optimized one has no reason code. Reason codes, `instanceState`, `currentPerformanceRisk`, `inferredWorkloadTypes`, `migrationEffort` and `platformDifferences` take the values of the pinned model, each at most once.
- `lookBackPeriodInDays` is 14, 32 or 93 (the periods of the model's `LookBackPeriodPreference`).
- `utilizationSamples` names at least one metric of the model's `MetricName`, each once, with 1 to 2,232 values that are not negative; `Cpu`, `Memory`, `GPU_PERCENTAGE` and `GPU_MEMORY_PERCENTAGE` are at most 100.
- `recommendationOptions` holds 1 to 3 options (the user guide's instance details page "lists up to three optimization recommendations") in rank order from 1, with `performanceRisk` 0 to 4 as modeled.

Local limits (the simulator's choice): 200 instance recommendations, 2,232 samples per metric, 1 MiB.

## Behaviour

| Operation | Simulated behaviour |
| --- | --- |
| GetEnrollmentStatus | Returns the Region's stored `status` (`Inactive` until the first opt-in), `memberAccountsEnrolled` false, and `lastUpdatedTimestamp` (epoch seconds with milliseconds) once the status has changed. `statusReason` and `numberOfMemberAccountsOptedIn` are never returned. |
| UpdateEnrollmentStatus | `Active` or `Inactive` takes effect at once and is stored. `Pending` and `Failed` are never reported, no service-linked role is created, and no analysis delay exists. A request that repeats the current status changes nothing. `includeMemberAccounts` true is refused. |
| GetEC2InstanceRecommendations | `OptInRequiredException` (HTTP 403) unless the Region is `Active`. Returns the file's entries whose ARN is in the request's Region, in file order, restricted by `instanceArns` and `filters`. `accountId` and `recommendationSources` are derived from the instance ARN. `maxResults` 0 to 1,000 (0 or absent means 100); `nextToken` is bound to the operation, Region, filters and loaded file. `recommendationPreferences.cpuVendorArchitectures` is refused. |

Members the model types as `double` (`lookBackPeriodInDays`, `performanceRisk` and metric `value`) are written as JSON numbers without a fraction part when they are whole (`14`, not `14.0`), as the catalog engine writes every `double` of every service, so boto3 reads such a value as an `int` where AWS sends `14.0` and boto3 reads a `float`. The numeric value is the same.

Not returned: `lastRefreshTimestamp`, `savingsOpportunity`, `savingsOpportunityAfterDiscounts`, `effectiveRecommendationPreferences`, `tags`, `externalMetricStatus`, GPU information, `idle`, and entries of the `errors` list. An `instanceArns` entry without a recommendation is left out of the result. The `tag:key` and `tag-key` filters that the Filter page describes cannot be sent, because the pinned model's filter name enumeration does not hold them. Opting out withdraws the recommendations; opting in again serves the file at once, whereas AWS deletes the data and takes up to 24 hours to generate recommendations again.

Not served (HTTP 501): Auto Scaling group, EBS volume, Lambda function, ECS service, license, RDS database and idle recommendations, projected metrics, recommendation summaries, recommendation preferences, export jobs and `GetEnrollmentStatusesForOrganization`.

## Storage, limits and IAM

The enrollment status is kept in the team's own SQLite table `aws_co_enrollment`, one row per Region that has changed its status; start-up writes no row and reads none. This is the first release of the service, so no rows of an earlier version exist. A stored status the service never writes answers HTTP 500 and is left as it was. A refused, denied, failed or cancelled update changes nothing. Recommendations are held in memory from the file and are not stored.

IAM follows the service authorization reference: `compute-optimizer:GetEnrollmentStatus`, `compute-optimizer:UpdateEnrollmentStatus` and `compute-optimizer:GetEC2InstanceRecommendations`, each checked once on resource `*`. Authorization comes before the enrollment check and before any read, so a denied caller learns neither the status nor a recommendation. The condition key `compute-optimizer:ResourceType` is not evaluated.

## Console and SDK

Open **AWS service catalog** and select **AWS Compute Optimizer**. The panel shows the enrollment status of the selected Region, opts the Region in and out, reads the status and the list again with **Reload** (the way out after a failed status read, when neither write button can be used), and lists the EC2 instance recommendations ten per page, following `nextToken`. It calls the same API as boto3. `test/e2e/compute_optimizer_workflow.py` drives the SDK and the console through restarts with two team processes and denied participants, and sends both reads from the API reference; the `service-scripts` job of a manual CI run starts it, while the SDK lifecycle in `test/e2e/catalog_fixtures/compute-optimizer.json` runs with the catalog fixtures.

The finite model `formal/ComputeOptimizerEnrollment.tla` checks the opt-in gate, Region isolation and refusals without side effects for two Regions; it is not a proof of the Go code.
