# Amazon Bedrock AgentCore

The simulator serves the Amazon Bedrock AgentCore control plane for agent runtimes, their versions and endpoints, workload identities and the default token vault, and runs agents that are deployed as a Python ZIP package. Each team runs its own process, SQLite database and token authority. The wire protocol is that of the pinned botocore 1.41.6 `bedrock-agentcore-control` and `bedrock-agentcore` models (REST JSON, both with the signing name `bedrock-agentcore`; no path of one matches the other).

The simulator pulls no container image and starts no microVM. A runtime with a container image is stored, but it cannot be invoked. Every other operation of both models answers HTTP 501 `UnknownOperationException`.

## Sources read

These sources were read on 2026-12-13, and those of the data plane on 2026-12-23:
- The pinned botocore 1.41.6 `bedrock-agentcore-control` and `bedrock-agentcore` models.
- The AWS service authorization reference for AgentCore (`https://servicereference.us-east-1.amazonaws.com/v1/bedrock-agentcore/bedrock-agentcore.json`).
- These pages of the AgentCore documentation:
  - "AgentCore Runtime versioning and endpoints".
  - "Quotas for Amazon Bedrock AgentCore".
  - The control API reference pages of CreateAgentRuntime, UpdateAgentRuntime, DeleteAgentRuntime, CreateAgentRuntimeEndpoint, GetAgentRuntime and ListAgentRuntimes.
  - "Common Errors".
  - The runtime OAuth page about workload identities.
  - The runtime session pages, the lifecycle settings, the direct code deployment page and its troubleshooting page, the HTTP protocol contract and the runtime permissions page.
  - The data-plane API reference pages of InvokeAgentRuntime and StopRuntimeSession.

## Agent runtimes and versions

**Create.** CreateAgentRuntime stores version 1 of the runtime, a DEFAULT endpoint on it and a workload identity. The versioning page says "When you create an AgentCore Runtime, AgentCore Runtime automatically creates version 1". The runtime OAuth page says a workload identity "is created automatically for your runtime".

**Identifiers and ARNs.**
- The runtime ID is the name, a hyphen and 10 random lower-case letters and digits, matching the model's `AgentRuntimeId` pattern.
- The runtime ARN is `arn:aws:bedrock-agentcore:<region>:<account>:runtime/<id>`, the format of the authorization reference.
- The workload identity is named after the runtime ID (the documentation says only that its name contains the agent name). It lives in the default directory, so GetWorkloadIdentity and ListWorkloadIdentities show it.

**Update.** Each UpdateAgentRuntime stores the next version with the complete configuration it was given. The versioning page says "Each update to the AgentCore Runtime creates a new version" and "Versions are immutable once created". GetAgentRuntime returns the latest version, or the one named in `version`. ListAgentRuntimes returns the latest version of each runtime in creation order. ListAgentRuntimeVersions returns every version, newest first.

