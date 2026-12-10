# AWS CodeBuild

The simulator stores CodeBuild projects and report groups as control-plane metadata and runs **one bounded build fixture**: the inline buildspec of a `NO_SOURCE` project whose commands are only `true`, `false` and `sleep <seconds>`. The simulator interprets that buildspec itself and evaluates the build against its own clock when the build is read. It starts no container, shell or image pull, downloads no source, uploads no artifact and delivers no log; every project or buildspec outside the fixture is refused when a build is started. This page records what the pinned official model (botocore 1.41.6, service `codebuild`, API version 2016-10-06, JSON 1.1, target prefix `CodeBuild_20161006`) and the AWS documentation fix, and what the simulator decides for itself. The upstream issue (#136) asks for "projects and builds; create/start/batch-get/stop/delete with one bounded local build fixture".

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

IAM actions follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/codebuild/codebuild.json), exactly the actions it lists per operation: `StartBuild`, `StopBuild`, `BatchGetBuilds`, `BatchDeleteBuilds` and `ListBuildsForProject` on the **project** ARN (the reference lists the `project` resource type for them, not `build`), and `ListBuilds` and `ListProjects` on `*`. A batch operation evaluates the project of every requested build ID before it reads anything, and one denial refuses the whole call. Authorization happens before any lookup, so a denied caller cannot tell an existing project or build from a missing one. The reference lists no dependent action for these operations, so `iam:PassRole` on `serviceRole` is not evaluated, although the user guide's example policies ("Using identity-based policies for AWS CodeBuild") pair `iam:PassRole` with `CreateProject` and `UpdateProject`; the role is never assumed. Condition keys (`codebuild:buildspec` and the others, `aws:RequestTag`, `aws:ResourceTag`) are not evaluated. `AccessDeniedException` is HTTP 403 and every modeled exception HTTP 400, as the API reference pages and "Common Error Types" state.

## The build fixture

`StartBuild` runs a build only when all of the following hold. Otherwise it answers `InvalidInputException`, names the member and stores nothing.

