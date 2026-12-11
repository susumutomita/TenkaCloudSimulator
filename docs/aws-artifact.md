# AWS Artifact

AWS Artifact reports are compliance documents that AWS publishes, and a customer agreement exists only after an account accepted an agreement. The pinned official model has no operation that authors either, so the simulator has none of its own. The operator supplies both, as synthetic data, in a JSON file named at start-up. Every record in that file is operator-supplied synthetic data: it is not an AWS compliance report and not an agreement with AWS. Only the account notification setting is a stored record of the team's SQLite database, and no notification is ever sent.

Five of the seven operations of the pinned official model (botocore 1.41.6, API version 2018-05-10, REST JSON) are served. Report documents and terms cannot be downloaded, and agreements cannot be accepted or terminated; see [Not implemented](#not-implemented).

## P0: what the official sources fix

Sources read on 2026-12-10: the pinned botocore 1.41.6 model `artifact/2018-05-10`, the [AWS Artifact API Reference](https://docs.aws.amazon.com/artifact/latest/APIReference/API_Operations.html) pages of each operation and its "Common Error Types" page, the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/artifact/artifact.json`), and the user guide pages "Downloading reports in AWS Artifact", "Managing agreements in AWS Artifact", "Example IAM policies for AWS Artifact in commercial AWS Regions", "Using IAM condition keys for AWS Artifact reports" and "Document history for AWS Artifact", and the AWS General Reference page "Service endpoints and quotas".

| Operation (pinned model) | Route | IAM action and resource | Modeled errors | Simulator |
| --- | --- | --- | --- | --- |
| [GetAccountSettings](https://docs.aws.amazon.com/artifact/latest/APIReference/API_GetAccountSettings.html) | `GET /v1/account-settings/get` | `artifact:GetAccountSettings` on `*` in the reference | AccessDenied 403, Conflict 409, InternalServer 500, ResourceNotFound 404, ServiceQuotaExceeded 402, Throttling 429, Validation 400 | Served (unchanged by this change) |
| [PutAccountSettings](https://docs.aws.amazon.com/artifact/latest/APIReference/API_PutAccountSettings.html) | `PUT /v1/account-settings/put` | `artifact:PutAccountSettings` on `*` in the reference | same as above | Served (unchanged by this change) |
| [ListReports](https://docs.aws.amazon.com/artifact/latest/APIReference/API_ListReports.html) | `GET /v1/report/list` | `artifact:ListReports` on `*` | AccessDenied 403, InternalServer 500, ResourceNotFound 404, ServiceQuotaExceeded 402, Throttling 429, Validation 400 | Served from the operator file |
| [GetReportMetadata](https://docs.aws.amazon.com/artifact/latest/APIReference/API_GetReportMetadata.html) | `GET /v1/report/getMetadata` | `artifact:GetReportMetadata` on the report ARN | same as ListReports | Served from the operator file |
| [ListCustomerAgreements](https://docs.aws.amazon.com/artifact/latest/APIReference/API_ListCustomerAgreements.html) | `GET /v1/customer-agreement/list` | `artifact:ListCustomerAgreements` on `*` | AccessDenied 403, InternalServer 500, Throttling 429, Validation 400 | Served from the operator file |
| [GetTermForReport](https://docs.aws.amazon.com/artifact/latest/APIReference/API_GetTermForReport.html) | `GET /v1/report/getTermForReport` | `artifact:GetTermForReport` on the report ARN | as GetAccountSettings | HTTP 501 |
| [GetReport](https://docs.aws.amazon.com/artifact/latest/APIReference/API_GetReport.html) | `GET /v1/report/get` | `artifact:GetReport` on the report ARN | as GetAccountSettings | HTTP 501 |

- Members and limits come from the pinned model: `reportId` matches `report-[a-zA-Z0-9]{16}`, `reportVersion` is at least 1, `maxResults` is 1 to 300, `nextToken` is 1 to 2,048 characters, and timestamps are ISO 8601 text on the wire.
- The report ARN format `arn:${Partition}:artifact:${Region}::report/${ReportId}:${Version}` and the customer agreement ARN prefix `arn:${Partition}:artifact::${Account}:customer-agreement/` come from the service authorization reference. The user guide page "Example IAM policies for AWS Artifact in commercial AWS Regions" writes report ARNs with the Region `us-east-1`; the simulator uses that Region in every report ARN.
- The reference lists no resource type for the two account-settings actions (resource `*`). The simulator, as before this change, evaluates them on its own ARN `arn:aws:artifact::<account>:account-settings`; a policy statement with `Resource: "*"` matches it.
- The simulator already served AWS Artifact as one global scope before this change, and still does. Whether the AWS account setting is kept per Region was not verified. The AWS General Reference page "Service endpoints and quotas" lists no AWS Artifact page, so no endpoint list and no service quota was found; every limit below that is not a model constraint is the simulator's choice.
- The user guide page "Document history for AWS Artifact" records no end of support for reports or agreements. It records one deprecation: the IAM actions `artifact:DownloadAgreement` and `artifact:Get` ("IAM Action Deprecation Notice Update", July 1, 2025, for the AWS GovCloud (US) partition), and the removal of `artifact:get` from the AWSArtifactReportsReadOnlyAccess managed policy on March 21, 2025. The simulator authorizes neither action.
- Dependencies: none of the three new operations refers to a resource of another AWS service. `GetTermForReport` returns a presigned Amazon S3 URL and a term token, and `GetReport` returns a presigned Amazon S3 URL; that is one reason they stay unimplemented. Email notifications use AWS User Notifications in AWS; the simulator sends none.
- The current API reference lists operations that the pinned model does not contain: AcceptAgreement, AcceptNdaForAgreement, GetAgreement, GetCustomerAgreement, GetNdaForAgreement, ListAgreements, TerminateAgreement, ListReportVersions, the compliance inquiry operations and the tag operations. The catalog serves only operations of the pinned model, so a request to one of their routes matches no operation and answers HTTP 404 `UnknownOperationException`.

## Operator-supplied documents

```
tenkacloud-simulator --artifact-documents-file documents.json
```

The file is one JSON document, at most 1 MiB, a regular file (not a link or device), read once at start-up. It is validated whole and a bad file stops the start with an error; nothing is half loaded and it cannot be changed while the process runs. Every rule but one is checked before the state database is opened; the account in a customer agreement `arn` is checked when the catalog engine starts, after the state database file has been opened or created, and also stops the start. Without the flag a process has no report and no customer agreement: `ListReports` and `ListCustomerAgreements` return empty lists and `GetReportMetadata` answers `ResourceNotFoundException` (HTTP 404).

```json
{"reports": [{
   "id": "report-AAAAAAAAAAAAAAAA", "version": 3, "name": "Synthetic report",
   "description": "Operator-supplied synthetic report", "category": "Training", "series": "Synthetic",
   "periodStart": "2026-01-01T00:00:00Z", "periodEnd": "2026-06-30T23:59:59Z",
   "state": "PUBLISHED", "acceptanceType": "EXPLICIT"}],
 "customerAgreements": [{
   "id": "customer-agreement-0000000000000001",
   "arn": "arn:aws:artifact::000000000000:customer-agreement/customer-agreement-0000000000000001",
   "name": "Synthetic agreement", "agreementArn": "arn:aws:artifact:::agreement/agreement-EXAMPLE",
   "effectiveStart": "2026-03-04T05:06:07Z", "type": "DEFAULT"}]}
```

- The two lists are `reports` and `customerAgreements`; both are optional. A member name must be exact and appear once per object, and exactly one JSON document may be in the file.
- A report is checked against the official `ReportDetail` shape (member names, types, enumerations, lengths and patterns). It needs `id` and `version`. `arn` and `deletedAt` cannot be supplied: the simulator sets `arn` to `arn:aws:artifact:us-east-1::report/<id>:<version>`. `state`, when present, can only be `PUBLISHED`, because how AWS lists an unpublished report is not documented. A report ID can appear once: the simulator holds one version of a report.
- A customer agreement is checked against the official `CustomerAgreementSummary` shape. It needs `id` and an `arn` that begins with `arn:aws:artifact::<account>:customer-agreement/` (the simulator account is `000000000000`). The reference fixes only that prefix, so the rest of the ARN is the operator's. `agreementArn`, when present, begins with `arn:aws:artifact:::agreement/`. `awsAccountId`, `effectiveEnd` and `organizationArn` cannot be supplied, and `state`, when present, can only be `ACTIVE`: the API reference describes ListCustomerAgreements as listing active customer agreements, so the simulator serves each record with `state` `ACTIVE` and `awsAccountId` set to its account.
- Timestamps are ISO 8601 text with a time zone, no finer than a millisecond and within the years 0001 to 9999 once converted to UTC (the wire carries a four-digit UTC year); `version` and `sequenceNumber` are JSON numbers.
- Limits that are the simulator's choice: 1 MiB, 300 reports, 300 customer agreements.

## Behaviour

| Operation | Simulated behaviour |
| --- | --- |
| ListReports | The reports of the file in file order, projected onto `ReportSummary`. `maxResults` 1 to 300; when omitted a page holds up to 300 records (the simulator's choice: the model documents no default), which with the file limit is every record. `nextToken` is bound to the operation and to the content of the file; any other token answers `ValidationException` (HTTP 400). |
| GetReportMetadata | The `ReportDetail` of the report. Without `reportVersion` the held version is returned; any other `reportVersion`, and an unknown `reportId`, answer `ResourceNotFoundException` (HTTP 404) to a caller the policy allows. See the authorization rule below for callers it does not. |
| ListCustomerAgreements | The customer agreements of the file in file order, each with `state` `ACTIVE` and `awsAccountId`. Paging as for ListReports. |
| GetAccountSettings, PutAccountSettings | The stored notification setting, `NOT_SUBSCRIBED` before the first Put. |

- Authorization comes first: `artifact:ListReports` and `artifact:ListCustomerAgreements` on `*`, `artifact:GetReportMetadata` on the report ARN. A caller who may not read a report gets the same answer whether or not the simulator holds it:
  - With `reportVersion`, the ARN of that version is evaluated, held or not. Not allowed: `AccessDeniedException` (HTTP 403). Allowed: the metadata if that version is held, `ResourceNotFoundException` (404) otherwise.
  - Without `reportVersion`, the metadata is returned only when the policy allows the ARN of the held version. A caller without that grant, and every caller of a report that is not held, is answered from the ARN that has `*` as its version (`...:report/<id>:*`), which does not depend on what is held: 404 when the policy allows that ARN, 403 otherwise.
  - So a held report that the caller may not read (for example an `Allow` on `report/<id>:*` with a `Deny` on the held version, or an `Allow` whose pattern does not cover the held version) answers 404 or 403 exactly as an unknown report ID does under the same policy, and the `X-Simulator-IAM-Decision` header is the same too. A 404 does not prove the report is not held.
  - The AWS documentation read for this page gives no rule for the ARN a request without `reportVersion` is evaluated on; this rule is the simulator's choice, made so that a refusal discloses nothing.
  - The `artifact:ReportCategory` and `artifact:ReportSeries` condition keys are not supplied to the policy evaluation.
- Errors carry the modeled code and a `message` only. The modeled members `resourceId`, `resourceType`, `reason` and `fieldList` are not returned.
- The simulator serves one global scope: the file, the setting and the report ARNs are the same whichever Region a request is signed for. Each team runs its own process with its own database, token and file.
- A restart with the same file keeps issued tokens valid; a restart with a different file, or without one, refuses them. The file is the only source: nothing of it is written to SQLite.

## Not implemented

- `GetTermForReport` and `GetReport` answer HTTP 501 `UnknownOperationException`. `GetTermForReport` returns a presigned Amazon S3 URL to the term document and a term token; `GetReport` takes that token and returns only a presigned Amazon S3 URL to the report document. The simulator serves no presigned URL (every request to it is authenticated with the local token), and the API reference does not document how long a term token lives, whether it can be reused, or which error a wrong token gets. No document content is held, and no acceptance of report terms is recorded.
- Accepting and terminating an agreement, listing agreements, reading one customer agreement, report versions and compliance inquiries are not in the pinned model (see P0). A customer agreement can therefore only be supplied by the operator; no API call creates, changes or ends one.
- Organization agreements, terminated agreements, unpublished or deleted reports, and several versions of one report.
- Notifications: the stored setting has no effect.

## Console and evidence

The AWS Artifact page of the service catalog shows the reports and the customer agreements through `ListReports` and `ListCustomerAgreements` with Next and Previous pages, and the metadata of a selected report through `GetReportMetadata`. It is read-only. The API reference at `/_simulator/docs/catalog.html?api=artifact` lists the same five operations.

- Go tests: `internal/aws/catalog/artifact_documents_test.go` and `cmd/simulator/artifact_flag_test.go`.
- Console unit test: `tools/console/test/artifact-documents.test.mjs` (run by CI).
- SDK fixture: `test/e2e/catalog_fixtures/artifact.json`, run by `test/e2e/aws_catalog_fixtures.py` with the synthetic file of `test/e2e/artifact_documents.py`, a second team without a file, and a restart.
- `test/e2e/artifact_documents.py` run as a script drives boto3, a participant identity, the console in a browser and restarts with and without the file. It is run by hand; no CI step runs it.
- Finite model: `formal/ArtifactDocumentCatalog.tla`. It is a bounded model of paging and of authorization before disclosure, not a proof of the Go code.
