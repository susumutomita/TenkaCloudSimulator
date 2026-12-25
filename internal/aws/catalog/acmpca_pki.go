package catalog

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // RFC 5280 key identifiers, not a security boundary.
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AWS Private CA keeps a local PKI beside its catalog rows: one software key
// pair per certificate authority, the signing request built from it, the
// installed CA certificate and every certificate the authority issued. The
// private key is read only to sign; no operation returns it. Every table
// follows its authority row, so deleting the authority removes its key.
const pcaSchema = `
CREATE TABLE IF NOT EXISTS aws_pca_keys(
 ca_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0),
 csr BLOB NOT NULL CHECK(typeof(csr)='blob' AND length(csr)>0));
CREATE TABLE IF NOT EXISTS aws_pca_authority_certificates(
 ca_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 chain TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_pca_certificates(
 ca_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 serial TEXT NOT NULL,
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 self_signed INTEGER NOT NULL CHECK(self_signed IN (0,1)),
 issued_ms INTEGER NOT NULL, revoked_ms INTEGER, reason TEXT,
 CHECK((revoked_ms IS NULL) = (reason IS NULL)),
 PRIMARY KEY(ca_arn, serial));
CREATE TABLE IF NOT EXISTS aws_pca_issue_tokens(
 ca_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 token TEXT NOT NULL, fingerprint TEXT NOT NULL, serial TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(ca_arn, token));`

// Local budgets of the simulator, not AWS quotas.
const (
	maxPCACertificates      = 1000     // issued certificates kept per certificate authority
	maxPCACertificateBytes  = 32 << 20 // DER bytes of all issued certificates in one database
	maxPCAChainBytes        = 64 << 10 // PEM bytes of an imported certificate chain
	maxPCAChainCertificates = 5
	// pcaTokenLifetime is the documented IssueCertificate token window, in seconds.
	pcaTokenLifetime = 5 * 60
	// pcaBackdate is the documented default: Not Before is the issuance time minus 60 minutes.
	pcaBackdate = time.Hour
)

const (
	pcaEndEntityTemplate   = "arn:aws:acm-pca:::template/EndEntityCertificate/V1"
	pcaRootTemplate        = "arn:aws:acm-pca:::template/RootCACertificate/V1"
	pcaSubordinateTemplate = "arn:aws:acm-pca:::template/SubordinateCACertificate_PathLen0/V1"
)

type pcaSignature struct {
	family    string
	algorithm x509.SignatureAlgorithm
}

type pcaKeyAlgorithm struct {
	family   string
	generate func() (crypto.Signer, error)
}

func pcaRSAKey(bits int) func() (crypto.Signer, error) {
	return func() (crypto.Signer, error) { return rsa.GenerateKey(rand.Reader, bits) }
}

func pcaECKey(curve elliptic.Curve) func() (crypto.Signer, error) {
	return func() (crypto.Signer, error) { return ecdsa.GenerateKey(curve, rand.Reader) }
}

var (
	// pcaKeyAlgorithms lists the key algorithms generated with the Go standard library.
	pcaKeyAlgorithms = map[string]pcaKeyAlgorithm{
		"RSA_2048": {"RSA", pcaRSAKey(2048)}, "RSA_3072": {"RSA", pcaRSAKey(3072)}, "RSA_4096": {"RSA", pcaRSAKey(4096)},
		"EC_prime256v1": {"ECDSA", pcaECKey(elliptic.P256())}, "EC_secp384r1": {"ECDSA", pcaECKey(elliptic.P384())}, "EC_secp521r1": {"ECDSA", pcaECKey(elliptic.P521())},
	}
	pcaSignatures = map[string]pcaSignature{
		"SHA256WITHRSA": {"RSA", x509.SHA256WithRSA}, "SHA384WITHRSA": {"RSA", x509.SHA384WithRSA}, "SHA512WITHRSA": {"RSA", x509.SHA512WithRSA},
		"SHA256WITHECDSA": {"ECDSA", x509.ECDSAWithSHA256}, "SHA384WITHECDSA": {"ECDSA", x509.ECDSAWithSHA384}, "SHA512WITHECDSA": {"ECDSA", x509.ECDSAWithSHA512},
	}
	pcaTemplates = []string{pcaEndEntityTemplate, pcaRootTemplate, pcaSubordinateTemplate}

	pcaBasicConstraints = asn1.ObjectIdentifier{2, 5, 29, 19}
	pcaSubjectAltName   = asn1.ObjectIdentifier{2, 5, 29, 17}
	// pcaSubjectAttributes are the encoded ASN1Subject members, in the member
	// order of the official shape, which is the order of the documented CSR.
	pcaSubjectAttributes = []struct {
		member string
		oid    asn1.ObjectIdentifier
	}{
		{"Country", asn1.ObjectIdentifier{2, 5, 4, 6}},
		{"Organization", asn1.ObjectIdentifier{2, 5, 4, 10}},
		{"OrganizationalUnit", asn1.ObjectIdentifier{2, 5, 4, 11}},
		{"State", asn1.ObjectIdentifier{2, 5, 4, 8}},
		{"CommonName", asn1.ObjectIdentifier{2, 5, 4, 3}},
		{"SerialNumber", asn1.ObjectIdentifier{2, 5, 4, 5}},
		{"Locality", asn1.ObjectIdentifier{2, 5, 4, 7}},
	}
	// pcaAllowedCritical are the extensions the official import rules accept
	// when marked critical; any other critical extension is refused.
	pcaAllowedCritical = []asn1.ObjectIdentifier{
		{2, 5, 29, 35}, pcaBasicConstraints, {2, 5, 29, 32}, {2, 5, 29, 37}, {2, 5, 29, 54}, {2, 5, 29, 18}, {2, 5, 29, 15},
		{2, 5, 29, 30}, {2, 5, 29, 33}, pcaSubjectAltName, {2, 5, 29, 9}, {2, 5, 29, 14}, {1, 3, 6, 1, 5, 5, 7, 1, 11},
	}
)

