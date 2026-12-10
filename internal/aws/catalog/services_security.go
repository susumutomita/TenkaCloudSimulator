package catalog

import (
	"regexp"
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
		{Name: "RequestCertificate", Kind: Create, Resource: "certificate", Check: certificateRequest},
		{Name: "DescribeCertificate", Kind: Read, Resource: "certificate", Lookup: "CertificateArn"},
		{Name: "ListCertificates", Kind: List, Resource: "certificate"},
		{Name: "UpdateCertificateOptions", Kind: Update, Resource: "certificate", Lookup: "CertificateArn", Fields: []string{"Options"}},
		{Name: "DeleteCertificate", Kind: Delete, Resource: "certificate", Lookup: "CertificateArn"},
		{Name: "GetAccountConfiguration", Kind: Read, Resource: "accountConfiguration"},
		{Name: "PutAccountConfiguration", Kind: Put, Resource: "accountConfiguration", Accept: []string{"IdempotencyToken"}},
		{Name: "AddTagsToCertificate", Kind: Tag, Lookup: "CertificateArn"},
		{Name: "ListTagsForCertificate", Kind: ListTags, Lookup: "CertificateArn"},
	},
	Bounds: []string{
		"Requested certificates stay PENDING_VALIDATION with RSA_2048 keys: no key pair, certificate body, domain validation record, validation email or renewal is produced, and no DNS, HTTP or email system is contacted.",
		"ValidationMethod, IdempotencyToken, CertificateAuthorityArn (private issuance), ManagedBy and other key algorithms are refused; ImportCertificate (private keys), ExportCertificate, GetCertificate, RenewCertificate, RevokeCertificate and ResendValidationEmail return UnknownOperationException with HTTP 501.",
		"ListCertificates returns every stored certificate in creation order; its Includes, CertificateStatuses, SortBy and SortOrder members are refused.",
		"RemoveTagsFromCertificate is not implemented because its key/value removal list has no catalog tag binding; AddTagsToCertificate and ListTagsForCertificate are.",
		"PutAccountConfiguration stores ExpiryEvents on every call; its idempotency token is accepted but no earlier result is replayed, and no expiry event is ever emitted.",
	},
}

// certificateRequest refuses request members whose official effect is
// issuance or key generation the simulator does not perform.
func certificateRequest(input map[string]any) error {
	if _, ok := input["CertificateAuthorityArn"]; ok {
		return Failure("InvalidParameterException", "Private certificate issuance through ACM Private CA is not performed by the simulator.")
	}
	if _, ok := input["ManagedBy"]; ok {
		return Failure("InvalidParameterException", "Certificates managed by another service are not supported by the simulator.")
	}
	if algorithm, ok := input["KeyAlgorithm"].(string); ok && algorithm != "RSA_2048" {
		return Failure("InvalidParameterException", "The simulator stores only RSA_2048 certificate requests.")
	}
	return nil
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
		{Name: "CreateGraph", Kind: Create, Resource: "graph"},
		{Name: "ListGraphs", Kind: List, Resource: "graph"},
		{Name: "DeleteGraph", Kind: Delete, Resource: "graph", Lookup: "GraphArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"A behavior graph is configuration metadata: no data source is ingested and no investigation, indicator or finding is produced. A second graph in the same Region is refused.",
		"Members, invitations, datasource packages, investigations and organization APIs return UnknownOperationException with HTTP 501.",
	},
}

