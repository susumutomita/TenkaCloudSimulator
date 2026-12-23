# AWS Savings Plans

Savings Plans offerings and offering rates are AWS price data, and no operation of the API lets a caller author them. The simulator therefore has no offerings of its own. The operator supplies them, as synthetic data, in a JSON file named at start-up. Plans, their states, tags and idempotent purchases are real stored records of the team's SQLite database. No money moves: nothing is paid, invoiced, refunded or discounted. Cost Explorer reports the [utilization](#synthetic-utilization-in-cost-explorer) of the stored plans when the operator's file also holds synthetic hourly usage. Coverage is not reported. The scope comes from [Issue #102](https://github.com/susumutomita/TenkaCloudSimulator/issues/102).

All ten operations of the pinned official model (botocore 1.41.6, API version 2019-06-28, REST JSON, `POST /<Operation>`) are served. The service is global: ARNs have no Region (`arn:aws:savingsplans::<account>:savingsplan/<id>`), plan state is not kept per Region, and requests must be signed for `us-east-1`. A request signed for another Region answers HTTP 400 `ValidationException`; the AWS global endpoint most likely answers a signature error instead, which is not verified.

## Operator-supplied offerings

```
tenkacloud-simulator --savingsplans-offerings-file offerings.json
```

The file is one JSON document, at most 1 MiB, a regular file (not a link or device), read once at start-up. It is validated whole and a bad file stops the start with an error; nothing is half loaded. Without the flag a fresh process has no offerings: `DescribeSavingsPlansOfferings` and `DescribeSavingsPlansOfferingRates` return empty lists and `CreateSavingsPlan` with any offering ID answers `ResourceNotFoundException`.

```json
{"offerings": [{
  "offeringId": "11111111-1111-4111-8111-111111111111",
  "productTypes": ["EC2", "Fargate", "Lambda"], "planType": "Compute",
  "description": "Synthetic plan", "paymentOption": "No Upfront", "durationSeconds": 31536000,
  "currency": "USD", "serviceCode": "ComputeSavingsPlans", "usageType": "ComputeSP:1yr", "operation": "",
  "properties": [],
  "rates": [{"rate": "0.05", "unit": "Hrs", "productType": "EC2", "serviceCode": "AmazonEC2",
             "usageType": "BoxUsage:m5.large", "operation": "RunInstances",
             "properties": [{"name": "region", "value": "us-east-1"}]}]}]}
```

The reader walks the file strictly: a member name must be exact (a different letter case is refused), appear once per object, and belong to the file's format, and exactly one JSON document may follow; two equal keys, an unknown member, a misplaced member and trailing data all stop the start. Every offering and rate in the file is synthetic data chosen by the operator, never an AWS price. Local limits (the simulator's choice): 64 offerings, 64 rates per offering, 8 properties per offering or rate. Checks come from the pinned model and the user guide: `offeringId` is a lowercase UUID and unique; `planType` is `Compute`, `EC2Instance` or `SageMaker`, with `productTypes` a non-repeating subset of EC2, Fargate and Lambda (Compute), EC2 (EC2Instance) or SageMaker; `paymentOption` is `All Upfront`, `Partial Upfront` or `No Upfront`; `durationSeconds` is 31,536,000 (one year of 365 days) or 94,608,000 (three years of 1,095 days); `currency` is `CNY` or `USD`; an `EC2Instance` offering needs `region` and `instanceFamily` properties and other plan types take none; `rate` is a non-negative decimal whose service code and unit fit its product type (EC2: `AmazonEC2` and `Hrs`; Fargate: `AmazonECS` or `AmazonEKS` and `Hrs`; Lambda: `AWSLambda` with `Lambda-GB-Second` or `Request`; SageMaker: `AmazonSageMaker` and `Hrs`, derived from the user guide and the model enums); `unit`, `serviceCode` and property names are the model's enums; text members follow the model's patterns and are at most 255 characters. The model's plan types have no Database Savings Plans entry, so none can be defined.

## Synthetic utilization in Cost Explorer

The same file can hold `usage`, the synthetic usage that the plans are applied to:

```json
{"offerings": [ … ],
 "usage": {"start": "2026-12-01", "end": "2027-01-01", "hourly": [{
   "start": "2026-12-01T08:00:00Z", "end": "2026-12-24T20:00:00Z",
   "quantity": "4", "onDemandRate": "0.10", "unit": "Hrs", "productType": "EC2", "serviceCode": "AmazonEC2",
   "usageType": "BoxUsage:m5.large", "operation": "RunInstances",
   "properties": [{"name": "region", "value": "us-east-1"}]}]}}
```

`usage` covers the whole UTC days from `start` until `end` (exclusive). An `hourly` entry says that `quantity` units were used in **every** hour from its `start` until its `end` (whole UTC hours), at the operator's synthetic On-Demand price per unit. An hour of the covered days without an entry had no usage; a day outside them has no data. At most 256 entries are supported. `quantity` and `onDemandRate` are decimals above zero. Every offering of a file with usage has the same currency. An entry that no offering of the file has a rate for could never be covered, so it stops the start. An offering prices an entry when product, service code, usage type, operation and unit are equal and the entry has every property of the offering and of the rate; the first such rate counts.