func pcaFailure(code, format string, args ...any) error {
	return &fault{kind: "validation", code: code, message: fmt.Sprintf(format, args...)}
}

func pcaArgs(format string, args ...any) error {
	return pcaFailure("InvalidArgsException", format, args...)
}

func pcaState(format string, args ...any) error {
	return pcaFailure("InvalidStateException", format, args...)
}

// pcaCheckCreate refuses every configuration the local PKI would not honor.
// The subject is checked where it is encoded, in pcaNewAuthority.
func pcaCheckCreate(input map[string]any) error {
	// The official model does not mark the token for replay.
	if _, ok := input["IdempotencyToken"]; ok {
		return pcaArgs("IdempotencyToken is not supported by the simulator.")
	}
	if _, ok := input["KeyStorageSecurityStandard"]; ok {
		return pcaArgs("KeyStorageSecurityStandard is not supported: the simulator keeps certificate authority keys as software keys in its local database and claims no key storage standard.")
	}
	if mode, ok := input["UsageMode"]; ok && mode != "GENERAL_PURPOSE" {
		return pcaArgs("UsageMode %v is not supported by the simulator.", mode)
	}
	config, _ := input["CertificateAuthorityConfiguration"].(map[string]any)
	if _, ok := config["CsrExtensions"]; ok {
		return pcaArgs("CsrExtensions are not supported by the simulator.")
	}
	key, ok := pcaKeyAlgorithms[dataText(config["KeyAlgorithm"])]
	if !ok {
		return pcaArgs("KeyAlgorithm %v is not supported by the simulator; use RSA_2048, RSA_3072, RSA_4096, EC_prime256v1, EC_secp384r1 or EC_secp521r1.", config["KeyAlgorithm"])
	}
	signature, ok := pcaSignatures[dataText(config["SigningAlgorithm"])]
	if !ok {
		return pcaArgs("SigningAlgorithm %v is not supported by the simulator.", config["SigningAlgorithm"])
	}
	if signature.family != key.family {
		return pcaArgs("SigningAlgorithm %v does not match the %s key family of KeyAlgorithm %v.", config["SigningAlgorithm"], key.family, config["KeyAlgorithm"])
	}
	if revocation, ok := input["RevocationConfiguration"].(map[string]any); ok {
		return pcaCheckRevocation(revocation)
	}
	return nil
}

// pcaCheckRevocation accepts only explicitly disabled revocation publishing,
// because no CRL and no OCSP response is ever produced.
func pcaCheckRevocation(config map[string]any) error {
	for _, member := range []string{"CrlConfiguration", "OcspConfiguration"} {
		settings, ok := config[member].(map[string]any)
		if ok && (settings["Enabled"] != false || len(settings) != 1) {
			return pcaArgs("%s accepts only Enabled false: the simulator produces no CRL and no OCSP response.", member)
		}
	}
	return nil
}

func pcaCheckUpdate(input map[string]any) error {
	if status, ok := input["Status"]; ok && status != "ACTIVE" && status != "DISABLED" {
		return pcaArgs("Status can only be set to ACTIVE or DISABLED.")
	}
	if revocation, ok := input["RevocationConfiguration"].(map[string]any); ok {
		return pcaCheckRevocation(revocation)
	}
	return nil
}

func pcaCheckIssue(input map[string]any) error {
	for _, member := range []string{"ApiPassthrough", "ValidityNotBefore"} {
		if _, ok := input[member]; ok {
			return pcaArgs("%s is not supported by the simulator.", member)
		}
	}
	if template, ok := input["TemplateArn"].(string); ok && !slices.Contains(pcaTemplates, template) {
		return pcaArgs("TemplateArn %s is not supported by the simulator; use %s.", template, strings.Join(pcaTemplates, ", "))
	}
	if _, ok := pcaSignatures[dataText(input["SigningAlgorithm"])]; !ok {
		return pcaArgs("SigningAlgorithm %v is not supported by the simulator.", input["SigningAlgorithm"])
	}
	return nil
}

// pcaSubject encodes the supported subject members as a distinguished name.
// A member it cannot encode is refused rather than dropped.
func pcaSubject(subject map[string]any) ([]byte, error) {
	var name pkix.RDNSequence
	encoded := map[string]bool{}
	for _, attribute := range pcaSubjectAttributes {
		encoded[attribute.member] = true
		value, ok := subject[attribute.member].(string)
		if !ok {
			continue
		}
		if strings.TrimSpace(value) == "" {
			return nil, pcaArgs("Subject member %s must not be blank.", attribute.member)
		}
		name = append(name, pkix.RelativeDistinguishedNameSET{{Type: attribute.oid, Value: value}})
	}
	members := make([]string, 0, len(subject))
	for member := range subject {
		members = append(members, member)
	}
	sort.Strings(members)
	for _, member := range members {
		if !encoded[member] {
			return nil, pcaArgs("Subject member %s is not supported by the simulator; use Country, Organization, OrganizationalUnit, State, CommonName, SerialNumber or Locality.", member)
		}
	}
	if len(name) == 0 {
		return nil, pcaArgs("Subject needs at least one supported member: a certificate authority has a non-empty distinguished name.")
	}
	return asn1.Marshal(name)
}

