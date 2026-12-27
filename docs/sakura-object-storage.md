# Sakura Object Storage

The optional Sakura provider serves the management API of Object Storage and its S3-compatible data API. Start it as [Sakura Disk metadata](sakura.md#explicit-startup) says; `--enable-sakura-disks` enables these APIs too. All paths below are under `/_simulator/providers/sakura`. Data is kept in SQLite rows of the simulator. No request leaves the machine.

The official sources are the [API definition](https://manual.sakura.ad.jp/api/cloud/objectstorage/) (1.7.1), the [list of S3-compatible operations and limits](https://manual.sakura.ad.jp/cloud/objectstorage/api.html), the [manual](https://manual.sakura.ad.jp/cloud/objectstorage/about.html) and [sacloud-sdk-go](https://github.com/sacloud/sacloud-sdk-go) v0.11.0. Where they say nothing, this page writes "simulator's choice".

In the example, `TOKEN` is the access token and `MARKER` is the public [protocol marker](sakura.md#native-http-contract), as `user:password`. The marker is the same for everyone and authorizes nothing.

```sh
BASE=http://127.0.0.1:4566/_simulator/providers/sakura
API=$BASE/cloud/zone/is1a/api/objectstorage/1.0
sakura() { curl -sS -u "$MARKER" -H "X-Simulator-Token: $TOKEN" -H 'X-Simulator-Principal: learner' "$@"; }
sakura -X POST $API/isk01/v2/account
sakura -X POST $API/isk01/v2/account/keys            # answers the secret once
sakura -X PUT  $API/fed/v1/buckets/photos -d '{"cluster_id":"isk01"}'
```

## Local console

Sign in on loopback as the configured owner and choose **Sakura Cloud → Object Storage**. Select Ishikari (`isk01`) or Tokyo (`tky01`). The site is independent of the IaaS zone. Create the site account first, then create a bucket. A bucket name must be unique across both sites.

Use **View usage** to check the object count and stored bytes reported by the management API. The count includes versions and delete markers. The byte total includes uploaded parts. Create a permission to specify which buckets a client may read or write. Access keys and object transfers remain API operations. The browser never requests a key or signs S3 requests.

Editing a permission replaces all its bucket settings. Before saving, the console reads the permission again and asks you to refresh if it has changed. The management API offers no conditional update. Another client can still write between that read and the update.

Delete all versions, delete markers and incomplete uploads through the data API before deleting a bucket. A deleted name remains reserved through the end of the month in Japan. Deleting a permission also deletes its keys. Deleting a site account removes its permissions and keys and requires an empty bucket list. The console asks for the bucket name, permission ID or account ID before deletion. If a write succeeds but refreshing fails, refresh the list to check the saved state before trying again.

The [public control panel guide](https://manual.sakura.ad.jp/cloud/objectstorage/basic.html) describes the corresponding operations. This is a local view of the supported subset. No authenticated comparison with the hosted control panel was performed.

## Management API

Prefix `/cloud/zone/is1a/api/objectstorage/1.0/`. The zone in it is a fixed part of the official URL and does not follow `--sakura-zone`. A result is `{"data": …}`, a refusal `{"error": {"code", "message", "trace_id", "errors": […]}}`.

| Paths | Methods |
|---|---|
| `fed/v1/clusters`, `fed/v1/clusters/{id}` | GET |
| `fed/v1/buckets/{name}` | PUT, DELETE |
| `{site}/v2/account` | GET, POST, DELETE |
| `{site}/v2/account/keys`, `…/keys/{id}` | GET, POST, DELETE |
| `{site}/v2/permissions`, `…/{id}` | GET, POST, PUT, DELETE |
| `{site}/v2/permissions/{id}/keys`, `…/keys/{key_id}` | GET, POST, DELETE |
| `{site}/v2/buckets`, `…/{name}/usage`, `…/{name}/quota`, `…/{name}/penalty` | GET |
| `{site}/v2/status`, `{site}/v2/quota` | GET |

* **Sites.** `isk01` (`jp-north-1`) and `tky01` (`jp-east-1`), both of the standard plan. `s3_endpoint` and `endpoint_base` name the local data endpoint, so that a client which follows them stays on this machine. `control_panel_url` and `s3_endpoint_for_control_panel` are empty, because there is no control panel here; `api_zone` and `storage_zone` are empty lists.
* **Order.** A site account comes before buckets, keys and permissions. It cannot be deleted while it has buckets; deleting it deletes its permissions and keys.
* **Buckets.** Names have 3 to 63 lower-case letters, digits and hyphens and are unique over both sites. A bucket with an object, an old version, a delete marker or an unfinished multipart upload cannot be deleted. As documented, the name of a deleted bucket cannot be used again in the same month (Japan time). Deleting a bucket takes it out of the permissions.
* **Penalty.** Always 404: a write over a limit is refused at once, so no bucket is ever penalized.
* **Refused.** The `plan` paths answer 405, the documented answer of a site without the archive plan. Replication, `replicable-targets`, `encryption`, `plans` and `metering` answer 501.

## Data API

The endpoint of a site is `/s3.isk01.sakurastorage.jp` or `/s3.tky01.sakurastorage.jp` under the provider, with path-style addresses. Requests are signed with signature version 4, service `s3` and the region of the site (simulator's choice: another region is refused).

```python
import boto3
s3 = boto3.client('s3', endpoint_url=BASE + '/s3.isk01.sakurastorage.jp', region_name='jp-north-1',
                  aws_access_key_id=KEY, aws_secret_access_key=SECRET)
def local(request, **_):
    request.headers['X-Simulator-Token'] = TOKEN
    request.headers['X-Simulator-Principal'] = 'learner'   # only with the operator token
s3.meta.events.register('before-send.s3', local)
```

A client needs an endpoint with a path and a way to add a header. minio-go takes no path in its endpoint and cannot be used.

Every operation of the official list is served: GET Service; HEAD Bucket; GET Bucket Location; List Objects v1 and v2; GET Bucket Object Versions; PUT/GET Bucket Versioning, ACL and CORS, DELETE Bucket CORS; PUT/GET/HEAD/DELETE Object; Copy Object; Multi-Object Delete; Object Tagging and ACL; the multipart operations with Upload Part Copy, List Parts and List Multipart Uploads; presigned GET and HEAD. Any other operation, query parameter or `x-amz-*` header answers 501 `NotImplemented` and changes nothing. That includes creating and deleting buckets, which belong to the management API, encryption headers, conditional writes, `response-*` parameters and ACLs in XML.

* **Checksums.** As documented, a wrong `Content-MD5` is refused and any other checksum is accepted without a comparison. The signed hash of the payload and the signatures of aws-chunked bodies are verified.
* **ACL.** `private` (default) and `public-read` for buckets and objects, through `x-amz-acl`. A public bucket opens its object list, a public object its bytes, to a request without an access key. An ACL given with PUT, Copy or a multipart upload belongs to the new version only.
* **CORS.** The configuration is checked, kept and answered. It has no effect: the host refuses every cross-origin request before this API sees it.
* **Versions.** Off, `Enabled` and `Suspended`, with version IDs, the `null` version and delete markers. An empty or malformed `versionId` is refused.
* **Listings.** `NextVersionIdMarker` and `NextUploadIdMarker` are the ID with a place in the order (simulator's choice), so a client may delete what a page shows before it asks for the next one. The bare ID of a version or upload that still exists is a marker, too.
* **Ranges.** One range per request; several are answered with the whole object. `If-Range` takes an ETag or a date; if it does not match, the answer is the whole object.
* **Multipart.** Every part but the last has at least 5 MiB.
* **Keys.** 1 to 1024 bytes of UTF-8, taken as they are written, also with empty, `.` or `..` path segments. A key with a control character other than a tab or a line break is refused, because the XML of a listing cannot return it. A key in Multi-Object Delete or in a copy source follows the same rule.

## Who may do what

1. The host asks for its token (`X-Simulator-Token`) on every request, also on presigned URLs and public objects. There is no entry without it.
2. The provider admits only the configured owner; another participant gets 403.
3. The management API also asks for the fixed Basic marker, which is no credential. For the data API the access key decides:

| Key | May |
|---|---|
| of the site account | everything in the site |
| of a permission with `can_read` | read operations of the named buckets |
| of a permission with `can_write` | write and delete operations of the named buckets |

As documented, the key of a permission cannot list buckets. Bucket ACL, CORS and versioning need the key of the site account (simulator's choice; the manual does not say). A copy needs `can_read` on its source. Changing the ACL of a saved object needs `can_read` and `can_write` or the key of the site account (simulator's choice): otherwise a key that may only write could open what it may not read.

An access key is a random value of this simulator (`SAKURASIM…`, secret `dummy/…`) and works nowhere else. It selects a permission; without the host token it opens nothing. The secret is answered once and stays readable in the private state database, because a signature cannot be checked without it. Real credentials do not belong here.

## Limits

| | Simulator | Service |
|---|---|---|
| Buckets, permissions, keys per permission, buckets per permission, account keys | 20, 30, 1, 20, 1 | the same |
| One PUT or part | 8 MiB | not stated |
| One object joined from parts | 32 MiB | 5 TiB |
| All versions and parts together, with their keys, headers and tags | 64 MiB | 10 TiB per bucket |
| All versions, delete markers, unfinished uploads and parts together | 10,000 | 10,000,000 objects per bucket |
| User metadata, tags | 2 KB, 10 | not stated |
| CORS configuration | 64 KiB | not stated |
| Object bytes in memory for all requests at once | 128 MiB | not stated |

The `quota` operations answer the simulator's values. The count and size limits hold for all buckets together. A write over them answers 403 `UsageLimit`. A request that would need more memory than the last row answers 503 `SlowDown`, which SDKs try again. The request rate is not limited.

## Not implemented

The archive site and plan changes, replication, encryption with a KMS key, metering and charges, virtual-hosted addresses, access logs, a browser for object contents, and Terraform checks.

## Verification

`go test ./internal/sakura/objectstorage` covers the decisions. `test/e2e/sakura_object_storage.py` runs the built binary with boto3, restarts it, and checks that another process holds nothing. `test/e2e/sakura_object_storage_console.py` exercises the management console in Chromium and checks the same bucket with boto3 and the management API.
