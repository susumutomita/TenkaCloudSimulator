# AWS HealthLake

The simulator serves HealthLake data stores, a bounded FHIR R4 endpoint for each data store, and import and export jobs over the local S3 store (issue #172). **Use synthetic records only.** Records are kept as plain text in the team's SQLite database and local S3.

**This is not a FHIR validator.** A resource that the simulator accepts can still be refused by AWS HealthLake; see [What is checked](#what-is-checked).

Sources (read 2026-12-23): the pinned botocore `healthlake` 2017-07-01 model, the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/healthlake/healthlake.json), the developer guide and API reference pages linked below, and the [FHIR R4 definitions](https://hl7.org/fhir/R4/).

## Operations

| Operation | IAM actions | Notes |
| --- | --- | --- |
| [CreateFHIRDatastore](https://docs.aws.amazon.com/healthlake/latest/APIReference/API_CreateFHIRDatastore.html), DescribeFHIRDatastore, ListFHIRDatastores, DeleteFHIRDatastore | the operation's own action | A data store answers `CREATING` and reads `ACTIVE` one second later. `DatastoreEndpoint` is the local FHIR endpoint. Deleting a data store deletes its resources and jobs; job output in S3 stays. |
| [StartFHIRImportJob](https://docs.aws.amazon.com/healthlake/latest/APIReference/API_StartFHIRImportJob.html), [StartFHIRExportJob](https://docs.aws.amazon.com/healthlake/latest/APIReference/API_StartFHIRExportJob.html) | the operation's own action on the data store, and `iam:PassRole` on `DataAccessRoleArn` | Runs the job inside the request; see [Jobs](#jobs). |
| [DescribeFHIRImportJob](https://docs.aws.amazon.com/healthlake/latest/APIReference/API_DescribeFHIRImportJob.html), [ListFHIRImportJobs](https://docs.aws.amazon.com/healthlake/latest/APIReference/API_ListFHIRImportJobs.html), [DescribeFHIRExportJob](https://docs.aws.amazon.com/healthlake/latest/APIReference/API_DescribeFHIRExportJob.html), [ListFHIRExportJobs](https://docs.aws.amazon.com/healthlake/latest/APIReference/API_ListFHIRExportJobs.html) | the operation's own action on the data store | The lists filter by `JobName`, `JobStatus`, `SubmittedBefore` and `SubmittedAfter`. |
| TagResource, UntagResource, ListTagsForResource | the operation's own action on the data store | Only data stores have tags. |

The modeled client errors have HTTP status 400. That includes `AccessDeniedException` on the six operations whose reference lists it: `CreateFHIRDatastore`, `DeleteFHIRDatastore`, `StartFHIRImportJob`, `StartFHIRExportJob`, `ListFHIRImportJobs` and `ListFHIRExportJobs`. The other operations answer a denial with the [common error](https://docs.aws.amazon.com/healthlake/latest/APIReference/CommonErrors.html), HTTP 403.

## FHIR endpoint

`DatastoreEndpoint` is `http://127.0.0.1:PORT/datastore/{datastoreId}/r4/`, the path AWS documents, on the socket that accepted the request. Requests need the simulator's local token, and are signed for the service `healthlake` with dummy `TCSIM` credentials or, unsigned, name the service and Region in headers ([routing](aws-catalog.md#routing-and-authorization)):

```sh
curl -H "X-Simulator-Token: $TOKEN" -H "X-Simulator-Service: healthlake" -H "X-Simulator-Region: us-east-1" \
  "http://127.0.0.1:<port>/datastore/<datastoreId>/r4/Patient?name=synthetic"
```

| Interaction | Request | IAM action on the data store |
| --- | --- | --- |
| [create](https://docs.aws.amazon.com/healthlake/latest/devguide/managing-fhir-resources-create.html) | `POST {Type}` | `healthlake:CreateResource` |
| [read](https://docs.aws.amazon.com/healthlake/latest/devguide/managing-fhir-resources-read.html) | `GET {Type}/{id}` | `healthlake:ReadResource` |
| [update](https://docs.aws.amazon.com/healthlake/latest/devguide/managing-fhir-resources-update.html) | `PUT {Type}/{id}` (201 for a new id) | `healthlake:UpdateResource` |
| [delete](https://docs.aws.amazon.com/healthlake/latest/devguide/managing-fhir-resources-delete.html) | `DELETE {Type}/{id}` (204, also when already deleted) | `healthlake:DeleteResource` |
| [search with GET](https://docs.aws.amazon.com/healthlake/latest/devguide/searching-fhir-resources-get.html) | `GET {Type}?{parameters}` | `healthlake:SearchWithGet` |
| [search with POST](https://docs.aws.amazon.com/healthlake/latest/devguide/searching-fhir-resources-post.html) | `POST {Type}/_search`, parameters in the URL or in a form body | `healthlake:SearchWithPost` |

`{Type}` is `Condition`, `Encounter`, `Observation` or `Patient`. The IAM action is evaluated before the data store is looked up; a denial is HTTP 403. Errors are an `OperationOutcome`.

Each write sets `meta.versionId` and `meta.lastUpdated` and answers the version as `ETag: W/"n"`. `If-Match` works on update and delete, and `If-None-Match: *` on update; a mismatch is HTTP 412. Reading a deleted resource is HTTP 410. A write is visible at once, so `x-amz-fhir-history-consistency-level` has no effect.

### Search parameters

| Type | Parameters |
| --- | --- |
| all | `_id`, `_lastUpdated`, `_count` (1 to 100, default 100), `_total` (`accurate` or `none`), `_format` (JSON) |
| Patient | `active`, `birthdate`, `family`, `gender`, `given`, `identifier`, `name` |
| Encounter | `class`, `date`, `identifier`, `patient`, `status`, `subject` |
| Observation | `category`, `code`, `date`, `encounter`, `identifier`, `patient`, `status`, `subject` |
| Condition | `category`, `clinical-status`, `code`, `encounter`, `identifier`, `onset-date`, `patient`, `recorded-date`, `subject` |

- A comma separates alternatives; repeated parameters must all match. `:missing` works on every parameter; `patient:missing=true` also finds a resource whose subject is not a Patient, such as a Group.
- Strings match from the start without regard to case, as FHIR R4 defines, or with `:exact` and `:contains`. The [HealthLake page](https://docs.aws.amazon.com/healthlake/latest/devguide/reference-fhir-search-parameters.html) calls the match case-sensitive while its examples search in lower case; this is the simulator's reading.
- Tokens take `code`, `system|code`, `|code` and `system|`, compared exactly, and `:not`. Parameters over plain codes (`status`, `gender`, `active`) take no system.
- Dates take the prefixes `eq`, `ne`, `gt`, `lt`, `ge`, `le`, `sa` and `eb`. A value without a time zone is UTC.
- References take `Type/id` or `id`. A stored absolute URL is not matched by its id.
- Results are ordered by id. The `next` link repeats the parameters with a `page` value and is followed with GET, also after a search with POST.

### What is checked

Element names, JSON types, lists, `[x]` alternatives, required elements and the values of plain code elements with a required value set, for the elements of the four types and of their common datatypes. `contained`, `implicitRules`, `modifierExtension`, `meta.profile` and `effectiveTiming` are refused.

Not checked: profiles, invariants, terminology (for example the codes of `Condition.clinicalStatus`), whether a referenced resource exists, and the content of backbone elements (for example `Observation.component`), extensions, narratives and attachments.

### What is refused

- HTTP 501: every other resource type, `GET metadata`, version reads and history, patch, bundles, conditional interactions, `$operations` (including `$export`), and the headers `If-None-Exist`, `If-Modified-Since`, `x-amz-fhir-idempotency-key` and `x-amzn-healthlake-fhir-validation-level`.
- HTTP 501: every FHIR request to a data store whose `AuthorizationStrategy` is a SMART on FHIR one, because the simulator validates no token. Jobs work on such a data store.
- HTTP 406: a `_format` other than JSON.
- HTTP 400: every other search parameter, prefix, modifier and result parameter (`_sort`, `_include`, chaining), and backslash escapes.

## Jobs

A job runs inside the Start request, so the answer already has the final status and `EndTime` equals `SubmitTime`; AWS answers `SUBMITTED` and works later. The data store must be `ACTIVE`. A `ClientToken` answers the same job for 24 hours without running it again.

The job ends `FAILED` with a `Message`, and leaves no resource and no file, unless:

- the role is a local role whose trust policy allows `healthlake.amazonaws.com` without conditions (the documented `aws:SourceAccount` and `aws:SourceArn` conditions are not evaluated, so a statement with them does not count);
- the role's policy allows `s3:ListBucket` on the input bucket, `s3:GetObject` on every input object, `s3:PutObject` on every output object, and `kms:DescribeKey` and `kms:GenerateDataKey` on the output key;
- both buckets are local buckets of the data store's Region;
- `KmsKeyId` is the key ID or key ARN of an enabled KMS key of the Region. Aliases are not resolved. The key is only checked: **the local S3 store does not encrypt the output with it**.

An [import](https://docs.aws.amazon.com/healthlake/latest/devguide/importing-fhir-data.html) reads every object under `InputDataConfig.S3Uri` as NDJSON and stores each line under its own `id`, as an update does. A line that is refused fails alone and makes the job `COMPLETED_WITH_ERRORS`. Under `<output>/<datastoreId>-FHIR_IMPORT-<jobId>/` it writes `manifest.json` and, named after each input file, `SUCCESS/` and `FAILURE/` files whose lines hold `lineId` and `UpdateResourceResponse`. AWS shows the content of the failure lines only; the success lines are the simulator's own. `ValidationLevel` is refused, and `Throughput` is not reported because nothing is measured.

An export writes the current resources, one per line, to `<output>/<datastoreId>-FHIR_EXPORT-<jobId>/<Type>/<Type>-<n>.ndjson`. AWS documents this layout for `$export` only.

## Limits

These are the simulator's own: 10 data stores per Region, 1000 resource ids per data store (deleted ones included), 32 KiB per resource as stored (its id and `meta` included; a request body or import line may have 64 KiB), 100 objects and 1000 resources per import, and 100 import and 100 export jobs per data store. The local S3 store accepts objects of at most 8 MiB.

Not implemented: `PreloadDataConfig` (the Synthea sample data is AWS-owned), `UpdateFHIRDatastore`, analytics, and natural language processing.

## Verification

`internal/aws/catalog/healthlake_test.go` covers the endpoint and the jobs. `test/e2e/aws_catalog_fixtures.py healthlake` runs the SDK operations against the binary with the local IAM, KMS and S3 stores.