// pcaKeyMaterial is what a new authority stores beside its catalog row.
type pcaKeyMaterial struct{ pkcs8, csr []byte }

// pcaNewAuthority encodes the subject of a configuration pcaCheckCreate
// accepted, generates its key pair and builds the signing request. The
// request is built once so repeated reads return the same bytes.
func pcaNewAuthority(document map[string]any) (*pcaKeyMaterial, error) {
	config, _ := document["CertificateAuthorityConfiguration"].(map[string]any)
	subject, _ := config["Subject"].(map[string]any)
	name, err := pcaSubject(subject)
	if err != nil {
		return nil, err
	}
	key, err := pcaKeyAlgorithms[dataText(config["KeyAlgorithm"])].generate()
	if err != nil {
		return nil, err
	}
	// The documented request carries a critical basic constraints extension with CA set.
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		RawSubject: name, SignatureAlgorithm: pcaSignatures[dataText(config["SigningAlgorithm"])].algorithm,
		ExtraExtensions: []pkix.Extension{{Id: pcaBasicConstraints, Critical: true, Value: []byte{0x30, 0x03, 0x01, 0x01, 0xff}}},
	}, key)
	if err != nil {
		return nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return &pcaKeyMaterial{pkcs8: pkcs8, csr: csr}, nil
}

func (m *pcaKeyMaterial) store(tx *sql.Tx, arn string) error {
	return exactlyOne(tx.Exec("INSERT INTO aws_pca_keys(ca_arn, pkcs8, csr) VALUES(?,?,?)", arn, m.pkcs8, m.csr))
}

// pcaStatus is the status a reader sees: an ACTIVE authority whose installed
// certificate has expired is EXPIRED.
func pcaStatus(document map[string]any, now time.Time) string {
	status := dataText(document["Status"])
	if status != "ACTIVE" {
		return status
	}
	if end, err := time.Parse(time.RFC3339Nano, dataText(document["NotAfter"])); err == nil && now.After(end) {
		return "EXPIRED"
	}
	return status
}

// pcaAuthority is the PKI state stored beside one authority row.
type pcaAuthority struct {
	key         crypto.Signer
	csr         []byte
	certificate *x509.Certificate
	chain       string
}

func (q *request) pcaLoad(arn string) (*pcaAuthority, error) {
	authority := &pcaAuthority{}
	var pkcs8 []byte
	err := q.e.store.db.QueryRowContext(q.ctx, "SELECT pkcs8, csr FROM aws_pca_keys WHERE ca_arn=?", arn).Scan(&pkcs8, &authority.csr)
	if err == nil {
		parsed, err := x509.ParsePKCS8PrivateKey(pkcs8)
		signer, ok := parsed.(crypto.Signer)
		if err != nil || !ok {
			return nil, errors.New("stored certificate authority key is unusable")
		}
		authority.key = signer
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var der []byte
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT certificate, chain FROM aws_pca_authority_certificates WHERE ca_arn=?", arn).Scan(&der, &authority.chain)
	if err == nil {
		if authority.certificate, err = x509.ParseCertificate(der); err != nil {
			return nil, errors.New("stored certificate authority certificate is corrupt")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return authority, nil
}

// signer refuses an authority stored before the simulator generated keys.
// Such a row stays readable, taggable and deletable.
func (a *pcaAuthority) signer() (crypto.Signer, error) {
	if a.key == nil {
		return nil, pcaState("This certificate authority was stored by a simulator version that generated no key pair, so it has no signing request and cannot sign. Delete it and create a new one.")
	}
	return a.key, nil
}

func pcaFamily(key crypto.Signer) string {
	if _, ok := key.(*rsa.PrivateKey); ok {
		return "RSA"
	}
	return "ECDSA"
}

func pcaSameKey(a, b crypto.PublicKey) bool {
	comparable, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && comparable.Equal(b)
}

func pcaPEM(kind string, der []byte) string {
	return strings.TrimRight(string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})), "\n")
}

// pcaBlocks returns the DER bodies of a PEM text made only of blocks of one
// type. Anything else in the text makes it unusable.
func pcaBlocks(data []byte, kind string) ([][]byte, bool) {
	var out [][]byte
	for rest := bytes.TrimSpace(data); len(rest) > 0; rest = bytes.TrimSpace(rest) {
		if !bytes.HasPrefix(rest, []byte("-----BEGIN ")) {
			return nil, false
		}
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil || block.Type != kind || len(block.Headers) != 0 {
			return nil, false
		}
		out = append(out, block.Bytes)
	}
	return out, len(out) > 0
}

// pcaKeyID is the RFC 5280 key identifier: SHA-1 of the subject public key bits.
func pcaKeyID(publicKeyInfo []byte) ([]byte, error) {
	var info struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if rest, err := asn1.Unmarshal(publicKeyInfo, &info); err != nil || len(rest) != 0 {
		return nil, errors.New("public key information is not valid DER")
	}
	sum := sha1.Sum(info.PublicKey.RightAlign())
	return sum[:], nil
}

// pcaUnchanged fails when the authority row read before authorization was
// changed, was removed or cannot be read again, so a decision made on its old
// state is never committed.
func pcaUnchanged(tx *sql.Tx, r row, code string) error {
	current, err := findARN(tx, r.Service, r.ARN)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || current.Seq != r.Seq || current.Generation != r.Generation {
		return pcaFailure(code, "The certificate authority changed while the request was running; read it again before retrying.")
	}
	return nil
}

