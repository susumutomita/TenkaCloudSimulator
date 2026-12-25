# Claude Platform on AWS

[Claude Platform on AWS](https://docs.aws.amazon.com/claude-platform/latest/userguide/welcome.html) serves the Claude API with AWS sign-in and IAM permissions. The simulator serves the workspaces and the files of that API from local state. It sends nothing to Anthropic or AWS.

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

The actions have the prefix `aws-external-anthropic:`. Where the table names no resource, the resource is `arn:aws:aws-external-anthropic:{region}:000000000000:workspace/{id}`.

A policy can limit a permission to workspaces with a tag through `aws:ResourceTag/{key}`. The simulator does not support the condition keys `aws:RequestTag` and `aws:TagKeys`, and it refuses to save a policy that contains them.

A caller without the permission gets the same 403 for a workspace that exists and for one that does not.

## Workspaces

- Every Region has a default workspace. You can change its tags and its color, but you cannot rename or archive it. Lists show it only with `include_default=true`.
- A workspace belongs to one Region. Another Region answers 404.
- An update merges tags: a tag with the value null is removed, and the others stay.
- Archiving cannot be undone. The simulator also deletes the files of the workspace, because nobody can reach them any more.
- The limit is 1,000 active workspaces. An archived workspace does not count.

## Files

- A file belongs to one workspace. Another workspace answers 404.
- `expires_in_seconds` accepts 3,600 to 7,776,000. After that time the content is gone, and the metadata stays for 30 days. The simulator removes both at the next file operation.
- An uploaded file cannot be downloaded, as in the real service. The answer is `file_not_downloadable`, or `file_expired` after the expiry.
- The local limits are 8 MiB for a file, and 256 MiB and 1,000 files for a team.

## What the simulator does not do

- **Sign-in.** API keys, bearer tokens and temporary AWS credentials get 401. Use the access token of the exercise.
- **Token exchange permissions.** The real service also requires `sts:GetWebIdentityToken` and `sts:TagGetWebIdentityToken`. The simulator does not check them, so a policy that works here can lack them on AWS.
- **Beta features.** A request with an `anthropic-beta` header gets 400.
- **Encryption keys, data residency and user profiles.** Setting them on a workspace gets 400.
- **Other parts of the API**, such as messages, models, skills, agents and usage reports, get 501. The console has no page for this service.

These points are choices of the simulator, because the official documents do not define them: the order of workspace lists, two workspaces with the same name, the merge of tags, and the error for a change to an archived workspace.

The [finite model](../formal/ClaudePlatformFiles.tla) covers authorization before lookup, files that stay inside their workspace, expiry and archiving.
