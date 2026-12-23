# Amazon Bedrock AgentCore

The simulator serves the Amazon Bedrock AgentCore control plane for agent runtimes, their versions and endpoints, workload identities and the default token vault. Each team runs its own process, SQLite database and token authority. The wire protocol is the pinned botocore 1.41.6 `bedrock-agentcore-control` model (REST JSON, signing name `bedrock-agentcore`).

No agent is run. The simulator pulls no container image, reads no code from Amazon S3 and starts no microVM, so no runtime session ever exists. The data-plane model `bedrock-agentcore` (InvokeAgentRuntime, StopRuntimeSession, browser and code interpreter sessions, workload access tokens) is not served; its paths do not match any served operation. Every other operation of the control-plane model answers HTTP 501 `UnknownOperationException`.

## Sources read

These sources were read on 2026-12-13:
- The pinned botocore 1.41.6 `bedrock-agentcore-control` and `bedrock-agentcore` models.
- The AWS service authorization reference for AgentCore (`https://servicereference.us-east-1.amazonaws.com/v1/bedrock-agentcore/bedrock-agentcore.json`).
- These pages of the AgentCore documentation:
  - "AgentCore Runtime versioning and endpoints".
  - "Quotas for Amazon Bedrock AgentCore".
  - The control API reference pages of CreateAgentRuntime, UpdateAgentRuntime, DeleteAgentRuntime, CreateAgentRuntimeEndpoint, GetAgentRuntime and ListAgentRuntimes.
  - "Common Errors".
  - The runtime OAuth page about workload identities.
  - The runtime session pages.

## Agent runtimes and versions

**Create.** CreateAgentRuntime stores version 1 of the runtime, a DEFAULT endpoint on it and a workload identity. The versioning page says "When you create an AgentCore Runtime, AgentCore Runtime automatically creates version 1". The runtime OAuth page says a workload identity "is created automatically for your runtime".

**Identifiers and ARNs.**
- The runtime ID is the name, a hyphen and 10 random lower-case letters and digits, matching the model's `AgentRuntimeId` pattern.
- The runtime ARN is `arn:aws:bedrock-agentcore:<region>:<account>:runtime/<id>`, the format of the authorization reference.
- The workload identity is named after the runtime ID (the documentation says only that its name contains the agent name). It lives in the default directory, so GetWorkloadIdentity and ListWorkloadIdentities show it.

**Update.** Each UpdateAgentRuntime stores the next version with the complete configuration it was given. The versioning page says "Each update to the AgentCore Runtime creates a new version" and "Versions are immutable once created". GetAgentRuntime returns the latest version, or the one named in `version`. ListAgentRuntimes returns the latest version of each runtime in creation order. ListAgentRuntimeVersions returns every version, newest first.

**Stored configuration, not used.** The artifact, role, network, JWT authorizer, request header allowlist, protocol, lifecycle and environment variables are stored and returned, never used:
- `agentRuntimeArtifact` takes exactly one of `containerConfiguration` and `codeConfiguration`, as the model's union requires.
- `networkModeConfig` is required for VPC and refused for PUBLIC. Subnets and security groups are not checked against Amazon EC2.
- `lifecycleConfiguration` defaults to `idleRuntimeSessionTimeout` 900 and `maxLifetime` 28800, the quotas page's defaults of 15 minutes and 8 hours.
- No text member may contain U+0000.

**States.** A new runtime is CREATING and an updated one UPDATING. Two seconds later, the simulator's chosen time, it is READY; the state is evaluated on read against the engine clock. CREATE_FAILED, UPDATE_FAILED and `failureReason` are never produced. Updating or deleting a runtime whose latest version is not READY is ConflictException.

**Delete.** DeleteAgentRuntime removes every version, every endpoint and the runtime's workload identity at once; the answer reports DELETING. The authorization reference lists DeleteAgentRuntimeEndpoint and DeleteWorkloadIdentity as its dependent actions. The pinned model's DeleteAgentRuntime has no version member, so a single version cannot be deleted.

Runtime names are unique per Region, and a repeated name is ConflictException.

## Endpoints

**DEFAULT.** The DEFAULT endpoint is created with the runtime and moves to every new version. The versioning page says "When you update an AgentCore Runtime, the DEFAULT endpoint is automatically updated to point to the new version". DEFAULT cannot be created, deleted or pinned to an older version (ValidationException). Whether AWS allows deleting it is not documented.

**Other endpoints.** Another endpoint points at the version named in `agentRuntimeVersion`, or at the latest version when it is omitted. It stays there until UpdateAgentRuntimeEndpoint moves it, as the versioning page shows with a PROD endpoint that stays on V2. The endpoint ARN is `runtime/<id>/runtime-endpoint/<name>`. Endpoint names are unique per runtime.

**States.** A new endpoint is CREATING and a moved one UPDATING; two seconds later it is READY. Before then:
- `liveVersion` is the version the endpoint served when its last change settled (absent while it is first created).
- `targetVersion` is the version it moves to.

An endpoint change needs the endpoint and the chosen version READY (ConflictException otherwise). A version that does not exist is ResourceNotFoundException.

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

These parts of the issue's scope are not implemented:
- Runtime sessions and InvokeAgentRuntime. They need the agent's own container or code to run, and the simulator has no such backend.
- StopRuntimeSession. There is no session to stop.
- The runtime's inbound JWT authorizer and outbound workload access tokens.

These control-plane features answer HTTP 501:
- Gateways and targets.
- Memories.
- Browsers and code interpreters.
- Evaluations and policy engines.
- API key and OAuth2 credential providers.

## Verification

- Native Go tests are in `internal/aws/catalog/agentcore_test.go`, `agentcore_boundaries_test.go` and `agentcore_lifecycle_test.go`.
- The boto3 catalog fixture is `test/e2e/catalog_fixtures/bedrock-agentcore-control.json`, run by `test/e2e/aws_catalog_fixtures.py`.
- The console helper test is `tools/console/test/agentcore-runtimes.test.mjs`.
- The finite model is `formal/AgentCoreRuntimeLifecycle.tla`.
- `test/e2e/agentcore_runtimes.py` is run by hand; no CI step runs it.