func (q *request) pcaSigningRequest() (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	authority, err := q.pcaLoad(r.ARN)
	if err != nil {
		return nil, err
	}
	if _, err := authority.signer(); err != nil {
		return nil, err
	}
	return map[string]any{"Csr": pcaPEM("CERTIFICATE REQUEST", authority.csr)}, nil
}

func (q *request) pcaAuthorityCertificate() (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	authority, err := q.pcaLoad(r.ARN)
	if err != nil {
		return nil, err
	}
	if authority.certificate == nil {
		return nil, pcaState("The certificate authority has no installed certificate; import one with ImportCertificateAuthorityCertificate.")
	}
	out := map[string]any{"Certificate": pcaPEM("CERTIFICATE", authority.certificate.Raw)}
	if authority.chain != "" {
		out["CertificateChain"] = authority.chain
	}
	return out, nil
}

// pcaNotAfter resolves the requested validity against the issuance time.
func pcaNotAfter(validity map[string]any, issued time.Time) (time.Time, error) {
	value, _ := validity["Value"].(int64)
	var end time.Time
	switch kind := dataText(validity["Type"]); kind {
	case "DAYS", "MONTHS", "YEARS":
		// A larger count overflows the calendar arithmetic and could wrap
		// into a valid date; every such period ends after the year 9999.
		if value > 3_650_000 {
			return end, pcaArgs("Validity of %d %s ends after the year 9999.", value, strings.ToLower(kind))
		}
		switch kind {
		case "DAYS":
			end = issued.AddDate(0, 0, int(value))
		case "MONTHS":
			end = issued.AddDate(0, int(value), 0)
		default:
			end = issued.AddDate(int(value), 0, 0)
		}
		// 31 January plus one month has no calendar day; how AWS rounds it is not documented.
		if kind != "DAYS" && end.Day() != issued.Day() {
			return end, pcaArgs("Validity of %d %s from today ends on a day that does not exist in the target month; use DAYS, END_DATE or ABSOLUTE.", value, strings.ToLower(kind))
		}
	case "ABSOLUTE":
		end = time.Unix(value, 0).UTC()
	case "END_DATE":
		var err error
		if end, err = pcaEndDate(value); err != nil {
			return end, err
		}
	default:
		return end, pcaArgs("Validity type %s is not supported by the simulator.", kind)
	}
	// X.509 cannot encode a later time.
	if end.Year() > 9999 {
		return end, pcaArgs("The validity ends after the year 9999.")
	}
	if !end.After(issued) {
		return end, pcaArgs("The validity must end after the issuance time %s.", issued.Format(time.RFC3339))
	}
	return end, nil
}

// pcaEndDate reads YYMMDDHHMMSS (UTCTime, years 1950-2049) or YYYYMMDDHHMMSS
// (GeneralizedTime) from the number the official shape carries. A number
// drops the leading zeros of the year, so shorter values are padded.
func pcaEndDate(value int64) (time.Time, error) {
	digits := strconv.FormatInt(value, 10)
	width := 12
	if len(digits) > 12 {
		width = 14
	}
	if len(digits) > 14 {
		return time.Time{}, pcaArgs("Validity END_DATE %d is neither YYMMDDHHMMSS nor YYYYMMDDHHMMSS.", value)
	}
	digits = strings.Repeat("0", width-len(digits)) + digits
	part := func(from, to int) int {
		n, _ := strconv.Atoi(digits[from:to])
		return n
	}
	year := part(0, width-10)
	if width == 12 {
		if year >= 50 {
			year += 1900
		} else {
			year += 2000
		}
	}
	month, day, hour, minute, second := part(width-10, width-8), part(width-8, width-6), part(width-6, width-4), part(width-4, width-2), part(width-2, width)
	end := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
	if end.Year() != year || int(end.Month()) != month || end.Day() != day || end.Hour() != hour || end.Minute() != minute || end.Second() != second {
		return time.Time{}, pcaArgs("Validity END_DATE %d is not a calendar date and time.", value)
	}
	return end, nil
}

