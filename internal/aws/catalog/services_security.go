package catalog

import (
	"strings"
)

// Reviewed bounded specifications for security, identity and compliance
// services. Each binds only official operations whose effect is configuration
// metadata: nothing is scanned, detected, evaluated, shared with another
// account or sent to an external system. ACM and AWS Private CA issue and sign
// with keys of the local database.

var acm = &Service{
	Model: "acm", Title: "AWS Certificate Manager", IAMPrefix: "acm", Issues: []int{115},
	Resources: []*Resource{
		{Kind: "certificate", Shape: "CertificateDetail", Summary: "CertificateSummary", ID: "uuid",
			ARN:       "arn:{partition}:acm:{region}:{account}:certificate/{id}",
			ARNMember: "CertificateArn", NameMember: "DomainName", Limit: 100,
			Generate: map[string]any{"CertificateArn": "$arn", "CreatedAt": "$now", "Status": "PENDING_VALIDATION", "Type": "AMAZON_ISSUED",
				"KeyAlgorithm": "RSA_2048", "RenewalEligibility": "INELIGIBLE", "InUseBy": []any{},
				"Options": map[string]any{"CertificateTransparencyLoggingPreference": "ENABLED", "Export": "DISABLED"}}},
		{Kind: "accountConfiguration", Shape: "GetAccountConfigurationResponse", Singleton: true, ID: "name",
			ARN: "arn:{partition}:acm:{region}:{account}:account-configuration", NameMember: "ExpiryEvents",
			Generate: map[string]any{"ExpiryEvents": map[string]any{"DaysBeforeExpiry": 45}}},
	},
	Ops: []Op{
		{Name: "RequestCertificate", Kind: Create, Resource: "certificate", Check: acmCheckRequest, Accept: []string{"ValidationMethod"}},
		{Name: "ImportCertificate", Kind: Create, Resource: "certificate", Check: acmCheckImport, Handle: (*request).acmImport},
		{Name: "GetCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn", Handle: (*request).acmGet},
		{Name: "ExportCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn", Check: acmCheckExport, Handle: (*request).acmExport},
		{Name: "DescribeCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn"},
		{Name: "ListCertificates", Kind: List, Resource: "certificate", Check: acmCheckList},
		{Name: "UpdateCertificateOptions", Kind: Update, Resource: "certificate", Lookup: "CertificateArn", Fields: []string{"Options"}, Patch: acmPatchOptions, Merged: acmCheckOptions},
		{Name: "DeleteCertificate", Kind: Delete, Resource: "certificate", Lookup: "CertificateArn", CheckDelete: vaCertificateUnused},
		{Name: "GetAccountConfiguration", Kind: Read, Resource: "accountConfiguration"},
		{Name: "PutAccountConfiguration", Kind: Put, Resource: "accountConfiguration", Accept: []string{"IdempotencyToken"}},
		{Name: "AddTagsToCertificate", Kind: Tag, Lookup: "CertificateArn"},
		{Name: "ListTagsForCertificate", Kind: ListTags, Lookup: "CertificateArn"},
		{Name: "RemoveTagsFromCertificate", Kind: Untag, Lookup: "CertificateArn", Handle: (*request).pcaUntag},
		{Name: "RenewCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn", Handle: (*request).acmRenew},
		{Name: "RevokeCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn", Handle: (*request).acmRevoke},
	},
	Bounds: []string{
		"A certificate requested without CertificateAuthorityArn is public and starts as PENDING_VALIDATION without a key pair or a certificate; GetCertificate and ExportCertificate answer RequestInProgressException for it. With ValidationMethod DNS, DomainValidationOptions names one CNAME record per domain. The simulator looks for exactly that record in the public hosted zones of its own Route 53 when a request resolves or lists the certificate, never in a real DNS and never in the background: the hosted zone with the longest matching name answers, and two zones of that name answer nothing. A domain that was found reads SUCCESS and stays so; when every domain is validated, the certificate is ISSUED for 198 days (the validity the ACM user guide states).",
		"The issuer of a validated public certificate is the local simulator test CA, not Amazon and not a publicly trusted CA: its subject is \"Local simulator test CA RSA (not publicly trusted)\" or \"... ECDSA ...\", by the key family of the certificate, and GetCertificate returns its self-signed certificate as CertificateChain. Type is still AMAZON_ISSUED, the only value the model has for a certificate requested without a private authority. Its key is created in the team database with the first certificate of the family, and no operation returns it. No certificate transparency log is written.",
		"ValidationMethod EMAIL, also the default (the CloudFormation reference states it), stays PENDING_VALIDATION, because the simulator sends no email: no ValidationEmails are reported. A request that is not issued 72 hours after it was made reads VALIDATION_TIMED_OUT in DescribeCertificate, ListCertificates and the CertificateStatuses filter, as the model's Status documentation states (\"ACM makes repeated attempts to validate a certificate for 72 hours and then times out\"), and its unproved domains read FAILED, evaluated on the engine clock without a stored change.",
		"A certificate requested with the CertificateAuthorityArn of an ACTIVE local Private CA authority in the same Region is issued at once: a real key pair (RSA_2048, EC_prime256v1 or EC_secp384r1, of the same algorithm family as the authority's key) is generated, the authority signs an end-entity certificate valid for 395 days (a simulator choice, not an ACM value), and the certificate is Type PRIVATE and Status ISSUED. The issuer is the local simulator authority; the certificate is not trusted outside the simulator, the authority's ACM permission grant is not modeled, and the issuance is not recorded in the authority.",
		"ValidationMethod HTTP, IdempotencyToken, DomainValidationOptions (the domain of validation emails), ManagedBy, Options and ValidationMethod on a private certificate, more than 10 domain names (the default ACM quota, LimitExceededException), and the key algorithms RSA_1024, RSA_3072, RSA_4096 and EC_secp521r1 on a request are refused; ResendValidationEmail returns UnknownOperationException with HTTP 501. InUseBy is always empty: no association with another service is simulated or observed.",
		"RenewCertificate renews an exported private certificate that is ISSUED (RenewalEligibility ELIGIBLE; the model: only exported private certificates can be renewed): the same local authority, which must still be ACTIVE, signs a new certificate with a new key pair of the same algorithm for the same names, valid for 395 days, and the ARN, CreatedAt and Exported stay. It completes at once, with no pending renewal state and no RenewalSummary, and it never runs by itself before expiry. A certificate that was not exported, a public, imported, expired or revoked one, or one whose authority cannot sign, is refused with ValidationException; a pending public request answers RequestInProgressException. RevokeCertificate revokes an exported certificate with one of the reasons the ACM user guide lists (UNSPECIFIED, AFFILIATION_CHANGED, SUPERSEDED, CESSATION_OF_OPERATION; other reasons are ValidationException): Status becomes REVOKED with RevokedAt and RevocationReason, permanently. A certificate that was not exported or is already revoked answers ConflictException. The revocation is recorded in ACM only: no CRL or OCSP response is produced and the local authority does not list it. A revoked certificate is still returned by GetCertificate but not exported, renewed or revoked again. A certificate changed by another request between its read and the write is not written: RenewCertificate answers RequestInProgressException and RevokeCertificate ConflictException.",
		"DeleteCertificate refuses with ResourceInUseException a certificate that a Verified Access endpoint names; InUseBy does not list the endpoint.",
		"ImportCertificate parses one PEM certificate, an unencrypted PEM private key and an optional chain, and stores them with the key unencrypted in the team database. It requires a certificate valid now, a non-empty issuer, a common name or DNS subject alternative name, a key of RSA 1024, 2048, 3072 or 4096 bits or ECDSA P-256, P-384 or P-521 that matches the private key, and a signature of the same algorithm family as its key, an OCSP URL of at most 1000 characters, and a chain in which each certificate signed the one before it (at most 10 certificates). Replacing a certificate with CertificateArn is refused.",
		"GetCertificate returns the stored certificate and chain. ExportCertificate returns the certificate, its chain and the private key encrypted as PKCS #8 (PBES2, PBKDF2-HMAC-SHA256 with 100000 iterations, AES-256-CBC) with a passphrase of ASCII characters other than #, $ and %; the certificate then reports Exported true; private certificates are exported, and an issued public one only when its request set Options.Export to ENABLED; other public certificates and imported ones are refused with ValidationException.",
		"ListCertificates lists RSA_1024 and RSA_2048 certificates unless Includes.keyTypes names other algorithms, and applies CertificateStatuses. An ISSUED certificate past its NotAfter on the engine clock reads as EXPIRED in DescribeCertificate, ListCertificates and the CertificateStatuses filter, without a stored change or a background task; GetCertificate and ExportCertificate still return it. Includes.keyUsage, extendedKeyUsage, exportOption and managedBy, SortBy and SortOrder are refused. UpdateCertificateOptions applies only to public requests and refuses to change Options.Export with InvalidStateException, because AWS documents that it cannot be updated after the certificate is created.",
		"RemoveTagsFromCertificate removes a tag by key, or only when a supplied value matches; AddTagsToCertificate and ListTagsForCertificate are bound.",
		"PutAccountConfiguration stores ExpiryEvents on every call; its idempotency token is accepted but no earlier result is replayed, and no expiry event is ever emitted.",
	},
}

