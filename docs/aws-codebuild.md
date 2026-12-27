# AWS CodeBuild

The simulator stores projects and report groups. It interprets a bounded buildspec and evaluates the build against its own clock. The default mode supports `NO_SOURCE`. With service routing enabled, a project can also read a ZIP from the selected S3 backend. The default mode runs no shell command. An operator can choose one of two options that run commands. [Container builds](#optional-container-builds) run any shell command of a buildspec as the service role, and upload its artifacts. The [offline Node.js worker](#optional-nodejs-24-worker) runs bounded Node.js jobs. It can send build status to local CloudWatch Logs and does not upload a buildspec `artifacts` block. An authorized worker can explicitly send an object to local S3.

## Operations

The IAM prefix is `codebuild`. A project ARN is `arn:aws:codebuild:<region>:<account>:project/<name>`, a build ID is `<project-name>:<uuid>` and a build ARN is `arn:aws:codebuild:<region>:<account>:build/<build-id>`.

| Operation | Status | Notes |
| --- | --- | --- |
| [CreateProject](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_CreateProject.html), BatchGetProjects, ListProjects, UpdateProject, [DeleteProject](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_DeleteProject.html) | Served | Stored configuration. `BatchGetProjects` lists unknown names in `projectsNotFound`. `DeleteProject` keeps the project's builds, as documented. |
| [StartBuild](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_StartBuild.html) | Served for the fixture | Rules below. `InvalidInputException` for anything outside the fixture, `ResourceNotFoundException` for an unknown project, `AccountLimitExceededException` at a limit. |
| [BatchGetBuilds](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_BatchGetBuilds.html) | Served | 1 to 100 IDs (model). Each build once, in request order; unknown IDs in `buildsNotFound`. |
| [StopBuild](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_StopBuild.html) | Served | A running build becomes `STOPPED`; a finished build keeps its final status, as the user guide page "Stop builds in AWS CodeBuild" says. |
| [BatchDeleteBuilds](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_BatchDeleteBuilds.html) | Served | Deleted builds are reported by ARN and a running build in `buildsNotDeleted` with `statusCode` `BUILD_IN_PROGRESS`, as the user guide page "Delete builds in AWS CodeBuild" shows. |
| [ListBuilds](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_ListBuilds.html), [ListBuildsForProject](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_ListBuildsForProject.html) | Served | Pages of 100 (documented). |
| CreateReportGroup, BatchGetReportGroups, ListReportGroups, UpdateReportGroup, DeleteReportGroup | Served | Stored configuration; a report group never holds a report. |
| RetryBuild, StartBuildBatch and the other batch build operations, sandboxes and command executions, reports, test cases and code coverage, webhooks, fleets, source credentials, resource policies, shared projects, InvalidateProjectCache, UpdateProjectVisibility, ListCuratedEnvironmentImages | HTTP 501 `UnknownOperationException` | No backend exists for them. An operation name that is not in the pinned model answers HTTP 400 `Unknown operation`, like in every catalog service. |

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/codebuild/codebuild.json), exactly the actions it lists per operation: `StartBuild`, `StopBuild`, `BatchGetBuilds`, `BatchDeleteBuilds` and `ListBuildsForProject` on the **project** ARN (the reference lists the `project` resource type for them, not `build`), and `ListBuilds` and `ListProjects` on `*`. A batch operation evaluates the project of every requested build ID before it reads anything, and one denial refuses the whole call. Authorization happens before any lookup, so a denied caller cannot tell an existing project or build from a missing one. The reference lists `iam:PassRole` (condition `iam:PassedToService` `codebuild.amazonaws.com`) as a dependent action of `CreateProject`, `UpdateProject` and `StartBuild`, and `secretsmanager:DescribeSecret` as one of `CreateProject` and `UpdateProject`. `CreateProject` and `UpdateProject` check `iam:PassRole` on the `serviceRole` they name (a role name is the account's role ARN) before anything is stored; an update that names no role checks none. The condition `iam:PassedToService` is not evaluated, and the role is never assumed. `StartBuild` checks no `iam:PassRole`, because `serviceRoleOverride`, the only member that passes a role to it, is refused. `secretsmanager:DescribeSecret` is not checked: a project that names a Secrets Manager secret (a `SECRETS_MANAGER` environment variable, a `registryCredential`, or a `source.auth` of type `SECRETS_MANAGER`) is stored but cannot run a build. Condition keys (`codebuild:buildspec` and the others, `aws:RequestTag`, `aws:ResourceTag`) are not evaluated. `AccessDeniedException` is HTTP 403 and every modeled exception HTTP 400, as the API reference pages and "Common Error Types" state.

## Projects owned by AWS Emulator

A stack created by AWS Emulator CloudFormation creates its CodeBuild project
inside that emulator. To run the built-in commands on that project, start the
standalone binary with these routes. Keep the same HTTPS SDK endpoint for stack
creation, project lookup, source upload, build execution and history.

```sh
dist/tenkacloud-simulator \
  --listen 127.0.0.1:0 --state :memory: --token-file "$state/operator" \
  --aws-sdk-dir "$state/sdk" --aws-emulator-dir "$EMULATOR_DIR" \
  --aws-route '*=aws-emulator' --aws-route codebuild=tenka --aws-route codebuild.projects=aws-emulator
```

Use a fresh private `state` directory and the [temporary SDK profile](aws-service-routing.md#temporary-https-sdk-profile).
The [router](aws-service-routing.md#dispatch-rules) sends project operations
to the project owner. On each new build and project history lookup Tenka
reads [BatchGetProjects](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_BatchGetProjects.html).
The ARN and creation time identify the project generation. Recreating a
project starts a new sequence. An earlier build remains readable by ID.
Deleting history preserves the generation's counter. A Region retains up to
1,000 delegated generations. At that limit, existing projects can still build
and a new generation receives a limit error. An idempotent replay returns
the original build.

IAM must stay with the project owner. The source ZIP follows the selected
S3 route independently. Tenka checks service trust, inline
policies and the default versions of attached customer policies on the
local role. A conditional allow grants nothing. A conditional deny, incomplete
policy list, permissions boundary or unsupported policy fails closed. Project
and role lookups never use a local copy. For the built-in commands, explicitly
disable CloudWatch Logs on the project. A buildspec that requires Node.js
needs the [optional worker launcher](#optional-nodejs-24-worker) with the
same routes. Without that worker the build fails at `INSTALL`.

## Optional S3 input

Enable [service routing](aws-service-routing.md) with `--aws-route codebuild=tenka`
and keep IAM in Tenka. To use S3 in AWS Emulator, select `--aws-route s3=aws-emulator`
with the private emulator port directory. The simulator checks the project role's
trust for `codebuild.amazonaws.com` and `s3:GetObject` permission on the exact
object before reading it. Delegated reads require a signed local operator request.
The router never retries a denied or missing object against a different store.
With S3 in AWS Emulator, the simulator checks the policies of the role and then reads
as its own operator. A bucket policy that denies only the role therefore has no
effect. Neither has one that allows the role what its own policies do not, which
is enough in the same account on AWS. The S3 operations of the [Node.js worker](#optional-sdk-operations-in-a-build)
work the same way. [Container builds](#permissions) read as the role.

Set `source.type` to `S3` and `source.location` to `bucket/key.zip`. Use the
latest object and the same environment, logs and artifact limits as the default
build. There is no version selection, source override or secondary source.
An explicit `insecureSsl: false` keeps certificate verification enabled. The reader checks a ZIP of up to 16 MiB with up to 8192 members and 64 MiB of
expanded data. Each backend's own storage limit still applies. Only regular
files and directories with unambiguous relative paths are admitted.
A build reads `buildspec.yml` or an explicit YAML path in the ZIP. Inline
`source.buildspec` and `buildspecOverride` are also accepted.

In addition to the default commands, `test -f path` and `test -s path` inspect
ZIP members. An optional `|| exit N` or standalone `exit N` supports failure
statuses 1 to 255. These commands have no host filesystem access. A missing
object, invalid archive or invalid spec fails `DOWNLOAD_SOURCE`. Without a worker, a buildspec
requiring `runtime-versions` fails `INSTALL`. History retains the phase result
and the project snapshot. Idempotent retries do not fetch the source again.

### Repeat the cross-service check

Start a disposable AWS Emulator on numeric loopback and set `EMULATOR_DIR`
to its absolute port directory. From the repository root with AWS CLI v2
and Python 3 available, run the following commands.

```sh
make build
python3 -B test/e2e/codebuild_service_routes.py "$EMULATOR_DIR"
```

The test starts a new simulator, uses a temporary operator token and assigns
a single endpoint to every CLI command. It uploads a synthetic 10 MiB ZIP,
checks success, a failing command and revoked read permission, then removes
the object and bucket and stops its simulator. The supplied emulator stays up.
Repeat with `--delegated-projects` on a fresh emulator to create the project
and role through CloudFormation and check runtime rejection without a worker.

### Optional Node.js 24 worker

Use this mode only with trusted synthetic inputs, a disposable local Docker
engine and a private simulator instance. It executes build commands. The Go
binary alone has no runtime dependency and never launches a host shell.
On a Unix host, set `DOCKER_HOST` to the engine's local `unix:///...` socket.
Preload the pinned Node 24.19.0 image specified by `tools/codebuild-node/launch.py`
through your approved distribution process. The launcher never pulls images.

For additional tools, the operator can pass `--codebuild-node-image="$IMAGE_ID"`
to `launch.py` after the simulator path. Use a trusted local Linux image
with the same Node 24.19.0 runtime, shell, tar and timeout binaries. Supply
the full `sha256:` ID returned by `docker image inspect --format '{{.Id}}'`
for that image. The launcher rejects mutable tags, shortened IDs, duplicate
selectors and declared volumes. It disables health checks and uses the same
unprivileged, read-only, network-isolated profile for both workers. The
project cannot change the image or its launch options.

Set `EMULATOR_DIR` as above. Run the integration test or launch a private instance.

```sh
make build
python3 -B test/e2e/codebuild_service_routes.py "$EMULATOR_DIR" --node-worker

python3 -B tools/codebuild-node/launch.py dist/tenkacloud-simulator \
  --listen 127.0.0.1:4566 --state :memory: --token-file ./simulator-token \
  --aws-emulator-dir "$EMULATOR_DIR" --aws-route '*=aws-emulator' \
  --aws-route iam=tenka --aws-route codebuild=tenka --aws-route logs=tenka
```

Use an unprivileged `LINUX_CONTAINER` project with `aws/codebuild/standard:7.0`,
disabled logs or the local default log stream, and `NO_ARTIFACTS`. That name selects the local Node profile.
Only Node and a POSIX shell from the pinned image are guaranteed. A supported
[version 0.2 buildspec](https://docs.aws.amazon.com/codebuild/latest/userguide/build-spec-ref.html)
has precisely these phases and fields.

```yaml
version: 0.2
phases:
  install:
    runtime-versions:
      nodejs: 24
    commands:
      - node --version
  build:
    commands:
      - cd "$CODEBUILD_SRC_DIR/dist"
      - test -s bundle.js
      - node bundle.js
```

The optional `install.commands` and required `build.commands` share one
`/bin/sh -e` in the disposable guest. An install failure records its exit
status in `INSTALL` and skips `BUILD`. Up to 100 commands per phase
and 16 KiB of YAML are accepted. `PLAINTEXT` entries of `environmentVariablesOverride`
take precedence over project variables. Use only test values. Supply up to
128 variables per list and 64 KiB combined. As in the [CodeBuild environment](https://docs.aws.amazon.com/codebuild/latest/userguide/build-env-ref-env-vars.html),
the worker supplies both region variables. A project or override can repeat
`AWS_REGION` or `AWS_DEFAULT_REGION` if the value matches the build region.
`AWS_ACCOUNT_ID` accepts twelve decimal digits as [build input](https://docs.aws.amazon.com/codebuild/latest/userguide/change-project.html).
It cannot change the IAM role. Other `AWS_*` names, `CODEBUILD_*`, `LD_*` and
shell/runtime controls stay reserved. The default worker has no SDK access. Optional SDK actions are described below.

By default, build history includes the project's variables only. To identify
jobs in [BatchGetBuilds](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_BatchGetBuilds.html),
an operator can pass `--codebuild-history-env JOB_ID` when starting the
worker. Select up to 16 distinct application variable names by repeating the
flag. For admitted jobs the chosen plaintext overrides replace or extend
`build.environment.environmentVariables`, without changing the project.
Values must be 1–128 ASCII letters, digits, dots, dashes or underscores.
Use only non-secret synthetic identifiers. Selected values persist with the
build and are visible to callers allowed to read its history. Removing the
option affects future jobs only.

Omit `logsConfig` on an S3 Node worker project to enable build status events
with `--aws-route logs=tenka` or `--aws-route logs=aws-emulator`. Either
route works with either project store. Delegated delivery requires a signed
local operator request in the build Region. It runs after commit and
uses [PutLogEvents](https://docs.aws.amazon.com/AmazonCloudWatchLogs/latest/APIReference/API_PutLogEvents.html)
on the selected backend. Grant the service role
[`logs:CreateLogGroup` for the group and `logs:CreateLogStream` and `logs:PutLogEvents` for its streams](https://docs.aws.amazon.com/codebuild/latest/userguide/setting-up-service-role.html).
Group creation permission is unnecessary if the group already exists.
Read `build.logs.groupName` (`/aws/codebuild/<project>`) and `build.logs.streamName`
(the build UUID) with `aws logs get-log-events` on the same endpoint.
An admitted worker records its start and the result that wins the completion
or stop transaction. The final log permission check runs after commit. A
source failure before admission has no stream. Guest
output stays private. Losing the stream, log permission or the simulator process
can leave only the start event. Explicitly disabled logs still produce no events.
Custom log destinations are unsupported.

The launcher passes an inherited Unix stream via `--codebuild-worker-fd`.
Only a verified local operator can dispatch a job. Each request carries a
random 16-byte ID, four-byte big-endian length and a bounded tar (80 MiB).
Without local SDK access, only the same ID and a two-byte big-endian exit status can return. Each job
runs as a non-root user with a read-only root, no network or host mounts,
128 MiB of temporary storage, 256 MiB memory, one CPU and at most 32 processes.
The worker discards guest output. Each channel has one execution slot and
a ten-second wall limit. The second-highest job length bit signals an install
phase. The launcher reports a failed install as 512 plus the shell exit code. The guest also has a secondary 11-second timeout with a one-second
kill grace period in case the engine stops responding to cleanup. A cleanup
timeout fails that job and leaves the simulator available. A busy or unavailable worker, mismatched reply, deadline, or Docker
status 125–127 fails the build. There is no fallback.

`StartBuild` waits for the worker after committing admission. Other requests
can read the running build. A stop wins over a late result. An already running
container may continue until its bounded deadline. An interrupted build expires
as failed after 20 seconds. Replaying a token never reruns the job within its
five-minute validity window. If a completed build is deleted during this window,
the simulator retains only a token digest and its original expiry. A retry then
returns `InvalidInputException` until expiry. A deletion during execution after
`StopBuild` gives the waiting caller `ResourceNotFoundException`. These error
choices are simulator behavior. The regional limit is 1000 active tokens.
The test checks default log events and IAM denial as well as
real Node exits 0 and 7, environment precedence, replay, worker timeout and denied source reads.

### Optional SDK operations in a build

The worker has no SDK access by default. Repeat `--codebuild-allow-action` for
each supported IAM action. An action requires both a compatible service
route and authorization from the current project role. The CLI rejects
unknown actions, wildcards and duplicates. For example, a job producing a
CSV file can request only `--codebuild-allow-action s3:PutObject`. The worker
cannot read the project source object through the SDK with that grant.

Only use these switches on a disposable instance containing synthetic data.
Every command in an admitted build can use the selected operations within its project role.
Keep real credentials, repositories and parameters out of this instance.

- `--codebuild-allow-action dynamodb:GetItem` requires `--aws-route dynamodb=aws-emulator`.
  It supports [GetItem](https://docs.aws.amazon.com/amazondynamodb/latest/APIReference/API_GetItem.html)
  with a table name, key and optional `ConsistentRead`. Grant `dynamodb:GetItem`
  on the exact table ARN. The router constructs one fresh request for the
  configured emulator. Guest headers and credentials never leave the worker.
- `--codebuild-allow-action dynamodb:PutItem` separately enables
  [PutItem](https://docs.aws.amazon.com/amazondynamodb/latest/APIReference/API_PutItem.html)
  on AWS Emulator tables with `dynamodb:PutItem` permission. The request
  accepts `TableName`, `Item`, `ConditionExpression`, `ExpressionAttributeNames`
  and `ExpressionAttributeValues`. The table owner evaluates conditions
  atomically. Return options are refused. A successful write persists even
  if a later command fails. Use a dedicated disposable table.
- `--codebuild-allow-action ssm:GetParameter` requires `--aws-route ssm=tenka`.
  It supports [GetParameter](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_GetParameter.html)
  through native Parameter Store. Grant `ssm:GetParameter` on the parameter ARN.
  [SecureString](ssm-parameters.md#securestring) uses the same local key,
  decryption option and KMS policy checks as the normal API.

- Pass `--codebuild-nested` to `tools/codebuild-node/launch.py` together with
  `--codebuild-allow-action codebuild:StartBuild` to dedicate a second worker.
  Add `--codebuild-allow-action codebuild:BatchGetBuilds` for status reads.
  Status reads can also be enabled alone. The launcher owns the sockets. Grant
  [StartBuild](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_StartBuild.html)
  and [BatchGetBuilds](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_BatchGetBuilds.html)
  on the child project ARN to the parent role. The caller can provide
  `projectName` and optional plaintext `environmentVariablesOverride`.
  Read status with `ids`. The catalog authorizes every project in the batch.
  The child uses the stored source, buildspec and its own service role.
  The parent waits synchronously within its original deadline. A build
  cannot start itself. A child cannot dispatch further CodeBuild calls.
- `--codebuild-allow-action s3:GetObject` and `--codebuild-allow-action s3:PutObject` independently allow single
  object reads and writes with `--aws-route s3=aws-emulator`.
  Grant `s3:GetObject` for [HeadObject](https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadObject.html)
  and `GetObject` or `s3:PutObject` for `PutObject` on the corresponding object ARN.
  Use a path-style bucket and key with nonempty segments of ASCII letters,
  digits, dots, underscores and hyphens. Dot segments are rejected.
  Each object is limited to 16 MiB. A PUT may include a concrete media type
  with parameters, such as `text/csv; charset=utf-8` (up to 512 printable ASCII
  bytes). The default is `application/octet-stream`.
  The bridge checks any CRC32 or CRC64NVME supplied on upload before storing
  the object. HEAD returns size and available last-modified, ETag and media type
  headers. GET returns the complete body. Ranges, custom metadata, version
  selection, multipart transfers and conditional writes are unsupported.
  For [AWS CLI S3 transfers](https://docs.aws.amazon.com/cli/latest/topic/s3-config.html),
  the guest writes a private configuration selecting path-style addressing
  and the classic client with a 17 MB multipart threshold. The 16 MiB object
  limit still applies. A download uses separate requests for HEAD and GET.

All switches require the isolated worker. Public networking, privileged
containers and external repository downloads remain unavailable. A private HTTP listener
inside the container supplies [SDK endpoints](https://docs.aws.amazon.com/sdkref/latest/guide/feature-ss-endpoints.html)
and disposable signing material valid only for this test. It has no host
port. The Go service checks the running build, region, service trust and
current role policy on every call. Stop or revocation blocks subsequent calls.
Every operation uses a fresh snapshot. Responses never enter build history
or CloudWatch Logs.

The high bit of the job length enables up to eight synchronous SDK calls before
the final exit frame. The launcher sends the original job ID, status 257,
a four-byte length and up to 16 KiB of region, signing service, target and JSON separated by
newlines. The reply holds a two-byte HTTP status and a four-byte length
followed by at most 512 KiB of JSON. For S3 only, the request length's
high bit selects binary framing. The region, signing service, operation, bucket/key and
optional PUT content type precede the raw bytes. A tab after the content
type introduces an optional base64 CRC64NVME. HEAD replies contain a JSON
map of selected headers after the zero marker. Header overhead is bounded
to 2 KiB. A zero marker precedes a successful binary reply, including empty
objects. Integers are big-endian. The application
has no direct access to the host channel. The usual job deadline still applies.

To verify both routes, use an approved local installation of the JavaScript
AWS SDK v3 DynamoDB, SSM, CodeBuild and S3 clients. Set `NODE_PATH` to the absolute directory
holding those packages. Use the disposable emulator and pinned worker above.

```sh
scratch=$(mktemp -d)
bun --no-env-file build --target=node --format=cjs --outfile="$scratch/read.cjs" test/e2e/codebuild_worker_reads.mjs
python3 -B test/e2e/codebuild_service_routes.py "$EMULATOR_DIR" --node-worker --read-bundle "$scratch/read.cjs"
```

For a separate workload, add `--report-only` to this command on a fresh
emulator. This job opts into a single S3 write action and exports a CSV
file. The test checks the stored bytes and refusal of a source read from
the job. It does not provision a table, parameter or second worker.

The default test creates a temporary table and native encrypted test parameter,
checks permitted reads, absent items, out-of-scope resources, write denial
and policy revocation, then tears down the test state. Repeat the test with
`--delegated-projects --logs-owner aws-emulator` on a fresh emulator to check
CloudFormation project discovery, delegated Logs, conditional writes and revocation, a 10 MiB ZIP
transferred between two projects with different roles and a result read back
through both the SDK and the CLI. To test each route independently, repeat
with just `--delegated-projects` or just `--logs-owner aws-emulator`.

With Git, curl, zip, unzip and AWS CLI v2 available in a trusted image, run
the following on a fresh emulator. The parent clones a repository inside its
own job and uploads a 10 MiB ZIP. The child downloads it, compares the bytes,
unpacks and repacks the files, and uploads the result. The test clears the
previous SDK artifacts before running the CLI transfer.

```sh
python3 -B test/e2e/codebuild_service_routes.py "$EMULATOR_DIR" \
  --node-worker --delegated-projects --read-bundle "$scratch/read.cjs" \
  --node-image "$IMAGE_ID"
```

## Optional container builds

With `--build-engine` every build runs its buildspec in a container on this
machine. The commands are ordinary shell commands. The AWS CLI and SDKs in the
container use the project's service role and reach only this simulator.

Use this option for projects you trust. A build can run any program of its
image. Use synthetic data and roles.

### Start it

```sh
dist/tenkacloud-simulator \
  --listen 127.0.0.1:0 --state :memory: --token-file "$state/operator" \
  --aws-sdk-dir "$state/sdk" --aws-emulator-dir "$EMULATOR_DIR" \
  --aws-route '*=aws-emulator' --aws-route codebuild=tenka --aws-route codebuild.projects=aws-emulator \
  --aws-route sts.assumed-roles=aws-emulator \
  --build-engine /usr/local/bin/docker \
  --build-image aws/codebuild/standard:7.0=local-build-image:1
```

With `--aws-support-dir`, you can leave out the routes and the image. The
simulator then uses its default policy and [builds an
image](aws-service-routing.md#images-for-builds-and-functions) for every name
that starts with `aws/codebuild/`.

[A start script that knows only the emulator](aws-service-routing.md#a-start-script-that-knows-only-the-emulator)
gives none of these options. The simulator then chooses the engine, the network
and `--build-privileged` itself, and prints them.

| Option | Meaning |
| --- | --- |
| `--build-engine <path>` | Absolute path of a Docker-compatible command. Without it no container starts and builds behave as in [the default mode](#default-no_source-build). |
| `--build-image <name>=<image>` | The local image for one CodeBuild image name. Repeat it for each name. A name that ends with `*` stands for every name with the same beginning. An exact name takes precedence, then the longest beginning. A project whose image has no mapping is refused. |
| `--build-network <network>` | A network of the container engine. Without it the container has no network. `host` is refused. |
| `--build-host <host name>=https://127.0.0.1:<port>,<CA file>` | Leads HTTPS requests for one host name to a service on this machine. The CA file certifies that service. Repeat it for each name. A [local Entra directory](aws-service-routing.md#a-local-entra-directory) needs only `--entra-directory`. |
| `--build-privileged` | Runs a project in privileged mode in a [privileged container](#build-container-images). |

The option needs CodeBuild builds in Tenka, and IAM, STS and role sessions in
the same AWS Emulator. It replaces `--codebuild-worker-fd`. The projects can be
in either store.

The simulator pins the ID of each image when it starts and never pulls one.
An image must contain `node`, which runs the main process of the container, and
the shell that the buildspec names. Add the tools that the commands use, such as
the AWS CLI and `unzip`. The engine must be able to run the architecture of the
image. The simulator does not compare it with the environment type of the project.

### What a build runs

| Part | Rule |
| --- | --- |
| Source | `NO_SOURCE` with an inline buildspec, a ZIP in `S3`, or the input artifact of [a pipeline](aws-codepipeline.md#builds), which can be a full clone of [a repository](aws-codepipeline.md#sources-with-a-connection). `buildspec` can be the text or a path in the source. A ZIP has at most 256 MiB and 65,536 members. A ZIP and a clone hold at most 1 GiB. |
| Buildspec | Version 0.2 in YAML or JSON, at most 256 KiB. `phases` with `commands`, `finally` and `on-failure` (`ABORT` or `CONTINUE`). `commands` is a list or one string. `env` with `shell` (`bash` or `/bin/sh`), `variables`, `parameter-store`, `secrets-manager` and `exported-variables`. `artifacts` with `files`, `exclude-paths`, `base-directory`, `discard-paths` and `name`. |
| Shell | One shell runs all commands. Variables, functions, options and the working directory stay. If a command ends the shell, for example with `exit`, the next one gets a new shell with the same exported variables, options and working directory. An `EXIT` trap runs when its shell ends, at the latest before `UPLOAD_ARTIFACTS`. If one command both sets an `EXIT` trap and calls `exit`, the next one gets none of its changes to variables, options and the working directory. The simulator uses the file descriptors 8 to 11 of the shell, so open files on others. A buildspec that names no shell gets `/bin/sh`. |
| Phases | `SUBMITTED`, `QUEUED`, `PROVISIONING`, `DOWNLOAD_SOURCE`, `INSTALL`, `PRE_BUILD`, `BUILD`, `POST_BUILD`, `UPLOAD_ARTIFACTS`, `FINALIZING`, `COMPLETED`. A failed `INSTALL` or `PRE_BUILD` ends the commands. A failed `BUILD` still runs `POST_BUILD`. The `finally` commands of a phase run after its commands, also after a failure. |
| Variables | The request overrides the project, and the project overrides the buildspec. The `CODEBUILD_*` variables that describe the build are set. `PARAMETER_STORE` and `SECRETS_MANAGER` values are read as the service role. They do not appear in the log and cannot be exported. |
| Result | `BatchGetBuilds` reports `exportedEnvironmentVariables`, the phases with their contexts, and the `artifacts` location. |
| Artifacts | `NO_ARTIFACTS` or `S3`, as single objects or one ZIP, or the output artifact of a pipeline. One object has at most 256 MiB, and one build at most 1 GiB. The simulator stores an object of more than 8 MiB in parts. |
| Logs | Standard output and standard error go to CloudWatch Logs as the service role. The default group is `/aws/codebuild/<project>`, and the default stream is the part of the build ID after the colon. `logsConfig` can name others or disable the log. |
| Time | `StartBuild` returns before the build runs. `StopBuild` and the timeout of the project remove the container. [Builds can wait for their turn](#more-builds-than-can-run-at-once). |

These settings are accepted without an effect: `git-credential-helper`,
`runtime-versions`, `computeType` and the [cache](https://docs.aws.amazon.com/codebuild/latest/userguide/build-caching.html)
of the project and the buildspec. The log of the build says so for all but
`computeType`. Nothing is written to the cache location, and every build runs as
the first one of a project does. The image decides which runtimes exist. `privilegedMode` has an effect only
with `--build-privileged`, given by you or [chosen by the simulator](aws-service-routing.md#a-start-script-that-knows-only-the-emulator).
Otherwise the container runs without extra privileges, and the log says so.

`StartBuild` refuses everything else with `InvalidInputException` and names the
member: other sources, secondary sources and artifacts, a VPC, file systems, `s3Logs`, automatic retries, `run-as`, `proxy`, `reports`, `batch`,
`on-failure` with a retry, and unknown keys of a buildspec. For an S3 source the
buildspec is known only after the download. An unsupported one then fails
`DOWNLOAD_SOURCE`.

### More builds than can run at once

At most 8 builds work at once in all Regions. This is a limit of the simulator, and a
stopped build counts until its container is gone. `StartBuild` accepts the next
40 builds too. They stay in the phase `QUEUED` and start in the order of their
requests. The `timeoutInMinutes` of a build begins when it leaves the queue. A build that
waits longer than the `queuedTimeoutInMinutes` of its project ends as `TIMED_OUT`,
and `StopBuild` ends a waiting build at once. With a full queue `StartBuild`
answers `AccountLimitExceededException` and stores nothing.

A build can start other builds with its service role and wait for them. Such a
build does not count while one of them runs, so its first one takes its place
and starts at once. Without this rule, 8 builds that wait for builds in the queue would never
end. The simulator knows the build that sent a request by its role session,
`AWSCodeBuild-` and the UUID of the build. It does not know that build when the
request comes from something in between, such as a Lambda function, a state machine or a
role that the build assumed. Then both builds count. At most 32 containers exist at
once, also with nested builds.

In AWS, builds beyond the quota for their platform and compute type wait in a queue
as well, and the queue holds [five times that quota](https://docs.aws.amazon.com/codebuild/latest/userguide/builds-working.html).
The numbers 8 and 32 are choices of the simulator, not quotas of AWS.
A `StartBuild` beyond the `concurrentBuildLimit` of its project returns an error,
and waiting builds count toward that limit.

### Build container images

A project with `privilegedMode` can run `docker build` and push the image to
Amazon ECR. Start the simulator with `--build-privileged`, and use a build image
that contains `docker` and `dockerd`. As in CodeBuild, the Docker daemon runs
before the first command. Its images and layers are in a volume that disappears
with the container. `sudo` works too: the simulator lets the root user of the
container read `/etc/shadow`, because AppArmor on an Ubuntu host refuses it
otherwise.

A privileged container controls the host of the container engine. Use this option
only for builds that may do so. A project without `privilegedMode` still runs
without extra privileges.

The registry of the AWS Emulator listens on a port that exists only where the
emulator runs. A client on the simulator's machine can use [the same
port](aws-service-routing.md#addresses-of-function-urls-and-of-the-registry). When the emulator serves `ecr`, the build reaches that registry
under the host and port of its repository URIs, in the Region of the build. It
also reaches it as `<account>.dkr.ecr.<region>.amazonaws.com`, the name in AWS.
The emulator replaces that name in the resources of a stack, but not in those
that it creates after a custom resource, and not in outputs (#1005). The
Region needs a repository before the build starts. The simulator passes these
requests to the main endpoint of the emulator. They carry the token of
`GetAuthorizationToken`, and the emulator checks it.

The emulator refuses a layer of more than 128 MiB, as an image with a large
`node_modules` can have. The simulator keeps such a layer itself, in a temporary
file without a name, and stores a small mark in the emulator. `docker push`,
`docker pull` and [functions with a container
image](aws-service-routing.md#run-functions-with-a-container-image) work as with
any other layer. Some things differ:

- In the ECR API, for example in `DescribeImages`, an image with such a layer has
  another digest than `docker push` prints, and its size does not count the
  layer. A tag names the same image in both. A function can have either digest,
  but `docker pull` needs the one that `docker push` prints.
- All these layers together may have 10 GiB. A layer that has no room fails with
  the status 413. A layer that is on its way does not count yet, and one whose
  image never came does. The files are in `TMPDIR` or `/tmp`, which can be memory.
- A layer stays until the simulator ends, also after the image was deleted. If the
  emulator runs longer than the simulator, push the image again.
- `UploadLayerPart` goes to the emulator, which refuses more than 128 MiB. The
  same is true for a client that sends one layer in several requests.

```sh
aws ecr get-login-password | docker login --username AWS --password-stdin "${REPOSITORY_URI%%/*}"
docker build --tag "$REPOSITORY_URI:one" .
docker push "$REPOSITORY_URI:one"
```

Base images come from the internet, so such a build usually needs
`--build-network`.

### Permissions

The simulator asks the STS service of AWS Emulator for a session of the service
role. The trust policy of the role must allow two principals: the service
`codebuild.amazonaws.com`, and the operator principal of the simulator, as for
every [assumed role](aws-service-routing.md#assumed-roles). The simulator reads the
policy from AWS Emulator before each session and checks the first one itself. Conditions on
`aws:SourceArn` (the project), `aws:SourceAccount` and `aws:SecureTransport` are
evaluated. Any other condition, or a policy form it does not evaluate, counts as no
trust. A role that fails one of these checks fails `PROVISIONING` with
`ACCESS_DENIED`.

The container gets the session from a credential endpoint on its own loopback
interface, which renews it during a long build. The credentials are not in the
environment, in the arguments of the engine or in the build history. The log shows
`***` in place of them, also when a command prints them as they are.

Each AWS request of the container is signed as the role. The service that owns the
request decides about it, with the role policy and, for example, the bucket
policy. The source, the parameters, the secrets, the artifacts and the log use
the same role. A role that cannot create the log stream fails `PROVISIONING`.

For example, `aws s3 cp s3://<bucket>/<key> <path>` copies an object into the
container with the AWS CLI of the image. If the object is missing, the role does not
allow the read, or the bucket policy denies it, the command fails and leaves no
file. The build then reads `FAILED`. A permission of another project's role does not help.
Only container builds decide this way. The [default mode](#default-no_source-build)
refuses the command.

A command reaches only the services that accept role sessions at the endpoint.
[Assumed roles](aws-service-routing.md#assumed-roles) describes them.

### Network and cleanup

The container has no host port, no files of the host and no socket of the engine. Its
connections to `https://127.0.0.1:<port>`, the address of the SDK endpoint, travel
through the standard streams of the engine command. This is why a build works
with the network `none`. The variable `AWS_ENDPOINT_URL` names the endpoint, and
the usual CA variables name a file with its certificate. If the simulator
listens on port 443 or 9001, the port in the container is 20443.

A `--build-host` name resolves to the loopback interface of the container. The
simulator ends the TLS connection with a certificate that exists for one build,
and sends the request to the chosen service. The service sees its own address
in the `Host` header.

A build also reaches what the simulator serves for a browser, under the same
addresses. The names of REST APIs, of the sign-in domains of user pools and of
[distributions](aws-service-routing.md#names-of-distributions) resolve to the
loopback interface. The name `cognito-idp.us-east-1.amazonaws.com` does as soon as a user
pool exists. It serves the two documents of each pool, `openid-configuration` and
`jwks.json` under `/<user pool ID>/.well-known/`, and not the API of Amazon Cognito. So do the addresses `https://127.0.0.1:<port>` of the
viewers, of the sign-in with SAML and of the local Entra directory, unless a program
in the build already uses the port. The simulator looks for new names every few
seconds during a build. Requests of a page and the steps of a sign-in that a browser
takes go through the [browser endpoints](aws-service-routing.md#isolated-browser-endpoints).
All other requests go to the AWS Emulator as they are. A request to a sign-in domain
can have at most 64 KiB. It waits up to 25 seconds while a
[SAML sign-in](aws-service-routing.md#saml-sign-in-for-emulator-pools) changes a user pool,
and then gets HTTP 503. The emulator has another 25 seconds to answer it. After
that, the request gets HTTP 502.

Chromium does not read the CA variables. The simulator therefore writes a
certificate database to `$HOME/.pki/nssdb` that contains the same CA
certificates and trusts them for servers. If the image has a database there, the
simulator leaves it alone, and Chromium does not trust the names above.

The main process of the container ends when its standard input closes, and the
engine then removes the container. This also happens when the simulator is
killed. A build that was running then reads `FAULT` after the next start.

### Check it

`internal/aws/catalog/codebuild_container_test.go` runs builds with the shells of
the test machine. `internal/aws/build_containers_test.go` runs the main process
of the container behind a stand-in for the engine. One test needs a real engine,
and is skipped without these variables. It pulls nothing.

```sh
TENKACLOUD_BUILD_ENGINE=/usr/local/bin/docker TENKACLOUD_BUILD_IMAGE=local-build-image:1 \
  go test ./cmd/simulator -run TestContainerBuildsWithARealEngine -v
```

It runs a report job that reads one object, is refused another one, calls a
mapped host name, exports variables and uploads an artifact. Other builds copy a
binary object with `aws s3 cp`: with success, with a role that does not allow it, with a
role that a bucket policy denies, without the object, and with an option that does not
exist. Then the test stops a build, and stops the simulator during a build.

A stand-in for the AWS Emulator decides about these requests with its own copy of the
two policies, by the session that it issued for the role. It does not check signatures.

For the end-to-end check, use a disposable AWS Emulator with its normal
authorization checks enabled. Build the simulator and provide a local image
with Node.js, AWS CLI v2, a POSIX shell, `cat`, `touch` and `sha256sum`.
For example, this Dockerfile works with the two base images already present.

```dockerfile
FROM amazon/aws-cli:2.27.41 AS cli
FROM node:22-bookworm-slim
COPY --from=cli /usr/local/aws-cli/ /usr/local/aws-cli/
ENV PATH="/usr/local/aws-cli/v2/current/bin:${PATH}"
RUN aws --version && node --version && command -v sha256sum && command -v bash
```

```sh
docker build --network=none --pull=false -t transfer-check:1 /path/to/dockerfile-directory
python3 -B test/e2e/codebuild_s3_download.py "$EMULATOR_DIR" /usr/local/bin/docker transfer-check:1
```

The script uses boto3, the loopback HTTPS endpoint and the local Docker socket.
It runs the CLI inside containers with networking disabled. Three projects
read the same binary object. Two roles allow the read, and the third lacks
`s3:GetObject`. A bucket policy denies just one of the first two roles.
[Step Functions](https://docs.aws.amazon.com/step-functions/latest/dg/connect-codebuild.html)
waits for each of those two builds with `codebuild:startBuild.sync`. The script
matches the build IDs and exported values in the execution output or failure
cause to [BatchGetBuilds](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_BatchGetBuilds.html).
The same project can read the object before the policy is added and after
it is removed.

Each build reports its role session and either the downloaded file's SHA-256
digest or the absence of a file. The check also covers a missing key, an unknown
[CLI option](https://docs.aws.amazon.com/cli/latest/reference/s3/cp.html) and
a regular file in place of the destination directory. It deletes the test
stacks, projects, roles and bucket. Use a fresh emulator because build history
and the Step Functions activity can outlive the stacks. This test ends at the
download. It does not deploy an application.

These parts were not compared with AWS: the text of the phase contexts, the exact
lines of the log, and the names of artifacts with unusual characters.

## Default NO_SOURCE build

`StartBuild` runs a build only when all of the following hold. Otherwise it answers `InvalidInputException`, names the member and stores nothing.

| Member | Rule | Source |
| --- | --- | --- |
| `source.type` | `NO_SOURCE` ("The project does not have input source code"). Other `source` members are stored and echoed, because without a source they have nothing to act on, except a `source.auth` of type `SECRETS_MANAGER`, which is refused because no secret is resolved | model; simulator |
| buildspec | inline YAML from `source.buildspec`, or from a non-empty `buildspecOverride` for one build. One document, `version: 0.2`, and `phases` with any of `install`, `pre_build`, `build`, `post_build`, each holding only `commands`. A path, an S3 ARN, `env`, `artifacts`, `reports`, `cache`, `proxy`, `batch`, `run-as`, `finally`, `on-failure`, `runtime-versions`, YAML anchors, aliases and repeated keys are refused. At most 16384 bytes and 100 commands per phase | [buildspec reference](https://docs.aws.amazon.com/codebuild/latest/userguide/build-spec-ref.html) for the syntax; the subset and both limits are simulator choices |
| commands | exactly `true`, `false` or `sleep N` with N whole seconds of one to six digits, after trimming surrounding ASCII spaces. YAML itself drops white space around an unquoted command, so `- true<TAB>` runs; in a quoted command any other white space (a tab, a no-break space) is kept and the command is refused, and a C0 or C1 control (such as U+0085) or DEL anywhere in the buildspec, the project's own or `buildspecOverride`, refuses the build; line breaks and tabs are allowed. The project still stores its buildspec as given. `true` succeeds, `false` exits with status 1, `sleep` takes N seconds of the simulator clock. Everything else, `echo` included, is refused, because no shell and no log exist | simulator |
| `artifacts.type` | `NO_ARTIFACTS` | simulator |
| `cache` | absent or `NO_CACHE` | simulator |
| `environment` | `type` `LINUX_CONTAINER` or `ARM_CONTAINER`; only `type`, `image`, `computeType`, `environmentVariables`, `privilegedMode` and `imagePullCredentialsType` may be set. The image is stored and never pulled or checked against the list of supported images; variables must be `PLAINTEXT` and no command can read them | simulator |
| logs | `cloudWatchLogs.status` must be `DISABLED` (the model says "CloudWatch Logs are enabled by default", so a project without `logsConfig` is outside the fixture) and `s3Logs` absent or `DISABLED`; `logsConfigOverride` replaces the project's `logsConfig` for one build | model; simulator |
| other project members | `secondarySources`, `secondarySourceVersions`, `secondaryArtifacts`, `sourceVersion`, `vpcConfig`, `fileSystemLocations` empty or absent; `autoRetryLimit` 0 or absent (builds are never retried) | simulator |
| StartBuild members | only `projectName`, `buildspecOverride`, `timeoutInMinutesOverride` (5 to 2160, model), `logsConfigOverride` and `idempotencyToken`; every other override is refused, and so is a control character (U+0000 to U+001F, U+007F to U+009F) in any of their text, except line breaks and tabs in a buildspec. The model gives these members no pattern; refusing control characters is a simulator choice | simulator |

## Lifecycle

| Rule | Source |
| --- | --- |
| Phases run in the order SUBMITTED, INSTALL, PRE_BUILD, BUILD, POST_BUILD, COMPLETED. A failed INSTALL or PRE_BUILD ends the buildspec phases; a failed BUILD still runs POST_BUILD; any failed phase makes the build `FAILED` | user guide, [Build phase transitions](https://docs.aws.amazon.com/codebuild/latest/userguide/view-build-details-phases.html) (the diagram) |
| QUEUED, PROVISIONING, UPLOAD_ARTIFACTS and FINALIZING are omitted. Only S3 builds report DOWNLOAD_SOURCE. A build is never `FAULT`. [Container builds](#optional-container-builds) report all phases, and `FAULT` for a build that lost its simulator | simulator |
| A command that fails ends its phase; the commands after it are skipped ("If any command in a phase fails, the phase fails") | buildspec reference |
| A failed phase carries the context `COMMAND_EXECUTION_ERROR` with the message `Error while executing command: false. Reason: exit status 1`. This is what AWS builds show; no reference page read for this change states the code or the text | unverified |
| A finished phase reports `phaseStatus`, `startTime`, `endTime` and `durationInSeconds`; the running phase reports `IN_PROGRESS` and `startTime`; COMPLETED reports only `startTime` | BuildPhase reference for the members; which members each state carries is a simulator choice |
| A build that would run longer than its timeout reads `TIMED_OUT` from start plus the timeout, and the phase running then is `TIMED_OUT`. A build exactly as long as its timeout finishes. The timeout is `timeoutInMinutesOverride` or the project's `timeoutInMinutes` (5 to 2160, default 60, also for a stored project without one); a stored value outside that range, which no write accepts, is refused with `InvalidInputException` naming `timeoutInMinutes` | model and [quotas](https://docs.aws.amazon.com/codebuild/latest/userguide/limits.html) for the range; the boundary is a simulator choice |
| `StopBuild` makes a running build `STOPPED` at the request's instant, and the phase running then `STOPPED`. A recorded stop is final: if the engine clock steps back behind it, the build still reads `STOPPED` and another `StopBuild` changes nothing. A build is never read earlier than its start: behind its start it reads as it was when it started, so a build that takes no time stays ended and `StopBuild` leaves it as it is | user guide; the phase status is a simulator choice |
| A build whose commands take no time (only `true` and `false`) has already ended when `StartBuild` answers, so that response reports it complete with its final status. In AWS a started build is always still in progress, because provisioning alone takes time | simulator difference |
| The engine clock is assumed to move forward. After it steps back, a build that took time and ended on its own reads as of the earlier instant (but never earlier than its start): it can read `IN_PROGRESS` again, be stopped, and count against `concurrentBuildLimit` again. `StopBuild` answers with the build's state and never fails with an internal error because of it (tested for a stopped build, a build that takes no time and a running build read behind its start) | simulator limit |
| `concurrentBuildLimit` counts the project's builds running at the simulator clock; a `StartBuild` beyond it returns an error ("builds return an error if the number of running builds reaches the concurrent build limit for the project", user guide page "Builds in AWS CodeBuild"). The code `AccountLimitExceededException` is unverified. The limit must be at least 1; `UpdateProject` takes `-1` to remove it (model). No account-level concurrency quota and no build queue exist, because no compute is used, so `queuedTimeoutInMinutes` has no effect. [Container builds](#more-builds-than-can-run-at-once) have a queue | user guide, model; simulator |
| `idempotencyToken` replays the build it started for 5 minutes in its Region, and answers `InvalidInputException` when another parameter differs ("valid for 5 minutes", "returns a parameter mismatch error") | model; the error code is unverified |
| After `BatchDeleteBuilds` removes a build, its ID reads as missing. Reusing its token in that Region returns `InvalidInputException` until 5 minutes from the original start. Only the Region, token digest and expiry remain. The next new build in that Region removes expired entries | simulator choice |
| `buildNumber` starts at 1 per project and grows by 1; deleting a build never changes another build's number or frees a number | model |
| Build history is retained for 1 year ("You can access the history of a build for one year"); the simulator counts 365 days from the end of the build, after which the build is unknown to every operation. Its row is removed by the next `StartBuild` in the Region | user guide and quotas page; the counting is a simulator choice |
| A Region stores at most 1000 builds; `StartBuild` answers `AccountLimitExceededException` beyond that | simulator limit, not an AWS quota |
| After `DeleteProject` the builds stay readable, stoppable and deletable by ID. A new project with the same name numbers its builds from 1 and `ListBuildsForProject` lists only its own builds | DeleteProject reference for keeping the builds; the rest could not be checked against AWS |
| `ListBuilds` orders by build ID, descending unless `sortOrder` is `ASCENDING`. `ListBuildsForProject` orders by build number, descending by default, and refuses `sortOrder` for a project with more than 100 builds | API reference; the default order of `ListBuilds` is not documented |
| An ID that is not `<project-name>:<uuid>` (a build ARN included) is `InvalidInputException` in `BatchGetBuilds`, `BatchDeleteBuilds` and `StopBuild`. `BatchDeleteBuilds` with an ID that names no build answers `InvalidInputException` and deletes nothing, because AWS documents no status code for that case | simulator |

A build reports `id`, `arn`, `buildNumber`, `projectName`, `startTime`, `endTime` once it ended, `currentPhase`, `buildStatus`, `buildComplete`, `phases`, `timeoutInMinutes` and the `source` (with the buildspec that ran), `environment`, `logs` (the configured log settings and, for local worker logs, the group and stream names), `serviceRole`, `encryptionKey`, `cache` and `queuedTimeoutInMinutes` it started with. A container build also reports `exportedEnvironmentVariables` and `artifacts`. No build reports `initiator`, `resolvedSourceVersion`, links to logs, `networkInterface`, `reportArns` or `debugSession`.

## Not verified

- The exception code AWS returns at a project's concurrent build limit, for a mismatched idempotency token, for a malformed build ID and for deleting a build that does not exist.
- The phase context code and message of a failed command, and which members a running, stopped or timed-out phase carries.
- Whether builds of a deleted project appear again under a new project of the same name, and how AWS numbers the new project's builds.
- The default order of `ListBuilds`.
- No end-of-support or discontinuation notice for CodeBuild was found on the pages read (API reference pages of the bound operations, the buildspec reference, "Builds in AWS CodeBuild", the quotas page and the endpoints and quotas page of the general reference). Deprecations of single curated images were not checked, because the image is never pulled.

## Storage, upgrade and restart

Projects and report groups are rows of `aws_catalog_resources`, written exactly as the previous release wrote them, so its rows load unchanged. Builds live in `aws_codebuild_builds` and build number counters in `aws_codebuild_numbers`; both tables are created at start-up when missing. Start-up writes no row, except that a container build of an earlier process becomes `FAULT`. A project stored by the previous release is never promoted into the fixture: `StartBuild` checks the stored project every time and says which member keeps it from running (for example `source.type`, the default CloudWatch logs, or a `concurrentBuildLimit` below 1 stored before the limit was validated). A build row whose plan or snapshot is damaged answers an internal error and is left unchanged, and start-up never fails on a stored row. A build stores when it started and what it will do; its status is computed on every read, so a restart changes nothing and no background work exists.

## Console, finite model and tests

The service catalog page for CodeBuild keeps the generic project and report group forms and adds a Builds panel: it lists projects with `ListProjects` and the builds of the chosen project with `ListBuildsForProject` and `BatchGetBuilds` (following every `nextToken`, 100 IDs per batch), and offers Start build, Stop build and Delete build through the same HTTP API as the SDK. The project list, the build list and the write buttons keep separate errors, and choosing another project aborts the earlier load. Builds of a deleted project are not shown, because the panel lists builds per existing project; `ListBuilds` and `BatchGetBuilds` through the API or the API reference still return them. `tools/console/test/codebuild-builds.test.mjs` covers the helpers.

`formal/CodeBuildBuildLifecycle.tla` checks with two builds of one limited project that the limit holds when status is computed from the clock, that a build no longer runs at its timeout and reads `TIMED_OUT` only when it is longer, that a final status never changes while the clock moves forward and a stop stays final when the clock steps back, that a stop is recorded only for a running build, that only a finished build is deleted and that numbers are never reused. The phases that run after a failed phase are checked by the Go tests, not by the model. It is a bounded model, not a proof of the Go code.

`internal/aws/catalog/codebuild_builds_test.go` drives the HTTP API. `test/e2e/catalog_fixtures/codebuild.json` runs in `test/e2e/aws_catalog_fixtures.py` with boto3 against the built binary, including a restart and a second team. `test/e2e/codebuild_builds.py` runs builds in real time with two teams, participants with allow, implicit deny and explicit deny, and a restart; it reads the builds in the console and through the API reference too, and the `service-scripts` job of a manual CI run starts that script (`SIMULATOR_BINARY=dist/tenkacloud-simulator python3 -B test/e2e/codebuild_builds.py`). The build timeout, the retention year and the 1000-build cap are exercised only by the Go tests on the engine clock.

## Official pages of the operations

Official pages of the bound operations that the sections above do not link:

[BatchGetReportGroups](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_BatchGetReportGroups.html), [CreateReportGroup](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_CreateReportGroup.html), [DeleteReportGroup](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_DeleteReportGroup.html), [ListProjects](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_ListProjects.html), [ListReportGroups](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_ListReportGroups.html), [UpdateProject](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_UpdateProject.html), [UpdateReportGroup](https://docs.aws.amazon.com/codebuild/latest/APIReference/API_UpdateReportGroup.html).