// pcaParseRequest reads one PEM PKCS#10 request and proves that its requester
// holds the private key before anything is signed for it.
func pcaParseRequest(data []byte) (*x509.CertificateRequest, error) {
	malformed := func(format string, args ...any) error {
		return pcaFailure("MalformedCSRException", format, args...)
	}
	blocks, ok := pcaBlocks(data, "CERTIFICATE REQUEST")
	if !ok || len(blocks) != 1 {
		return nil, malformed("Csr must be exactly one PEM CERTIFICATE REQUEST block.")
	}
	csr, err := x509.ParseCertificateRequest(blocks[0])
	if err != nil {
		return nil, malformed("Csr is not a PKCS#10 certificate request: %v", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, malformed("The signature of the Csr does not verify with its own public key.")
	}
	switch public := csr.PublicKey.(type) {
	case *rsa.PublicKey:
		if public.N.BitLen() < 2048 {
			return nil, pcaArgs("The simulator signs RSA public keys of at least 2048 bits.")
		}
	case *ecdsa.PublicKey:
		if public.Curve != elliptic.P256() && public.Curve != elliptic.P384() && public.Curve != elliptic.P521() {
			return nil, pcaArgs("The simulator signs elliptic curve public keys on P-256, P-384 or P-521 only.")
		}
	default:
		return nil, pcaArgs("The simulator signs RSA and NIST elliptic curve public keys only.")
	}
	// The parser already refuses a request that repeats an extension.
	named := len(csr.Subject.Names) > 0
	for _, extension := range csr.Extensions {
		named = named || extension.Id.Equal(pcaSubjectAltName)
	}
	if !named {
		return nil, malformed("Csr must provide a subject name or a subject alternative name.")
	}
	return csr, nil
}

// pcaSerial returns the 16 random bytes of a new serial number. One bit of
// the first byte is set, so the number never loses a leading octet and always
// reads as 32 hexadecimal digits. rand.Read never returns an error.
func pcaSerial() []byte {
	serial := make([]byte, 16)
	rand.Read(serial)
	serial[0] |= 0x40
	return serial
}

// pcaSign builds and signs the certificate one of the three supported
// templates defines. Only the subject, the public key and the subject
// alternative name come from the request; every other extension is the
// template's own.
func pcaSign(template string, csr *x509.CertificateRequest, issued, notAfter time.Time, algorithm x509.SignatureAlgorithm, authority *pcaAuthority) ([]byte, string, error) {
	serial := pcaSerial()
	keyID, err := pcaKeyID(csr.RawSubjectPublicKeyInfo)
	if err != nil {
		return nil, "", err
	}
	certificate := &x509.Certificate{
		SerialNumber: new(big.Int).SetBytes(serial), RawSubject: csr.RawSubject,
		NotBefore: issued.Add(-pcaBackdate), NotAfter: notAfter,
		SubjectKeyId: keyID, SignatureAlgorithm: algorithm,
	}
	for _, extension := range csr.Extensions {
		if extension.Id.Equal(pcaSubjectAltName) {
			certificate.ExtraExtensions = append(certificate.ExtraExtensions, extension)
		}
	}
	parent := authority.certificate
	switch template {
	case pcaRootTemplate:
		certificate.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign
		certificate.BasicConstraintsValid, certificate.IsCA, certificate.MaxPathLen = true, true, -1
		parent = certificate
	case pcaSubordinateTemplate:
		certificate.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign
		certificate.BasicConstraintsValid, certificate.IsCA, certificate.MaxPathLenZero = true, true, true
	default:
		certificate.KeyUsage = x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment
		certificate.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
		// The end-entity template carries a non-critical CA:FALSE.
		certificate.ExtraExtensions = append(certificate.ExtraExtensions, pkix.Extension{Id: pcaBasicConstraints, Value: []byte{0x30, 0x00}})
	}
	if parent != certificate {
		// Without a subject key identifier on the CA certificate, the
		// documented fallback is the SHA-1 hash of the issuer public key.
		if certificate.AuthorityKeyId = parent.SubjectKeyId; len(certificate.AuthorityKeyId) == 0 {
			if certificate.AuthorityKeyId, err = pcaKeyID(parent.RawSubjectPublicKeyInfo); err != nil {
				return nil, "", err
			}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, certificate, parent, csr.PublicKey, authority.key)
	return der, hex.EncodeToString(serial), err
}

// pcaReplay returns the serial an unexpired idempotency token already issued.
func pcaReplay(tx *sql.Tx, arn, token, fingerprinted string, now time.Time) (string, error) {
	var previous, serial string
	err := tx.QueryRow("SELECT fingerprint, serial FROM aws_pca_issue_tokens WHERE ca_arn=? AND token=? AND created>?", arn, token, now.Unix()-pcaTokenLifetime).Scan(&previous, &serial)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if previous != fingerprinted {
		return "", pcaArgs("IdempotencyToken was used within the last five minutes with different parameters.")
	}
	return serial, nil
}

func (q *request) pcaIssue() (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	authority, err := q.pcaLoad(r.ARN)
	if err != nil {
		return nil, err
	}
	key, err := authority.signer()
	if err != nil {
		return nil, err
	}
	now := q.now()
	issued := now.Truncate(time.Second)
	template := dataText(q.input["TemplateArn"])
	if template == "" {
		template = pcaEndEntityTemplate
	}
	status := pcaStatus(r.Document, now)
	if template == pcaRootTemplate {
		if r.Document["Type"] != "ROOT" {
			return nil, pcaArgs("RootCACertificate/V1 is supported only for a ROOT certificate authority signing its own request.")
		}
		if status != "PENDING_CERTIFICATE" || authority.certificate != nil {
			return nil, pcaState("The simulator issues a root CA certificate only while the certificate authority is PENDING_CERTIFICATE; it is %s.", status)
		}
	} else if status != "ACTIVE" || authority.certificate == nil {
		return nil, pcaState("The certificate authority must be ACTIVE to issue certificates; it is %s.", status)
	}
	signature := pcaSignatures[dataText(q.input["SigningAlgorithm"])]
	if signature.family != pcaFamily(key) {
		return nil, pcaArgs("SigningAlgorithm %v does not match the %s key of the certificate authority.", q.input["SigningAlgorithm"], pcaFamily(key))
	}
	validity, _ := q.input["Validity"].(map[string]any)
	notAfter, err := pcaNotAfter(validity, issued)
	if err != nil {
		return nil, err
	}
	if template != pcaRootTemplate && notAfter.After(authority.certificate.NotAfter) {
		return nil, pcaArgs("The validity ends after the certificate of the issuing certificate authority, which expires at %s.", authority.certificate.NotAfter.UTC().Format(time.RFC3339))
	}
	if template == pcaSubordinateTemplate && authority.certificate.MaxPathLen == 0 && authority.certificate.MaxPathLenZero {
		return nil, pcaArgs("The certificate of the issuing certificate authority has path length 0, so it cannot issue CA certificates.")
	}
	if template == pcaSubordinateTemplate && authority.chain != "" {
		// The authority and the new CA certificate both sit below chain[i].
		chain, err := pcaParseCertificates([]byte(authority.chain), "the stored chain")
		if err != nil {
			// IssueCertificate does not declare MalformedCertificateException
			// and takes no CertificateChain member: the message names the CA's
			// stored chain. A stored chain that cannot be read leaves the
			// authority unusable.
			return nil, pcaState("The certificate authority's stored certificate chain cannot be read, so it cannot issue a CA certificate: %v", err)
		}
		for i, issuer := range chain {
			if pcaPathLimited(issuer) && issuer.MaxPathLen < i+2 {
				return nil, pcaArgs("Certificate %d of the authority's CertificateChain has a path length constraint of %d, which leaves no room for a CA certificate issued by this authority.", i+1, issuer.MaxPathLen)
			}
		}
	}
	encoded, _ := q.input["Csr"].([]byte)
	csr, err := pcaParseRequest(encoded)
	if err != nil {
		return nil, err
	}
	if template != pcaEndEntityTemplate && len(csr.Subject.Names) == 0 {
		return nil, pcaFailure("MalformedCSRException", "A CA certificate needs a Csr with a subject name.")
	}
	if template == pcaRootTemplate && !pcaSameKey(key.Public(), csr.PublicKey) {
		return nil, pcaArgs("RootCACertificate/V1 signs only the certificate authority's own request, the one GetCertificateAuthorityCsr returns.")
	}
	token := dataText(q.input["IdempotencyToken"])
	fingerprinted := fingerprint(q.input, "IdempotencyToken")
	der, serial, err := pcaSign(template, csr, issued, notAfter, signature.algorithm, authority)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := pcaUnchanged(tx, r, "InvalidStateException"); err != nil {
			return err
		}
		// The token is read where the certificate is stored, so two requests
		// that carry the same token cannot both store one.
		if token != "" {
			replayed, err := pcaReplay(tx, r.ARN, token, fingerprinted, now)
			if err != nil {
				return err
			}
			if replayed != "" {
				serial = replayed
				return nil
			}
		}
		var count, total int64
		if err := tx.QueryRowContext(q.ctx, "SELECT count(CASE WHEN ca_arn=? THEN 1 END), coalesce(sum(length(certificate)),0) FROM aws_pca_certificates", r.ARN).Scan(&count, &total); err != nil {
			return err
		}
		if count >= maxPCACertificates {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("The simulator keeps at most %d issued certificates per certificate authority.", maxPCACertificates)}
		}
		if total+int64(len(der)) > maxPCACertificateBytes {
			return &fault{kind: "limit", code: "LimitExceededException", message: "The simulator budget for issued certificates is exhausted."}
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_pca_certificates(ca_arn, serial, certificate, self_signed, issued_ms) VALUES(?,?,?,?,?)", r.ARN, serial, der, template == pcaRootTemplate, now.UnixMilli())); err != nil {
			return err
		}
		if token == "" {
			return nil
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_pca_issue_tokens WHERE ca_arn=? AND created<=?", r.ARN, now.Unix()-pcaTokenLifetime); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_pca_issue_tokens(ca_arn, token, fingerprint, serial, created) VALUES(?,?,?,?,?)", r.ARN, token, fingerprinted, serial, now.Unix()))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"CertificateArn": r.ARN + "/certificate/" + serial}, nil
}

