# Google Cloud Certificate Authority Service

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). Certificate Authority Service runs private certificate authorities. The certificates and revocation lists of the simulator are real: `openssl` or a library verifies them. The simulator makes them with the Go standard library.

Trust no authority of the simulator outside a test. Its private key is plaintext in the state file, see [Where the keys are](#where-the-keys-are).

The endpoint is `/_simulator/providers/gcp/privateca/v1/`. Names, members and defaults follow `privateca.v1`, revision 20260529, of `google-api-python-client` 2.199.0 and the [REST reference](https://docs.cloud.google.com/certificate-authority-service/docs/reference/rest). The simulator serves HTTP and JSON only, no gRPC.

## Operations

| Method under `projects.locations` | Google IAM permission |
| --- | --- |
| `caPools.create`, `get`, `list`, `patch`, `delete` | `privateca.caPools.create`, `get`, `list`, `update`, `delete` |
| `caPools.fetchCaCerts` | `privateca.caPools.get` |
| `caPools.certificateAuthorities.create`, `get`, `list`, `delete` | `privateca.certificateAuthorities.create`, `get`, `list`, `delete` |
| `caPools.certificateAuthorities.fetch` | `privateca.certificateAuthorities.get` |
| `caPools.certificateAuthorities.patch`, `activate`, `enable`, `disable`, `undelete` | `privateca.certificateAuthorities.update` |
| `caPools.certificateAuthorities.certificateRevocationLists.get`, `list` | `privateca.certificateRevocationLists.get`, `list` |
| `caPools.certificates.create`, `get`, `list` | `privateca.certificates.create`, `get`, `list` |
| `caPools.certificates.patch`, `revoke` | `privateca.certificates.update` |
| `certificateTemplates.create`, `get`, `list`, `patch`, `delete` | `privateca.certificateTemplates.create`, `get`, `list`, `update`, `delete` |
| `operations.get`, `list` | `privateca.operations.get`, `list` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the name of the permission, before the simulator looks for the resource.

The locations are `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`. The methods that return a long-running operation finish their work first, so `done` is `true` in the first reply.

## Issue a certificate

```sh
base=$ENDPOINT/_simulator/providers/gcp/privateca/v1/projects/tenkacloud-local/locations/us-east1/caPools
send() { curl -sS -X "$1" "$base$2" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d "$3"; }
send POST '?caPoolId=web' '{"tier":"ENTERPRISE","publishingOptions":{"publishCrl":true}}'
send POST '/web/certificateAuthorities?certificateAuthorityId=root' '{
  "type":"SELF_SIGNED","lifetime":"315360000s","keySpec":{"algorithm":"EC_P256_SHA256"},
  "config":{"subjectConfig":{"subject":{"commonName":"Test root","organization":"Test"}},
    "x509Config":{"caOptions":{"isCa":true},"keyUsage":{"baseKeyUsage":{"certSign":true,"crlSign":true}}}}}'
send POST /web/certificateAuthorities/root:enable '{}'
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout shop.key -subj /CN=shop -addext subjectAltName=DNS:shop.example.com -out shop.csr
send POST '/web/certificates?certificateId=shop' "$(jq -n --rawfile csr shop.csr '{lifetime: "864000s", pemCsr: $csr}')"
```

- A request has a signing request in `pemCsr`, or a `config` with a public key. Keys are RSA with 2,048 to 8,192 bits, ECDSA on P-256 or P-384, or Ed25519. The simulator checks the signature of a signing request.
- The lifetime is cut to the maximum of the pool and of the template, and to the lives of the issuers. This is no error, as in Google Cloud. A certificate ends one second before its start plus its lifetime.
- The pool uses its `ENABLED` authority that has issued the least, which is a choice of the simulator. `issuingCertificateAuthorityId` names one, which can also be `STAGED`.
- Before it returns a certificate, the simulator verifies the chain. One that breaks the name constraints or the path length of an issuer is refused with `400 INVALID_ARGUMENT`.
- Name constraints are for DNS names, IP addresses, e-mail addresses and URIs. A signing request or a certificate of an issuer with others, such as directory names, is refused, because the simulator would not hold to them.
- A signing request is also refused when it has names of the issuer, URLs other than those of OCSP servers, or a certificate policy with a qualifier or with a number of more than 31 bits. The simulator has no place for them and does not drop them silently. This is a choice of the simulator.
- Without `caOptions` a certificate says that it is not one of an authority.
- The simulator keeps the subject of a signing request only if the message `Subject` can say it. For others, such as one with two organizations, use the `subjectMode` `RDN_SEQUENCE`. The refusal is a choice of the simulator.
- With `validateOnly` nothing is stored, and the reply has no `pemCertificate`.
- The tier `DEVOPS` does not store certificates. `get`, `list`, `patch` and `revoke` of its certificates are refused with `400 FAILED_PRECONDITION`, and it has no revocation lists.

### Policies and templates

The `issuancePolicy` of a pool and a certificate template decide what a certificate has:

- `identityConstraints` that do not let the subject or the alternative names pass remove them. A certificate without any name is refused.
- An extension that `passthroughExtensions` does not name is removed from the request. Without `passthroughExtensions` all pass.
- `baselineValues` and `predefinedValues` replace what the request says for the same extension.
- If both set the same extension, or if one sets an extension that the other does not let pass, the request is refused, as in [policy conflicts](https://docs.cloud.google.com/certificate-authority-service/docs/policy-conflicts).
- `allowedKeyTypes`, `allowedIssuanceModes`, `backdateDuration` and `allowRequesterSpecifiedNotBeforeTime` work as documented.

## Authorities

A root authority is `STAGED` after its creation. `enable` puts it to work, and `disable` stops the issuance. A disabled authority still revokes and signs revocation lists.

A subordinate authority starts in `AWAITING_USER_ACTIVATION`. `fetch` returns its signing request. Sign it with an authority of the simulator or with any other tool, and pass the certificate to `activate`. The simulator refuses a certificate with another key or subject, one without an extension of the request, and one whose chain does not verify. `pemIssuerChain` goes from the issuer of the certificate to a self-signed root, in this order and without others. An authority that is not activated within 30 days is deleted.

`patch` needs an authority that is `ENABLED` or `STAGED`, as in the [table of states](https://docs.cloud.google.com/certificate-authority-service/docs/certificate-authority-states).

`delete` needs an authority that is not `ENABLED`. With certificates that are still valid it needs `ignoreActiveCertificates`. The authority is `DELETED` for 30 days, its certificates do not show, and `undelete` brings it back as `DISABLED`. After that time, or at once with `skipGracePeriod`, the authority, its key, its certificates and its revocation lists are gone.

## Revocation lists

`revoke` is final. In a pool with `publishCrl` the simulator signs a new list at once. It also signs one when it is asked for the lists and the newest is a day old. A list is valid for 7 days and leaves out expired certificates. The simulator keeps the newest 100 lists of an authority, as Google Cloud does.

The simulator publishes nothing at a URL, so a certificate has no address of its issuer or of a revocation list. Read the lists with the API. If you copy them to a server of your own, put its address in `userDefinedAccessUrls` of the authority: the certificates that it issues then have it.

## Where the keys are

The private key of an authority is one row of the table `gcp_ca_keys` in the state file, in plaintext. Only the user who runs the simulator can read that file. The simulated AWS Private CA keeps its keys in the same way. No reply, error or log has a key. Without `--state` it is in memory only.

When an authority is deleted for good, its row is deleted and SQLite overwrites the place with zeros (`secure_delete`). A test reads the bytes of the whole file to check this. For the end of the grace period this happens at the next start or at the next request to the service, not at the exact time. The simulator has no control over the rollback journal of SQLite, which has the old page during the change and whose place on the disk can keep the bytes, or over copies of the state file that were made before.

## Limits

| Item | Limit |
| --- | --- |
| Pools | 10 |
| Certificate templates | 50 |
| Authorities | 20, and 20 deleted ones in their grace period |
| Certificates | 1,000, with 16 MiB in all. Expired ones make room for new ones |
| Revocation lists | 100 of an authority (documented), 500 of all |
| Certificates of a chain | 10 |
| Operations that `operations.list` returns | The newest 100 |
| Body of a request | 64 KiB |

The limits without "documented" are choices of the simulator. Above them the reply is `429 RESOURCE_EXHAUSTED`, or `400 INVALID_ARGUMENT` for one request.

The simulator makes one RSA key for an authority at a time. When five requests are at it, the next one is refused with `429 RESOURCE_EXHAUSTED`.

## What is refused

A member that the simulator does not serve returns `400 INVALID_ARGUMENT` with its path:

- `keySpec.cloudKmsKeyVersion`. The simulator makes the key of an authority. All keys are in software.
- `publishCaCert`, the `encodingFormat` `DER` and `gcsBucket`, because nothing is published.
- `celExpression` of the identity constraints. The simulator has no evaluator for it.
- `encryptionSpec`, `subjectKeyId`, `customSans` and the `subjectMode` `REFLECTED_SPIFFE`.
- `requestId`, `filter` and `orderBy`.
- keys other than those above, also in the certificates of `activate`, and RSA keys with less than 2,048 bits also if `allowedKeyTypes` names them.
- in `additionalExtensions`, an extension that another member describes. It could get around the rules of a pool.

These methods return `501 UNIMPLEMENTED`: `certificateRevocationLists.patch`, `operations.cancel` and `delete`, and `getIamPolicy`, `setIamPolicy` and `testIamPermissions`. There is no OCSP responder.

The [API reference](/_simulator/docs/gcp-certificate-authority-service.html) can send the same requests.
