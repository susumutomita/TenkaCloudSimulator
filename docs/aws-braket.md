# Amazon Braket devices and quantum tasks

The simulator serves the Amazon Braket REST JSON API (pinned botocore 1.41.6) for spending limits, one local device and quantum tasks. Each team runs its own process, SQLite database and token authority; quantum tasks are kept per Region and survive a restart. The console, Scalar and the SDK use the same HTTP API.

**What the device is.** The device catalog holds one device: the simulator's own state-vector backend, served under the ARN of the on-demand simulator SV1 (`arn:aws:braket:::device/quantum-simulator/amazon/sv1`) so that code written for SV1 runs unchanged. It is not AWS's SV1. It computes the exact state vector of the circuit and samples the shots with a generator seeded from the task ARN, so a task's measurements are reproducible. Its `deviceCapabilities` describe what it actually runs, not SV1's capabilities.

The state vector was checked against the Amazon Braket default simulator (`amazon-braket-default-simulator` 1.43.2): `internal/aws/catalog/testdata/braket_reference.json` holds the probabilities that simulator computed for 20 random programs over every supported gate, and a Go test compares them to 1e-9. During development the official Amazon Braket SDK (`amazon-braket-sdk` 1.128.2) ran a circuit through `AwsDevice(SV1)` against the built binary: it parsed the device capabilities, created the task, read `results.json` from local S3 and parsed it as a `GateModelTaskResult`. That SDK run is not part of CI.

## Operations

