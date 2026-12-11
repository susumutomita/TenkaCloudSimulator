# AWS Data Exchange

The simulator serves the **owned** half of AWS Data Exchange for S3 snapshots: data sets, revisions and assets, plus import and export jobs that copy bytes between assets and objects of the same team's local S3. There are no products, subscriptions or other accounts. Operation names, members, error codes and quotas below come from the botocore 1.41.6 model that the simulator pins, the [AWS Data Exchange API reference](https://docs.aws.amazon.com/data-exchange/latest/apireference/) and the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/dataexchange/dataexchange.json). Where this page says a rule is not verified, no official statement was found.

| Area | Operations | Local behavior |
| --- | --- | --- |
| Data sets and revisions | CreateDataSet, GetDataSet, ListDataSets, UpdateDataSet, DeleteDataSet, CreateRevision, GetRevision, ListDataSetRevisions, UpdateRevision, DeleteRevision | Generic catalog rows. A finalized revision is read-only (the model: "After it's in this read-only state"): it accepts no import, UpdateAsset or DeleteAsset (ConflictException) until UpdateRevision sets `Finalized` to false again, as the user guide's "De-finalize" describes. Deleting a revision removes its assets and jobs in the same transaction and a re-created revision starts empty; a data set that still has revisions cannot be deleted (ConflictException). |
| Jobs | CreateJob, GetJob, ListJobs, StartJob, CancelJob | `IMPORT_ASSETS_FROM_S3` and `EXPORT_ASSETS_TO_S3` only. CreateJob stores a `WAITING` job. StartJob runs the whole transfer in one SQLite transaction and returns HTTP 202; the job is then `COMPLETED` or `ERROR` (`IN_PROGRESS` is never observed, there is no background worker). CancelJob (HTTP 204) accepts only `WAITING` jobs, as documented; any other state is ConflictException. |
| Assets | GetAsset, ListRevisionAssets, UpdateAsset, DeleteAsset | `S3_SNAPSHOT` assets with `AssetDetails.S3SnapshotAsset.Size`. The asset keeps its bytes when the source object changes or is deleted. ListRevisionAssets sorts by name, descending, as documented. UpdateAsset renames; DeleteAsset removes the asset and its bytes. |

Every other official operation (CreateEventAction, CreateDataGrant, RevokeRevision, SendApiAsset, SendDataSetNotification, TagResource and the rest) answers HTTP 501 `UnknownOperationException`.

## Rules

- **Import.** `Details.ImportAssetsFromS3` names `DataSetId`, `RevisionId` and `AssetSources` (`Bucket`, `Key`). The asset name is the S3 key. The data set must have been created with `AssetType` `S3_SNAPSHOT`, and the revision must not be finalized (ConflictException at CreateJob, a `VALIDATION_EXCEPTION` job error if it was finalized between create and start).
- **Export.** `Details.ExportAssetsToS3` names `AssetDestinations` (`AssetId`, `Bucket`, optional `Key`). Without `Key` the asset name is the object key. A finalized revision can be exported. Two destinations of one job may not name the same bucket and key. `Encryption` is refused (ValidationException) because the local S3 does not encrypt.
- **Same Region and team.** Buckets are read and written only in the request's Region. A bucket in another Region is reported as missing. Jobs, assets and data sets of one Region are invisible from another (ResourceNotFoundException). Each team has its own process, database and tokens.
- **All or nothing.** All checks and reads of a job finish before the first write. A failed job (missing object, other Region, oversize, denied S3 access, full revision) ends in `ERROR` with `Errors[].Code` among `RESOURCE_NOT_FOUND_EXCEPTION`, `ACCESS_DENIED_EXCEPTION`, `SERVICE_QUOTA_EXCEEDED_EXCEPTION` and `VALIDATION_EXCEPTION`, and stores or writes nothing. Export writes run under a savepoint, so a refused destination undoes the earlier ones of the same job. A storage fault (SQLite or local S3 infrastructure) is HTTP 500 with the job still `WAITING` and nothing changed.
- **Authorization.** Every operation evaluates its `dataexchange:` action first: CreateJob, StartJob, CancelJob and GetJob on the job ARN `arn:aws:dataexchange:<region>:<account>:jobs/<id>`; ListJobs on `*`; ListRevisionAssets on the revision ARN; GetAsset, UpdateAsset and DeleteAsset on the asset ARN `.../revisions/<id>/assets/<id>`. Denied callers receive 403 AccessDeniedException before anything about the resource is disclosed, and nothing changes. StartJob additionally evaluates, with the caller's identity, `dataexchange:CreateAsset` on the revision ARN (import) or `dataexchange:GetAsset` on each asset ARN (export), answered as 403 with the job left `WAITING`, and `s3:GetObject` or `s3:PutObject` on `arn:aws:s3:::<bucket>/<key>`, recorded as an `ACCESS_DENIED_EXCEPTION` job error. The condition key `dataexchange:JobType` and S3 bucket policies are not evaluated. Whether the real service checks the S3 permissions at job start or job creation is not verified.
- **Retention.** The `JobEntry` documentation says jobs are deleted 90 days after creation. A job older than 90 days is invisible to GetJob, ListJobs, StartJob and CancelJob, does not count toward the per-revision cap and is physically removed the next time a job is created. The engine clock decides; there is no background goroutine.
- **Pagination.** ListJobs (newest first, optional `DataSetId` and `RevisionId` filters; an unknown filter id returns an empty list, which is not verified against AWS) and ListRevisionAssets accept `MaxResults` 1-200 (model range) and return `NextToken` whenever more items remain. The default page of 100 is the simulator's choice. A token is bound to its operation, Region and filter and a malformed or foreign token is ValidationException.

