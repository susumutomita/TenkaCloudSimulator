# Azure Table Storage

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Tables hold real typed entities with filters, pages, conditional changes and entity group transactions. They are kept across a restart with `--state`.

## Connect

1. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-table/<account>`. The account is the one that the host configures for Blob Storage and Queue Storage, `tenkacloudlocal` by default. It is not a resource of [Azure Resource Manager](azure-catalog.md).
2. Send the headers `X-Simulator-Token` and `x-ms-version: 2019-02-02` in every request. This is the only served version; `azure-data-tables` 12.7.0 for Python uses it by default.

```python
from azure.core.credentials import AzureNamedKeyCredential
from azure.core.pipeline.transport import RequestsTransport
from azure.data.tables import TableServiceClient
import requests

session = requests.Session()
session.trust_env = False  # no proxy of the environment gets the token
session.headers['X-Simulator-Token'] = token
service = TableServiceClient(
    'http://127.0.0.1:4566/_simulator/providers/azure-table/tenkacloudlocal',
    credential=AzureNamedKeyCredential('tenkacloudlocal', 'bG9jYWw='),
    transport=RequestsTransport(session=session, use_env_settings=False))
```

Write `127.0.0.1`, not `localhost`: the Python client takes `localhost` for the emulator of Azure Cosmos DB and then sends a different protocol.

The client signs its requests with the key, which can be any base64 value. **The simulator does not check the signature.** It also checks no shared access signature, no Microsoft Entra token and no role. Only the configured Azure owner (`--cloud-storage-owner`) may call the account. Any other identity gets `403`, and a request without a valid access token gets `401`.

## Operations

| Operation | Request |
| --- | --- |
| List, create, read and delete tables | `GET` and `POST /Tables`, `GET` and `DELETE /Tables('<table>')` |
| Query entities | `GET /<table>()` with `$filter`, `$select`, `$top` |
| Insert an entity | `POST /<table>` |
| Read an entity | `GET /<table>(PartitionKey='<key>',RowKey='<key>')` with `$select` |
| Replace, or insert or replace | `PUT` on the entity, with or without `If-Match` |
| Merge, or insert or merge | `PATCH` or `MERGE` on the entity, with or without `If-Match` |
| Delete an entity | `DELETE` on the entity with `If-Match` |
| Entity group transaction | `POST /$batch` with one change set, or with one query |

- **Types**: all eight types of the [data model](https://learn.microsoft.com/en-us/rest/api/storageservices/understanding-the-table-service-data-model) are kept. `Accept` or `$format` chooses `nometadata`, `minimalmetadata` (the default) or `fullmetadata`.
- **Filters** know `eq`, `ne`, `gt`, `ge`, `lt`, `le`, `and`, `or`, `not` and brackets. A constant must have the type of the property: `5` is an `Edm.Int32`, `5L` an `Edm.Int64`, `5.0` an `Edm.Double`; `datetime'…'`, `guid'…'` and `X'…'` are the others. In the simulator, a comparison with a property that has another type or does not exist is false, so its `not` is true.
- **Order**: by `PartitionKey`, then `RowKey`, compared by Unicode code points.
- **Pages** end with the headers `x-ms-continuation-NextPartitionKey` and `-NextRowKey`, or `-NextTableName`. Send them back as `NextPartitionKey`, `NextRowKey` and `NextTableName`.
- **Entity tags**: every change gives a later `Timestamp` and a new tag, also when the clock of the host goes back.
- **Transactions** are stored as a whole or not at all. The error of a failed one names the number of the operation, counted from 0.

## Limits

Azure sets these limits: 252 custom properties, 1 MiB for an entity, 64 KiB for a text (in UTF-16) or a binary value, 1,024 characters for a key, 255 for the name of a property, 15 comparisons in a filter, 1,000 items on a page, and 100 changes and 4 MiB in a transaction.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Tables | 100 |
| Entities of all tables | 10,000 and 64 MiB |
| Page | 4 MiB of JSON, with the names from `$select`, and 4 MiB of stored entities. At least one entity is sent |
| Filter | 32 KiB and 32 levels of brackets and `not` |
| Request body | 4 MiB for every operation |
| Address of a request in a batch | 32 KiB |

A full account answers `409` with the code `QuotaExceeded`, which Azure does not have. The simulator does not count requests.

## What is different or refused

- Table access policies, service properties and service statistics (`comp=`, `restype=`) and the header `X-HTTP-Method` are refused with `501`.
- Atom feeds are refused. Azure also serves only JSON in this version.
- An unknown query parameter, `If-None-Match`, and `If-Match` on an operation that has no use for it are refused with `400`.
- `timeout` must be a positive number and has no effect.
- The URL of a request in a batch must have the host of the batch itself, or no host. Another host is refused with `400`.
- A batch with more than one change set is refused as a whole. Azure processes the first change set.
- Deleting a table takes effect at once; the state `TableBeingDeleted` does not exist.
- Azure Cosmos DB for Table, geo-replication, encryption settings, network rules and metrics do not exist.
- There is no console page. The [API reference](/_simulator/docs/azure-data.html) lists the operations and sends requests, except a batch.

## Test

`test/e2e/azure_table_storage.py` calls the operations through the official Python client, with a restart and a second team.