func (q *request) pcaCertificate() (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	missing := &fault{kind: "notfound", message: "This certificate authority issued no certificate with that ARN."}
	serial, ok := strings.CutPrefix(dataText(q.input["CertificateArn"]), r.ARN+"/certificate/")
	if !ok {
		return nil, missing
	}
	var der []byte
	var selfSigned bool
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT certificate, self_signed FROM aws_pca_certificates WHERE ca_arn=? AND serial=?", r.ARN, serial).Scan(&der, &selfSigned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Certificate": pcaPEM("CERTIFICATE", der)}
	if selfSigned {
		return out, nil
	}
	authority, err := q.pcaLoad(r.ARN)
	if err != nil {
		return nil, err
	}
	if authority.certificate == nil {
		return nil, errors.New("an issued certificate has no issuing certificate")
	}
	chain := pcaPEM("CERTIFICATE", authority.certificate.Raw)
	if authority.chain != "" {
		chain += "\n" + authority.chain
	}
	out["CertificateChain"] = chain
	return out, nil
}

func pcaMalformedCertificate(format string, args ...any) error {
	return pcaFailure("MalformedCertificateException", format, args...)
}

func pcaParseCertificates(data []byte, member string) ([]*x509.Certificate, error) {
	blocks, ok := pcaBlocks(data, "CERTIFICATE")
	if !ok {
		return nil, pcaMalformedCertificate("%s must be PEM CERTIFICATE blocks only.", member)
	}
	out := make([]*x509.Certificate, 0, len(blocks))
	for _, der := range blocks {
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, pcaMalformedCertificate("%s holds a block that is not an X.509 certificate: %v", member, err)
		}
		for _, extension := range certificate.Extensions {
			if extension.Critical && !slices.ContainsFunc(pcaAllowedCritical, extension.Id.Equal) {
				return nil, pcaMalformedCertificate("%s holds a certificate with critical extension %s, which an imported certificate or chain must not mark critical.", member, extension.Id)
			}
		}
		out = append(out, certificate)
	}
	return out, nil
}

