# Claude Platform on AWS

The simulator implements [Claude Platform on AWS](https://docs.aws.amazon.com/claude-platform/latest/userguide/welcome.html) workspaces and files in each team's SQLite database. The standalone console, SDK and local API reference share that state across restarts. Inference is off by default. When enabled, **an operator-selected local model** answers under a mapped Claude model ID. This service makes no requests to Anthropic or AWS.

## Manage workspaces in the console

1. In the standalone AWS console, select a Region and search for **Claude Platform on AWS**. **Workspaces** initially lists active workspaces. Page through the list or include the default and archived workspaces.
2. Choose **Create workspace**, enter a name and optionally add tags. Open the workspace to read its ID and inspect the available model mappings. Listing models checks a separate permission and never sends a prompt.
3. Choose **Edit** to rename the workspace or change its tags. To compare with the SDK, use the same Region and exercise identity, then refresh the list after an SDK change.
4. To retire a workspace, choose **Archive** and confirm. **Archiving permanently removes all files in that workspace.** Its record stays visible when you include archived workspaces.

Use the SDK for files and for opt-in inference. The console has no prompt editor or file browser. The host-embedded console does not expose this page.

## Connect the SDK and API reference

Install the [official Python SDK](https://platform.claude.com/docs/en/build-with-claude/claude-platform-on-aws) with `pip install "anthropic[aws]"`. Set `base_url` explicitly to the simulator's address to keep requests local. Set `token` to your local exercise access token. Use dummy SigV4 credentials with an access key starting with `TCSIM`. These keys grant no permissions.

```python
from anthropic import AnthropicAWS

client = AnthropicAWS(base_url="http://127.0.0.1:4566", aws_region="us-west-2", workspace_id="wrkspc_unused",
                      aws_access_key="TCSIMLOCAL", aws_secret_key="dummy-local-only",
                      default_headers={"X-Simulator-Token": token})
workspace = client.organization.workspaces.create(name="practice", tags={"Environment": "test"})

client = client.with_options(workspace_id=workspace.id)
uploaded = client.files.upload(file=("notes.txt", b"hello", "text/plain"), expires_in_seconds=3600)
print(client.files.retrieve_metadata(uploaded.id).size_bytes)
```

The SDK needs a `workspace_id` when you construct it. Workspace management uses the path or the request body, so the initial ID is a placeholder. For files, messages and models, the SDK sends the selected ID in [`anthropic-workspace-id`](https://docs.aws.amazon.com/claude-platform/latest/userguide/workspaces.html).

Every operation requires the `anthropic-version` header. Workspace IDs must match `^wrkspc_[A-Za-z0-9]{1,64}$`.

After signing in, open the local Scalar reference at `/_simulator/docs/claude-platform.html`. For example, send `ListWorkspaces` with `X-Simulator-Region` set to `us-west-2` to see the workspace from the example. [AWS supports all commercial Regions](https://docs.aws.amazon.com/claude-platform/latest/userguide/prerequisites.html), subject to account opt-in. The local Regions are `us-east-1` (default), `us-west-2`, `ap-northeast-1` and `eu-west-1`. A Region header that conflicts with the SDK signing scope returns HTTP 400.

## Answer messages with a local model

Messages are off by default. To enable them, the operator chooses a local backend and maps a Claude model ID to one of its models when the simulator starts. This example requires [Ollama](https://ollama.com/) on the loopback interface with the selected model already installed.

```sh
./dist/tenkacloud-simulator --state ./practice.db --token-file ./simulator-token \
  --bedrock-runtime-backend ollama \
  --claude-platform-model claude-sonnet-4-6=llama3.2:1b
```

Mapped IDs must match `^claude-[a-z0-9-]{1,120}$`. Repeat `--claude-platform-model` for more model IDs. Supply the mappings again on restart. The process accepts at most 32 mappings across Claude Platform and Bedrock Runtime combined. The [flags for the backend, the timeout and the number of simultaneous requests](bedrock-runtime.md#start-it-with-ollama) are those of Bedrock Runtime, including the optional Apple helper. All services that use this backend share its slots.

```python
reply = client.messages.create(model="claude-sonnet-4-6", max_tokens=64,
                               messages=[{"role": "user", "content": "Say hello."}])
print(reply.content[0].text)
```

After the exercise, run `client.organization.workspaces.archive(workspace.id)` to archive the example workspace and remove its uploaded file.

The startup output and `display_name` in `client.models.list()` identify the local backend. A model listing reports configured mappings without checking backend health. A successful response includes the `X-Simulator-Inference` header and repeats the requested ID in `model`.

- Each request requires `model`, `max_tokens` (1 to 8,192) and `messages` (1 to 500). It can include `system` and `stream: false`. The local limit is 1 MiB per request.
- API version 2023-06-01 also accepts `temperature`, `top_p` and `top_k`. Version 2026-10-21 has no such parameters.
- The first and last messages must use the `user` role. Content can be a string or up to 64 text blocks.
- The local model supplies token counts.
- The simulator sorts mapped IDs alphabetically and reports each as `active`. The hosted API sorts by release date. Filtering only for `deprecated` or `retired` with `lifecycle[]` returns an empty page here.
- The simulator neither stores nor logs prompts and answers.

| Situation | Status and error type |
| --- | --- |
| Messages are not enabled | 501 `api_error` |
| The model ID is not mapped, or the backend does not have the model | 404 `not_found_error` |
| All slots are in use | 529 `overloaded_error` |
| The model does not finish in time | 504 `timeout_error` with `X-Should-Retry: false` |
| The backend is not reachable or fails | 500 `api_error` |

## Dependencies

- All operations require an exercise identity and the local IAM policy evaluator (#53). The simulator stores workspace records and files in SQLite. These operations take no execution role, bucket or event target.
- AWS uses [STS token exchange](https://docs.aws.amazon.com/claude-platform/latest/userguide/authentication.html) (#55). The local gateway uses the exercise token or console session instead. [CloudTrail logging](https://docs.aws.amazon.com/claude-platform/latest/userguide/monitoring.html) (#188) is outside this exercise.
- Only message generation requires a local model backend. The simulator shares its runtime with [Bedrock Runtime](bedrock-runtime.md) (#162). You can manage workspaces and files with the standalone binary alone.

## Operations

| Operation | HTTP request | IAM action |
| --- | --- | --- |
| [Create a workspace](https://platform.claude.com/docs/en/api/http/organization/workspaces/create) | POST /v1/organizations/workspaces | `CreateWorkspace` on `*` |
| [List workspaces](https://platform.claude.com/docs/en/api/http/organization/workspaces/list) | GET /v1/organizations/workspaces | `ListWorkspaces` on `*` |
| [Read a workspace](https://platform.claude.com/docs/en/api/http/organization/workspaces/retrieve) | GET /v1/organizations/workspaces/{id} | `GetWorkspace` |
| [Change a workspace](https://platform.claude.com/docs/en/api/http/organization/workspaces/update) | POST /v1/organizations/workspaces/{id} | `UpdateWorkspace` |
| [Archive a workspace](https://platform.claude.com/docs/en/api/http/organization/workspaces/archive) | POST /v1/organizations/workspaces/{id}/archive | `ArchiveWorkspace` |
| [Upload a file](https://platform.claude.com/docs/en/api/http/files/upload) | POST /v1/files | `CreateFile` |
| [List files](https://platform.claude.com/docs/en/api/http/files/list) | GET /v1/files | `ListFiles` |
| [Read the metadata of a file](https://platform.claude.com/docs/en/api/http/files/retrieve_metadata) | GET /v1/files/{id} | `GetFile` |
| [Delete a file](https://platform.claude.com/docs/en/api/http/files/delete) | DELETE /v1/files/{id} | `DeleteFile` |
| [Download a file](https://platform.claude.com/docs/en/api/http/files/download) | GET /v1/files/{id}/content | `GetFile` |
| [Generate a message](https://platform.claude.com/docs/en/api/http/messages/create) | POST /v1/messages | `CreateInference` |
| [List the mapped models](https://platform.claude.com/docs/en/api/http/models/list) | GET /v1/models | `ListModels` |
| [Read a mapped model](https://platform.claude.com/docs/en/api/http/models/retrieve) | GET /v1/models/{id} | `GetModel` |

The [AWS IAM actions](https://docs.aws.amazon.com/claude-platform/latest/userguide/iam-actions.html) use the prefix `aws-external-anthropic:`. Unless the table specifies `*`, the simulator checks the workspace ARN `arn:aws:aws-external-anthropic:{region}:000000000000:workspace/{id}`. The console needs `ListWorkspaces` to show the list and `GetWorkspace` for details. Grant `ListModels` separately to see mappings. Invoking a mapped model requires `CreateInference` even though the backend is shared with Bedrock Runtime.

A policy can limit a permission to workspaces with a tag through `aws:ResourceTag/{key}` and the operator `StringEquals` or `StringLike`. Two limits differ from AWS.

- The simulator refuses to save a policy with any other condition operator, or with a condition key such as `aws:RequestTag/{key}`, `aws:TagKeys`, `aws:CalledViaLast` or `sts:IdentityTokenAudience`. The custom policy in the [AWS guide](https://docs.aws.amazon.com/claude-platform/latest/userguide/iam-policies.html) has a statement for `sts:GetWebIdentityToken` with `ForAnyValue:StringEquals` and `aws:CalledViaLast`. Leave that statement out here, and keep it on AWS.
- The simulator can save conditions on `aws:userid` and `ssm:resourceTag/{key}`, and the variable `${aws:userid}` in a resource or in the value of a condition, but this service does not know their values. If any statement of a policy contains one, even a statement for another service, the policy allows nothing here. Put such statements in the policy of another exercise identity.

Errors include `error.type`, `error.message` and a `request_id`. A denied lookup returns HTTP 403 `permission_error` regardless of whether the workspace exists. An authorized lookup of an unknown workspace returns HTTP 404 `not_found_error`. Invalid fields and quota violations on workspace writes return HTTP 400 `invalid_request_error`. A workspace request body over 64 KiB returns HTTP 413 `request_too_large`.

## Workspaces

- Every Region has a default workspace. You can change its tags and its color, but you cannot rename or archive it. Lists show it only with `include_default=true`.
- Creation requires a name of 1 to 255 characters. Names can repeat. The optional `display_color` uses the form `#RRGGBB`.
- Workspace and model lists accept a `limit` of 1 to 1,000 (default 20). Supply either `after_id` or `before_id` to change pages. The simulator lists workspaces in creation order and accepts up to 100 distinct `ids[]` filters.
- An update merges tags. Set a tag to `null` to remove it. Omitted tags stay unchanged.
- Two tag keys that differ only in their case get 400, because IAM conditions ignore the case of a tag key.
- A workspace accepts 50 tags, with 8 KiB total across keys and values. Keys have 1 to 128 characters and cannot start with `anthropic`. Values have up to 256 characters.
- Archiving sets `archived_at` and deletes the files in one transaction. Repeating the request returns the original timestamp. Archived workspaces remain readable with `include_archived=true` or by ID. Editing them or using them for files, models or messages is refused.
- The simulator applies the [1,000 active workspace limit](https://platform.claude.com/docs/en/manage-claude/workspaces) across all Regions of a team. The local cap of 5,000 records includes archived workspaces. Default workspaces count toward neither limit.

## Files

- A file belongs to one workspace. Another workspace answers 404.
- `expires_in_seconds` accepts 3,600 to 7,776,000. After that time the content is gone, and the metadata stays for 30 days. The simulator removes expired content and aged-out metadata on the next authorized file operation. Each file counts toward the file limit until its metadata is removed.
- An uploaded file cannot be downloaded, as in the real service. The answer is `file_not_downloadable`, or `file_expired` after the expiry.
- The local limits are 8 MiB for a file, and 256 MiB and 1,000 files for a team.

## What the simulator does not do

- **Sign-in.** API keys, bearer tokens and temporary AWS credentials get 401. Use the access token of the exercise.
- **Token exchange permissions.** The [AWS authentication flow](https://docs.aws.amazon.com/claude-platform/latest/userguide/authentication.html) also requires `sts:GetWebIdentityToken` and `sts:TagGetWebIdentityToken`. The simulator does not check them, so a policy that works here can lack them on AWS.
- **Beta features and other API versions.** A request with an `anthropic-beta` header gets 400, and so does an `anthropic-version` other than 2026-10-21 and 2023-06-01.
- **Encryption keys, data residency and user profiles.** Setting them on a workspace gets 400.
- **Message features.** Streaming, tools, thinking, images, documents, citations, prompt caching, token counting and batches are refused.
- **Other parts of the API**, such as skills, agents, usage reports and cost reports, get 501.

Workspace ordering, duplicate names, tag merging and case handling, and the error for changing an archived workspace are simulator choices. The [SDK exercise](../test/e2e/claude_platform.py) uses a synthetic Ollama server. It checks the local interface and cannot establish live model behavior or compatibility with the entire Anthropic API.

The [finite model](../formal/ClaudePlatformFiles.tla) covers authorization before lookup, files that stay inside their workspace, expiry and archiving. The [admission model of Bedrock Runtime](formal-bedrock-runtime.md) covers the shared slots and the refusals before the local model.
