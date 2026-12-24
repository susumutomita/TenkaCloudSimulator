# Amazon Forecast

The simulator serves Amazon Forecast through the pinned botocore 1.41.6 models `forecast` (target prefix `AmazonForecast`) and `forecastquery` (`AmazonForecastRuntime`), both JSON protocol with the SigV4 service `forecast`. Datasets, dataset groups, dataset import jobs, predictors and forecasts are stored in each team's SQLite database. Import jobs read one CSV object from the simulator's own S3 store through a local IAM role. Nothing contacts AWS.

Sources read for this page (2026-12-11): the operation documentation strings of the pinned botocore model; the service authorization reference `https://servicereference.us-east-1.amazonaws.com/v1/forecast/forecast.json`; the Amazon Forecast Developer Guide pages "What Is Amazon Forecast?", "Guidelines and Quotas", "Exponential Smoothing (ETS) Algorithm", "Importing Datasets" ("Dataset Domains and Dataset Types" and "Dataset Groups" sections), "Dataset Guidelines for Forecast" and the API reference page "CreateDataset". For predictors and forecasts (read 2026-12-23): the API reference pages linked in the table and the pages "Data Aggregation for Different Forecast Frequencies", "Handling Missing Values", "Updating Data", "Deleting Resources" and the predefined dataset domains.

## Availability

Every Developer Guide page listed above carries the notice: "Amazon Forecast is no longer available to new customers. Existing customers of Amazon Forecast can continue to use the service as normal." No end-of-support date is given on those pages. The simulator serves the service as for an existing customer.

## What is not served, and why

