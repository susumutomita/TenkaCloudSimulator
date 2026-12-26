# AWS Trusted Advisor

Trusted Advisor produces checks, recommendations and resource findings from a real account, and no operation of its API lets a caller author them. The simulator serves two kinds, and every result names its own:

- **Evaluated.** Two checks whose criteria AWS publishes, applied by the simulator to its own EC2 security groups and S3 buckets each time a caller reads them. No option is needed.
- **Authored.** Synthetic checks, recommendations and resources that the operator writes in a JSON file named at start-up. Nothing is inspected for them.

Neither kind is an AWS finding. What the simulator stores is what a caller authors through the API: the lifecycle stage of a prioritized recommendation and the exclusion status of a standard recommendation's resources. All other Trusted Advisor checks, organization views and the support plan requirement are outside this workflow ([issue #213](https://github.com/susumutomita/TenkaCloudSimulator/issues/213)).

The pinned official model is botocore 1.41.6, `trustedadvisor` API version 2022-09-15, REST JSON. Six of its eleven operations are served; the five organization operations answer HTTP 501 `UnknownOperationException`. [Get started with the Trusted Advisor API](https://docs.aws.amazon.com/awssupport/latest/user/get-started-with-aws-trusted-advisor-api.html) · [API reference](https://docs.aws.amazon.com/trustedadvisor/latest/APIReference/Welcome.html)

## Evaluated checks

| Check | Published criteria | What the simulator evaluates |
| --- | --- | --- |
| `HCP4007jGY` [Security Groups - Specific Ports Unrestricted](https://docs.aws.amazon.com/awssupport/latest/user/security-checks.html#security-groups-specific-ports-unrestricted) | Inbound IPv4 rules open to `0.0.0.0/0`. Green: port 25, 80, 443 or 465. Red: port 20, 21, 22, 1433, 1434, 3306, 3389, 4333, 5432 or 5500. Yellow: any other port. | The security groups of every Region, owned by EC2 or by a CloudFormation stack. One resource for each open rule, and one `ok` resource for a group without one. |
| `R365s2Qddf` [Amazon S3 Bucket Versioning](https://docs.aws.amazon.com/awssupport/latest/user/fault-tolerance-checks.html#amazon-s3-bucket-versioning) | Green: versioning is enabled. Yellow: it is not enabled, or is suspended. | Every bucket, one resource each. |

Red is `error`, yellow `warning` and green `ok`. Each check has one standard recommendation, `simulator-evaluated-<check ID>`, also when there is no resource (status `ok`, all counts 0). The results are computed inside the request and never stored, so they follow the resources at once; `lastUpdatedAt` is the time of the request.

The simulator's own rules, where AWS publishes none:

- A port range is red when it contains a red port and yellow otherwise.
- A resource ID is `<Region>-<group ID>-<protocol>-<from>-<to>`, `<Region>-<group ID>` for a group without an open rule, or the bucket name with `_` for each dot.
- The metadata columns are the report columns of the check without **Status**, a member of its own, and **Association**, which the simulator does not track. `Security Group Name` is empty for a group of a CloudFormation stack, whose name the simulator does not keep. `MFA Delete Enabled` is always `No`, because the S3 API here refuses MFA Delete.

The check reads the inbound IPv4 CIDR rules of TCP and UDP and of all protocols, both those of a CloudFormation template and those that `AuthorizeSecurityGroupIngress` saved. It reads no ICMP rule and no IPv6, prefix list or security group source.

## Provenance

| Where | Evaluated | Authored |
| --- | --- | --- |
| `metadata.simulatorProvenance` of every check and resource | `evaluated by the simulator over its own resources, not by AWS; criteria: <page>` | `operator-supplied data file; not evaluated` |
| Recommendation ID, and so the ARN of the recommendation and its resources | starts with `simulator-evaluated-` | never does |

The start-up validation refuses a file that uses the ID of an evaluated check, a recommendation ID with that prefix or a `simulatorProvenance` metadata entry, and an authored recommendation can name only a check of the file. `source` is not a marker: the evaluated checks report `ta_check`, and a file may too.

## Operator-supplied data

```
tenkacloud-simulator --trustedadvisor-data-file trustedadvisor.json
```

The file is one JSON object (`null`, an array or a scalar is refused), at most 1 MiB, a regular file (not a link or device), read once at start-up. It is validated whole and a bad file stops the start with an error; nothing is half loaded. Without the flag only the evaluated checks are served.

```json
{"language": "en",
 "checks": [{"id": "sim-check-1", "name": "Synthetic bucket check", "description": "Synthetic",
             "awsServices": ["s3"], "pillars": ["security"], "source": "manual", "metadata": {"0": "Region"}}],
 "recommendations": [
  {"id": "rec-std", "checkId": "sim-check-1", "name": "Synthetic standard", "description": "Synthetic",
   "type": "standard", "pillars": ["security"], "awsServices": ["s3"], "source": "manual",
   "lastUpdatedAt": "2026-11-01T00:00:00Z",
   "resources": [{"id": "res-1", "awsResourceId": "bucket-a", "regionCode": "us-east-1", "status": "warning",
                  "metadata": {"0": "us-east-1"}, "lastUpdatedAt": "2026-11-01T00:00:00Z"}]},
  {"id": "rec-pri", "name": "Synthetic priority", "description": "Synthetic", "type": "priority",
   "pillars": ["fault_tolerance"], "awsServices": ["rds"], "source": "manual", "lastUpdatedAt": "2026-11-02T00:00:00Z",
   "createdAt": "2026-10-30T00:00:00Z", "createdBy": "Synthetic account team", "lifecycleStage": "pending_response",
   "resources": []}]}
```

The reader walks the file strictly: a member name must be exact (a different letter case is refused) and appear once per object, metadata keys must be distinct, and exactly one JSON document may follow. The rules:

- From the pinned model: `language`, `pillars`, `source`, recommendation `type`, `lifecycleStage` and resource `status` are the model's enums; `awsServices` entries are 2 to 30 characters; `regionCode` is 9 to 20 characters. Identifiers match the `[\w-]+` part of the official ARN patterns. A check ID is at most 32 characters so its ARN fits the 64 characters of `CheckIdentifier`.
- The simulator's choices: recommendation and resource IDs are at most 64 characters and unique (resource IDs within their recommendation); at most 200 checks, 200 recommendations and 100 resources per recommendation; names at most 256 and descriptions at most 4,096 characters; 1 to 10 distinct `awsServices`; at least one distinct pillar; at most 32 metadata entries of at most 256 characters; no control characters in names, identifiers or metadata; times are RFC 3339 in UTC ending in `Z`; `regionCode` looks like a Region code; a `checkId` must name a check of the file; `costOptimizing` needs the `cost_optimizing` pillar, a non-negative `estimatedMonthlySavings` and an `estimatedPercentMonthlySavings` of 0 to 100. `lifecycleStage` is required for a priority recommendation, and `lifecycleStage`, `createdAt` and `createdBy` are refused for a standard one, because the model documents them as Trusted Advisor Priority members.

The file holds text in one language (`en` unless `language` says otherwise) and the evaluated checks are in English. `ListChecks` with a `language` lists the checks written in it, and answers `ValidationException` for a language no check has, because the simulator has no translation.

## Behaviour

| Operation | Simulated behaviour |
| --- | --- |
| [ListChecks](https://docs.aws.amazon.com/trustedadvisor/latest/APIReference/API_ListChecks.html) | The file's checks and then the evaluated ones, with ARN `arn:aws:trustedadvisor:::check/<id>`. Filters `awsService`, `pillar`, `source` and `language`. |
| [ListRecommendations](https://docs.aws.amazon.com/trustedadvisor/latest/APIReference/API_ListRecommendations.html) | Summaries with ARN `arn:aws:trustedadvisor::<account>:recommendation/<id>`. Filters `awsService`, `checkIdentifier`, `pillar`, `source`, `status`, `type`, `afterLastUpdatedAt` and `beforeLastUpdatedAt`, combined with AND; the time bounds are exclusive (the API reference states no rule). |
| [GetRecommendation](https://docs.aws.amazon.com/trustedadvisor/latest/APIReference/API_GetRecommendation.html) | The full recommendation by its ARN, including `description`, `createdBy`, `updateReason`, `updateReasonCode` and `resolvedAt` when set. An ARN of another account or partition, or an unknown ID, answers `ResourceNotFoundException`. |
| [ListRecommendationResources](https://docs.aws.amazon.com/trustedadvisor/latest/APIReference/API_ListRecommendationResources.html) | Resources with ARN `arn:aws:trustedadvisor::<account>:recommendation-resource/<recommendation>/<resource>` and their `exclusionStatus`. Filters `exclusionStatus`, `regionCode` and `status`. |
| [UpdateRecommendationLifecycle](https://docs.aws.amazon.com/trustedadvisor/latest/APIReference/API_UpdateRecommendationLifecycle.html) | Only a priority recommendation; a standard one answers `ValidationException` (the API reference says the operation supports only prioritized recommendations, not which error it answers). Allowed changes are the console actions of the [Trusted Advisor Priority user guide](https://docs.aws.amazon.com/awssupport/latest/user/trusted-advisor-priority.html): `pending_response` to `in_progress` (acknowledge), `dismissed` or `resolved`; `in_progress` to `dismissed` or `resolved`; `dismissed` to `in_progress` (reopen). Any other change, including to the current stage, answers HTTP 409 `ConflictException`. Dismissing needs `updateReasonCode`, the code `other` needs `updateReason`, and reopening needs `updateReason`, as the user guide asks for them in the console; the API rule is not documented. A change replaces the stored reason and code. `resolvedAt` is the time of the change to `resolved`. HTTP 200 with an empty body, as the API reference documents. |
| [BatchUpdateRecommendationResourceExclusion](https://docs.aws.amazon.com/trustedadvisor/latest/APIReference/API_BatchUpdateRecommendationResourceExclusion.html) | At most 25 entries per request, each with its own ARN; more entries, or an ARN given twice with any value, answer `ValidationException`. The API reference limits the list to 25 items and the current AWS Smithy model gives it 25 unique items, although the pinned botocore model allows 100. An ARN the simulator cannot find, including one of another account, is returned in `batchUpdateRecommendationResourceExclusionErrors` with `errorCode` `404` and the message of the API reference's example. A resource of a priority recommendation, which the reference says the operation does not support, is returned with `errorCode` `400` (the simulator's choice). The other entries are stored in the same transaction and take effect at once, although the reference notes AWS may take a few minutes. |

A recommendation's `status` and `resourcesAggregates` are derived from its included resources: `error` when one is `error`, else `warning` when one is `warning`, else `ok`. AWS does not document how exclusion affects them; this is the simulator's rule. `lastUpdatedAt` of an authored recommendation or resource is the latest of its file time and the times the simulator stored a change to it. `updatedOnBehalfOf` and `updatedOnBehalfOfJobTitle` are never returned because no Technical Account Manager exists. Timestamps leave as ISO 8601 strings with milliseconds, as the model's `timestampFormat` says.

`maxResults` is 1 to 200 (the model) and defaults to 100 (the simulator's choice; the API reference states no default). A page token is bound to its operation, its filters, the loaded file and, for resources, the resources that exist; a token from another request, or from before a resource came or went, answers `ValidationException`. Items keep the order of the file, then of the evaluation.

## Storage, Regions and IAM

The stored state lives in the team's own SQLite tables `aws_ta_lifecycle` and `aws_ta_exclusions` and survives a restart with the same `--state` path; start-up writes no row and never reads one. A stored stage or exclusion of a recommendation or resource that no longer exists, in the file or in the simulator, is not shown and is removed by the next successful write. A write is a request that stores a stage or an exclusion: a batch whose entries are all answered with a per-entry error stores nothing and removes nothing. Without a data file the state of its recommendations is neither shown nor removed, so a restart without the flag erases nothing. A damaged stored row answers HTTP 500 and is left as it was.

The state is global, as the API reference says for both write operations ("eliminating the need to call the API in each AWS Region"), so it is shared by the six Regions with a [Trusted Advisor API endpoint](https://docs.aws.amazon.com/general/latest/gr/trustedadvisor-pas.html): us-east-1, us-east-2, us-west-2, eu-west-1, ap-northeast-2 and ap-southeast-2. Of those, the simulator serves the Regions it is configured for (us-east-1, us-west-2 and eu-west-1 by default). A request signed for a Region without an endpoint answers HTTP 400 `ValidationException`; AWS has no endpoint there at all. The endpoints page lists no service quotas.

Each operation checks only its own action `trustedadvisor:<Operation>` on `*` before any lookup, so a denied caller learns nothing. The evaluation needs no EC2 or S3 permission of the caller, so `trustedadvisor:ListRecommendationResources` shows group IDs and bucket names; the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/trustedadvisor/trustedadvisor.json) lists no resource type for these actions. The reference's operation list also names legacy actions for the read operations (`trustedadvisor:DescribeChecks`, `trustedadvisor:DescribeCheckSummaries`, `trustedadvisor:DescribeCheckItems` and `support:DescribeTrustedAdvisorChecks`, `support:DescribeTrustedAdvisorCheckSummaries`, `support:DescribeTrustedAdvisorCheckResult`). Whether they are needed in addition or instead is not documented, and their `checks` resource ARN needs a category code the API does not carry; the simulator does not evaluate them. The support plan requirement (Business Support+, Enterprise Support or Unified Operations) and its `AccessDeniedException` are not simulated. Organization recommendations need an AWS Organizations organization with Trusted Advisor Priority and stay HTTP 501.

The AWS Support plan notices on the API guide announce the end of Developer Support, Business Support and Enterprise On-Ramp on January 1, 2027; they change who may call the API, not the API itself.

## Console and SDK

Open **AWS service catalog** and select **AWS Trusted Advisor**. The panel lists recommendations with their origin and checks with their provenance (ten per page, following `nextToken`). Selecting a recommendation shows its detail and resources; a standard recommendation's resources can be excluded or included, and a prioritized recommendation can move to the stages its current stage allows, with a reason code and reason. Each list and the detail keep their own error, and a newer selection drops the result of an older one. It calls the same API as boto3.

The SDK lifecycle in `test/e2e/catalog_fixtures/trustedadvisor.json` runs with the catalog fixtures (`test/e2e/aws_catalog_fixtures.py`, with the synthetic data of `test/e2e/trusted_advisor.py`). `test/e2e/trusted_advisor_workflow.py` drives boto3 through restarts, a second endpoint Region and a refused Region; it is run by hand against `dist/tenkacloud-simulator`.
