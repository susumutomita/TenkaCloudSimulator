# Local multi-cloud storage

Google Cloud Storage JSON API and Azure Blob Storage REST handlers share the existing local access boundary. They were merged through PR406, and provider-specific navigation/language controls followed in PR412. The pinned official Python SDK acceptance executed successfully on 2026-11-05; its precise configuration and limits are recorded below. This is a bounded storage implementation, not all cloud services or catalog problems.

Historical main `fcf8e702` passed the complete 26-case E2E suite, both coverage thresholds and 18-model/94-control immutable formal gate. Those historical results and the new focused SDK execution do not certify the current backlog integration's final HEAD or hosted CI.

## Access and fixed scopes

The CLI still binds numeric loopback and requires a private local access token. `NewAccess` places a validated, immutable credential/exercise Actor in the request context. Provider adapters use its exercise identity and the host-configured environment, not arbitrary HTTP headers, the AWS policy table or an operator-role shortcut.

The provider console shows only the configured, read-only project or storage account; AWS region choices belong to the AWS views. Scope selection remains unsupported. Further storage accounts come from the [ARM catalog](azure-catalog.md) and are used through its addresses, not in this view.

Default synthetic scopes are Google project `tenkacloud-local`/number `100000000001`, Azure account `tenkacloudlocal`, environment `local`; their explicit local owner is `simulator-admin`. Other selected identities receive403. A trusted CLI host can select `--cloud-storage-owner=learner` when creating a fresh environment, then issue a participant token bound to `learner`. The flag validates a1–64 character ASCII exercise identity before opening a listener, database or token file. An existing persisted owner cannot be changed by reusing the same database with a different flag. The default owner remains `simulator-admin`.

A trusted Go host can use `server.NewWithCloudStorage(path, cfg)` to bind a participant identity as the local project/account owner; real participant credentials remain bound to that identity. This is owner-only local authorization, not Google IAM, Azure RBAC, OAuth, Entra, SharedKey or SAS. Persisted ownership cannot be silently reassigned on restart. A separate process, database and token authority per team remains necessary.

`server.New`/`NewWithCloudStorage` alone do not authenticate requests. Hosts must wrap `NewAccess`. Missing authenticated Actor context is denied by the new providers, even if a forged exercise header names the owner. The existing AWS library composition behavior remains separate.

## Native routes

- Google: `/_simulator/providers/gcp/storage/v1/b?project=tenkacloud-local`; metadata/object collection beneath `/b/{bucket}/o`, media upload beneath `/upload/storage/v1/b/{bucket}/o`, download beneath `/download/storage/v1/b/{bucket}/o/{object}?alt=media`.
- Azure: `/_simulator/providers/azure/tenkacloudlocal?comp=list`; container operations beneath `/{container}?restype=container`; blob operations beneath `/{container}/{blob}`. Use `x-ms-version: 2023-11-03` for the ordinary profile. Only Get Blob can opt in to the [bounded structured CRC64 profile](azure-blob.md#bounded-structured-crc64-reads) on `2025-01-05`.

Both retain actual protocol responses and the same SQLite state as the new console views. Object keys are data: the provider registry preserves paired decoded/escaped paths, without cleaning or second decoding. Encoded provider identifiers are refused. UI controls explicitly refuse keys that a browser would normalize rather than changing the target silently.

Google supports eleven logical bucket/object operations, media/multipart/resumable upload up to1MiB, single-range downloads, checksum validation and generation/metageneration conditions, enough for the [official Python clients](gcp-storage.md#official-clients) with their default settings. ACLs, bucket changes and arbitrary project provisioning are unsupported. Only the current stored generation exists; stale explicitly addressed generations do not return newer bytes. Azure supports nine container/blob operations, BlockBlob uploads up to8MiB, ETag conditions and bounded single-range GET. Staged blocks, suffix/multiple ranges and cloud authorization are unsupported. Local container deletion synchronously cascades; it is not the cloud asynchronous lifecycle.

## Screens and reference

Choose Google Cloud or Azure, then search its implemented service catalog for Cloud Storage or Blob Storage. Each view exposes its fixed project/account, lists stored resources, performs create/upload/download/delete, and shows refusals. The console uses local APIs and embedded assets. Public primary guides informed the operation order. Authenticated Google/Azure screens were not inspected, and exact visual parity is not claimed. See [Google view](gcp-console.md) and [Azure view](azure-console.md).

Scalar includes provider-specific native request/response documentation. Samples remain static examples; Test Request→Send obtains live data. No response is converted to a fictitious cross-cloud format.

## Verification boundaries

[Official SDK acceptance](acceptance/crossprovider-official-storage.md) passed with real `google-cloud-storage==3.17.1`, `google-auth==2.62.1`, `azure-storage-blob==12.31.1`, `azure-core==1.41.0` and `requests==2.34.2`. Two authenticated CLI processes exercised restart, independent state, conditional writes/deletes, checksums, pagination, denial and cleanup. GCP preserved all twelve exact-key cases; Azure preserved ten and explicitly reports Requests' two literal dot-segment normalizations (`a/./b` and `a/../b`). GCP uses the official `AuthorizedSession` with OAuth refresh disabled through the pinned Client `_http` injection so local-token 401 remains visible. This does not establish all-version compatibility.

The harness fails when dependencies are missing or a required operation fails; the prior source candidate's missing-dependency status is superseded by actual execution. The SDK packages are development-only. At the original console integration, the existing same-lock Cloudscape/React dependencies reproduced unchanged main assets byte-for-byte before the new views were added; that separate historical build result is not SDK evidence. Fresh fixed-HEAD regression, formal applicability and hosted CI remain the integration owner's gates.

Registry models are finite safety abstractions, not mathematical implementation proofs. ProviderActor covers trusted actor emission; GCPStorageState and AzureBlobState cover their explicitly documented state/authorization/atomicity abstractions. New HTTP routing, SDK serializers, UI and host composition require their own executable tests. The new factory/range/URI behavior is not proved merely by registering leaf models. Every new public merge requires its exact HEAD checks and review under the current owner authorization. A denied Ready/publication action remains stopped until specifically authorized. No real cloud changes or deployment is performed.
