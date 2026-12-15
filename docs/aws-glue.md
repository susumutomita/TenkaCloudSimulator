# AWS Glue

Each team runs its own process, SQLite database and token authority, and Glue state is kept per Region. Databases, tables, job definitions, crawler definitions and tags are stored metadata (see the service table in [the catalog list](aws-catalog-services.md)). This page records the one operation chain that runs something: **StartJobRun, GetJobRun and GetJobRuns for a visual S3 CSV job**. The issue's wider goal (script jobs, crawlers, triggers) is not met; those operations return HTTP 501 `UnknownOperationException`.

Sources read for these decisions: the pinned botocore 1.41.6 Glue model (shapes, enums, documentation strings and modeled errors), the [Glue endpoints and quotas page](https://docs.aws.amazon.com/general/latest/gr/glue.html), and the [AWS service authorization reference for Glue](https://servicereference.us-east-1.amazonaws.com/v1/glue/glue.json), which lists exactly one action per operation (`glue:StartJobRun`, `glue:GetJobRun`, `glue:GetJobRuns`), each on the `job` resource. The Glue Studio and `job-run-statuses` pages were not read, so the behaviour in the last table was not compared with Glue.

## What runs

A job is runnable when it was created with `JobMode` `VISUAL` and command `glueetl`, and its `CodeGenConfigurationNodes` hold exactly three nodes:

| Node | Accepted members |
| --- | --- |
| `S3CsvSource` | `Name`, one literal `Paths` entry `s3://bucket/key`, `Separator` (`comma`, `ctrla`, `pipe`, `semicolon`, `tab`), `QuoteChar` `quote`, `WithHeader` `true` |
| `ApplyMapping` | `Name`, `Inputs` holding the node ID of the source, `Mapping` entries with a single top-level `FromPath`, `FromType`, `ToKey`, `ToType`, or `Dropped` |
| `S3DirectTarget` | `Name`, `Inputs` holding the node ID of the mapping, `Path` `s3://bucket/prefix`, `Format` `csv` |

A node ID is the node's key in `CodeGenConfigurationNodes`, as in the Glue model, where `Inputs` is a list of one `NodeId`. `Name` is the node's label: each node needs a non-empty one, nothing refers to it, and two nodes may carry the same one. `Inputs` that hold anything else (the upstream node's `Name`, the ID of another node, an unknown ID) are refused when the run starts.

Conversions: `string` to `string`; `int` to `int`, `long` or `string`; `long` to `long` or `string`. An `int` is 32 bits and a `long` is 64 bits. Columns that are not mapped, or are `Dropped`, are not written (a `ToKey` on a `Dropped` entry is ignored). Every other member, node kind, compression, format, nested path, `double` or `boolean` conversion is refused when the run starts with HTTP 400 `InvalidInputException`; nothing is read or written. A job that has `Connections`, `SecurityConfiguration`, `NonOverridableArguments` or `NotificationProperty` is refused too, because the run would ignore them. `DefaultArguments` and the worker settings of the job are stored but not interpreted.

The run finishes inside the `StartJobRun` request. It reads the source object (at most 1 MiB, at most 10000 data rows, UTF-8, same Region), applies the mapping, and writes `s3://bucket/prefix/run-<JobRunId>-part-r-00000` with a header row. The object name is a simulator choice and is 84 bytes long. The whole output key, the prefix and the object name together, must be a key the S3 API serves, printable UTF-8 of at most 1024 bytes; a longer key or a prefix with a control character fails the run, so the run never stores an object that could not be read or deleted afterwards. If any step fails, the run is recorded `FAILED` with an `ErrorMessage` and no object is written.

## IAM and S3 access

The caller needs `glue:StartJobRun`, `glue:GetJobRun` or `glue:GetJobRuns` on `arn:aws:glue:<region>:000000000000:job/<name>`; authorization comes before any lookup, so a denied caller learns nothing about the job or its runs. `CreateJob` and `UpdateJob` (when it sets `Role`) also need `iam:PassRole` on the job's role, as the Glue developer guide requires of Glue users; it is checked before anything is stored, and an explicit Deny wins. `StartJobRun` does not check `iam:PassRole` again, so a job stored by the previous release, before that check existed, can still be started with its stored role by a caller that holds only `glue:StartJobRun`. S3 is reached with the job's `Role`, as AWS does: the role must exist in the simulator account, trust `glue.amazonaws.com`, and the role's policies must allow `s3:GetObject` on the source object and `s3:PutObject` on the output key. The caller's own S3 permissions are not checked, which is also the case in AWS. Bucket policies, KMS and VPC endpoints are not evaluated, and the bucket must be in the job's Region. A missing role, an untrusted role, a missing object or denied access fails the run (HTTP 200 with `FAILED`), not the call. So does a write the object store refuses, such as one over the team's storage limit; `ErrorMessage` then carries the store's message. A fault of the storage itself (a database write that fails, damaged saved bucket state) is not an outcome of the run: `StartJobRun` answers HTTP 500 `InternalServiceException` and records no run.

## Run records

| Behaviour | Local rule |
| --- | --- |
| Run ID | `jr_` plus 64 hexadecimal digits |
| States | Only `SUCCEEDED` and `FAILED`; `ExecutionTime` is 0 and `StartedOn`, `LastModifiedOn` and `CompletedOn` are equal. `STARTING`, `RUNNING`, `STOPPING`, `STOPPED`, `TIMEOUT`, `ERROR`, `WAITING` and `EXPIRED` never occur, so `BatchStopJobRun` is not bound (501) |
| Accepted `StartJobRun` members | `JobName`, `Timeout` (1 to 10080 minutes), `WorkerType`, `NumberOfWorkers`, `ExecutionClass`, `JobRunQueuingEnabled` `false` |
| Settings reported on the run | The request's value, else the job's, for `Timeout` (2880 minutes when neither is set, the documented default), `ExecutionClass` (`STANDARD` by default), `WorkerType`, `NumberOfWorkers`, `GlueVersion` and `JobRunQueuingEnabled`; `MaxCapacity` and `AllocatedCapacity` come from the job only when the request names no worker setting. They are recorded only: no capacity is allocated, nothing is queued, the run cannot time out, `MaxRetries` is stored but a failed run is not retried, and `Attempt` is 0 |
| Refused members | `Arguments`, `JobRunId`, `SecurityConfiguration`, `MaxCapacity`, `AllocatedCapacity`, `NotificationProperty`, `ExecutionRoleSessionPolicy`, `JobRunQueuingEnabled` `true` |
| Retention | Runs older than 365 days (the documented history period) are not returned. The cutoff is evaluated on every read against the engine clock; the next `StartJobRun` of that job deletes them. There is no background task |
| History cap | 1000 runs per job, then `ResourceNumberLimitExceededException`. A simulator choice, not a Glue quota. The quotas page lists concurrent runs (2,000 per account, 4,000 per job), which cannot be reached because runs never overlap |
| Listing | `GetJobRuns` is newest first, 200 per page by default (a simulator choice) with `MaxResults` 1 to 200 and a `NextToken` bound to the job incarnation and Region; a token from another job, Region or a re-created job is refused with `InvalidInputException` |
| Delete | `DeleteJob` deletes the job's runs in the same transaction; a job created again under the same name starts without history. Output objects stay in S3 |
| Isolation | The same job name in two Regions is two jobs with separate runs |
| Restart | Runs are stored in SQLite and survive a restart |

Jobs stored before runs existed have no `JobMode` unless it was supplied, and are refused at `StartJobRun`; start-up reads no job and writes no row. CSV details that differ from or were not compared with real Glue: a bare quote inside an unquoted field is malformed and fails the run, a UTF-8 byte order mark stays in the first header name (so that column is missing), and a value with a leading or trailing space such as ` 5` is not an `int`. CSV quoting and number formatting follow Go `encoding/csv` and decimal integers, a value that fails to parse as `int` or `long` fails the run, and Glue's own choice of a null or a choice type was not checked. Documentation for Glue version end of support was not checked, and `GlueVersion` is not validated by the run.

## Entry points and checks

Open **AWS service catalog**, select **AWS Glue**, then choose a job in **Visual job runs**: **Start job run** calls the same `StartJobRun` the SDK and Scalar use, and the table lists `GetJobRuns` pages. `test/e2e/glue_job_run.py` drives the built binary with boto3 (S3, IAM and Glue, including a role without access and a restart); it is run by hand and is not part of CI. The catalog fixture `test/e2e/catalog_fixtures/glue.json` is run by `aws_catalog_fixtures.py`. The finite model `formal/GlueVisualJobRun.tla` checks the `iam:PassRole` gate on `CreateJob`, that a denied start looks nothing up and reads nothing, the refusal, failure and success frames, job incarnation and the history cap (Region scoping and the 365-day retention are covered by the Go tests only); it is bounded model checking, not a proof of the implementation.
