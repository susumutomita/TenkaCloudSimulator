# Amazon MWAA (Managed Workflows for Apache Airflow)

The simulator keeps Amazon MWAA environments in the team's SQLite database, reads the Python DAG files of an environment from Amazon S3 and runs them. **It is not Apache Airflow.** A small module of the simulator takes the place of Airflow 2.x inside the contained CPython that also runs Lambda functions, and `InvokeRestApi` answers with the shapes of the stable REST API of Airflow 2.10.3. This page records what the pinned official model (botocore 1.41.6, API version 2020-07-01), the AWS documentation and the sources of Airflow 2.10.3 fix, and what the simulator decides for itself.

## Operations

The REST JSON service signs as `airflow`; its IAM prefix is `airflow` and an environment ARN is `arn:aws:airflow:<region>:<account>:environment/<name>`. The pinned SDK prepends `api.` or `env.` to the host, so clients must set `inject_host_prefix=False` to reach the loopback endpoint.

| Operation | Status | Notes |
| --- | --- | --- |
| CreateEnvironment, GetEnvironment, ListEnvironments, UpdateEnvironment, DeleteEnvironment | Served | Rules below. A refused call changes nothing. Authorization is evaluated before the environment is looked up, so a denied caller learns nothing about it. Create, and an update with an `ExecutionRoleArn`, also need `iam:PassRole` on the execution role. The condition `iam:PassedToService` is not evaluated. |
| TagResource, UntagResource, ListTagsForResource | Served | An environment holds 1 to 50 tags (model limit). |
| [InvokeRestApi](https://docs.aws.amazon.com/mwaa/latest/API/API_InvokeRestApi.html) | Served in part | The endpoints of "The Airflow REST API" below. |
| CreateCliToken, CreateWebLoginToken, PublishMetrics | HTTP 501 `UnknownOperationException` | There is no Airflow web server or command line that could take a token. The simulator never returns a `WebserverUrl` or a token that opens nothing. |

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/airflow/airflow.json): one `airflow:<Operation>` action per served operation on the environment ARN (`ListEnvironments` on `*`). `InvokeRestApi` is evaluated on `arn:aws:airflow:<region>:<account>:role/<environment>/<Airflow role>`.

## Life of an environment

