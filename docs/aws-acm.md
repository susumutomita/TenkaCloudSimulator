# AWS Certificate Manager

The simulator serves 13 of the 16 operations in the pinned `acm` model (botocore 1.41.6) over AWS JSON 1.1 with the target prefix `CertificateManager`. `RenewCertificate`, `RevokeCertificate` and `ResendValidationEmail` return `UnknownOperationException` with HTTP 501. The served operations and their limits are also in the [AWS catalog service table](aws-catalog-services.md). Each team's process keeps its certificates, their keys and their chains in its own SQLite database. Nothing leaves the machine and no AWS account is contacted.

**These are local simulator certificates.** A private key is stored unencrypted, as PKCS #8, in the team's database file, and anyone who can read that file can read every key. No certificate here is trusted outside a practice environment.

## Which certificates exist

| Request | Result |
| --- | --- |
| `RequestCertificate` without `CertificateAuthorityArn` (public) | Status `PENDING_VALIDATION`, Type `AMAZON_ISSUED`. It has no key, no certificate and no domain validation record, and it never changes state. |
| `RequestCertificate` with the ARN of an `ACTIVE` [AWS Private CA](aws-private-ca.md) authority of the simulator in the same Region | Issued at once: Status `ISSUED`, Type `PRIVATE`. |
| `ImportCertificate` | Status `ISSUED`, Type `IMPORTED`. |

**There is no validation workflow for public certificates.** No local authority could issue one truthfully: the issuer of a certificate for a public domain would have to be a public CA. Validation would mean DNS, HTTP or email checks the simulator does not make. A public request therefore stays `PENDING_VALIDATION`, `GetCertificate` and `ExportCertificate` answer `RequestInProgressException` for it (the documented answer for a certificate not yet issued), and `DescribeCertificate` reports no `DomainValidationOptions`. The only certificates the simulator signs say, in their issuer, which local authority signed them.

## Private certificates

`RequestCertificate` generates a key pair (`KeyAlgorithm` `RSA_2048`, `EC_prime256v1` or `EC_secp384r1`, the algorithms the model documents for a request; default `RSA_2048`), builds a request for `DomainName` and `SubjectAlternativeNames` (the domain name first, duplicates removed), and signs it with the end-entity template of the authority, using the signing algorithm of the authority. The certificate is valid from one hour before issuance for 395 days. The certificate chain is the authority certificate followed by the authority's own chain.

The authority must be `ACTIVE` and hold its key, and must not expire before the certificate does. A missing authority, or one in another Region, returns `InvalidArnException`; an authority in another state returns `InvalidParameterException`. Authorization is `acm:RequestCertificate` and happens before the authority is read. The authority row is read again where the certificate is stored, and a change in between refuses the request.

The issuance is not recorded in the authority: `GetCertificate` of Private CA does not return it, and revoking it there is not possible. Deleting the authority keeps the certificates it signed. The permission an authority owner grants to ACM with `CreatePermission` is not modeled.

`ExportCertificate` returns the certificate, its chain and the private key as an `ENCRYPTED PRIVATE KEY` PEM (PKCS #8, PBES2 with PBKDF2-HMAC-SHA256 at 100000 iterations and AES-256-CBC, random salt and IV). It decrypts with `openssl pkcs8 -passin` or `openssl rsa`/`openssl pkey` and the passphrase, and not without it. The passphrase is 4 to 128 printable ASCII characters other than `#`, `$` and `%`. Only private certificates are exported; an imported certificate is refused with `ValidationException`.

## Imported certificates

`ImportCertificate` takes one PEM certificate, an unencrypted PEM private key (PKCS #8, PKCS #1 or SEC1) and an optional PEM chain. It refuses, with `InvalidParameterException` and without storing anything:

- an encrypted key, a key that does not match the certificate, a certificate that is not valid now, an empty issuer;
- keys other than RSA 1024, 2048, 3072 and 4096 bits or ECDSA P-256, P-384 and P-521, the algorithms the import guide lists;
- a certificate with neither a common name nor a DNS subject alternative name, because the simulator names the certificate from them;
- a chain in which a certificate did not sign the one before it, counted from the imported certificate, or with more than 10 certificates;
- `CertificateArn` (reimport), which is not supported: delete the certificate and import it again.

`GetCertificate` returns the stored certificate and chain as PEM without a trailing newline. `DescribeCertificate` reports serial number, subject, issuer, validity, key and signature algorithm, key usages and extended key usages read from the certificate. At most 100 certificates exist per Region, the `ListCertificates` limit of the catalog.

## Not simulated

- `RenewalEligibility` is always `INELIGIBLE`, `InUseBy` is always empty, and no renewal, expiry event or association with another service exists or is observed.
- `ListCertificates` returns every certificate; `Includes`, `CertificateStatuses`, `SortBy` and `SortOrder` are refused. `IdempotencyToken`, `ValidationMethod`, `DomainValidationOptions`, `ManagedBy` and the key algorithms for imported certificates only are refused on a request. `UpdateCertificateOptions` applies only to public requests, and `Options.Export` is stored but never consulted.
- `RemoveTagsFromCertificate` removes a tag by key, or only when a supplied value matches.

## Unverified decisions

These were chosen by the simulator because the pinned model and the pages read for this work do not state them:

- the 395-day validity of a private certificate;
- that an imported certificate cannot be exported (the export guide read describes only private CA certificates);
- the error codes `InvalidArnException` for an unknown authority, `InvalidParameterException` for an authority that cannot sign, `InvalidStateException` for options on a non-public certificate and `ValidationException` for an export of an imported certificate;
- the chain rule for imports, the 10-certificate chain bound and the 100000 PBKDF2 iterations;
- the `Subject` and `Issuer` text format, the colon-separated serial number and the absence of a trailing newline in returned PEM;
- that a private certificate carries no `Options`.

## Console

Open **AWS service catalog**, select **AWS Certificate Manager**, then open a certificate. The **Certificate** panel shows its status, type, issuing authority, validity and serial number, and saves the public PEM text that `GetCertificate` returns. The console never exports or displays a private key.
