# AWS Certificate Manager

The simulator serves 15 of the 16 operations in the pinned `acm` model (botocore 1.41.6) over AWS JSON 1.1 with the target prefix `CertificateManager`. `ResendValidationEmail` returns `UnknownOperationException` with HTTP 501, because the simulator sends no validation email. The served operations and their limits are also in the [AWS catalog service table](aws-catalog-services.md). Each team's process keeps its certificates, their keys and their chains in its own SQLite database. Nothing leaves the machine and no AWS account is contacted.

**These are local simulator certificates.** A private key is stored unencrypted, as PKCS #8, in the team's database file, and anyone who can read that file can read every key, including the key of the local test CA. No certificate here is trusted outside a practice environment, and none is issued by Amazon or by any publicly trusted CA.

## Which certificates exist

| Request | Result |
| --- | --- |
| `RequestCertificate` without `CertificateAuthorityArn` (public), `ValidationMethod` `DNS` | Status `PENDING_VALIDATION`, Type `AMAZON_ISSUED`, without a key or a certificate, until the CNAME record of every domain exists in the simulator's own Route 53. Then `ISSUED` by the **local simulator test CA**. |
| `RequestCertificate` without `CertificateAuthorityArn`, `ValidationMethod` `EMAIL` or none | Stays `PENDING_VALIDATION`: the simulator sends no email. |
| `RequestCertificate` with the ARN of an `ACTIVE` [AWS Private CA](aws-private-ca.md) authority of the simulator in the same Region | Issued at once: Status `ISSUED`, Type `PRIVATE`. |
| `ImportCertificate` | Status `ISSUED`, Type `IMPORTED`. |

## Public certificates: the local validation workflow

