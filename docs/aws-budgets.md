# AWS Budgets

A monthly usage budget can track the number of bytes currently visible in the team's local S3 buckets. Create a budget with `BudgetType=USAGE`, `TimeUnit=MONTHLY` and a positive fixed `BudgetLimit` in `Bytes`. The control plane is global and uses the simulator account. For example, a limit of 20 bytes and a `GREATER_THAN` threshold of 50 percent stays OK at 10 bytes and enters ALARM at 11.

## Evaluate local storage

`CreateBudget` and `UpdateBudget` measure the current local S3 data. In the AWS service catalog, open the budget and choose **Evaluate usage** to take another sample. `DescribeBudget` and `DescribeBudgets` return the saved `CalculatedSpend.ActualSpend`. A read preserves the measurement time and the local receipt log.

Ordinary current objects are included, including user objects stored alongside reports. Historical versions, delete markers and exact report objects produced by the local CUR provider are excluded. A later user overwrite of a report key counts normally. The optional `CostFilters` values can select `UsageType=LocalS3CurrentBytes`, `Service=Amazon Simple Storage Service` and source `Region` values. Source quantities have unit `Bytes`. The service does not infer dollar charges, byte-hours or forecasts.

The caller needs `budgets:ModifyBudget` on the budget ARN, `s3:ListAllMyBuckets` on `*` and `s3:ListBucket` on each included nonempty source bucket. Creating a tagged budget also needs `budgets:TagResource`. A denied source read or failed database write preserves the previous budget, threshold state and receipts. Other supported budget definitions, including cost budgets, retain configuration-only behavior. [AWS Budgets permissions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_budgets.html)

## Actual notifications

Use `CreateNotification` or the budget detail form for an `ACTUAL` threshold. Select `PERCENTAGE` or `ABSOLUTE_VALUE` and compare with `GREATER_THAN`, `LESS_THAN` or `EQUAL_TO`. Up to five thresholds fit in a budget. Each has one to ten local `EMAIL` subscriber addresses ending in `.test`. `CreateBudget` also accepts these configurations in `NotificationsWithSubscribers`. Use the official update, delete, subscriber and list APIs to maintain them.

After an observation, the native notification view reports `OK` or `ALARM`. The first qualifying observation for a threshold in the UTC month records the actual bytes, recipient addresses and observation time. Subsequent observations can clear and raise the state again. They do not repeat the month's notification. The budget detail and authenticated `GET /_simulator/v1/budgets/notifications?budget=NAME` show the latest 100 local receipts under `budgets:ViewBudget` for that budget. Subscriber addresses identify a local record. The simulator does not send email or publish to SNS. [AWS actual alert frequency](https://docs.aws.amazon.com/cost-management/latest/userguide/budgets-best-practices.html)

## Manual action proposals

`CreateBudgetAction` can record an `ACTUAL`, `MANUAL`, `APPLY_IAM_POLICY` proposal with one local target role, a customer-managed policy and an existing execution role that trusts `budgets.amazonaws.com`. Grant `budgets:CreateBudgetAction` for the new budget-action ARN pattern and `iam:PassRole` for the exact execution role. Actions carry their own generated ID. The budget-action ARN is the budget ARN followed by `/action/ID`. A per-budget action listing evaluates `budgets:DescribeBudgetActionsForBudget` on the budget ARN. Individual actions and their histories use the budget-action ARN.

The proposal starts in `STANDBY`. When measured bytes exceed its threshold, it enters `PENDING` and records a `SYSTEM` event and a local receipt. Query `DescribeBudgetAction`, `DescribeBudgetActionsForBudget` and `DescribeBudgetActionHistories` to inspect it. `UpdateBudgetAction` updates the same proposal and `DeleteBudgetAction` removes it. A budget supports ten proposals and the latest 100 events per proposal. Roles and policies are bound by their actual IAM generation. Replacement requires a fresh proposal. The next month's evaluation returns a pending proposal to standby before comparing the new measurement.

Approval, automatic execution, retry, reverse, SCP and SSM execution have no local effect and are unsupported. No IAM policy is attached to a role. Deleting the budget removes its proposals, histories and local notification records. A new budget with the same name has a new creation generation. [AWS budget actions](https://docs.aws.amazon.com/cost-management/latest/userguide/budgets-controls.html)