The simulator has none of the Amazon Forecast algorithms (ETS, ARIMA, Prophet, NPTS, DeepAR+, CNN-QR) and does not imitate them. Predictors and forecasts are computed by one baseline that the simulator defines, described [below](#predictors-and-forecasts). Its algorithm ARN is

```
arn:aws:forecast:::algorithm/TenkaCloudSimulator-Seasonal-Empirical-Baseline
```

`CreatePredictor` accepts only this `AlgorithmArn`, and `DescribePredictor` returns it. `CreateAutoPredictor` and every other auto predictor, explainability, monitor, what-if and export operation, `StopResource`, `ResumeResource`, `GetAccuracyMetrics` and `DeleteResourceTree` answer HTTP 501 `UnknownOperationException`, and so does `QueryWhatIfForecast`.

## Operations

| Operation | IAM actions checked | Behaviour |
| --- | --- | --- |
| `CreateDataset`, `DescribeDataset`, `ListDatasets`, `DeleteDataset` | `forecast:<Operation>`; a create with `Tags` also `forecast:TagResource` on the new ARN | Datasets are `ACTIVE` when created. 1,500 per Region (quota page, `LimitExceededException`). `EncryptionConfig` is refused with `InvalidInputException`: no data is encrypted and no KMS key is used. A dataset that has import jobs answers `ResourceInUseException` on delete. |
| `CreateDatasetGroup`, `DescribeDatasetGroup`, `ListDatasetGroups`, `UpdateDatasetGroup`, `DeleteDatasetGroup` | `forecast:<Operation>`; create with tags also `forecast:TagResource`; `UpdateDatasetGroup` on the group and on every named dataset | 500 per Region (quota page). Dataset composition below. |
| `CreateDatasetImportJob` | `forecast:CreateDatasetImportJob` on the job, `iam:PassRole` on the role, and with `Tags` `forecast:TagResource` on the job | Import below. |
| `DescribeDatasetImportJob`, `ListDatasetImportJobs`, `DeleteDatasetImportJob` | `forecast:<Operation>` on the job ARN; the list on `*` | Below. |
| [`CreatePredictor`](https://docs.aws.amazon.com/forecast/latest/dg/API_CreatePredictor.html) | `forecast:CreatePredictor` on the dataset group, and with `Tags` `forecast:TagResource` on the new predictor | Trains the baseline on the imported data. 500 per Region (quota page). |
| [`CreateForecast`](https://docs.aws.amazon.com/forecast/latest/dg/API_CreateForecast.html) | `forecast:CreateForecast` on the predictor, and with `Tags` `forecast:TagResource` on the new forecast | Computes the forecast. 100 per Region (quota page). |
| [`DescribePredictor`](https://docs.aws.amazon.com/forecast/latest/dg/API_DescribePredictor.html), [`DeletePredictor`](https://docs.aws.amazon.com/forecast/latest/dg/API_DeletePredictor.html), [`DescribeForecast`](https://docs.aws.amazon.com/forecast/latest/dg/API_DescribeForecast.html), [`DeleteForecast`](https://docs.aws.amazon.com/forecast/latest/dg/API_DeleteForecast.html) | `forecast:<Operation>` on the resource | A predictor with forecasts and a dataset group with predictors answer `ResourceInUseException` on delete. |
| [`ListPredictors`](https://docs.aws.amazon.com/forecast/latest/dg/API_ListPredictors.html), [`ListForecasts`](https://docs.aws.amazon.com/forecast/latest/dg/API_ListForecasts.html) | `forecast:<Operation>` on `*` | Creation order, with the documented filters `DatasetGroupArn` and `Status`, for forecasts also `PredictorArn`. |
| [`QueryForecast`](https://docs.aws.amazon.com/forecast/latest/dg/API_forecastquery_QueryForecast.html) | `forecast:QueryForecast` on the forecast | Returns the computed values of one item. |
| `TagResource`, `UntagResource`, `ListTagsForResource` | `forecast:<Operation>` | Every resource above. Keys must not start with `aws:` in any letter case, at most 50 per resource. |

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

The job then reads the object as the role: the role must exist, trust `forecast.amazonaws.com` and be allowed `s3:GetObject` on the object by its identity policy. The CSV has no header (the "Dataset Guidelines for Forecast" page recommends omitting it), a comma delimiter, and one field per schema attribute in schema order. Integer and float fields must parse; an empty value counts in `CountNull` and `NaN` in `CountNan`. Other fields must not be empty. Timestamps must match the format. No field may hold a control character. A UTF-8 byte-order mark is skipped. A schema with a `geolocation` attribute is not imported. Any of these problems, a missing object, an unusable role or a denied read stores the job as `CREATE_FAILED` with a `Message` and changes nothing else.

A successful job is `ACTIVE` with:

- `FieldStatistics` per schema attribute: `Count` (non-empty values), `CountDistinct`, `CountNull`, `CountNan`, and for integer and float attributes `Min`, `Max`, `Avg` and the population `Stddev` of the non-NaN values. The simulator rounds `Avg` and `Stddev` once, from exact sums.
- `DataSize`: the dataset's imported bytes divided by 10^9. `FULL` replaces the dataset's size with the object's; `INCREMENTAL` adds to it.

These definitions are the simulator's own; the model describes the members but not how AWS computes them. The imported objects of a `TARGET_TIME_SERIES` dataset are kept for predictors, at most 8 MiB per dataset (a simulator bound; a job beyond it is `CREATE_FAILED`). Of other datasets only the statistics are kept.

`ListDatasetImportJobs` lists the Region's jobs in creation order. It takes the documented `DatasetArn` and `Status` filters with `IS` and `IS_NOT`; the published `Filter.Value` pattern is the same `Arn` pattern and would refuse every status value, so the simulator checks the value against its key instead. `MaxResults` is 1-100, and 100 when omitted (a simulator choice). A `NextToken` it did not issue answers `InvalidNextTokenException`. `DeleteDatasetImportJob` removes the job only.

## Predictors and forecasts

The baseline is the simulator's own rule. No value it returns is, or approximates, the output of an Amazon Forecast algorithm.

1. **Records.** A record replaces an earlier one with the same item, dimensions (other string attributes) and timestamp, as documented for incremental imports. The simulator applies this inside one object too.
2. **Series.** `CreatePredictor` sums the target values per item and forecast period, over all dimensions. A missing value and a period without a record, up to the dataset's last period, count as 0. Sum and zero are the documented defaults for aggregation and filling. Periods start at the documented default boundaries: the minute, the hour, midnight, Monday, the first of the month, January 1.
3. **Sample.** For each step of the horizon `CreateForecast` takes the item's values at the same position of the season: one day for `min` and `H`, 7 days for `D`, 52 weeks for `W`, 12 months for `M`, none for `Y`. An item with less than two seasons of data uses all its values.
4. **Values.** `mean` is the average of the sample. A quantile is the smallest sample value that at least that share of the sample does not exceed.

`CreatePredictor` takes `PredictorName`, `AlgorithmArn`, `ForecastHorizon`, `ForecastTypes`, `InputDataConfig.DatasetGroupArn`, `FeaturizationConfig.ForecastFrequency` and `Tags`; `CreateForecast` takes `ForecastName`, `PredictorArn`, `ForecastTypes` and `Tags`. Every other member is refused by name with `InvalidInputException`, because the baseline would not use it. `PerformAutoML` and `PerformHPO` may be `false`. The same error answers:

- a dataset group that does not hold exactly one dataset, the target time series: related time series and item metadata would not be used;
- a target dataset without the item, timestamp and target attributes of its domain, or with another attribute that is not a string;
- a dataset without imported data, or whose data an earlier release imported without keeping it (import it again with `ImportMode` `FULL`);
- a `ForecastFrequency` other than `D`, `W`, `Y` or a count of `min`, `H` or `M` that divides an hour, a day or a year, or one finer than the dataset's `DataFrequency`;
- a `ForecastHorizon` above 500 or above one third of the dataset's periods;
- more than five `ForecastTypes`, repeated ones, or one that is not `mean` or 0.01 to 0.99. They default to 0.1, 0.5 and 0.9, and a forecast's to its predictor's.

Both operations finish inside the request. A stored predictor or forecast is always `ACTIVE`; what cannot be computed is refused and stores nothing, where AWS would create the resource and report `CREATE_FAILED`. A predictor keeps the data it was trained on, so a later import changes only predictors created afterwards.

`QueryForecast` takes one filter, the item attribute of the domain (`item_id`, `instance_type`, `workforce_type` or `metric_name`), and optionally `StartDate` and `EndDate` (`yyyy-MM-dd'T'HH:mm:ss`, both included). `Predictions` holds one list per forecast type, named `p10` or `mean`. An item the forecast does not hold answers `ResourceNotFoundException` (a simulator choice). The answer is never paged, so any `NextToken` answers `InvalidNextTokenException`. The documented 30 days after which a forecast can no longer be queried are not applied.

Simulator bounds, refused with `LimitExceededException`: 100,000 periods per predictor, 100,000 values per forecast, and 64 MiB of imported data, predictors and forecasts together.

Example with the AWS CLI, after a daily target dataset was imported into the group `retail`:

```sh
aws forecast create-predictor --predictor-name demand --forecast-horizon 7 \
  --algorithm-arn arn:aws:forecast:::algorithm/TenkaCloudSimulator-Seasonal-Empirical-Baseline \
  --input-data-config DatasetGroupArn=arn:aws:forecast:us-east-1:000000000000:dataset-group/retail \
  --featurization-config ForecastFrequency=D
aws forecast create-forecast --forecast-name week \
  --predictor-arn arn:aws:forecast:us-east-1:000000000000:predictor/demand
aws forecastquery query-forecast --filters item_id=lamp \
  --forecast-arn arn:aws:forecast:us-east-1:000000000000:forecast/week
```

## DataFrequency

`DataFrequency` follows the CreateDataset API reference text: an integer followed by `Y`, `M`, `W`, `D`, `H` or `min` within the unit's range (min 1-59, H 1-23, D 1-6, W 1-4, M 1-11, Y 1), or one of the bare units `Y`, `M`, `W`, `D` and `H` that the model lists. The published pattern (`^Y|M|W|D|H|30min|15min|10min|5min|1min$`) would refuse `1D` or `2W`, which the reference text documents, so the simulator replaces it with this rule. The Domain and DatasetType combination and the required fields of each are not checked.

## State, isolation and restart

Each team has its own process, SQLite database and token. Datasets, dataset groups and import jobs are catalog rows; the dataset's imported size and target data, and the values of predictors and forecasts, are kept beside their resource and are deleted with it. Rows stored by the previous release (dataset groups without `DatasetArns`) load unchanged and can be updated. Regions are isolated: a resource of another Region answers `ResourceNotFoundException`.

## Console

The AWS service catalog view for Amazon Forecast shows a "Dataset imports and groups" panel:

- the Region's import jobs (all pages), with the selected job's status, message, data size and field statistics;
- a form to start an import;
- a delete action per job;
- the selected dataset group's datasets, which can be changed and saved.

Datasets, dataset groups, predictors and forecasts are created and deleted in the generic tabs below it. `QueryForecast` has no view of its own; call it through the API reference or an SDK.

## Verification

- Go tests: `internal/aws/catalog/forecast_baseline_test.go` (values worked out by hand), `internal/aws/catalog/forecast_import_test.go`, `internal/aws/catalog/services_ml2_test.go` and `internal/aws/forecast_s3_test.go`.
- SDK: `test/e2e/catalog_fixtures/forecast.json`, run by `test/e2e/aws_catalog_fixtures.py`, creates a real IAM role and S3 object, imports them and creates a predictor and a forecast; `forecastquery.json` queries one before and after a restart. `test/e2e/forecast_import.py` drives the import workflow, paging, failure and a restart against the built binary; no CI step runs it, and it is run by hand.
- Console helpers: `tools/console/test/forecast-imports.test.mjs`.
- Formal model: `formal/ForecastDatasetImports.tla` checks refusal frames, failed imports, authorization including `iam:PassRole` and tagging, the job limit, unique names, datasets in use, dataset group composition and Region isolation. It does not cover predictors, forecasts or the baseline. It is a bounded model, not a proof of the implementation.