| Member | Rule | Source |
| --- | --- | --- |
| `source.type` | `NO_SOURCE` ("The project does not have input source code"). Other `source` members are stored and echoed, because without a source they have nothing to act on | model; simulator |
| buildspec | inline YAML from `source.buildspec`, or from a non-empty `buildspecOverride` for one build. One document, `version: 0.2`, and `phases` with any of `install`, `pre_build`, `build`, `post_build`, each holding only `commands`. A path, an S3 ARN, `env`, `artifacts`, `reports`, `cache`, `proxy`, `batch`, `run-as`, `finally`, `on-failure`, `runtime-versions`, YAML anchors, aliases and repeated keys are refused. At most 16384 bytes and 100 commands per phase | [buildspec reference](https://docs.aws.amazon.com/codebuild/latest/userguide/build-spec-ref.html) for the syntax; the subset and both limits are simulator choices |
| commands | exactly `true`, `false` or `sleep N` with N whole seconds of one to six digits, after trimming surrounding spaces. `true` succeeds, `false` exits with status 1, `sleep` takes N seconds of the simulator clock. Everything else, `echo` included, is refused, because no shell and no log exist | simulator |
| `artifacts.type` | `NO_ARTIFACTS` | simulator |
| `cache` | absent or `NO_CACHE` | simulator |
| `environment` | `type` `LINUX_CONTAINER` or `ARM_CONTAINER`; only `type`, `image`, `computeType`, `environmentVariables`, `privilegedMode` and `imagePullCredentialsType` may be set. The image is stored and never pulled or checked against the list of supported images; variables must be `PLAINTEXT` and no command can read them | simulator |
| logs | `cloudWatchLogs.status` must be `DISABLED` (the model says "CloudWatch Logs are enabled by default", so a project without `logsConfig` is outside the fixture) and `s3Logs` absent or `DISABLED`; `logsConfigOverride` replaces the project's `logsConfig` for one build | model; simulator |
| other project members | `secondarySources`, `secondarySourceVersions`, `secondaryArtifacts`, `sourceVersion`, `vpcConfig`, `fileSystemLocations` empty or absent; `autoRetryLimit` 0 or absent (builds are never retried) | simulator |
| StartBuild members | only `projectName`, `buildspecOverride`, `timeoutInMinutesOverride` (5 to 2160, model), `logsConfigOverride` and `idempotencyToken`; every other override is refused | simulator |

## Lifecycle

| Rule | Source |
| --- | --- |
| Phases run in the order SUBMITTED, INSTALL, PRE_BUILD, BUILD, POST_BUILD, COMPLETED. A failed INSTALL or PRE_BUILD ends the buildspec phases; a failed BUILD still runs POST_BUILD; any failed phase makes the build `FAILED` | user guide, [Build phase transitions](https://docs.aws.amazon.com/codebuild/latest/userguide/view-build-details-phases.html) (the diagram) |
| QUEUED, PROVISIONING, DOWNLOAD_SOURCE, UPLOAD_ARTIFACTS and FINALIZING are never reported, because nothing is queued, provisioned, downloaded, uploaded or finalized. A build is never `FAULT` | simulator |
| A command that fails ends its phase; the commands after it are skipped ("If any command in a phase fails, the phase fails") | buildspec reference |
| A failed phase carries the context `COMMAND_EXECUTION_ERROR` with the message `Error while executing command: false. Reason: exit status 1`. This is what AWS builds show; no reference page read for this change states the code or the text | unverified |
| A finished phase reports `phaseStatus`, `startTime`, `endTime` and `durationInSeconds`; the running phase reports `IN_PROGRESS` and `startTime`; COMPLETED reports only `startTime` | BuildPhase reference for the members; which members each state carries is a simulator choice |
| A build that would run longer than its timeout reads `TIMED_OUT` from start plus the timeout, and the phase running then is `TIMED_OUT`. A build exactly as long as its timeout finishes. The timeout is `timeoutInMinutesOverride` or the project's `timeoutInMinutes` (5 to 2160, default 60) | model and [quotas](https://docs.aws.amazon.com/codebuild/latest/userguide/limits.html) for the range; the boundary is a simulator choice |
| `StopBuild` makes a running build `STOPPED` at the request's instant, and the phase running then `STOPPED` | user guide; the phase status is a simulator choice |
| `concurrentBuildLimit` counts the project's builds running at the simulator clock; a `StartBuild` beyond it returns an error ("builds return an error if the number of running builds reaches the concurrent build limit for the project", user guide page "Builds in AWS CodeBuild"). The code `AccountLimitExceededException` is unverified. The limit must be at least 1; `UpdateProject` takes `-1` to remove it (model). No account-level concurrency quota and no build queue exist, because no compute is used, so `queuedTimeoutInMinutes` has no effect | user guide, model; simulator |
| `idempotencyToken` replays the build it started for 5 minutes in its Region, and answers `InvalidInputException` when another parameter differs ("valid for 5 minutes", "returns a parameter mismatch error") | model; the error code is unverified |
| `buildNumber` starts at 1 per project and grows by 1; deleting a build never changes another build's number or frees a number | model |
| Build history is retained for 1 year ("You can access the history of a build for one year"); the simulator counts 365 days from the end of the build, after which the build is unknown to every operation. Its row is removed by the next `StartBuild` in the Region | user guide and quotas page; the counting is a simulator choice |
| A Region stores at most 1000 builds; `StartBuild` answers `AccountLimitExceededException` beyond that | simulator limit, not an AWS quota |
| After `DeleteProject` the builds stay readable, stoppable and deletable by ID. A new project with the same name numbers its builds from 1 and `ListBuildsForProject` lists only its own builds | DeleteProject reference for keeping the builds; the rest could not be checked against AWS |
| `ListBuilds` orders by build ID, descending unless `sortOrder` is `ASCENDING`. `ListBuildsForProject` orders by build number, descending by default, and refuses `sortOrder` for a project with more than 100 builds | API reference; the default order of `ListBuilds` is not documented |
| An ID that is not `<project-name>:<uuid>` (a build ARN included) is `InvalidInputException` in `BatchGetBuilds`, `BatchDeleteBuilds` and `StopBuild`. `BatchDeleteBuilds` with an ID that names no build answers `InvalidInputException` and deletes nothing, because AWS documents no status code for that case | simulator |

A build reports `id`, `arn`, `buildNumber`, `projectName`, `startTime`, `endTime` once it ended, `currentPhase`, `buildStatus`, `buildComplete`, `phases`, `timeoutInMinutes` and the `source` (with the buildspec that ran), `environment`, `logs` (the two log configurations only), `serviceRole`, `encryptionKey`, `cache` and `queuedTimeoutInMinutes` it started with. It never reports `artifacts`, `initiator`, `resolvedSourceVersion`, `exportedEnvironmentVariables`, log group, stream or links, `networkInterface`, `reportArns` or `debugSession`.

## Not verified

- The exception code AWS returns at a project's concurrent build limit, for a mismatched idempotency token, for a malformed build ID and for deleting a build that does not exist.
- The phase context code and message of a failed command, and which members a running, stopped or timed-out phase carries.
- Whether builds of a deleted project appear again under a new project of the same name, and how AWS numbers the new project's builds.
- The default order of `ListBuilds`.
- No end-of-support or discontinuation notice for CodeBuild was found on the pages read (API reference pages of the bound operations, the buildspec reference, "Builds in AWS CodeBuild", the quotas page and the endpoints and quotas page of the general reference). Deprecations of single curated images were not checked, because the image is never pulled.

## Storage, upgrade and restart

Projects and report groups are rows of `aws_catalog_resources`, written exactly as the previous release wrote them, so its rows load unchanged. Builds live in `aws_codebuild_builds` and build number counters in `aws_codebuild_numbers`; both tables are created at start-up when missing, and start-up writes no row. A project stored by the previous release is never promoted into the fixture: `StartBuild` checks the stored project every time and says which member keeps it from running (for example `source.type`, the default CloudWatch logs, or a `concurrentBuildLimit` below 1 stored before the limit was validated). A build row whose plan or snapshot is damaged answers an internal error and is left unchanged, and start-up never fails on a stored row. A build stores when it started and what it will do; its status is computed on every read, so a restart changes nothing and no background work exists.

## Console, finite model and tests

The service catalog page for CodeBuild keeps the generic project and report group forms and adds a Builds panel: it lists projects with `ListProjects` and the builds of the chosen project with `ListBuildsForProject` and `BatchGetBuilds` (following every `nextToken`, 100 IDs per batch), and offers Start build, Stop build and Delete build through the same HTTP API as the SDK. The project list, the build list and the write buttons keep separate errors, and choosing another project aborts the earlier load. `tools/console/test/codebuild-builds.test.mjs` covers the helpers.

`formal/CodeBuildBuildLifecycle.tla` checks with two builds of one limited project that the limit holds when status is computed from the clock, that a build no longer runs at its timeout and reads `TIMED_OUT` only when it is longer, that a final status never changes, that a stop is recorded only for a running build, that only a finished build is deleted, that numbers are never reused and which phases run after a failure. It is a bounded model, not a proof of the Go code.

`internal/aws/catalog/codebuild_builds_test.go` drives the HTTP API. `test/e2e/catalog_fixtures/codebuild.json` runs in `test/e2e/aws_catalog_fixtures.py` with boto3 against the built binary, including a restart and a second team. `test/e2e/codebuild_builds.py` runs builds in real time with two teams, participants with allow, implicit deny and explicit deny, and a restart; no CI step runs that script, it is run by hand (`SIMULATOR_BINARY=dist/tenkacloud-simulator python3 -B test/e2e/codebuild_builds.py`). The build timeout, the retention year and the 1000-build cap are exercised only by the Go tests on the engine clock.
