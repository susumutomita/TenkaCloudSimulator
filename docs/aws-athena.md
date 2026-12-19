# Amazon Athena

The simulator serves 18 of the 70 operations of the Amazon Athena JSON 1.1 API (target prefix `AmazonAthena`, signing name `athena`): workgroups, data catalogs and tags as stored configuration, and query executions that really run. `StartQueryExecution`, `GetQueryExecution`, `StopQueryExecution`, `GetQueryResults` and `ListQueryExecutions` run `SELECT` statements against one built-in table, `SimulatorLocal.demo.sales`, which the embedded SQLite evaluates. No Athena engine, AWS Glue, Amazon S3, AWS Lambda, AWS KMS or network is involved, and nothing runs in the background.

## Sources read

* The official service model of the pinned botocore 1.41.6 (`athena/2017-05-18`): operations, members, constraints, errors and documentation strings.
* The AWS service authorization reference for Athena, `https://servicereference.us-east-1.amazonaws.com/v1/athena/athena.json`.
* API reference pages [StartQueryExecution](https://docs.aws.amazon.com/athena/latest/APIReference/API_StartQueryExecution.html), [GetQueryExecution](https://docs.aws.amazon.com/athena/latest/APIReference/API_GetQueryExecution.html), [StopQueryExecution](https://docs.aws.amazon.com/athena/latest/APIReference/API_StopQueryExecution.html), [GetQueryResults](https://docs.aws.amazon.com/athena/latest/APIReference/API_GetQueryResults.html), [ListQueryExecutions](https://docs.aws.amazon.com/athena/latest/APIReference/API_ListQueryExecutions.html) and [Common Error Types](https://docs.aws.amazon.com/athena/latest/APIReference/CommonErrors.html).
* User guide pages [Managed query results](https://docs.aws.amazon.com/athena/latest/ug/managed-results.html), [Athena error catalog](https://docs.aws.amazon.com/athena/latest/ug/error-reference.html) and [Start query execution](https://docs.aws.amazon.com/athena/latest/ug/start-query-execution.html) (a code sample).
* AWS General Reference, [Amazon Athena endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/athena.html).

Nothing was checked against a real AWS account. Every rule below that these sources do not state is marked as a simulator choice or as unverified.

## Operations

| Area | Operations | Behaviour |
| --- | --- | --- |
| Workgroups | CreateWorkGroup, GetWorkGroup, ListWorkGroups, UpdateWorkGroup, DeleteWorkGroup | Stored configuration |
| Data catalogs | CreateDataCatalog, GetDataCatalog, ListDataCatalogs, UpdateDataCatalog, DeleteDataCatalog | Stored configuration; `FEDERATED` is refused |
| Tags | TagResource, UntagResource, ListTagsForResource | Workgroups and data catalogs |
| Query executions | StartQueryExecution, GetQueryExecution, StopQueryExecution, GetQueryResults, ListQueryExecutions | Run against the built-in table |

Each of the other 52 operations of the pinned model answers HTTP 501 `UnknownOperationException`: BatchGetQueryExecution, GetQueryRuntimeStatistics, named queries, prepared statements, GetDatabase, ListDatabases, GetTableMetadata, ListTableMetadata, ListEngineVersions, calculations, sessions, notebooks, capacity reservations and the rest. A name the pinned model does not have answers HTTP 400 `UnknownOperationException`.

## The built-in table

`SimulatorLocal.demo.sales` is sample data bundled with the simulator binary. It is not a data catalog resource: `ListDataCatalogs` and `GetDataCatalog` do not return `SimulatorLocal`, it has no ARN, and it cannot be changed.

| Column | Type |
| --- | --- |
| order_id | integer |
| product | varchar |
| region | varchar |
| quantity | integer |

| order_id | product | region | quantity |
| --- | --- | --- | --- |
| 1 | keyboard | tokyo | 3 |
| 2 | mouse | osaka | 10 |
| 3 | monitor | tokyo | 2 |
| 4 | keyboard | nagoya | 1 |
| 5 | laptop | osaka | 4 |
| 6 | mouse | tokyo | 7 |
| 7 | monitor | fukuoka | 5 |
| 8 | laptop | tokyo | 1 |
| 9 | keyboard | osaka | 6 |
| 10 | mouse | nagoya | 12 |
| 11 | laptop | fukuoka | 2 |
| 12 | monitor | osaka | 8 |

## Supported SQL

```
SELECT * | column [, column ...]
FROM [[SimulatorLocal.]demo.]sales
[WHERE condition]
[ORDER BY column [ASC | DESC] [, ...]]
[LIMIT count] [;]
```

* A condition compares a column with a literal of the column's type using `=`, `<>`, `!=`, `<`, `<=`, `>` or `>=`. Conditions are joined by `AND` and `OR` (`AND` binds tighter) and grouped by parentheses nested up to 32 deep. A `WHERE` clause holds at most 100 conditions, and the select list and `ORDER BY` at most 100 columns each. These three are simulator limits that keep every accepted statement well below the expression depth the embedded SQLite can evaluate (AWS documents no such limits).
* Literals are single-quoted strings (`''` for a quote) and integers from -9223372036854775808 to 9223372036854775807. Strings compare by code point and are case-sensitive.
* Keywords and names are case-insensitive; names may be double-quoted.
* An unqualified or partly qualified table name is completed from `QueryExecutionContext`. Without it Athena's defaults `AwsDataCatalog` and `default` apply, which the simulator does not query, so either qualify the table or send `QueryExecutionContext` `{"Catalog": "SimulatorLocal", "Database": "demo"}`.
* Rows without `ORDER BY`, and rows that tie, come back in the order of the table above (a simulator choice).
* A statement may be at most 16,384 bytes (a simulator limit; the model allows 262,144).
* A number must not run straight into a name: `5and` is refused.

Everything else is refused by `StartQueryExecution` with HTTP 400 `InvalidRequestException` and stores nothing: other statements, expressions, functions, aliases, joins, `DISTINCT`, `GROUP BY`, `IN`, `LIKE`, `BETWEEN`, `NOT`, `IS NULL`, comments, several statements, `?` parameters, a column the table does not have, a literal of the wrong type, a statement beyond the limits above, and any catalog other than `SimulatorLocal` or database other than `demo`. `QueryExecutionContext.Catalog` follows the model's pattern for catalog names: control characters other than tab, U+FFFE and U+FFFF are refused with `InvalidRequestException` (the simulator checks this itself because Go's regular expressions cannot compile the pattern). How AWS answers each of these was not verified.

One failure is modelled. A supported statement that names another table of `SimulatorLocal.demo` is accepted, and the execution ends `FAILED` with `StateChangeReason` `TABLE_NOT_FOUND: line L:C: Table 'simulatorlocal.demo.<name>' does not exist` and `AthenaError` category 2 (USER) and type 1110 ("Provided table or view does not exist" in the Athena error catalog). The reason text is the simulator's own wording and was not compared with AWS.

## Workgroup requirements

A query runs only in a workgroup that exists in the request's Region, is `ENABLED`, and was created with `Configuration.ManagedQueryResultsConfiguration.Enabled` true and no `EncryptionConfiguration`. An omitted `WorkGroup` means `primary`. The simulator does not pre-create `primary`; create a workgroup of that name to use the default.

| Workgroup or request | Answer of StartQueryExecution |
| --- | --- |
| Workgroup does not exist | `InvalidRequestException` |
| Workgroup is `DISABLED` | `InvalidRequestException` |
| No managed results and no `ResultConfiguration.OutputLocation` | `InvalidRequestException`, "No output location provided" (the model documents that Athena issues this error) |
| An S3 `OutputLocation` | `InvalidRequestException`: the simulator writes no query results to S3 |
| Managed results with a KMS key | `InvalidRequestException`: the key would not be used |
| `BytesScannedCutoffPerQuery`, `EngineVersion`, `ExecutionRole`, `PublishCloudWatchMetricsEnabled` true, `RequesterPaysEnabled` true and every other setting that changes a query | `InvalidRequestException` naming the setting |
| Request member `ResultConfiguration` (non-empty), `ExecutionParameters`, `EngineConfiguration`, or `ResultReuseByAgeConfiguration.Enabled` true | `InvalidRequestException` |

`EnforceWorkGroupConfiguration`, `PublishCloudWatchMetricsEnabled` false and `RequesterPaysEnabled` false are accepted because nothing depends on them. Result reuse is refused because the page Managed query results says the feature does not support it; the exact answer of AWS is unverified. `CreateWorkGroup` refuses `ResultConfiguration.OutputLocation` beside enabled managed results, the rule the model documents. `UpdateWorkGroup` changes only `Description` and `State`, so managed results are chosen when the workgroup is created.

## Lifecycle

| State | When |
| --- | --- |
| QUEUED | From submission for 1 second |
| RUNNING | For the next 1 second |
| SUCCEEDED or FAILED | From 2 seconds after submission |
| CANCELLED | After `StopQueryExecution` on a QUEUED or RUNNING execution |

The two durations are simulator choices. The outcome and the result rows are computed by a separate in-memory SQLite database just before the `StartQueryExecution` write transaction and stored by it, so the evaluation never holds the simulator's store; the state is then derived from the stored submission time, the stored cancellation time and the clock on every read. No goroutine or timer exists, and a restart changes nothing. `StopQueryExecution` on a QUEUED or RUNNING execution records the cancellation time and deletes the stored result. On a finished execution it changes nothing and returns success; the model marks the operation idempotent, and the answer of AWS for a finished query was not verified. The transition from RUNNING back to QUEUED that the model describes for transient errors never happens.

`GetQueryExecution` returns `QueryExecutionId`, `Query`, `StatementType` `DML`, `WorkGroup`, `ManagedQueryResultsConfiguration`, the `QueryExecutionContext` and `ResultReuseConfiguration` of the request, and `Status` with `State`, `SubmissionDateTime`, `CompletionDateTime`, and for a failure `StateChangeReason` and `AthenaError`. `Statistics`, `EngineVersion`, `SubstatementType` and `ResultConfiguration` are not returned.

## Results

`GetQueryResults` answers only for a `SUCCEEDED` execution; otherwise it returns `InvalidRequestException`. The first row of the first page holds the column names, which is how Athena answers a `SELECT` although the pages listed above do not state it, and it counts toward `MaxResults`. Every value is a `VarCharValue`. `ColumnInfo` carries `Name`, `Label`, `Type` (`integer` or `varchar`) and `Nullable` `UNKNOWN`, the value the model documents as constant. `UpdateCount` is 0. Without `MaxResults` a page holds up to 1,000 rows, the maximum page size, as the code sample of Start query execution says. `QueryResultType` `DATA_MANIFEST` is refused because only CTAS, UNLOAD and INSERT produce a manifest.

Results are available for 24 hours after completion, the lifetime the page Managed query results states. After that `GetQueryResults` returns `InvalidRequestException` (the error AWS uses is unverified) while `GetQueryExecution` still reports `SUCCEEDED`.

## History, quotas and limits

| Rule | Value | Source |
| --- | --- | --- |
| Query history | 45 days after submission | `ListQueryExecutions` documentation |
| Active DML queries per Region | 200 in us-east-1; 150 in us-west-2, ap-northeast-1 and eu-west-1, the four Regions the simulator serves | Amazon Athena endpoints and quotas |
| Workgroups per Region | 1,000 | Amazon Athena endpoints and quotas |
| Executions kept per Region | 1,000 | Simulator limit |
| Statement length | 16,384 bytes | Simulator limit |
| Conditions in `WHERE` | 100 | Simulator limit |
| Columns in the select list, columns in `ORDER BY` | 100 each | Simulator limit |
| Parenthesis nesting in `WHERE` | 32 | Simulator limit |
| ListQueryExecutions page | 50 by default and for `MaxResults` 0, newest first | Simulator choice (the model allows 0 to 50) |
| Data catalogs per Region | 50 | Simulator limit |

An execution older than 45 days is unknown to every operation and is deleted by the next `StartQueryExecution` in its Region, as is a result older than 24 hours. A QUEUED or RUNNING execution counts as an active DML query. Beyond the active quota or the 1,000 kept executions `StartQueryExecution` answers HTTP 400 `TooManyRequestsException` and stores nothing; `DeleteWorkGroup` with `RecursiveDeleteOption` frees kept executions. The API rate quotas of the same table (calls per second) are not enforced. The DML query timeout of 30 minutes cannot be reached.

`ClientRequestToken` returns the original `QueryExecutionId` when every other member is identical, for as long as that execution is in the history; the retention AWS applies is not documented. The same token with different members answers `InvalidRequestException`; the message does not name the original execution, but it does tell the caller that the token is already in use in the Region, even when that execution ran in a workgroup the caller may not read. Tokens are scoped to the Region.

`DeleteWorkGroup` refuses a workgroup that has executions in its history with `InvalidRequestException` unless `RecursiveDeleteOption` is true, and then deletes them with the workgroup. A workgroup named `primary` is an ordinary workgroup here and can be deleted, which AWS does not allow for its built-in one.

## Errors

| Error | HTTP | When |
| --- | --- | --- |
| InvalidRequestException | 400 | Invalid or unsupported input, a missing or unusable workgroup, an unknown `QueryExecutionId`, results that are not available, an invalid `NextToken`, a reused token with other parameters |
| TooManyRequestsException | 400 | `StartQueryExecution` beyond the active query quota or the kept-execution limit; the `Reason` member is not set |
| AccessDeniedException | 403 | The local IAM policy does not allow the action (Common Error Types) |
| InternalServerException | 500 | A storage failure, a damaged stored row, or a failure of the embedded SQLite while it evaluates an accepted statement; nothing is changed and later requests are answered |
| UnknownOperationException | 501 | An official operation the simulator does not implement |

## Authorization

Each of the five operations is authorized as `athena:<Operation>` on `arn:aws:athena:<region>:<account>:workgroup/<name>`, the only resource type and action the service authorization reference lists for them; it lists no dependent action. `GetQueryExecution`, `StopQueryExecution` and `GetQueryResults` are authorized on the workgroup the execution ran in. Unknown IDs and executions in denied workgroups return the same error. The simulator checks `workgroup/*` to select that error (400 if allowed, 403 otherwise). This check never grants access to an execution. The model notes that querying an external catalog needs `athena:GetDataCatalog`; the built-in table is not in a registered data catalog, so that action is not checked. Condition keys are not evaluated. Apart from the reused `ClientRequestToken` described above, nothing about stored state is disclosed before the caller is authorized, and a denied or refused call changes nothing.

## Dependencies

| Service | Use | Status |
| --- | --- | --- |
| Amazon S3 (query results, source data) | Not used; S3 output locations are refused | Not connected |
| AWS Glue Data Catalog, Lambda connectors | Not used; only the built-in table is queryable | Not connected |
| AWS KMS (result encryption) | Not used; an encrypted managed-results workgroup is refused | Not connected |
| CloudWatch metrics, CloudFormation | No metrics are published; no `AWS::Athena::*` resource type is added | Not connected |

## Console, API reference and tests

The catalog console shows a Query executions panel for Amazon Athena: it lists the executions of a workgroup page by page through `ListQueryExecutions`, starts a statement, opens an execution with every result page, and stops it. The served API reference lists the 18 operations from the same specification.

* `internal/aws/catalog/athena_*_test.go` cover the wire shapes, the SQL subset, refusals without side effects, limits, restart, Region isolation, IAM decisions, pagination tokens, storage faults, concurrency and workgroup rows written by the previous release.
* `tools/console/test/athena-queries.test.mjs` covers the panel's requests and state.
* `test/e2e/catalog_fixtures/athena.json` runs every bound operation with boto3 through `test/e2e/aws_catalog_fixtures.py`.
* `test/e2e/athena_queries.py` drives the workflow with boto3 against two binaries, with a limited participant and a restart. No CI step runs it; run it by hand with the pinned boto3 after building `dist/tenkacloud-simulator`.
* `formal/AthenaQueryExecutions.tla` is a finite model of admission, the active quota, result visibility, terminal states and workgroup deletion. It is not a proof of the Go code and does not cover SQL evaluation.
