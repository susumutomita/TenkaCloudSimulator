# AWS Payment Cryptography

The simulator serves two official models over one local key store: the control plane `payment-cryptography` (JSON 1.0, target prefix `PaymentCryptographyControlPlane`) and the data plane `payment-cryptography-data` (REST JSON). Both are signed as `payment-cryptography`. Each team runs its own process, SQLite database and token authority, and every Region has its own keys and aliases.

This is not a hardware security module. Keys are generated from the operating system's random source and stored unwrapped in the team's SQLite database. Nothing here is PCI PIN, PCI P2PE or FIPS 140 evidence. Use synthetic card data only. No operation returns key material, and the simulator stores and logs no request or response data of a cryptographic request.

The operations, members and errors are those of the pinned botocore 1.41.6 models. The rules below were read on the official pages named beside them on 2026-12-10.

## Control plane

| Operations | Local behaviour |
| --- | --- |
| [CreateKey](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_CreateKey.html), [GetKey](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_GetKey.html), [ListKeys](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_ListKeys.html) | CreateKey generates a symmetric key and returns its metadata and key check value. `KeyIdentifier` is a key ARN, an alias name or an alias ARN. ListKeys filters by `KeyState`. |
| [StopKeyUsage](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_StopKeyUsage.html), [StartKeyUsage](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_StartKeyUsage.html) | Disable and enable a key. A disabled key reports `UsageStopTimestamp` and an enabled key `UsageStartTimestamp`, as the examples of "Enabling and disabling keys" show. |
| [DeleteKey](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_DeleteKey.html), [RestoreKey](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_RestoreKey.html) | DeleteKey disables the key and schedules deletion after `DeleteKeyInDays` (3 to 180, default 7). RestoreKey cancels it during the waiting period and leaves the key disabled. |
| [CreateAlias](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_CreateAlias.html), GetAlias, ListAliases, [UpdateAlias](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_UpdateAlias.html), DeleteAlias | An alias names at most one key of its Region. UpdateAlias without `KeyArn` removes the association. ListAliases filters by `KeyArn`. |
| [TagResource](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_TagResource.html), UntagResource, ListTagsForResource | Tags of a key, at most 50. |

### Key attributes

CreateKey accepts `KeyClass` `SYMMETRIC_KEY` with the key usages, key algorithms and combinations of key modes of use of the section "Symmetric Keys" of [Understanding key attributes](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/keys-validattributes.html), copied without change:

| Key usage | Key algorithms | Key modes of use |
| --- | --- | --- |
| `TR31_B0_BASE_DERIVATION_KEY`, `TR31_E0_EMV_MKEY_APP_CRYPTOGRAMS`, `TR31_E1_EMV_MKEY_CONFIDENTIALITY`, `TR31_E2_EMV_MKEY_INTEGRITY`, `TR31_E4_EMV_MKEY_DYNAMIC_NUMBERS`, `TR31_E5_EMV_MKEY_CARD_PERSONALIZATION`, `TR31_E6_EMV_MKEY_OTHER` | TDES_2KEY, TDES_3KEY, AES_128, AES_192, AES_256 | {DeriveKey}, {NoRestrictions} |
| `TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY`, `TR31_K0_KEY_ENCRYPTION_KEY`, `TR31_K1_KEY_BLOCK_PROTECTION_KEY`, `TR31_P0_PIN_ENCRYPTION_KEY` | TDES_2KEY, TDES_3KEY, AES_128, AES_192, AES_256 | {Encrypt, Decrypt, Wrap, Unwrap}, {Encrypt, Wrap}, {Decrypt, Unwrap}, {NoRestrictions} |
| `TR31_C0_CARD_VERIFICATION_KEY`, `TR31_M6_ISO_9797_5_CMAC_KEY`, `TR31_V1_IBM3624_PIN_VERIFICATION_KEY`, `TR31_V2_VISA_PIN_VERIFICATION_KEY` | TDES_2KEY, TDES_3KEY, AES_128, AES_192, AES_256 | {Generate}, {Verify}, {Generate, Verify}, {NoRestrictions} |
| `TR31_M1_ISO_9797_1_MAC_KEY`, `TR31_M3_ISO_9797_3_MAC_KEY` | TDES_2KEY, TDES_3KEY | {Generate}, {Verify}, {Generate, Verify}, {NoRestrictions} |
| `TR31_M7_HMAC_KEY` | TDES_2KEY, TDES_3KEY, AES_128, AES_192, AES_256 and HMAC_SHA224, HMAC_SHA256, HMAC_SHA384, HMAC_SHA512 | {Generate}, {Verify}, {Generate, Verify}, {NoRestrictions} |