var acmPCA = &Service{
	Model: "acm-pca", Title: "AWS Certificate Manager Private Certificate Authority", IAMPrefix: "acm-pca", Issues: []int{118},
	Resources: []*Resource{
		{Kind: "certificateAuthority", Shape: "CertificateAuthority", ID: "uuid",
			ARN:       "arn:{partition}:acm-pca:{region}:{account}:certificate-authority/{id}",
			ARNMember: "Arn", Limit: 50, Aliases: map[string]string{"CertificateAuthorityType": "Type"},
			Generate: map[string]any{"Arn": "$arn", "CertificateAuthorityArn": "$arn", "OwnerAccount": "$account", "ResourceOwner": "SELF",
				"CreatedAt": "$now", "LastStateChangeAt": "$now", "Status": "PENDING_CERTIFICATE", "UsageMode": "GENERAL_PURPOSE"}},
	},
	Ops: []Op{
		{Name: "CreateCertificateAuthority", Kind: Create, Resource: "certificateAuthority", Check: pcaCheckCreate},
		{Name: "DescribeCertificateAuthority", Kind: Read, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn"},
		{Name: "ListCertificateAuthorities", Kind: List, Resource: "certificateAuthority", Filters: map[string]string{"ResourceOwner": "ResourceOwner"}},
		{Name: "UpdateCertificateAuthority", Kind: Update, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn", Check: pcaCheckUpdate, Handle: (*request).pcaUpdate},
		{Name: "DeleteCertificateAuthority", Kind: Delete, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn"},
		{Name: "GetCertificateAuthorityCsr", Kind: Read, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn", Handle: (*request).pcaSigningRequest},
		{Name: "ImportCertificateAuthorityCertificate", Kind: Update, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn", Handle: (*request).pcaImport},
		{Name: "GetCertificateAuthorityCertificate", Kind: Read, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn", Handle: (*request).pcaAuthorityCertificate},
		{Name: "IssueCertificate", Kind: Update, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn", Check: pcaCheckIssue, Handle: (*request).pcaIssue},
		{Name: "GetCertificate", Kind: Read, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn", Handle: (*request).pcaCertificate},
		{Name: "RevokeCertificate", Kind: Update, Resource: "certificateAuthority", Lookup: "CertificateAuthorityArn", Handle: (*request).pcaRevoke},
		{Name: "TagCertificateAuthority", Kind: Tag, Lookup: "CertificateAuthorityArn"},
		{Name: "UntagCertificateAuthority", Kind: Untag, Lookup: "CertificateAuthorityArn", Handle: (*request).pcaUntag},
		{Name: "ListTags", Kind: ListTags, Lookup: "CertificateAuthorityArn"},
	},
	Bounds: []string{
		"CreateCertificateAuthority generates a real key pair with the Go standard library for RSA_2048, RSA_3072, RSA_4096, EC_prime256v1, EC_secp384r1 or EC_secp521r1 and a SigningAlgorithm of the same key family. ML-DSA and SM2 algorithms, CsrExtensions, UsageMode SHORT_LIVED_CERTIFICATE, KeyStorageSecurityStandard and IdempotencyToken are refused with InvalidArgsException. Subject accepts Country, Organization, OrganizationalUnit, State, CommonName, SerialNumber and Locality, encoded in that order; other members, custom attributes and an empty subject are refused.",
		"The private key is a software key stored unencrypted as PKCS#8 in the team's local SQLite database. No operation returns it. It is not in an HSM, nothing is FIPS validated, and DescribeCertificateAuthority reports no KeyStorageSecurityStandard for a new authority. Do not use these keys outside the simulator.",
		"GetCertificateAuthorityCsr returns the PKCS#10 request built once at creation, signed by the authority key, with a critical basic constraints extension. IssueCertificate supports only the templates EndEntityCertificate/V1 (the default), SubordinateCACertificate_PathLen0/V1 and RootCACertificate/V1. It verifies the signature of the Csr, copies the subject, public key and subject alternative name from it, and applies the extensions of the template. Other Csr extensions are not copied. The Csr must be one PEM block, name a subject or a subject alternative name, and carry an RSA key of at least 2048 bits or a P-256, P-384 or P-521 key. ApiPassthrough, ValidityNotBefore and every other template are refused. Not Before is the issuance time minus 60 minutes. The serial number is 16 random bytes, and CertificateArn ends with its 32 lowercase hexadecimal digits.",
		"IssueCertificate requires an ACTIVE authority whose certificate does not expire before the requested validity ends. The one exception is RootCACertificate/V1, which a ROOT authority in PENDING_CERTIFICATE uses to sign its own request. A CA certificate with path length 0 does not issue CA certificates. Validity MONTHS and YEARS are refused when the resulting day does not exist in the target month, and a validity that ends after the year 9999 is refused. Issuance is synchronous, so GetCertificate and GetCertificateAuthorityCsr never return RequestInProgressException. An IdempotencyToken returns the same CertificateArn for the same input for five minutes and is refused with different input. The token is read after the request passed every other check, so a repeated request to an authority that can no longer issue is refused.",
		"ImportCertificateAuthorityCertificate installs a certificate only while the authority is PENDING_CERTIFICATE: replacing or renewing an installed certificate is not supported. The certificate must carry the authority's public key, a critical basic constraints extension with CA true, key usage that allows certificate signing when key usage is present, and be valid at the current time. A ROOT certificate must be self-signed and come without a chain. A SUBORDINATE certificate must not be self-signed and needs a chain of at most 5 certificates and 64 KiB, ordered from its issuer to a self-signed root, that verifies with the Go X.509 verifier; a chain certificate whose path length constraint leaves no room for the imported authority is refused with CertificateMismatchException, a local rule that is not verified against AWS. The same constraint is applied when the authority issues a subordinate CA certificate, counting that certificate as one more CA below the chain, and self-issued chain certificates are counted like any other, as Go's verifier does, which RFC 5280 does not require. The authority then becomes ACTIVE and reports Serial, NotBefore and NotAfter. An ACTIVE authority whose certificate has expired reads as EXPIRED.",
		"RevokeCertificate requires an ACTIVE authority and records the serial number, reason and time of a certificate that authority issued. The revocation is only a local mark. No CRL and no OCSP response is produced, nothing is written to S3, no official operation reads the mark, and the certificate and its chain still verify. RevocationConfiguration accepts only CrlConfiguration and OcspConfiguration with Enabled false. A root CA certificate cannot be revoked.",
		"UpdateCertificateAuthority changes Status between ACTIVE and DISABLED and stores a disabled RevocationConfiguration. DeleteCertificateAuthority refuses an ACTIVE authority, as AWS does, and otherwise deletes the authority at once together with its private key row, its certificates and its revocation marks; no operation can read or use the key afterwards, but its bytes may remain in the free pages of the database file until SQLite reuses them. There is no restorable DELETED state, and PermanentDeletionTimeInDays is refused. Issued certificates are kept until their authority is deleted: an authority keeps at most 1000 and one team database at most 32 MiB of them, and IssueCertificate returns LimitExceededException beyond either budget.",
		"Audit reports, permissions, resource policies and RestoreCertificateAuthority return UnknownOperationException with HTTP 501. ListCertificateAuthorities returns no authorities for ResourceOwner OTHER_ACCOUNTS: there is no cross-account sharing. An authority stored by a simulator version that generated no key stays readable, taggable and deletable, and the operations that need its key return InvalidStateException.",
	},
}

var signer = &Service{
	Model: "signer", Title: "AWS Signer", IAMPrefix: "signer", Issues: []int{119},
	AccountMembers: []string{"profileOwner", "jobOwner"},
	Resources: []*Resource{
		{Kind: "signingProfile", Shape: "GetSigningProfileResponse", Summary: "SigningProfile", ID: "alnum:10",
			ARN:       "arn:{partition}:signer:{region}:{account}:/signing-profiles/{name}",
			ARNMember: "arn", NameMember: "profileName", Unique: true, Limit: 100,
			Generate: map[string]any{"arn": "$arn", "profileVersion": "$id", "status": "Active",
				"profileVersionArn":       "$fmt:arn:{partition}:signer:{region}:{account}:/signing-profiles/{name}/{id}",
				"signatureValidityPeriod": map[string]any{"value": 135, "type": "MONTHS"}},
			InitDocument: func(document map[string]any) {
				if name := signerDisplayNames[dataText(document["platformId"])]; name != "" {
					document["platformDisplayName"] = name
				}
			}},
	},
	Ops: []Op{
		{Name: "PutSigningProfile", Kind: Create, Resource: "signingProfile", Check: signingProfile},
		{Name: "GetSigningProfile", Kind: Read, Resource: "signingProfile", Lookup: "profileName"},
		{Name: "ListSigningProfiles", Kind: List, Resource: "signingProfile", Filters: map[string]string{"platformId": "platformId"}},
		{Name: "CancelSigningProfile", Kind: Update, Resource: "signingProfile", Lookup: "profileName", Set: map[string]any{"status": "Canceled"}, CheckReplacement: signerCancelable},
		{Name: "SignPayload", Kind: Native, Handle: signerSignPayload, Check: signerPayloadFormat},
		{Name: "StartSigningJob", Kind: Native, Handle: signerStartJob, Check: signerObjectInput},
		{Name: "DescribeSigningJob", Kind: Native, Handle: signerDescribeJob},
		{Name: "ListSigningJobs", Kind: Native, Handle: signerListJobs},
		{Name: "RevokeSignature", Kind: Native, Handle: signerRevokeSignature},
		{Name: "RevokeSigningProfile", Kind: Native, Handle: signerRevokeProfile},
		{Name: "GetRevocationStatus", Kind: Native, Handle: signerRevocationStatus},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Signing profiles are metadata for the AWS-managed AWSLambda-SHA384-ECDSA and Notation-OCI-SHA384-ECDSA platforms; signingMaterial, overrides and other platforms are refused with ValidationException because the simulator signs with the platform defaults and would not apply them. New profiles store platformDisplayName; profiles created by an earlier release do not have it. signingParameters are stored and returned on the profile only. The display names AWS Lambda and Notation for container registries come from the developer guide. A signatureValidityPeriod needs both a whole value of at least 1 and a type, and may not exceed 135 months, which the developer guide gives as the maximum supported: 135 MONTHS, 11 YEARS or 4109 DAYS (the day limit is the simulator's conversion). Canceled and revoked profiles are never deleted, unlike the retention the developer guide describes. A profile that an earlier release stored with overrides or a period outside this range stays readable and is refused for signing with ValidationException.",
		"SignPayload signs with a profile of the Notation platform only, and StartSigningJob with a profile of the AWSLambda-SHA384-ECDSA platform only. The first signature of a profile generates an ECDSA P-384 key pair with the Go standard library and a self-signed certificate valid for 30 years from that moment. The key is stored unencrypted as PKCS#8 in the team's local SQLite database, is never returned, and is not in an HSM or any AWS-managed store. The certificate is not issued by AWS, is not trusted by any verifier and says so in its subject. Do not use these keys outside the simulator.",
		"SignPayload accepts a payload of 1 to 4096 bytes whose payloadFormat is application/vnd.cncf.notary.payload.v1+json and signs the bytes as given: the payload is not parsed as a Notary payload. The returned signature is a JWS JSON serialization laid out like a Notary Project signature (protected header with alg ES384, cty, crit, signingScheme, signingTime and expiry, the certificate in the header x5c member, and the raw r and s values) and is verifiable offline with the certificate it carries. It was not checked against the notation client, it carries no timestamp countersignature, and its certificate chain is the single self-signed certificate. The metadata output member is not returned: its keys are not documented in the model.",
		"SignPayload creates a signing job that stores its profile, times and requester but neither the payload nor the signature. The signature expires after the profile's signatureValidityPeriod (135 months when not set), added to the signing time with calendar arithmetic; the expiry is recorded and returned, and is not enforced by any operation. A profile that is Canceled or Revoked cannot sign. A Region keeps at most 1000 jobs of both signing operations, a simulator limit; beyond it both return TooManyRequestsException. Following the developer guide, a job is visible through DescribeSigningJob and ListSigningJobs until six months after its signature expires, evaluated against the engine clock when read, and is removed by the next signing job in the Region after that.",
		"StartSigningJob signs one zip archive for the AWS Lambda platform, synchronously and in one transaction: it reads the named version from a versioning-enabled native S3 bucket of the Region and writes the signed archive as <prefix><jobId>.zip (a simulator choice; read the key from DescribeSigningJob) to a native S3 bucket of the same Region. Besides signer:StartSigningJob on the profile the caller needs s3:GetObjectVersion on the source object and s3:PutObject on the signed object. The signed archive holds every source entry unchanged and one more entry, META-INF/tenkacloud-simulator-signature.json: the same JWS envelope as SignPayload, over a manifest with the SHA-384 digest of the content of every other entry. That layout is the simulator's own and not the one AWS writes, so no AWS verifier accepts it, and Lambda in the simulator does not check it. A missing version returns ResourceNotFoundException. Another bucket refusal, a source that is not a readable zip archive, an archive that is already signed, repeats an entry, or holds more than 250 MiB unzipped (Lambda's quota), and a signed object over the 8 MiB object limit return ValidationException. A refused request creates no job and no object, so a job is never InProgress or Failed. As the operation documents, every later call with a clientRequestToken of the Region returns the first job, even when its other members differ, for as long as that job is visible.",
		"DescribeSigningJob and ListSigningJobs return source and signedObject for a StartSigningJob job only, and no signingMaterial, overrides or signingParameters because no job applied any. jobOwner and jobInvoker are the simulator account, and requestedBy is the authenticated principal. ListSigningJobs lists in creation order with at most 25 jobs per page when maxResults is not given (a simulator choice) and a NextToken bound to the same filters and Region; its status filter accepts the three modeled values and only Succeeded matches.",
		"RevokeSignature marks a job revoked once, with the caller and the reason (1 to 500 characters); revoking again is refused with ValidationException. RevokeSigningProfile requires the current profileVersion and an effective time that is not in the future, as the developer guide states. It moves an Active profile to Revoked, copies the reason into statusReason and records the effective time, the time and the caller in revocationRecord. Repeating the revocation of a Revoked profile may move the effective time earlier or keep it, never later (ValidationException), and replaces the reason while keeping who revoked the profile and when. A Canceled profile is refused with ValidationException, and CancelSigningProfile refuses a Revoked profile with ResourceNotFoundException because the operation models no other error. The refusals other than the two effective-time rules are local choices that were not checked against AWS.",
		"GetRevocationStatus returns profileVersionArn when that profile version is Revoked and the signatureTimestamp is after the effective time, and jobArn when the job is revoked; certificateHashes are accepted and never reported because certificates are not revoked locally. An unknown profile or job is reported as not revoked, since the operation models no not-found error. platformId must be one of the two supported platforms, and both ARNs must belong to the simulator account and Region. The policy condition key signer:ProfileVersion is not supplied to policy evaluation.",
		"GetSigningPlatform, ListSigningPlatforms (their algorithm and image format options are not documented in the pinned model or the pages read) and the profile permission operations return UnknownOperationException with HTTP 501. No container image is signed or pushed.",
		"PutSigningProfile for an existing profile name, including a canceled one, is refused; profile versions are never replaced. CancelSigningProfile keeps the profile with status Canceled, and ListSigningProfiles lists canceled and revoked profiles as well; its includeCanceled and statuses members are refused.",
	},
}

// signerPlatforms are the AWS-managed signing platforms that need no
// customer signing certificate.
var signerPlatforms = map[string]bool{"AWSLambda-SHA384-ECDSA": true, "Notation-OCI-SHA384-ECDSA": true}

// signerCancelable keeps a revoked profile revoked: cancelling only moves an
// Active profile to Canceled.
func signerCancelable(previous, _ map[string]any) error {
	if status, _ := previous["status"].(string); status == "Revoked" {
		return Failure("ResourceNotFoundException", "A revoked signing profile cannot be canceled.")
	}
	return nil
}

// signingProfile keeps profiles on platforms whose signing material AWS
// manages, so no certificate or key reference is stored. It refuses the
// members the simulator would store without applying.
func signingProfile(input map[string]any) error {
	if platform, _ := input["platformId"].(string); !signerPlatforms[platform] {
		return Failure("ValidationException", "The simulator supports only the AWSLambda-SHA384-ECDSA and Notation-OCI-SHA384-ECDSA platforms.")
	}
	if _, ok := input["signingMaterial"]; ok {
		return Failure("ValidationException", "AWS-managed signing platforms do not take signing material.")
	}
	if _, ok := input["overrides"]; ok {
		return Failure("ValidationException", "The simulator signs with the platform defaults and does not apply overrides.")
	}
	if period, ok := input["signatureValidityPeriod"]; ok {
		m, _ := period.(map[string]any)
		value, hasValue := Number(m["value"])
		unit, _ := m["type"].(string)
		if err := signerPeriod(value, hasValue, unit); err != nil {
			return err
		}
	}
	return nil
}

var detective = &Service{
	Model: "detective", Title: "Amazon Detective", IAMPrefix: "detective", Issues: []int{258},
	Resources: []*Resource{
		{Kind: "graph", Shape: "Graph", ID: "hex:32", ARN: "arn:{partition}:detective:{region}:{account}:graph:{id}",
			ARNMember: "Arn", Limit: 1, Cascade: true,
			Generate: map[string]any{"GraphArn": "$arn", "CreatedTime": "$now"}},
		// Severity stays absent: AWS does not publish how it is rated.
		{Kind: "investigation", Shape: "GetInvestigationResponse", Summary: "InvestigationDetail", ID: "digits:21",
			ARN: "arn:{partition}:detective:{region}:{account}:graph:{parent}/investigation/{id}", IDMember: "InvestigationId", Parent: "graph", Limit: 500,
			Generate: map[string]any{"GraphArn": "$parentArn", "CreatedTime": "$now", "Status": "SUCCESSFUL", "State": "ACTIVE"}},
	},
	Ops: []Op{
		{Name: "CreateGraph", Kind: Create, Resource: "graph", Check: detectiveCheckTags, Handle: detectiveCreateGraph},
		{Name: "ListGraphs", Kind: List, Resource: "graph", ListRequiresWildcard: true},
		{Name: "DeleteGraph", Kind: Delete, Resource: "graph", Lookup: "GraphArn"},
		{Name: "CreateMembers", Kind: Native, Check: detectiveCheckCreateMembers, Handle: detectiveCreateMembers},
		{Name: "GetMembers", Kind: Native, Handle: detectiveGetMembers},
		{Name: "ListMembers", Kind: Native, Handle: detectiveListMembers},
		{Name: "DeleteMembers", Kind: Native, Handle: detectiveDeleteMembers},
		{Name: "StartInvestigation", Kind: Create, Resource: "investigation", Parent: "GraphArn", AuthorizeResource: detectiveOnGraph,
			Check: detectiveCheckInvestigation, Record: detectiveInvestigate},
		{Name: "GetInvestigation", Kind: Read, Resource: "investigation", Parent: "GraphArn", Lookup: "InvestigationId", AuthorizeResource: detectiveOnGraph},
		{Name: "ListInvestigations", Kind: List, Resource: "investigation", Parent: "GraphArn", AuthorizeResource: detectiveOnGraph,
			Check: detectiveCheckInvestigationList, Handle: detectiveListInvestigations, Described: true},
		{Name: "UpdateInvestigationState", Kind: Update, Resource: "investigation", Parent: "GraphArn", Lookup: "InvestigationId", AuthorizeResource: detectiveOnGraph,
			Fields: []string{"State"}},
		{Name: "ListIndicators", Kind: Read, Resource: "investigation", Parent: "GraphArn", Lookup: "InvestigationId", AuthorizeResource: detectiveOnGraph,
			Check: detectiveCheckIndicators, Handle: detectiveListIndicators},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: detectiveCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"One behavior graph per Region, owned by the simulator account as its administrator account. CreateGraph on a Region that already has a graph returns the ARN of that graph and changes nothing, tags included, as the operation documents. DeleteGraph deletes the graph, its members and its investigations at once. CreateGraph and TagResource accept only tag keys of the official pattern ^(?!aws:)[a-zA-Z+-=._:/]+$; UntagResource removes any stored key, so a key stored by an earlier release can still be removed.",
		"CreateMembers verifies each account against the local AWS Organizations account ledger of the same simulator, the only other accounts the process knows: an account whose identifier and email address (compared without regard to case) match a ledger account is stored as INVITED with InvitedTime, any other as VERIFICATION_FAILED without InvitedTime. Verification is immediate, so VERIFICATION_IN_PROGRESS is never reported. The simulator sends no email: CreateMembers requires DisableEmailNotification true and refuses Message, both with ValidationException. An email address must follow the official pattern and hold no ASCII control character. An account that is already a member, a repeated account in one request and the administrator account are returned in UnprocessedAccounts and change nothing; the Reason texts are the simulator's own, because the documentation gives none.",
		"A behavior graph holds at most 1,200 member accounts, the documented quota, counting every stored member; a request that would pass it is refused whole with ServiceQuotaExceededException (HTTP 402). GetMembers and DeleteMembers report accounts that are not members, and the administrator account, in UnprocessedAccounts; DeleteMembers leaves AccountIds out when it removed none. ListMembers returns members in invitation order, at most MaxResults per page and 200 without it (the documented maximum; the default is the simulator's choice), with a NextToken bound to the operation, Region and graph. Members report no DisabledReason, data source package state or volume usage.",
		"The process hosts only the administrator account, so no member can answer an invitation: a member stays INVITED or VERIFICATION_FAILED until DeleteMembers or DeleteGraph removes it, and ENABLED and ACCEPTED_BUT_DISABLED are never reported. AcceptInvitation, RejectInvitation, DisassociateMembership, ListInvitations and StartMonitoringMember return UnknownOperationException with HTTP 501, as do the data source package and organization operations (14 of the 29 operations of the pinned model). CreateGraph and ListGraphs are authorized on \"*\", a CreateGraph that carries Tags also as detective:TagResource on the graph it would create, and every other operation on the graph ARN, before anything is read.",
		"StartInvestigation investigates one IAM user or role from the management events that the simulator records in the CloudTrail event history of the graph's Region, and is SUCCESSFUL at once. As Detective ingests from the moment it is enabled, only events recorded after the graph was created count. VPC flow logs, EKS audit logs, Security Hub findings and other Regions are not read. The scope time is 3 hours to 30 days, as documented, and does not end in the future. An entity without a recorded event in the graph up to the end of the scope is refused with ResourceNotFoundException. A local identity is a name, so the user and the role of one name are the same activity. The indicators are what the events proved when the investigation ran; later events do not change them.",
		"The indicators come from rules of the simulator, not from the detection of AWS, which is not published. TTP_OBSERVED: a recorded CloudTrail StopLogging or DeleteTrail call, counted by address with successes and failures; Procedure names the simulator's rule and the first event, and the technique is T1685.002 of MITRE ATT&CK. NEW_USER_AGENT: a user agent that no earlier event of the entity in the graph carries, only when it has events before the scope; IsNewForEntireAccount when no event of any identity before the scope carries it. RELATED_FINDING: a GuardDuty finding made from one of the entity's events in the scope; sample and archived findings are left out. The other indicator types need geolocation, network ownership, threat intelligence or finding groups: they are never reported, and ListIndicators refuses them as IndicatorType.",
		"Severity is absent from every investigation, because AWS does not publish how it is rated; a filter or an order by SEVERITY is refused with ValidationException. ListInvestigations returns active investigations, and archived ones when FilterCriteria asks for that State, newest first unless SortOrder is ASC. A graph holds at most 500 investigations of at most 64 KiB each, bounds of the simulator. Archived investigations are not removed after 90 days, and a NextToken does not expire after 24 hours.",
	},
}

var ram = &Service{
	Model: "ram", Title: "AWS Resource Access Manager", IAMPrefix: "ram", Issues: []int{265},
	Resources: []*Resource{
		// The documented quota is 25,000 resource shares per Region.
		{Kind: "resourceShare", Shape: "ResourceShare", ID: "uuid", ARN: "arn:{partition}:ram:{region}:{account}:resource-share/{id}",
			ARNMember: "resourceShareArn", NameMember: "name", Limit: 25000,
			Generate: map[string]any{"owningAccountId": "$account", "resourceOwner": "SELF", "status": "ACTIVE", "featureSet": "STANDARD",
				"allowExternalPrincipals": true, "creationTime": "$now", "lastUpdatedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateResourceShare", Kind: Create, Resource: "resourceShare", Check: ramCheckPrincipals, Handle: ramOperation},
		{Name: "GetResourceShares", Kind: List, Resource: "resourceShare", Names: "resourceShareArns", ListRequiresWildcard: true,
			Filters: map[string]string{"resourceOwner": "resourceOwner", "name": "name", "resourceShareStatus": "status"}},
		{Name: "UpdateResourceShare", Kind: Update, Resource: "resourceShare", Lookup: "resourceShareArn",
			Fields: []string{"name", "allowExternalPrincipals"}, Touch: []string{"lastUpdatedTime"}},
		{Name: "DeleteResourceShare", Kind: Delete, Resource: "resourceShare", Lookup: "resourceShareArn", Set: map[string]any{"returnValue": true}},
		{Name: "AssociateResourceShare", Kind: Native, Check: ramCheckPrincipals, Handle: ramOperation},
		{Name: "DisassociateResourceShare", Kind: Native, Check: ramCheckPrincipals, Handle: ramOperation},
		{Name: "GetResourceShareAssociations", Kind: Native, Handle: ramOperation},
		{Name: "ListPrincipals", Kind: Native, Handle: ramOperation},
		{Name: "ListResources", Kind: Native, Handle: ramOperation},
		{Name: "ListResourceTypes", Kind: Native, Handle: ramOperation},
		{Name: "GetResourceShareInvitations", Kind: Native, Handle: ramOperation},
		{Name: "AcceptResourceShareInvitation", Kind: Native, Handle: ramOperation},
		{Name: "RejectResourceShareInvitation", Kind: Native, Handle: ramOperation},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceShareArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceShareArn"},
	},
	Bounds: []string{
		"The simulator account owns every resource share. A principal is a 12-digit account ID; organization, organizational unit, IAM role and IAM user principals are refused with InvalidParameterException. permissionArns and sources are refused: no managed permission is attached or evaluated.",
		"A share holds transit gateways and VPC Lattice services and service networks that the account owns in the Region of the share; ListResourceTypes returns these types. Another type, Region or account is refused with InvalidParameterException, and a resource that does not exist with UnknownResourceException. CreateResourceShare and AssociateResourceShare also need ec2:DescribeTransitGateways on * for a transit gateway and vpc-lattice:PutResourcePolicy on a service or service network that they add, before the resource is looked up. EC2 subnets are refused too, because AWS shares them only within an organization and that is not simulated. Deleting the resource removes its associations.",
		"A resource association is a record. The simulator serves one account per process, so no principal of another account can use a shared resource: the association is ASSOCIATED with a statusMessage that says so, and ListResources reports the resource as UNAVAILABLE. Nothing changes for the owner.",
		"A new principal association is reported ASSOCIATED and sends one PENDING invitation addressed to that account. The simulator account can list, accept and reject only the invitations addressed to itself, so sharing with its own account ID (accepted as a simulator choice; AWS behavior for self-sharing was not verified) is how a single-account exercise drives the whole lifecycle. An invitation addressed to another account is invisible and answers ResourceShareInvitationArnNotFoundException. Accepting or rejecting does not change the association, and invitations never expire.",
		"Quotas: 25,000 resource shares and 25,000 principal associations per Region, 5,000 principals per share and 250 pending invitations per Region, each refused with ResourceShareLimitExceededException. Resource associations have the same quotas as principal associations, and a request names at most 100 resources. The Associate, Disassociate, Create, Accept and Reject operations replay the stored result of a repeated clientToken for 24 hours and refuse a changed request with IdempotentParameterMismatchException. UpdateResourceShare and DeleteResourceShare refuse clientToken. CreateResourceShare with tags also needs ram:TagResource. Native list pages hold at most 500 items by default.",
		"DisassociateResourceShare and DeleteResourceShare remove the association, its invitation and the share immediately instead of keeping DISASSOCIATED or DELETED records; the response reports DISASSOCIATED once. ListPrincipals, ListResources and GetResourceShares return no items for resourceOwner OTHER-ACCOUNTS.",
		"Managed permissions, resource policies, the resources of a pending invitation, replace-permission work, organization sharing and promotion operations return UnknownOperationException with HTTP 501.",
	},
}

var securityHub = &Service{
	Model: "securityhub", Title: "AWS Security Hub", IAMPrefix: "securityhub", Issues: []int{268},
	Resources: []*Resource{
		// The create request is the only official shape that carries the
		// caller-chosen Id that forms the action target ARN.
		{Kind: "actionTarget", Shape: "CreateActionTargetRequest", Summary: "ActionTarget", ID: "name",
			ARN:       "arn:{partition}:securityhub:{region}:{account}:action/custom/{name}",
			ARNMember: "ActionTargetArn", NameMember: "Id", Unique: true, Limit: 50},
		{Kind: "insight", Shape: "Insight", ID: "uuid", ARN: "arn:{partition}:securityhub:{region}:{account}:insight/{account}/custom/{id}",
			ARNMember: "InsightArn", NameMember: "Name", Limit: 100},
	},
	Ops: []Op{
		{Name: "CreateActionTarget", Kind: Create, Resource: "actionTarget"},
		{Name: "DescribeActionTargets", Kind: List, Resource: "actionTarget", Names: "ActionTargetArns"},
		{Name: "UpdateActionTarget", Kind: Update, Resource: "actionTarget", Lookup: "ActionTargetArn", Fields: []string{"Name", "Description"}},
		{Name: "DeleteActionTarget", Kind: Delete, Resource: "actionTarget", Lookup: "ActionTargetArn"},
		{Name: "CreateInsight", Kind: Create, Resource: "insight"},
		{Name: "GetInsights", Kind: List, Resource: "insight", Names: "InsightArns"},
		{Name: "UpdateInsight", Kind: Update, Resource: "insight", Lookup: "InsightArn", Fields: []string{"Name", "Filters", "GroupByAttribute"}},
		{Name: "DeleteInsight", Kind: Delete, Resource: "insight", Lookup: "InsightArn"},
		{Name: "EnableSecurityHub", Kind: Native, Handle: shOp(shEnableSecurityHub), Check: shCheckEnableTags},
		{Name: "DescribeHub", Kind: Native, Handle: shOp(shDescribeHub)},
		{Name: "DisableSecurityHub", Kind: Native, Handle: shOp(shDisableSecurityHub)},
		{Name: "TagResource", Kind: Native, Handle: shProjected(shTags), Check: shCheckTagInput},
		{Name: "UntagResource", Kind: Native, Handle: shProjected(shTags), Check: shCheckTagInput},
		{Name: "ListTagsForResource", Kind: Native, Handle: shProjected(shTags)},
		{Name: "DescribeStandards", Kind: Native, Handle: shOp(shDescribeStandards)},
		{Name: "BatchEnableStandards", Kind: Native, Handle: shOp(shBatchEnableStandards), Check: shCheckEnableStandards},
		{Name: "GetEnabledStandards", Kind: Native, Handle: shOp(shGetEnabledStandards)},
		{Name: "BatchDisableStandards", Kind: Native, Handle: shOp(shBatchDisableStandards)},
		{Name: "DescribeStandardsControls", Kind: Native, Handle: shOp(shDescribeStandardsControls)},
		{Name: "UpdateStandardsControl", Kind: Native, Handle: shOp(shUpdateStandardsControl), Check: shCheckUpdateControl},
		{Name: "CreateMembers", Kind: Native, Handle: shOp(shCreateMembers), Check: shCheckMembers},
		{Name: "GetMembers", Kind: Native, Handle: shOp(shGetMembers), Check: shCheckMembers},
		{Name: "ListMembers", Kind: Native, Handle: shOp(shListMembers)},
		{Name: "DeleteMembers", Kind: Native, Handle: shOp(shDeleteMembers), Check: shCheckMembers},
		{Name: "BatchImportFindings", Kind: Native, Handle: shProjected(shBatchImportFindings), Check: shCheckImport},
		{Name: "GetFindings", Kind: Native, Handle: shOp(shGetFindings)},
		{Name: "BatchUpdateFindings", Kind: Native, Handle: shOp(shBatchUpdateFindings), Check: shCheckBatchUpdate},
	},
	Bounds: []string{
		"The scope is Security Hub CSPM in one account. EnableSecurityHub, DescribeHub and DisableSecurityHub keep one hub per Region; ControlFindingGenerator defaults to SECURITY_CONTROL, AutoEnableControls is always reported true and cannot be changed, and EnableDefaultStandards (default true) enables FSBP v1.0.0 and CIS v1.2.0. A second enable returns ResourceConflictException (409). Every other native operation below needs the hub and otherwise returns InvalidAccessException (401); the user guide documents that only for BatchImportFindings, which reports it per finding. DisableSecurityHub removes standards subscriptions, control settings, member records and hub tags at once. A hub enabled again deletes the archived findings of a hub disabled for 30 days or longer and the active findings of one disabled for 90 days or longer, the documented times; until then the rows of a disabled Region stay stored. TagResource, UntagResource and ListTagsForResource serve the hub ARN only (ResourceNotFoundException for any other ARN), with the official TagKey pattern and at most 50 tags. EnableSecurityHub with Tags is also authorized as securityhub:TagResource on the hub ARN, the dependent action the service authorization reference lists. AWS refuses DisableSecurityHub for an administrator by invitation that has member accounts; here no member is ever associated, and DisableSecurityHub deletes the member records and succeeds.",
		"DescribeStandards lists three standards, copied from the describe-standards example of the AWS CLI reference: AWS Foundational Security Best Practices v1.0.0, CIS AWS Foundations Benchmark v1.2.0 and PCI DSS v3.2.1; StandardsManagedBy is omitted and no other standard can be enabled (InvalidInputException). BatchEnableStandards answers READY and BatchDisableStandards DELETING, and both take effect in the same transaction: no check runs, so there is no PENDING period. Enabling an enabled standard changes nothing; a non-empty StandardsInput, a repeated ARN, or a subscription that is not enabled in BatchDisableStandards refuses the whole request with InvalidInputException. DescribeStandardsControls lists the 368, 43 and 44 controls of those standards as the user guide listed them on 2026-12-10 (FSBP page; consolidation mapping table for CIS and PCI) with ControlId, Title, SeverityRating, ControlStatus and ControlStatusUpdatedAt; Description, RemediationUrl and RelatedRequirements are omitted because no page that was read gives the API's values. ControlId is the standard control ID of that table, which for CIS v1.2.0 is the bare number (for example 1.10) as in the documented control ARN; the spelling the real API returns for CIS was not verified. UpdateStandardsControl needs ControlStatus, needs DisabledReason to disable, and stores the reason with either status; an unknown control or a standard that is not enabled returns ResourceNotFoundException. No security check runs, no AWS Config rule exists and no control finding is ever generated. Pages hold MaxResults or, by the simulator's choice, 100 controls.",
		"CreateMembers stores member records with the status Created, GetMembers and DeleteMembers read and remove them and report unknown accounts in UnprocessedAccounts, and ListMembers follows OnlyAssociated: the default TRUE lists members whose status is Enabled, which no member reaches, because InviteMembers and every invitation, administrator and organization operation return 501. Account IDs must be 12 digits (InvalidInputException, a simulator rule); the account itself and an account that is already a member are reported in UnprocessedAccounts with messages the simulator words. The documented quota of 10,000 member accounts per Region is enforced with LimitExceededException (429). Accounts are not checked for existence, nothing is sent to them, and no finding of another account becomes visible. ListMembers pages hold MaxResults or, by the simulator's choice, 50 members.",
		"BatchImportFindings accepts findings whose ProductArn is the default product ARN of the account and Region and whose AwsAccountId is the account; anything else, and every finding while the hub is disabled, is returned in FailedFindings with ErrorCode InvalidAccess. A finding that breaks a documented ASFF rule is returned with ErrorCode InvalidInput (a code the simulator chose): SchemaVersion 2018-10-08; the documented lengths, in characters, of Id, Title, Description, Note.Text, ProductFields and UserDefinedFields; 1 to 32 Resources; 1 to 50 Types; a Severity with Label or Normalized (0 to 100); Confidence and Criticality from 0 to 100; CreatedAt, UpdatedAt, FirstObservedAt, LastObservedAt and Note.UpdatedAt in a documented timestamp format, rounded to milliseconds and within the years 0001 to 9999 in UTC; and at most 240 KB (245,760 bytes of the simulator's JSON encoding). Other timestamps inside a finding are stored unchecked. Region, ProcessedAt, Workflow.Status NEW, RecordState ACTIVE, the Severity Label and Normalized pair and FindingProviderFields are populated as documented; ProductName, CompanyName and VerificationState are not invented. A finding with a known Id is updated only when its UpdatedAt is later than the stored one, never in Note, UserDefinedFields, VerificationState or Workflow, and in Confidence, Criticality, RelatedFindings, Severity and Types by the documented FindingProviderFields rules; an update that names one of the three optional ones in neither place keeps both stored values (a simulator choice). The documented resets of the workflow status to NEW are applied. No EventBridge event is sent. Request bodies are limited to 256 KiB and each Region to 10,000 stored findings (LimitExceededException), both simulator limits. The request is authorized on every ProductArn it names. The official pattern of AssumeRolePolicyDocument, which the generic validation cannot compile, refuses the whole request with InvalidInputException.",
		"GetFindings returns the findings of the Region that have not expired: an ACTIVE finding 90 days and an ARCHIVED finding 30 days after the later of ProcessedAt and UpdatedAt, evaluated at the engine clock on each read. It evaluates 50 of the filter attributes (the top-level, Severity, Resource identity and tag, Compliance, Workflow, Note, RelatedFindings and FindingProviderFields ones) and refuses the network, process, malware, threat-intelligence, resource-detail, vulnerability, Keyword and Sample filters, more than 10 attributes, more than 20 values, and the CONTAINS, NOT_CONTAINS and CONTAINS_WORD comparisons with InvalidInputException. EQUALS and PREFIX are joined by OR and NOT_EQUALS and PREFIX_NOT_EQUALS by AND as documented; joining several number or date filters of one attribute by OR, inclusive Start and End, and DateRange ending at the engine clock are the simulator's reading. SortCriteria accepts the top-level fields Id, ProductArn, GeneratorId, AwsAccountId, Title, RecordState, Confidence, Criticality, CreatedAt, UpdatedAt, FirstObservedAt and LastObservedAt; other fields are refused, and a field named again is ignored because it cannot change the order. Filters and sorting read only the filterable values of each finding (ProductFields, UserDefinedFields and ResourceTags through an index of their pairs) and only the documents of the page are decoded. Without SortCriteria findings come in order of first import; pages hold MaxResults or, by the simulator's choice, 100 findings. BatchUpdateFindings changes Note, Severity, VerificationState, Confidence, Criticality, Types, UserDefinedFields, Workflow and RelatedFindings of up to 100 findings, replaces each attribute it names, leaves UpdatedAt and the retention unchanged, and reports FindingNotFound, DuplicatedFindingIdentifier and FindingSizeExceeded in UnprocessedFindings; a request that names no attribute is refused.",
		"Custom action targets and custom insights are configuration metadata that, as in earlier versions, need no hub and are not removed by DisableSecurityHub; insight results are never computed and managed insights are not listed. Invitations, organization and administrator operations, products, automation rules, configuration policies, finding aggregators, finding history, UpdateSecurityHubConfiguration, UpdateFindings, the security-control operations and every V2 operation of the new Security Hub return UnknownOperationException with HTTP 501.",
	},
}

var shield = &Service{
	Model: "shield", Title: "AWS Shield", IAMPrefix: "shield", Issues: []int{271}, Global: true,
	Resources: []*Resource{
		// One protection per protected resource: the resource ARN is the
		// unique name, the protection ID the identifier. The limit covers the
		// documented 1,000 per resource type, enforced per type by the handler.
		{Kind: "protection", Shape: "Protection", ID: "uuid", ARN: "arn:{partition}:shield::{account}:protection/{id}",
			ARNMember: "ProtectionArn", IDMember: "Id", NameMember: "ResourceArn", Unique: true, Limit: 6000,
			Generate: map[string]any{"ProtectionId": "$id", "HealthCheckIds": []any{}}},
		{Kind: "protectionGroup", Shape: "ProtectionGroup", ID: "name", ARN: "arn:{partition}:shield::{account}:protection-group/{name}",
			ARNMember: "ProtectionGroupArn", NameMember: "ProtectionGroupId", Unique: true, Limit: 100,
			Generate: map[string]any{"Members": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateSubscription", Kind: Native, Handle: shieldOp(shieldCreateSubscription)},
		{Name: "DescribeSubscription", Kind: Native, Handle: shieldOp(shieldDescribeSubscription)},
		{Name: "GetSubscriptionState", Kind: Native, Handle: shieldOp(shieldGetSubscriptionState)},
		{Name: "UpdateSubscription", Kind: Native, Handle: shieldOp(shieldUpdateSubscription)},
		{Name: "DeleteSubscription", Kind: Native, Handle: shieldOp(shieldDeleteSubscription)},
		{Name: "CreateProtection", Kind: Create, Resource: "protection", Handle: shieldOp(shieldCreateProtection)},
		{Name: "DescribeProtection", Kind: Read, Resource: "protection", Lookup: "ProtectionId", LookupAlt: []string{"ResourceArn"}, Handle: shieldOp(shieldDescribeProtection)},
		{Name: "ListProtections", Kind: List, Resource: "protection", Handle: shieldOp(shieldListProtections)},
		{Name: "DeleteProtection", Kind: Delete, Resource: "protection", Lookup: "ProtectionId", Handle: shieldOp(shieldDelete("Protection", "ProtectionId"))},
		{Name: "CreateProtectionGroup", Kind: Create, Resource: "protectionGroup", Check: protectionGroupPattern, Handle: shieldOp(shieldCreateProtectionGroup)},
		{Name: "DescribeProtectionGroup", Kind: Read, Resource: "protectionGroup", Lookup: "ProtectionGroupId", Handle: shieldOp(shieldDescribeGroup)},
		{Name: "ListProtectionGroups", Kind: List, Resource: "protectionGroup", Handle: shieldOp(shieldListProtectionGroups)},
		{Name: "UpdateProtectionGroup", Kind: Update, Resource: "protectionGroup", Lookup: "ProtectionGroupId", Check: protectionGroupPattern, Handle: shieldOp(shieldUpdateProtectionGroup)},
		{Name: "DeleteProtectionGroup", Kind: Delete, Resource: "protectionGroup", Lookup: "ProtectionGroupId", Handle: shieldOp(shieldDelete("ProtectionGroup", "ProtectionGroupId"))},
		{Name: "ListResourcesInProtectionGroup", Kind: Read, Resource: "protectionGroup", Lookup: "ProtectionGroupId", Handle: shieldOp(shieldListResourcesInGroup)},
		{Name: "ListAttacks", Kind: Native, Handle: shieldOp(shieldListAttacks)},
		{Name: "DescribeAttack", Kind: Native, Handle: shieldOp(shieldDescribeAttack)},
		{Name: "DescribeAttackStatistics", Kind: Native, Handle: shieldOp(shieldAttackStatistics)},
		{Name: "AssociateDRTRole", Kind: Native, Handle: shieldOp(shieldAssociateRole)},
		{Name: "DisassociateDRTRole", Kind: Native, Handle: shieldOp(shieldDisassociateRole)},
		{Name: "AssociateDRTLogBucket", Kind: Native, Handle: shieldOp(shieldAssociateBucket)},
		{Name: "DisassociateDRTLogBucket", Kind: Native, Handle: shieldOp(shieldDisassociateBucket)},
		{Name: "DescribeDRTAccess", Kind: Native, Handle: shieldOp(shieldDescribeAccess)},
		{Name: "AssociateProactiveEngagementDetails", Kind: Native, Handle: shieldOp(shieldAssociateProactive)},
		{Name: "EnableProactiveEngagement", Kind: Native, Handle: shieldOp(shieldSetProactive("ENABLED"))},
		{Name: "DisableProactiveEngagement", Kind: Native, Handle: shieldOp(shieldSetProactive("DISABLED"))},
		{Name: "UpdateEmergencyContactSettings", Kind: Native, Handle: shieldOp(shieldUpdateContacts)},
		{Name: "DescribeEmergencyContactSettings", Kind: Native, Handle: shieldOp(shieldDescribeContacts)},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"Shield Advanced is local configuration: the subscription (one-year term, AutoRenew), protections, protection groups, response team access, proactive engagement and emergency contacts are stored. No traffic is inspected or mitigated, nobody is billed and nobody is contacted: the Shield Response Team, e-mail addresses and phone numbers are never reached, and the stored role and S3 log bucket names are not resolved or used.",
		"CreateProtection checks the resource ARN against the simulator's own stores for exactly these types: CloudFront distributions, Route 53 hosted zones, Application Load Balancers and Global Accelerator standard accelerators. A missing resource is InvalidResourceException. Elastic IP allocations and Classic Load Balancers have no native store and are refused with InvalidResourceException. Protections need an active subscription and count against the documented 1,000 per resource type; ListProtections supports the documented InclusionFilters.",
		"Protection group members are computed when read from the protections that exist: ALL lists every protected resource, BY_RESOURCE_TYPE those of the type, and ARBITRARY the stored Members that are currently protected. At most 100 groups and 1,000 ARBITRARY members are allowed, the documented default quotas.",
		"Nothing is detected or mitigated. An attack record exists only when the simulator operator supplies it: POST /_simulator/v1/shield/attacks, a control for the administrator token that is not an AWS API, replaces the whole set with synthetic AttackDetail records of resources protected at that moment. Every AttackId begins with synthetic-, Mitigations is always empty, and a record is never derived from traffic. ListAttacks returns the records whose start and end lie in the ranges sent and names the distinct vector types of their sub-resources. DescribeAttack answers any other ID with AccessDeniedException as documented for an unknown attack. DescribeAttackStatistics has no member for the synthetic label: it counts the records that started in the documented range of midnight UTC one year ago to midnight UTC today, and by the simulator's rule AttackVolume is the largest Max of their counters whose Unit is BPS, PPS or RPS. Without records the list is empty and the count is zero.",
		"DeleteSubscription and changing AutoRenew are refused with LockedSubscriptionException until the term allows them; deleting a subscription removes its protections and groups. Health check association and application layer automatic response depend on Route 53 health checks and WAF web ACLs the simulator cannot verify and return UnknownOperationException with HTTP 501.",
	},
}

// protectionGroupPattern applies the documented rule that Members belong to
// ARBITRARY groups and ResourceType to BY_RESOURCE_TYPE groups only.
func protectionGroupPattern(input map[string]any) error {
	pattern, _ := input["Pattern"].(string)
	_, members := input["Members"]
	_, resourceType := input["ResourceType"]
	if members != (pattern == "ARBITRARY") || resourceType != (pattern == "BY_RESOURCE_TYPE") {
		return Failure("InvalidParameterException", "Set Members only for the ARBITRARY pattern and ResourceType only for the BY_RESOURCE_TYPE pattern.")
	}
	return nil
}

var verifiedPermissions = &Service{
	Model: "verifiedpermissions", Title: "Amazon Verified Permissions", IAMPrefix: "verifiedpermissions", Issues: []int{272},
	Resources: []*Resource{
		{Kind: "policyStore", Shape: "GetPolicyStoreOutput", Summary: "PolicyStoreItem", ID: "alnum:22",
			ARN:       "arn:{partition}:verifiedpermissions::{account}:policy-store/{id}",
			ARNMember: "arn", IDMember: "policyStoreId", Limit: 50,
			Generate: map[string]any{"createdDate": "$now", "lastUpdatedDate": "$now", "deletionProtection": "DISABLED", "cedarVersion": "CEDAR_4"}},
	},
	Ops: []Op{
		{Name: "CreatePolicyStore", Kind: Create, Resource: "policyStore", Check: noDeletionProtection},
		{Name: "GetPolicyStore", Kind: Read, Resource: "policyStore", Lookup: "policyStoreId", Accept: []string{"tags"}},
		{Name: "ListPolicyStores", Kind: List, Resource: "policyStore"},
		{Name: "UpdatePolicyStore", Kind: Update, Resource: "policyStore", Lookup: "policyStoreId", Check: noDeletionProtection,
			Fields: []string{"validationSettings", "deletionProtection", "description"}, Touch: []string{"lastUpdatedDate"}},
		{Name: "DeletePolicyStore", Kind: Delete, Resource: "policyStore", Lookup: "policyStoreId"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
		{Name: "PutSchema", Kind: Native, Handle: (*request).vpOperation},
		{Name: "GetSchema", Kind: Native, Handle: (*request).vpOperation},
		{Name: "CreatePolicy", Kind: Native, Handle: (*request).vpOperation, Check: vpCheckPolicyDefinition},
		{Name: "UpdatePolicy", Kind: Native, Handle: (*request).vpOperation},
		{Name: "GetPolicy", Kind: Native, Handle: (*request).vpOperation},
		{Name: "DeletePolicy", Kind: Native, Handle: (*request).vpOperation},
		{Name: "ListPolicies", Kind: Native, Handle: (*request).vpOperation},
		{Name: "BatchGetPolicy", Kind: Native, Handle: (*request).vpOperation, Action: "GetPolicy"},
		{Name: "IsAuthorized", Kind: Native, Handle: (*request).vpOperation, Check: vpCheckIsAuthorized},
		{Name: "BatchIsAuthorized", Kind: Native, Handle: (*request).vpOperation, Action: "IsAuthorized", Check: vpCheckBatch},
	},
	Bounds: []string{
		"A schema is stored per policy store. Only the Cedar JSON subset of namespaces with entityTypes (memberOfTypes only) and actions (memberOf only) is accepted; attribute shapes, tags, common types, appliesTo and annotations are refused. In STRICT mode a policy is accepted only if every entity type and action it names is declared (a store without a schema rejects all policies); attribute and operator type checking is not performed. Requests that supply entities are checked against a stored schema.",
		"Static policies are stored per policy store and evaluated by a bounded Cedar evaluator written for the simulator: permit and forbid; principal and resource scopes ==, in, is and is-in; action scopes ==, in and in-list; when and unless clauses with boolean, long and string literals, sets, records, entity references, attribute access, has, like, is, in, ==, !=, <, <=, >, >=, &&, ||, !, unary minus, + - *, if-then-else and contains, containsAll and containsAny. Annotations, template slots, extension types and functions (ip, decimal, datetime, duration), tags and every other construct are refused when the policy is created or updated, never stored.",
		"IsAuthorized and BatchIsAuthorized follow Cedar semantics: a satisfied forbid denies, otherwise a satisfied permit allows, otherwise the request is denied by default. Determining policies are the satisfied policies of the winning effect; a policy that raises an evaluation error is not satisfied and is reported in errors. Principal, action and resource are required; entities carry attributes and parents; context is a contextMap; cedarJson entities and context, entity tags and extension-typed values are refused. The wording of error descriptions is the simulator's own.",
		"Policy templates, template-linked policies, identity sources and the token operations IsAuthorizedWithToken and BatchIsAuthorizedWithToken return UnknownOperationException with HTTP 501 (CreatePolicy refuses templateLinked definitions). Local limits, not the Amazon Verified Permissions quotas: 200 policies per store, 100000 bytes of schema, 1000 entities per request and 16 MiB of policies and schemas per team.",
		"deletionProtection ENABLED is refused; GetPolicyStore always includes tags, and deleting a missing policy store returns ResourceNotFoundException instead of succeeding. Deleting a policy store deletes its schema and policies.",
	},
}

// noDeletionProtection refuses deletion protection, which would require the
// bounded delete to consult stored state it does not inspect.
func noDeletionProtection(input map[string]any) error {
	if protection, _ := input["deletionProtection"].(string); strings.EqualFold(protection, "ENABLED") {
		return Failure("ValidationException", "Deletion protection is not supported by the simulator.")
	}
	return nil
}