Two Cost Explorer operations (`ce`, signed for `us-east-1`) then report the stored plans. Every answer is computed at request time and is **synthetic**: the response header `X-Simulator-Provenance` says so, and each detail that has `Attributes` repeats it as the attribute `simulatorProvenance`. A filter takes at most 16 values.

| Operation | Simulated behaviour |
| --- | --- |
| [GetSavingsPlansUtilization](https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_GetSavingsPlansUtilization.html) | `DAILY` or `MONTHLY` results and their `Total`; without `Granularity` only the `Total` (the default is not documented). `Start` is within 13 months and `End` before today. A `MONTHLY` result shows the calendar month but adds up only the requested days; the current month ends at the first day without complete data. Days and months without a commitment are left out. `SortBy`: `UtilizationPercentage`, `TotalCommitment`, `UsedCommitment`, `UnusedCommitment`, `NetSavings`. |
| [GetSavingsPlansUtilizationDetails](https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_GetSavingsPlansUtilizationDetails.html) | One entry per plan. `End` moves to the first day without complete data, unless `DataType` is only `ATTRIBUTES`. `MaxResults` defaults to 20 and `Total` covers the page. `SortBy` also takes the two amortized commitments. The keys of `Attributes` are not documented; the simulator uses the dimension names. |

`Filter` takes `Dimensions`, `Not` around one `Dimensions`, or `And` of two or more of these, with `LINKED_ACCOUNT`, `SAVINGS_PLAN_ARN`, `SAVINGS_PLANS_TYPE` (`ComputeSavingsPlans`, `EC2InstanceSavingsPlans`, `SageMakerSavingsPlans`), `REGION`, `PAYMENT_OPTION` and `INSTANCE_TYPE_FAMILY`, each at most once; other expressions, and match options other than `EQUALS`, are refused. A Compute or SageMaker plan has no Region and no family. The filter chooses the reported plans and does not change how usage is shared.

How the numbers follow from the stored plans:

- A plan counts from the UTC hour it starts in, for as many hours as its term has. A queued plan counts nothing before its start. A returned plan counts nothing at all, also for the hours before the return, because AWS refunds it in full and charges the usage it covered at other rates. A deleted queued purchase counts nothing.
- In each hour the plans share the usage as the [user guide](https://docs.aws.amazon.com/savingsplans/latest/userguide/sp-applying.html) describes, for one account without Reserved Instances: EC2 Instance plans first, then the highest savings percentage, then the lowest rate, until no usage or no commitment of the hour is left. The guide does not order equal cases; the simulator takes the older plan, then the file's order.
- `UsedCommitment` is the usage at the plan's rate, `OnDemandCostEquivalent` the same usage at the operator's On-Demand price, and `NetSavings` that amount minus the whole commitment, so it is negative when much is unused. The up-front part of a plan is amortized evenly over its hours. Amounts have at most five decimals, a simulator choice.

`DataUnavailableException` answers when the file has no usage, when the usage does not cover every day of the period (for the details: its first day), when no matching plan had a commitment in the period, and when plans in two currencies would have to be added up. Only complete past days count: a plan bought now appears in the details tomorrow, and in GetSavingsPlansUtilization, whose `End` must be before today, the day after. No request adds usage and participants cannot supply any. [GetSavingsPlansCoverage](https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_GetSavingsPlansCoverage.html), the purchase recommendations and the `SAVINGS_PLANS` context of GetDimensionValues are refused.

IAM: `ce:GetSavingsPlansUtilization` and `ce:GetSavingsPlansUtilizationDetails`. The [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/ce/ce.json) lists no resource, so both are checked on `*`. The reference names no dependent `savingsplans` action, so none is checked.

## Behaviour

| Operation | Simulated behaviour |
| --- | --- |
| CreateSavingsPlan | `commitment` is 0.001 to 1,000,000 with at most five decimals. A Partial Upfront offering needs a whole-number `upfrontPaymentAmount` of 50 to 99 percent of commitment times the term in hours; other options refuse it. Without `purchaseTime` the plan is `active` at once from the engine clock. A `purchaseTime` in the future, up to 94,608,000 seconds ahead, queues the purchase; one before the current second is refused. `clientToken` makes a retry within 24 hours return the first result, and a different request with the same token answers `ValidationException`. Tags (at most 50) are stored. |
| DescribeSavingsPlans | Filters by `savingsPlanIds`, `savingsPlanArns`, `states` and `filters` (`region`, `ec2-instance-family`, `savings-plan-type`, `payment-option`, `term`). AND across parameters, OR within one. The `commitment`, `upfront`, `start` and `end` filters answer `ValidationException` because their matching rules are not documented. `maxResults` 1 to 1,000, default 100; tokens are bound to the request. |
| DescribeSavingsPlanRates | The rates of the plan's offering at purchase time, in the plan's currency. A plan keeps a snapshot, so rates and descriptions survive a restart without the file. Filters: `region`, `instanceType`, `productDescription`, `tenancy` (rate properties), `productType`, `serviceCode`, `usageType`, `operation`. |
| DescribeSavingsPlansOfferings, DescribeSavingsPlansOfferingRates | List the operator file with the documented filters; the `productId` rate filter is refused because the simulator holds no product identifier. |
| DeleteQueuedSavingsPlan | Only a plan whose purchase has not started; it becomes `queued-deleted` and never starts. It answers HTTP 200 with an empty body, as the API reference documents; so do TagResource and UntagResource. |
| ReturnSavingsPlan | The plan must be `active`, have an hourly commitment of 100 or less, have started within seven days and within the same UTC calendar month, and at most ten plans may be returned per UTC calendar year (`ServiceQuotaExceededException`). The limit of 100 applies to the commitment amount in either currency; the user guide states it as $100, so CNY is not verified. Other refusals are `ValidationException`. A returned plan is `returned` at once. |
| TagResource, UntagResource, ListTagsForResource | By plan ARN, in every state. At most 50 tags (`ServiceQuotaExceededException`). |

States are evaluated on every read against the engine clock, with no background process: a queued plan is `active` from its start, and an `active` or queued plan is `retired` once its term ends, however far the clock moves. The states `payment-pending`, `payment-failed` and `pending-return` are never reported, because no payment exists. `start`, `end` and `returnableUntil` are UTC timestamps with milliseconds (the exact AWS format is not verified). `returnableUntil` is the earlier of seven days after the start and the end of the start's UTC month for a commitment of 100 or less, otherwise the start. `upfrontPaymentAmount` and `recurringPaymentAmount` are derived from the commitment, term and payment option (All Upfront pays the whole term up front, No Upfront pays the commitment hourly, Partial Upfront pays the remainder per hour) with at most five decimals; the AWS meaning of the recurring amount is not verified.

Not verified against AWS, so chosen by the simulator: which exception each return refusal uses, the error for a client token reused with different parameters, the combination of the list filters, whether `upfrontPaymentAmount` is required for Partial Upfront (it is), the default page size, and a plan ID longer than 128 characters (`ValidationException`).

## Storage, limits and IAM

Plans are kept in the team's own SQLite tables (`aws_sp_plans`, `aws_sp_tokens`); start-up writes no row and never reads a plan. At most 200 plans exist per team database, counting `queued-deleted` and `returned` ones, which stay listed (a local limit answering `ServiceQuotaExceededException`). At most 10,000 client tokens are kept for 24 hours. A damaged stored row answers HTTP 500 and is left as it was.

IAM follows the service authorization reference: `savingsplans:<Operation>` for each operation. `CreateSavingsPlan`, `DescribeSavingsPlansOfferings` and `DescribeSavingsPlansOfferingRates` have no resource and are checked on `*`; a `CreateSavingsPlan` that carries tags is also checked for `savingsplans:TagResource` on the new plan (on the first plan for a replayed client token). The other operations are checked on a `savingsplan` resource: the plan ARN, and for `DescribeSavingsPlans` each plan named by `savingsPlanArns` or `savingsPlanIds` (at most 100 IDs, a local limit) or, when it names none, `arn:aws:savingsplans::<account>:savingsplan/*` (the simulator's interpretation, not verified against AWS). A policy that allows only some plans therefore lists only requests that name them. Authorization comes before any lookup, so a denied caller cannot tell whether a plan exists. The `aws:RequestTag`, `aws:ResourceTag` and `aws:TagKeys` condition keys are not evaluated.

## Console and SDK

Open **AWS service catalog** and select **AWS Savings Plans**. The panel lists plans (ten per page, following `nextToken`), records a purchase from an offering of the operator's file, returns an active plan and deletes a queued purchase after confirmation. When the offerings cannot be listed, the plans are still listed and the failure is shown on the offering field. It calls the same API as boto3. `test/e2e/savings_plans_workflow.py` drives the SDK and the console through a restart; it is run by hand, while the SDK lifecycle in `test/e2e/catalog_fixtures/savingsplans.json` runs with the catalog fixtures.

Official references: [CreateSavingsPlan](https://docs.aws.amazon.com/savingsplans/latest/APIReference/API_CreateSavingsPlan.html) · [DeleteQueuedSavingsPlan](https://docs.aws.amazon.com/savingsplans/latest/APIReference/API_DeleteQueuedSavingsPlan.html) · [ReturnSavingsPlan](https://docs.aws.amazon.com/savingsplans/latest/APIReference/API_ReturnSavingsPlan.html) · [DescribeSavingsPlans](https://docs.aws.amazon.com/savingsplans/latest/APIReference/API_DescribeSavingsPlans.html) · [Returning a purchased Savings Plan](https://docs.aws.amazon.com/savingsplans/latest/userguide/return-sp.html) · [Queuing a purchase](https://docs.aws.amazon.com/savingsplans/latest/userguide/queued-sp-cart.html) · [Quotas](https://docs.aws.amazon.com/savingsplans/latest/userguide/sp-quotas.html) · [Service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/savingsplans/savingsplans.json)
