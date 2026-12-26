# Google Cloud Secret Manager and Parameter Manager

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). Secret Manager keeps values such as passwords in numbered versions. Parameter Manager keeps configuration, and puts secrets into it when an application asks for it.

Store no real secret here. Values are plaintext in the state file, see [Where the values are](#where-the-values-are).

| API | Endpoint | Source of names, members and defaults |
| --- | --- | --- |
| Secret Manager, global and regional | `/_simulator/providers/gcp/secretmanager/v1/` | `secretmanager.v1`, revision 20260705, and the [REST reference](https://docs.cloud.google.com/secret-manager/docs/reference/rest) |
| Parameter Manager | `/_simulator/providers/gcp/parametermanager/v1/` | `parametermanager.v1`, revision 20260629, and the [REST reference](https://docs.cloud.google.com/secret-manager/parameter-manager/docs/reference/rest) |

Both definitions are those of `google-api-python-client` 2.199.0. The simulator serves HTTP and JSON only, no gRPC.

## Operations

A global secret is `projects/PROJECT/secrets/SECRET`. A regional one is `projects/PROJECT/locations/REGION/secrets/SECRET`, and has the same methods. The regions are `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`. Parameters can be in `global` as well.

| Method | Google IAM permission |
| --- | --- |
| `secrets.create`, `get`, `list`, `delete` | `secretmanager.secrets.create`, `get`, `list`, `delete` |
| `secrets.patch` | `secretmanager.secrets.update` |
| `secrets.addVersion` | `secretmanager.versions.add` |
| `secrets.versions.access`, `get`, `list`, `enable`, `disable`, `destroy` | `secretmanager.versions.access`, `get`, `list`, `enable`, `disable`, `destroy` |
| `parameters.create`, `get`, `list`, `delete` | `parametermanager.parameters.create`, `get`, `list`, `delete` |
| `parameters.patch` | `parametermanager.parameters.update` |
| `parameters.versions.create`, `get`, `list`, `delete`, `render` | `parametermanager.parameterVersions.create`, `get`, `list`, `delete`, `render` |
| `parameters.versions.patch` | `parametermanager.parameterVersions.update` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the secret. In Google Cloud the identity of a parameter needs a role on each secret that it renders. Here `render` reads the secrets of the same owner.

## Keep a secret

```sh
base=$ENDPOINT/_simulator/providers/gcp/secretmanager/v1/projects/tenkacloud-local/secrets
send() { curl -sS -X "$1" "$base$2" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d "$3"; }
send POST '?secretId=db' '{"replication":{"automatic":{}}}'
send POST /db:addVersion '{"payload":{"data":"aGVsbG8="}}'
curl -sS "$base/db/versions/latest:access" -H "X-Simulator-Token: $TOKEN"
```

- `latest` is the version that was made last, also when it is disabled or destroyed. Then `access` returns `400 FAILED_PRECONDITION` with its state.
- `versionAliases` gives versions a name. An alias and `latest` work with `get` and `access` only.
- `payload.dataCrc32c` is checked when a version is added. `access` always returns the checksum.
- Each change gives the secret or the version a new `etag`. A request with an old one is refused with `400 FAILED_PRECONDITION`.
- `expireTime` or `ttl` deletes the secret with all versions at that time.
- With `versionDestroyTtl`, `destroy` disables a version and erases the value after that time. `enable` or `disable` cancels this. Without it, `destroy` erases the value at once.
- `replication` is stored and returned. The simulator keeps one copy.

## Render a parameter

A version of a parameter with the format `JSON` or `YAML` can refer to secrets:

```yaml
user: app
password: __REF__(//secretmanager.googleapis.com/projects/tenkacloud-local/secrets/db/versions/latest)
```

`render` returns the stored text and the text with the values in the place of the references. As in the [examples of Google](https://docs.cloud.google.com/secret-manager/parameter-manager/docs/reference-secrets-in-parameter), the value goes in as it is, so one with a quote or a line break can make the result invalid. A reference can have quotes in the parentheses. It must name a secret of the same project, global or of any region. A parameter without a format returns its text without a change.

A version can have the CRC32C of its text in `payload.dataCrc32c`. A wrong one is refused, and a reply with the text always has it. This member is in the [published definition](https://parametermanager.googleapis.com/$discovery/rest?version=v1) since a later revision than the one above.

A version cannot be changed, only disabled. A disabled version has no value in a reply, and `render` refuses it. A parameter can be deleted when it has no versions.

## Where the values are

Each value is one row of the table `gcp_secret_values` or `gcp_parameter_values` in the state file, in plaintext. Only the user who runs the simulator can read that file. The simulated AWS Secrets Manager keeps its values in the same way. Only `access`, `render` and `parameters.versions.get` return a value. No error or log has one. Without `--state` the values are in memory only.

When a version is destroyed or deleted, its row is deleted and SQLite overwrites the place with zeros (`secure_delete`). A test reads the bytes of the whole file to check this. What waits for a time, the expiry of a secret or the end of `versionDestroyTtl`, happens at the next request to either API or at the next start, not at the exact time. The simulator has no control over these copies:

- SQLite writes the old page to its rollback journal during the change and then deletes that file. The disk can keep the bytes until something else uses the place.
- backups and copies of the state file that were made before.

## Limits

| Item | Limit |
| --- | --- |
| Value of a secret | 1 byte to 64 KiB (documented) |
| Value of a parameter | 1 byte to 1 MiB (documented) |
| References to secrets in a version of a parameter | 15 (documented) |
| Aliases, annotations of a secret | 50 (documented), 16 KiB in all (documented) |
| Time to an expiry | 60 seconds to 100 years (documented) |
| `versionDestroyTtl` | 1 to 1,000 days (documented) |
| Secrets, parameters | 100 each |
| Versions with a value | 100 of a secret or parameter |
| All values | 64 MiB of secrets, 64 MiB of parameters |
| Versions that `list` shows | Those with a value, and the destroyed ones among the newest 1,000 numbers of a secret |

The limits without "documented" are choices of the simulator. Above them the reply is `429 RESOURCE_EXHAUSTED`.

## What is refused

A member that the simulator does not serve returns `400 INVALID_ARGUMENT` with its path:

- `topics` and `rotation` of a secret. Google Cloud sends a message to Pub/Sub when a rotation is due and requires a topic for it.
- `customerManagedEncryption` and `kmsKey`. Values are not encrypted.
- `secretType`, `tags` and `policyMember`.
- `filter` and `orderBy` of the lists, and `requestId`.

A JSON or YAML value that does not parse is refused too, which is a choice of the simulator.

`enableManagedRotation`, `rotateSecret`, `getIamPolicy`, `setIamPolicy` and `testIamPermissions` return `501 UNIMPLEMENTED` with the reason. Parameter templates are not served.

The [API reference](/_simulator/docs/gcp-secret-manager.html) can send the same requests.
