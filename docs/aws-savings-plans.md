# AWS Savings Plans

Savings Plans offerings and offering rates are AWS price data, and no operation of the API lets a caller author them. The simulator therefore has no offerings of its own. The operator supplies them, as synthetic data, in a JSON file named at start-up. Plans, their states, tags and idempotent purchases are real stored records of the team's SQLite database. No money moves: nothing is paid, invoiced, refunded or discounted, and the simulator does not report Savings Plans utilization or coverage (those belong to Cost Explorer). [Issue #102](https://github.com/susumutomita/TenkaCloudSimulator/issues/102) is therefore "Part of", not closed by this change.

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
