# Claude Platform on AWS

[Claude Platform on AWS](https://docs.aws.amazon.com/claude-platform/latest/userguide/welcome.html) serves the Claude API with AWS sign-in and IAM permissions. The simulator serves the workspaces and the files of that API from local state. It can also answer messages with a model on your own machine. **That model is not Claude**, and it answers only after the operator has enabled it. The simulator sends nothing to Anthropic or AWS.

## Use it

Install the official client with `pip install "anthropic[aws]"`. Always pass the address of the simulator as `base_url`: without it the client contacts the real service.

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

`token` is your access token for the local exercise. The access key and the secret key are dummies that give no authority. Workspace operations do not use `workspace_id`, but the client requires one.

After signing in, open the local API reference at `/_simulator/docs/claude-platform.html`.

## Answer messages with a local model

Messages are off by default. To enable them, the operator chooses a local backend and maps a Claude model ID to one of its models when the simulator starts. This example uses [Ollama](https://ollama.com/) with a model that was pulled before:

```sh
./dist/tenkacloud-simulator --state ./practice.db --token-file ./simulator-token \
  --bedrock-runtime-backend ollama \
  --claude-platform-model claude-sonnet-4-6=llama3.2:1b
```

Repeat `--claude-platform-model` for more model IDs. The [flags for the backend, the timeout and the number of simultaneous requests](bedrock-runtime.md#start-it-with-ollama) are those of Bedrock Runtime, including the optional Apple helper. All services that use this backend share its slots.

```python
reply = client.messages.create(model="claude-sonnet-4-6", max_tokens=64,
                               messages=[{"role": "user", "content": "Say hello."}])
print(reply.content[0].text)
```

Three places say that a local model answered: the output of the simulator at startup, the `display_name` of the model in `client.models.list()`, and the response header `X-Simulator-Inference`. The `model` member of a message repeats the requested ID, as in the Claude API.

- A message holds text only: `model`, `max_tokens` (1 to 8,192), `messages`, `system` and `stream: false`. Any other member gets 400 with its name. A request has at most 1 MiB.
- API version 2023-06-01 also accepts `temperature`, `top_p` and `top_k`. Version 2026-10-21 has no such parameters.
- The last message must be from the user.
- Token counts come from the local model. They are not Claude token counts.
- Models are listed by their ID. The real service lists the newest first, but the simulator does not know the release dates.
- The simulator neither stores nor logs prompts and answers.

| Situation | Status and error type |
| --- | --- |
| Messages are not enabled | 501 `api_error` |
| The model ID is not mapped, or the backend does not have the model | 404 `not_found_error` |
| All slots are in use | 529 `overloaded_error` |
| The model does not finish in time | 504 `timeout_error`; the official client does not repeat the request |
| The backend is not reachable or fails | 500 `api_error` |

## Operations

| Operation | HTTP request | IAM action |
| --- | --- | --- |
| Create a workspace | POST /v1/organizations/workspaces | `CreateWorkspace` on `*` |
| List workspaces | GET /v1/organizations/workspaces | `ListWorkspaces` on `*` |
| Read a workspace | GET /v1/organizations/workspaces/{id} | `GetWorkspace` |
| Change a workspace | POST /v1/organizations/workspaces/{id} | `UpdateWorkspace` |
| Archive a workspace | POST /v1/organizations/workspaces/{id}/archive | `ArchiveWorkspace` |
| Upload a file | POST /v1/files | `CreateFile` |
| List files | GET /v1/files | `ListFiles` |
| Read the metadata of a file | GET /v1/files/{id} | `GetFile` |
| Delete a file | DELETE /v1/files/{id} | `DeleteFile` |
| Download a file | GET /v1/files/{id}/content | `GetFile` |
| Generate a message | POST /v1/messages | `CreateInference` |
| List the mapped models | GET /v1/models | `ListModels` |
| Read a mapped model | GET /v1/models/{id} | `GetModel` |

The actions have the prefix `aws-external-anthropic:`. Where the table names no resource, the resource is `arn:aws:aws-external-anthropic:{region}:000000000000:workspace/{id}`.

A policy can limit a permission to workspaces with a tag through `aws:ResourceTag/{key}` and the operator `StringEquals` or `StringLike`. Two limits differ from AWS:

- The simulator refuses to save a policy with any other condition operator, or with a condition key such as `aws:RequestTag/{key}`, `aws:TagKeys`, `aws:CalledViaLast` or `sts:IdentityTokenAudience`. The custom policy in the official guide has a statement for `sts:GetWebIdentityToken` with `ForAnyValue:StringEquals` and `aws:CalledViaLast`. Leave that statement out here, and keep it on AWS.
- The simulator can save conditions on `aws:userid` and `ssm:resourceTag/{key}`, and the variable `${aws:userid}` in a resource or in the value of a condition, but this service does not know their values. If any statement of a policy contains one, even a statement for another service, the policy allows nothing here. Put such statements in the policy of another exercise identity.

A caller without the permission gets the same 403 for a workspace that exists and for one that does not.

## Workspaces

- Every Region has a default workspace. You can change its tags and its color, but you cannot rename or archive it. Lists show it only with `include_default=true`.
- A workspace belongs to one Region. Another Region answers 404.
- An update merges tags: a tag with the value null is removed, and the others stay.
- Two tag keys that differ only in their case get 400, because IAM conditions ignore the case of a tag key.
- Archiving cannot be undone. The simulator also deletes the files of the workspace, because nobody can reach them any more.
- The limit is 1,000 active workspaces. An archived workspace does not count. The simulator also keeps at most 5,000 workspaces, archived ones included. None is ever deleted, so a team that reaches this limit cannot create another one.
- The simulator accepts 50 tags on a workspace, and 8 KiB of keys and values together.

## Files

- A file belongs to one workspace. Another workspace answers 404.
- `expires_in_seconds` accepts 3,600 to 7,776,000. After that time the content is gone, and the metadata stays for 30 days. The simulator removes both at the next file operation. Until then an expired file still counts as one of the 1,000 files.
- An uploaded file cannot be downloaded, as in the real service. The answer is `file_not_downloadable`, or `file_expired` after the expiry.
- The local limits are 8 MiB for a file, and 256 MiB and 1,000 files for a team.

## What the simulator does not do

- **Sign-in.** API keys, bearer tokens and temporary AWS credentials get 401. Use the access token of the exercise.
- **Token exchange permissions.** The real service also requires `sts:GetWebIdentityToken` and `sts:TagGetWebIdentityToken`. The simulator does not check them, so a policy that works here can lack them on AWS.
- **Beta features and other API versions.** A request with an `anthropic-beta` header gets 400, and so does an `anthropic-version` other than 2026-10-21 and 2023-06-01.
- **Encryption keys, data residency and user profiles.** Setting them on a workspace gets 400.
- **Message features.** Streaming, tools, thinking, images, documents, citations, prompt caching, token counting and batches are refused.
- **Other parts of the API**, such as skills, agents, usage reports and cost reports, get 501. The console has no page for this service.

These points are choices of the simulator, because the official documents do not define them: the order of workspace lists, two workspaces with the same name, the merge of tags, tag keys that differ only in their case, and the error for a change to an archived workspace.

The [finite model](../formal/ClaudePlatformFiles.tla) covers authorization before lookup, files that stay inside their workspace, expiry and archiving. The [admission model of Bedrock Runtime](formal-bedrock-runtime.md) covers the shared slots and the refusals before the local model.