| Operation | Behaviour |
| --- | --- |
| [GetDevice](https://docs.aws.amazon.com/braket/latest/APIReference/API_GetDevice.html) | SV1's ARN in `us-east-1` and `us-west-2` (the simulator Regions that the developer guide page "Amazon Braket supported regions and devices" lists for SV1): `deviceName` SV1, `providerName` Amazon Braket, `SIMULATOR`, `ONLINE`, and capabilities in the `braket.device_schema.simulators.gate_model_simulator_device_capabilities` v1 schema. Every other ARN, and SV1 in the other simulator Regions, is `ResourceNotFoundException` (404). |
| [SearchDevices](https://docs.aws.amazon.com/braket/latest/APIReference/API_SearchDevices.html) | Lists SV1 in those Regions, nothing elsewhere. Only the `deviceArn` filter is accepted, as the pinned model documents ("Only deviceArn filter name is currently supported"). |
| [CreateQuantumTask](https://docs.aws.amazon.com/braket/latest/APIReference/API_CreateQuantumTask.html) | Validates the program, simulates it outside any transaction, then writes the result file and stores the task in one transaction. Answers HTTP 201 with `quantumTaskArn` (`arn:aws:braket:<region>:<account>:quantum-task/<uuid>`). |
| [GetQuantumTask](https://docs.aws.amazon.com/braket/latest/APIReference/API_GetQuantumTask.html) | By the exact task ARN of the Region. With `additionalAttributeNames` `QueueInfo`, returns `queue` QUANTUM_TASKS_QUEUE, `queuePriority` Normal, `position` "None" and the message that the Braket SDK's `AwsQuantumTask.queue_position` documents for a COMPLETED task. The SDK always asks for QueueInfo. |
| [SearchQuantumTasks](https://docs.aws.amazon.com/braket/latest/APIReference/API_SearchQuantumTasks.html) | Filters `quantumTaskArn`, `deviceArn`, `jobArn`, `status` (the names the pinned model lists) with `EQUAL` (any of the values), and `createdAt` with `LT`, `LTE`, `EQUAL`, `GT`, `GTE` or `BETWEEN` on RFC 3339 values. Several filters must all match. Creation order, 100 per page unless `maxResults` says otherwise, `nextToken` bound to the Region and the filters. |
| [CancelQuantumTask](https://docs.aws.amazon.com/braket/latest/APIReference/API_CancelQuantumTask.html) | A task is COMPLETED when CreateQuantumTask returns, so cancellation answers `ConflictException` (409). The guide page "Submitting quantum tasks to simulators" says tasks can be cancelled in the CREATED state, and on a best-effort basis in QUEUED; the reference does not state the answer for a finished task. |
| CreateSpendingLimit, SearchSpendingLimits, UpdateSpendingLimit, DeleteSpendingLimit | Unchanged stored records for QPUs; never enforced, and quantum tasks do not count against them. |
| TagResource, UntagResource, ListTagsForResource | Spending limits and quantum tasks by ARN. |

Hybrid jobs (CreateJob, GetJob, SearchJobs, CancelJob) return HTTP 501 `UnknownOperationException`. No QPU, DM1, TN1, analog Hamiltonian simulation, program set, reservation or cost is simulated.

### Programs

`action` must be one JSON object `{"braketSchemaHeader": {"name": "braket.ir.openqasm.program", "version": "1"}, "source": "..."}` without `inputs`. The OpenQASM 3 subset the local backend runs:

- `OPENQASM 3;` (or `3.0`) first; `//` comments.
- `qubit[n] name;` or `qubit name;` (at most 12 qubits in total) and `bit[n] name;`, before the first gate.
- Gates on indexed qubits (`q[0]`, or a one-qubit register by name): `i`, `h`, `x`, `y`, `z`, `s`, `si`, `t`, `ti`, `v`, `vi`, `rx(θ)`, `ry(θ)`, `rz(θ)`, `phaseshift(θ)`, `cnot`, `cy`, `cz`, `swap`, at most 10,000 gates. Angles are constant expressions of numbers, `pi` or `π`, unary minus, `+ - * /` and parentheses. The matrices are those of the Amazon Braket default simulator.
- `measure q[i];`, `measure q;`, `b[j] = measure q[i];` and `b = measure q;` (registers of equal size), after all gates, each qubit at most once. Without a measurement, every qubit is measured in index order.

Anything else is refused with `ValidationException` naming the construct: other gates (for example `iswap`), `include`, custom gates, physical qubits (`$0`), broadcasting over a register, gate modifiers, pragmas and result types, classical control, gates after a measurement, block comments, and `measure q -> b`.

### Results

The result file is `<outputS3KeyPrefix without a trailing slash>/<task id>/results.json` in `outputS3Bucket`, and `outputS3Directory` names its directory. The Braket SDK reads `<outputS3Directory>/results.json` (`AwsQuantumTask.RESULTS_FILENAME`). The directory layout under the prefix is the simulator's choice. The file is a `braket.task_result.gate_model_task_result` v1 document with `measurements` (one list of bits per shot, in `measuredQubits` order, qubit 0 first), `measuredQubits`, `taskMetadata` (`braket.task_result.task_metadata` v1: `id`, `shots`, `deviceId`, `status`, `createdAt`, `endedAt`) and `additionalMetadata.action` (the submitted program). The bucket must exist in the request's Region of the local S3 store. Braket writes the file itself, so no S3 permission of the caller is evaluated. A missing bucket, a bucket of another Region or an invalid key is `ValidationException`, and nothing is stored. The developer guide's "amazon-braket-" bucket naming page could not be read (its body was empty when fetched), so no bucket name prefix is required.

## Refused input

`ValidationException` (400), with nothing stored:

- `shots` 0 (SV1 needs result types for zero shots; none are supported here) or above 50,000. The page "Amazon Braket Quotas" says: "The maximum number of shots per task allowed for SV1, DM1, and Rigetti devices is 50,000."
- An action other than an OpenQASM program version 1, with `inputs`, larger than the documented 5MB ("The Amazon Braket quantum task action is limited to 5MB in size."), or not one JSON object.
- `deviceParameters` that are not one JSON object or name a schema other than `braket.device_schema.simulators.gate_model_simulator_device_parameters`. Accepted parameters are stored and echoed (`"{}"` when omitted, a simulator choice); the backend takes the qubit count from the program.
- Rules from the CreateQuantumTask reference: `outputS3KeyPrefix` containing `../`, `./` or any of `{}[]<>\|^~`%#"`. A bucket name that is not a valid S3 bucket name, control characters in any stored text, a result key over 1,024 bytes, and more than 50 tags are also refused.
- `jobToken`, `associations` (reservations) and `experimentalCapabilities` `ALL`. `NONE` is accepted.
- Another device, or a Region where the simulator does not serve SV1.
- A `clientToken` replayed within 24 hours with a different request (the real error is not documented). The same request replayed returns the first task ARN without running again.

## Authorization

The actions come from the service authorization reference (`https://servicereference.us-east-1.amazonaws.com/v1/braket/braket.json`) and are checked before any lookup or simulation:

- CreateQuantumTask: `braket:CreateQuantumTask` on the device ARN and on the new quantum-task ARN, and `braket:TagResource` on the task ARN only when `tags` are sent.
- GetDevice uses the device ARN, GetQuantumTask and CancelQuantumTask the task ARN, SearchDevices and SearchQuantumTasks `*`.

A denied caller gets `AccessDeniedException` (403, as the reference pages and "Common Error Types" list it) whether or not the task exists.

## Limits

| Limit | Value | Source |
| --- | --- | --- |
| Shots per task | 1 to 50,000 | Quotas page (SV1 maximum); 0 not supported here |
| Action size | 5MB | Quotas page |
| Qubits | 12 | simulator limit (SV1 documents 34) |
| Gates per program | 10,000 | simulator limit |
| Tasks per Region | 1,000, `ServiceQuotaExceededException` (402) beyond | simulator limit |
| Task retention | 90 days after `createdAt`; expired tasks are not returned and are removed by the next CreateQuantumTask of the Region; result files stay in S3 | simulator choice (no documented retention found) |
| SearchQuantumTasks page | 100 by default, 1 to 100 | default is a simulator choice; the range is the model's |
| Client tokens | replayed for 24 hours | simulator choice |

The documented request-rate and concurrent-task quotas are not enforced. They could not be reached in any case, because a task finishes inside its create call. The statuses CREATED, QUEUED, RUNNING, FAILED, CANCELLING and CANCELLED never occur.

## Not verified

- The answer of CancelQuantumTask for a finished task (ConflictException here).
- The `outputS3Directory` layout under the prefix; whether real Braket requires bucket names to start with `amazon-braket-`.
- The error for a reused client token; the default `maxResults`; the order of SearchQuantumTasks; the retention of tasks.
- Which operators the real service accepts for the text filters (`EQUAL` only here).
- SV1's own gate list. The guide pages read show `cnot`, `h`, `iswap` and `rx` as examples; the local list is the backend's own.

## Console

Open **AWS service catalog** and select **Amazon Braket**. The panel **Devices and quantum tasks** shows the local SV1 device (status, qubits, shot range, gates) and every quantum task of the Region, following `nextToken`, with its result file. Each section has its own refresh and error. Tasks are created through the API. English and Japanese are supported.

## Checks

`go test -race ./internal/aws/catalog -run 'TestBraket'` covers:

- the state vector against the reference, the parser's accepted and refused programs, and seeded sampling;
- device wire shapes, task creation and the result file, refusals without side effects, and IAM allow, deny and explicit deny;
- Region isolation, restart, client-token replay, filters, paging and expiry over two periods;
- the cap, a refused result write after a partial write, storage faults at every driver operation of create, spending-limit rows of the previous release, 501 for jobs, and concurrent creates.

`go test ./internal/aws -run TestLocalBraketResult` covers the S3 bridge. `test/e2e/catalog_fixtures/braket.json` runs in `test/e2e/aws_catalog_fixtures.py`. `test/e2e/braket_quantum_tasks.py` drives the workflow through boto3 against the built binary, including a participant without permission and a restart. No CI step runs it, so it is run by hand. `formal/BraketQuantumTasks.tla` checks a finite model of authorization, device and Region scope, result files and the cap; a bounded model is not a proof of the implementation.
