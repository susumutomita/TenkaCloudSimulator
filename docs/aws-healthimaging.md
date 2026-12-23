# AWS HealthImaging

The simulator serves AWS HealthImaging data stores, DICOM import jobs and image set metadata with versions. Import jobs read bounded synthetic DICOM P10 files from the local S3 store. The service uses the `rest-json` protocol with signing name `medical-imaging` (model version 2023-07-19). The image set operations carry the official host prefix `runtime-`, which cannot address the loopback endpoint, so SDK clients disable host-prefix injection (botocore `inject_host_prefix=False`).

This is the first scope of issue #171 (data stores, DICOM import jobs and image set metadata). Pixel data and image frames are not served: `GetImageFrame` and `CopyImageSet` answer HTTP 501 `UnknownOperationException` (see [What remains](#what-remains)).

Sources (read 2026-12-13): the pinned botocore `medical-imaging` 2023-07-19 model and its documentation strings; the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/medical-imaging/medical-imaging.json); the developer guide pages [concepts](https://docs.aws.amazon.com/healthimaging/latest/devguide/getting-started-concepts.html), [import jobs](https://docs.aws.amazon.com/healthimaging/latest/devguide/understanding-import-jobs.html), [image sets](https://docs.aws.amazon.com/healthimaging/latest/devguide/understanding-image-sets.html), [metadata normalization](https://docs.aws.amazon.com/healthimaging/latest/devguide/metadata-normalization.html), [supported transfer syntaxes](https://docs.aws.amazon.com/healthimaging/latest/devguide/supported-transfer-syntaxes.html), [DICOM element constraints](https://docs.aws.amazon.com/healthimaging/latest/devguide/dicom-element-constraints.html), [DICOM metadata constraints](https://docs.aws.amazon.com/healthimaging/latest/devguide/dicom-metadata-constraints.html), [search](https://docs.aws.amazon.com/healthimaging/latest/devguide/search-image-sets.html), [metadata](https://docs.aws.amazon.com/healthimaging/latest/devguide/get-image-set-metadata.html), [versions](https://docs.aws.amazon.com/healthimaging/latest/devguide/list-image-set-versions.html), [update](https://docs.aws.amazon.com/healthimaging/latest/devguide/update-image-set-metadata.html), [copy](https://docs.aws.amazon.com/healthimaging/latest/devguide/copy-image-set.html), [image frames](https://docs.aws.amazon.com/healthimaging/latest/devguide/get-image-frame.html), [delete image set](https://docs.aws.amazon.com/healthimaging/latest/devguide/delete-image-set.html), [delete data store](https://docs.aws.amazon.com/healthimaging/latest/devguide/delete-data-store.html) and [endpoints and quotas](https://docs.aws.amazon.com/healthimaging/latest/devguide/endpoints-quotas.html); and the API reference [DatastoreProperties](https://docs.aws.amazon.com/healthimaging/latest/APIReference/API_DatastoreProperties.html).

## Operations

| Operation | IAM checks (exactly those the authorization reference lists) | Notes |
| --- | --- | --- |
| CreateDatastore | `medical-imaging:CreateDatastore` on `*`; `medical-imaging:TagResource` on the new data store when `tags` is not empty | Answers `CREATING`; the status reads `ACTIVE` one second later on the engine clock. |
| GetDatastore, DeleteDatastore | the operation's own action on the data store | DeleteDatastore answers `ConflictException` while image sets remain. |
| ListDatastores | `medical-imaging:ListDatastores` on `*` | `datastoreStatus` filters on the evaluated status. |
| StartDICOMImportJob | `medical-imaging:StartDICOMImportJob` on the data store; `iam:PassRole` on `dataAccessRoleArn` | Runs the job inside the request; see [Import jobs](#import-jobs). |
| GetDICOMImportJob, ListDICOMImportJobs | the operation's own action on the data store | |
| SearchImageSets | `medical-imaging:SearchImageSets` on the data store | |
| GetImageSet, GetImageSetMetadata, ListImageSetVersions, UpdateImageSetMetadata, DeleteImageSet | the operation's own action on the data store, then on the image set | |
| TagResource, UntagResource, ListTagsForResource | the operation's own action on the data store or image set | Tag keys starting with `aws:` are refused. |
| CopyImageSet, GetImageFrame | none | HTTP 501 `UnknownOperationException`. |

Authorization runs before any lookup. A denied request answers `AccessDeniedException` with HTTP 403, as each operation's Errors section lists, and changes nothing. A missing data store, job or image set answers `ResourceNotFoundException` (404), a state or version conflict answers `ConflictException` (409), a quota answers `ServiceQuotaExceededException` (402), and invalid input answers `ValidationException` (400).

The service answers in us-east-1, us-west-2 and eu-west-1 of the simulator's Regions. The endpoints page also lists ap-southeast-2 and eu-west-2, which the simulator does not have. A request for ap-northeast-1 is refused.

## Data stores

At most 100 data stores exist per Region, the default quota. `kmsKeyArn`, `lambdaAuthorizerArn` and `losslessStorageFormat` are stored and echoed without contacting KMS or Lambda, because no pixel data is stored. A data store name defaults to its identifier. Data stores that earlier simulator versions stored as `CREATING` read `ACTIVE` the same way.

## Import jobs

`StartDICOMImportJob` checks these, then runs the job inside the request:

- `clientToken` is kept for 24 hours. A retry with the same parameters answers the first job; different parameters answer `ConflictException`. The lookup and the purge use the same 24-hour lifetime.
- The data store must be `ACTIVE`.
- `inputOwnerAccountId` must be the simulator account.

The job ends `COMPLETED` or `FAILED` (with a message), and `endedAt` equals `submittedAt`. It fails without writing anything in any of these cases:

- the role is missing or does not trust `medical-imaging.amazonaws.com`;
- either bucket is missing or belongs to another Region;
- the role's identity policy does not allow `s3:ListBucket` on the input bucket, `s3:GetObject` on each object and `s3:PutObject` on each result file;
- the input holds more than 200 objects (a simulator limit).

A completed job writes `job-output-manifest.json`, `SUCCESS/success.ndjson` and `FAILURE/failure.ndjson` under `<outputS3Uri>/<datastoreId>-DicomImport-<jobId>/`. No `WARNING` file is written. An object that is not a readable DICOM P10 file is listed in `failure.ndjson` and the rest are imported.

### DICOM files

These are accepted:

- data sets in implicit VR little endian or explicit VR little endian;
- data sets in the encapsulated syntaxes of the supported list, read up to the pixel data.

These fail the file:

- deflated or big-endian data sets;
- text that is not UTF-8;
- control characters;
- values over the documented element length limits;
- a missing StudyInstanceUID, SeriesInstanceUID, SOPInstanceUID or TransferSyntaxUID.

Sequences are skipped, with nesting bounded at 8.

Only these elements are kept:

| Level | Elements |
| --- | --- |
| Patient | PatientName, PatientID, PatientBirthDate, PatientSex |
| Study | StudyInstanceUID, StudyDate, StudyTime, StudyID, AccessionNumber, StudyDescription, ReferringPhysicianName |
| Series | SeriesInstanceUID, SeriesNumber, Modality, SeriesDescription, BodyPartExamined |
| Instance | SOPClassUID, SOPInstanceUID, InstanceNumber, the image pixel description |

Pixel data is never read or stored. Metadata therefore has no `ImageFrames` and no `StoredTransferSyntaxUID`: their HTJ2K checksums cannot be produced truthfully.

## Image sets

Instances of one study and series that agree on their kept patient, study and series elements share an image set:

- When they agree with the series' primary image set, they join it as a new version.
- When they conflict with it, they become a non-primary image set.
- When the series has no primary image set, they form a new one.

A data store holds at most 1000 image sets (a simulator limit). An import that would exceed it is refused with `ServiceQuotaExceededException` (HTTP 402); no job is recorded and nothing is written. The same answer comes when the simulator's client-token store is full.

| Operation | Behaviour |
| --- | --- |
| GetImageSet | Returns a version (`versionId`, default latest). Its state is `ACTIVE`, with workflow status `IMPORTED` for an imported version or `UPDATED` for a version made by an update or revert. |
| GetImageSetMetadata | Returns the gzip-compressed JSON of a version (`contentType` `application/json`, `contentEncoding` `gzip`). |
| ListImageSetVersions | Pages the versions. |
| UpdateImageSetMetadata | See below. |
| DeleteImageSet | Removes the image set and its versions at once, and answers `LOCKED` and `DELETING`. |

`UpdateImageSetMetadata` takes the current `latestVersionId`; any other value answers `ConflictException`. It then does one of the following and stores the result as a new version at once:

- applies `updatableAttributes` and `removableAttributes` to Patient, Study, existing Series and Instances (string, number or null values; sequences are refused);
- reverts to an earlier version with `revertToVersionId`.

StudyInstanceUID, SeriesInstanceUID, SOPInstanceUID and StudyID can change only with `force` on a non-primary image set. An instance is removed only with `force`. The answer reports `LOCKED` and `UPDATING`; later reads show `ACTIVE` and `UPDATED`. `lastAccessedAt` and `storageTier` are not reported.

`SearchImageSets` filters on these fields:

| Operator | Fields |
| --- | --- |
| `EQUAL` | DICOMPatientId, DICOMAccessionNumber, DICOMStudyId, DICOMStudyInstanceUID, DICOMSeriesInstanceUID, createdAt, updatedAt, DICOMStudyDateAndTime, isPrimary |
| `BETWEEN` | createdAt, updatedAt, DICOMStudyDateAndTime |

Results are sorted by `updatedAt` descending unless `sort` says otherwise. Page tokens are bound to the request.

## Console

The catalog page for AWS HealthImaging has an **Image sets** panel. It lists the Region's data stores and loads every page of `SearchImageSets` for the selected one, showing each image set's ID, patient ID, study and series UIDs, modality, version and primary flag. It can delete the selected image set. Data stores, import jobs and updates use the generic catalog form, the SDK or Scalar.

## Verification

- Native Go tests: `internal/aws/catalog/medicalimaging_test.go`, `medicalimaging_dicom_test.go` and `internal/aws/medicalimaging_s3_test.go`.
- Console helper tests: `tools/console/test/medicalimaging-imagesets.test.mjs`.
- Catalog fixture: `test/e2e/catalog_fixtures/medical-imaging.json`, run by `test/e2e/aws_catalog_fixtures.py medical-imaging`.
- End-to-end script: `test/e2e/healthimaging_import.py`, run by hand. It covers boto3, refusals, participant policy, restart and the console at 1440 and 390 pixels wide.

All test DICOM files are synthetic and generated at run time.

The finite model `formal/HealthImagingImports.tla` checks import atomicity, client tokens, optimistic versions, the force rule, reverts and deletion. It is not a proof of the Go code.

## What remains

Not served, and outside the first scope of issue #171:

- `GetImageFrame` and `CopyImageSet` (HTTP 501). They need stored pixel data and HTJ2K-encoded frames, which are not produced.
- `ImageFrames` and `StoredTransferSyntaxUID` in metadata.
- Deflated and big-endian transfer syntaxes.
- DICOM elements outside the kept list.
- `WARNING` result files.
- Concurrent import job limits, because jobs finish inside the request.
