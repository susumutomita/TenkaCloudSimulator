# AWS Supply Chain, the API of Amazon Connect Decisions

The simulator serves all 30 operations of the AWS Supply Chain REST JSON API (`supplychain` 2024-01-01 in the pinned botocore 1.41.6). There is no separate API for Amazon Connect Decisions. Its [documentation](https://docs.aws.amazon.com/connect-decisions/) links the AWS Supply Chain [API reference](https://docs.aws.amazon.com/aws-supply-chain/latest/APIReference/Welcome.html), and its [administrator guide](https://docs.aws.amazon.com/connect-decisions/latest/adminguide/how-does-iam-work-with-amazon-connect-decisions.html) uses the IAM prefix `scn`.

The simulator serves the data lake: it stores the setup and really checks and stores the records that arrive. **It has no insights, recommendations, plans, forecasts or states of a decision.** They belong to the web application, and none of the 30 official operations reads or changes one.

| Data | Operations | Local behavior |
| --- | --- | --- |
| Instances | CreateInstance, GetInstance, ListInstances, UpdateInstance, DeleteInstance | `CreateInstance` answers `Initializing`, every later read `Active`. `DeleteInstance` answers `Deleting` and removes the instance with everything in it. |
| Namespaces | CreateDataLakeNamespace, GetDataLakeNamespace, ListDataLakeNamespaces, UpdateDataLakeNamespace, DeleteDataLakeNamespace | Every instance has `asc` and `default`. The official list leaves them out. |
| Datasets | CreateDataLakeDataset, GetDataLakeDataset, ListDataLakeDatasets, UpdateDataLakeDataset, DeleteDataLakeDataset | A dataset of `asc` takes its schema from one of the 44 official data entities. Every other dataset needs a `schema`. |
| Events | SendDataIntegrationEvent, GetDataIntegrationEvent, ListDataIntegrationEvents | The records of an event are checked and stored before the answer, all of them or none. |
| Flows | CreateDataIntegrationFlow, GetDataIntegrationFlow, ListDataIntegrationFlows, UpdateDataIntegrationFlow, DeleteDataIntegrationFlow, GetDataIntegrationFlowExecution, ListDataIntegrationFlowExecutions | CSV and JSON files from the local Amazon S3 into a dataset, from a dataset into another one, and from a dataset to Amazon S3. |
| Bill of materials | CreateBillOfMaterialsImportJob, GetBillOfMaterialsImportJob | Reads one CSV file into the dataset `product_bom` of `asc`. |
| Tags | TagResource, UntagResource, ListTagsForResource | Instances, namespaces, datasets and flows. |

## Load a file and read it back

No official operation reads records, so a flow to Amazon S3 shows them.

1. Create an instance, a namespace and a dataset with a schema.
2. Create a flow with an `s3Source` and a `datasetTarget`, and a flow with a `datasetSource` and an `s3Target`.
3. Put a CSV file under `s3://bucket/prefix/`. Its first line names fields of the schema.
4. Read `ListDataIntegrationFlowExecutions`. After about one second it has a run, `SUCCEEDED` or `FAILED` with the reason in `message`.
5. Get `<prefix>/<flow name>.csv` from the bucket of the second flow. It runs right after the first one.

## Records

- Fields that the schema does not have, missing required fields and values of another type are refused. The message names the record and the field.
- `INT` is a 32-bit and `LONG` a 64-bit integer. `DOUBLE` is a finite number. Numbers may be sent as text. `TIMESTAMP` is ISO 8601, UTC without an offset, or epoch milliseconds of 12 or 13 digits (1973 to 2286). A shorter number, such as `20200710` or a time in seconds, is refused, because it would silently become a day in January 1970. A `STRING` must be a JSON string.
- `APPEND` ignores primary keys. `UPSERT` and `DELETE` need them and act on the records of the same partition. Of equal keys in one event the last record wins. `DELETE` reads only the primary key and partition fields.
- In `asc` every primary key field needs a value. The guide marks `tpartner_id`, `order_id`, `order_line_id` and `package_id` of `shipment_lot` as not required, and says in a note that they need one.
- A partition may name a field once with each transform.
- For `scn.data.dataset`, wrong data ends in the status `FAILED` of the event. The other 15 event types write to their `asc` dataset, which must exist, and replace records with the same primary key. The API reports no status for them, so the simulator refuses wrong data with `ValidationException`.
- A `clientToken` of an event is active for eight hours, as documented.
- An `asc` dataset also has the field `connection_id`, which clients cannot supply and which always holds `simulator`. The [CreateDataLakeDataset example](https://docs.aws.amazon.com/AWSJavaScriptSDK/v3/latest/client/supplychain/command/CreateDataLakeDatasetCommand/) of the SDK for JavaScript shows it together with `db_creation_dttm` and `db_updation_dttm`, which the simulator leaves out.

The schemas are in `internal/aws/catalog/supplychain_entities.txt`. They come from the pages of the [data entities](https://docs.aws.amazon.com/connect-decisions/legacy/userguide/data-model-asc.html). Two corrections are choices of the simulator: `min_sl` of `inv_policy` has no type there and is `DOUBLE` here, and the fields `tax 1` to `tax 3` of `customer_cost`, which cannot be names, are `tax_1` to `tax_3`.

## Flows

- A flow has one source and the transformation `NONE`. `SQL` is refused, because the simulator runs no SparkSQL. So are `PARQUET`, several sources, options on a dataset source, and a flow from Amazon S3 to Amazon S3.
- Every put under the prefix after the creation of the flow starts one run. A folder marker does not. The simulator looks for new objects about once a second, and a run reads the object as it is then. In a bucket without versioning, an object that is replaced or deleted before that look starts no run of its own: several quick puts of one key start one run, with the last content. A flow from a dataset runs within about one second after the dataset changed: once for all changes since its last run, and after the flows that write its source. One change therefore runs a flow once, however many ways lead to it.
- With `INCREMENTAL` the dataset holds the records of all files now under the prefix, beside records from elsewhere. A deleted file leaves with the next run. With `REPLACE` the dataset holds only the records of the new file. The simulator uses `INCREMENTAL` when `loadType` is absent. As documented, `loadType` only matters for files: a flow from a dataset always replaces the records that it loaded before.
- A flow on a bucket that does not exist in the Region is refused with `ValidationException`. It would look successful and never run. What AWS answers is not documented.
- A dataset can be deleted while a flow names it. The next run then fails.
- `dedupeRecords` keeps one record per primary key: the one that `fieldPriority` prefers, else the last. AWS keeps a random one in the second case. Without `dedupeRecords`, equal keys fail a run into `asc`, and a `dedupeStrategy` is stored without effect. It compares the records of one run: a record that an event or another flow put into a different partition stays beside one with the same primary key, which AWS documents differently.
- A flow to Amazon S3 rewrites one object with the whole dataset, `<prefix>/<flow name>.csv` or `.json` with one JSON object per line, or `[]` for a dataset without records. A CSV file cannot tell an empty text from no value, so a run that would write one fails and asks for JSON. The name and the single object are choices of the simulator.
- A run changes everything or nothing. Position, records and execution are one transaction, so a restart neither skips a file nor reads it twice.
- Files are read and checked before that transaction starts, so a large file does not hold up other services. When the flow or its target dataset changed meanwhile, the run starts over.
- A flow whose target leads back to its source through any flows of the Region is refused. It would run without end.

## Permissions

Operations use `scn:<Operation>` on the resource that the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/scn/scn.json) names, whether or not it exists. Creating and listing in an instance is authorized on the instance, and so is every event operation.

AWS lets the service into a bucket through a bucket policy. The simulator has no bucket policies, so it uses the IAM policy of the caller:

| Request | Also needs |
| --- | --- |
| Create or update a flow from Amazon S3 | `s3:ListBucket` on the bucket |
| Create or update a flow to Amazon S3 | `s3:PutObject` on the target object |
| Create a bill-of-materials import | `s3:GetObject` on the file |
| Each run of a flow | the current policy of whoever last wrote the flow: the above, and `s3:GetObject` on every file |

A run that may not read a file fails with the refused action in its message. When the author may no longer list the bucket, the flow stops, because an execution would name objects that they may not see. It goes on when the right returns.

A flow remembers the ID of the IAM role that wrote it. When that role is deleted, even if another one is created under the same name, the flow stops until somebody updates it. A role that a CloudFormation stack made and a principal of the control API have no such ID, only a name: a flow goes on with a new role of the same name.

## Limits

The [API reference](https://docs.aws.amazon.com/aws-supply-chain/latest/APIReference/Welcome.html) and the guides that were read give no quotas. These are choices of the simulator, and exceeding them answers `ServiceQuotaExceededException` or fails the run.

| What | Limit |
| --- | --- |
| Instances per Region | 5 |
| Namespaces per instance | 20 beside `asc` and `default` |
| Datasets per namespace | 50 |
| Flows per instance | 20 |
| Executions per flow | the last 100; when the 32 MiB catalog of the simulator is full, a new one replaces the oldest |
| Events per instance | 1,000; the oldest makes room once its client token is no longer active |
| Bill-of-materials imports per instance | 100, in the same way |
| Records | 10,000 per dataset; 100,000 and 64 MiB in all |
| One run or import | 1,000 files and 8 MiB read, 10,000 records and 8 MiB stored; one import is read at a time; 500 values in a line of CSV, the most fields that the API allows a dataset |
| One request | 256 KiB; the API documents 1 MiB of event data |

## What the simulator does not do

- There is no web application and no user or administrator of an instance. `webAppDnsDomain` and `kmsKeyArn` are stored and have no effect.
- Names of instances may repeat.
- An instance is never `CreateFailed`, `DeleteFailed` or `Deleted`, and an event, a run or an import is never seen `IN_PROGRESS`.
- No diagnostic files are written for a failed run, and `outputMetadata` is never reported.
- Connectors for SAP or EDI, automatic mapping of columns and data quality reports are not part of this API.

Records are stored in the local SQLite database. Use synthetic data.

## Console and checks

Open **AWS service catalog** and select **AWS Supply Chain**. The tabs list instances, namespaces, datasets, flows, executions and events. The dataset tab also offers the namespaces `asc` and `default`.

- `go test -run SupplyChain ./internal/aws ./internal/aws/catalog`
- `test/e2e/catalog_fixtures/supplychain.json` calls every operation through boto3, with a restart and a second team. `make e2e` runs it.
- `test/e2e/supplychain_workflow.py` loads files and events as a learner with a narrow policy, revokes it, restarts, and uses the console and the API reference. The `service-scripts` job runs it, and only when a person starts the workflow by hand.
- `formal/SupplyChainLake.tla` is a small model of records, events, runs and deletion. It is not a proof of the Go code.
- Nothing was compared with a real AWS account.

Sources, read on 2026-12-25: the pages linked above, the pinned model, and the user guide pages on [data sources](https://docs.aws.amazon.com/connect-decisions/legacy/userguide/adding_new_flows.html) and [subsequent files](https://docs.aws.amazon.com/connect-decisions/legacy/userguide/incremental_file_upload.html).