That page lists TDES and AES algorithms for `TR31_M7_HMAC_KEY`; [Creating keys](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/create-keys.html) and [Key types for specific data operations](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/crypto-ops-validkeys-ops.html) use the four HMAC algorithms for it, so the simulator accepts both sets. Many of these keys can be created but are used by no operation the simulator serves (see the data plane).

Refused with `ValidationException`, storing nothing: every other combination; `KeyClass` `ASYMMETRIC_KEY_PAIR`, `PRIVATE_KEY` and `PUBLIC_KEY` (RSA and ECC keys need certificates of the service's certificate authority); `TR31_P1_PIN_GENERATION_KEY`, which that page does not list; `DeriveKeyUsage`; a non-empty `ReplicationRegions`; a repeated tag key.

`KeyCheckValue` follows the definition in the CreateKey reference: TDES keys encrypt eight zero bytes (`ANSI_X9_24`), AES keys compute the CMAC of sixteen zero bytes (`CMAC`), HMAC keys compute the HMAC of an empty message (`HMAC`); the leftmost three bytes are returned. Another `KeyCheckValueAlgorithm` for the key's algorithm is refused. AWS does not publish the length of a generated HMAC key; the simulator uses the output length of the key's hash.

### Lifecycle

Key state is derived from the engine clock on every read; no background work runs. `CREATE_COMPLETE` becomes `DELETE_PENDING` on DeleteKey and `DELETE_COMPLETE` at `DeletePendingTimestamp`, which then is reported as `DeleteTimestamp`. [Deleting keys](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/keys-deleting.html) says the real waiting period can be up to 24 hours longer; the simulator uses the scheduled time exactly.

Choices the simulator makes where AWS documents no rule:

- GetKey and ListKeys report a deleted key as `DELETE_COMPLETE` for 30 days, then it returns `ResourceNotFoundException`. AWS publishes no retention.
- The stored key material and the tags of a deleted key are erased by the next CreateKey in that Region. Until then the material is unusable: every use is refused from the deadline on.
- A lifecycle call in the wrong state returns `ConflictException`: DeleteKey on a key that is pending deletion, RestoreKey on a key that is not, StartKeyUsage and StopKeyUsage on a key that is pending deletion, TagResource and UntagResource on a key that is pending deletion ([About tags](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/tags-about.html) allows tagging "unless they are pending deletion"). All of them return `ResourceNotFoundException` on a deleted key.
- StartKeyUsage on an enabled key and StopKeyUsage on a disabled key succeed and change nothing.
- A key created with `Enabled` false reports neither usage timestamp.
- CreateAlias without `KeyArn` creates an unassigned alias: the model makes the member optional, although the CreateAlias description says an alias cannot be created without a key.
- CreateAlias and UpdateAlias accept a key that is pending deletion.

[About aliases](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/alias-about.html) states that the aliases of a deleted key "become unassigned", while "Deleting keys" states that the service deletes the key's aliases. The simulator follows the former: the alias stays and is reported without `KeyArn`, and it no longer resolves to a key.

### Limits

- 2,000 keys in each Region, not counting deleted keys, and 2,000 aliases in each Region: the default quotas "Keys" and "Aliases" of [AWS Payment Cryptography endpoints and quotas](https://docs.aws.amazon.com/general/latest/gr/payment-cryptography.html). One more returns `ServiceQuotaExceededException`. The request rate quotas of that page are not simulated.
- 50 tags on a key ("About tags"). The pinned model requires a tag value of at least one character, although that page says a value can be empty; the simulator follows the model. The model gives tag keys and values no pattern. The simulator refuses, with `ValidationException`, a tag key that begins with `aws:` (reserved for AWS in [Tag naming limits and requirements](https://docs.aws.amazon.com/tag-editor/latest/userguide/best-practices-and-strats.html)) and control characters in a key or value; it does not apply the "in general" character set of that page, because the page says the allowed characters vary by service and this service documents none.
- ListKeys, ListAliases and ListTagsForResource return 50 items by default and at most `MaxResults` (1 to 100), as the member documentation states. A `NextToken` is bound to the operation, the Region and the filter.

### Errors and authorization

The control plane reference lists HTTP 400 for `AccessDeniedException`, `ConflictException`, `ResourceNotFoundException`, `ServiceQuotaExceededException` and `ValidationException`, and the simulator and its served API reference use 400 for all of them. An official operation that is not bound returns HTTP 501 `UnknownOperationException`.

IAM actions and resources follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/payment-cryptography/payment-cryptography.json): CreateKey, ListKeys and ListAliases are checked on `*`; GetKey, DeleteKey, RestoreKey, StartKeyUsage, StopKeyUsage, TagResource, UntagResource and ListTagsForResource on the key ARN `arn:aws:payment-cryptography:<region>:<account>:key/<id>`; CreateAlias, GetAlias, UpdateAlias and DeleteAlias on the alias ARN `arn:aws:payment-cryptography:<region>:<account>:alias/<name>` and, when the request carries `KeyArn`, on that key ARN too. The reference authorizes CreateKey with `payment-cryptography:CreateKey` and `payment-cryptography:TagResource`: a CreateKey request that carries `Tags` must also be allowed `TagResource`, which the simulator checks on the new key's ARN; a request without tags needs `CreateKey` only. Authorization precedes every read: a denied caller gets `AccessDeniedException` whether or not the key or alias exists. A `KeyIdentifier` that is an alias resolving to no key is authorized on `key/*` of the Region before it is reported missing. Condition keys and resource-based policies are not evaluated.

### Not implemented

ImportKey, ExportKey, GetParametersForImport, GetParametersForExport, GetPublicKeyCertificate, GetCertificateSigningRequest, AddKeyReplicationRegions, RemoveKeyReplicationRegions, EnableDefaultKeyReplicationRegions, DisableDefaultKeyReplicationRegions and GetDefaultKeyReplicationRegions return HTTP 501. They need TR-31 or TR-34 key blocks, the service's certificate chains or key stores in other Regions.

## Data plane

| Operations | Served | Refused with `ValidationException` |
| --- | --- | --- |
| [EncryptData](https://docs.aws.amazon.com/payment-cryptography/latest/DataAPIReference/API_EncryptData.html), [DecryptData](https://docs.aws.amazon.com/payment-cryptography/latest/DataAPIReference/API_DecryptData.html) | `Symmetric` with `Mode` ECB or CBC and a `TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY` (TDES or AES). Data is whole blocks of 8 bytes (TDES) or 16 bytes (AES): [Encrypt data](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/encrypt-data.html) leaves padding to the caller. `InitializationVector` is one block and defaults to zero. | Modes CFB, CFB1, CFB8, CFB64, CFB128, OFB; `Asymmetric`, `Dukpt`, `Emv`; `WrappedKey`; `PaddingType`; an `InitializationVector` in ECB mode. |
| [GenerateMac](https://docs.aws.amazon.com/payment-cryptography/latest/DataAPIReference/API_GenerateMac.html), [VerifyMac](https://docs.aws.amazon.com/payment-cryptography/latest/DataAPIReference/API_VerifyMac.html) | `Algorithm` `HMAC` with an HMAC key of usage `TR31_M7_HMAC_KEY`: the whole hash output, on which `MacLength` has no effect ([Generate MAC](https://docs.aws.amazon.com/payment-cryptography/latest/userguide/generate-mac.html)). `Algorithm` `CMAC` with a `TR31_M6_ISO_9797_5_CMAC_KEY`: the whole block, or its leftmost `MacLength` hexadecimal characters, 8 or 16. | `ISO9797_ALGORITHM1`, `ISO9797_ALGORITHM3`, `HMAC_SHA224` to `HMAC_SHA512` (HMAC with a TDES or AES key); `EmvMac`, `DukptCmac`, `DukptIso9797Algorithm1`, `DukptIso9797Algorithm3`; another `MacLength` for CMAC. |
| [GenerateCardValidationData](https://docs.aws.amazon.com/payment-cryptography/latest/DataAPIReference/API_GenerateCardValidationData.html), [VerifyCardValidationData](https://docs.aws.amazon.com/payment-cryptography/latest/DataAPIReference/API_VerifyCardValidationData.html) | `CardVerificationValue1` and `CardVerificationValue2` with a TDES_2KEY `TR31_C0_CARD_VERIFICATION_KEY`. `ValidationDataLength` is 3 to 5 and defaults to 3. | `AmexCardSecurityCodeVersion1`, `AmexCardSecurityCodeVersion2`, `CardHolderVerificationValue`, `DynamicCardVerificationCode`, `DynamicCardVerificationValue`, `DiscoverDynamicCardVerificationCode`. |

The allowed key usage, key algorithm and combinations of key modes of use of each operation are copied from "Key types for specific data operations". Two consequences of that page are kept as written: a MAC key with `NoRestrictions` is not accepted by GenerateMac or VerifyMac, and VerifyCardValidationData needs a key with `Generate` ({Generate} or {Generate, Verify}).

The pinned model limits `MacLength` to 4 to 16, so the 32 characters the current reference allows for an AES CMAC cannot be requested; the whole 32-character MAC is returned when `MacLength` is omitted. VerifyMac compares `Mac` with the value GenerateMac returns for the same `MacLength`; whether AWS accepts a truncated `Mac` without `MacLength` is not documented, and the simulator does not.

### Algorithms and their evidence

| Algorithm | Known-answer test |
| --- | --- |
| TDES (two-key and three-key) and AES, ECB and CBC | NIST SP 800-38A F.1.1, F.1.5 and F.2.1; NIST SP 800-67 Appendix B |
| CMAC over AES-128, three-key and two-key TDES | RFC 4493 section 4; NIST SP 800-38B Appendix D |
| HMAC with SHA-224, SHA-256, SHA-384, SHA-512 | RFC 4231 test case 1 |
| Key check value of a TDES key | The published value 08D7B4 of the key 0123456789ABCDEF FEDCBA9876543210 |
| CVV and CVV2 | The published example: account 4123456789012345, expiry 8701, service code 101 and that key give 561. CVV2 is the same computation with service code 000. |

The vectors are checked inside the package. The block mode, CMAC, key check value and CVV vectors are checked again through the HTTP API with the vector's key placed in the store; the RFC 4231 key is shorter than a simulator HMAC key, so through the API an HMAC is compared with Go's standard library instead. The simulator cannot compare its results with the real service.

### Key state, errors and authorization

A key that is disabled or pending deletion returns `ValidationException`: the user guide says only that such a key "cannot be used in any cryptographic operation", and the error code is the simulator's choice. A deleted or unknown key or alias returns `ResourceNotFoundException` with HTTP 404. A failed verification returns `VerificationFailedException` with HTTP 400 and the `Reason` `INVALID_MAC` or `INVALID_VALIDATION_DATA`. `AccessDeniedException` uses HTTP 403, as the model records it.

Each operation is checked as `payment-cryptography:<Operation>` on the key ARN and, when `KeyIdentifier` is an alias, on the alias ARN as well; the service authorization reference lists both resource types.

ReEncryptData, TranslateKeyMaterial, GeneratePinData, TranslatePinData, VerifyPinData, GenerateMacEmvPinChange and VerifyAuthRequestCryptogram return HTTP 501: PIN blocks, DUKPT and EMV key derivation and key translation are not implemented.

## Upgrades

The previous release stored aliases as shared catalog rows that named no key. At start-up they move into the alias table as unassigned aliases. A row that is not a valid alias of that release is left in place and reported in the log; start-up does not fail.

## Console and API reference

Open **AWS service catalog** and select **AWS Payment Cryptography**. The panel lists keys and aliases with the same ListKeys and ListAliases calls an SDK makes (Previous, Next and Refresh follow `NextToken`), creates a key from five presets, stops and starts key usage, schedules and cancels deletion, and creates and deletes aliases. After a key change the alias page shown when the change completes is read again. **AWS Payment Cryptography Data** has no form; it links to the API reference, where the six operations can be sent.

## Verification

- Go tests in `internal/aws/catalog/paymentcrypto_*_test.go` and the console unit test `tools/console/test/payment-cryptography.test.mjs` run in CI.
- `test/e2e/catalog_fixtures/payment-cryptography.json` and `payment-cryptography-data.json` drive every bound operation with boto3 against two real binaries, including a restart; `make e2e` runs them.
- `test/e2e/payment_cryptography_keys.py` checks the relation between CBC and ECB, CMAC truncation, CVV2, a participant policy limited to one key and alias, a restart and cleanup. It also sends GetKey and EncryptData from the API reference. The `service-scripts` job of a manual CI run starts it.
- `formal/PaymentCryptographyKeys.tla` is a finite model of the key state, alias resolution and erasure with seven mutants. It is not a proof of the Go code.

The table of contents of the user guide has no end-of-support or discontinuation page for this service.

## Official pages of the operations

Official pages of the bound operations that the sections above do not link:

[DeleteAlias](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_DeleteAlias.html), [GetAlias](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_GetAlias.html), [ListAliases](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_ListAliases.html), [ListTagsForResource](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_ListTagsForResource.html), [UntagResource](https://docs.aws.amazon.com/payment-cryptography/latest/APIReference/API_UntagResource.html).
