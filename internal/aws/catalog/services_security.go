package catalog

import (
	"strings"
)

// Reviewed bounded specifications for security, identity and compliance
// services. Each binds only official operations whose effect is configuration
// metadata: nothing is issued, signed, scanned, detected, evaluated, shared
// with another account or sent to an external system.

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
		{Name: "RequestCertificate", Kind: Create, Resource: "certificate", Check: acmCheckRequest},
		{Name: "ImportCertificate", Kind: Create, Resource: "certificate", Check: acmCheckImport, Handle: (*request).acmImport},
		{Name: "GetCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn", Handle: (*request).acmGet},
		{Name: "ExportCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn", Check: acmCheckExport, Handle: (*request).acmExport},
		{Name: "DescribeCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn"},
		{Name: "ListCertificates", Kind: List, Resource: "certificate", Check: acmCheckList},
		{Name: "UpdateCertificateOptions", Kind: Update, Resource: "certificate", Lookup: "CertificateArn", Fields: []string{"Options"}, Merged: acmCheckOptions},
		{Name: "DeleteCertificate", Kind: Delete, Resource: "certificate", Lookup: "CertificateArn"},
		{Name: "GetAccountConfiguration", Kind: Read, Resource: "accountConfiguration"},
		{Name: "PutAccountConfiguration", Kind: Put, Resource: "accountConfiguration", Accept: []string{"IdempotencyToken"}},
		{Name: "AddTagsToCertificate", Kind: Tag, Lookup: "CertificateArn"},
		{Name: "ListTagsForCertificate", Kind: ListTags, Lookup: "CertificateArn"},
		{Name: "RemoveTagsFromCertificate", Kind: Untag, Lookup: "CertificateArn", Handle: (*request).pcaUntag},
	},
	Bounds: []string{
		"A certificate requested without CertificateAuthorityArn is public: it stays PENDING_VALIDATION with no key pair, certificate body, domain validation record, validation email or renewal, and no DNS, HTTP or email system is contacted. Nothing local could issue it truthfully, so GetCertificate and ExportCertificate answer RequestInProgressException for it.",
		"A certificate requested with the CertificateAuthorityArn of an ACTIVE local Private CA authority in the same Region is issued at once: a real key pair (RSA_2048, EC_prime256v1 or EC_secp384r1, of the same algorithm family as the authority's key) is generated, the authority signs an end-entity certificate valid for 395 days (a simulator choice, not an ACM value), and the certificate is Type PRIVATE and Status ISSUED. The issuer is the local simulator authority; the certificate is not trusted outside the simulator, the authority's ACM permission grant is not modeled, and the issuance is not recorded in the authority.",
		"ValidationMethod, IdempotencyToken, DomainValidationOptions, ManagedBy, Options on a private certificate, and the key algorithms RSA_1024, RSA_3072, RSA_4096 and EC_secp521r1 on a request are refused; RenewCertificate, RevokeCertificate and ResendValidationEmail return UnknownOperationException with HTTP 501. RenewalEligibility is always INELIGIBLE and InUseBy is always empty: no renewal and no association with another service is simulated or observed.",
		"ImportCertificate parses one PEM certificate, an unencrypted PEM private key and an optional chain, and stores them with the key unencrypted in the team database. It requires a certificate valid now, a non-empty issuer, a common name or DNS subject alternative name, a key of RSA 1024, 2048, 3072 or 4096 bits or ECDSA P-256, P-384 or P-521 that matches the private key, and a signature of the same algorithm family as its key, an OCSP URL of at most 1000 characters, and a chain in which each certificate signed the one before it (at most 10 certificates). Replacing a certificate with CertificateArn is refused.",
		"GetCertificate returns the stored certificate and chain. ExportCertificate returns the certificate, its chain and the private key encrypted as PKCS #8 (PBES2, PBKDF2-HMAC-SHA256 with 100000 iterations, AES-256-CBC) with a passphrase of ASCII characters other than #, $ and %; the certificate then reports Exported true; only private certificates issued by the simulator are exported, and imported certificates are refused.",
		"ListCertificates lists RSA_1024 and RSA_2048 certificates unless Includes.keyTypes names other algorithms, and applies CertificateStatuses. An ISSUED certificate past its NotAfter on the engine clock reads as EXPIRED in DescribeCertificate, ListCertificates and the CertificateStatuses filter, without a stored change or a background task; GetCertificate and ExportCertificate still return it. Includes.keyUsage, extendedKeyUsage, exportOption and managedBy, SortBy and SortOrder are refused. UpdateCertificateOptions applies only to public requests; Options.Export is stored but never consulted.",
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
		"SignPayload signs with a profile of the Notation platform only. The first signature of a profile generates an ECDSA P-384 key pair with the Go standard library and a self-signed certificate valid for 30 years from that moment. The key is stored unencrypted as PKCS#8 in the team's local SQLite database, is never returned, and is not in an HSM or any AWS-managed store. The certificate is not issued by AWS, is not trusted by any verifier and says so in its subject. Do not use these keys outside the simulator.",
		"SignPayload accepts a payload of 1 to 4096 bytes whose payloadFormat is application/vnd.cncf.notary.payload.v1+json and signs the bytes as given: the payload is not parsed as a Notary payload. The returned signature is a JWS JSON serialization laid out like a Notary Project signature (protected header with alg ES384, cty, crit, signingScheme, signingTime and expiry, the certificate in the header x5c member, and the raw r and s values) and is verifiable offline with the certificate it carries. It was not checked against the notation client, it carries no timestamp countersignature, and its certificate chain is the single self-signed certificate. The metadata output member is not returned: its keys are not documented in the model.",
		"SignPayload creates a signing job that stores its profile, times and requester but neither the payload nor the signature. The signature expires after the profile's signatureValidityPeriod (135 months when not set), added to the signing time with calendar arithmetic; the expiry is recorded and returned, and is not enforced by any operation. A profile that is Canceled or Revoked, or that belongs to the AWSLambda-SHA384-ECDSA platform, cannot sign. A Region keeps at most 1000 jobs, a simulator limit; beyond it SignPayload returns TooManyRequestsException. Following the developer guide, a job is visible through DescribeSigningJob and ListSigningJobs until six months after its signature expires, evaluated against the engine clock when read, and is removed by the next SignPayload in the Region after that.",
		"DescribeSigningJob and ListSigningJobs return the members a payload job has: no source, signedObject or signingMaterial, and neither overrides nor signingParameters because the job applied none. jobOwner and jobInvoker are the simulator account, and requestedBy is the authenticated principal. ListSigningJobs lists in creation order with at most 25 jobs per page when maxResults is not given (a simulator choice) and a NextToken bound to the same filters and Region; its status filter accepts the three modeled values and only Succeeded matches.",
		"RevokeSignature marks a job revoked once, with the caller and the reason (1 to 500 characters); revoking again is refused with ValidationException. RevokeSigningProfile requires the current profileVersion and an effective time that is not in the future, as the developer guide states. It moves an Active profile to Revoked, copies the reason into statusReason and records the effective time, the time and the caller in revocationRecord. Repeating the revocation of a Revoked profile may move the effective time earlier or keep it, never later (ValidationException), and replaces the reason while keeping who revoked the profile and when. A Canceled profile is refused with ValidationException, and CancelSigningProfile refuses a Revoked profile with ResourceNotFoundException because the operation models no other error. The refusals other than the two effective-time rules are local choices that were not checked against AWS.",
		"GetRevocationStatus returns profileVersionArn when that profile version is Revoked and the signatureTimestamp is after the effective time, and jobArn when the job is revoked; certificateHashes are accepted and never reported because certificates are not revoked locally. An unknown profile or job is reported as not revoked, since the operation models no not-found error. platformId must be one of the two supported platforms, and both ARNs must belong to the simulator account and Region. The policy condition key signer:ProfileVersion is not supplied to policy evaluation.",
		"StartSigningJob (it needs an S3 source and destination, which Signer does not have in the simulator), GetSigningPlatform, ListSigningPlatforms (their algorithm and image format options are not documented in the pinned model or the pages read) and the profile permission operations return UnknownOperationException with HTTP 501. Nothing signs an object, an image or a Lambda package.",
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
			ARNMember: "Arn", Limit: 1,
			Generate: map[string]any{"GraphArn": "$arn", "CreatedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateGraph", Kind: Create, Resource: "graph", Check: detectiveCheckTags, Handle: detectiveCreateGraph},
		{Name: "ListGraphs", Kind: List, Resource: "graph", ListRequiresWildcard: true},
		{Name: "DeleteGraph", Kind: Delete, Resource: "graph", Lookup: "GraphArn"},
		{Name: "CreateMembers", Kind: Native, Check: detectiveCheckCreateMembers, Handle: detectiveCreateMembers},
		{Name: "GetMembers", Kind: Native, Handle: detectiveGetMembers},
		{Name: "ListMembers", Kind: Native, Handle: detectiveListMembers},
		{Name: "DeleteMembers", Kind: Native, Handle: detectiveDeleteMembers},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: detectiveCheckTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"One behavior graph per Region, owned by the simulator account as its administrator account. CreateGraph on a Region that already has a graph returns the ARN of that graph and changes nothing, tags included, as the operation documents. No data source is ingested, no data table is built and no finding, entity profile, investigation or indicator is produced. DeleteGraph deletes the graph and its members at once. CreateGraph and TagResource accept only tag keys of the official pattern ^(?!aws:)[a-zA-Z+-=._:/]+$; UntagResource removes any stored key, so a key stored by an earlier release can still be removed.",
		"CreateMembers verifies each account against the local AWS Organizations account ledger of the same simulator, the only other accounts the process knows: an account whose identifier and email address (compared without regard to case) match a ledger account is stored as INVITED with InvitedTime, any other as VERIFICATION_FAILED without InvitedTime. Verification is immediate, so VERIFICATION_IN_PROGRESS is never reported. The simulator sends no email: CreateMembers requires DisableEmailNotification true and refuses Message, both with ValidationException. An email address must follow the official pattern and hold no ASCII control character. An account that is already a member, a repeated account in one request and the administrator account are returned in UnprocessedAccounts and change nothing; the Reason texts are the simulator's own, because the documentation gives none.",
		"A behavior graph holds at most 1,200 member accounts, the documented quota, counting every stored member; a request that would pass it is refused whole with ServiceQuotaExceededException (HTTP 402). GetMembers and DeleteMembers report accounts that are not members, and the administrator account, in UnprocessedAccounts; DeleteMembers leaves AccountIds out when it removed none. ListMembers returns members in invitation order, at most MaxResults per page and 200 without it (the documented maximum; the default is the simulator's choice), with a NextToken bound to the operation, Region and graph. Members report no DisabledReason, data source package state or volume usage.",
		"The process hosts only the administrator account, so no member can answer an invitation: a member stays INVITED or VERIFICATION_FAILED until DeleteMembers or DeleteGraph removes it, and ENABLED and ACCEPTED_BUT_DISABLED are never reported. AcceptInvitation, RejectInvitation, DisassociateMembership, ListInvitations and StartMonitoringMember return UnknownOperationException with HTTP 501, as do the data source package, investigation, indicator and organization operations (19 of the 29 operations of the pinned model). CreateGraph and ListGraphs are authorized on \"*\", a CreateGraph that carries Tags also as detective:TagResource on the graph it would create, and every other operation on the graph ARN, before anything is read.",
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
		{Name: "ListPrincipals", Kind: Native, Check: ramCheckNoResources, Handle: ramOperation},
		{Name: "GetResourceShareInvitations", Kind: Native, Handle: ramOperation},
		{Name: "AcceptResourceShareInvitation", Kind: Native, Handle: ramOperation},
		{Name: "RejectResourceShareInvitation", Kind: Native, Handle: ramOperation},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceShareArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceShareArn"},
	},
	Bounds: []string{
		"The simulator account owns every resource share. A principal is a 12-digit account ID; organization, organizational unit, IAM role and IAM user principals are refused with InvalidParameterException. resourceArns, permissionArns and sources are refused: no resource is verified, shared or made accessible, no managed permission is evaluated and no other account gains access.",
		"A new principal association is reported ASSOCIATED and sends one PENDING invitation addressed to that account. The simulator account can list, accept and reject only the invitations addressed to itself, so sharing with its own account ID (accepted as a simulator choice; AWS behavior for self-sharing was not verified) is how a single-account exercise drives the whole lifecycle. An invitation addressed to another account is invisible and answers ResourceShareInvitationArnNotFoundException. Accepting or rejecting does not change the association, and invitations never expire.",
		"Quotas: 25,000 resource shares and 25,000 principal associations per Region, 5,000 principals per share and 250 pending invitations per Region, each refused with ResourceShareLimitExceededException. The Associate, Disassociate, Create, Accept and Reject operations replay the stored result of a repeated clientToken for 24 hours and refuse a changed request with IdempotentParameterMismatchException. UpdateResourceShare and DeleteResourceShare refuse clientToken. CreateResourceShare with tags also needs ram:TagResource. Native list pages hold at most 500 items by default.",
		"DisassociateResourceShare and DeleteResourceShare remove the association, its invitation and the share immediately instead of keeping DISASSOCIATED or DELETED records; the response reports DISASSOCIATED once. GetResourceShareAssociations with associationType RESOURCE and ListPrincipals with resourceOwner OTHER-ACCOUNTS return no items, and ListPrincipals refuses the resourceArn and resourceType filters. GetResourceShares returns no shares for resourceOwner OTHER-ACCOUNTS.",
		"Managed permissions, resource policies, resource types, listing of resources, replace-permission work, organization sharing and promotion operations return UnknownOperationException with HTTP 501.",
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
	},
	Bounds: []string{
		"Custom action targets and custom insights are configuration metadata that need no prior EnableSecurityHub call: no finding is ingested or sent to EventBridge, and insight results are never computed. Managed insights are not listed.",
		"Hub enablement, findings, standards, controls, automation rules, configuration policies, aggregators, members and tagging return UnknownOperationException with HTTP 501.",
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
		"No attack ever happens: ListAttacks returns an empty list, DescribeAttack answers every ID with AccessDeniedException as documented for an unknown attack, and DescribeAttackStatistics reports zero attacks for the documented range of midnight UTC one year ago to midnight UTC today.",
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
