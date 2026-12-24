# Standard SSM parameters

The native JSON 1.1 service uses `X-Amz-Target: AmazonSSM.<operation>` at the
regional root endpoint. The existing console edits individual parameters. The
SDK/API also supports `DeleteParameters` for bounded batch cleanup; there is no
batch-delete console control.

## SecureString

Next to an AWS Emulator, the [default
policy](aws-service-routing.md#name-the-owners-in-a-policy-file) leaves Systems
Manager to the emulator, and `--aws-support-dir` [keeps the operator's
parameters](aws-service-routing.md#settings-that-you-make-once). This section
describes the service of the simulator itself.

The native API accepts `PutParameter` with `Type=SecureString` when the
authenticated standalone listener starts with `--ssm-key-file PATH` on
`127.0.0.1`. See the [SDK example](aws-service-routing.md#temporary-https-sdk-profile).
Use a separate service key per test environment. The simulator creates the
key once in a private file. Reuse its path with the same `--state` database.
Reopening encrypted records without the original key fails. The SDK profile
can be regenerated independently.

- The Standard tier accepts UTF-8 values of 1–4096 bytes. Only the local
  service key is supported. Omit `KeyId` or use `alias/aws/ssm` or its
  regional alias ARN. Custom KMS keys, advanced
  parameters, labels and parameter history are outside this implementation.
- `GetParameter`, `GetParameters` and `GetParametersByPath` return base64
  ciphertext by default. An authorized call with `WithDecryption=true` reads
  the clear value. `DescribeParameters` returns metadata only. The local
  default key permits use by principals with the corresponding SSM permission.
  An explicit denial of `kms:Encrypt` or `kms:Decrypt` on `*`, the local
  `key/aws-ssm` resource or the default alias takes precedence.
- Each write encrypts the value with AES-256-GCM and a fresh nonce, bound to
  its region, name and version. The ciphertext format is simulator-specific.
  Overwriting an encrypted parameter with a plaintext type is rejected.
  Names and descriptions remain readable. Never put secrets there.
- The key file grants access to data encrypted in the matching database.
  Keep both private. Use disposable test values. CloudFormation's SSM value
  resolver continues to accept only its documented plaintext types.

### Console

In Systems Manager, open **Parameter Store → Create parameter**, select
**SecureString**, enter the test value and save. The Overview page masks
the value as `******`. **Show** requests decryption and **Hide** discards the
displayed value. **Edit parameter** fetches the decrypted value for editing.
A version change between opening the details and starting the edit requires a
refresh. Saving only a description retains the plaintext. Saving a new value
increments the version. The simulator retains only the latest version.

See the AWS [console procedure](https://docs.aws.amazon.com/systems-manager/latest/userguide/parameter-create-console.html),
[versioning guide](https://docs.aws.amazon.com/systems-manager/latest/userguide/sysman-paramstore-versions.html)
and [decryption permissions](https://docs.aws.amazon.com/systems-manager/latest/userguide/ps-restrict-decryption.html).

## Batch deletion

[DeleteParameters](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameters.html)
accepts `Names`, an array of 1–10 names. This simulator retains its existing
Standard Parameter Store subset with the supported simulator
regions, parameter names of at most 1011 characters and 15 slashes, no reserved
`aws`/`ssm` prefix (case-insensitive), and no ARN, label or version selectors.
Names cannot contain spaces. A leading slash is part of the stored name.

- Validate the complete raw list before deduplication or mutation. Invalid names,
  nulls, duplicate JSON fields, unexpected fields and incorrectly cased fields
  fail with `ValidationException`.
- Authorize **`ssm:DeleteParameters`** against each distinct parameter ARN,
  including names that do not exist. `ssm:DeleteParameter` alone does not grant
  batch deletion. Explicit Deny wins; any denied target refuses the whole batch.
- Delete all present targets in one local SQLite transaction. Missing names are
  reported in `InvalidParameters`; deleted names are in `DeletedParameters`.
  Both arrays are always present. Each distinct name is reported once, preserving
  first-occurrence order within each array.
- A database, cancellation or commit failure before commit rolls back the batch
  and returns no success result. Commit is the success boundary; cancellation or
  loss of the HTTP connection after commit cannot undo a committed deletion.
- Other names, regions and separate team databases retain their state. A failed
  request does not confer access to names the caller was not allowed to inspect.

Atomicity, duplicate handling and response ordering are explicit simulator
bounds, not guarantees of identical AWS implementation behavior. AWS documents a
30-second wait before recreating deleted names; this simulator does **not** impose
that delay. A repeated batch reports already-deleted names as missing.

Use disposable parameter names when executing the API reference's destructive
example. Local host-token authentication is still required; dummy SDK signing
keys do not grant host access. Browser sessions restricted to a single parameter
cannot use the batch API. Service credentials, parameter history,
labels and broad SSM command/session support are outside this increment.