var ram = &Service{
	Model: "ram", Title: "AWS Resource Access Manager", IAMPrefix: "ram", Issues: []int{265},
	Resources: []*Resource{
		{Kind: "resourceShare", Shape: "ResourceShare", ID: "uuid", ARN: "arn:{partition}:ram:{region}:{account}:resource-share/{id}",
			ARNMember: "resourceShareArn", NameMember: "name", Limit: 100,
			Generate: map[string]any{"owningAccountId": "$account", "resourceOwner": "SELF", "status": "ACTIVE", "featureSet": "STANDARD",
				"allowExternalPrincipals": true, "creationTime": "$now", "lastUpdatedTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateResourceShare", Kind: Create, Resource: "resourceShare"},
		{Name: "GetResourceShares", Kind: List, Resource: "resourceShare", Names: "resourceShareArns",
			Filters: map[string]string{"resourceOwner": "resourceOwner", "name": "name", "resourceShareStatus": "status"}},
		{Name: "UpdateResourceShare", Kind: Update, Resource: "resourceShare", Lookup: "resourceShareArn",
			Fields: []string{"name", "allowExternalPrincipals"}, Touch: []string{"lastUpdatedTime"}},
		{Name: "DeleteResourceShare", Kind: Delete, Resource: "resourceShare", Lookup: "resourceShareArn", Set: map[string]any{"returnValue": true}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceShareArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceShareArn"},
	},
	Bounds: []string{
		"Resource shares are configuration metadata owned by the simulator account: resourceArns, principals, sources and permissionArns are refused, so nothing is shared, no invitation is sent and no other account gains access.",
		"Associations, invitations, managed permissions, resource policies and organization sharing return UnknownOperationException with HTTP 501. GetResourceShares returns no shares for resourceOwner OTHER-ACCOUNTS.",
		"DeleteResourceShare removes the share immediately instead of keeping it in the DELETED state; clientToken members are refused.",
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
		// unique name, the protection ID the identifier.
		{Kind: "protection", Shape: "Protection", ID: "uuid", ARN: "arn:{partition}:shield::{account}:protection/{id}",
			ARNMember: "ProtectionArn", IDMember: "Id", NameMember: "ResourceArn", Unique: true, Limit: 100,
			Generate: map[string]any{"ProtectionId": "$id"}},
		{Kind: "protectionGroup", Shape: "ProtectionGroup", ID: "name", ARN: "arn:{partition}:shield::{account}:protection-group/{name}",
			ARNMember: "ProtectionGroupArn", NameMember: "ProtectionGroupId", Unique: true, Limit: 100,
			Generate: map[string]any{"Members": []any{}}},
	},
	Ops: []Op{
		{Name: "CreateProtection", Kind: Create, Resource: "protection", Check: protectedResource},
		{Name: "DescribeProtection", Kind: Read, Resource: "protection", Lookup: "ProtectionId"},
		{Name: "ListProtections", Kind: List, Resource: "protection"},
		{Name: "DeleteProtection", Kind: Delete, Resource: "protection", Lookup: "ProtectionId"},
		{Name: "CreateProtectionGroup", Kind: Create, Resource: "protectionGroup", Check: protectionGroupPattern},
		{Name: "DescribeProtectionGroup", Kind: Read, Resource: "protectionGroup", Lookup: "ProtectionGroupId"},
		{Name: "ListProtectionGroups", Kind: List, Resource: "protectionGroup"},
		{Name: "DeleteProtectionGroup", Kind: Delete, Resource: "protectionGroup", Lookup: "ProtectionGroupId"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"Protections and protection groups are configuration metadata that behave as if a Shield Advanced subscription exists: no traffic is inspected or mitigated, no attack is detected and no subscription or billing commitment is made.",
		"Protected resource ARNs must name a supported resource type but are not checked against other services; DescribeProtection looks up by ProtectionId only, and list InclusionFilters are refused.",
		"Subscriptions, attacks, DRT access, health checks, emergency contacts, proactive engagement, application-layer automatic response and UpdateProtectionGroup return UnknownOperationException with HTTP 501.",
	},
}

// shieldResource matches the resource types Shield Advanced can protect.
var shieldResource = regexp.MustCompile(`^arn:aws:(cloudfront::\d{12}:distribution/|route53:::hostedzone/|globalaccelerator::\d{12}:accelerator/|ec2:[a-z0-9-]+:\d{12}:eip-allocation/eipalloc-|elasticloadbalancing:[a-z0-9-]+:\d{12}:loadbalancer/)[A-Za-z0-9/_.-]+$`)

// protectedResource refuses ARNs of resource types Shield cannot protect.
func protectedResource(input map[string]any) error {
	if arn, _ := input["ResourceArn"].(string); !shieldResource.MatchString(arn) {
		return Failure("InvalidResourceException", "ResourceArn must name a CloudFront distribution, Route 53 hosted zone, Global Accelerator accelerator, Elastic IP allocation or load balancer.")
	}
	return nil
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
	},
	Bounds: []string{
		"Policy stores are configuration metadata: no Cedar policy, template, schema or identity source is stored and no authorization request is evaluated.",
		"IsAuthorized, IsAuthorizedWithToken, their batch forms, policies, policy templates, schemas and identity sources return UnknownOperationException with HTTP 501.",
		"deletionProtection ENABLED is refused; GetPolicyStore always includes tags, and deleting a missing policy store returns ResourceNotFoundException instead of succeeding.",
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
