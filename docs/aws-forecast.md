# Amazon Forecast

The simulator serves Amazon Forecast through the pinned botocore 1.41.6 `forecast` model (JSON protocol, target prefix `AmazonForecast`, SigV4 service `forecast`). Datasets, dataset groups and dataset import jobs are stored in each team's SQLite database. Import jobs read one CSV object from the simulator's own S3 store through a local IAM role. Nothing contacts AWS.

Sources read for this page (2026-12-11): the operation documentation strings of the pinned botocore model; the service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/forecast/forecast.json`; the Amazon Forecast Developer Guide pages "What Is Amazon Forecast?", "Guidelines and Quotas", "Exponential Smoothing (ETS) Algorithm", "Importing Datasets" ("Dataset Domains and Dataset Types" and "Dataset Groups" sections), "Dataset Guidelines for Forecast" and the API reference page "CreateDataset".

## Availability

Every Developer Guide page listed above carries the notice: "Amazon Forecast is no longer available to new customers. Existing customers of Amazon Forecast can continue to use the service as normal." No end-of-support date is given on those pages. The simulator serves the service as for an existing customer.

## What is not served, and why

Training and prediction need the service's algorithms. The ETS page states that the Amazon Forecast ETS algorithm calls the `ets` function of the R `forecast` package; DeepAR+ and CNN-QR are trained neural networks, and Prophet, NPTS and ARIMA are equally external implementations. The simulator has none of them and does not imitate them, so `CreatePredictor`, `CreateAutoPredictor`, `CreateForecast` and every other predictor, forecast, explainability, monitor, what-if and export operation, `StopResource`, `ResumeResource`, `GetAccuracyMetrics` and `DeleteResourceTree` answer HTTP 501 `UnknownOperationException`. `QueryForecast` belongs to the separate `forecastquery` service and is not served.

## Operations

| Operation | IAM actions checked | Behaviour |
| --- | --- | --- |
| `CreateDataset`, `DescribeDataset`, `ListDatasets`, `DeleteDataset` | `forecast:<Operation>`; a create with `Tags` also `forecast:TagResource` on the new ARN | Datasets are `ACTIVE` when created. 1,500 per Region (quota page, `LimitExceededException`). `EncryptionConfig` is refused with `InvalidInputException`: no data is encrypted and no KMS key is used. A dataset that has import jobs answers `ResourceInUseException` on delete. |
| `CreateDatasetGroup`, `DescribeDatasetGroup`, `ListDatasetGroups`, `UpdateDatasetGroup`, `DeleteDatasetGroup` | `forecast:<Operation>`; create with tags also `forecast:TagResource`; `UpdateDatasetGroup` on the group and on every named dataset | 500 per Region (quota page). Dataset composition below. |
| `CreateDatasetImportJob` | `forecast:CreateDatasetImportJob` on the job, `iam:PassRole` on the role, and with `Tags` `forecast:TagResource` on the job | Import below. |
| `DescribeDatasetImportJob`, `ListDatasetImportJobs`, `DeleteDatasetImportJob` | `forecast:<Operation>` on the job ARN; the list on `*` | Below. |
| `TagResource`, `UntagResource`, `ListTagsForResource` | `forecast:<Operation>` | Datasets, dataset groups and import jobs. Keys must not start with `aws:` in any letter case, at most 50 per resource. |

Each operation checks exactly the actions the service authorization reference lists for it, before anything is read; a refused call changes nothing. The JSON protocol answers every modeled client error, including `ResourceNotFoundException`, with HTTP 400.

## Dataset groups

A dataset group holds at most three datasets, one of each dataset type (quota page: "Maximum number of datasets in a dataset group: 3 (1 for each type)"; Dataset Groups section), and each dataset's `Domain` must equal the group's (CreateDatasetGroup documentation). `CreateDatasetGroup` and `UpdateDatasetGroup` answer `ResourceNotFoundException` for a dataset that does not exist in the Region and `InvalidInputException` for a domain mismatch, a repeated type or more than three datasets. `UpdateDatasetGroup` replaces the list. Deleting a dataset does not update the groups that hold it, as the DeleteDataset documentation says.

## Dataset import jobs

`CreateDatasetImportJob` runs the import inside the request's transaction and answers when it is done; the job is then `ACTIVE` or `CREATE_FAILED`, never pending.

Accepted input:

- `DataSource.S3Config.Path` names one object, `s3://bucket/key`, of at most 1 MiB (a simulator bound). AWS also imports a whole bucket or folder; the simulator refuses that with `InvalidInputException`.
- `RoleArn` is an IAM role of the account (`InvalidInputException` otherwise, as documented). The published model gives `RoleArn` the shared `Arn` pattern, which requires `forecast` as the service of the ARN and so matches no IAM role ARN; the simulator checks role ARNs against an IAM role pattern instead. The served API reference still shows the published pattern.
- `TimestampFormat` is `yyyy-MM-dd` (only for the `Y`, `M`, `W` and `D` data frequencies) or `yyyy-MM-dd HH:mm:ss`, the documented default.
- `ImportMode` `FULL` (default) or `INCREMENTAL`; `Format` `CSV` (default).
- Refused with `InvalidInputException`: `KMSKeyArn`, `TimeZone`, `GeolocationFormat`, `UseGeolocationForTimeZone`, `Format` `PARQUET` and any other `TimestampFormat`.

