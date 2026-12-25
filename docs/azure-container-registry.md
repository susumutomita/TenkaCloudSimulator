# Azure Container Registry

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). A registry stores real images and other OCI artifacts. Clients push and pull them with the registry API of the [OCI Distribution Specification](https://github.com/opencontainers/distribution-spec/blob/v1.1.1/spec.md) and manage them with the [API of Azure for repositories, manifests and tags](https://learn.microsoft.com/en-us/rest/api/containerregistry/). They are kept across a restart with `--state`.

## Connect

1. Create the registry through [Azure Resource Manager](azure-catalog.md) (`Microsoft.ContainerRegistry/registries`).
2. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-acr/<registry>`.
3. Send the header `X-Simulator-Token` in every request.

```python
from azure.containerregistry import ContainerRegistryClient
from azure.core.pipeline.policies import SansIOHTTPPolicy
from azure.core.pipeline.transport import RequestsTransport
import requests

class LocalHttp(SansIOHTTPPolicy):
    def on_request(self, request):
        request.context['enforce_https'] = False  # the simulator is on this computer

session = requests.Session()
session.trust_env = False  # no proxy of the environment gets the token
session.headers['X-Simulator-Token'] = token
registry = ContainerRegistryClient(
    'http://127.0.0.1:4566/_simulator/providers/azure-acr/workshopimages', None,
    transport=RequestsTransport(session=session, use_env_settings=False),
    per_call_policies=[LocalHttp()])
digest, size = registry.upload_blob('team/app', open('layer.tar', 'rb'))
```

**Only the configured Azure owner (`--cloud-storage-owner`) may call a registry.** Any other identity gets `403`, and a request without a valid access token gets `401`. The simulator issues no registry token, so the client has no credential here. It checks no admin user, scope map, Entra token or role.

**The `docker` command cannot use this registry.** Docker, ORAS and similar tools look for `/v2/` at the root of a host and sign in with a name and a password. This registry is below the path of its provider and has no sign-in. An image that is stored here does not run.

## Operations

| Operation | Request |
| --- | --- |
| Check the API | `GET /v2/` |
| Upload a blob in chunks | `POST /v2/<name>/blobs/uploads/`, then `PATCH` and `PUT ?digest=` on the `Location`. `GET` shows the progress, `DELETE` cancels |
| Upload a blob in one request | `POST /v2/<name>/blobs/uploads/?digest=<digest>` |
| Use a blob of another repository | `POST /v2/<name>/blobs/uploads/?mount=<digest>&from=<name>` |
| Read, check and delete a blob | `GET` (with `Range`), `HEAD` and `DELETE /v2/<name>/blobs/<digest>` |
| Push, pull, check and delete a manifest | `PUT`, `GET`, `HEAD` and `DELETE /v2/<name>/manifests/<tag or digest>` |
| List tags, repositories and referrers | `GET /v2/<name>/tags/list`, `/v2/_catalog`, `/v2/<name>/referrers/<digest>` |
| List repositories; read, lock and delete one | `GET /acr/v1/_catalog`; `GET`, `PATCH` and `DELETE /acr/v1/<name>` |
| List manifests; read and lock one | `GET /acr/v1/<name>/_manifests`; `GET` and `PATCH` on `/<digest>` |
| List tags; read, lock and delete one | `GET /acr/v1/<name>/_tags`; `GET`, `PATCH` and `DELETE` on `/<tag>` |

- **Repositories** begin with their first blob and end with their last blob and manifest. A repository without a manifest is in no list.
- **Digests** are calculated and checked for every blob and manifest. A blob is stored once in a registry.
- **Manifests** are OCI manifests and indexes, and Docker manifests and manifest lists of version 2. Their blobs and members must be in the repository, with the right size. A `subject` can come later, and a layer with `urls` is not stored. The pull ignores `Accept` and returns the media type of the push.
- **Deleting a manifest** deletes its tags, the manifests that have it as their `subject`, and the blobs that only these used. A manifest is deleted by its digest. Deleting or moving a tag leaves the manifest and [frees no space](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-delete), as in Azure.
- **Locks**: `writeEnabled: false` or `deleteEnabled: false` [blocks the deletion](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-image-lock) of a tag, a manifest or a repository, and `writeEnabled: false` also blocks changes. `readEnabled: false` blocks pulls, and `listEnabled: false` hides the item from lists. The simulator answers a locked operation with `405` and the code `UNSUPPORTED`.
- **Pages** have the header `Link` with the path below the endpoint of the registry, such as `/acr/v1/_catalog?last=…`. The header `Location` has the same form. `n` is 100 by default and at most 1,000.

## Limits

Azure sets the limit of 4 MiB for a manifest. These limits are the simulator's own, and the sizes of the service tiers do not apply:

| Item | Limit |
| --- | --- |
| Blob | 64 MiB |
| References from a manifest | 1,000 |
| Annotations of a manifest | 64 KiB |
| All registries together | 256 MiB, 100 repositories, 5,000 blobs, 2,000 manifests, 5,000 tags |
| Open uploads | 50. An upload that was not changed for 24 hours ends when the next one begins |
| Page of referrers | 100 manifests and 4 MiB of annotations |

Each manifest, each reference from it and each piece of an upload (at most 1 MiB) count as 256 bytes more. A full registry answers `429` with the code `TOOMANYREQUESTS`. The simulator does not count requests.

## What is different or refused

- `/oauth2/exchange` and `/oauth2/token` are refused with `404`, because no token is needed.
- `publicNetworkAccess: Disabled` and `networkRuleSet.defaultAction: Deny` close the registry with `403`. There is no private endpoint.
- Other API versions, unknown query parameters, digests that are not `sha256`, Docker manifests of version 1 and other media types are refused.
- Anonymous pull and the policies of a registry (retention, quarantine, soft delete, content trust, export) are stored in the resource and have no effect.
- Tasks, imports, replications, webhooks, connected registries and vulnerability scans do not exist.
- Deleting the registry, or its resource group, deletes all its images at once.
- There is no console page. The [API reference](/_simulator/docs/azure-data.html) lists the operations and sends requests.

## Test

`test/e2e/azure_container_registry.py` pushes and pulls an image for two platforms through the official Python client, with locks, refusals, a restart and a second team.