func pcaSelfSigned(certificate *x509.Certificate) bool {
	return bytes.Equal(certificate.RawSubject, certificate.RawIssuer) && certificate.CheckSignatureFrom(certificate) == nil
}

// pcaPathLimited reports whether a certificate carries a path length
// constraint. A MaxPathLen of -1, or of 0 without MaxPathLenZero, is none.
func pcaPathLimited(c *x509.Certificate) bool {
	return c.BasicConstraintsValid && (c.MaxPathLen > 0 || c.MaxPathLen == 0 && c.MaxPathLenZero)
}

// x509ChainProblem says why a chain does not lead, in issuing order, from a
// certificate to a self-signed root and verify at the given time. It is ""
// when it does; member names the request member that holds the chain.
func x509ChainProblem(certificate *x509.Certificate, chain []*x509.Certificate, member string, now time.Time) string {
	child := certificate
	for i, issuer := range chain {
		if !bytes.Equal(child.RawIssuer, issuer.RawSubject) || child.CheckSignatureFrom(issuer) != nil {
			return fmt.Sprintf("Certificate %d of %s did not sign the certificate before it; order the chain from the issuer of the given certificate to the root.", i+1, member)
		}
		child = issuer
	}
	root := chain[len(chain)-1]
	if !pcaSelfSigned(root) {
		return fmt.Sprintf("The last certificate of %s must be a self-signed root.", member)
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	for _, issuer := range chain[:len(chain)-1] {
		intermediates.AddCert(issuer)
	}
	if _, err := certificate.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return fmt.Sprintf("The certificate does not verify against %s: %v", member, err)
	}
	return ""
}

// pcaVerifyChain requires the chain in issuing order, ending at a self-signed
// root, and a path that verifies at the current time.
func pcaVerifyChain(certificate *x509.Certificate, chain []*x509.Certificate, now time.Time) error {
	mismatch := func(format string, args ...any) error {
		return pcaFailure("CertificateMismatchException", format, args...)
	}
	for _, issuer := range chain {
		if issuer.Equal(certificate) {
			return pcaFailure("InvalidRequestException", "CertificateChain must not contain the certificate being imported.")
		}
	}
	if problem := x509ChainProblem(certificate, chain, "CertificateChain", now); problem != "" {
		return mismatch("%s", problem)
	}
	// The imported certificate is the leaf of that verification, so Go does not
	// count the authority itself below chain[0]. chain[i] has i certificates of
	// the chain plus the imported authority below it.
	for i, issuer := range chain {
		if pcaPathLimited(issuer) && issuer.MaxPathLen < i+1 {
			return mismatch("Certificate %d of CertificateChain has a path length constraint of %d, which leaves no room for the imported authority.", i+1, issuer.MaxPathLen)
		}
	}
	return nil
}