1. Create a public hosted zone for the domain with Route 53 `CreateHostedZone`, for example `example.com`.
2. Call [`RequestCertificate`](https://docs.aws.amazon.com/acm/latest/APIReference/API_RequestCertificate.html) with `ValidationMethod` `DNS`.
3. Read `DomainValidationOptions` with [`DescribeCertificate`](https://docs.aws.amazon.com/acm/latest/APIReference/API_DescribeCertificate.html). Each domain has one `ResourceRecord`: the CNAME `_<32 hexadecimal digits>.<domain>.` with the value `_<32 hexadecimal digits>.acm-validations.aws.`, the format of the user guide page [DNS validation](https://docs.aws.amazon.com/acm/latest/userguide/dns-validation.html). A wildcard has the record of its base domain.
4. Create these records with Route 53 `ChangeResourceRecordSets`. Name and value must match exactly; the TTL is free.
5. Read the certificate again. Each domain whose record was found reads `SUCCESS`; when all do, the certificate is `ISSUED`.

**What is checked.** Only the public hosted zones of the simulator's own [Route 53](route53.md) are read, never a real DNS. The zone with the longest name that matches the record answers, because the simulator has no delegation between zones; if two zones have that name, neither answers. A CNAME that leads to the record through another CNAME does not count. The record is derived from the account and the domain, so it is the same in every Region and for a later certificate, as AWS documents. It proves control of the local DNS and is not a secret.

**When it is checked.** ACM looks by itself; the simulator runs nothing in the background and looks when an authorized request resolves the certificate (`DescribeCertificate`, `GetCertificate`, `ExportCertificate` and so on) or lists it (`ListCertificates`). A record that existed only between two reads is not seen. A validated domain stays validated, and deleting the record later does not change an issued certificate.

**Who issues.** The issuer is a test CA of this simulator database. Its name says so: `CN=Local simulator test CA RSA (not publicly trusted),O=TenkaCloudSimulator`, or `ECDSA` for a certificate with an elliptic curve key. `Issuer` in `DescribeCertificate` shows it, and `CertificateChain` of `GetCertificate` holds its self-signed certificate. Give that certificate to the one client under test; do not add it to the trust store of a computer or a browser, because its key lies unencrypted in the database file. No operation returns or logs that key. `Type` still reads `AMAZON_ISSUED`: the API has no other value for a certificate requested without a private authority. The certificate is valid for 198 days, the validity the [user guide](https://docs.aws.amazon.com/acm/latest/userguide/acm-exportable-certificates.html) states, and is entered in no certificate transparency log.

**What stays pending.** A request with `ValidationMethod` `EMAIL`, or with none ([CloudFormation](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-certificatemanager-certificate.html) documents email as the default), waits for a link in an email that the simulator does not send, so `ValidationEmails` is not reported and the request is never issued. `GetCertificate` and `ExportCertificate` answer `RequestInProgressException` for a certificate that is not issued. The model's `Status` documentation says "ACM makes repeated attempts to validate a certificate for 72 hours and then times out", so from 72 hours after `CreatedAt` on the engine clock the request reads `VALIDATION_TIMED_OUT` in `DescribeCertificate`, `ListCertificates` and the `CertificateStatuses` filter, and its unproved domains read `FAILED`. This is computed when it is read. Delete the request and request again, as the documentation advises. A public request stored by an older simulator version has no `DomainValidationOptions` and stays pending in the same way.

**Export.** [`ExportCertificate`](https://docs.aws.amazon.com/acm/latest/APIReference/API_ExportCertificate.html) returns an issued public certificate and its encrypted key only when the request set `Options.Export` to `ENABLED`; otherwise it answers `ValidationException`. `ListCertificates` reports the choice as `ExportOption`. [`CertificateOptions`](https://docs.aws.amazon.com/acm/latest/APIReference/API_CertificateOptions.html) says "You cannot update the value of `Export` after the certificate is created", so `UpdateCertificateOptions` refuses another value with `InvalidStateException`. An exported public certificate can be revoked. It is not renewed: `RenewCertificate` serves private certificates only, and the managed renewal of ACM is not simulated.

The operations need the IAM actions of the same name (`acm:RequestCertificate`, `acm:DescribeCertificate`, `acm:GetCertificate`, `acm:ExportCertificate`, `acm:UpdateCertificateOptions`) on the certificate ARN; the simulator evaluates `acm:RequestCertificate` on the ARN of the new certificate, although the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_awscertificatemanager.html) lists no resource type for it. The lookup of the DNS records is ACM's own and needs no Route 53 permission of the caller; creating them does.

## Private certificates

`RequestCertificate` generates a key pair (`KeyAlgorithm` `RSA_2048`, `EC_prime256v1` or `EC_secp384r1`, the algorithms the model documents for a request; default `RSA_2048`). The algorithm family of the key must match the family of the authority's key, as the ACM user guide requires, so the default key is refused on an EC authority. `DomainName` becomes the Common Name and cannot exceed 64 octets, as the model documents; longer names go in `SubjectAlternativeNames`. The simulator builds a request for `DomainName` and `SubjectAlternativeNames` (the domain name first, duplicates removed), and signs it with the end-entity template of the authority, using the signing algorithm of the authority. The certificate is valid from one hour before issuance for 395 days. The certificate chain is the authority certificate followed by the authority's own chain.

The authority must be `ACTIVE` and hold its key, and must not expire before the certificate does. A missing authority, or one in another Region, returns `InvalidArnException`; an authority in another state returns `InvalidParameterException`. Authorization is `acm:RequestCertificate` and happens before the authority is read. The authority row is read again where the certificate is stored, and a change in between refuses the request. A stored authority row that cannot be read (a missing certificate, an unusable key or chain) answers HTTP 500 and changes nothing, like any damaged stored row.

The issuance is not recorded in the authority: `GetCertificate` of Private CA does not return it, and revoking it there is not possible. Deleting the authority keeps the certificates it signed. The permission an authority owner grants to ACM with `CreatePermission` is not modeled.

`ExportCertificate` returns the certificate, its chain and the private key as an `ENCRYPTED PRIVATE KEY` PEM (PKCS #8, PBES2 with PBKDF2-HMAC-SHA256 at 100000 iterations and AES-256-CBC, random salt and IV). It decrypts with `openssl pkcs8 -passin` or `openssl rsa`/`openssl pkey` and the passphrase, and not without it. The passphrase is 4 to 128 ASCII characters other than `#`, `$` and `%`, as the model documents. Private certificates and public ones requested with `Options.Export` `ENABLED` are exported, and a successful export sets `Exported` to true in the summary. Exports of one certificate that run at the same time all succeed; the first one records `Exported`. An imported certificate is refused with `ValidationException`: AWS documents that you already hold its private key ("Compare certificate types" in the ACM user guide). Every returned PEM value ends in a newline, so the three values of an export can be concatenated into one file.

## Renewal and revocation

`RenewalEligibility` is `ELIGIBLE` for a private certificate that was exported and is `ISSUED`, and `INELIGIBLE` otherwise. The model says "At this time, only exported private certificates can be renewed with the RenewCertificate command", and the user guide page "Force certificate renewal" says "You can only renew certificates that have been previously exported".

`RenewCertificate` on an eligible certificate has the same local authority sign a new certificate for the same `DomainName` and `SubjectAlternativeNames`, with a new key pair of the same `KeyAlgorithm`, valid for 395 days from the renewal. The ARN, `CreatedAt` and `Exported` stay; `Serial`, `NotBefore`, `NotAfter` and `IssuedAt` change; `GetCertificate` and `ExportCertificate` then return the new certificate and key. The operation answers with an empty body. It is refused:

- `ValidationException` for a certificate that was not exported, an imported certificate, one past its `NotAfter`, a revoked one, and when the authority no longer exists, is not `ACTIVE` or would expire before the new certificate (`RenewCertificate` models only `InvalidArnException`, `RequestInProgressException` and `ResourceNotFoundException`, so the engine answers these with `ValidationException`);
- `ValidationException` for an issued public certificate, `RequestInProgressException` for a public request that is not issued, and for a certificate that another request renewed or revoked after it was read.

`RevokeCertificate` follows the user guide page "Revoke an AWS Certificate Manager public certificate": "You can only revoke certificates that were previously exported", a reason is required, and "Revoking a certificate is permanent". It accepts the four reasons that page lists, `UNSPECIFIED`, `AFFILIATION_CHANGED`, `SUPERSEDED` and `CESSATION_OF_OPERATION`, and refuses the other values of the model's enumeration with `ValidationException`. The certificate becomes `REVOKED` with `RevokedAt` and `RevocationReason`, and the operation returns its ARN. A certificate that was not exported (including every request that is not issued and every imported certificate) or is already revoked answers `ConflictException`, as does one changed by another request after it was read. A revoked certificate is still returned by `GetCertificate`, but is not exported, renewed or revoked again, and it reads `REVOKED` after its `NotAfter` as well.

## Imported certificates

`ImportCertificate` takes one PEM certificate, an unencrypted PEM private key (PKCS #8, PKCS #1 or SEC1) and an optional PEM chain. It refuses, with `InvalidParameterException` and without storing anything:

- an encrypted key, a key that does not match the certificate, a certificate that is not valid now, an empty issuer;
- keys other than RSA 1024, 2048, 3072 and 4096 bits or ECDSA P-256, P-384 and P-521, the algorithms the import guide lists;
- a certificate whose signature algorithm family (RSA or ECDSA) differs from its own key family, because the model documents that the algorithm of an imported certificate must match that of the signing CA; this is checked from the signature, so it also applies without a chain;
- an OCSP authority URL longer than 1000 characters;
- a certificate with neither a common name nor a DNS subject alternative name, because the simulator names the certificate from them;
- a chain in which a certificate did not sign the one before it, counted from the imported certificate, or with more than 10 certificates;
- `CertificateArn` (reimport), which is not supported: delete the certificate and import it again.

`GetCertificate` returns the stored certificate and chain as PEM, each block ending in a newline. `DescribeCertificate` reports serial number, subject, issuer, validity, key and signature algorithm, key usages and extended key usages read from the certificate. At most 100 certificates exist per Region, the `ListCertificates` limit of the catalog.

An `ISSUED` certificate of any type whose `NotAfter` has passed on the simulator clock reads as `EXPIRED` in `DescribeCertificate` and `ListCertificates`, and `CertificateStatuses` `EXPIRED` matches it. The status is computed when the certificate is read: nothing runs in the background and nothing is stored.

## Not simulated

- `InUseBy` is always empty, and no expiry event exists. The only association is with a [Verified Access endpoint](aws-verified-access.md): `DeleteCertificate` answers `ResourceInUseException` while an endpoint names the certificate.
- ACM renews a managed certificate by itself 60 days before it expires (user guide page "Private certificate renewal in AWS Certificate Manager"); the simulator renews only on `RenewCertificate`. A renewal completes at once: there is no `PENDING_AUTO_RENEWAL` state and no `RenewalSummary`, which the model reports only for `AMAZON_ISSUED` certificates anyway.
- A revocation is recorded in ACM only. AWS publishes it through OCSP and a certificate revocation list and says it "can take up to 24 hours"; the simulator produces neither, and the local Private CA authority does not list the certificate as revoked.
- No email is sent and no HTTP validation exists, so `ResendValidationEmail` stays at HTTP 501 and `ValidationMethod` `HTTP`, which AWS serves only for certificates requested through CloudFront, is refused. The change from email to DNS validation with `UpdateCertificateOptions` (`Options.ValidationMethod`) is not in the pinned model and is refused.
- A certificate secures no connection: a Verified Access endpoint only names it, the local load balancer has no HTTPS listener, and the local CloudFront viewer endpoint uses the simulator's own TLS certificate.
- `ListCertificates` lists `RSA_1024` and `RSA_2048` certificates by default, as the model documents; `Includes.keyTypes` selects other algorithms and `CertificateStatuses` filters by status. `Includes.keyUsage`, `extendedKeyUsage`, `exportOption` and `managedBy`, `SortBy` and `SortOrder` are refused. `IdempotencyToken`, `DomainValidationOptions` (the domain that receives validation emails), `ManagedBy`, the key algorithms for imported certificates only, and more than 10 domain names (the default quota, `LimitExceededException`) are refused on a request, and so is `ValidationMethod` beside `CertificateAuthorityArn`. `UpdateCertificateOptions` applies only to public requests; the certificate transparency preference is stored but has no effect.
- `RemoveTagsFromCertificate` removes a tag by key, or only when a supplied value matches.

## Unverified decisions

These were chosen by the simulator because the pinned model and the pages read for this work do not state them:

- the 395-day validity of a private certificate, also after a renewal;
- that a renewal generates a new key pair, keeps `Exported` and refuses an expired certificate, and that `GetCertificate` still returns a revoked certificate;
- the error codes of `RenewCertificate` and `RevokeCertificate` listed under "Renewal and revocation";
- the error codes `InvalidArnException` for an unknown authority, `InvalidParameterException` for an authority that cannot sign, `InvalidStateException` for options on a non-public certificate and `ValidationException` for an export of an imported certificate;
- the chain rule for imports, the 10-certificate chain bound and the 100000 PBKDF2 iterations;
- the `Subject` and `Issuer` text format and the colon-separated serial number;
- that `GetCertificate` and `ExportCertificate` still return a certificate whose `NotAfter` has passed;
- the error codes `ValidationException` for the export of a public certificate that did not opt in and `InvalidStateException` for a change of `Options.Export`;
- that the unproved domains of a request that timed out read `FAILED`;
- that a private certificate carries no `Options`;
- that an imported certificate, whose private key you hold, has no `Options` either.

## Differences from AWS

- AWS records a `FAILED` certificate with a `FailureReason` such as `PCA_INVALID_STATE`, `PCA_RESOURCE_NOT_FOUND` or `PCA_INVALID_ARN` when the private authority cannot issue; the simulator refuses the request synchronously and stores nothing.
- A public certificate is issued by the local simulator test CA after a check of the local Route 53 only, and only while it is read; AWS checks the public DNS by itself and issues from an Amazon CA.
- `ListCertificates` does not filter by key usage, extended key usage, export option or `managedBy`, and does not sort.

## Console

Open **AWS service catalog**, select **AWS Certificate Manager**, then open a certificate. The list asks `ListCertificates` for every key type the simulator stores (`Includes.keyTypes` with every RSA size and ECDSA curve), so ECDSA certificates appear as they do in the AWS console. The **Certificate** panel shows its status, type, issuing authority, validity, serial number and renewal eligibility, and saves the public PEM text that `GetCertificate` returns. **Renew** calls `RenewCertificate` for an eligible certificate, and an `ISSUED` certificate that was not imported can be revoked with one of the four reasons once it was exported; the panel then reads the certificate again and the page shows the result. The console never exports or displays a private key.

`test/e2e/acm_certificates.py` (boto3, with OpenSSL and a restart) and `test/e2e/acm_certificate_console.py` (renew and revoke in the console at 1440x960 and 390x844, read back with the SDK and a Scalar Send) are run by hand; no CI step runs them. The catalog fixture `test/e2e/catalog_fixtures/acm.json` runs in `make e2e`.