**Code.** For a version with `codeConfiguration`, CreateAgentRuntime and UpdateAgentRuntime read the ZIP package from the native Amazon S3 store with the permissions of the execution role and keep it with the version, so a later change of the object does not change the version. All packages together take at most 64 MiB.
- The deployment fails when the package cannot be read, breaks a limit of the simulator, lacks the file of `entryPoint` or does not fit into the 64 MiB. The request itself is still accepted; "States" says how it ends. The code of a failed version is never read again: correct the problem and update the runtime.
- A version made before the simulator ran agents has no code yet. It reads the package at its first invocation and keeps it from then on.
- AWS also needs `s3:GetObject` on the package for the caller of CreateAgentRuntime and UpdateAgentRuntime ([Troubleshooting direct code deployment](https://docs.aws.amazon.com/bedrock-agentcore/latest/devguide/runtime-code-deploy-common-issues.html)). The simulator does not check the caller for it, so a request that AWS denies for this reason is accepted here.

**Stored configuration.** The artifact, role, network, JWT authorizer, request header allowlist, protocol, lifecycle and environment variables are stored and returned; "Invocations and sessions" says which of them an invocation uses:
- `agentRuntimeArtifact` takes exactly one of `containerConfiguration` and `codeConfiguration`, as the model's union requires.
- `networkModeConfig` is required for VPC and refused for PUBLIC. Subnets and security groups are not checked against Amazon EC2.
- `lifecycleConfiguration` defaults to `idleRuntimeSessionTimeout` 900 and `maxLifetime` 28800, the quotas page's defaults of 15 minutes and 8 hours.
- No text member may contain U+0000.

**States.** A new runtime is CREATING and an updated one UPDATING. Two seconds later, the simulator's chosen time, it is READY, or CREATE_FAILED or UPDATE_FAILED when its code could not be deployed; the state is evaluated on read against the engine clock. A runtime that is CREATING or UPDATING cannot be updated or deleted (ConflictException). A failed one can: an update stores the next version. The version of a runtime that cannot run for another reason, such as a container image, is READY.

**Delete.** DeleteAgentRuntime removes every version, every endpoint and the runtime's workload identity at once; the answer reports DELETING. The authorization reference lists DeleteAgentRuntimeEndpoint and DeleteWorkloadIdentity as its dependent actions. The pinned model's DeleteAgentRuntime has no version member, so a single version cannot be deleted.

Runtime names are unique per Region, and a repeated name is ConflictException.

## Endpoints

**DEFAULT.** The DEFAULT endpoint is created with the runtime and moves to every new version. The versioning page says "When you update an AgentCore Runtime, the DEFAULT endpoint is automatically updated to point to the new version". DEFAULT cannot be created, deleted or pinned to an older version (ValidationException). Whether AWS allows deleting it is not documented.

**Other endpoints.** Another endpoint points at the version named in `agentRuntimeVersion`, or at the latest version when it is omitted. It stays there until UpdateAgentRuntimeEndpoint moves it, as the versioning page shows with a PROD endpoint that stays on V2. The endpoint ARN is `runtime/<id>/runtime-endpoint/<name>`. Endpoint names are unique per runtime.

**States.** A new endpoint is CREATING and a moved one UPDATING; two seconds later it is READY. When the code of a new version could not be deployed, the DEFAULT endpoint ends as CREATE_FAILED or UPDATE_FAILED with that version. While an endpoint is not READY:
- `liveVersion` is the last version that was READY on the endpoint, and it keeps serving new sessions. It is absent when there was none; an invocation is then RuntimeClientError.
- `targetVersion` is the version the endpoint moves to, or failed to move to.

GetAgentRuntimeEndpoint returns a `failureReason` for a failed endpoint, and also for a READY one when the simulator can never run its version. GetAgentRuntime has no such member in the pinned model.

An endpoint cannot change while it is CREATING or UPDATING, and it can point only at a READY version (ConflictException otherwise). A version that does not exist is ResourceNotFoundException.

## Invocations and sessions

| Operation | Checks |
| --- | --- |
| [InvokeAgentRuntime](https://docs.aws.amazon.com/bedrock-agentcore/latest/APIReference/API_InvokeAgentRuntime.html) | `bedrock-agentcore:InvokeAgentRuntime` on the runtime and on the endpoint |
| [StopRuntimeSession](https://docs.aws.amazon.com/bedrock-agentcore/latest/APIReference/API_StopRuntimeSession.html) | `bedrock-agentcore:StopRuntimeSession` on the runtime and on the endpoint |

**What runs.** The Python file of `entryPoint` runs as `__main__` in the contained interpreter of the native Lambda functions. That is CPython 3.12, whichever `PYTHON_3_x` the version names. The real service sends the request to a web server in the agent, usually the one of the `bedrock_agentcore` package. The sandbox has no sockets, so the simulator supplies a small module under that name:

```python
from bedrock_agentcore.runtime import BedrockAgentCoreApp

app = BedrockAgentCoreApp()

@app.entrypoint
def invoke(payload, context):
    return {"answer": payload["prompt"], "session": context.session_id}

if __name__ == "__main__":
    app.run()
```

`app.run()` calls the entrypoint once, with the JSON payload and, when its second parameter is named `context`, the context. The returned value is the `application/json` answer. The module has:
- `BedrockAgentCoreApp` with `entrypoint` (sync or async functions), `ping`, `run`, `get_current_ping_status` and `logger`.
- `RequestContext` with `session_id`, `BedrockAgentCoreContext` with the session and request IDs, and `PingStatus`.

**What cannot run.** These answer RuntimeClientError (HTTP 424) with the reason:
- A version with `containerConfiguration`, network mode VPC, protocol MCP or A2A, an inbound JWT authorizer or a request header allowlist.
- An `entryPoint` of more than one item, such as `opentelemetry-instrument`, or environment variables over 4 KiB.
- A runtime whose first deployment failed. A package may hold nothing but Python sources, `requirements.txt` and `*.dist-info` metadata. Dependencies with compiled code cannot run.
- A payload that is not JSON.
- An agent that raises an error, ends without `app.run()`, starts its own web server, calls `asyncio.run`, or returns a generator (streaming) or a value JSON cannot carry. The agent's own error text is in this answer only.

These answer ValidationException: `runtimeUserId`, the MCP and tracing members, a content type other than `application/json` or `application/octet-stream`, an Accept header without JSON, and a version number as `qualifier` (the current API reference takes an endpoint name only). Websocket handlers, middleware, async task tracking and workload access tokens do not exist.

**Limits of the simulator.** A payload holds 256 KiB. A request takes at most 30 seconds, the start of the interpreter and the wait for a sandbox included, and the agent gets 128 MiB of memory. Two sandboxes serve agents, App Runner requests and Lambda functions together. A package has at most 256 KiB, 63 entries and 1 MiB unzipped.

An answer shares 256 KiB of standard output with everything the agent prints there; standard error has its own 256 KiB. The answer crosses the sandbox as JSON text inside an ASCII JSON string. An ASCII character of that text takes one byte, a double quote or a backslash two, and any other character six, or twelve outside the Basic Multilingual Plane. An answer of Japanese text therefore holds about 127 KiB of UTF-8 when the agent prints nothing.

**Role.** The execution role must trust `bedrock-agentcore.amazonaws.com` in a statement without a condition. The trust policy of the AWS documentation has `aws:SourceAccount` and `aws:SourceArn` conditions; CreateRole and UpdateAssumeRolePolicy of the simulator refuse that whole policy with MalformedPolicyDocument. This one works:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": {"Service": "bedrock-agentcore.amazonaws.com"},
      "Action": "sts:AssumeRole"
    }
  ]
}
```

The role needs `s3:GetObject` on the package, or `s3:GetObjectVersion` with `versionId`. The agent acts as this role and reaches AWS only through the `boto3` subset of native Lambda functions: S3 GetObject, PutObject and DeleteObject, and SSM GetParameter and GetParameters.

**Sessions.**
- A session belongs to an endpoint and starts with the first request that names its `runtimeSessionId` (33 to 256 characters; a new ID when none is given).
- It keeps the version it started with, also after the endpoint has moved.
- It ends `idleRuntimeSessionTimeout` after its last request, `maxLifetime` after its start, by StopRuntimeSession or with its endpoint. When the ping function answers HealthyBusy after the request, it stays until `maxLifetime`.
- **Every request starts a new interpreter.** What the agent keeps in memory or in files does not reach the next request of the session. On AWS it would, because a session has its own microVM.
- StopRuntimeSession also stops the running requests of the session. A session that does not exist is ResourceNotFoundException. A repeated `clientToken` changes nothing.
- At most 5,000 sessions are active in us-east-1 and us-west-2 and 2,500 in every other Region, the documented quotas (ServiceQuotaExceededException).

**Nothing is kept.** The simulator stores and logs no payload, no answer and no output of an agent. It writes no Amazon CloudWatch logs.

## Quotas, lists and client tokens

**Quotas.** The quotas page lists 1000 agents per account, 1000 versions per agent and 10 endpoints per agent. The simulator counts agents across all Regions of the account and counts DEFAULT among the endpoints. Over a quota the answer is ServiceQuotaExceededException with HTTP 402, as the API reference lists.

**Lists.** Lists default to 10 items, the simulator's choice; `maxResults` takes 1 to 100. `nextToken` continues a list, and a token that is not one the list returned is ValidationException.

**Client tokens.** A `clientToken` repeated within 1 hour (the simulator's lifetime) with the same request returns the first answer and changes nothing. With other parameters it is ConflictException. The next accepted write purges tokens older than that same hour.

## Authorization and errors

The IAM actions come from the service authorization reference:

| Operation | Checks |
| --- | --- |
| CreateAgentRuntime | `CreateAgentRuntime` on the new runtime, `CreateAgentRuntimeEndpoint` on its DEFAULT endpoint, `iam:PassRole` on `roleArn`, `TagResource` on the runtime when tags are given |
| UpdateAgentRuntime | `iam:PassRole` on `roleArn`, then `UpdateAgentRuntime` |
| DeleteAgentRuntime | `DeleteAgentRuntime`, then `DeleteAgentRuntimeEndpoint` on each endpoint and `DeleteWorkloadIdentity` on the runtime's identity |
| GetAgentRuntime | `GetAgentRuntime` on the runtime |
| ListAgentRuntimes, ListAgentRuntimeVersions, ListAgentRuntimeEndpoints | their action on `*` (the reference names no resource) |
| CreateAgentRuntimeEndpoint | the action on the runtime, `TagResource` on the new endpoint when tags are given |
| GetAgentRuntimeEndpoint, UpdateAgentRuntimeEndpoint, DeleteAgentRuntimeEndpoint | the action on the runtime and on the endpoint |
| TagResource, UntagResource, ListTagsForResource | the action on the runtime or endpoint ARN; workload identity and token vault ARNs keep the catalog's tagging |

A few dependent actions in the reference are not checked, or are checked against what was read before the write:
- `PassCapacityProvider` and `iam:PassWorkloadIdentityTemplate` apply to members the pinned model does not have, so they are not checked.
- DeleteAgentRuntime reads its endpoints and identity before the write and compares them inside it. If they changed in between, the answer is ConflictException.
- `iam:PassedToService` and the other condition keys are not evaluated.

A denial is AccessDeniedException with HTTP 403, as "Common Errors" and each operation page list, whether or not the resource exists. The other statuses come from the API reference:
- ConflictException 409.
- ResourceNotFoundException 404.
- ServiceQuotaExceededException 402.
- ValidationException 400.

ListAgentRuntimeEndpoints models no ResourceNotFoundException, so a missing runtime is ValidationException there.

## Not implemented

These parts of the runtime are not implemented:
- Agents in containers, streaming answers, WebSocket, MCP and A2A.
- State of an agent that lasts through its session.
- The runtime's inbound JWT authorizer and outbound workload access tokens.

These features answer HTTP 501:
- Gateways and targets.
- Memories.
- Browsers and code interpreters.
- Evaluations and policy engines.
- API key and OAuth2 credential providers.

## Verification

- Native Go tests are in `internal/aws/catalog/agentcore_test.go`, `agentcore_boundaries_test.go`, `agentcore_lifecycle_test.go` and `agentcore_sessions_test.go`.
- The boto3 catalog fixtures are `bedrock-agentcore-control.json` and `bedrock-agentcore.json` in `test/e2e/catalog_fixtures`; the second runs an agent in the real interpreter. They are run by `test/e2e/aws_catalog_fixtures.py`.
- The console helper test is `tools/console/test/agentcore-runtimes.test.mjs`.
- The finite model is `formal/AgentCoreRuntimeLifecycle.tla`.
- `test/e2e/agentcore_runtimes.py` is run by hand; no CI step runs it.
