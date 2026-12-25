# Azure Files

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Shares hold real directories and files, which clients write and read in ranges through the REST API. They are kept across a restart with `--state`.

A share cannot be mounted: nothing listens for SMB or NFS.

## Connect

1. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-files/<account>`. The account is the one that the host configures for Blob Storage, Queue Storage and [Table Storage](azure-table-storage.md), `tenkacloudlocal` by default. It is not a resource of [Azure Resource Manager](azure-catalog.md).
2. Send the header `X-Simulator-Token` in every request, and `x-ms-version` with one of the versions of the REST API from `2022-11-02` to `2026-10-06`. The official clients send their own version; `azure-storage-file-share` 12.27.1 for Python uses `2026-10-06`.

```python
from azure.core.credentials import AzureNamedKeyCredential
from azure.core.pipeline.transport import RequestsTransport
from azure.storage.fileshare import ShareServiceClient
import requests

session = requests.Session()
session.trust_env = False  # no proxy of the environment gets the token
session.headers['X-Simulator-Token'] = token
service = ShareServiceClient(
    'http://127.0.0.1:4566/_simulator/providers/azure-files/tenkacloudlocal',
    credential=AzureNamedKeyCredential('tenkacloudlocal', 'bG9jYWw='),
    transport=RequestsTransport(session=session, use_env_settings=False))
share = service.create_share('sales')
share.get_file_client('report.txt').upload_file(b'hello')
```

The client signs its requests with the key, which can be any base64 value. **The simulator does not check the signature.** It also checks no shared access signature, no Microsoft Entra token and no role. Only the configured Azure owner (`--cloud-storage-owner`) may call the account. Any other identity gets `403`, and a request without a valid access token gets `401`.

## Operations

| Operation | Request |
| --- | --- |
| List shares | `GET /?comp=list` with `prefix`, `marker`, `maxresults`, `include=metadata` |
| Create, read and delete a share | `PUT`, `GET` and `DELETE /<share>?restype=share` |
| Quota and tier, metadata, used bytes of a share | `PUT` with `&comp=properties` or `&comp=metadata`, `GET` with `&comp=stats` |
| Create, read and delete a directory | `PUT`, `GET` and `DELETE /<share>/<path>?restype=directory` |
| List a directory | `GET` with `&comp=list`, `prefix`, `marker`, `maxresults`, `include` |
| Create a file | `PUT /<share>/<path>` with `x-ms-type: file` and `x-ms-content-length`. From the version `2026-02-06` on, with up to 4 MiB of content |
| Write or clear a range | `PUT` with `?comp=range` and `x-ms-write: update` or `clear` |
| List the ranges with content | `GET` with `?comp=rangelist` |
| Read a file, and only its properties | `GET`, also with `x-ms-range` or `Range`, and `HEAD` |
| Delete a file | `DELETE` |
| Properties and size, metadata | `PUT` with `?comp=properties` or `?comp=metadata` |
| Rename a file or a directory in its share | `PUT` with `?comp=rename` and `x-ms-file-rename-source` |
| Lease a file | `PUT` with `?comp=lease` and `x-ms-lease-action: acquire`, `change`, `release` or `break` |
| Copy a file of the account | `PUT` with `x-ms-copy-source` |

- **Names** keep their letter case, and are compared without it. The [rules of Azure](https://learn.microsoft.com/en-us/rest/api/storageservices/naming-and-referencing-shares--directories--files--and-metadata) for characters, reserved names, length and depth are checked. Dots at the end of a name are dropped unless the request has `x-ms-allow-trailing-dot: true`.
- **Ranges** have pages of 512 bytes, as in Azure. Clearing a part of a page writes zeros, and the page stays in the list. A part of a file that was never written reads as zeros.
- **Leases** have no end (`x-ms-lease-duration: -1`). A leased file can be read without the lease ID, and changed only with it. The next change after a break ends the lease.
- **Attributes and times** of the file system can be set and are kept. A file with `ReadOnly` cannot be changed, deleted or overwritten; its properties and metadata can.
- **Entity tags**: every change gives a new tag, also when the clock of the host goes back. A lease does not change the tag.
- **Quota**: the sum of the sizes of all files in a share cannot grow over its quota. The size of a file counts, not only its ranges with content.

## Limits

Azure sets these limits: 4 MiB in a range, 5,000 items on a page, 10,000 ranges on a page, 255 characters in a name, 2,048 in a path, 250 levels of directories, 8 KiB of metadata, and 102,400 GiB of quota.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Shares | 100 |
| Files and directories of all shares | 10,000 |
| Stored content, names, metadata and headers | 64 MiB. Content counts in blocks of 4 KiB with 64 bytes for each; a file or a directory counts 512 bytes more than its texts |
| Size of a file | 1 GiB, with ranges that were never written |
| A header like `Content-Type` | 1 KiB |
| Address of a source of a copy or a renaming | 8 KiB |

A full account answers `409` with the code `QuotaExceeded`, which Azure does not have. The simulator does not count requests.

## What is different or refused

- Snapshots, soft delete, access policies, leases of shares, service properties, handles, Put Range from URL, symbolic and hard links and NFS shares are refused with `501`. So is every other `x-ms-` header that the simulator does not know in an operation, for example a structured body.
- There are no security descriptors. `x-ms-file-permission` can only be `inherit` on creation and `preserve` on a change. A permission key is refused with `501`, and no answer has one.
- A source of a copy or a renaming must be in the same account and have the host of the request. **The simulator calls no other address.** A copy is complete when the request ends, so it cannot be aborted. A signature in the URL of the source is ignored and is not stored.
- `If-` headers are refused with `400`: Azure Files has no conditional requests.
- A copy of a file to itself keeps the content, and sets the metadata and properties.
- The name of metadata comes back in lower case.
- The tier of a share changes at once and has no effect.
- A file that changes while it is sent ends the connection before the whole content is there. The client sees that its content is not complete.
- Answers with content have the header `Content-Security-Policy: sandbox; default-src 'none'`, so that a stored page does not act for its reader in a browser.
- `timeout` must be a positive number and has no effect.
- There is no console page. The [API reference](/_simulator/docs/azure-data.html) lists the operations and sends requests.

## Test

`test/e2e/azure_files.py` calls the operations through the official Python client, with a restart and a second team.
