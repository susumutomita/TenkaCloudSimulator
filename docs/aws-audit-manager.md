# AWS Audit Manager

The simulator serves a bounded AWS Audit Manager workflow in the standalone account `000000000000`: custom controls, custom frameworks, assessments, manual evidence, the assessment report selection and assessment reports. State is stored per Region in the team's SQLite database, the protocol is the official REST JSON API (signing name `auditmanager`), and the operations and shapes come from the pinned botocore 1.41.6 model, which names 62 operations. Thirty-four are served; the other 28 answer HTTP 501 `UnknownOperationException`.

No evidence is collected automatically. Nothing is read from AWS CloudTrail, AWS Config, AWS Security Hub or AWS API calls, whatever the mapping sources of a control say. Every evidence item is manual evidence that a caller imported: text, or the URI of an object that exists in the simulator's own Amazon S3. An assessment report is one JSON document written to the assessment's S3 destination; it is not the ZIP archive with PDF files and a signed `digest.txt` that AWS produces.

AWS stopped letting customers set Audit Manager up in new accounts on 30 April 2026, and existing customers keep using it ([AWS Audit Manager availability change](https://docs.aws.amazon.com/audit-manager/latest/userguide/audit-manager-availability-change.html)). The simulated account behaves as an account that already uses the service: no operation needs `RegisterAccount`, and `RegisterAccount`, `DeregisterAccount`, `GetAccountStatus` and the organization administrator operations are not served.

## Operations

| Area | Served operations | Local behavior |
| --- | --- | --- |
| Custom controls | [CreateControl](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_CreateControl.html), [GetControl](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetControl.html), [ListControls](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_ListControls.html), [UpdateControl](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_UpdateControl.html), [DeleteControl](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_DeleteControl.html) | Only Custom controls exist. DeleteControl removes the control from every custom framework and assessment of the Region, as its reference states; evidence already uploaded for it stays in its folders. |
| Custom frameworks | [CreateAssessmentFramework](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_CreateAssessmentFramework.html), [GetAssessmentFramework](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetAssessmentFramework.html), [ListAssessmentFrameworks](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_ListAssessmentFrameworks.html), [UpdateAssessmentFramework](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_UpdateAssessmentFramework.html), [DeleteAssessmentFramework](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_DeleteAssessmentFramework.html) | Control sets name custom controls of the Region. `frameworkType=Standard` lists nothing. Deleting a framework does not change assessments created from it ([Deleting a custom framework](https://docs.aws.amazon.com/audit-manager/latest/userguide/delete-custom-framework.html)). |
| Assessments | [CreateAssessment](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_CreateAssessment.html), [GetAssessment](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetAssessment.html), [ListAssessments](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_ListAssessments.html), [UpdateAssessment](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_UpdateAssessment.html), [UpdateAssessmentStatus](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_UpdateAssessmentStatus.html), [DeleteAssessment](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_DeleteAssessment.html) | An assessment copies the control sets and control names of its framework. `INACTIVE` is irreversible and read-only ([Changing the status of an assessment to inactive](https://docs.aws.amazon.com/audit-manager/latest/userguide/change-assessment-status-to-inactive.html)). |
| Manual evidence | [BatchImportEvidenceToAssessmentControl](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_BatchImportEvidenceToAssessmentControl.html), [GetEvidenceFoldersByAssessment](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetEvidenceFoldersByAssessment.html), [GetEvidenceFoldersByAssessmentControl](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetEvidenceFoldersByAssessmentControl.html), [GetEvidenceFolder](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetEvidenceFolder.html), [GetEvidenceByEvidenceFolder](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetEvidenceByEvidenceFolder.html), [GetEvidence](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_GetEvidence.html) | `textResponse` and `s3ResourcePath` are stored; `evidenceFileName` is refused. One folder per assessment, control set, control and UTC day. |
| Report selection | [AssociateAssessmentReportEvidenceFolder](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_AssociateAssessmentReportEvidenceFolder.html), [DisassociateAssessmentReportEvidenceFolder](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_DisassociateAssessmentReportEvidenceFolder.html), [BatchAssociateAssessmentReportEvidence](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_BatchAssociateAssessmentReportEvidence.html), [BatchDisassociateAssessmentReportEvidence](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_BatchDisassociateAssessmentReportEvidence.html) | Only selected evidence goes into a report ([Preparing an assessment report](https://docs.aws.amazon.com/audit-manager/latest/userguide/generate-assessment-report.html)). |
| Reports | [CreateAssessmentReport](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_CreateAssessmentReport.html), [ListAssessmentReports](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_ListAssessmentReports.html), [DeleteAssessmentReport](https://docs.aws.amazon.com/audit-manager/latest/APIReference/API_DeleteAssessmentReport.html) | A JSON document in the local Amazon S3 bucket of the assessment's destination, and a report record. |
| Settings and tags | GetSettings, UpdateSettings, TagResource, UntagResource, ListTagsForResource | Settings are stored and not used. Tags apply to controls, frameworks and assessments by ARN. |

Not served (HTTP 501): `UpdateAssessmentControl`, `UpdateAssessmentControlSetStatus`, the delegation operations, `GetChangeLogs`, `GetAssessmentReportUrl`, `ValidateAssessmentReportIntegrity`, `GetEvidenceFileUploadUrl`, framework sharing, insights, `ListNotifications`, `GetServicesInScope`, `ListKeywordsForDataSource`, and account registration and organization administration.

## Rules and their sources

| Rule | Local behavior | Source |
| --- | --- | --- |
| Quotas per account and Region | 500 custom controls, 100 custom frameworks, 100 active assessments: `ServiceQuotaExceededException`, HTTP 402. 100 manual evidence uploads per control and UTC day of the simulator clock: `ValidationException`, because the operation models no quota error. | [Quotas](https://docs.aws.amazon.com/audit-manager/latest/userguide/service-quotas.html). The error AWS returns for the daily quota is not documented. |
| Roles of CreateAssessment | Only `PROCESS_OWNER` is accepted. | `Role.roleType` in the pinned model. |
| Services in scope | `awsServices` is ignored and reported empty. | `Scope.awsServices` in the pinned model. |
| Inactive | Irreversible. Every control set becomes `REVIEWED`, every `UNDER_REVIEW` control becomes `REVIEWED`. UpdateAssessment and manual evidence are refused; evidence stays readable and reports can still be generated. The change is immediate (AWS: after about one minute). | Changing the status of an assessment to inactive. The error code for a refused edit is not documented; the simulator uses `ValidationException`. |
| Manual evidence | Exactly one of `textResponse`, `s3ResourcePath`, `evidenceFileName` per item, at most 50 items. | BatchImportEvidenceToAssessmentControl in the pinned model. |
| Evidence folders | Named with the UTC date, `YYYY-MM-DD`. `assessmentReportSelection` is `Yes` or `No`. | [Create an assessment report (AWS SDK code example)](https://docs.aws.amazon.com/audit-manager/latest/userguide/example_auditmanager_Scenario_CreateAssessmentReport_section.html), which compares folder names with a date and the selection with `Yes`. |
| Report needs evidence | CreateAssessmentReport without selected evidence is refused with `ValidationException`. | [Generating an assessment report](https://docs.aws.amazon.com/audit-manager/latest/userguide/generate-assessment-report-generation-steps.html) states the prerequisite; the API error is not documented. |
| Report order | ListAssessmentReports lists the newest record first. | The same AWS SDK code example reads a new report as the first item. |
| Report deletion | DeleteAssessmentReport deletes the record and leaves the object in the bucket. | The DeleteAssessmentReport reference describes this path for a report that Audit Manager cannot delete from Amazon S3. |
| Errors | `ValidationException` 400, `AccessDeniedException` 403, `ResourceNotFoundException` 404 with `resourceId` and `resourceType`, `ServiceQuotaExceededException` 402. | HTTP status codes of the exception shapes in the pinned model. |

Simulator choices, where AWS documents no rule: control set names are distinct within a framework and a control appears once per control set; an unknown control set `id` in UpdateAssessmentFramework is a `ValidationException`; members left out of UpdateAssessmentFramework and UpdateAssessment keep their value; a new control set is `ACTIVE` and a new control `UNDER_REVIEW`; a batch is all or nothing and `errors` is always empty; the text or S3 URI of manual evidence is returned as the value of the single `resourcesIncluded` entry of GetEvidence; a default page of 100; 64 KiB per stored assessment or framework, 16 MiB of evidence text per team and 1,000 report records per Region.

## Authorization

Each operation is authorized as `auditmanager:<Operation>` on the resources the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/auditmanager/auditmanager.json) lists, before anything is read: a denied caller gets `AccessDeniedException` whether or not the resource exists, and a refused request changes nothing.

| Resource | Operations |
| --- | --- |
| `*` | CreateAssessment, CreateControl, the four list operations, settings |
| `arn:aws:auditmanager:<region>:000000000000:control/<id>` | GetControl, UpdateControl, DeleteControl; also every control named by CreateAssessmentFramework and UpdateAssessmentFramework |
| `...:assessmentFramework/<id>` | The five framework operations except the list |
| `...:assessment/<id>` | GetAssessment, UpdateAssessment, UpdateAssessmentStatus, DeleteAssessment, GetEvidenceFoldersByAssessment, the four report selection operations, CreateAssessmentReport, DeleteAssessmentReport |
| `...:assessment/<id>/controlSet/<controlSetId>` | BatchImportEvidenceToAssessmentControl, GetEvidenceFoldersByAssessmentControl, GetEvidenceFolder, GetEvidenceByEvidenceFolder, GetEvidence |

CreateControl, CreateAssessmentFramework and CreateAssessment with tags also need `auditmanager:TagResource` on the new resource, as the reference lists for them. Importing `s3ResourcePath` evidence needs the caller's `s3:GetObject` on the object, and CreateAssessmentReport needs the caller's `s3:PutObject` on the report object ([Troubleshooting assessment report issues](https://docs.aws.amazon.com/audit-manager/latest/userguide/assessment-report-issues.html) names the write permission of the identity that generates the report). A folder is found by its own ID within the assessment; `controlSetId` is authorized, and when the folder belongs to another control set that one is authorized too, because the AWS code example passes a folder ID as `controlSetId`.

## Reports

CreateAssessmentReport writes `<destination prefix>/auditmanager/<assessmentId>/<report name>-<report id>.json` to the bucket of `assessmentReportsDestination` in the simulator's Amazon S3, in the same transaction as the report record, and answers `COMPLETE`. Read it with Amazon S3 `GetObject`. The document names its format (`TenkaCloudSimulator Audit Manager assessment report, JSON version 1`) and holds:

- `report`: ID, name, description, generation time, the caller, the account, the number of controls included and the number of selected evidence items;
- `assessment`: ID, name, status, Region, accounts in scope, framework name, audit owners and last update;
- `controlSets`: per control set and control, the control summary (description, testing information and action plan of the custom control as it is at that moment), and per evidence folder the selected evidence with its time and its `textResponse` or `s3ResourcePath`. Manual evidence is marked `Inconclusive`, as the [Assessment reports](https://docs.aws.amazon.com/audit-manager/latest/userguide/assessment-reports.html) page describes for manual evidence.

When the destination has no bucket, the bucket does not exist in the same Region, or the store refuses the object, the bucket is left as it was and the report record is `FAILED`. Cross-Region destinations are not written. `GetAssessmentReportUrl` is not served because the simulator has no presigned URLs, and `ValidateAssessmentReportIntegrity` is not served because there is no AWS signature.

## Dependencies

| Dependency | Use | State |
| --- | --- | --- |
| Local IAM identity policies | Every authorization above | Implemented. The tag condition keys the reference lists (`aws:RequestTag`, `aws:ResourceTag`, `aws:TagKeys`) are not passed to the evaluator by this service. |
| Local Amazon S3 | Reading `s3ResourcePath` evidence and writing reports, same Region | Implemented through the provider's object bridge; presigned URLs are not. |
| AWS CloudTrail, AWS Config, AWS Security Hub, AWS API calls | Automated evidence | Not connected: no automated evidence. |
| AWS KMS, Amazon SNS, AWS Organizations | Encryption, notifications, delegated administration | Not connected: the settings are stored and not used. |

## Console and verification

Open **AWS service catalog** and select **AWS Audit Manager**. Besides the generic tables for controls, the **Assessments and reports** panel lists every assessment and report record of the Region (all pages), shows the controls, evidence folders and evidence of the selected assessment, adds text evidence, adds a folder to or removes it from the report selection, and generates a report. Frameworks and assessments are created with an SDK or the API reference.

- `go test ./internal/aws/catalog/ -run TestAuditManager` covers wire shapes, refusals without side effects, quotas, the UTC day boundary over several days, restart, Region isolation, allow, deny and implicit deny for every operation, pagination tokens, HTTP 501 for the 28 unbound operations, rows of the previous release, concurrent requests and storage faults.
- `node --test tools/console/test/auditmanager.test.mjs` covers the panel's requests, pagination and state rules.
- `test/e2e/catalog_fixtures/auditmanager.json` runs with `test/e2e/aws_catalog_fixtures.py` (boto3, restart, Region isolation).
- `test/e2e/auditmanager_report.py` is run by hand, not by CI: boto3 against the built binary with the local Amazon S3, a participant identity, a restart and a second team.
- `formal/AuditManagerAssessmentReport.tla` is a finite model of refusals, the daily quota, the inactive status and report publication. It is not a proof of the Go code.
