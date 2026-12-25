# Azure Key Vault

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Key vaults hold real secrets and software keys with versions, soft delete and purge protection. The keys sign and encrypt. Everything is kept across a restart with `--state`.

**Use dummy values only. Secret values and private keys are stored without encryption** in the SQLite state file of the simulator. The simulator creates the file with mode `0600`, so that only the user that runs it can read it. On Windows this mode has no effect. It does not change the mode of a file that already exists. This is the same as for [Secrets Manager](secrets-manager.md) and [KMS](kms.md). There is no HSM, no envelope encryption and no secure erasure: whoever reads the file, or a copy of it, reads every value. Values and private keys are in no list, no error message and no log. Every response carries `X-Simulator-Encryption: none`.

## Connect

1. Create a vault through [Azure Resource Manager](azure-catalog.md) as `Microsoft.KeyVault/vaults`.
2. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-keyvault/<vault>`.
3. Send the header `X-Simulator-Token` and `api-version=2026-04-01` in every request. The versions `2025-07-01` and `7.6` are served too. They differ only in certificates, symmetric keys and external keys, which the simulator does not have.

The official clients accept only `https` addresses, and they read the name of an object from an identifier in the form of Azure. So the simulator writes `id`, `kid`, `recoveryId` and `nextLink` as `https://<vault>.vault.azure.net/…`, and the client needs an adapter that sends these addresses to the simulator:

```python
import time
from urllib.parse import urlsplit

from azure.core.credentials import AccessToken
from azure.core.pipeline.transport import RequestsTransport
from azure.keyvault.secrets import SecretClient
import requests
from requests.adapters import HTTPAdapter


class Simulator(HTTPAdapter):
    def send(self, request, **options):
        target = urlsplit(request.url)
        vault = target.hostname.removesuffix('.vault.azure.net')
        request.url = f'http://127.0.0.1:4566/_simulator/providers/azure-keyvault/{vault}{target.path}?{target.query}'
        return super().send(request, **options)


class NoSignIn:
    def get_token(self, *scopes, **options):
        return AccessToken('not-checked', int(time.time()) + 3600)


session = requests.Session()
session.trust_env = False  # no proxy of the environment gets the token and the secrets
session.headers['X-Simulator-Token'] = token
session.mount('https://', Simulator())
client = SecretClient('https://vault-1.vault.azure.net', NoSignIn(), transport=RequestsTransport(session=session, use_env_settings=False))
```

`KeyClient` and `CryptographyClient` of `azure-keyvault-keys` take the same arguments. Without the adapter, a program that follows an identifier or a `nextLink` leaves the simulator. Never send the simulator's token to such an address.

An official client first sends a request without its body and without a token, and expects `401` with a challenge. The simulator answers so, and only so, when an operation needs a body and the request has neither. The challenge names `login.invalid`, which does not exist, so do not use a credential that signs in.

**The simulator does not read the bearer token.** It checks no Microsoft Entra token, no role and no access policy. Only the configured Azure owner (`--cloud-storage-owner`) may call the vaults. Any other identity gets `403` before the simulator looks for the vault, and a request without a valid access token gets `401`.

## Operations

