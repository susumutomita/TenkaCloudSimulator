# Google Cloud Workflows

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). A workflow in YAML or JSON is built and run by the simulator: steps, expressions, conditions, loops, subworkflows, `try`/`retry`/`except`, parallel steps and waits. The result, the error with its stack trace and the history of the steps come from that run. An execution that waits goes on after a restart with `--state`. A workflow cannot reach anything outside of itself: there are no HTTP requests, connectors or callbacks.

The endpoints are `/_simulator/providers/gcp/workflows/v1/` and `/_simulator/providers/gcp/workflowexecutions/v1/`. Names, members and states follow the discovery documents of [`workflows.v1`](https://workflows.googleapis.com/$discovery/rest?version=v1), revision 20261026, and [`workflowexecutions.v1`](https://workflowexecutions.googleapis.com/$discovery/rest?version=v1), revision 20261214. The language follows the [syntax](https://docs.cloud.google.com/workflows/docs/reference/syntax) and the [standard library](https://docs.cloud.google.com/workflows/docs/reference/stdlib/overview) of Workflows.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`projects.locations.workflows.create`](https://docs.cloud.google.com/workflows/docs/reference/rest/v1/projects.locations.workflows/create) | `workflows.workflows.create` |
| [`projects.locations.workflows.get`](https://docs.cloud.google.com/workflows/docs/reference/rest/v1/projects.locations.workflows/get), also with `revisionId` | `workflows.workflows.get` |
| [`projects.locations.workflows.list`](https://docs.cloud.google.com/workflows/docs/reference/rest/v1/projects.locations.workflows/list) | `workflows.workflows.list` |
| [`projects.locations.workflows.patch`](https://docs.cloud.google.com/workflows/docs/reference/rest/v1/projects.locations.workflows/patch) | `workflows.workflows.update` |
| [`projects.locations.workflows.delete`](https://docs.cloud.google.com/workflows/docs/reference/rest/v1/projects.locations.workflows/delete) | `workflows.workflows.delete` |
| [`projects.locations.workflows.listRevisions`](https://docs.cloud.google.com/workflows/docs/reference/rest/v1/projects.locations.workflows/listRevisions) | `workflows.workflows.listRevision` |
| `projects.locations.operations.get`, `list` | `workflows.operations.get`, `list` |
| `projects.locations.get`, `list` | `workflows.locations.get`, `list` |
| [`projects.locations.workflows.executions.create`](https://docs.cloud.google.com/workflows/docs/reference/executions/rest/v1/projects.locations.workflows.executions/create) | `workflows.executions.create` |
| [`projects.locations.workflows.executions.get`](https://docs.cloud.google.com/workflows/docs/reference/executions/rest/v1/projects.locations.workflows.executions/get), [`list`](https://docs.cloud.google.com/workflows/docs/reference/executions/rest/v1/projects.locations.workflows.executions/list) | `workflows.executions.get`, `list` |
| [`projects.locations.workflows.executions.cancel`](https://docs.cloud.google.com/workflows/docs/reference/executions/rest/v1/projects.locations.workflows.executions/cancel), [`deleteExecutionHistory`](https://docs.cloud.google.com/workflows/docs/reference/executions/rest/v1/projects.locations.workflows.executions/deleteExecutionHistory) | `workflows.executions.cancel` |
| [`projects.locations.workflows.executions.stepEntries.get`](https://docs.cloud.google.com/workflows/docs/reference/executions/rest/v1/projects.locations.workflows.executions.stepEntries/get), [`list`](https://docs.cloud.google.com/workflows/docs/reference/executions/rest/v1/projects.locations.workflows.executions.stepEntries/list) | `workflows.stepEntries.get`, `list` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the resource. The locations are `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.

## Deploy and run a workflow

`POST projects/PROJECT/locations/us-central1/workflows?workflowId=greet` takes the source as a text:

```json
{"sourceContents": "main:\n  params: [args]\n  steps:\n    - pause:\n        call: sys.sleep\n        args: {seconds: 2}\n    - done:\n        return: ${\"Hello \" + args.name}\n"}
```

- The reply is an operation that is already done. If the source cannot be built, the reply is `400 INVALID_ARGUMENT` with the step and the reason, and nothing is stored. That is a choice of the simulator; the reference describes an operation as the only reply.
- A change of `sourceContents` or `userEnvVars` makes a new revision, such as `000002-3f1`. An execution keeps the revision with which it was created.
- `patch` without `updateMask` changes all fields: `description`, `labels`, `sourceContents`, `callLogLevel`, `executionHistoryLevel` and `userEnvVars`.
- `delete` also deletes the executions and stops the ones that run.

`POST projects/PROJECT/locations/us-central1/workflows/greet/executions` with `{"argument": "{\"name\": \"Ada\"}"}` starts an execution. `argument` and `result` are JSON texts. A change in a local bucket can start one too: see [Eventarc](gcp-eventarc.md).

- An execution is `ACTIVE` and ends as `SUCCEEDED`, `FAILED` or `CANCELLED`. When 10 executions are active, the next ones are `QUEUED`, the oldest first. With `disableConcurrencyQuotaOverflowBuffering` they are refused with `429 RESOURCE_EXHAUSTED` instead.
- `executions.cancel` ends an execution at once. One that has ended returns `400 FAILED_PRECONDITION`.
- `executions.list` returns the basic view by default and `executions.get` the full one, as in the reference. `filter` and `orderBy` are refused.
- The [step entries](https://docs.cloud.google.com/workflows/docs/debug-steps) show each step with its state, times, parent, neighbors and exception. The first 1,000 steps of an execution are kept.

## The language

| Part | Served |
| --- | --- |
| Steps | `assign`, `call`, `switch`, `for` with `in` or `range`, `parallel` with `branches` or `for`, `try` with `retry` and `except`, `raise`, `return`, `next`, nested `steps` |
| Subworkflows | Named parameters with defaults, positional arguments, calls from expressions, recursion up to 20 calls |
| Expressions | `+ - * / // %`, comparisons, `and or not in`, `.` and `[]`, literals, functions that do not wait |
| Functions | `default` `double` `get_type` `if` `int` `keys` `len` `string`, and all functions of `base64` `hash` `json` `list` `map` `math` `retry` `text` `time` `uuid` |
| `sys` | `get_env` `log` `now` `sleep` `sleep_until` |
| `http` | Only `default_retry_predicate` and `default_retry_predicate_non_idempotent` |

What the documentation leaves open, and what the simulator does:

- **Errors of the source.** An unknown step, variable, function or argument, a jump into a loop and an assignment to a variable of the outer scope in a parallel step without `shared` are refused when the workflow is deployed.
- **YAML.** Anchors, aliases, repeated keys and more than one document are refused.
- **Numbers.** Integers have 64 bits. A result that does not fit raises `OverflowError`.
- **Characters.** `text.encode` and `text.decode` know UTF-8, US-ASCII and ISO-8859-1.
- **`sys.now`** returns the time at which the execution began or its last wait ended. It does not move between two waits.
- **`sys.log`** checks its arguments and keeps nothing, because the simulator has no Cloud Logging for workflows. For the same reason `callLogLevel` can only be `LOG_NONE`.
- **Parallel steps** take turns: a branch runs until it waits. Their results do not depend on chance.
- **`GOOGLE_CLOUD_SERVICE_ACCOUNT_NAME`** is not set.

## Waits and restarts

An execution stores the time at which each of its waits ended. After a stop of the simulator it runs again from its beginning without any effect, passes the waits that ended with their stored times, and goes on with the wait in which it was. The random values, the times of the steps and the results of the steps before stay the same. A wait whose time came while the simulator was off ends at once. If ten runs in a row stop before their next wait, the execution fails.

## Limits

| Item | Limit |
| --- | --- |
| Source of a workflow, expression | 128 KiB, 400 characters |
| Variables and arguments of an execution, one string | 512 KiB, 256 KiB |
| Steps of an execution, calls in one another | 100,000, 20 |
| Assignments of a step, conditions of a `switch` | 50, 50 |
| Branches of a step, parallel steps in one another, branches and iterations at once, unhandled exceptions in them | 10, 2, 20, 100 |
| Time of an execution | One year |
| Environment variables, one with its name | 20, 4 KiB |
| Active executions; queued ones; bytes of their arguments | 10; 100; 8 MiB |
| Computation of an execution | A fixed budget of work, which takes a few seconds of one processor, and 60 seconds in all without the waits. An execution that needs more fails with `ResourceLimitError` |
| A wait | At least 0.1 seconds. After 100 waits of an execution, at least 1 second |
| Parameters of a subworkflow | 50 |
| Values of the steps that run, before a variable has them | 1 MiB |
| Workflows, revisions of one, bytes of all sources and environment variables | 100, 20, 4 MiB |
| Executions that ended | The 200 that ended last, 16 MiB in all with their history |
| Operations | The newest 50 |

The rows down to the environment variables are the [limits of Workflows](https://docs.cloud.google.com/workflows/quotas). The others belong to the simulator. An execution that goes over a limit fails, and `try` does not catch that.

## What is refused

- `http.get`, `http.post` and the other requests, `googleapis.*`, `events.*` and `experimental.*`, when the workflow is deployed.
- `serviceAccount`, `cryptoKeyName` and `tags` of a workflow. A workflow that runs without one reaches no other service, so it needs no identity.
- `callLogLevel` other than `LOG_NONE`, and `EXECUTION_HISTORY_DETAILED`.
- `executions.exportData`, `executions.callbacks.list`, `workflows.triggerPubsubExecution` and `operations.delete` return `501 UNIMPLEMENTED`.

A member that the simulator does not read returns `400 INVALID_ARGUMENT` with its path.

## Reference

The project owner can send the same requests from the [API reference](/_simulator/docs/gcp-workflows.html). There is no console page.