func (q *request) pcaImport() (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	authority, err := q.pcaLoad(r.ARN)
	if err != nil {
		return nil, err
	}
	key, err := authority.signer()
	if err != nil {
		return nil, err
	}
	now := q.now()
	if status := pcaStatus(r.Document, now); status != "PENDING_CERTIFICATE" || authority.certificate != nil {
		return nil, pcaState("The simulator installs a CA certificate only while the certificate authority is PENDING_CERTIFICATE; it is %s. Replacing an installed certificate is not supported.", status)
	}
	body, _ := q.input["Certificate"].([]byte)
	certificates, err := pcaParseCertificates(body, "Certificate")
	if err != nil {
		return nil, err
	}
	if len(certificates) != 1 {
		return nil, pcaMalformedCertificate("Certificate must be exactly one PEM CERTIFICATE block.")
	}
	certificate := certificates[0]
	var chain []*x509.Certificate
	if data, _ := q.input["CertificateChain"].([]byte); len(bytes.TrimSpace(data)) > 0 {
		if len(data) > maxPCAChainBytes {
			return nil, pcaFailure("InvalidRequestException", "The simulator accepts a CertificateChain of at most %d bytes.", maxPCAChainBytes)
		}
		if chain, err = pcaParseCertificates(data, "CertificateChain"); err != nil {
			return nil, err
		}
		if len(chain) > maxPCAChainCertificates {
			return nil, pcaFailure("InvalidRequestException", "The simulator accepts a CertificateChain of at most %d certificates.", maxPCAChainCertificates)
		}
	}
	critical := false
	for _, extension := range certificate.Extensions {
		critical = critical || extension.Id.Equal(pcaBasicConstraints) && extension.Critical
	}
	if !critical || !certificate.IsCA {
		return nil, pcaMalformedCertificate("A CA certificate needs a critical basic constraints extension with CA set to true.")
	}
	if certificate.KeyUsage != 0 && certificate.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, pcaMalformedCertificate("The key usage of the certificate does not allow signing certificates.")
	}
	if now.Before(certificate.NotBefore) || now.After(certificate.NotAfter) {
		return nil, pcaMalformedCertificate("The certificate is not valid at the current time.")
	}
	if !pcaSameKey(key.Public(), certificate.PublicKey) {
		return nil, pcaFailure("CertificateMismatchException", "The public key of the certificate is not the key of this certificate authority.")
	}
	selfSigned := pcaSelfSigned(certificate)
	if r.Document["Type"] == "ROOT" {
		if len(chain) != 0 {
			return nil, pcaFailure("InvalidRequestException", "A root CA certificate is imported without a CertificateChain.")
		}
		if !selfSigned {
			return nil, pcaFailure("InvalidRequestException", "Only a self-signed certificate can be imported as a root CA certificate.")
		}
	} else {
		if selfSigned {
			return nil, pcaFailure("InvalidRequestException", "A self-signed certificate cannot be imported as a subordinate CA certificate.")
		}
		if len(chain) == 0 {
			return nil, pcaFailure("InvalidRequestException", "A subordinate CA certificate needs the CertificateChain of its issuer.")
		}
		if err := pcaVerifyChain(certificate, chain, now); err != nil {
			return nil, err
		}
	}
	links := make([]string, len(chain))
	for i, issuer := range chain {
		links[i] = pcaPEM("CERTIFICATE", issuer.Raw)
	}
	r.Document["Status"] = "ACTIVE"
	r.Document["NotBefore"] = certificate.NotBefore.UTC().Format(time.RFC3339Nano)
	r.Document["NotAfter"] = certificate.NotAfter.UTC().Format(time.RFC3339Nano)
	r.Document["Serial"] = hex.EncodeToString(certificate.SerialNumber.Bytes())
	r.Document["LastStateChangeAt"] = now.Format(time.RFC3339Nano)
	err = q.commit(func(tx *sql.Tx) error {
		if err := pcaUnchanged(tx, r, "ConcurrentModificationException"); err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_pca_authority_certificates(ca_arn, certificate, chain) VALUES(?,?,?)", r.ARN, certificate.Raw, strings.Join(links, "\n"))); err != nil {
			return err
		}
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

// pcaRevoke marks a certificate this authority issued as revoked. Nothing is
// published: there is no CRL and no OCSP responder.
func (q *request) pcaRevoke() (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	now := q.now()
	if status := pcaStatus(r.Document, now); status != "ACTIVE" {
		return nil, pcaState("The simulator revokes certificates only for an ACTIVE certificate authority; it is %s.", status)
	}
	// A serial is hexadecimal digits, with or without colons; a stored serial is 32 digits.
	text := strings.ReplaceAll(dataText(q.input["CertificateSerial"]), ":", "")
	if text == "" || strings.Trim(text, "0123456789abcdefABCDEF") != "" {
		return nil, pcaFailure("InvalidRequestException", "CertificateSerial must be hexadecimal, with or without colons.")
	}
	serial := strings.ToLower(strings.TrimLeft(text, "0"))
	serial = strings.Repeat("0", max(0, 32-len(serial))) + serial
	var selfSigned bool
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT self_signed FROM aws_pca_certificates WHERE ca_arn=? AND serial=?", r.ARN, serial).Scan(&selfSigned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", message: "This certificate authority issued no certificate with that serial number."}
	}
	if err != nil {
		return nil, err
	}
	if selfSigned {
		return nil, pcaFailure("InvalidRequestException", "A self-signed root CA certificate cannot be revoked.")
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := pcaUnchanged(tx, r, "ConcurrentModificationException"); err != nil {
			return err
		}
		// The mark is written only where none exists, so a certificate is revoked once.
		result, err := tx.ExecContext(q.ctx, "UPDATE aws_pca_certificates SET revoked_ms=?, reason=? WHERE ca_arn=? AND serial=? AND revoked_ms IS NULL", now.UnixMilli(), q.input["RevocationReason"], r.ARN, serial)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return pcaFailure("RequestAlreadyProcessedException", "The certificate is already revoked.")
		}
		return nil
	})
	return map[string]any{}, err
}

// pcaUpdate disables an ACTIVE authority, re-activates a DISABLED one whose
// installed certificate is still valid, and stores a disabled revocation
// configuration.
func (q *request) pcaUpdate() (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	now := q.now()
	status := pcaStatus(r.Document, now)
	if status != "ACTIVE" && status != "DISABLED" {
		return nil, pcaState("A certificate authority can be updated only while it is ACTIVE or DISABLED; it is %s.", status)
	}
	changed := false
	if revocation, ok := q.input["RevocationConfiguration"]; ok {
		r.Document["RevocationConfiguration"] = stored(revocation)
		changed = true
	}
	if next, ok := q.input["Status"].(string); ok && next != status {
		if end, err := time.Parse(time.RFC3339Nano, dataText(r.Document["NotAfter"])); next == "ACTIVE" && (err != nil || now.After(end)) {
			return nil, pcaState("The certificate authority cannot be activated: its installed certificate has expired.")
		}
		r.Document["Status"] = next
		r.Document["LastStateChangeAt"] = now.Format(time.RFC3339Nano)
		changed = true
	}
	if !changed {
		return map[string]any{}, nil
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := pcaUnchanged(tx, r, "ConcurrentModificationException"); err != nil {
			return err
		}
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

// pcaUntag removes a tag by key, or only when its value matches a supplied one.
func (q *request) pcaUntag() (map[string]any, error) {
	r, err := q.tagged()
	if err != nil {
		return nil, err
	}
	tags, _ := q.input["Tags"].([]any)
	changed := false
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		key := dataText(tag["Key"])
		current, exists := r.Tags[key]
		if value, sent := tag["Value"].(string); exists && (!sent || value == current) {
			delete(r.Tags, key)
			changed = true
		}
	}
	if !changed {
		return map[string]any{}, nil
	}
	err = q.commit(func(tx *sql.Tx) error { return updateRow(tx, r) })
	return map[string]any{}, err
}
