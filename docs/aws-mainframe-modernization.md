# AWS Mainframe Modernization

The simulator serves AWS Mainframe Modernization (`m2`, rest-json, botocore 1.41.6) applications with their stored versions, runtime environments whose networking is checked in the native EC2 store, deployments, sequential data sets and the batch jobs of deployed applications. Issue: #231.

The jobs are really run, by an interpreter for a subset of JCL, COBOL and the usual batch utilities that is part of the simulator (`internal/aws/mainframe`). It is not the Rocket Software (Micro Focus) or AWS Transform runtime: compiled programs, CICS transactions, databases and terminals do not exist, and what the subset lacks is refused by name instead of being skipped.

## Availability

The AWS Mainframe Modernization User Guide page "AWS Mainframe Modernization availability change" states that the self-managed experience "is no longer open to new customers" and that the Managed Runtime Environment experience "has stopped accepting new customers", while existing customers continue to use the service. The API reference pages say the Managed Runtime Environment experience "will no longer be open to new customers starting on November 7, 2025". No page read for this change gives an end-of-support or shutdown date; the availability page answers "The service will continue to operate for existing customers". The simulator therefore keeps serving the operations below.

## Operations

| Operation | Behaviour |
| --- | --- |
| CreateApplication | Stores the application and version 1 with its inline definition. |
| GetApplication, ListApplications | Return stored applications with their status, environment and deployed version. |
| UpdateApplication | Stores the next version: the new definition, or a copy of the previous version's definition when only the description changes. |
| DeleteApplication | Deletes the application with its versions, history and data sets. A running application is refused. |
| ListApplicationVersions, GetApplicationVersion | Return stored versions with status `Available`; GetApplicationVersion returns `definitionContent`. |
| CreateEnvironment | Stores an environment after resolving its subnets and security groups in native EC2. |
| [UpdateEnvironment](https://docs.aws.amazon.com/m2/latest/APIReference/API_UpdateEnvironment.html) | Changes the maintenance window, instance type or desired capacity immediately, subject to the limits below. |
| GetEnvironment, ListEnvironments | Return stored environments with status `Available` and the resolved `vpcId`. |
| DeleteEnvironment | Deletes the environment. An environment with a deployed application is refused. |
| CreateDeployment, GetDeployment, ListDeployments | Deploy one version of an application to an environment. |
| DeleteApplicationFromEnvironment | Ends the deployment. The data sets of the application stay. |
| StartApplication, StopApplication | Let batch jobs start, or no longer. |
| ListBatchJobDefinitions | Lists the JCL files of the deployed version, or of the latest one before the first deployment. |
| StartBatchJob, GetBatchJobExecution, ListBatchJobExecutions, CancelBatchJobExecution | Run batch jobs. |
| CreateDataSetImportTask, GetDataSetImportTask, ListDataSetImportHistory | Import sequential data sets from the local S3. |
| CreateDataSetExportTask, GetDataSetExportTask, ListDataSetExportHistory | Export them to the local S3. |
| ListDataSets, GetDataSetDetails | Return the data sets of an application. |
| TagResource, UntagResource, ListTagsForResource | Tags of applications and environments. |

Every other operation of the pinned model answers HTTP 501 `UnknownOperationException`: ListEngineVersions, ListBatchJobRestartPoints and GetSignedBluinsightsUrl.

## Applications and versions

- The definition must be inline `content` holding exactly one JSON object (a second value or trailing text is refused). `s3Location` is refused with `ValidationException`: the simulator does not read definitions from Amazon S3.
- Every version keeps the definition and the application description it was created with. A description-only UpdateApplication copies the previous version's definition.
- UpdateApplication with a `currentApplicationVersion` other than the latest answers `ConflictException` and stores nothing; concurrent updates of the same version let one succeed and answer the others `ConflictException`.
- An application keeps at most 25 versions. This is a simulator limit (the quotas page states none) and is refused with `ValidationException`.
- ListApplicationVersions pages with `maxResults` (default 50, a simulator choice; the model documents none) and a `nextToken` that is the last returned version number; any other token is refused with `ValidationException`.
- `kmsKeyId` is refused; control characters in `description` are refused.

## Batch sources

A `microfocus` definition with `definition.batch-settings` names its batch sources as the user guide page "AWS Mainframe Modernization application definition reference" describes: `source-locations` with `source-type` `s3`, and paths that start with `${source-id}`.

- CreateApplication and UpdateApplication read the files directly in `jcl-file-location`, and the files directly in the `${source-id}` folders of `program-path`, from the local S3 of the Region. The new version keeps its own copy, so a later change in the bucket needs a new version.
- `program-path` is a folder of compiled programs on Amazon EFS in AWS. The simulator has no compiler and mounts no file system: folders without `${source-id}` are skipped, and the others hold COBOL sources (`.cbl`, `.cob`) and COPY members (`.cpy`), which are interpreted. This is a simulator choice. A binary file is refused.
- The programs are checked when the version is created, outside of every transaction and within the limits below for all programs together. A statement outside the subset refuses the request with `ValidationException`, naming the program and the line. A job translates only the programs that it calls.
- `template-version` must be `2.0`, the only value that the definition reference allows. `system-procedure-libraries` is stored and has no effect: JCL procedures are refused.
- A request whose `clientToken` is known returns the first answer without reading the sources again. An update of a version that is not the latest is refused before they are read.
- `initiators` must have at least one job class. `aliases` map a program name in the JCL to the program that runs. Other members of the definition (listeners, CICS, data sources, XA resources) are stored and not used.
- A definition without `batch-settings`, or for `bluage`, is stored and can not be deployed.

## Deployments

CreateDeployment ends at once with the status `Succeeded`. As the user guide says, one version is deployed at a time, and a running application is stopped before another version is deployed. The application then has the status `Ready`, `Running` after StartApplication, `Stopped` after StopApplication and `Created` again after DeleteApplicationFromEnvironment. An application is deployed to one environment, whose engine type must be the same. `statusReason` of a deployed application says that only batch jobs run; no listener, target group or load balancer is ever reported.

StopApplication answers `ConflictException` while batch jobs are unfinished. With `forceStop` it cancels them, which is how the simulator reads the documentation of that member.

## Batch jobs

StartBatchJob takes a `fileBatchJobIdentifier` with the name of a JCL file of the deployed version. `jobParams` give values to JCL symbols that the job does not set itself; two names that differ only in case are refused. JCL outside the subset, and a job class that no initiator has, are refused with `ValidationException` before the job is accepted. A program that the version does not have ends the job with S806. Script, S3 and restart identifiers, `folderPath` and `authSecretsManagerArn` are refused.

Jobs of all applications run one at a time in the order of submission: `Submitting`, `Running`, then the end. `startTime` is the time of the submission until the job runs, and then the time when it began.

| End | Status | returnCode |
| --- | --- | --- |
| Highest return code 0 | `Succeeded` | `0` |
| Highest return code 1 to 4 | `Succeeded With Warning` | the code |
| Highest return code above 4 | `Failed` | the code |
| Abend or JCL error | `Failed`, with the reason in `statusReason` | none |
| CancelBatchJobExecution or forceStop | `Cancelled` | none |

AWS documents the status values but not which return code gives which one; this table is a simulator choice. The data sets, the log and the status of a job are stored together at its end. A cancelled job therefore changes nothing. The simulator counts a beginning before the job runs: a job that the simulator was stopped in runs again from its first step at the next start, and when that second run does not reach its end either, the job ends as `Failed`. This is a simulator choice, so that no job can stop the simulator at every start.

SYSOUT and one line for each step go to the CloudWatch Logs group `/aws/m2/<applicationId>/BatchJobLogs`, stream `<job name>/<executionId>`; GetApplication reports the group in `logGroups`. No AWS page read for this change gives the name of the group, so it is a simulator choice.

### JCL

JOB (CLASS, COND), EXEC PGM (PARM, COND, EVEN, ONLY), DD, SET, IF/THEN/ELSE/ENDIF, symbols, in-stream data, concatenation, temporary data sets (`&&name`), DISP with NEW, OLD, SHR, MOD, KEEP, DELETE, CATLG and PASS, DCB with RECFM F or FB and LRECL, SYSOUT and DUMMY. Procedures, INCLUDE, partitioned data sets, generation data groups, references to earlier statements, DD names with a step name, RESTART and TYPRUN are refused.

A DD statement has only one of in-stream data, whose records have 80 bytes, SYSOUT and DSN; two of them are refused. SYSOUT takes `*` or a class; a writer such as INTRDR, or a form, is refused. These parameters are accepted and have no effect, because the simulator has no host that they would steer:

- JOB: accounting information, the programmer's name, MSGCLASS, MSGLEVEL, NOTIFY, REGION and TIME.
- EXEC: REGION and TIME. The limits below hold instead.
- DD: SPACE, UNIT, HOLD, OUTLIM, BLKSIZE, BUFNO, DSORG=PS and the class of SYSOUT.

Programs come from the `program-path` of the application alone. STEPLIB is a DD statement like any other, so a load library that is no data set of the application ends the job with "The data set … does not exist"; leave the statement out. JOBLIB, which stands before the first step, is refused.

The data set that a DUMMY statement names, and `DSN=NULLFILE`, are neither read nor written, kept or deleted. DISP applies to every data set of a concatenation; a concatenation can only be read, and DUMMY in one is refused. A step reads what it wrote itself, and an extension goes behind it.

### Utilities

IEFBR14, IEBGENER, SORT (SORT FIELDS with CH, BI, ZD and PD keys, SORT FIELDS=COPY, INCLUDE, OMIT, SUM FIELDS) and IDCAMS (DELETE, REPRO, SET, and IF with one of them behind THEN).

A numeric constant of SORT is a sign and at most 18 digits. RECORD is refused, and so is a statement behind END, which SORT would not read. IDCAMS reads all commands before the first one runs, so DO, ELSE and every other command that it lacks refuse the step without a change. So does a line that ends in THEN without a hyphen: z/OS takes that for an IF that does nothing. As the z/OS manual says, SET LASTCC raises MAXCC, SET MAXCC leaves LASTCC, values above 16 count as 16, and 16 ends the commands.

### COBOL

Fixed-format source with COPY; sequential files with FILE STATUS; PIC X, A, 9, S, V and edited pictures; DISPLAY, COMP and COMP-3; OCCURS, INDEXED BY, REDEFINES, 88 levels and a PARM in the LINKAGE SECTION. Statements: ACCEPT (from SYSIN, DATE or TIME), ADD, CLOSE, COMPUTE, CONTINUE, DISPLAY, DIVIDE, EVALUATE, EXIT, GO TO, GOBACK, IF, INITIALIZE, INSPECT, MOVE, MULTIPLY, OPEN, PERFORM, READ, SET, STOP RUN, STRING, SUBTRACT, UNSTRING and WRITE. CALL, SORT, SEARCH, EXEC SQL, EXEC CICS, intrinsic functions, COMP-5, exponents with decimals and indexed or relative files are refused.

The USAGE of a group applies to all its items; an item that names another one, or that is not numeric below COMP or COMP-3, is refused. So are a VALUE that does not fit into its item without a loss of digits, decimals, sign or text, a VALUE below a group that has one or redefines an item, and WITH DEBUGGING MODE: a line with D in column 7 is a comment.

Numbers and literals have at most 18 digits, and PERFORM statements nest at most 200 deep. An item without VALUE starts with spaces or zeros. EXIT PROGRAM goes on with the next statement, because a job step calls no program.

The pages of Rocket Software on these points could not be read for this change, so the following is that of IBM Enterprise COBOL 6.4, with the default options, and a simulator choice for this service:

- DISPLAY (Language Reference, and DISPSIGN(COMPAT) in the Programming Guide) shows the digits of a number without a decimal point. The sign of a negative number is part of its last digit unless SIGN IS SEPARATE. Data is ASCII here, where a negative last digit is `p` to `y` for 0 to 9 (bit 0x40): -44.00 in `PIC S9(5)V99` shows as `000440p`. Use an edited picture for people.
- Intermediate results (Programming Guide, "Fixed-point data and intermediate results") keep at most 30 digits and the decimals that the statement needs, one more with ROUNDED: `COMPUTE A = 1 / 3 * 3` gives 0.99 for `PIC 9V99`. A power whose exponent is a literal keeps all its digits when they are at most 30, so `1.5 ** 2 * 100` is 225; with an exponent in a data item, or negative, it keeps the decimals that the statement needs.
- Two results differ from IBM, which goes on with a wrong or an agreed value: an intermediate result with more than 30 digits, and 0 ** 0 without ON SIZE ERROR, end the program abnormally.

Data is ASCII and sorts in ASCII order, so digits come before letters, unlike in EBCDIC. Abends have the codes of z/OS for the same event, such as S0C7 for a number that is not one, S806 for a program that is missing, S322 for a job over its limits and S222 for a cancelled job.

## Data sets

The simulator keeps sequential (`ps`) data sets with records of one length. An import takes one S3 object for each data set: records without separators for the formats `F` and `FB`, lines of text for `LSEQ`, which are filled with spaces. An export writes the records without separators to one object; an `s3Location` that ends in `/` gets the name of the data set. Both need a deployed application without unfinished jobs, and end at once: a data set that could not be moved makes the task `Failed` with the reason in the history, and the others are moved.

VSAM, GDG and partitioned data sets, other record formats, EBCDIC (`E`), `storageType` other than `Database`, a list of data sets in Amazon S3 and `kmsKeyId` are refused. `relativePath` is accepted and has no effect. ListDataSets takes `prefix` and `nameFilter` with the documented wild cards `*` and `%`.

## Environments

`UpdateEnvironment` requires at least one setting. The simulator accepts `preferredMaintenanceWindow` even while an application is deployed. It conservatively requires an empty environment for `instanceType` or `desiredCapacity` changes. Only an existing high availability configuration can be resized. Updates accept zero through 100, subject to the quota of 12. The desired capacity is stored configuration and does not control batch concurrency. The simulator refuses `forceUpdate=true` and `applyDuringMaintenanceWindow=true`. AWS accepts engine upgrades only during scheduled maintenance, so the simulator refuses those as well.

- `engineVersion` is required by the simulator, which has no engine version catalog; AWS chooses a version when it is omitted, which the simulator cannot reproduce.
- `subnetIds` and `securityGroupIds` are required by the simulator, which does not choose a default VPC. Every subnet and security group must exist in the native EC2 store of the request's Region and lie in one VPC, which is returned as `vpcId`; duplicates are refused. Availability Zones, IPv6 addressing for `networkType` `dual`, instance types and engine versions are not checked against AWS. The user guide's advice on the number of subnets per pattern is not enforced.
- `preferredMaintenanceWindow` must have the documented format `ddd:hh24:mi-ddd:hh24:mi` and be shorter than 24 hours. When it is omitted AWS assigns a random window; the simulator assigns none.
- `highAvailabilityConfig.desiredCapacity` is between 1 and 100 (model documentation); above the documented quota of 12 instances per high availability environment it answers `ServiceQuotaExceededException` (HTTP 402).
- `kmsKeyId` and `storageConfigurations` (Amazon EFS and FSx) are refused.
- Names are unique within the account across Regions, as the model documents for CreateEnvironment `name`.
- An environment is `Available` as soon as it is created and is deleted at once; `actualCapacity`, `loadBalancerArn` and `pendingMaintenance` are never reported.
- A CreateEnvironment `clientToken` is remembered for one hour, as the model documents ("The token expires after one hour"); a CreateApplication token for 24 hours (the catalog default; its documentation gives no lifetime).

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Applications per Region | 20 | Max Applications Per AWS Account, AWS General Reference "AWS Mainframe Modernization endpoints and quotas" |
| Environments per Region | 20 | Max Environments Per AWS Account, same page |
| Instances per high availability environment | 12 | Max Instances Per High Availability Environment, same page |
| Versions per application | 25 | Simulator choice |
| Default page of the lists | 50 | Simulator choice |
| Batch sources of a version | 200 files, 512 KiB; one file 256 KiB | Simulator choice |
| Batch sources of all versions of the account | 16 MiB | Simulator choice |
| Translation of a version: sources and COPY members each time they are copied | 2 MiB, 50,000 words, 5,000,000 units of work, 10 seconds | Simulator choice |
| Work of a job | 5,000,000 units (statements, records, words, blocks of 64 bytes), 30 seconds, 100 steps | Simulator choice |
| Memory of a job | 32 MiB, counted for the data sets that it reads and writes, in-stream data, statements, translated programs, storage and SORT together | Simulator choice |
| Storage of a program, SYSOUT, one JCL statement with the values of its symbols | 1 MiB, 256 KiB (500 log lines), 16 KiB | Simulator choice |
| Times that an interrupted job begins | 2 | Simulator choice |
| Unfinished jobs, remembered jobs of an application | 10, 200 | Simulator choice |
| Deployments and tasks of each kind that an application remembers | 100 | Simulator choice |
| History of all applications of the account | 8 MiB | Simulator choice |
| `statusReason` | 1,000 characters | Simulator choice |
| Data sets of a task, of an application | 20, 100 | Simulator choice |
| Size of a data set, of all data sets of the account | 1 MiB, 32 MiB | Simulator choice |
| Log groups, streams and events that stay | 10 groups, 10 streams and 2,000 events (512 KiB) of a group | Simulator choice |

The application and environment quotas answer `ServiceQuotaExceededException` with HTTP 402.

## IAM

Actions follow the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/m2/m2.json`):

- CreateApplication checks `m2:CreateApplication` on `*`, `iam:PassRole` on `roleArn` when it is given and `m2:TagResource` on the new application when tags are given.
- CreateEnvironment checks `m2:CreateEnvironment` on `*` and `m2:TagResource` on the new environment when tags are given.
- GetApplicationVersion and ListApplicationVersions check their action on the application ARN before anything is read, so a denied caller learns nothing about whether the application exists.
- CreateApplication and UpdateApplication with batch sources also check `s3:ListBucket` on the bucket and `s3:GetObject` on each file; CreateDataSetImportTask checks `s3:GetObject` and CreateDataSetExportTask `s3:PutObject` on each object. These are the permissions of the caller, as the user guide page "AWS Mainframe Modernization API permissions: Actions, resources, and conditions reference" lists them. A running job has no access to Amazon S3.
- The user guide also lists log delivery (`logs:*LogDelivery`) and `elasticloadbalancing:*` permissions for deployments. The simulator does neither and does not check them.
- CreateDeployment checks its action on the application and on the environment. The other operations on deployments, batch jobs and data sets check theirs on the application. For DeleteApplicationFromEnvironment that is the only resource type in the service authorization reference, while the user guide names the environment too.
- Get, Update and Delete operations check their action on the resource ARN; ListApplications and ListEnvironments on `*`.
- AccessDeniedException answers HTTP 403, as the API reference lists for every operation.

Tag keys that start with `aws:` in any letter case are refused on create and on TagResource; the model's TagKey pattern uses a lookahead that the Go regular expression engine cannot compile, so the simulator applies the rule itself.

## Errors

`ValidationException` (400), `ResourceNotFoundException` (404), `ConflictException` (409), `ServiceQuotaExceededException` (402) and `AccessDeniedException` (403). DeleteApplication and DeleteEnvironment do not model `ResourceNotFoundException`, so deleting a missing application or environment answers `ValidationException`. Versions created by the earlier simulator release, which did not keep definitions, answer `ResourceNotFoundException` from GetApplicationVersion.

## Upgrade

Applications stored by the earlier catalog release keep loading. Their versions were stored without definitions: ListApplicationVersions does not list them, GetApplicationVersion answers `ResourceNotFoundException`, and UpdateApplication needs a definition until a version with content exists. That release stored no environments. A version with `batch-settings` that was stored before batch jobs were served has no copy of its sources; CreateDeployment refuses it until the application is updated with a definition.

## Wire and console

Unsigned first-party requests to `/applications` and `/environments` are not routed without `X-Simulator-Service: m2`, so the API reference marks the header required. The console lists applications and environments through the catalog pages and adds an "Application versions" panel that pages through versions and shows each version's definition. For a Micro Focus application, the same panel shows deployment and job history. The console uses the selected Region and caller for each request.

1. Select a version with batch settings, choose a Micro Focus environment and choose **Deploy version**. Deployment requires permission on the application and the environment.
2. Choose **Start application**. Select a JCL file from the deployed version and optionally enter job parameters as a JSON object with string values. Choose **Start batch job**.
3. Follow **Batch job executions** for status and return code. A page with unfinished jobs refreshes automatically. To cancel one, choose **Cancel job** and confirm.
4. Choose **Stop application** after all jobs finish. A different version can now be deployed to the same environment. Use **Refresh status** to see changes made outside the console. Before deploying, starting or stopping the application, or submitting a job, the console checks the current status, environment and deployed version. A change between this check and the request is still possible.

Use the SDK, the AWS CLI or the API reference for data sets, removing the application from an environment and forced stops.

## Verification

- Go tests: `internal/aws/mainframe`, `internal/aws/catalog/m2_test.go`, `internal/aws/catalog/m2_batch_test.go`, `internal/aws/catalog/services_migration_test.go`, `internal/aws/m2_references_test.go`. `FuzzCompileAndRun` looks for programs and jobs that hang or break the interpreter.
- SDK fixture: `test/e2e/catalog_fixtures/m2.json`, run by `test/e2e/aws_catalog_fixtures.py`.
- `test/e2e/m2_environments.py` drives two teams, native EC2 networking, environments, versions, Region isolation, identity allow and deny, refused deployments, a restart and cleanup with boto3. `test/e2e/m2_batch.py` deploys an application and runs, cancels and interrupts its batch jobs. Both run by hand with `SIMULATOR_BINARY` set, and in the CI job that is started by hand (`test/e2e/service_scripts.py`), not for a pull request.
- Console unit tests: `tools/console/test/m2-versions.test.mjs` and `tools/console/test/m2-batch.test.mjs`.
- Finite model: `formal/M2ApplicationVersions.tla`. Bounded model checking is not a proof of the implementation.
