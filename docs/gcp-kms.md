# Google Cloud Key Management Service

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). Cloud KMS keeps keys and uses them for a caller who never sees them. The keys of the simulator are real: AES-256-GCM encrypts, and `openssl` or a library verifies the signatures with the public key. The simulator makes all of them in software, with the Go standard library.

Do not use these keys for real data. Their material is plaintext in the state file, see [Where the keys are](#where-the-keys-are).

The endpoint is `/_simulator/providers/gcp/cloudkms/v1/`. Names, members and defaults follow `cloudkms.v1`, revision 20260806, of `google-api-python-client` 2.199.0 and the [REST reference](https://docs.cloud.google.com/kms/docs/reference/rest). The simulator serves HTTP and JSON only, no gRPC.

## Operations

| Method under `projects.locations.keyRings` | Google IAM permission |
| --- | --- |
| `create`, `get`, `list` | `cloudkms.keyRings.create`, `get`, `list` |
| `cryptoKeys.create`, `get`, `list` | `cloudkms.cryptoKeys.create`, `get`, `list` |
| `cryptoKeys.patch`, `updatePrimaryVersion` | `cloudkms.cryptoKeys.update` |
| `cryptoKeys.encrypt`, `cryptoKeyVersions.rawEncrypt` | `cloudkms.cryptoKeyVersions.useToEncrypt` |
| `cryptoKeys.decrypt`, `cryptoKeyVersions.asymmetricDecrypt`, `rawDecrypt` | `cloudkms.cryptoKeyVersions.useToDecrypt` |
| `cryptoKeyVersions.asymmetricSign`, `macSign` | `cloudkms.cryptoKeyVersions.useToSign` |
| `cryptoKeyVersions.macVerify` | `cloudkms.cryptoKeyVersions.useToVerify` |
| `cryptoKeyVersions.getPublicKey` | `cloudkms.cryptoKeyVersions.viewPublicKey` |
| `cryptoKeyVersions.create`, `get`, `list`, `patch`, `destroy`, `restore` | `cloudkms.cryptoKeyVersions.create`, `get`, `list`, `update`, `destroy`, `restore` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the key.

The locations are `global`, `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.

## Encrypt and decrypt

```sh
base=$ENDPOINT/_simulator/providers/gcp/cloudkms/v1/projects/tenkacloud-local/locations/us-east1/keyRings
send() { curl -sS -X "$1" "$base$2" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d "$3"; }
send POST '?keyRingId=app' '{}'
send POST '/app/cryptoKeys?cryptoKeyId=disk' '{"purpose":"ENCRYPT_DECRYPT"}'
send POST /app/cryptoKeys/disk:encrypt '{"plaintext":"aGVsbG8="}'
```

| Purpose | Algorithms |
| --- | --- |
| `ENCRYPT_DECRYPT` | `GOOGLE_SYMMETRIC_ENCRYPTION`, the default |
| `RAW_ENCRYPT_DECRYPT` | `AES_128_GCM`, `AES_256_GCM` |
| `ASYMMETRIC_SIGN` | `EC_SIGN_P256_SHA256`, `EC_SIGN_P384_SHA384`, `EC_SIGN_ED25519`, `RSA_SIGN_PSS_*`, `RSA_SIGN_PKCS1_*`, `RSA_SIGN_RAW_PKCS1_*` |
| `ASYMMETRIC_DECRYPT` | `RSA_DECRYPT_OAEP_*` |
| `MAC` | `HMAC_SHA1`, `HMAC_SHA224`, `HMAC_SHA256`, `HMAC_SHA384`, `HMAC_SHA512` |

- `encrypt` uses the primary version of a key. `decrypt` finds the version that encrypted, which must be enabled.
- A ciphertext of `encrypt` is bound to its key, its version and the additional data. Its format is that of the simulator, because Google documents none. Google Cloud cannot decrypt it, and the simulator cannot decrypt one of Google Cloud.
- `rawEncrypt` returns AES-GCM with a tag of 16 bytes at the end. Another tool with the same key could read it. The simulator makes the initialization vector and refuses one from the caller, which is a choice of the simulator: with a repeated vector AES-GCM protects nothing.
- A request can have the CRC32C of each input. A wrong one is refused with `400 INVALID_ARGUMENT`. The reply says which checksums it verified and has one for each output, as in [data integrity](https://docs.cloud.google.com/kms/docs/data-integrity-guidelines).
- An RSA key takes up to some seconds to make. The simulator makes one at a time. When five requests are at it, the next one is refused with `429 RESOURCE_EXHAUSTED`. The reply comes when the key is there, so a version is never `PENDING_GENERATION`, the first state of an asymmetric key [in Google Cloud](https://docs.cloud.google.com/kms/docs/key-states).

## Versions, rotation and destruction

A key has versions with numbers from 1. `cryptoKeyVersions.create` adds one, and `updatePrimaryVersion` makes one the primary version. `patch` with the mask `state` enables or disables a version. A version [that is not enabled](https://docs.cloud.google.com/kms/docs/key-states#symmetric_encryption) can be the primary one too. `encrypt` is then refused.

With `rotationPeriod` and `nextRotationTime` the simulator makes a new primary version when the time has come. If several times passed while the simulator did not run, it makes one version for all of them. A key at its limit of versions keeps its primary version.

`destroy` does not erase at once. The version is `DESTROY_SCHEDULED` for the `destroyScheduledDuration` of the key: 30 days, or from 24 hours to 120 days if the key was created with it. Until then `restore` brings it back as `DISABLED`. After that the version is `DESTROYED` and nothing that it encrypted can be decrypted.

## Where the keys are

The material of a version is one row of the table `gcp_kms_material` in the state file, in plaintext. Only the user who runs the simulator can read that file. The simulated AWS KMS keeps its keys in the same way. No reply, error or log has the material. Without `--state` it is in memory only.

When a version is destroyed, its row is deleted and SQLite overwrites the place with zeros (`secure_delete`). A test reads the bytes of the whole file to check this. The simulator does this at its next start or at the next request to Cloud KMS after the time has passed, not at the exact time. It has no control over these copies:

- SQLite writes the old page to its rollback journal during the change and then deletes that file. The disk can keep the bytes until something else uses the place.
- backups and copies of the state file that were made before.

## Limits

| Item | Limit |
| --- | --- |
| Plaintext, additional data, data to sign | 64 KiB each (documented) |
| `rotationPeriod` | 24 to 876,000 hours (documented) |
| Key rings | 100 |
| Keys | 1,000 |
| Versions that are not destroyed | 100 of a key, 2,000 of the project |
| Versions that `list` shows | Those that are not destroyed, and the destroyed ones among the newest 1,000 numbers of a key |

The limits without "documented" are choices of the simulator. Above them the reply is `429 RESOURCE_EXHAUSTED`.

## What is refused

A member that the simulator does not serve returns `400 INVALID_ARGUMENT` with its path:

- protection levels other than `SOFTWARE`. The simulator has no hardware and reaches no external key manager.
- `importOnly`, `cryptoKeyBackend`, `keyAccessJustificationsPolicy` and other members of keys that the simulator does not make itself.
- algorithms outside the table above, such as AES-CBC, AES-CTR, secp256k1 and those against quantum computers.
- `filter`, `orderBy` and `versionView` of the lists.

These methods return `501 UNIMPLEMENTED` with the reason: `generateRandomBytes`, which Cloud KMS [serves from hardware only](https://docs.cloud.google.com/kms/docs/generate-random), `import`, `importJobs`, `ekmConnections`, `decapsulate`, and `getIamPolicy`, `setIamPolicy` and `testIamPermissions`. So do the methods that [delete](https://docs.cloud.google.com/kms/docs/delete-kms-resources) key rings, keys and versions: only `destroy` erases material.

The [API reference](/_simulator/docs/gcp-kms.html) can send the same requests.
