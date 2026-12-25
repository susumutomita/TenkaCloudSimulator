# Amazon AI Operations (CloudWatch investigations)

The simulator serves all 11 operations of the public `aiops` API: the investigation group of a Region, its resource policy and its tags. They are stored configuration.

**No investigation exists.** The public API has no operation that starts, reads or ends an investigation, an event, a fact or a report: the [API reference](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/Welcome.html) says "To start and manage investigations, you must use the CloudWatch console". The simulator adds none. It scans no telemetry, calls no model, assumes no role, sends no chat message and lets no CloudWatch alarm start an investigation.

Sources read on 2026-12-25: the pinned botocore 1.41.6 model `aiops/2018-05-10`, the [list of actions](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_Operations.html) and the pages of the create and update, the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/aiops/aiops.json), which names this prefix "AI Operations", the [endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/aiops_region.html), and the user guide pages on [security](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/Investigations-Security.html) and [data retention](https://docs.aws.amazon.com/AmazonCloudWatch/latest/monitoring/Investigations-Retention.html).

## Operations and permissions

The IAM actions and resources are those of the service authorization reference. `<group>` is `arn:aws:aiops:<region>:<account>:investigation-group/<id>`.

| Operation | IAM actions the caller needs |
| --- | --- |
| [CreateInvestigationGroup](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_CreateInvestigationGroup.html) | `aiops:CreateInvestigationGroup` on `*`; `iam:PassRole` on `roleArn`; with `tags`, `aiops:TagResource` on the new group |
| [GetInvestigationGroup](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_GetInvestigationGroup.html) | `aiops:GetInvestigationGroup` on `<group>` |
| [ListInvestigationGroups](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_ListInvestigationGroups.html) | `aiops:ListInvestigationGroups` on `*` |
| [UpdateInvestigationGroup](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_UpdateInvestigationGroup.html) | `aiops:UpdateInvestigationGroup` on `<group>`; when it sends `roleArn`, `iam:PassRole` on that role |
| [DeleteInvestigationGroup](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_DeleteInvestigationGroup.html) | `aiops:DeleteInvestigationGroup` on `<group>` |
| [PutInvestigationGroupPolicy](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_PutInvestigationGroupPolicy.html), [GetInvestigationGroupPolicy](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_GetInvestigationGroupPolicy.html), [DeleteInvestigationGroupPolicy](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_DeleteInvestigationGroupPolicy.html) | the action of the same name on `<group>` |
| [TagResource](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_TagResource.html), [UntagResource](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_UntagResource.html), [ListTagsForResource](https://docs.aws.amazon.com/cloudwatchinvestigations/latest/APIReference/API_ListTagsForResource.html) | the action of the same name on `<group>` |

A refused request answers `AccessDeniedException` with HTTP 403 and stores nothing.

**Changed for existing policies.** Earlier builds asked only for the operation's own action, matched the create and the list against a group ARN, and matched the three operations on the resource policy against `<group>/policy`. A policy that creates or updates a group now also needs `iam:PassRole` for the role it sends and `aiops:TagResource` for tags, and `CreateInvestigationGroup` and `ListInvestigationGroups` must be allowed on `*`, because the reference gives neither a resource type. A statement about the resource policy names `<group>`.

**Condition keys.** IAM of the simulator refuses to store a policy with a condition on `iam:PassedToService`, `aws:RequestTag` or `aws:TagKeys`. The AWS managed policy `AIOpsConsoleAdminPolicy` has such a condition on `iam:PassRole`: leave the condition out of a copy, and name the ARN of the role in `Resource`.

Not checked:

- `aws:ResourceTag`: the tags of the group are not compared. A policy document with this condition in any statement allows no operation of this service, and a matching Deny with it denies.
- `crossAccountConfigurations[].sourceRoleArn`: the reference does not say whether `iam:PassRole` applies to it.
- `kms:DescribeKey`, `kms:GenerateDataKey` and `kms:Decrypt`, which the user guide asks of a caller who sets a customer managed key: the simulator stores the key identifier and uses no key.
- The investigation actions of the reference, such as `aiops:CreateInvestigation`, `aiops:PutFact` and `aiops:GenerateReport`: no public operation uses them.

## Values and limits

| Value | Rule | Source |
| --- | --- | --- |
| Investigation groups | 1 per Region; another create answers `ServiceQuotaExceededException` with HTTP 402. | Quotas page and API reference |
| `retentionInDays` | 7 to 90, 90 when omitted, fixed at the create. | API reference |
| `isCloudTrailEventHistoryEnabled` | `true` when omitted. | API reference |
| `encryptionConfiguration` | `AWS_OWNED_KEY` when omitted. When sent, it needs `type`, and `kmsKeyId` with `CUSTOMER_MANAGED_KMS_KEY` only. Nothing is encrypted with it. | User guide; what must be sent together is the simulator's rule |
| `chatbotNotificationChannel` | Keys are SNS topic ARNs. Neither the topic nor the chat configuration is looked up. | API reference; the check of the ARN form is the simulator's |
| Resource policy | A JSON object, stored as text and not evaluated: it neither grants nor denies access. | The checks are the simulator's |
| Investigation data | None, so the retention has nothing to delete, and the quotas on investigations do not apply. | |

`createdAt` and `lastModifiedAt` are not reported. Deleting a group deletes its policy and tags. State is per Region and team, in the SQLite database.

## Checks

`test/e2e/catalog_fixtures/aiops.json` runs every operation with boto3 through `test/e2e/aws_catalog_fixtures.py`: the refused creates and updates, a restart, a second team and the cleanup. The console page is **CloudWatch > AI Operations > Configuration**; it lists and opens the group.