The names are those of the official specification of [secrets](https://github.com/Azure/azure-rest-api-specs/tree/8254fa29b6360b48084554122a7c49f6c4237d84/specification/keyvault/data-plane/Secrets/stable/2026-04-01) and [keys](https://github.com/Azure/azure-rest-api-specs/tree/8254fa29b6360b48084554122a7c49f6c4237d84/specification/keyvault/data-plane/Keys/stable/2026-04-01). A path without a version means the latest one.

| Operations | Path |
| --- | --- |
| `SetSecret`, `DeleteSecret`, `GetSecrets`, `GetSecretVersions` | `/secrets/{name}`, `/secrets`, `/secrets/{name}/versions` |
| `GetSecret`, `UpdateSecret` | `/secrets/{name}/{version}` |
| `CreateKey`, `ImportKey`, `RotateKey`, `DeleteKey`, `GetKeys`, `GetKeyVersions` | `/keys/{name}/create`, `/keys/{name}`, `/keys/{name}/rotate`, `/keys`, `/keys/{name}/versions` |
| `GetKey`, `UpdateKey` | `/keys/{name}/{version}` |
| `encrypt`, `decrypt`, `wrapKey`, `unwrapKey`, `sign`, `verify` | `/keys/{name}/{version}/encrypt` and so on |
| `GetDeletedSecrets`, `GetDeletedSecret`, `RecoverDeletedSecret`, `PurgeDeletedSecret`, and the same for keys | `/deletedsecrets`, `/deletedsecrets/{name}`, `/deletedsecrets/{name}/recover`, `/deletedkeys` and so on |

- **Secrets**: the times `nbf` and `exp` only inform, so a secret can be read outside of them. A disabled version cannot be read.
- **Keys**: RSA with 2,048, 3,072 or 4,096 bits, and EC with the curves P-256, P-384 and P-521. An answer holds the public part only.
- **Algorithms**: `RSA-OAEP-256`, `RSA-OAEP` and `RSA1_5`; `RS256`, `RS384`, `RS512`, `PS256`, `PS384`, `PS512` and `RSNULL`; `ES256`, `ES384` and `ES512`, each with its own curve. Microsoft [does not recommend](https://learn.microsoft.com/en-us/azure/key-vault/keys/about-keys-details) `RSA-OAEP` and `RSA1_5`.
- **Use of a key**: `key_ops` can forbid operations. A disabled key does nothing. Outside of `nbf` and `exp`, a key only decrypts, unwraps and verifies.
- **Rotation**: `RotateKey` adds a version with a new key of the same type and size. In the simulator it keeps the tags and `key_ops`, and does not take over `nbf` and `exp`. The old version keeps working.
- **Lists** are in the order of creation.

## Deletion

A deleted secret or key stays for the retention period of the vault, 90 days or `softDeleteRetentionInDays` (7 to 90). It can then only be listed, read without its value, recovered or purged, and its name cannot be used again (`409`). At the end of the period it is purged, with the next request to any vault or at the next start of the simulator. With `enablePurgeProtection` it cannot be purged before (`403`). As in Azure, soft delete and purge protection cannot be turned off again, and the period cannot be changed after the vault was created. A vault that was created with `enableSoftDelete: false` deletes at once.

**Deleting the vault, or its resource group, deletes all its secrets and keys at once and for good, also with purge protection.** Azure keeps a deleted vault for the same period; the simulator does not. Deleted rows can leave traces in the state file until SQLite uses the space again.

## Limits

Azure sets these limits: 25 KB for a secret value, 255 characters for a content type, 15 tags, 512 characters for the name and the value of a tag of a secret and 256 of a key, 127 characters for a name, and 25 items on a page.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Secrets of a vault, and keys of a vault, with the deleted ones | 100 each |
| Versions of a secret or a key | 100 |
| Content of a vault, with 256 bytes for each version | 8 MiB |
| Content of all vaults | 32 MiB |
| Request body | 256 KiB |
| Keys that are made at the same time | 1; the next request waits, for at most 10 seconds |

A write over these limits gets `409` with the code `QuotaExceeded`. The simulator does not count requests. It answers `429` with the code `Throttled` only when a request has waited for 10 seconds to make a key.

## What is different or refused

- Refused with `501`: backup and restore, rotation policies, key release and attestation, secure wrap and unwrap, random bytes, certificates and storage account keys.
- Refused with `400`: HSM keys, symmetric keys, the curve P-256K, exportable keys, a public exponent other than 65,537 for a new key, and `Hsm: true` for an imported one.
- An imported RSA key needs `p` and `q`. Its `kid` is ignored, because the vault gives it a new identifier.
- A member of a request body or a query parameter that the operation does not have is refused with `400`.
- A vault with `publicNetworkAccess` `Disabled` answers `403` with the inner code `ForbiddenByConnection` to every request for its content, and one with `networkAcls.defaultAction` `Deny` answers `403` with `ForbiddenByFirewall`. The simulator has no private endpoint and no trusted service, and it does not evaluate `ipRules` and `virtualNetworkRules`, so nothing reaches such a vault.
- `accessPolicies` and `enableRbacAuthorization` of the vault are stored settings without an effect here.
- The attributes `created`, `updated`, `recoveryLevel` and `recoverableDays` in a request are ignored.
- No other simulated service reads a vault: Key Vault references of App Configuration are not resolved, and customer-managed keys do not exist.
- There is no console page. The [API reference](/_simulator/docs/azure-data.html) lists the operations and sends requests.

## Test

`test/e2e/azure_key_vault.py` calls every operation through the official Python clients, with a restart and a second team, and checks signatures outside of the simulator.
