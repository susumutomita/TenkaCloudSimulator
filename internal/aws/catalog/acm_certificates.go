package catalog

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AWS Certificate Manager keeps one local certificate beside the catalog row
// of every certificate that exists: a private certificate signed by a local
// AWS Private CA authority, a validated public one signed by the local test CA
// (acm_validation.go), or an imported one. A request that is not validated has
// no certificate and no key, so it has no row here. Every row follows its
// catalog row, so deleting the certificate deletes the key.
const acmSchema = `
CREATE TABLE IF NOT EXISTS aws_acm_certificates(
 arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 chain TEXT NOT NULL,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0));`

const (
	// acmPrivateValidity is the validity of a certificate issued from a local
	// authority. The simulator chooses it; no source states the ACM value.
	acmPrivateValidity = 395 * 24 * time.Hour
	// maxACMNames is the default ACM quota of domain names per certificate.
	maxACMNames = 10
	// maxACMChainCertificates bounds an imported chain; a simulator budget.
	maxACMChainCertificates = 10
	// acmExportIterations is the PBKDF2 cost of an exported private key.
	acmExportIterations = 100000
	// acmValidationWindow is how long ACM tries to validate a requested
	// certificate before it reads as VALIDATION_TIMED_OUT (model: 72 hours).
	acmValidationWindow = 72 * time.Hour
)

// acmRevocationReasons are the reasons the ACM user guide page "Revoke an
// AWS Certificate Manager public certificate" lists: Unspecified,
// Affiliation changed, Superseded and Cessation of operation.
var acmRevocationReasons = []string{"UNSPECIFIED", "AFFILIATION_CHANGED", "SUPERSEDED", "CESSATION_OF_OPERATION"}

var (
	acmRequestKeys = []string{"RSA_2048", "EC_prime256v1", "EC_secp384r1"}

	oidPBES2      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}
	oidPBKDF2     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12}
	oidHMACSHA256 = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}
	oidAES256CBC  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}

	acmSignatureNames = map[x509.SignatureAlgorithm]string{
		x509.SHA1WithRSA: "SHA1WITHRSA", x509.SHA256WithRSA: "SHA256WITHRSA", x509.SHA384WithRSA: "SHA384WITHRSA", x509.SHA512WithRSA: "SHA512WITHRSA",
		x509.ECDSAWithSHA1: "SHA1WITHECDSA", x509.ECDSAWithSHA256: "SHA256WITHECDSA", x509.ECDSAWithSHA384: "SHA384WITHECDSA", x509.ECDSAWithSHA512: "SHA512WITHECDSA",
	}
	acmKeyUsageNames = []struct {
		bit  x509.KeyUsage
		name string
	}{
		{x509.KeyUsageDigitalSignature, "DIGITAL_SIGNATURE"}, {x509.KeyUsageContentCommitment, "NON_REPUDIATION"},
		{x509.KeyUsageKeyEncipherment, "KEY_ENCIPHERMENT"}, {x509.KeyUsageDataEncipherment, "DATA_ENCIPHERMENT"},
		{x509.KeyUsageKeyAgreement, "KEY_AGREEMENT"}, {x509.KeyUsageCertSign, "CERTIFICATE_SIGNING"},
		{x509.KeyUsageCRLSign, "CRL_SIGNING"}, {x509.KeyUsageEncipherOnly, "ENCIPHER_ONLY"}, {x509.KeyUsageDecipherOnly, "DECIPHER_ONLY"},
	}
	acmExtendedKeyUsageNames = map[x509.ExtKeyUsage][2]string{
		x509.ExtKeyUsageServerAuth:      {"TLS_WEB_SERVER_AUTHENTICATION", "1.3.6.1.5.5.7.3.1"},
		x509.ExtKeyUsageClientAuth:      {"TLS_WEB_CLIENT_AUTHENTICATION", "1.3.6.1.5.5.7.3.2"},
		x509.ExtKeyUsageCodeSigning:     {"CODE_SIGNING", "1.3.6.1.5.5.7.3.3"},
		x509.ExtKeyUsageEmailProtection: {"EMAIL_PROTECTION", "1.3.6.1.5.5.7.3.4"},
		x509.ExtKeyUsageIPSECEndSystem:  {"IPSEC_END_SYSTEM", "1.3.6.1.5.5.7.3.5"},
		x509.ExtKeyUsageIPSECTunnel:     {"IPSEC_TUNNEL", "1.3.6.1.5.5.7.3.6"},
		x509.ExtKeyUsageIPSECUser:       {"IPSEC_USER", "1.3.6.1.5.5.7.3.7"},
		x509.ExtKeyUsageTimeStamping:    {"TIME_STAMPING", "1.3.6.1.5.5.7.3.8"},
		x509.ExtKeyUsageOCSPSigning:     {"OCSP_SIGNING", "1.3.6.1.5.5.7.3.9"},
		x509.ExtKeyUsageAny:             {"ANY", "2.5.29.37.0"},
	}
)

