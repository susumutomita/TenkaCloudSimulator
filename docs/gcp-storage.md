# Cloud Storage JSON API: local subset

The bounded JSON API v1 leaf is registered at `/_simulator/providers/gcp`.
A trusted authenticated Actor is mapped to immutable configured project owners;
this is not Google IAM or OAuth. Twenty-seven isolated native tests passed normal,
race and vet, and the integrated server tests passed normal/race/vet. Actual
2-CLI/2-DB PC1440/390 browser create/upload/download/delete, denial, logout and
state isolation passed with no external requests or page errors. The finite leaf
baseline and8 intended counterexamples passed. The additional empty-legacy adoption assertion passed; the separate owner-authority
model baseline and6 intended counterexamples also passed. Native package-only
unfiltered source coverage is90.76%; this is not the whole-module figure.

The pinned official Python SDK acceptance passed on 2026-11-05: twelve exact-key
cases in each of two authenticated CLI processes, restart, checksums, generation
conditions, denial and cleanup. Its explicit local-authentication configuration
is described under [official Python SDK acceptance](#official-python-sdk-acceptance).
Both official Python clients now work with their default settings; see
[official clients](#official-clients).
This focused result does not establish final backlog-integration regression,
formal applicability or hosted CI success. No real Google credentials/resources
are required or used.
See [integration boundaries](multicloud-storage.md) and
[browser evidence](acceptance/crossprovider-console.md). Source presence alone is
not a Google Cloud parity or catalog-problem completion claim.

## Composition and authority

### Trusted project factory (focused native tests passed)

`NewProjectHandler(db, FactoryConfig)` requires a `SubjectExtractor(context)`
and explicit `ProjectBinding{Project, OwnerSubject}` values. The root adapter
must validate the common authenticated actor and return only its
`ExerciseIdentity`. It supplies a fixed configured environment. This factory
does not parse credentials, headers, operator roles or AWS policies. Missing or
invalid extracted actors receive 403; invalid/expired local access-token 401
remains the outer host's responsibility.

The nine recognized permissions are exactly bucket create/list/get/delete and
object create/list/get/update/delete. Only the configured project's owner subject is
authorized; a nonowner called "reader" has no implicit read grant. Every check
joins persisted project number and owner binding using the operation's same
transaction and actual owning project. Unknown permissions fail closed.
Owner assignments are persisted in `gcp_storage_project_owners` and cannot be
silently changed or removed on reopen. A new owner binding refuses preexisting
unbound buckets instead of adopting them. Owner schema, project configuration
and owner validation/insertion share the constructor transaction, so failure
rolls initialization back. Configuration is copied rather than retaining a
mutable caller-owned binding slice. This is a deliberately small local owner
policy, **not Google IAM** or proof of authenticated tenant isolation.

The new factory tests passed normal/race/vet within the seventeen-test package
run on source `d3c5015`. They cover actual loopback
HTTP through a fixed-actor/prefix-preserving **fixture**, 13 literal keys,
forged-header/reader/peer/missing-context refusal, reopen, immutable bindings,
failed-initialization rollback and refusal to adopt unbound resources. The
fixture is not production Access/provider-registry integration. The existing
finite Storage model does not prove factory initialization or actor extraction.
At that factory checkpoint, `formal/ProjectAuthority.tla` was a separate
**unexecuted source model** of this GCP factory: two projects, two extracted subjects, all four fixed owner
mappings (including one subject owning both projects), one optional bucket and
unit-valued object. It models atomic constructor acceptance/refusal, immutable
persisted owners, refusal to adopt unbound resources, actual-project decisions,
denied-write frames and the finite permission set of that time, without `storage.objects.update`. Six intended mutants
cover rebinding, adoption, partial refused writes, claimed-project trust,
unknown permissions and denied writes. It does not prove extractor/credential
authentication, Azure semantics, HTTP/SQLite/Go implementation, growing project
rosters or real SDK execution. Its outside entry then awaited registry integration;
the later native/model results in this document are separate evidence.

`storage.New(*sql.DB, Config)` requires a non-nil `AuthorizeTx` callback, one
trusted environment and 1–100 explicitly configured synthetic project IDs and
numbers. SQLite foreign keys must be on. Reopening rejects changed project
numbers, unconfigured persisted owners, orphan objects, exceeded state budgets,
and a generation sequence behind saved objects.

The host authenticates a credential and selects an authorized exercise identity
before constructing the local typed `storage.Actor` in Go context. `Subject`
means that **exercise identity**; an operator credential is not a data-access
bypass. The provider-neutral actor adapter is not implemented in this leaf.
The host supplies `Environment` from trusted configuration, never a request
header. Missing/mismatched actors receive 401. Actor labels alone are not
authentication or proof of team isolation. Existing deployment guidance still
requires separate team processes/SQLite/token authorities.

Every operation invokes the required callback with its permission and actual
persisted bucket-owning project inside the same serializable/immediate SQLite
transaction as its read or mutation. Callbacks use that transaction for policy
lookups; they must not commit, roll back, open another transaction or perform
external I/O. `ErrDenied` produces a 403 that names the missing permission,
`ErrAbsent` a 404, other callback failures a generic 500. A missing bucket has
`Exists=false` and an empty project, not an owner guessed from a URL/header. Its
callback runs before a 404 is returned, so the policy can conceal absence from
refused callers. The project factory answers 404 for a missing bucket only to an
owner of a configured project; every other identity gets the same 403 as for an
existing bucket. Bucket creation uses the
explicit configured project; a collision also requires permission to inspect
the **existing** owner's bucket before returning 409. This conservative local
collision rule is not a claim of identical Google error-disclosure behavior.

| Operation | Local permission | Result |
| --- | --- | --- |
| `POST /storage/v1/b?project=ID` | `storage.buckets.create`; existing collision additionally `storage.buckets.get` | bucket JSON, 200 |
| `GET /storage/v1/b?project=ID` | `storage.buckets.list`, including each returned bucket | project-filtered list, 200 |
| `GET /storage/v1/b/BUCKET` | `storage.buckets.get` | bucket JSON, 200 |
| `DELETE /storage/v1/b/BUCKET` | `storage.buckets.delete` | empty bucket only, 204; nonempty 409. A [Firebase link](gcp-firebase-storage.md) of the bucket ends with it |
| `POST /upload/storage/v1/b/BUCKET/o?uploadType=media&name=NAME` | `storage.objects.create`; overwrite additionally `storage.objects.delete` | object metadata, 200 |
| Same upload collection with `uploadType=multipart` | same | exactly JSON metadata then media, 200 |
| `GET /storage/v1/b/BUCKET/o/NAME` | `storage.objects.get` | metadata, 200 |
| Same with `alt=media` | `storage.objects.get` | exact bytes, attachment + sandbox CSP, 200 |
| `GET /download/storage/v1/b/BUCKET/o/NAME?alt=media` | `storage.objects.get` | media alias; focused native tests passed |
| Either download with `Range: bytes=…` | `storage.objects.get` | one range, 206; 416 without a byte in it. With an `If-Range` that is not the current strong ETag, the whole object, 200 |
| `PATCH /storage/v1/b/BUCKET/o/NAME` | `storage.objects.update` | changed `contentType` and `metadata`, 200 |
| `POST …/o/NAME/copyTo/b/BUCKET/o/NAME` | `storage.objects.get` on the source, `storage.objects.create` on the destination; overwrite additionally `storage.objects.delete` | object metadata, 200 |
| `POST …/o/NAME/rewriteTo/b/BUCKET/o/NAME` | same | `storage#rewriteResponse` with `done: true`, 200 |
| Upload collection with `uploadType=resumable` | as for the other uploads | URL of the upload in `Location`, 200 |
| `PUT` on that URL | same, checked again | 308 before the last part, then object metadata, 200 |
| `DELETE` on that URL | `storage.objects.create` | received parts removed, 499 |
| `GET /storage/v1/b/BUCKET/o` | `storage.objects.list` | ordered object list/prefixes, 200 |
| `DELETE /storage/v1/b/BUCKET/o/NAME` | `storage.objects.delete` | 204 |

The callback is an authorization seam, **not** an implementation of GCP IAM,
OAuth, service accounts, Google organization policy, ACLs or AWS IAM. The
synthetic test policy grants only the selected project's resources; it does not
assert production Google policy equivalence.

## State, requests and limits

Bucket names are global inside one configured environment, not per project.
State is always filtered by environment; bucket owner lookup determines project
authorization. Restrictive composite foreign keys prevent orphan objects and
nonempty bucket removal. No automatic adoption of another project's bucket.

Only `STANDARD` storage and the locations `US`, `EU`, `US-EAST1`, `US-WEST1`,
`ASIA-NORTHEAST1`, `EUROPE-WEST1` are accepted. Location is metadata; there is no
geographic replication. Bucket names follow bounded lowercase/DNS-like checks,
exclude IP literals and `goog`/`google`, but do not reproduce every reserved-name
heuristic. Objects preserve decoded-once UTF-8 names, including literal percent,
slashes, repeated slashes and dot segments. Object GET/DELETE use one escaped
path segment: encode slash as `%2F` and literal percent as `%25`. Unencoded
additional segments (including `/acl/entity`) are unsupported subresources and
return 501 without changing or reading a slash-named object. Encoded literal
`foo%2Facl%2Fentity` remains the object named `foo/acl/entity`. Invalid paired
`Path`/`RawPath` is refused. Empty names, exact `.`/`..`, NUL,
CR/LF and names exceeding 1024 bytes are rejected. A parent router must preserve
the paired `URL.Path`/`RawPath`, without cleaning or a second percent decode.
The strict escaped-segment rule disambiguates this local subset's routes;
Google's encoding guide recommends slash escaping but notes that encoding
requirements can vary by scenario. This is not a claim that every real Google
endpoint rejects every unencoded slash.

Uploads accept media or a small two-part `multipart/related` envelope. Query
`name` overrides multipart metadata `name`; the URL bucket overrides metadata
`bucket`. Unknown/case-incorrect JSON fields, duplicate fields, nulls, malformed
Unicode, excessive nesting and unsupported query options fail with 400; the
message names the field or option. Metadata
supports at most 16 string entries, keys 1–64 bytes, values at most 256 bytes.
Content types must be valid and contain no CR/LF. Provided base64 CRC32C
(Castagnoli, big-endian) and MD5 must match the actual bytes. MD5 is protocol
metadata, not an authentication mechanism.

Each successful upload allocates an increasing positive, environment-local
64-bit generation in the same transaction as the object. Only the live object
is saved. `ifGenerationMatch=0` creates only when absent; a positive value must
match the live generation. It also applies to object GET/PATCH/DELETE and to the
destination of a copy. `ifMetagenerationMatch` works in the same places. Refusal
is 412 without a sequence or object change. Generation history, historical
revision retrieval, the `NotMatch` conditions and AWS version IDs are not implemented. The new
`generation=POSITIVE_INTEGER` selector on object GET/DELETE (including download
GET) selects **only the current existing generation**; a stale/missing revision
returns 404, never the current object's bytes or a deletion of its replacement.
If also supplied, `ifGenerationMatch` still applies to that current object.
Generation zero, noncanonical or out-of-range selectors return 400. This does
not store or retrieve historical revisions. Identical
generation numbers in different environments do not identify the same object.

Hard ceilings per environment: 100 buckets, 10,000 live objects, 1 MiB per
object and 64 MiB aggregate media plus serialized custom metadata. A trusted
factory may lower them. Metadata bodies are at most 64 KiB; multipart envelopes
at most object limit plus 64 KiB. Budget failures return 429 (body too large:
413). SQLite persistence is not encryption at rest or a durability SLA.
Checksums and metadata are validated before saved media is returned; corrupt
state fails closed with generic 500. Sensitive object values are not logged.

Lists support `prefix`, `maxResults=1..1000`, opaque actor/scope/filter-bound
`pageToken`; object lists additionally support `delimiter=/`. Items and common
prefixes share the page size. Tokens are local cursors, not Google tokens and
not an authorization capability; every page is reauthorized. Concurrent writes
can alter later pages; snapshot pagination is not promised. `versions=true` is
accepted on object lists and changes nothing, because only live versions exist.

Every method that returns JSON accepts `alt=json`, `prettyPrint`, `fields` and
`projection`, the first three also with `$` before the name. Another `alt` and a
repeated option return 400. `fields` is `*` or a list of members of the response;
a selection inside a member, such as `items(name)`, returns 400.
`projection=full` adds nothing to `noAcl`, because no resource has an access
control list.

A patch follows JSON merge rules: members that are not sent stay, and null
removes one. `contentType` and `metadata` can change; `name`, `storageClass`,
`crc32c` and `md5Hash` can be sent only as they are. The metageneration increases,
the generation stays, and the ETag changes. Objects saved by older versions start
at metageneration 1.

A copy gets a new generation and metageneration 1. Without `contentType` and
`metadata` in the body it keeps those of the source; with one of them it takes
both from the body. The checksums are those of the source, whatever `crc32c` and
`md5Hash` in the body say. A rewrite always finishes in one call, so
`rewriteToken` and `maxBytesRewrittenPerCall` return 400.

The body of a patch, copy or rewrite can be an object as a client has read it: the
members that Google sets, such as `etag`, `generation`, `size` and `updated`, are
ignored. Other writable members, such as `cacheControl`, `acl` or `retention`, can
only be null, which is what the object has; another value returns 400 with the
name. A copy or rewrite also takes `cacheControl: "no-store"`, the header of every
answer of the simulator, because google-cloud-storage sends it after a download. It
is not saved. `kmsKeyName` is always refused.

A resumable upload takes the content whole or in parts. Every part but the last
is a multiple of 256 KiB, and `Content-Range: bytes */*` asks how much was
received. Received parts are saved in SQLite, so an upload continues after a
restart, and they take from the 64 MiB. An environment keeps at most 100 uploads
for a week each; a new one replaces the oldest finished one, or returns 429.
Only the identity that began an upload can continue it, on the same bucket. The
conditions and permissions are checked when it begins and again with the last
part, and the checksums with the last part. The last request can add custom
metadata in `X-Goog-Meta-KEY` headers: the keys become lowercase and replace equal
ones of the first request. Any other request with such a header returns 400. Bucket
deletion removes its unfinished uploads. The URL of an upload repeats the `Host` of
the request and the scheme of the connection that the simulator accepted, so it is
an `http` URL behind a proxy that ends TLS.

These parts of the API answer 501 with the name of what is missing: access
control lists, IAM policies, `buckets.patch` and `buckets.update`,
`objects.update`, compose, move, restore, notifications, folders, service
accounts, HMAC keys and batch requests. There is no version history, soft delete,
retention, lifecycle, encryption keys, requester-pays, signed URLs, gRPC/XML API
or HTTP ETag precondition. The [console](gcp-console.md) lists, uploads, downloads
and deletes only. Unsupported options are errors rather than success placeholders.

## Official clients

The unmodified clients work with their default settings. Every request needs the
local token in the `X-Simulator-Token` header, which here is in `SIMULATOR_TOKEN`.
The URL of a resumable upload does not replace it:

```python
import io, json, os
from pathlib import Path

ENDPOINT = 'http://127.0.0.1:4566/_simulator/providers/gcp'
TOKEN = os.environ['SIMULATOR_TOKEN']

# google-cloud-storage
from google.auth.credentials import AnonymousCredentials
from google.cloud import storage

client = storage.Client(project='tenkacloud-local', credentials=AnonymousCredentials(),
                        client_options={'api_endpoint': ENDPOINT},
                        extra_headers={'X-Simulator-Token': TOKEN})
client.create_bucket('practice').blob('notes.txt').upload_from_string('hello')

# google-api-python-client
import httplib2
from googleapiclient import discovery_cache
from googleapiclient.discovery import build_from_document
from googleapiclient.http import MediaIoBaseUpload

class SimulatorHttp(httplib2.Http):
    """Adds the token to every request, also to each part of a resumable upload."""
    def request(self, uri, method='GET', body=None, headers=None, **options):
        return super().request(uri, method, body, {**(headers or {}), 'X-Simulator-Token': TOKEN}, **options)

http = SimulatorHttp(timeout=60)
http.follow_redirects = False  # 308 asks for the next part of an upload
document = json.loads((Path(discovery_cache.__file__).parent / 'documents/storage.v1.json').read_text())
document['rootUrl'] = ENDPOINT + '/'
service = build_from_document(document, http=http)
service.objects().insert(bucket='practice', name='large.txt', media_body=MediaIoBaseUpload(
    io.BytesIO(b'hello' * 100_000), 'text/plain', chunksize=256 * 1024, resumable=True)).execute()
print([item['name'] for item in service.objects().list(bucket='practice').execute()['items']])
```

The class is needed because google-api-python-client sends the parts of an upload
without the headers of the request that began it: a header set on that request
alone ends in 401. This client also builds its media URLs from `rootUrl` of the
discovery document and not from `client_options.api_endpoint`: with that option
alone, uploads go to `https://` on the host and fail. The document is the one that
the package ships.

## Evidence and remaining checks

New raw `httptest` contracts in `internal/gcp/storage/storage_test.go` passed
using `GOMAXPROCS=1 GOFLAGS=-p=1 GOPROXY=off`, `go test -count=1 -timeout=60s`
and the same command with `-race`, targeting `./internal/gcp/storage` only.
The latest thirteen-test runtime was 1.272s normally and 11.827s under race.
Package `go vet` also
passed. An initial compile found an unused test import, removed before rerun;
no test was skipped and no failure was converted to a pass.

- `TestStorageExactCollidingKeysAndRestart`: 13 simultaneous literal/percent/
  Unicode keys, exact list set, distinct bodies, deletion neighbors and reopen.
- `TestStorageActualOwnerAuthorizationAndEnvironment`: same-name environmental
  state, peer project refusal, fake headers/missing actor, owner-aware lookup.
- `TestStorageOverwritePermissionsGenerationAndBudgetRollback`: create/delete
  permissions, stale/zero generation, nonempty deletion and rejected budget frame.
- `TestStorageMultipartChecksumsAndPagination`: supplied checksums, query-name
  precedence, attachment/CSP and page actor/filter binding.
- Strict-input, real SQLite trigger rollback/corruption, concurrent CAS and
  missing-owner/constructor tests cover additional rejection paths.

Review additions (normal/race passed):
`TestStorageIndependentChecksumVectorsAndRefusalFrame` uses fixed expected
CRC32C/MD5 values from primary test vectors, not the implementation helper;
bad CRC and MD5 uploads must leave all Storage tables, sequence and aggregate
budget unchanged. `TestStorageGenerationNeverReusedAcrossDeletesAndRestart`
checks object/bucket recreation and two reopens, strictly increasing generations,
and stale generation conditions refusing GET, DELETE and upload without state
change. `GenerationFreshness` additionally checks successful allocation against
the prior sequence and prohibits sequence rollback on other operations.
The route test `TestStorageObjectSegmentDoesNotSwallowUnsupportedSubresources`
also passed: ACL-looking unencoded GET/DELETE refuse without a complete
database-frame change, while encoded literal deletion removes only its exact
key. The exact new test against the previous controller in a separate owned
worktree failed as intended (`HTTP 204 want 501` on raw DELETE), demonstrating
the regression detector's sensitivity. That negative-control failure is
separate from the new controller's passing tests. The finite model does not
cover URLs.

`formal/GCPStorageState.tla` is a **separate finite abstraction**, not a Go
refinement proof. It models two environments, two projects, one global bucket
name per environment, two object keys, unit-size payloads, one-object/one-unit
budget, and a two-generation exploration cutoff. The cutoff is not an API
generation limit. Synthetic project-equality policy abstracts the required
transaction callback. It does not prove GCP IAM, SQLite implementation, raw path
decoding, checksums, cryptography, HTTP, SDKs, pagination, persistence or auth
composition. The outside-repository entry fragment retains the original six
mutants and adds generation reuse/reset controls. Independent TLC 1.7.4 checking
of all eight used one worker, one active processor,
512 MiB maximum heap and the unchanged 60-second per-case timeout. The baseline
completed with 45,697 distinct states (8,810,049 generated), exit 0, in 29.981s.
The state counts match the prior run because all state variables, actions and
finite assignments were retained; only an invariant was added.
Each of the eight mutants exited 12 with its named invariant violation and an
actual trace: denied create / `DeniedFrame`, nonempty deletion / `NoOrphans`,
ignored generation / `GenerationRefusal`, ignored budget / `Budget`, wrong
environment read / `ReadIsolation`, ignored owner / `OtherProjectUnchanged`,
generation reuse and sequence reset / `GenerationFreshness`.
Classifier controls rejected a wrong invariant name, a successful exit offered
as a mutation result, and a parser failure offered as a baseline result;
two more controls reject the freshness traces offered under different invariant
names. All five classification controls rejected their incorrect inputs.
No bounds, property, configuration or timeout was weakened. This independent
run is **not a registered merge-gate pass**. Shared model registry and
applicability integration belong to the root integrator.

Official Go SDK source was inspected only, not installed or executed:
`googleapis/google-cloud-go` commit
`d081c0c95af1566b2284d2c6c9a43e2c87606dc9`, storage 1.70.0 (2026-10-22).
`storage/http_client.go` requests `projection=full` on common metadata reads;
`storage/writer.go` defaults to 16 MiB resumable chunks. The JSON API now accepts
both, but the **default Go SDK flow is not verified**: no Go client was executed.

### Official Python SDK acceptance

The official Python source moved from `googleapis/python-storage` to
`googleapis/google-cloud-python`; inspected monorepo commit
`2b4575f36f1441792e51efb9394b636940ed539d` reports storage **3.17.1**.
Its metadata reload defaults to `noAcl`; known-size uploads up to 8 MiB use
multipart. This leaf still caps payloads at 1 MiB. Python blob downloads use `/download/storage/v1/...` and append a
known generation. Those source observations motivated the new alias and
current-only selector; `download_test.go` passed their raw native contract
normally and under race. URL routing/selection is outside the finite model.

The earlier source-only draft is superseded by actual execution of
`test/e2e/crossprovider_official_storage.py` with `google-cloud-storage==3.17.1`,
`google-auth==2.62.1` and `requests==2.34.2`. It passed all twelve original exact
names, generation/CAS conditions, MD5 and exact bytes, pagination, missing/foreign
token and nonowner denials, restart and cleanup in two actual local CLIs. The
same run also exercised Azure's separately disclosed ten-key subset. Missing
packages still fail before processes or network; native/browser success is not
substituted for SDK execution.

The Google client receives an official `AuthorizedSession` with
`refresh_status_codes=()` and `max_refresh_attempts=0`. Anonymous credentials
cannot refresh after a simulator-token 401; disabling that OAuth retry exposes
the actual official HTTP error instead. The documented Client `_http` constructor
injection is considered private upstream and is explicitly pinned/tested here.
The server's GCP denial uses a native nested error object. No serializer or
status rewriting is performed. This configuration does not verify future
versions or the Go SDK defaults discussed above.

The same script runs `google-cloud-storage` and `google-api-python-client==2.199.0`
through simple, multipart and resumable uploads, an upload that a restart
interrupts, whole, ranged and chunked downloads, patch, copy, rewrite, rename,
forced bucket deletion, the 501 answers and the denials of another identity.

See [official SDK acceptance](acceptance/crossprovider-official-storage.md) for
the executed versions, local-only transport and evidence boundary. The successful
combined run used the integration working binary; final committed integration
CI remains separate.

## Primary references

Reviewed 2026-11-04; JSON API **v1**. These are specification inputs, not evidence
of real-cloud comparison. No authenticated Cloud Console screen was inspected.

- [JSON API reference](https://docs.cloud.google.com/storage/docs/json_api/v1)
- [Bucket creation](https://docs.cloud.google.com/storage/docs/json_api/v1/buckets/insert),
  [bucket deletion](https://docs.cloud.google.com/storage/docs/json_api/v1/buckets/delete)
- [Object upload](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/insert),
  [object get](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/get),
  [object listing](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/list),
  [object deletion](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/delete)
- [Object patch](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/patch),
  [copy](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/copy),
  [rewrite](https://docs.cloud.google.com/storage/docs/json_api/v1/objects/rewrite),
  [resumable uploads](https://docs.cloud.google.com/storage/docs/performing-resumable-uploads)
- [Object naming](https://docs.cloud.google.com/storage/docs/objects),
  [request preconditions](https://docs.cloud.google.com/storage/docs/request-preconditions)
- [JSON API path encoding](https://docs.cloud.google.com/storage/docs/request-endpoints#encoding),
  [distinct object ACL delete route](https://docs.cloud.google.com/storage/docs/json_api/v1/objectAccessControls/delete)
- [Cloud Storage checksum serialization](https://docs.cloud.google.com/storage/docs/json_api/v1/objects),
  [RFC3720 B.4 CRC examples](https://www.rfc-editor.org/rfc/rfc3720.html#appendix-B.4),
  [Go1.26.10 CRC golden numeric values](https://github.com/golang/go/blob/go1.26.10/src/hash/crc32/crc32_test.go),
  [Go1.26.10 MD5 golden digests](https://github.com/golang/go/blob/go1.26.10/src/crypto/md5/md5_test.go)
- [Pinned official SDK HTTP adapter](https://github.com/googleapis/google-cloud-go/blob/d081c0c95af1566b2284d2c6c9a43e2c87606dc9/storage/http_client.go),
  [writer](https://github.com/googleapis/google-cloud-go/blob/d081c0c95af1566b2284d2c6c9a43e2c87606dc9/storage/writer.go)
- [Pinned Python SDK blob transport](https://github.com/googleapis/google-cloud-python/blob/2b4575f36f1441792e51efb9394b636940ed539d/packages/google-cloud-storage/google/cloud/storage/blob.py),
  [metadata projection](https://github.com/googleapis/google-cloud-python/blob/2b4575f36f1441792e51efb9394b636940ed539d/packages/google-cloud-storage/google/cloud/storage/_helpers.py)

No source was copied from the SDK, Kumo or LocalStack into this native leaf.
Official SDK packages are pinned development dependencies for acceptance; the
simulator adds no SDK runtime dependency, runtime executable or outbound cloud
connection.
