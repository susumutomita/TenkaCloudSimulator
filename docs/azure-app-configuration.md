# Azure App Configuration

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Configuration stores hold real key-values, labels, locks, revisions and snapshots. They are kept across a restart with `--state`.

## Connect

1. Create a store through [Azure Resource Manager](azure-catalog.md) as `Microsoft.AppConfiguration/configurationStores`.
2. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-appconfig/<store>`. The simulator has no `<store>.azconfig.io` name and returns no endpoint in the resource.
3. Send the header `X-Simulator-Token` and `api-version=2026-04-01` in every request. This is the only served version; `azure-appconfiguration` 1.10.1 for Python uses it by default.

```python
from azure.appconfiguration import AzureAppConfigurationClient
from azure.core.pipeline.transport import RequestsTransport
import requests

session = requests.Session()
session.headers['X-Simulator-Token'] = token
client = AzureAppConfigurationClient.from_connection_string(
    'Endpoint=http://127.0.0.1:4566/_simulator/providers/azure-appconfig/settings-1;Id=local;Secret=bG9jYWw=',
    transport=RequestsTransport(session=session))
```

The client signs its requests with the `Id` and `Secret`, which can be any text and any base64 value. **The simulator does not check the signature.** It also checks no Microsoft Entra token and no role. Only the configured Azure owner (`--cloud-storage-owner`) may call the stores. Any other identity gets `403` before the simulator looks for the store, and a request without a valid access token gets `401`.

## Operations

The names are those of the [official specification](https://github.com/Azure/azure-rest-api-specs/tree/8254fa29b6360b48084554122a7c49f6c4237d84/specification/appconfiguration/data-plane/AppConfiguration/stable/2026-04-01). `HEAD` works wherever the specification has it.

| Operations | Path |
| --- | --- |
| `GetKeyValues` | `/kv` |
| `GetKeyValue`, `PutKeyValue`, `DeleteKeyValue` | `/kv/{key}` |
| `PutLock`, `DeleteLock` | `/locks/{key}` |
| `GetKeys`, `GetLabels`, `GetRevisions` | `/keys`, `/labels`, `/revisions` |
| `GetSnapshots`, `GetSnapshot`, `CreateSnapshot`, `UpdateSnapshot`, `GetOperationDetails` | `/snapshots`, `/snapshots/{name}`, `/operations` |

- **Filters** follow the [documented rules](https://learn.microsoft.com/en-us/azure/azure-app-configuration/rest-api-key-value#filtering): `abc`, `abc*`, up to five values with commas, `\` before a reserved character, `%00` for "no label", and up to five `tags`. `/revisions` also takes `*abc` and `*abc*`. Every other place of a wildcard is refused with `400`.
- **Conditions**: `If-Match` and `If-None-Match` work on key-values, locks, snapshots and lists.
- **Locks**: a locked key-value refuses changes and deletion with `409`. In the simulator, a lock and an unlock are changes: they give a new `ETag` and a new revision.
- **Past states**: `Accept-Datetime` returns the state at that time. Responses show whole seconds, so a time without a fraction means the end of its second.
- **Revisions** are listed newest first. `Range: items=0-2` selects a part. A deletion ends the last revision; it is not a revision itself.
- **Snapshots** copy their key-values in the request that creates them, so they are `ready` at once. An archived snapshot stays readable until its retention period ends, and then disappears.
- **Feature flags and Key Vault references** are key-values with a content type. The simulator returns them as they were stored. The client evaluates and resolves them.

## Limits

Azure sets these [limits](https://learn.microsoft.com/en-us/azure/azure-resource-manager/management/azure-subscription-service-limits): 10 KB for a key-value with its key, label, content type, tags and description; 256 characters for a key, a label, and the name and the value of a tag; 1 MB for a snapshot. Replaced revisions are kept for 7 days in the tiers Free and Developer and for 30 days in Standard and Premium. The retention period of a snapshot is 1 hour to 7 days or 1 hour to 90 days.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Key-values of a store | 1,000 |
| Snapshots of a store, with archived ones | 100 |
| Replaced revisions of a store | The newest 5,000 and 8 MiB. Older ones are dropped, so the history never blocks a write |
| Key-values and snapshots of all stores | 32 MiB |
| Page of a list, items of one `Range` | 100 |
| Request body | 128 KiB |

A full store answers `429` with the policy `Storage`. The simulator does not count requests, so the request quotas of the tiers do not apply.

## What is different or refused

- A member of a request body or a query parameter that the operation does not have is refused with `400`. `PutKeyValue` accepts and ignores `etag`, `last_modified` and `locked`, because the official clients send them.
- `resourceType` of `/labels`, which is documented but not in the specification of this version, is refused.
- `publicNetworkAccess` and `disableLocalAuth` of the store are stored settings without an effect here.
- Deleting a store, or its resource group, deletes its content at once. There are no deleted stores to recover.
- Replicas, customer-managed keys, access keys, Event Grid events, import and export do not exist.
- There is no console page. The [API reference](/_simulator/docs/azure-data.html) can send every request.

## Test

`test/e2e/azure_app_configuration.py` calls every operation through the official Python client, with a restart and a second team.
