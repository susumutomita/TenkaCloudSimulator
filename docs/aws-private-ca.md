# AWS Private CA

The simulator runs a small local PKI for AWS Private CA. Creating a certificate authority generates a real key pair. The authority returns a signing request, signs certificates from three templates, and records revocations. Each team's process keeps the authorities of one Region, their keys and their certificates in its own SQLite database. Nothing leaves the machine, and no AWS account is contacted.

Fourteen of the 23 operations in the pinned `acm-pca` model (botocore 1.41.6) are served over AWS JSON 1.1 with the target prefix `ACMPrivateCA`. The other nine return `UnknownOperationException` with HTTP 501. The served operations and their limits are also listed in the [AWS catalog service table](aws-catalog-services.md).

**These are local simulator keys.** A private key is a software key generated with the Go standard library and stored unencrypted, as PKCS#8, in the team's database file. It is not held in an HSM, nothing is FIPS validated, and `DescribeCertificateAuthority` reports no `KeyStorageSecurityStandard`. No operation returns a private key. Anyone who can read the database file can read every key in it. Do not trust these authorities or their certificates outside a practice environment.

| Data | Operations | Local state |
| --- | --- | --- |
| Certificate authority | CreateCertificateAuthority, DescribeCertificateAuthority, ListCertificateAuthorities, UpdateCertificateAuthority, DeleteCertificateAuthority | A ROOT or SUBORDINATE authority with its own key pair. It starts in `PENDING_CERTIFICATE`. [CreateCertificateAuthority](https://docs.aws.amazon.com/privateca/latest/APIReference/API_CreateCertificateAuthority.html) · [DeleteCertificateAuthority](https://docs.aws.amazon.com/privateca/latest/APIReference/API_DeleteCertificateAuthority.html) |
| Signing request and CA certificate | GetCertificateAuthorityCsr, ImportCertificateAuthorityCertificate, GetCertificateAuthorityCertificate | The PKCS#10 request is built once at creation. Importing a certificate for the authority's key makes the authority `ACTIVE`. [ImportCertificateAuthorityCertificate](https://docs.aws.amazon.com/privateca/latest/APIReference/API_ImportCertificateAuthorityCertificate.html) |
| Certificates | IssueCertificate, GetCertificate, RevokeCertificate | Every issued certificate is stored with its authority until the authority is deleted. A revocation is a local mark. [IssueCertificate](https://docs.aws.amazon.com/privateca/latest/APIReference/API_IssueCertificate.html) · [RevokeCertificate](https://docs.aws.amazon.com/privateca/latest/APIReference/API_RevokeCertificate.html) |
| Tags | TagCertificateAuthority, UntagCertificateAuthority, ListTags | `UntagCertificateAuthority` removes a tag by key, or only when a supplied value matches. |

## Build a hierarchy

A root authority signs its own request. A subordinate authority is signed by an `ACTIVE` parent. Both become `ACTIVE` only when the signed certificate is imported.

```python
import boto3

token = open("simulator-token").read().strip()  # never print or commit it
pca = boto3.client("acm-pca", endpoint_url="http://127.0.0.1:4566", region_name="us-east-1",
                   aws_access_key_id="TCSIMEXAMPLE", aws_secret_access_key="simulator-only")
pca.meta.events.register("before-sign.acm-pca",
                         lambda request, **_: request.headers.add_header("X-Simulator-Token", token))
subject = {"CommonName": "Lab Root", "Organization": "Simulator Lab", "Country": "JP"}
root = pca.create_certificate_authority(
    CertificateAuthorityType="ROOT",
    CertificateAuthorityConfiguration={"KeyAlgorithm": "EC_prime256v1", "SigningAlgorithm": "SHA256WITHECDSA", "Subject": subject},
)["CertificateAuthorityArn"]
csr = pca.get_certificate_authority_csr(CertificateAuthorityArn=root)["Csr"]
arn = pca.issue_certificate(
    CertificateAuthorityArn=root, Csr=csr, SigningAlgorithm="SHA256WITHECDSA",
    TemplateArn="arn:aws:acm-pca:::template/RootCACertificate/V1", Validity={"Value": 3650, "Type": "DAYS"},
)["CertificateArn"]
certificate = pca.get_certificate(CertificateAuthorityArn=root, CertificateArn=arn)["Certificate"]
pca.import_certificate_authority_certificate(CertificateAuthorityArn=root, Certificate=certificate)
```

The client sends the team's simulator access token with every request, as in the other SDK examples of this repository. For a subordinate authority, issue its request from the root with `SubordinateCACertificate_PathLen0/V1`, then import the certificate with the `CertificateChain` that `GetCertificate` returned.

## Create a certificate authority

`KeyAlgorithm` is one of `RSA_2048`, `RSA_3072`, `RSA_4096`, `EC_prime256v1`, `EC_secp384r1` or `EC_secp521r1`. `SigningAlgorithm` is a SHA-256, SHA-384 or SHA-512 algorithm of the same key family. `Subject` accepts `Country`, `Organization`, `OrganizationalUnit`, `State`, `CommonName`, `SerialNumber` and `Locality`, and needs at least one of them.

The simulator refuses what its local PKI would otherwise ignore, with `InvalidArgsException`:

- the ML-DSA and SM2 algorithms, and a signing algorithm from another key family;
- `KeyStorageSecurityStandard`, because no key storage standard is claimed;
- `CsrExtensions`, `UsageMode` `SHORT_LIVED_CERTIFICATE` and `IdempotencyToken`;
- other subject members, custom attributes and blank values;
- a `RevocationConfiguration` that enables a CRL or OCSP, or sets any member besides `Enabled` `false`.

The signing request carries the subject, the public key and a critical basic constraints extension with CA set to true. It is signed by the authority key.

## Issue certificates

`IssueCertificate` verifies the signature of the request before it signs anything, so the requester must hold the private key. The request must be one PEM block, name a subject or a subject alternative name, and carry an RSA key of at least 2048 bits or a P-256, P-384 or P-521 key. The subject, the public key and the subject alternative name are copied from the request. Every other extension comes from the template; other extensions in the request are not copied.

| `TemplateArn` | Basic constraints | Key usage | Extended key usage | Key identifiers |
| --- | --- | --- | --- | --- |
| `arn:aws:acm-pca:::template/EndEntityCertificate/V1` (the default) | CA false | critical: digital signature, key encipherment | TLS server and client authentication | subject and authority |
| `arn:aws:acm-pca:::template/SubordinateCACertificate_PathLen0/V1` | critical: CA true, path length 0 | critical: digital signature, certificate signing, CRL signing | none | subject and authority |
| `arn:aws:acm-pca:::template/RootCACertificate/V1` | critical: CA true | critical: digital signature, certificate signing, CRL signing | none | subject |

Every other template, `ApiPassthrough` and `ValidityNotBefore` are refused with `InvalidArgsException`. [AWS Private CA template definitions](https://docs.aws.amazon.com/privateca/latest/userguide/template-definitions.html)

The authority must be `ACTIVE`. The one exception is `RootCACertificate/V1`: a ROOT authority in `PENDING_CERTIFICATE` uses it to sign its own request, the one `GetCertificateAuthorityCsr` returns. A certificate cannot outlive the certificate of its issuer, and a CA certificate with path length 0 does not issue CA certificates.

`Validity` accepts `DAYS`, `MONTHS`, `YEARS`, `END_DATE` and `ABSOLUTE`. Not Before is the issuance time minus 60 minutes. `MONTHS` and `YEARS` are refused when the resulting day does not exist in the target month, for example one month from 31 January. A validity that ends after the year 9999 is refused.

The serial number is 16 random bytes. `CertificateArn` is the authority ARN followed by `/certificate/` and the 32 lowercase hexadecimal digits of the serial number, the form of the sample response in the AWS API reference. Issuance is synchronous: `GetCertificate` returns the certificate as soon as `IssueCertificate` has answered, and never returns `RequestInProgressException`. `GetCertificate` returns the certificate and, unless it is self-signed, the chain from the issuing authority to its root.

An `IdempotencyToken` returns the same `CertificateArn` for the same input for five minutes, and is refused with different input. The token is read only after the request passed every other check, so a repeated request to an authority that has since been disabled is refused.

Each authority keeps at most 1000 issued certificates, and one team database keeps at most 32 MiB of them. Beyond either budget `IssueCertificate` returns `LimitExceededException`. These are simulator budgets, not AWS quotas.

## Install the CA certificate

`ImportCertificateAuthorityCertificate` installs a certificate while the authority is `PENDING_CERTIFICATE`. The certificate must

- carry the public key of this authority,
- have a critical basic constraints extension with CA set to true,
- allow certificate signing when it has a key usage extension,
- be valid at the current time, and
- mark no extension critical outside the list the official operation allows.

A ROOT authority takes a self-signed certificate without a chain. A SUBORDINATE authority takes a certificate that is not self-signed, with a `CertificateChain` ordered from its issuer to a self-signed root. The chain may come from an authority in the simulator or from an external one; it must verify at the current time. A chain certificate whose path length constraint leaves no room for the imported authority is refused with `CertificateMismatchException`; whether AWS refuses it at import is not verified. The same constraint is applied when the authority issues a subordinate CA certificate, which counts as one more CA below the chain, and the request is refused with `InvalidArgsException`. A stored chain that cannot be parsed at that point, such as one written by an earlier version, refuses the request with `InvalidStateException` and issues nothing. Self-issued chain certificates are counted like any other, as Go's verifier does, which RFC 5280 does not require. The simulator accepts a chain of at most 5 certificates and 64 KiB.

The authority then becomes `ACTIVE` and reports `Serial`, `NotBefore` and `NotAfter`. Replacing or renewing an installed certificate is not supported: a second import returns `InvalidStateException`. An `ACTIVE` authority whose certificate has expired reads as `EXPIRED` and stops issuing.

## Revoke a certificate

`RevokeCertificate` takes the hexadecimal serial number, with or without colons, of a certificate the authority issued. It records the serial number, the reason and the time, once: a second call returns `RequestAlreadyProcessedException`. The authority must be `ACTIVE`. A self-signed root CA certificate cannot be revoked.

**A revocation is only a local mark.** The simulator produces no CRL and no OCSP response and writes nothing to S3. No official operation reads the mark: AWS reports revocations through CRLs, OCSP and audit reports, and the simulator has none of them. A revoked certificate and its chain still verify, and `GetCertificate` still returns it.

## Disable and delete

`UpdateCertificateAuthority` moves an authority between `ACTIVE` and `DISABLED`. A disabled authority stops issuing and revoking; its certificates stay readable. An authority whose certificate has expired cannot be activated again.

`DeleteCertificateAuthority` refuses an `ACTIVE` authority, as AWS does; disable it first. Deletion is immediate. It deletes the authority together with its private key row, its signing request, its CA certificate, every certificate it issued and their revocation marks. There is no `DELETED` state and no restoration window, `PermanentDeletionTimeInDays` is refused, and `RestoreCertificateAuthority` returns HTTP 501. After deletion no operation can read or use the key, but SQLite is not opened with `secure_delete`, so the key bytes may remain in the free pages of the team database file until they are reused.

## Authorization and errors

Every operation that names an authority is authorized as `acm-pca:<Operation>` on the ARN of that authority, `arn:aws:acm-pca:<Region>:000000000000:certificate-authority/<id>`, before the authority, its key or its certificates are read. `GetCertificate` and `RevokeCertificate` are authorized on the authority, not on the certificate. A caller without permission receives `AccessDeniedException` with HTTP 403, whether or not the authority exists. A refused request changes nothing.

| Error | When |
| --- | --- |
| `InvalidArgsException` | Input the local PKI does not support, a validity it cannot honor, an idempotency token reused with different input. |
| `InvalidStateException` | The authority is not in the state the operation needs, or it changed while the request ran. |
| `MalformedCSRException` | The request is not one PEM PKCS#10 block, its signature does not verify, or it names nobody. |
| `MalformedCertificateException`, `CertificateMismatchException`, `InvalidRequestException` | The imported certificate or chain breaks one of the rules above. |
| `RequestAlreadyProcessedException` | The certificate is already revoked. |
| `ResourceNotFoundException` | The authority, the certificate or the serial number does not exist in this Region. |
| `LimitExceededException` | A local certificate budget is exhausted. |
| `ValidationException` | The input does not match the official shape, for example an unknown enum value. |
| `UnknownOperationException` (HTTP 501) | Audit reports, permissions, resource policies and `RestoreCertificateAuthority`. |

There is no cross-account sharing: `ListCertificateAuthorities` returns nothing for `ResourceOwner` `OTHER_ACCOUNTS`.

An authority stored by an earlier simulator version has no key pair. It stays readable, taggable and deletable. The operations that need its key return `InvalidStateException`; delete it and create a new one.

## Console

Open **AWS service catalog**, select **AWS Certificate Manager Private Certificate Authority**, then open a certificate authority. The **Certificate authority** panel shows its status, type, key algorithm, the validity of the installed CA certificate and its serial number. **Download CSR** and **Download CA certificate** save the PEM text that `GetCertificateAuthorityCsr` and `GetCertificateAuthorityCertificate` return; a subordinate authority also offers **Download certificate chain**. The console lists neither issued certificates nor revocations: no AWS Private CA operation returns them. AWS reports them through audit reports, CRLs and OCSP, and the simulator produces none of these.