Job names are unique per dataset (`ResourceAlreadyExistsException`), and a Region holds at most 1,000 import jobs (quota page, `LimitExceededException`). The job ARN is `arn:aws:forecast:<Region>:<account>:dataset-import-job/<dataset name>/<job name>`.

The job then reads the object as the role: the role must exist, trust `forecast.amazonaws.com` and be allowed `s3:GetObject` on the object by its identity policy. The CSV has no header (the "Dataset Guidelines for Forecast" page recommends omitting it), a comma delimiter, and one field per schema attribute in schema order. Integer and float fields must parse; an empty value counts in `CountNull` and `NaN` in `CountNan`. Other fields must not be empty. Timestamps must match the format. No field may hold a control character. A UTF-8 byte-order mark is skipped. A schema with a `geolocation` attribute is not imported. The sum and the squared deviations of a numeric attribute must fit a finite float64. Any of these problems, a missing object, an unusable role or a denied read stores the job as `CREATE_FAILED` with a `Message` and changes nothing else.

A successful job is `ACTIVE` with:

- `FieldStatistics` per schema attribute: `Count` (non-empty values), `CountDistinct`, `CountNull`, `CountNan`, and for integer and float attributes `Min`, `Max`, `Avg` and the population `Stddev` of the non-NaN values.
- `DataSize`: the dataset's imported bytes divided by 10^9. `FULL` replaces the dataset's size with the object's; `INCREMENTAL` adds to it.

These definitions are the simulator's own; the model describes the members but not how AWS computes them. The imported values are not kept, because no predictor can use them.

`ListDatasetImportJobs` lists the Region's jobs in creation order. It takes the documented `DatasetArn` and `Status` filters with `IS` and `IS_NOT`; the published `Filter.Value` pattern is the same `Arn` pattern and would refuse every status value, so the simulator checks the value against its key instead. `MaxResults` is 1-100, and 100 when omitted (a simulator choice). A `NextToken` it did not issue answers `InvalidNextTokenException`. `DeleteDatasetImportJob` removes the job only.

## DataFrequency

`DataFrequency` follows the CreateDataset API reference text: an integer followed by `Y`, `M`, `W`, `D`, `H` or `min` within the unit's range (min 1-59, H 1-23, D 1-6, W 1-4, M 1-11, Y 1), or one of the bare units `Y`, `M`, `W`, `D` and `H` that the model lists. The published pattern (`^Y|M|W|D|H|30min|15min|10min|5min|1min$`) would refuse `1D` or `2W`, which the reference text documents, so the simulator replaces it with this rule. The Domain and DatasetType combination and the required fields of each are not checked.

## State, isolation and restart

Each team has its own process, SQLite database and token. Datasets, dataset groups and import jobs are catalog rows; the dataset's imported size is kept beside the dataset and is deleted with it. Rows stored by the previous release (dataset groups without `DatasetArns`) load unchanged and can be updated. Regions are isolated: a resource of another Region answers `ResourceNotFoundException`.

## Console

The AWS service catalog view for Amazon Forecast shows a "Dataset imports and groups" panel:

- the Region's import jobs (all pages), with the selected job's status, message, data size and field statistics;
- a form to start an import;
- a delete action per job;
- the selected dataset group's datasets, which can be changed and saved.

Datasets and dataset groups are created and deleted in the generic tabs below it.

## Verification

- Go tests: `internal/aws/catalog/forecast_import_test.go`, `internal/aws/catalog/services_ml2_test.go` and `internal/aws/forecast_s3_test.go`.
- SDK: `test/e2e/catalog_fixtures/forecast.json`, run by `test/e2e/aws_catalog_fixtures.py`, creates a real IAM role and S3 object and imports them. `test/e2e/forecast_import.py` drives the import workflow, paging, failure and a restart against the built binary; no CI step runs it, and it is run by hand.
- Console helpers: `tools/console/test/forecast-imports.test.mjs`.
- Formal model: `formal/ForecastDatasetImports.tla` checks refusal frames, failed imports, authorization including `iam:PassRole` and tagging, the job limit, unique names, datasets in use, dataset group composition and Region isolation. It is a bounded model, not a proof of the implementation.