| Status | When |
| --- | --- |
| `CREATING` | Until the simulator read the DAG folder for the first time, normally within seconds. |
| `AVAILABLE` | The folder was read. `InvokeRestApi` answers and DAGs run. |
| `CREATE_FAILED` | The execution role is missing or is not trusted by both `airflow.amazonaws.com` and `airflow-env.amazonaws.com` ([execution role](https://docs.aws.amazon.com/mwaa/latest/userguide/mwaa-create-role.html)), it does not allow `s3:ListBucket` on the bucket or `s3:GetObject` on a DAG file, the bucket is not in the Region, a limit is exceeded, or the version is not 2.x. `LastUpdate.Error` says which. |
| `UNAVAILABLE` | A fault of the simulator itself stopped the work for this environment; other environments go on. The process log has the fault. An update starts the environment again. |
| `UPDATING`, then `AVAILABLE` or `UPDATE_FAILED` | An update reads the folder again with the new values. `LastUpdate.Status` is `PENDING`, `SUCCESS` or `FAILED`. A failed update restores the previous values, as [documented](https://docs.aws.amazon.com/mwaa/latest/API/API_Environment.html), and the environment stays in use. |

**The default version fails.** `CreateEnvironment` without an `AirflowVersion` gets 3.0.6, the latest version of the API reference, and Airflow 3 has another DAG interface and another REST API. Such an environment becomes `CREATE_FAILED`, and `LastUpdate.Error` asks for a new environment with the `AirflowVersion` 2.10.3.

**Environments of an earlier release.** Earlier releases of the simulator ran no DAG and did not check `iam:PassRole`. An environment that one of them stored stays `CREATING`, and `LastUpdate.Error` says so. `UpdateEnvironment` with `ExecutionRoleArn`, by a caller with `iam:PassRole` on that role, starts it. If its version is not 2.x, it becomes `CREATE_FAILED` then.

An environment that is in use compares its folder every 5 seconds ([AWS: 30 seconds](https://docs.aws.amazon.com/mwaa/latest/userguide/configuring-dag-folder.html)) and reads it again when a `.py` file changed. When the folder cannot be read later, the environment stays `AVAILABLE` with the DAGs it has, and `importErrors` shows the reason for the file name `/usr/local/airflow/dags`.

All DAG files are read in one interpreter. When the code of a file stops it, for example with an endless loop, that file has an import error and a new interpreter reads the others. After 60 seconds of reading no new one starts, and the files that are left have an import error too. While a folder is read, the worker does nothing else. What the interpreter answers is checked before it is used: a DAG with a link to an unknown task, a schedule without a length, or a date before 1970 or after 2190 is an import error of its file, and a task that forges its result fails.

## DAG files

Files of `DagS3Path` that end in `.py` are used, also in folders below it, and can import each other. As in Airflow, only files that contain the words `dag` and `airflow` are read as DAG files. `.airflowignore` is not read.

| Part | Supported |
| --- | --- |
| DAG | `DAG` as an object, with `with`, and `@dag` without function parameters; `schedule` or `schedule_interval`, `start_date`, `end_date`, `default_args`, `tags`, `params`, `description`, `doc_md`, `max_active_runs`, `is_paused_upon_creation` (paused when it is not given, the default of Airflow) |
| Operators | `PythonOperator`, `BranchPythonOperator`, `ShortCircuitOperator`, `EmptyOperator`, `@task`, `@task.branch`, `@task.short_circuit` |
| Tasks | `>>`, `<<`, `set_upstream`, `set_downstream`, `chain`, `cross_downstream`; `retries`, `retry_delay`, `execution_timeout`, `trigger_rule`. As in Airflow, an `EmptyOperator` succeeds as soon as its rule allows it. With `trigger_rule="always"` that is before a branch in front of it decides, so the tasks behind it run. |
| In a task | the context (`ti`, `dag_run`, `params`, `logical_date`, `ds`, `data_interval_start` and others), `get_current_context`, XCom values that JSON can hold, `AirflowSkipException`, `AirflowFailException` |
| AWS | as the execution role, the `boto3` subset of native Lambda functions: S3 GetObject, PutObject and DeleteObject, and SSM GetParameter and GetParameters. The code at the top of a file can use it too. |
| Dates | `datetime` and a part of `pendulum`, in UTC |

Everything else is refused when the file is read, not ignored: another module or operator (`BashOperator`, the Amazon provider, sensors, hooks), Jinja templates, `expand`, callbacks, pools, SLAs, `depends_on_past`, `catchup=True`, another time zone. The file then has an import error that says what is missing. Packages of a requirements file are not installed, and plugins, startup scripts and `AirflowConfigurationOptions` are stored and not used.

A schedule is a preset (`@hourly`, `@once` and so on), a cron expression of five fields, or a `timedelta` of a minute or more. A run covers the latest interval that ended. There is no catch-up: an absent `catchup` means `False` here, while Airflow 2 reads it as `True`, and intervals that passed while the DAG was paused or the simulator was stopped are left out.

## The Airflow REST API

| Method and path | Notes |
| --- | --- |
| `GET /dags` | `limit`, `offset`, `order_by`, `tags`, `only_active`, `paused`, `dag_id_pattern` |
| `GET /dags/{dag}`, `GET /dags/{dag}/details` | no `file_token` |
| `PATCH /dags/{dag}` | `is_paused` only |
| `GET /dags/{dag}/dagRuns` | `~` for every DAG; filters of state and times |
| `POST /dags/{dag}/dagRuns` | `dag_run_id`, `logical_date`, `conf`, `note`, the data interval. A run of a paused DAG or with a later date stays queued. The numbers of `conf` are kept as they are written. |
| `GET`, `PATCH`, `DELETE /dags/{dag}/dagRuns/{run}` | `PATCH` with `state` `failed` or `success` ends the run and stops its task; `queued` is not served |
| `GET .../taskInstances`, `.../taskInstances/{task}` | |
| `GET .../taskInstances/{task}/logs/{try}` | after the end of the try; no continuation token |
| `GET .../taskInstances/{task}/xcomEntries`, `.../xcomEntries/{key}` | |
| `GET /importErrors`, `GET /importErrors/{id}` | |

Any other path, and `~` in the paths of tasks, answers `RestApiServerException` with `RestApiStatusCode` 501, and an unknown query parameter or body property answers 400. An error of the REST API is, as in AWS, `RestApiClientException` or `RestApiServerException` with HTTP 400, and the status of Airflow is in `RestApiStatusCode`.

- **Path length.** The official model allows 64 characters. The default run ID `manual__<date>` is too long for the paths of its tasks, so give a short `dag_run_id`: `/dags/etl/dagRuns/1/taskInstances/load/xcomEntries/return_value` has 63 characters.
- **Roles.** The caller acts as the most powerful role that IAM allows for the environment. `Admin`, `Op` and `User` read and write, `Viewer` reads and `Public` does nothing, as the default roles of Airflow do with DAGs and DAG runs. The order is the simulator's choice; the documentation does not say what happens when a policy allows several.

## Running tasks

One worker serves every environment of the team and runs one task at a time, the longest waiting first. As in Airflow, no task starts while its DAG is paused or gone from the folder; the task that already runs ends. A task that starts uses the files that the folder has then: when a new version of a file no longer has a task of a run that goes on, that task fails with "not found", while Airflow marks it `removed`. The execution role and its trust are read again when a task starts, and a task whose role Amazon MWAA can no longer assume fails. Each task gets a new interpreter, which takes seconds to start (3 to 4 seconds on the development machine). The environment class, `MaxWorkers` and `Schedulers` change nothing.

| Limit of the simulator | Value |
| --- | --- |
| One try of a task, or one interpreter that reads the folder (also with its start) | 30 seconds, 128 MiB of memory |
| Reading a folder in which files stop the interpreter | no new interpreter after 60 seconds |
| DAG folder | 63 `.py` files, about 1 MiB, 256 KiB compressed |
| Environment | 50 DAGs, each with 50 tasks; the last 30 runs. The DAGs of a file that no longer loads count too: those that were read last stay. When some DAGs of a file load, its others go. |
| Team | 300 runs. The oldest ended runs of the same environment make room for a new one; when it has none, the new run is refused. |
| Retries of a task | 10 |
| Log | the last 16 KiB of a try, 128 KiB of a run |
| XCom | 16 KiB of a value as JSON; 128 KiB of a run, in which the keys count and each value counts twice: as JSON and as the text that Airflow shows |
| `conf` of a run | 16 KiB |

A task that runs when the simulator stops is recorded as a failed try at the next start, with a line in its log, and is tried again if it has retries left. Its effects outside, for example objects it wrote, stay. Deleting an environment stops its task or the reading of its folder, and deletes its DAGs, runs, logs, XComs and import errors in the same transaction.

Logs, `conf` and XComs are stored in the team's database as the DAG code prints and returns them. Do not put secrets there. `LoggingConfiguration` is stored and no CloudWatch log group is written.

## Rules fixed from the official model

| Member | Rule | Source |
| --- | --- | --- |
| Name | 1 to 80 characters, `[a-zA-Z][0-9a-zA-Z-_]*`, unique per Region | model |
| ExecutionRoleArn, SourceBucketArn, DagS3Path, NetworkConfiguration | required on create | model |
| NetworkConfiguration | `SubnetIds`: exactly 2; `SecurityGroupIds`: 1 to 5 | model |
| AirflowVersion | one of 2.7.2, 2.8.1, 2.9.2, 2.10.1, 2.10.3, 2.11.0, 3.0.6 (the current CreateEnvironment and UpdateEnvironment API reference; the pinned botocore model lists an older set, 1.10.12 to 2.10.3, so a version the pinned model knows but the reference no longer lists is refused, and later deprecations cannot be told apart); 3.0.6, the latest of this list, when omitted. The user guide lists newer versions (3.3.1, 3.2.1, 2.11.2) that this reference does not; the simulator follows the API reference and refuses them. An update may change the version only within its major version, up or down ([user guide](https://docs.aws.amazon.com/mwaa/latest/userguide/airflow-versions.html)); any listed version of the same major version is accepted | API reference, user guide |
| EnvironmentClass | one of mw1.micro, mw1.small, mw1.medium, mw1.large, mw1.xlarge, mw1.2xlarge; no documented default, so it stays absent when omitted | model documentation |
| Schedulers | at least 1; 2 to 5 on a larger-than-micro class; 1 on mw1.micro, which has one scheduler; stored default 1 on mw1.micro and 2 on another class, only when the class is given | model documentation, [environment class](https://docs.aws.amazon.com/mwaa/latest/userguide/environment-class.html) |
| MinWebservers, MaxWebservers | 2 to 5 on a larger-than-micro class; 1 on mw1.micro | model documentation, environment class |
| MinWorkers, MaxWorkers on mw1.micro | 1: the class does not auto-scale | environment class |
| MinWorkers, MaxWorkers | whole numbers of at least 1; the minimum must not exceed the maximum | model |
| WeeklyMaintenanceWindowStart, WebserverAccessMode, EndpointManagement, LogLevel | the model's patterns and enumerations | model |
| ListEnvironments | `MaxResults` 1 to 25; opaque `NextToken` | model |
| Environments per Region | 10 small, medium or large environments; the simulator counts every environment against 10 and does not enforce the separate quota of 5 mw1.xlarge or mw1.2xlarge environments | [service quotas](https://docs.aws.amazon.com/general/latest/gr/mwaa.html) |
| Workers per environment, web servers per environment | 25 and 5, the default quotas, which AWS can raise; the simulator keeps the defaults | [service quotas](https://docs.aws.amazon.com/general/latest/gr/mwaa.html) |

Create and update apply a rule to the members the request supplies. A row written by an earlier release of the simulator, which did not enforce these rules, is therefore returned as it was stored, and can be updated until it is `CREATE_FAILED`.

## What the simulator decides for itself

- `LastUpdate.Error.ErrorCode` is `INCORRECT_CONFIGURATION`, or `INTERNAL_FAILURE` for an `UNAVAILABLE` environment; the documentation does not list the codes.
- The version of the interpreted interface and of the REST API is 2.10.3 for every 2.x environment.
- An update of an environment that is `UPDATING` or `CREATE_FAILED` is refused with `ValidationException`. `NetworkConfiguration` cannot be updated (the official input carries only `SecurityGroupIds`, which would need the stored subnets to be merged). Delete removes the environment at once instead of passing through `DELETING`.
- `KmsKey` must name an enabled customer managed key of the account and Region in the native KMS service, by key ID, `key/<id>` or key ARN, in the create transaction. Aliases are refused, and a key is refused when native KMS is not connected.

## Not verified or not checked

- Nothing here was compared with a real MWAA environment. The REST answers follow the OpenAPI file and the sources of Airflow 2.10.3.
- The documentation does not state the default `EnvironmentClass`, so none is stored. `CREATING_SNAPSHOT`, `ROLLING_BACK` and the maintenance statuses are never entered.
- The documentation says a plugins or requirements path needs its object version; the simulator does not enforce it, since the SDK model marks the versions optional.
- The larger-environment quota (5 `mw1.xlarge` or `mw1.2xlarge` environments per Region) is not enforced; every environment counts against 10.
- Subnets and security groups are checked for shape only. No service-linked role, VPC endpoint service or Celery queue is created, and `KmsKey` grants are not modelled. The bucket is not checked for versioning and blocked public access, which AWS requires.

## Console and checks

Open **AWS service catalog**, select **Amazon Managed Workflows for Apache Airflow**, then choose an environment. The generic form creates, edits and deletes environments, and the **Worker capacity** panel changes `MinWorkers`, `MaxWorkers` and the replacement strategy with the same limits as the API. The panel refuses an empty value, a non-integer, a value above 25 and an inverted range before sending, and shows the error the API returns.

The **DAGs** panel below it sends every request through `InvokeRestApi`, so the permission for the Airflow role of the environment applies, and it shows a refusal as the API answers it:

- It lists the DAGs (25 on a page) with their state, schedule and next run, names the files that could not be imported (the first 25), and pauses or unpauses a DAG.
- For the selected DAG it starts a run with an ID and a `conf`, and lists the runs (10 on a page, the newest first). While a run on the page has not ended, the panel reads the list again every 5 seconds.
- For the selected run it lists the task instances (50 on a page) with their state, try and times.
- The path of `InvokeRestApi` has at most 64 characters. The panel therefore proposes a short run ID and says how many characters are left. It does not show the tasks of a run whose ID is too long, such as a scheduled run of most DAGs.
- Logs of tasks, XComs, and ending or deleting a run have no control in the panel; use `InvokeRestApi`.

Evidence: `go test ./internal/aws/catalog -run TestMWAA`, `node --test tools/console/test/mwaa-environment.test.mjs tools/console/test/mwaa-dags.test.mjs`, the fixture `test/e2e/catalog_fixtures/mwaa.json` (run by `test/e2e/aws_catalog_fixtures.py mwaa`), and the finite model `formal/MWAAEnvironmentRules.tla` with twelve mutants. `test/e2e/mwaa_environment.py` drives environments and DAG runs with the SDK against the built binary, with a participant policy, two teams, DAG files that attack the simulator, an environment of an earlier release and an interrupted process. `test/e2e/console_service_panels.py dags` uses the DAGs panel in Chromium. The finite model is not a proof of the implementation.