## Simulator limits

These are local limits, not AWS quotas. AWS allows 100 assets per import or export job, 10,000 assets per revision and 100 GB per asset ([endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/dataexchange.html)).

| Limit | Value | Refusal |
| --- | --- | --- |
| Assets per job | 1-4 | ValidationException at CreateJob |
| Asset size | 1 MiB | `SERVICE_QUOTA_EXCEEDED_EXCEPTION` job error (`LimitName` "Asset size in GB", `LimitValue` the limit in GB) |
| Assets per revision | 32 | `SERVICE_QUOTA_EXCEEDED_EXCEPTION` job error (`LimitName` "Assets per revision", `LimitValue` 32, the simulator's value) |
| Unexpired jobs per revision | 64 | ConflictException at CreateJob |
| Asset name or S3 key | 1-1024 bytes of printable UTF-8 | ValidationException |
| Asset bytes plus job records per Region | 32 MiB; every job is charged its details and a 16 KiB reserve for its errors (afterwards the bytes of its stored errors) | An import ends in `SERVICE_QUOTA_EXCEEDED_EXCEPTION` and stores nothing; CreateJob is refused (ValidationException) |

The local S3 store's own limits (8 MiB object, 64 MiB total) also apply to exports.

## Use

Open **AWS service catalog**, select **AWS Data Exchange**, choose a data set and revision, then import an S3 object, export or rename a selected asset, and start or cancel waiting jobs. The panel lists assets and jobs through the same native API as boto3 and Scalar. `test/e2e/dataexchange_assets.py` drives the workflow, including a restart, against the built binary; it is run by hand and no CI step runs it.

The embedded API reference (`/_simulator/docs/catalog.html?api=dataexchange`) serves every bound operation. Its paths (`/v1/jobs`, `/v1/data-sets/...`) are also valid local S3 bucket paths, so an unsigned request reaches Data Exchange only with the header `X-Simulator-Service: dataexchange`; the reference marks it required with that default, so Scalar's **Send** adds it without user action. `test/e2e/dataexchange_scalar.py` (run by hand, no CI step runs it) creates state with boto3, then uses real Scalar Sends in Chromium to list the same assets with the sizes boto3 reported, read the completed jobs, list jobs and rename an asset that boto3 reads back; a participant allowed only `dataexchange:GetJob` is refused UpdateAsset (403 AccessDeniedException, name unchanged), and a second team's reference answers 404 ResourceNotFoundException for the same job. The SDK fixture `test/e2e/catalog_fixtures/dataexchange.json` runs in `test/e2e/aws_catalog_fixtures.py`.

`formal/DataExchangeAssets.tla` checks the finite properties (atomic failure, byte snapshot, read-only finalized revisions until de-finalized, atomic export). Region isolation and the byte budgets are not modeled; native tests cover them. Bounded model checking is not a proof of the implementation.