func acmFailure(code, format string, args ...any) error {
	return &fault{kind: "validation", code: code, message: fmt.Sprintf(format, args...)}
}

// acmCheckRequest refuses request members whose official effect the local
// workflow does not perform.
func acmCheckRequest(input map[string]any) error {
	if domain, _ := input["DomainName"].(string); len(domain) > 64 {
		return Failure("InvalidParameterException", "DomainName becomes the Common Name and cannot exceed 64 octets; put a longer name in SubjectAlternativeNames.")
	}
	if _, ok := input["ManagedBy"]; ok {
		return Failure("InvalidParameterException", "Certificates managed by another service are not supported by the simulator.")
	}
	if _, ok := input["DomainValidationOptions"]; ok {
		return Failure("InvalidParameterException", "DomainValidationOptions names the domain that receives validation emails; the simulator sends none.")
	}
	if input["ValidationMethod"] == "HTTP" {
		return Failure("InvalidParameterException", "HTTP validation is for certificates requested through CloudFront, which the simulator does not support; use DNS.")
	}
	sans, _ := input["SubjectAlternativeNames"].([]any)
	if len(acmNames(dataText(input["DomainName"]), sans)) > maxACMNames {
		return Failure("LimitExceededException", "A certificate has at most 10 domain names, the default ACM quota.")
	}
	if algorithm, ok := input["KeyAlgorithm"].(string); ok && !containsString(acmRequestKeys, algorithm) {
		return Failure("InvalidParameterException", "The simulator accepts the key algorithms RSA_2048, EC_prime256v1 and EC_secp384r1 for a certificate request; the other listed algorithms are for imported certificates only.")
	}
	if _, private := input["CertificateAuthorityArn"]; private {
		if _, ok := input["ValidationMethod"]; ok {
			return Failure("InvalidParameterException", "ValidationMethod applies to public certificates; the domains of a private certificate are not validated.")
		}
		if _, ok := input["Options"]; ok {
			return Failure("InvalidParameterException", "Options apply to public certificates; a certificate from a private authority carries none.")
		}
	}
	return nil
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// acmCheckImport refuses what the local import does not support.
func acmCheckImport(input map[string]any) error {
	if _, ok := input["CertificateArn"]; ok {
		return Failure("InvalidParameterException", "Reimporting a certificate is not supported by the simulator; delete the certificate and import it again.")
	}
	return nil
}

// acmCheckExport refuses a passphrase the official documentation excludes.
func acmCheckExport(input map[string]any) error {
	passphrase, _ := input["Passphrase"].([]byte)
	for _, b := range passphrase {
		if b > 0x7f || b == '#' || b == '$' || b == '%' {
			return Failure("ValidationException", "Passphrase may use any ASCII character except #, $ and %.")
		}
	}
	return nil
}

// acmCheckOptions limits UpdateCertificateOptions to certificates the
// options describe.
func acmCheckOptions(document, _ map[string]any) error {
	if document["Type"] != "AMAZON_ISSUED" {
		return Failure("InvalidStateException", "Certificate options apply only to certificates requested through ACM without a private authority.")
	}
	return nil
}

// acmExportable reports whether the request of a public certificate opted in
// to the export of its key.
func acmExportable(document map[string]any) bool {
	return lookupPath(document, "Options.Export") == "ENABLED"
}

// acmPatchOptions keeps the export choice of the request. CertificateOptions:
// "You cannot update the value of Export after the certificate is created."
func acmPatchOptions(previous, document map[string]any) error {
	options, _ := document["Options"].(map[string]any)
	if options == nil {
		return nil
	}
	if _, given := options["Export"]; given && acmExportable(document) != acmExportable(previous) {
		return Failure("InvalidStateException", "Options.Export cannot be changed after the certificate is created; request another certificate.")
	}
	if before := lookupPath(previous, "Options.Export"); before != nil {
		options["Export"] = before
	}
	return nil
}

// acmMaterial is what a certificate stores beside its catalog row.
type acmMaterial struct {
	certificate []byte
	chain       string
	pkcs8       []byte
	authority   *row
}

func (m *acmMaterial) store(tx *sql.Tx, arn string) error {
	return exactlyOne(tx.Exec("INSERT INTO aws_acm_certificates(arn, certificate, chain, pkcs8) VALUES(?,?,?,?)", arn, m.certificate, m.chain, m.pkcs8))
}

func acmSerial(certificate *x509.Certificate) string {
	hexa := fmt.Sprintf("%x", certificate.SerialNumber)
	if len(hexa)%2 == 1 {
		hexa = "0" + hexa
	}
	parts := make([]string, 0, len(hexa)/2)
	for i := 0; i < len(hexa); i += 2 {
		parts = append(parts, hexa[i:i+2])
	}
	return strings.Join(parts, ":")
}

// acmKeyAlgorithm names the key of a certificate with the official enum.
func acmKeyAlgorithm(public crypto.PublicKey) (string, bool) {
	switch key := public.(type) {
	case *rsa.PublicKey:
		name := fmt.Sprintf("RSA_%d", key.N.BitLen())
		return name, containsString([]string{"RSA_1024", "RSA_2048", "RSA_3072", "RSA_4096"}, name)
	case *ecdsa.PublicKey:
		switch key.Curve {
		case elliptic.P256():
			return "EC_prime256v1", true
		case elliptic.P384():
			return "EC_secp384r1", true
		case elliptic.P521():
			return "EC_secp521r1", true
		}
	}
	return "", false
}

// acmDescribe stores the members of a parsed certificate in a document.
func acmDescribe(document map[string]any, certificate *x509.Certificate, algorithm string) {
	document["Serial"] = acmSerial(certificate)
	document["Subject"] = certificate.Subject.String()
	document["Issuer"] = certificate.Issuer.String()
	document["NotBefore"] = certificate.NotBefore.UTC().Format(time.RFC3339Nano)
	document["NotAfter"] = certificate.NotAfter.UTC().Format(time.RFC3339Nano)
	document["KeyAlgorithm"] = algorithm
	if name, ok := acmSignatureNames[certificate.SignatureAlgorithm]; ok {
		document["SignatureAlgorithm"] = name
	}
	domain := certificate.Subject.CommonName
	if domain == "" {
		domain = certificate.DNSNames[0]
	}
	document["DomainName"] = domain
	names := []any{}
	for _, name := range certificate.DNSNames {
		names = append(names, name)
	}
	if len(names) > 0 {
		document["SubjectAlternativeNames"] = names
	}
	usages := []any{}
	for _, usage := range acmKeyUsageNames {
		if certificate.KeyUsage&usage.bit != 0 {
			usages = append(usages, map[string]any{"Name": usage.name})
		}
	}
	if len(usages) > 0 {
		document["KeyUsages"] = usages
	}
	extended := []any{}
	for _, usage := range certificate.ExtKeyUsage {
		if known, ok := acmExtendedKeyUsageNames[usage]; ok {
			extended = append(extended, map[string]any{"Name": known[0], "OID": known[1]})
		}
	}
	for _, oid := range certificate.UnknownExtKeyUsage {
		extended = append(extended, map[string]any{"Name": "CUSTOM", "OID": oid.String()})
	}
	if len(extended) > 0 {
		document["ExtendedKeyUsages"] = extended
	}
}

// acmPEM encodes one PEM block ending in a newline, so that the blocks the
// official export guide concatenates stay separate.
func acmPEM(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

func acmChainPEM(certificates ...*x509.Certificate) string {
	var chain strings.Builder
	for _, certificate := range certificates {
		chain.WriteString(acmPEM("CERTIFICATE", certificate.Raw))
	}
	return chain.String()
}

// acmNames returns the names of a certificate: the domain name first, then
// the alternative names, without duplicates.
func acmNames(domain string, sans []any) []string {
	names := []string{domain}
	for _, item := range sans {
		if name := dataText(item); !containsString(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// acmIssue signs a private certificate with a local Private CA authority. A
// request that names no authority is public: it returns nil and leaves the
// domains to be validated. The key pair is generated here, outside the write
// transaction; the authority row is checked again where the certificate is
// stored.
func (q *request) acmIssue(r *row) (*acmMaterial, error) {
	domain := dataText(q.input["DomainName"])
	sans, _ := q.input["SubjectAlternativeNames"].([]any)
	arn, ok := q.input["CertificateAuthorityArn"].(string)
	if !ok {
		acmAwaitValidation(r.Document, q.e.cfg.Account, acmNames(domain, sans), dataText(q.input["ValidationMethod"]))
		return nil, nil
	}
	algorithm := dataText(q.input["KeyAlgorithm"])
	if algorithm == "" {
		algorithm = "RSA_2048"
	}
	material, err := q.acmSign(r, arn, algorithm, domain, sans)
	if err != nil {
		return nil, err
	}
	r.Document["Exported"] = false
	return material, nil
}

// acmSign generates a key pair and has the local authority sign a private
// certificate for domain and sans. It sets the certificate fields of the
// document; issuance and renewal both use it.
func (q *request) acmSign(r *row, arn, algorithm, domain string, sans []any) (*acmMaterial, error) {
	missing := acmFailure("InvalidArnException", "The certificate authority %s does not exist in this Region.", arn)
	authorityRow, err := findARN(q.e.store.db, "acm-pca", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (authorityRow.Region != q.region || authorityRow.Kind != "certificateAuthority") {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	now := q.now()
	if status := pcaStatus(authorityRow.Document, now); status != "ACTIVE" {
		return nil, acmFailure("InvalidParameterException", "The certificate authority must be ACTIVE to issue certificates; it is %s.", status)
	}
	authority, err := q.pcaLoad(arn)
	if err != nil {
		return nil, err
	}
	key, err := authority.signer()
	if err != nil {
		return nil, acmFailure("InvalidParameterException", "%v", err)
	}
	if authority.certificate == nil {
		return nil, errors.New("an ACTIVE certificate authority has no stored certificate")
	}
	issued := now.Truncate(time.Second)
	notAfter := issued.Add(acmPrivateValidity)
	if notAfter.After(authority.certificate.NotAfter) {
		return nil, acmFailure("InvalidParameterException", "The certificate authority expires at %s, before the %d-day validity of a certificate.", authority.certificate.NotAfter.UTC().Format(time.RFC3339), acmPrivateValidity/(24*time.Hour))
	}
	if _, known := pcaKeyAlgorithms[algorithm]; !known {
		return nil, fmt.Errorf("stored certificate has an unknown key algorithm %q", algorithm)
	}
	if want := pcaKeyAlgorithms[algorithm].family; want != pcaFamily(key) {
		return nil, acmFailure("InvalidParameterException", "The %s key algorithm %s does not match the %s key of the certificate authority; the algorithm family must match.", want, algorithm, pcaFamily(key))
	}
	signature := pcaSignatures[dataText(lookupPath(authorityRow.Document, "CertificateAuthorityConfiguration.SigningAlgorithm"))]
	material, certificate, err := acmLeaf(authority, signature.algorithm, algorithm, acmNames(domain, sans), issued, notAfter)
	if err != nil {
		return nil, err
	}
	material.authority = &authorityRow
	acmDescribe(r.Document, certificate, algorithm)
	r.Document["Status"] = "ISSUED"
	r.Document["Type"] = "PRIVATE"
	delete(r.Document, "Options")
	r.Document["IssuedAt"] = now.Format(time.RFC3339Nano)
	return material, nil
}

// acmLeaf generates a key pair and has an authority sign the end-entity
// certificate of names, the first of which is the common name.
func acmLeaf(authority *pcaAuthority, signature x509.SignatureAlgorithm, algorithm string, names []string, issued, notAfter time.Time) (*acmMaterial, *x509.Certificate, error) {
	key, err := pcaKeyAlgorithms[algorithm].generate()
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: names[0]}, DNSNames: names}, key)
	if err != nil {
		return nil, nil, acmFailure("InvalidParameterException", "The domain names cannot be encoded in a certificate: %v", err)
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, nil, err
	}
	signed, _, err := pcaSign(pcaEndEntityTemplate, csr, issued, notAfter, signature, authority)
	if err != nil {
		return nil, nil, acmFailure("InvalidParameterException", "The certificate cannot be signed: %v", err)
	}
	certificate, err := x509.ParseCertificate(signed)
	if err != nil {
		return nil, nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	chain := []*x509.Certificate{authority.certificate}
	if authority.chain != "" {
		rest, err := pcaParseCertificates([]byte(authority.chain), "CertificateChain")
		if err != nil {
			return nil, nil, fmt.Errorf("the stored certificate chain of the authority is unusable: %v", err)
		}
		chain = append(chain, rest...)
	}
	return &acmMaterial{certificate: signed, chain: acmChainPEM(chain...), pkcs8: pkcs8}, certificate, nil
}

// acmSignatureFamily is the key family of the CA that made a signature.
func acmSignatureFamily(algorithm x509.SignatureAlgorithm) string {
	switch algorithm {
	case x509.SHA1WithRSA, x509.SHA256WithRSA, x509.SHA384WithRSA, x509.SHA512WithRSA, x509.SHA256WithRSAPSS, x509.SHA384WithRSAPSS, x509.SHA512WithRSAPSS:
		return "RSA"
	case x509.ECDSAWithSHA1, x509.ECDSAWithSHA256, x509.ECDSAWithSHA384, x509.ECDSAWithSHA512:
		return "ECDSA"
	}
	return ""
}

// acmStatus is the status of a certificate at now: an issued certificate
// whose validity has ended reads as EXPIRED, without a stored change, as
// pcaStatus does for an authority.
func acmStatus(document map[string]any, now time.Time) any {
	status := document["Status"]
	if status == "PENDING_VALIDATION" {
		// The model's Status documentation: "ACM makes repeated attempts to
		// validate a certificate for 72 hours and then times out."
		if created, err := time.Parse(time.RFC3339Nano, dataText(document["CreatedAt"])); err == nil && now.Sub(created) >= acmValidationWindow {
			return "VALIDATION_TIMED_OUT"
		}
		return status
	}
	if status != "ISSUED" {
		return status
	}
	if end, err := time.Parse(time.RFC3339Nano, dataText(document["NotAfter"])); err == nil && now.After(end) {
		return "EXPIRED"
	}
	return status
}

// acmListed applies the filters of ListCertificates the simulator supports.
// The status filter sees the status at now.
func acmListed(document, input map[string]any, now time.Time) bool {
	includes, _ := input["Includes"].(map[string]any)
	types := []any{"RSA_1024", "RSA_2048"}
	if given, ok := includes["keyTypes"].([]any); ok {
		types = given
	}
	if !slices.Contains(types, document["KeyAlgorithm"]) {
		return false
	}
	statuses, ok := input["CertificateStatuses"].([]any)
	return !ok || slices.Contains(statuses, acmStatus(document, now))
}

// acmCheckList refuses the filters and sort orders the simulator does not apply.
func acmCheckList(input map[string]any) error {
	if includes, ok := input["Includes"].(map[string]any); ok {
		for member := range includes {
			if member != "keyTypes" {
				return Failure("ValidationException", "Includes."+member+" is not supported by the simulator; only keyTypes is.")
			}
		}
	}
	return nil
}

// acmParseKey reads one unencrypted PEM private key.
func acmParseKey(data []byte) (crypto.Signer, error) {
	block, rest := pem.Decode(bytes.TrimSpace(data))
	if block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, acmFailure("InvalidParameterException", "PrivateKey must be exactly one PEM block.")
	}
	if block.Type == "ENCRYPTED PRIVATE KEY" || len(block.Headers) != 0 {
		return nil, acmFailure("InvalidParameterException", "The private key must be unencrypted.")
	}
	var parsed any
	var err error
	switch block.Type {
	case "PRIVATE KEY":
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		parsed, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, acmFailure("InvalidParameterException", "PrivateKey must be a PEM PRIVATE KEY, RSA PRIVATE KEY or EC PRIVATE KEY block.")
	}
	signer, ok := parsed.(crypto.Signer)
	if err != nil || !ok {
		return nil, acmFailure("InvalidParameterException", "PrivateKey is not a usable RSA or elliptic curve private key.")
	}
	return signer, nil
}

// acmImport imports one certificate with its private key and optional chain.
func (q *request) acmImport() (map[string]any, error) {
	body, _ := q.input["Certificate"].([]byte)
	keyData, _ := q.input["PrivateKey"].([]byte)
	chainData, _ := q.input["CertificateChain"].([]byte)
	// prepareCreate stores request members; the certificate, key and chain
	// are stored in their own table, so only the tags go through it.
	tags := q.input["Tags"]
	q.input = map[string]any{}
	if tags != nil {
		q.input["Tags"] = tags
	}
	r, _, err := q.prepareCreate(0)
	if err != nil {
		return nil, err
	}
	if err := q.authorize(r.ARN); err != nil {
		return nil, err
	}
	certificates, err := pcaParseCertificates(body, "Certificate")
	if err != nil {
		return nil, acmFailure("InvalidParameterException", "%v", err)
	}
	if len(certificates) != 1 {
		return nil, acmFailure("InvalidParameterException", "Certificate must be exactly one PEM CERTIFICATE block.")
	}
	certificate := certificates[0]
	key, err := acmParseKey(keyData)
	if err != nil {
		return nil, err
	}
	var chain []*x509.Certificate
	if len(bytes.TrimSpace(chainData)) > 0 {
		if chain, err = pcaParseCertificates(chainData, "CertificateChain"); err != nil {
			return nil, acmFailure("InvalidParameterException", "%v", err)
		}
		if len(chain) > maxACMChainCertificates {
			return nil, acmFailure("InvalidParameterException", "The simulator accepts a CertificateChain of at most %d certificates.", maxACMChainCertificates)
		}
	}
	algorithm, supported := acmKeyAlgorithm(certificate.PublicKey)
	now := q.now()
	switch {
	case !supported:
		return nil, acmFailure("InvalidParameterException", "The certificate key must be RSA 1024, 2048, 3072 or 4096 bits, or ECDSA P-256, P-384 or P-521.")
	case !pcaSameKey(key.Public(), certificate.PublicKey):
		return nil, acmFailure("InvalidParameterException", "The private key does not match the public key of the certificate.")
	case now.Before(certificate.NotBefore) || now.After(certificate.NotAfter):
		return nil, acmFailure("InvalidParameterException", "The certificate must be valid at the time of import.")
	case acmSignatureFamily(certificate.SignatureAlgorithm) != "" && acmSignatureFamily(certificate.SignatureAlgorithm) != pcaFamily(key):
		return nil, acmFailure("InvalidParameterException", "The cryptographic algorithm of an imported certificate must match the algorithm of the signing CA: this %s certificate is signed with %s.", pcaFamily(key), certificate.SignatureAlgorithm)
	case slices.ContainsFunc(certificate.OCSPServer, func(url string) bool { return len(url) > 1000 }):
		return nil, acmFailure("InvalidParameterException", "The OCSP authority URL of the certificate must not exceed 1000 characters.")
	case len(certificate.Issuer.Names) == 0:
		return nil, acmFailure("InvalidParameterException", "The Issuer field of the certificate must not be empty.")
	case certificate.Subject.CommonName == "" && len(certificate.DNSNames) == 0:
		return nil, acmFailure("InvalidParameterException", "The simulator needs a subject common name or a DNS subject alternative name to name the certificate.")
	}
	child := certificate
	for i, issuer := range chain {
		if child.CheckSignatureFrom(issuer) != nil {
			return nil, acmFailure("InvalidParameterException", "Certificate %d of CertificateChain did not sign the certificate before it; order the chain from the issuer of the certificate to the root.", i+1)
		}
		child = issuer
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	acmDescribe(r.Document, certificate, algorithm)
	r.Document["Status"] = "ISSUED"
	r.Document["Type"] = "IMPORTED"
	r.Document["ImportedAt"] = now.Format(time.RFC3339Nano)
	delete(r.Document, "Options")
	r.Name = fmt.Sprint(r.Document["DomainName"])
	material := &acmMaterial{certificate: certificate.Raw, chain: acmChainPEM(chain...), pkcs8: pkcs8}
	err = q.commit(func(tx *sql.Tx) error {
		if err := insertNewResource(tx, q.resource(), &r, nil); err != nil {
			return err
		}
		return material.store(tx, r.ARN)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CertificateArn": r.ARN}, nil
}

// acmLoad returns an ISSUED certificate with its stored material.
func (q *request) acmLoad() (row, *acmMaterial, error) {
	r, _, err := q.lookup()
	if err != nil {
		return r, nil, err
	}
	if status := r.Document["Status"]; status != "ISSUED" && status != "REVOKED" {
		return r, nil, acmFailure("RequestInProgressException", "The certificate is not issued; the status of the request is %v.", acmStatus(r.Document, q.now()))
	}
	material := &acmMaterial{}
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT certificate, chain, pkcs8 FROM aws_acm_certificates WHERE arn=?", r.ARN).Scan(&material.certificate, &material.chain, &material.pkcs8)
	if errors.Is(err, sql.ErrNoRows) {
		// A certificate deleted after it was looked up is missing, not damaged.
		if _, gone := findARN(q.e.store.db, r.Service, r.ARN); errors.Is(gone, sql.ErrNoRows) {
			return r, nil, q.missingResource(r.Kind, r.ARN, fmt.Sprintf("The certificate %s does not exist.", r.ARN))
		}
		return r, nil, errors.New("an issued certificate has no stored certificate")
	}
	return r, material, err
}

func (q *request) acmGet() (map[string]any, error) {
	_, material, err := q.acmLoad()
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Certificate": acmPEM("CERTIFICATE", material.certificate)}
	if material.chain != "" {
		out["CertificateChain"] = material.chain
	}
	return out, nil
}

type acmPBKDF2 struct {
	Salt       []byte
	Iterations int
	KeyLength  int
	PRF        pkix.AlgorithmIdentifier
}

type acmPBES2 struct {
	KDF    pkix.AlgorithmIdentifier
	Scheme pkix.AlgorithmIdentifier
}

type acmEncryptedKey struct {
	Algorithm pkix.AlgorithmIdentifier
	Data      []byte
}

// acmEncryptKey encrypts a PKCS #8 private key as RFC 8018 PBES2 with
// PBKDF2-HMAC-SHA256 and AES-256-CBC, the "ENCRYPTED PRIVATE KEY" PEM that
// OpenSSL reads.
func acmEncryptKey(pkcs8, passphrase []byte) string {
	// The calls below cannot fail: the key length is 32 bytes, the iteration
	// count and key length are in range and every encoded structure is made
	// of byte strings, integers and object identifiers.
	salt, iv := make([]byte, 16), make([]byte, aes.BlockSize)
	rand.Read(salt)
	rand.Read(iv)
	secret, _ := pbkdf2.Key(sha256.New, string(passphrase), salt, acmExportIterations, 32)
	block, _ := aes.NewCipher(secret)
	padding := aes.BlockSize - len(pkcs8)%aes.BlockSize
	plain := append(append([]byte{}, pkcs8...), bytes.Repeat([]byte{byte(padding)}, padding)...)
	sealed := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(sealed, plain)
	kdf, _ := asn1.Marshal(acmPBKDF2{Salt: salt, Iterations: acmExportIterations, KeyLength: 32, PRF: pkix.AlgorithmIdentifier{Algorithm: oidHMACSHA256, Parameters: asn1.NullRawValue}})
	ivDER, _ := asn1.Marshal(iv)
	params, _ := asn1.Marshal(acmPBES2{
		KDF:    pkix.AlgorithmIdentifier{Algorithm: oidPBKDF2, Parameters: asn1.RawValue{FullBytes: kdf}},
		Scheme: pkix.AlgorithmIdentifier{Algorithm: oidAES256CBC, Parameters: asn1.RawValue{FullBytes: ivDER}},
	})
	der, _ := asn1.Marshal(acmEncryptedKey{Algorithm: pkix.AlgorithmIdentifier{Algorithm: oidPBES2, Parameters: asn1.RawValue{FullBytes: params}}, Data: sealed})
	return acmPEM("ENCRYPTED PRIVATE KEY", der)
}

func (q *request) acmExport() (map[string]any, error) {
	r, material, err := q.acmLoad()
	if err != nil {
		return nil, err
	}
	if r.Document["Type"] == "IMPORTED" {
		return nil, acmFailure("ValidationException", "An imported certificate is not exported: you already hold its private key.")
	}
	if r.Document["Type"] != "PRIVATE" && !acmExportable(r.Document) {
		return nil, acmFailure("ValidationException", "This public certificate was requested without Options.Export ENABLED, so its private key cannot be exported.")
	}
	if r.Document["Status"] == "REVOKED" {
		return nil, acmFailure("ValidationException", "The certificate was revoked; a revoked certificate cannot be exported for reuse.")
	}
	passphrase, _ := q.input["Passphrase"].([]byte)
	key := acmEncryptKey(material.pkcs8, passphrase)
	if r.Document["Exported"] != true {
		// The row is read again inside the transaction: a concurrent export,
		// tag change or deletion may have written it since it was loaded.
		// Only the first export records Exported; the others change nothing
		// and still return the certificate and its key.
		err := q.commit(func(tx *sql.Tx) error {
			current, err := q.acmReread(tx, r)
			if err != nil || current.Document["Exported"] == true {
				return err
			}
			current.Document["Exported"] = true
			return updateRow(tx, current)
		})
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"Certificate": acmPEM("CERTIFICATE", material.certificate), "CertificateChain": material.chain, "PrivateKey": key}, nil
}

// acmSummarize lists usage names, the form of CertificateSummary, where
// CertificateDetail lists objects, and the export choice of the request.
func acmSummarize(document map[string]any) {
	if option := lookupPath(document, "Options.Export"); option != nil {
		document["ExportOption"] = option
	}
	for _, member := range []string{"KeyUsages", "ExtendedKeyUsages"} {
		if items, ok := document[member].([]any); ok {
			names := make([]any, len(items))
			for i, item := range items {
				names[i] = item.(map[string]any)["Name"]
			}
			document[member] = names
		}
	}
}

// acmRenewalEligibility is ELIGIBLE for an exported private certificate that
// is ISSUED at now. The model: "only exported private certificates can be
// renewed with the RenewCertificate command".
func acmRenewalEligibility(document map[string]any, now time.Time) string {
	if document["Type"] == "PRIVATE" && document["Exported"] == true && acmStatus(document, now) == "ISSUED" {
		return "ELIGIBLE"
	}
	return "INELIGIBLE"
}

// acmFingerprint names one issued certificate of a row: a renewal or a
// revocation in between changes it.
func acmFingerprint(document map[string]any) string {
	return dataText(document["Serial"]) + "|" + dataText(document["Status"])
}

// acmReread reads the certificate again inside the write transaction.
func (q *request) acmReread(tx *sql.Tx, read row) (row, error) {
	current, err := findARN(tx, read.Service, read.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current.ID != read.ID {
		return current, q.missingResource(read.Kind, read.ARN, fmt.Sprintf("The certificate %s does not exist.", read.ARN))
	}
	return current, err
}

// acmCurrent re-reads the certificate inside the write transaction and
// refuses the write when it was deleted, renewed or revoked since it was read.
func (q *request) acmCurrent(tx *sql.Tx, read row, code string) (row, error) {
	current, err := q.acmReread(tx, read)
	if err != nil {
		return current, err
	}
	if acmFingerprint(current.Document) != acmFingerprint(read.Document) {
		return current, acmFailure(code, "The certificate changed while the request was processed; read it again and retry.")
	}
	return current, nil
}

// acmRenew issues a new certificate for an exported private certificate from
// the same local authority, with a new key pair of the same algorithm and the
// same names, and keeps the ARN. It runs at once: there is no pending renewal.
func (q *request) acmRenew() (map[string]any, error) {
	r, _, err := q.acmLoad()
	if err != nil {
		return nil, err
	}
	now := q.now()
	if acmRenewalEligibility(r.Document, now) != "ELIGIBLE" {
		return nil, acmFailure("ValidationException", "Only an exported private certificate in status ISSUED can be renewed; this certificate is %v, status %v, exported %v.", r.Document["Type"], acmStatus(r.Document, now), r.Document["Exported"] == true)
	}
	authority := dataText(r.Document["CertificateAuthorityArn"])
	sans, _ := r.Document["SubjectAlternativeNames"].([]any)
	renewed := row{Service: r.Service, Region: r.Region, Kind: r.Kind, ID: r.ID, ARN: r.ARN, Document: map[string]any{}}
	for key, value := range r.Document {
		renewed.Document[key] = value
	}
	material, err := q.acmSign(&renewed, authority, dataText(r.Document["KeyAlgorithm"]), dataText(r.Document["DomainName"]), sans)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := q.acmCurrent(tx, r, "RequestInProgressException")
		if err != nil {
			return err
		}
		if err := pcaUnchanged(tx, *material.authority, "InvalidArnException"); err != nil {
			return err
		}
		for _, key := range []string{"Serial", "Subject", "Issuer", "NotBefore", "NotAfter", "IssuedAt", "KeyUsages", "ExtendedKeyUsages", "SignatureAlgorithm", "KeyAlgorithm", "SubjectAlternativeNames", "DomainName"} {
			if value, ok := renewed.Document[key]; ok {
				current.Document[key] = value
			} else {
				delete(current.Document, key)
			}
		}
		if err := updateRow(tx, current); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_acm_certificates SET certificate=?, chain=?, pkcs8=? WHERE arn=?", material.certificate, material.chain, material.pkcs8, r.ARN))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// acmRevoke revokes an exported certificate. The simulator records the
// revocation in ACM only: no certificate revocation list or OCSP responder
// exists, and the local authority does not learn of it.
func (q *request) acmRevoke() (map[string]any, error) {
	reason := dataText(q.input["RevocationReason"])
	if !slices.Contains(acmRevocationReasons, reason) {
		return nil, acmFailure("ValidationException", "RevocationReason %s is not one of the reasons ACM lists: %s.", reason, strings.Join(acmRevocationReasons, ", "))
	}
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if r.Document["Status"] == "REVOKED" {
		return nil, acmFailure("ConflictException", "The certificate is already revoked; revocation is permanent.")
	}
	if r.Document["Exported"] != true {
		return nil, acmFailure("ConflictException", "Only a certificate that was exported can be revoked; delete it instead.")
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := q.acmCurrent(tx, r, "ConflictException")
		if err != nil {
			return err
		}
		current.Document["Status"] = "REVOKED"
		current.Document["RevokedAt"] = q.now().Format(time.RFC3339Nano)
		current.Document["RevocationReason"] = reason
		return updateRow(tx, current)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CertificateArn": r.ARN}, nil
}
