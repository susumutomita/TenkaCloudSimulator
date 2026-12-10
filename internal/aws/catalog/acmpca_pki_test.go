package catalog

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math"
	"math/big"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	pcaDay = 24 * time.Hour
	pcaRSA = "SHA256WITHRSA"
	pcaEC  = "SHA256WITHECDSA"
)

// pcaLab drives the Private CA operations of one engine and keeps every
// response body it received.
type pcaLab struct {
	*harness
	bodies []string
}

func newPCALab(t *testing.T) *pcaLab {
	t.Helper()
	return &pcaLab{harness: newHarness(t, acmPCA)}
}

func (l *pcaLab) in(region, op string, input any) reply {
	l.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "ACMPrivateCA."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "acm-pca", region)
	out := l.do(req)
	l.bodies = append(l.bodies, out.raw)
	return out
}

func (l *pcaLab) call(op string, input any) reply {
	l.t.Helper()
	return l.in("us-east-1", op, input)
}

func (l *pcaLab) ok(op string, input any) map[string]any {
	l.t.Helper()
	out := l.call(op, input)
	expect(l.t, out, 200, "")
	return out.body
}

func (l *pcaLab) create(kind, keyAlgorithm, signingAlgorithm, commonName string) string {
	l.t.Helper()
	return str(l.ok("CreateCertificateAuthority", map[string]any{"CertificateAuthorityType": kind, "CertificateAuthorityConfiguration": map[string]any{
		"KeyAlgorithm": keyAlgorithm, "SigningAlgorithm": signingAlgorithm, "Subject": map[string]any{"CommonName": commonName, "Organization": "Simulator Lab", "Country": "JP"}}})["CertificateAuthorityArn"])
}

func (l *pcaLab) describe(arn string) map[string]any {
	l.t.Helper()
	return l.ok("DescribeCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn})["CertificateAuthority"].(map[string]any)
}

func (l *pcaLab) csr(arn string) string {
	l.t.Helper()
	return str(l.ok("GetCertificateAuthorityCsr", map[string]any{"CertificateAuthorityArn": arn})["Csr"])
}

func pcaIssueInput(arn, csr, signing, template string, validity map[string]any) map[string]any {
	input := map[string]any{"CertificateAuthorityArn": arn, "Csr": []byte(csr), "SigningAlgorithm": signing, "Validity": validity}
	if template != "" {
		input["TemplateArn"] = template
	}
	return input
}

func pcaDays(n int) map[string]any { return map[string]any{"Type": "DAYS", "Value": n} }

func (l *pcaLab) issue(arn, csr, signing, template string, days int) string {
	l.t.Helper()
	return str(l.ok("IssueCertificate", pcaIssueInput(arn, csr, signing, template, pcaDays(days)))["CertificateArn"])
}

// get returns the certificate, its PEM and the PEM chain GetCertificate reports.
func (l *pcaLab) get(authority, certificate string) (*x509.Certificate, string, string) {
	l.t.Helper()
	body := l.ok("GetCertificate", map[string]any{"CertificateAuthorityArn": authority, "CertificateArn": certificate})
	return pcaOne(l.t, str(body["Certificate"])), str(body["Certificate"]), str(body["CertificateChain"])
}

// root creates a ROOT authority, lets it sign its own request and installs the result.
func (l *pcaLab) root(keyAlgorithm, signingAlgorithm, commonName string) (string, *x509.Certificate, string) {
	l.t.Helper()
	arn := l.create("ROOT", keyAlgorithm, signingAlgorithm, commonName)
	issued := l.issue(arn, l.csr(arn), signingAlgorithm, pcaRootTemplate, 3650)
	certificate, text, chain := l.get(arn, issued)
	if chain != "" {
		l.t.Fatalf("a self-signed root has no chain, got %q", chain)
	}
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(text)})
	return arn, certificate, text
}

// subordinate creates a SUBORDINATE authority and installs a certificate signed by parent.
func (l *pcaLab) subordinate(parent, parentSigning, keyAlgorithm, signingAlgorithm, commonName string) (string, *x509.Certificate, string) {
	l.t.Helper()
	arn := l.create("SUBORDINATE", keyAlgorithm, signingAlgorithm, commonName)
	issued := l.issue(parent, l.csr(arn), parentSigning, pcaSubordinateTemplate, 1825)
	certificate, text, chain := l.get(parent, issued)
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(text), "CertificateChain": []byte(chain)})
	return arn, certificate, text
}

// snapshot renders every stored Private CA fact, so a refused request can be
// shown to have changed nothing.
func (l *pcaLab) snapshot() string {
	l.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT arn, document, tags, generation FROM aws_catalog_resources ORDER BY arn",
		"SELECT ca_arn, hex(pkcs8), hex(csr) FROM aws_pca_keys ORDER BY ca_arn",
		"SELECT ca_arn, hex(certificate), chain FROM aws_pca_authority_certificates ORDER BY ca_arn",
		"SELECT ca_arn, serial, hex(certificate), self_signed, issued_ms, ifnull(revoked_ms,''), ifnull(reason,'') FROM aws_pca_certificates ORDER BY ca_arn, serial",
		"SELECT ca_arn, token, fingerprint, serial, created FROM aws_pca_issue_tokens ORDER BY ca_arn, token",
	} {
		rows, err := l.db.Query(query)
		if err != nil {
			l.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			for i := range values {
				values[i] = new(string)
			}
			if err := rows.Scan(values...); err != nil {
				l.t.Fatal(err)
			}
			for _, value := range values {
				out.WriteString(*value.(*string) + "|")
			}
			out.WriteString("\n")
		}
		rows.Close()
		out.WriteString("--\n")
	}
	return out.String()
}

// refused requires the modeled error and an unchanged store.
func (l *pcaLab) refused(name, op string, input any, status int, code string) {
	l.t.Helper()
	before := l.snapshot()
	out := l.call(op, input)
	if out.status != status || out.code() != code {
		l.t.Fatalf("%s: want %d %s, got %d %s: %s", name, status, code, out.status, out.code(), out.raw)
	}
	if after := l.snapshot(); after != before {
		l.t.Fatalf("%s: a refused %s changed stored state\nbefore:\n%s\nafter:\n%s", name, op, before, after)
	}
}

func (l *pcaLab) count(query string, args ...any) int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow(query, args...).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

// key reads the stored private key of an authority, which only a test may do.
func (l *pcaLab) key(arn string) crypto.Signer {
	l.t.Helper()
	var pkcs8 []byte
	if err := l.db.QueryRow("SELECT pkcs8 FROM aws_pca_keys WHERE ca_arn=?", arn).Scan(&pkcs8); err != nil {
		l.t.Fatal(err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(pkcs8)
	if err != nil {
		l.t.Fatal(err)
	}
	return parsed.(crypto.Signer)
}

func pcaCertificates(t *testing.T, text string) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	for rest := []byte(text); len(bytes.TrimSpace(rest)) > 0; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil || block.Type != "CERTIFICATE" {
			t.Fatalf("not PEM certificates: %q", text)
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, certificate)
	}
	return out
}

func pcaOne(t *testing.T, text string) *x509.Certificate {
	t.Helper()
	certificates := pcaCertificates(t, text)
	if len(certificates) != 1 || strings.HasSuffix(text, "\n") {
		t.Fatalf("want exactly one PEM certificate without a trailing newline, got %q", text)
	}
	return certificates[0]
}

func pcaEncode(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

// pcaRequest builds a request for a fresh end-entity key.
func pcaRequest(t *testing.T, commonName string, dns ...string) (string, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pcaRequestFor(t, key, commonName, dns...), key
}

func pcaRequestFor(t *testing.T, key crypto.Signer, commonName string, dns ...string) string {
	t.Helper()
	template := &x509.CertificateRequest{DNSNames: dns}
	if commonName != "" {
		template.Subject = pkix.Name{CommonName: commonName}
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, template, key)
	if err != nil {
		t.Fatal(err)
	}
	return pcaEncode("CERTIFICATE REQUEST", der)
}

func pcaSHA1KeyID(t *testing.T, certificate *x509.Certificate) []byte {
	t.Helper()
	var info struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}
	if _, err := asn1.Unmarshal(certificate.RawSubjectPublicKeyInfo, &info); err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(info.PublicKey.RightAlign())
	return sum[:]
}

func pcaExtension(certificate *x509.Certificate, oid asn1.ObjectIdentifier) *pkix.Extension {
	for i := range certificate.Extensions {
		if certificate.Extensions[i].Id.Equal(oid) {
			return &certificate.Extensions[i]
		}
	}
	return nil
}

// verify checks the path leaf -> intermediates -> root at the simulator's time.
func (l *pcaLab) verify(leaf, root *x509.Certificate, intermediates ...*x509.Certificate) error {
	roots, between := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	for _, certificate := range intermediates {
		between.AddCert(certificate)
	}
	_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: between, CurrentTime: l.now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	return err
}

func TestPrivateCARootIssuesGetsAndRevokesACertificateThatVerifies(t *testing.T) {
	l := newPCALab(t)
	arn := l.create("ROOT", "EC_prime256v1", pcaEC, "Lab Root")
	pending := l.describe(arn)
	if pending["Status"] != "PENDING_CERTIFICATE" || pending["Type"] != "ROOT" || pending["UsageMode"] != "GENERAL_PURPOSE" {
		t.Fatalf("new authority %v", pending)
	}
	for _, member := range []string{"KeyStorageSecurityStandard", "NotBefore", "NotAfter", "Serial"} {
		if _, claimed := pending[member]; claimed {
			t.Fatalf("a pending authority with a local software key must not report %s: %v", member, pending)
		}
	}
	l.refused("no certificate yet", "GetCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn}, 400, "InvalidStateException")

	text := l.csr(arn)
	if again := l.csr(arn); again != text {
		t.Fatal("the signing request must be the same bytes on every read")
	}
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(rest) != 0 {
		t.Fatalf("Csr is not one PEM request: %q", text)
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		t.Fatalf("the request must parse and carry a valid signature of the authority key: %v", err)
	}
	if got := csr.Subject.String(); got != "CN=Lab Root,O=Simulator Lab,C=JP" {
		t.Fatalf("request subject %q", got)
	}
	var order []string
	for _, name := range csr.Subject.Names {
		order = append(order, name.Type.String())
	}
	if strings.Join(order, " ") != "2.5.4.6 2.5.4.10 2.5.4.3" {
		t.Fatalf("subject attributes must follow the official member order, got %v", order)
	}
	if !pcaSameKey(l.key(arn).Public(), csr.PublicKey) || csr.SignatureAlgorithm != x509.ECDSAWithSHA256 {
		t.Fatalf("the request must carry the stored authority key, signed with the configured algorithm: %v", csr.SignatureAlgorithm)
	}
	if len(csr.Extensions) != 1 || !csr.Extensions[0].Id.Equal(pcaBasicConstraints) || !csr.Extensions[0].Critical || !bytes.Equal(csr.Extensions[0].Value, []byte{0x30, 0x03, 0x01, 0x01, 0xff}) {
		t.Fatalf("request extensions %v", csr.Extensions)
	}

	rootARN := l.issue(arn, text, pcaEC, pcaRootTemplate, 3650)
	root, rootText, chain := l.get(arn, rootARN)
	if chain != "" {
		t.Fatalf("a self-signed root certificate has no chain, got %q", chain)
	}
	issued := l.now.Truncate(time.Second)
	if !root.NotBefore.Equal(issued.Add(-time.Hour)) || !root.NotAfter.Equal(issued.Add(3650*pcaDay)) {
		t.Fatalf("root validity %s - %s", root.NotBefore, root.NotAfter)
	}
	basic := pcaExtension(root, pcaBasicConstraints)
	if root.CheckSignatureFrom(root) != nil || !bytes.Equal(root.RawSubject, csr.RawSubject) || !bytes.Equal(root.RawIssuer, csr.RawSubject) ||
		!root.IsCA || root.MaxPathLen != -1 || basic == nil || !basic.Critical ||
		root.KeyUsage != x509.KeyUsageDigitalSignature|x509.KeyUsageCertSign|x509.KeyUsageCRLSign || len(root.ExtKeyUsage) != 0 ||
		len(root.AuthorityKeyId) != 0 || !bytes.Equal(root.SubjectKeyId, pcaSHA1KeyID(t, root)) || root.SignatureAlgorithm != x509.ECDSAWithSHA256 {
		t.Fatalf("root certificate does not match RootCACertificate/V1: %+v", root)
	}
	if !regexp.MustCompile("^"+regexp.QuoteMeta(arn)+"/certificate/[0-9a-f]{32}$").MatchString(rootARN) || !strings.HasSuffix(rootARN, "/"+hex.EncodeToString(root.SerialNumber.Bytes())) {
		t.Fatalf("certificate ARN %s does not name serial %x", rootARN, root.SerialNumber)
	}

	created := l.now
	l.now = l.now.Add(time.Hour)
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(rootText)})
	active := l.describe(arn)
	if active["Status"] != "ACTIVE" || active["Serial"] != hex.EncodeToString(root.SerialNumber.Bytes()) ||
		asText(active["NotBefore"]) != fmt.Sprint(root.NotBefore.Unix()) || asText(active["NotAfter"]) != fmt.Sprint(root.NotAfter.Unix()) ||
		asText(active["CreatedAt"]) != fmt.Sprint(created.Unix()) || asText(active["LastStateChangeAt"]) != fmt.Sprint(l.now.Unix()) {
		t.Fatalf("active authority %v", active)
	}
	issued = l.now.Truncate(time.Second)
	installed := l.ok("GetCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn})
	if installed["Certificate"] != rootText {
		t.Fatalf("installed certificate %v", installed)
	}
	if _, has := installed["CertificateChain"]; has {
		t.Fatalf("a root authority reports no chain: %v", installed)
	}

	request, leafKey := pcaRequest(t, "app.lab.example", "app.lab.example", "api.lab.example")
	leafARN := l.issue(arn, request, "SHA384WITHECDSA", "", 90)
	leaf, _, leafChain := l.get(arn, leafARN)
	if leafChain != rootText {
		t.Fatalf("the chain of a certificate issued by a root is the root certificate, got %q", leafChain)
	}
	if err := l.verify(leaf, root); err != nil {
		t.Fatalf("issued certificate does not verify against the CA certificate: %v", err)
	}
	if err := leaf.VerifyHostname("api.lab.example"); err != nil {
		t.Fatalf("subject alternative names must pass through from the request: %v", err)
	}
	basic = pcaExtension(leaf, pcaBasicConstraints)
	usage := pcaExtension(leaf, asn1.ObjectIdentifier{2, 5, 29, 15})
	if !pcaSameKey(leafKey.Public(), leaf.PublicKey) || leaf.Subject.CommonName != "app.lab.example" || leaf.IsCA ||
		basic == nil || basic.Critical || !bytes.Equal(basic.Value, []byte{0x30, 0x00}) ||
		leaf.KeyUsage != x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment || usage == nil || !usage.Critical ||
		len(leaf.ExtKeyUsage) != 2 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth || leaf.ExtKeyUsage[1] != x509.ExtKeyUsageClientAuth ||
		!bytes.Equal(leaf.AuthorityKeyId, root.SubjectKeyId) || !bytes.Equal(leaf.SubjectKeyId, pcaSHA1KeyID(t, leaf)) ||
		leaf.SignatureAlgorithm != x509.ECDSAWithSHA384 || !leaf.NotBefore.Equal(issued.Add(-time.Hour)) || !leaf.NotAfter.Equal(issued.Add(90*pcaDay)) {
		t.Fatalf("end-entity certificate does not match EndEntityCertificate/V1: %+v", leaf)
	}

	serial := hex.EncodeToString(leaf.SerialNumber.Bytes())
	var colons []string
	for i := 0; i < len(serial); i += 2 {
		colons = append(colons, strings.ToUpper(serial[i:i+2]))
	}
	for _, text := range []string{"not-hex", "+" + serial, "-" + serial, "0x" + serial, serial + " ", ":"} {
		l.refused("serial "+text+" that is not hexadecimal", "RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": text, "RevocationReason": "SUPERSEDED"}, 400, "InvalidRequestException")
	}
	l.refused("unknown serial", "RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": "0123456789abcdef", "RevocationReason": "SUPERSEDED"}, 400, "ResourceNotFoundException")
	l.refused("serial longer than any issued one", "RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": serial + "00", "RevocationReason": "SUPERSEDED"}, 400, "ResourceNotFoundException")
	l.refused("root certificate", "RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(root.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"}, 400, "InvalidRequestException")
	l.now = l.now.Add(time.Minute)
	l.ok("RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": strings.Join(colons, ":"), "RevocationReason": "KEY_COMPROMISE"})
	var revoked int64
	var reason string
	if err := l.db.QueryRow("SELECT revoked_ms, reason FROM aws_pca_certificates WHERE ca_arn=? AND serial=?", arn, serial).Scan(&revoked, &reason); err != nil || revoked != l.now.UnixMilli() || reason != "KEY_COMPROMISE" {
		t.Fatalf("revocation mark %d %q %v", revoked, reason, err)
	}
	l.refused("second revocation", "RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": serial, "RevocationReason": "SUPERSEDED"}, 400, "RequestAlreadyProcessedException")
	if again, _, _ := l.get(arn, leafARN); !again.Equal(leaf) {
		t.Fatal("a revoked certificate stays retrievable")
	}
	if n := l.count("SELECT count(*) FROM aws_pca_certificates WHERE revoked_ms IS NOT NULL"); n != 1 {
		t.Fatalf("exactly the revoked certificate carries a mark, got %d", n)
	}
}

func TestPrivateCASubordinateIsSignedByItsRootAndIssuesLeaves(t *testing.T) {
	l := newPCALab(t)
	rootARN, root, rootText := l.root("EC_secp384r1", "SHA384WITHECDSA", "Lab Root")
	subARN := l.create("SUBORDINATE", "RSA_2048", pcaRSA, "Lab Issuing CA")
	issued := l.issue(rootARN, l.csr(subARN), "SHA384WITHECDSA", pcaSubordinateTemplate, 1825)
	sub, subText, chain := l.get(rootARN, issued)
	if chain != rootText {
		t.Fatalf("the chain of a subordinate CA certificate is its root, got %q", chain)
	}
	basic := pcaExtension(sub, pcaBasicConstraints)
	if sub.CheckSignatureFrom(root) != nil || !sub.IsCA || sub.MaxPathLen != 0 || !sub.MaxPathLenZero || basic == nil || !basic.Critical ||
		sub.KeyUsage != x509.KeyUsageDigitalSignature|x509.KeyUsageCertSign|x509.KeyUsageCRLSign || len(sub.ExtKeyUsage) != 0 ||
		!bytes.Equal(sub.AuthorityKeyId, root.SubjectKeyId) || !bytes.Equal(sub.SubjectKeyId, pcaSHA1KeyID(t, sub)) ||
		!pcaSameKey(l.key(subARN).Public(), sub.PublicKey) || sub.Subject.CommonName != "Lab Issuing CA" {
		t.Fatalf("subordinate certificate does not match SubordinateCACertificate_PathLen0/V1: %+v", sub)
	}

	_, _, otherText := l.root("EC_prime256v1", pcaEC, "Other Root")
	l.refused("subordinate without a chain", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": subARN, "Certificate": []byte(subText)}, 400, "InvalidRequestException")
	l.refused("chain that contains the certificate", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": subARN, "Certificate": []byte(subText), "CertificateChain": []byte(subText + "\n" + rootText)}, 400, "InvalidRequestException")
	l.refused("chain of a root that did not sign it", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": subARN, "Certificate": []byte(subText), "CertificateChain": []byte(otherText)}, 400, "CertificateMismatchException")

	pendingRoot := l.create("ROOT", "EC_prime256v1", pcaEC, "Second Root")
	_, ownText, _ := l.get(pendingRoot, l.issue(pendingRoot, l.csr(pendingRoot), pcaEC, pcaRootTemplate, 365))
	_, signedByRoot, _ := l.get(rootARN, l.issue(rootARN, l.csr(pendingRoot), "SHA384WITHECDSA", pcaSubordinateTemplate, 365))
	l.refused("root authority given a chain", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": pendingRoot, "Certificate": []byte(ownText), "CertificateChain": []byte(rootText)}, 400, "InvalidRequestException")
	l.refused("root authority given a certificate another CA signed", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": pendingRoot, "Certificate": []byte(signedByRoot)}, 400, "InvalidRequestException")
	thirdRoot := l.create("ROOT", "EC_prime256v1", pcaEC, "Third Root")
	l.refused("certificate of another authority's key", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": thirdRoot, "Certificate": []byte(ownText)}, 400, "CertificateMismatchException")
	l.refused("root template on a subordinate authority", "IssueCertificate", pcaIssueInput(subARN, l.csr(subARN), pcaRSA, pcaRootTemplate, pcaDays(365)), 400, "InvalidArgsException")

	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": subARN, "Certificate": []byte(subText), "CertificateChain": []byte(rootText + "\n")})
	if active := l.describe(subARN); active["Status"] != "ACTIVE" || active["Serial"] != hex.EncodeToString(sub.SerialNumber.Bytes()) {
		t.Fatalf("subordinate authority %v", active)
	}
	installed := l.ok("GetCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": subARN})
	if installed["Certificate"] != subText || installed["CertificateChain"] != rootText {
		t.Fatalf("installed subordinate certificate and chain %v", installed)
	}
	l.refused("second import", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": subARN, "Certificate": []byte(subText), "CertificateChain": []byte(rootText)}, 400, "InvalidStateException")

	request, _ := pcaRequest(t, "svc.lab.example", "svc.lab.example")
	leaf, _, leafChain := l.get(subARN, l.issue(subARN, request, pcaRSA, pcaEndEntityTemplate, 30))
	if leafChain != subText+"\n"+rootText {
		t.Fatalf("the chain runs from the issuing CA to the root, got %q", leafChain)
	}
	if err := l.verify(leaf, root, sub); err != nil {
		t.Fatalf("leaf does not verify through the subordinate to the root: %v", err)
	}
	if l.verify(leaf, root) == nil {
		t.Fatal("the leaf must need the subordinate certificate to reach the root")
	}
	if leaf.CheckSignatureFrom(sub) != nil || !bytes.Equal(leaf.AuthorityKeyId, sub.SubjectKeyId) || leaf.SignatureAlgorithm != x509.SHA256WithRSA {
		t.Fatalf("leaf is not signed by the subordinate key: %+v", leaf)
	}
	l.refused("CA certificate from a path length 0 authority", "IssueCertificate", pcaIssueInput(subARN, l.csr(thirdRoot), pcaRSA, pcaSubordinateTemplate, pcaDays(30)), 400, "InvalidArgsException")
	l.refused("validity beyond the subordinate certificate", "IssueCertificate", pcaIssueInput(subARN, request, pcaRSA, "", pcaDays(1826)), 400, "InvalidArgsException")

	l.ok("RevokeCertificate", map[string]any{"CertificateAuthorityArn": rootARN, "CertificateSerial": l.describe(subARN)["Serial"], "RevocationReason": "CESSATION_OF_OPERATION"})
	if n := l.count("SELECT count(*) FROM aws_pca_certificates WHERE ca_arn=? AND serial=? AND reason='CESSATION_OF_OPERATION'", rootARN, hex.EncodeToString(sub.SerialNumber.Bytes())); n != 1 {
		t.Fatal("the root must hold the revocation mark of the subordinate certificate")
	}
	if l.describe(subARN)["Status"] != "ACTIVE" {
		t.Fatal("a local revocation mark changes no other authority")
	}
}

func pcaCreateInput(change func(input, config, subject map[string]any)) map[string]any {
	subject := map[string]any{"CommonName": "Lab Root"}
	config := map[string]any{"KeyAlgorithm": "EC_prime256v1", "SigningAlgorithm": pcaEC, "Subject": subject}
	input := map[string]any{"CertificateAuthorityType": "ROOT", "CertificateAuthorityConfiguration": config}
	change(input, config, subject)
	return input
}

func TestPrivateCARefusesConfigurationsItsLocalPKIWouldIgnore(t *testing.T) {
	l := newPCALab(t)
	cases := []struct {
		name   string
		change func(input, config, subject map[string]any)
	}{
		{"ML-DSA key", func(_, config, _ map[string]any) {
			config["KeyAlgorithm"], config["SigningAlgorithm"] = "ML_DSA_44", "ML_DSA_44"
		}},
		{"SM2 key", func(_, config, _ map[string]any) {
			config["KeyAlgorithm"], config["SigningAlgorithm"] = "SM2", "SM3WITHSM2"
		}},
		{"SM3 signature for an EC key", func(_, config, _ map[string]any) { config["SigningAlgorithm"] = "SM3WITHSM2" }},
		{"RSA signature for an EC key", func(_, config, _ map[string]any) { config["SigningAlgorithm"] = pcaRSA }},
		{"ECDSA signature for an RSA key", func(_, config, _ map[string]any) { config["KeyAlgorithm"] = "RSA_2048" }},
		{"subject member that is not encoded", func(_, _, subject map[string]any) { subject["Title"] = "Dr" }},
		{"custom subject attributes", func(_, _, subject map[string]any) {
			subject["CustomAttributes"] = []any{map[string]any{"ObjectIdentifier": "2.5.4.3", "Value": "x"}}
		}},
		{"empty subject", func(_, _, subject map[string]any) { delete(subject, "CommonName") }},
		{"blank subject member", func(_, _, subject map[string]any) { subject["Organization"] = "  " }},
		{"request extensions", func(_, config, _ map[string]any) {
			config["CsrExtensions"] = map[string]any{"KeyUsage": map[string]any{"KeyCertSign": true}}
		}},
		{"CRL publishing", func(input, _, _ map[string]any) {
			input["RevocationConfiguration"] = map[string]any{"CrlConfiguration": map[string]any{"Enabled": true}}
		}},
		{"OCSP responder", func(input, _, _ map[string]any) {
			input["RevocationConfiguration"] = map[string]any{"OcspConfiguration": map[string]any{"Enabled": true}}
		}},
		{"CRL settings beside a disabled CRL", func(input, _, _ map[string]any) {
			input["RevocationConfiguration"] = map[string]any{"CrlConfiguration": map[string]any{"Enabled": false, "ExpirationInDays": 7}}
		}},
		{"short-lived certificate mode", func(input, _, _ map[string]any) { input["UsageMode"] = "SHORT_LIVED_CERTIFICATE" }},
		{"key storage standard", func(input, _, _ map[string]any) { input["KeyStorageSecurityStandard"] = "FIPS_140_2_LEVEL_3_OR_HIGHER" }},
		{"idempotency token", func(input, _, _ map[string]any) { input["IdempotencyToken"] = "t" }},
	}
	for _, c := range cases {
		l.refused(c.name, "CreateCertificateAuthority", pcaCreateInput(c.change), 400, "InvalidArgsException")
	}
	// The official member patterns already keep Country and SerialNumber inside PrintableString.
	l.refused("serial number outside the official pattern", "CreateCertificateAuthority", pcaCreateInput(func(_, _, subject map[string]any) { subject["SerialNumber"] = "A_1" }), 400, "ValidationException")
	if n := l.count("SELECT (SELECT count(*) FROM aws_catalog_resources) + (SELECT count(*) FROM aws_pca_keys)"); n != 0 {
		t.Fatalf("refused creations stored %d rows", n)
	}

	arn := str(l.ok("CreateCertificateAuthority", pcaCreateInput(func(input, _, subject map[string]any) {
		input["UsageMode"] = "GENERAL_PURPOSE"
		input["RevocationConfiguration"] = map[string]any{"CrlConfiguration": map[string]any{"Enabled": false}, "OcspConfiguration": map[string]any{"Enabled": false}}
		subject["Country"], subject["Organization"], subject["OrganizationalUnit"], subject["State"], subject["SerialNumber"], subject["Locality"] = "JP", "Lab", "PKI", "Tokyo", "CA-01", "Chiyoda"
	}))["CertificateAuthorityArn"])
	revocation := l.describe(arn)["RevocationConfiguration"].(map[string]any)
	if revocation["CrlConfiguration"].(map[string]any)["Enabled"] != false || revocation["OcspConfiguration"].(map[string]any)["Enabled"] != false {
		t.Fatalf("a disabled revocation configuration is stored as given: %v", revocation)
	}
	block, _ := pem.Decode([]byte(l.csr(arn)))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	var subject []string
	for _, name := range csr.Subject.Names {
		subject = append(subject, name.Type.String()+"="+fmt.Sprint(name.Value))
	}
	if got := strings.Join(subject, ","); got != "2.5.4.6=JP,2.5.4.10=Lab,2.5.4.11=PKI,2.5.4.8=Tokyo,2.5.4.3=Lab Root,2.5.4.5=CA-01,2.5.4.7=Chiyoda" {
		t.Fatalf("every supported subject member is encoded in the official member order, got %s", got)
	}
}

func TestPrivateCAGeneratesEverySupportedKeyAlgorithm(t *testing.T) {
	l := newPCALab(t)
	cases := []struct {
		key, signing string
		algorithm    x509.SignatureAlgorithm
		size         int
	}{
		{"RSA_2048", "SHA256WITHRSA", x509.SHA256WithRSA, 2048},
		{"RSA_3072", "SHA384WITHRSA", x509.SHA384WithRSA, 3072},
		{"RSA_4096", "SHA512WITHRSA", x509.SHA512WithRSA, 4096},
		{"EC_prime256v1", "SHA256WITHECDSA", x509.ECDSAWithSHA256, 256},
		{"EC_secp384r1", "SHA384WITHECDSA", x509.ECDSAWithSHA384, 384},
		{"EC_secp521r1", "SHA512WITHECDSA", x509.ECDSAWithSHA512, 521},
	}
	for _, c := range cases {
		arn, root, _ := l.root(c.key, c.signing, "Root "+c.key)
		size := 0
		switch public := root.PublicKey.(type) {
		case *rsa.PublicKey:
			size = public.N.BitLen()
		case *ecdsa.PublicKey:
			size = public.Curve.Params().BitSize
		}
		if strings.HasPrefix(c.key, "RSA") != (root.PublicKeyAlgorithm == x509.RSA) || size != c.size || root.SignatureAlgorithm != c.algorithm || root.CheckSignatureFrom(root) != nil {
			t.Fatalf("%s produced a %v key of %d bits signed with %v", c.key, root.PublicKeyAlgorithm, size, root.SignatureAlgorithm)
		}
		if !pcaSameKey(l.key(arn).Public(), root.PublicKey) {
			t.Fatalf("%s: the installed certificate does not carry the stored key", c.key)
		}
	}
}

func TestPrivateCARefusesIssuanceItCannotHonorWithoutStoringAnything(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending Root")
	good, key := pcaRequest(t, "leaf.lab.example")
	block, _ := pem.Decode([]byte(good))
	tampered := bytes.Clone(block.Bytes)
	tampered[len(tampered)-1] ^= 0xff
	_, edwards, _ := ed25519.GenerateKey(rand.Reader)
	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	p224, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	with := func(change func(map[string]any)) map[string]any {
		input := pcaIssueInput(arn, good, pcaEC, "", pcaDays(30))
		change(input)
		return input
	}
	validity := func(kind string, value int64) map[string]any {
		return with(func(input map[string]any) { input["Validity"] = map[string]any{"Type": kind, "Value": value} })
	}
	cases := []struct {
		name, code string
		input      map[string]any
	}{
		{"request whose signature does not verify", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte(pcaEncode("CERTIFICATE REQUEST", tampered)) })},
		{"request that is not PEM", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte("hello") })},
		{"request in DER without PEM armor", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = block.Bytes })},
		{"two requests", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte(good + good) })},
		{"text after the request", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte(good + "trailing") })},
		{"text before the request", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte("Certificate Request:\n" + good) })},
		{"request with PEM headers", "MalformedCSRException", with(func(input map[string]any) {
			input["Csr"] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Headers: map[string]string{"Comment": "x"}, Bytes: block.Bytes})
		})},
		{"PEM block of another type", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte(pcaEncode("CERTIFICATE", block.Bytes)) })},
		{"PEM block that holds no request", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte(pcaEncode("CERTIFICATE REQUEST", []byte{1, 2, 3})) })},
		{"request without a subject or names", "MalformedCSRException", with(func(input map[string]any) { input["Csr"] = []byte(pcaRequestFor(t, key, "")) })},
		{"CA certificate for a request without a subject", "MalformedCSRException", with(func(input map[string]any) {
			input["Csr"], input["TemplateArn"] = []byte(pcaRequestFor(t, key, "", "ca.lab.example")), pcaSubordinateTemplate
		})},
		{"Ed25519 request", "InvalidArgsException", with(func(input map[string]any) { input["Csr"] = []byte(pcaRequestFor(t, edwards, "ed.lab.example")) })},
		{"RSA 1024 request", "InvalidArgsException", with(func(input map[string]any) { input["Csr"] = []byte(pcaRequestFor(t, weak, "weak.lab.example")) })},
		{"P-224 request", "InvalidArgsException", with(func(input map[string]any) { input["Csr"] = []byte(pcaRequestFor(t, p224, "p224.lab.example")) })},
		{"template outside the supported three", "InvalidArgsException", with(func(input map[string]any) {
			input["TemplateArn"] = "arn:aws:acm-pca:::template/CodeSigningCertificate/V1"
		})},
		{"API passthrough", "InvalidArgsException", with(func(input map[string]any) {
			input["ApiPassthrough"] = map[string]any{"Subject": map[string]any{"CommonName": "other"}}
		})},
		{"custom Not Before", "InvalidArgsException", with(func(input map[string]any) {
			input["ValidityNotBefore"] = map[string]any{"Type": "ABSOLUTE", "Value": l.now.Unix()}
		})},
		{"RSA signature from an EC authority", "InvalidArgsException", with(func(input map[string]any) { input["SigningAlgorithm"] = pcaRSA })},
		{"SM3 signature", "InvalidArgsException", with(func(input map[string]any) { input["SigningAlgorithm"] = "SM3WITHSM2" })},
		{"ML-DSA signature", "InvalidArgsException", with(func(input map[string]any) { input["SigningAlgorithm"] = "ML_DSA_65" })},
		{"validity beyond the CA certificate", "InvalidArgsException", validity("DAYS", 3651)},
		{"validity that already ended", "InvalidArgsException", validity("ABSOLUTE", l.now.Unix())},
		{"authority without a certificate", "InvalidStateException", with(func(input map[string]any) { input["CertificateAuthorityArn"] = pending })},
		{"second root certificate from an active root", "InvalidStateException", with(func(input map[string]any) {
			input["Csr"], input["TemplateArn"] = []byte(l.csr(arn)), pcaRootTemplate
		})},
		{"root certificate for a request of another key", "InvalidArgsException", with(func(input map[string]any) {
			input["CertificateAuthorityArn"], input["TemplateArn"] = pending, pcaRootTemplate
		})},
	}
	for _, c := range cases {
		l.refused(c.name, "IssueCertificate", c.input, 400, c.code)
	}
	if n := l.count("SELECT count(*) FROM aws_pca_certificates"); n != 1 {
		t.Fatalf("only the root certificate may exist after refused issuance, got %d", n)
	}

	names, _ := pcaRequest(t, "", "only-names.lab.example")
	nameless, _, _ := l.get(arn, l.issue(arn, names, pcaEC, "", 30))
	if len(nameless.Subject.Names) != 0 || len(nameless.DNSNames) != 1 || nameless.DNSNames[0] != "only-names.lab.example" {
		t.Fatalf("a request with only alternative names keeps them and an empty subject: %+v", nameless)
	}
}

func TestPrivateCAResolvesEachValidityTypeAgainstTheIssuanceTime(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	request, _ := pcaRequest(t, "leaf.lab.example")
	issue := func(kind string, value int64) map[string]any {
		return pcaIssueInput(arn, request, pcaEC, "", map[string]any{"Type": kind, "Value": value})
	}
	cases := []struct {
		kind  string
		value int64
		end   time.Time
	}{
		{"DAYS", 30, time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)},
		{"MONTHS", 6, time.Date(2027, 5, 6, 12, 0, 0, 0, time.UTC)},
		{"YEARS", 2, time.Date(2028, 11, 6, 12, 0, 0, 0, time.UTC)},
		{"ABSOLUTE", time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)},
		{"END_DATE", 271231235959, time.Date(2027, 12, 31, 23, 59, 59, 0, time.UTC)},
		{"END_DATE", 20300102030405, time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)},
	}
	for _, c := range cases {
		certificate, _, _ := l.get(arn, str(l.ok("IssueCertificate", issue(c.kind, c.value))["CertificateArn"]))
		if !certificate.NotAfter.Equal(c.end) || !certificate.NotBefore.Equal(l.now.Add(-time.Hour)) {
			t.Fatalf("%s %d: validity %s - %s, want an end of %s", c.kind, c.value, certificate.NotBefore, certificate.NotAfter, c.end)
		}
	}
	// A validity type a later official model might add is refused, never guessed.
	if _, err := pcaNotAfter(map[string]any{"Type": "WEEKS", "Value": int64(1)}, l.now); err == nil || !strings.Contains(err.Error(), "Validity type WEEKS is not supported") {
		t.Fatalf("an unknown validity type must be refused, got %v", err)
	}
	// A pending root signing its own request has no issuer certificate to
	// bound the validity, so only the validity rules can refuse these.
	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending Root")
	own := l.csr(pending)
	for _, c := range []struct {
		name  string
		kind  string
		value int64
	}{
		{"end date that is no calendar date", "END_DATE", 20271341000000},
		{"end date with too many digits", "END_DATE", 202712310000000},
		{"two-digit year 50, which is 1950", "END_DATE", 501231235959},
		{"end date with a dropped leading zero, which is 2005", "END_DATE", 51231235959},
		{"absolute time that already passed", "ABSOLUTE", l.now.Unix()},
		{"absolute time in the year 10000", "ABSOLUTE", 253402300800},
		{"largest absolute time", "ABSOLUTE", math.MaxInt64},
		{"days that end in the year 12020", "DAYS", 3650000},
		{"months that end in the year 12026", "MONTHS", 120000},
		{"years that end in the year 11026", "YEARS", 9000},
		{"days that overflow the calendar and wrap to tomorrow", "DAYS", 1<<57 + 1},
		{"largest number of years", "YEARS", math.MaxInt64},
	} {
		l.refused(c.name, "IssueCertificate", pcaIssueInput(pending, own, pcaEC, pcaRootTemplate, map[string]any{"Type": c.kind, "Value": c.value}), 400, "InvalidArgsException")
	}
	last, _, _ := l.get(pending, str(l.ok("IssueCertificate", pcaIssueInput(pending, own, pcaEC, pcaRootTemplate, map[string]any{"Type": "END_DATE", "Value": int64(99991231235959)}))["CertificateArn"]))
	if !last.NotAfter.Equal(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)) {
		t.Fatalf("the last second X.509 can encode is accepted, got %s", last.NotAfter)
	}
	utc, _, _ := l.get(pending, str(l.ok("IssueCertificate", pcaIssueInput(pending, own, pcaEC, pcaRootTemplate, map[string]any{"Type": "END_DATE", "Value": int64(491231235959)}))["CertificateArn"]))
	if !utc.NotAfter.Equal(time.Date(2049, 12, 31, 23, 59, 59, 0, time.UTC)) {
		t.Fatalf("two-digit year 49 is 2049, got %s", utc.NotAfter)
	}

	l.now = time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
	l.refused("31 January plus one month", "IssueCertificate", issue("MONTHS", 1), 400, "InvalidArgsException")
	l.now = time.Date(2028, 2, 29, 12, 0, 0, 0, time.UTC)
	l.refused("29 February plus one year", "IssueCertificate", issue("YEARS", 1), 400, "InvalidArgsException")
	leap, _, _ := l.get(arn, str(l.ok("IssueCertificate", issue("YEARS", 4))["CertificateArn"]))
	if !leap.NotAfter.Equal(time.Date(2032, 2, 29, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("29 February plus four years exists, got %s", leap.NotAfter)
	}
}

func TestPrivateCAIdempotencyTokenReturnsTheSameCertificateForFiveMinutes(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	request, _ := pcaRequest(t, "leaf.lab.example")
	tokened := func(token string, days int) map[string]any {
		input := pcaIssueInput(arn, request, pcaEC, "", pcaDays(days))
		input["IdempotencyToken"] = token
		return input
	}
	first := str(l.ok("IssueCertificate", tokened("retry-1", 30))["CertificateArn"])
	l.now = l.now.Add(4 * time.Minute)
	stored := l.snapshot()
	if again := str(l.ok("IssueCertificate", tokened("retry-1", 30))["CertificateArn"]); again != first {
		t.Fatalf("the same token and input must return %s, got %s", first, again)
	}
	if l.snapshot() != stored {
		t.Fatal("a replayed token must not issue or store anything")
	}
	l.refused("token reused with other input", "IssueCertificate", tokened("retry-1", 31), 400, "InvalidArgsException")
	other := str(l.ok("IssueCertificate", tokened("retry-2", 30))["CertificateArn"])
	plain := l.issue(arn, request, pcaEC, "", 30)
	if again := l.issue(arn, request, pcaEC, "", 30); other == first || plain == first || plain == other || again == plain {
		t.Fatalf("another token and no token each issue a new certificate: %s %s %s %s", first, other, plain, again)
	}
	l.now = l.now.Add(time.Minute + time.Second)
	expired := str(l.ok("IssueCertificate", tokened("retry-1", 30))["CertificateArn"])
	if expired == first {
		t.Fatal("a token older than five minutes issues a new certificate")
	}
	if n := l.count("SELECT count(*) FROM aws_pca_issue_tokens WHERE ca_arn=?", arn); n != 2 {
		t.Fatalf("the expired token row is replaced and the newer one kept, got %d rows", n)
	}
	if n := l.count("SELECT count(*) FROM aws_pca_certificates WHERE ca_arn=?", arn); n != 6 {
		t.Fatalf("root, two tokened, two plain and one re-issued certificate, got %d", n)
	}

	// Two requests that carry one token at the same time store one certificate.
	allow := l.engine.cfg.Authorize
	var inner string
	l.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "acm-pca:IssueCertificate" {
			l.engine.cfg.Authorize = allow
			inner = str(l.ok("IssueCertificate", tokened("racing", 30))["CertificateArn"])
		}
		return allow(ctx, principal, action, resource)
	}
	outer := str(l.ok("IssueCertificate", tokened("racing", 30))["CertificateArn"])
	if inner == "" || outer != inner {
		t.Fatalf("both requests must return the one stored certificate, got %q and %q", inner, outer)
	}
	if n := l.count("SELECT count(*) FROM aws_pca_certificates WHERE ca_arn=?", arn); n != 7 {
		t.Fatalf("the racing token stored %d certificates instead of one", n-6)
	}

	// A token never revives a request the authority can no longer serve.
	l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Status": "DISABLED"})
	l.refused("replay on a disabled authority", "IssueCertificate", tokened("racing", 30), 400, "InvalidStateException")
}

func TestPrivateCAKeysAndCertificatesStayInTheirRegion(t *testing.T) {
	l := newPCALab(t)
	arn, root, rootText := l.root("EC_prime256v1", pcaEC, "Lab Root")
	request, _ := pcaRequest(t, "leaf.lab.example")
	leafARN := l.issue(arn, request, pcaEC, "", 30)
	leaf, _, _ := l.get(arn, leafARN)
	before := l.snapshot()
	for op, input := range map[string]map[string]any{
		"DescribeCertificateAuthority":          {"CertificateAuthorityArn": arn},
		"GetCertificateAuthorityCsr":            {"CertificateAuthorityArn": arn},
		"GetCertificateAuthorityCertificate":    {"CertificateAuthorityArn": arn},
		"IssueCertificate":                      pcaIssueInput(arn, request, pcaEC, "", pcaDays(30)),
		"GetCertificate":                        {"CertificateAuthorityArn": arn, "CertificateArn": leafARN},
		"RevokeCertificate":                     {"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"},
		"ImportCertificateAuthorityCertificate": {"CertificateAuthorityArn": arn, "Certificate": []byte(rootText)},
		"UpdateCertificateAuthority":            {"CertificateAuthorityArn": arn, "Status": "DISABLED"},
		"TagCertificateAuthority":               {"CertificateAuthorityArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}},
		"UntagCertificateAuthority":             {"CertificateAuthorityArn": arn, "Tags": []any{map[string]any{"Key": "k"}}},
		"ListTags":                              {"CertificateAuthorityArn": arn},
		"DeleteCertificateAuthority":            {"CertificateAuthorityArn": arn},
	} {
		expect(t, l.in("ap-northeast-1", op, input), 400, "ResourceNotFoundException")
	}
	if l.snapshot() != before {
		t.Fatal("a request in another Region changed the authority")
	}
	if listed := l.in("ap-northeast-1", "ListCertificateAuthorities", map[string]any{}).body["CertificateAuthorities"].([]any); len(listed) != 0 {
		t.Fatalf("another Region lists %v", listed)
	}
	created := l.in("ap-northeast-1", "CreateCertificateAuthority", pcaCreateInput(func(_, _, _ map[string]any) {}))
	expect(t, created, 200, "")
	tokyo := str(created.body["CertificateAuthorityArn"])
	if !strings.HasPrefix(tokyo, "arn:aws:acm-pca:ap-northeast-1:000000000000:certificate-authority/") {
		t.Fatalf("Tokyo authority ARN %s", tokyo)
	}
	csr := l.in("ap-northeast-1", "GetCertificateAuthorityCsr", map[string]any{"CertificateAuthorityArn": tokyo})
	expect(t, csr, 200, "")
	if pcaSameKey(l.key(tokyo).Public(), root.PublicKey) {
		t.Fatal("each Region's authority has its own key")
	}
	l.refused("Tokyo authority from us-east-1", "GetCertificateAuthorityCsr", map[string]any{"CertificateAuthorityArn": tokyo}, 400, "ResourceNotFoundException")
	l.refused("certificate named under another authority", "GetCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateArn": tokyo + "/certificate/" + hex.EncodeToString(leaf.SerialNumber.Bytes())}, 400, "ResourceNotFoundException")
	l.refused("certificate serial that was never issued", "GetCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateArn": arn + "/certificate/" + strings.Repeat("0", 32)}, 400, "ResourceNotFoundException")
}

func (l *pcaLab) restart() {
	l.t.Helper()
	engine, err := New(l.db, l.engine.cfg, []*Service{acmPCA})
	if err != nil {
		l.t.Fatal(err)
	}
	l.engine = engine
}

func TestPrivateCAKeysCertificatesAndRevocationsSurviveARestart(t *testing.T) {
	l := newPCALab(t)
	arn, root, rootText := l.root("EC_prime256v1", pcaEC, "Lab Root")
	csr := l.csr(arn)
	request, _ := pcaRequest(t, "leaf.lab.example")
	leafARN := l.issue(arn, request, pcaEC, "", 30)
	leaf, leafText, _ := l.get(arn, leafARN)
	serial := hex.EncodeToString(leaf.SerialNumber.Bytes())
	l.ok("RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": serial, "RevocationReason": "SUPERSEDED"})
	before := l.snapshot()

	l.restart()
	if l.snapshot() != before {
		t.Fatal("reopening the database changed Private CA state")
	}
	if l.describe(arn)["Status"] != "ACTIVE" || l.csr(arn) != csr {
		t.Fatal("the authority, its status and its signing request must survive a restart")
	}
	if _, text, chain := l.get(arn, leafARN); text != leafText || chain != rootText {
		t.Fatal("an issued certificate and its chain must survive a restart")
	}
	l.refused("revocation mark after a restart", "RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": serial, "RevocationReason": "SUPERSEDED"}, 400, "RequestAlreadyProcessedException")
	later, _, _ := l.get(arn, l.issue(arn, request, pcaEC, "", 30))
	if err := l.verify(later, root); err != nil {
		t.Fatalf("a certificate issued after the restart must be signed by the same stored key: %v", err)
	}
}

func TestPrivateCALegacyAuthorityWithoutAKeyStaysReadableAndDeletable(t *testing.T) {
	l := newPCALab(t)
	arn := str(l.ok("CreateCertificateAuthority", map[string]any{"CertificateAuthorityType": "ROOT", "Tags": []any{map[string]any{"Key": "team", "Value": "a"}},
		"CertificateAuthorityConfiguration": map[string]any{"KeyAlgorithm": "EC_prime256v1", "SigningAlgorithm": pcaEC, "Subject": map[string]any{"CommonName": "Legacy Root"}}})["CertificateAuthorityArn"])
	anyCertificate, _, anyText := newPCALab(t).root("EC_prime256v1", pcaEC, "Unrelated Root")
	_ = anyCertificate

	// Leave what the previous simulator version stored: a metadata row with
	// its key storage label, and no Private CA tables.
	var document string
	if err := l.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", arn).Scan(&document); err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(document), &stored); err != nil {
		t.Fatal(err)
	}
	stored["KeyStorageSecurityStandard"] = "FIPS_140_2_LEVEL_3_OR_HIGHER"
	rewritten, _ := json.Marshal(stored)
	if _, err := l.db.Exec("UPDATE aws_catalog_resources SET document=? WHERE arn=?", string(rewritten), arn); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"aws_pca_issue_tokens", "aws_pca_certificates", "aws_pca_authority_certificates", "aws_pca_keys"} {
		if _, err := l.db.Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	l.restart()

	legacy := l.describe(arn)
	if legacy["Status"] != "PENDING_CERTIFICATE" || legacy["KeyStorageSecurityStandard"] != "FIPS_140_2_LEVEL_3_OR_HIGHER" {
		t.Fatalf("a legacy authority reads as it was stored: %v", legacy)
	}
	if listed := l.ok("ListCertificateAuthorities", map[string]any{})["CertificateAuthorities"].([]any); len(listed) != 1 {
		t.Fatalf("legacy authority is listed once, got %v", listed)
	}
	request, _ := pcaRequest(t, "leaf.lab.example")
	for _, c := range []struct {
		op    string
		input map[string]any
	}{
		{"GetCertificateAuthorityCsr", map[string]any{"CertificateAuthorityArn": arn}},
		{"GetCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn}},
		{"IssueCertificate", pcaIssueInput(arn, request, pcaEC, pcaRootTemplate, pcaDays(30))},
		{"IssueCertificate", pcaIssueInput(arn, request, pcaEC, "", pcaDays(30))},
		{"ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(anyText)}},
		{"RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": "01", "RevocationReason": "SUPERSEDED"}},
		{"UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Status": "DISABLED"}},
	} {
		l.refused("legacy authority", c.op, c.input, 400, "InvalidStateException")
	}
	l.ok("TagCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	l.ok("UntagCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Tags": []any{map[string]any{"Key": "team"}}})
	if tags := l.ok("ListTags", map[string]any{"CertificateAuthorityArn": arn})["Tags"].([]any); len(tags) != 1 || tags[0].(map[string]any)["Key"] != "k" {
		t.Fatalf("legacy authority tags %v", tags)
	}
	l.ok("DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn})
	if n := l.count("SELECT count(*) FROM aws_catalog_resources"); n != 0 {
		t.Fatalf("the legacy authority must be deletable, %d rows remain", n)
	}
	fresh := l.create("ROOT", "EC_prime256v1", pcaEC, "Fresh Root")
	if l.csr(fresh) == "" || l.count("SELECT count(*) FROM aws_pca_keys WHERE ca_arn=?", fresh) != 1 {
		t.Fatal("an authority created after the upgrade has a key")
	}
}

func TestPrivateCAAuthorizesEveryOperationOnTheAuthorityBeforeDisclosure(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending Root")
	_, pendingText, _ := l.get(pending, l.issue(pending, l.csr(pending), pcaEC, pcaRootTemplate, 365))
	unused := l.create("ROOT", "EC_prime256v1", pcaEC, "Unused Root")
	request, _ := pcaRequest(t, "leaf.lab.example")
	leafARN := l.issue(arn, request, pcaEC, "", 30)
	leaf, _, _ := l.get(arn, leafARN)
	serial := hex.EncodeToString(leaf.SerialNumber.Bytes())
	l.ok("TagCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	missing := "arn:aws:acm-pca:us-east-1:000000000000:certificate-authority/00000000-0000-0000-0000-000000000000"
	operations := []struct {
		op, target string
		input      func(target string) map[string]any
	}{
		{"DescribeCertificateAuthority", arn, func(target string) map[string]any { return map[string]any{"CertificateAuthorityArn": target} }},
		{"GetCertificateAuthorityCsr", arn, func(target string) map[string]any { return map[string]any{"CertificateAuthorityArn": target} }},
		{"GetCertificateAuthorityCertificate", arn, func(target string) map[string]any { return map[string]any{"CertificateAuthorityArn": target} }},
		{"IssueCertificate", arn, func(target string) map[string]any { return pcaIssueInput(target, request, pcaEC, "", pcaDays(30)) }},
		{"GetCertificate", arn, func(target string) map[string]any {
			return map[string]any{"CertificateAuthorityArn": target, "CertificateArn": target + "/certificate/" + serial}
		}},
		{"RevokeCertificate", arn, func(target string) map[string]any {
			return map[string]any{"CertificateAuthorityArn": target, "CertificateSerial": serial, "RevocationReason": "SUPERSEDED"}
		}},
		{"ImportCertificateAuthorityCertificate", pending, func(target string) map[string]any {
			return map[string]any{"CertificateAuthorityArn": target, "Certificate": []byte(pendingText)}
		}},
		{"TagCertificateAuthority", arn, func(target string) map[string]any {
			return map[string]any{"CertificateAuthorityArn": target, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}
		}},
		{"UntagCertificateAuthority", arn, func(target string) map[string]any {
			return map[string]any{"CertificateAuthorityArn": target, "Tags": []any{map[string]any{"Key": "team"}}}
		}},
		{"ListTags", arn, func(target string) map[string]any { return map[string]any{"CertificateAuthorityArn": target} }},
		{"UpdateCertificateAuthority", arn, func(target string) map[string]any {
			return map[string]any{"CertificateAuthorityArn": target, "Status": "DISABLED"}
		}},
		{"DeleteCertificateAuthority", unused, func(target string) map[string]any { return map[string]any{"CertificateAuthorityArn": target} }},
	}
	allow := l.engine.cfg.Authorize
	for _, c := range operations {
		// An explicit deny on the authority ARN stops the operation before it reads or writes.
		l.policy.deny["acm-pca:"+c.op+" "+c.target] = true
		l.policy.calls = nil
		before := l.snapshot()
		denied := l.call(c.op, c.input(c.target))
		expect(t, denied, 403, "AccessDeniedException")
		if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || l.snapshot() != before {
			t.Fatalf("%s: explicit deny decision %q or changed state", c.op, denied.header.Get("X-Simulator-IAM-Decision"))
		}
		if len(l.policy.calls) != 1 || l.policy.calls[0] != "simulator-admin acm-pca:"+c.op+" "+c.target {
			t.Fatalf("%s must be authorized once as its own action on the authority ARN, got %v", c.op, l.policy.calls)
		}
		delete(l.policy.deny, "acm-pca:"+c.op+" "+c.target)

		// A denied caller cannot learn whether an authority exists.
		l.policy.deny["acm-pca:"+c.op+" "+missing] = true
		expect(t, l.call(c.op, c.input(missing)), 403, "AccessDeniedException")
		delete(l.policy.deny, "acm-pca:"+c.op+" "+missing)
		expect(t, l.call(c.op, c.input(missing)), 400, "ResourceNotFoundException")

		// A caller without any matching allow is denied the same way.
		l.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
		implicit := l.call(c.op, c.input(c.target))
		expect(t, implicit, 403, "AccessDeniedException")
		if implicit.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" || l.snapshot() != before {
			t.Fatalf("%s: implicit deny decision %q or changed state", c.op, implicit.header.Get("X-Simulator-IAM-Decision"))
		}
		l.engine.cfg.Authorize = allow
	}
	// A denied caller cannot learn whether a certificate exists either.
	l.policy.deny["acm-pca:GetCertificate "+arn] = true
	expect(t, l.call("GetCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateArn": arn + "/certificate/" + strings.Repeat("0", 32)}), 403, "AccessDeniedException")
	l.policy.deny["acm-pca:RevokeCertificate "+arn] = true
	expect(t, l.call("RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": "01", "RevocationReason": "SUPERSEDED"}), 403, "AccessDeniedException")
	l.policy.deny = map[string]bool{"acm-pca:CreateCertificateAuthority": true}
	l.refused("denied creation", "CreateCertificateAuthority", pcaCreateInput(func(_, _, _ map[string]any) {}), 403, "AccessDeniedException")
	l.policy.deny = map[string]bool{}

	// With the allow in place every operation succeeds, in a workable order.
	for _, c := range operations {
		l.policy.calls = nil
		expect(t, l.call(c.op, c.input(c.target)), 200, "")
		if len(l.policy.calls) != 1 || l.policy.calls[0] != "simulator-admin acm-pca:"+c.op+" "+c.target {
			t.Fatalf("allowed %s was authorized as %v", c.op, l.policy.calls)
		}
	}
}

// pcaSecrets returns the private numbers of every stored authority key.
func (l *pcaLab) secrets() [][]byte {
	l.t.Helper()
	rows, err := l.db.Query("SELECT pkcs8 FROM aws_pca_keys")
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var pkcs8 []byte
		if err := rows.Scan(&pkcs8); err != nil {
			l.t.Fatal(err)
		}
		out = append(out, pkcs8)
		parsed, err := x509.ParsePKCS8PrivateKey(pkcs8)
		if err != nil {
			l.t.Fatal(err)
		}
		switch key := parsed.(type) {
		case *ecdsa.PrivateKey:
			out = append(out, key.D.Bytes())
		case *rsa.PrivateKey:
			out = append(out, key.D.Bytes(), key.Primes[0].Bytes(), key.Primes[1].Bytes())
		default:
			l.t.Fatalf("unexpected stored key %T", parsed)
		}
	}
	return out
}

func pcaWalk(value any, visit func(string)) {
	switch v := value.(type) {
	case string:
		visit(v)
	case map[string]any:
		for _, item := range v {
			pcaWalk(item, visit)
		}
	case []any:
		for _, item := range v {
			pcaWalk(item, visit)
		}
	}
}

func TestPrivateCANeverReturnsAPrivateKey(t *testing.T) {
	l := newPCALab(t)
	rootARN, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	subARN, _, _ := l.subordinate(rootARN, pcaEC, "RSA_2048", pcaRSA, "Lab Issuing CA")
	request, _ := pcaRequest(t, "leaf.lab.example")
	for _, arn := range []string{rootARN, subARN} {
		signing := pcaEC
		if arn == subARN {
			signing = pcaRSA
		}
		leafARN := l.issue(arn, request, signing, "", 30)
		leaf, _, _ := l.get(arn, leafARN)
		l.describe(arn)
		l.csr(arn)
		l.ok("GetCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn})
		l.ok("TagCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
		l.ok("ListTags", map[string]any{"CertificateAuthorityArn": arn})
		l.ok("RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"})
		l.call("RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"})
		l.call("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte("x")})
		l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Status": "DISABLED"})
		l.call("IssueCertificate", pcaIssueInput(arn, request, signing, "", pcaDays(30)))
	}
	l.ok("ListCertificateAuthorities", map[string]any{})
	secrets := l.secrets()
	if len(secrets) != 2+4 || len(l.bodies) < 30 {
		t.Fatalf("expected an EC and an RSA key and the responses of the whole workflow, got %d secrets and %d bodies", len(secrets), len(l.bodies))
	}
	for _, body := range l.bodies {
		if strings.Contains(body, "PRIVATE KEY") {
			t.Fatalf("a response names a private key: %s", body)
		}
		var decoded any
		if err := json.Unmarshal([]byte(body), &decoded); err != nil {
			t.Fatalf("response is not JSON: %q", body)
		}
		pcaWalk(decoded, func(text string) {
			candidates := [][]byte{[]byte(text)}
			for rest := []byte(text); ; {
				var block *pem.Block
				if block, rest = pem.Decode(rest); block == nil {
					break
				}
				candidates = append(candidates, block.Bytes)
			}
			for _, candidate := range candidates {
				for _, secret := range secrets {
					if bytes.Contains(candidate, secret) || bytes.Contains(candidate, []byte(hex.EncodeToString(secret))) {
						t.Fatalf("a response carries private key material: %s", body)
					}
				}
			}
		})
	}
}

func TestPrivateCAOperationsOutsideTheLocalPKIStayUnimplemented(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	for _, op := range []string{
		"CreateCertificateAuthorityAuditReport", "DescribeCertificateAuthorityAuditReport", "CreatePermission", "DeletePermission", "ListPermissions",
		"GetPolicy", "PutPolicy", "DeletePolicy", "RestoreCertificateAuthority",
	} {
		l.refused(op, op, map[string]any{"CertificateAuthorityArn": arn}, 501, "UnknownOperationException")
	}
}

func TestPrivateCADisabledAndExpiredAuthoritiesStopIssuing(t *testing.T) {
	l := newPCALab(t)
	arn, root, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending Root")
	request, _ := pcaRequest(t, "leaf.lab.example")
	leafARN := l.issue(arn, request, pcaEC, "", 30)
	leaf, _, _ := l.get(arn, leafARN)
	status := func(arn, next string) map[string]any {
		return map[string]any{"CertificateAuthorityArn": arn, "Status": next}
	}
	revoke := map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"}
	l.refused("update before a certificate is installed", "UpdateCertificateAuthority", status(pending, "DISABLED"), 400, "InvalidStateException")
	l.refused("status only AWS sets", "UpdateCertificateAuthority", status(arn, "EXPIRED"), 400, "InvalidArgsException")
	l.refused("CRL publishing by update", "UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "RevocationConfiguration": map[string]any{"CrlConfiguration": map[string]any{"Enabled": true, "S3BucketName": "crl-bucket"}}}, 400, "InvalidArgsException")
	l.refused("delete while active", "DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn}, 400, "InvalidStateException")
	stored := l.snapshot()
	l.ok("UpdateCertificateAuthority", status(arn, "ACTIVE"))
	l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn})
	if l.snapshot() != stored {
		t.Fatal("an update that changes nothing stores nothing")
	}

	l.now = l.now.Add(time.Hour)
	l.ok("UpdateCertificateAuthority", status(arn, "DISABLED"))
	if disabled := l.describe(arn); disabled["Status"] != "DISABLED" || asText(disabled["LastStateChangeAt"]) != fmt.Sprint(l.now.Unix()) {
		t.Fatalf("disabled authority %v", disabled)
	}
	l.refused("issue while disabled", "IssueCertificate", pcaIssueInput(arn, request, pcaEC, "", pcaDays(30)), 400, "InvalidStateException")
	l.refused("revoke while disabled", "RevokeCertificate", revoke, 400, "InvalidStateException")
	if again, _, _ := l.get(arn, leafARN); !again.Equal(leaf) || l.csr(arn) == "" {
		t.Fatal("a disabled authority still returns what it issued")
	}
	l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Status": "ACTIVE", "RevocationConfiguration": map[string]any{"OcspConfiguration": map[string]any{"Enabled": false}}})
	if active := l.describe(arn); active["Status"] != "ACTIVE" || active["RevocationConfiguration"].(map[string]any)["OcspConfiguration"].(map[string]any)["Enabled"] != false {
		t.Fatalf("re-activated authority %v", active)
	}
	l.issue(arn, request, pcaEC, "", 30)

	// A second authority is disabled before both certificates expire.
	other, _, _ := l.root("EC_prime256v1", pcaEC, "Other Root")
	l.ok("UpdateCertificateAuthority", status(other, "DISABLED"))
	l.now = root.NotAfter.Add(2 * time.Hour)
	if l.describe(arn)["Status"] != "EXPIRED" || l.describe(other)["Status"] != "DISABLED" {
		t.Fatalf("after expiry: %v and %v", l.describe(arn)["Status"], l.describe(other)["Status"])
	}
	listed := map[string]any{}
	for _, item := range l.ok("ListCertificateAuthorities", map[string]any{})["CertificateAuthorities"].([]any) {
		listed[str(item.(map[string]any)["Arn"])] = item.(map[string]any)["Status"]
	}
	if listed[arn] != "EXPIRED" || listed[other] != "DISABLED" || listed[pending] != "PENDING_CERTIFICATE" {
		t.Fatalf("listed statuses %v", listed)
	}
	l.refused("issue after expiry", "IssueCertificate", pcaIssueInput(arn, request, pcaEC, "", pcaDays(30)), 400, "InvalidStateException")
	l.refused("revoke after expiry", "RevokeCertificate", revoke, 400, "InvalidStateException")
	l.refused("update after expiry", "UpdateCertificateAuthority", status(arn, "DISABLED"), 400, "InvalidStateException")
	l.refused("activate with an expired certificate", "UpdateCertificateAuthority", status(other, "ACTIVE"), 400, "InvalidStateException")
	l.ok("DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn})
	l.ok("DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": other})
}

func TestPrivateCADeleteRemovesThePrivateKeyAndEveryCertificate(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	kept, _, _ := l.subordinate(arn, pcaEC, "EC_prime256v1", pcaEC, "Kept CA")
	request, _ := pcaRequest(t, "leaf.lab.example")
	input := pcaIssueInput(arn, request, pcaEC, "", pcaDays(30))
	input["IdempotencyToken"] = "t"
	leafARN := str(l.ok("IssueCertificate", input)["CertificateArn"])
	leaf, _, _ := l.get(arn, leafARN)
	l.ok("RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"})
	tables := []string{"aws_pca_keys", "aws_pca_authority_certificates", "aws_pca_certificates", "aws_pca_issue_tokens"}
	for _, table := range tables {
		if l.count("SELECT count(*) FROM "+table+" WHERE ca_arn=?", arn) == 0 {
			t.Fatalf("%s holds nothing for the authority before it is deleted", table)
		}
	}
	l.refused("retention period", "DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "PermanentDeletionTimeInDays": 7}, 400, "ValidationException")
	l.refused("active authority", "DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn}, 400, "InvalidStateException")
	l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Status": "DISABLED"})
	l.ok("DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn})
	for _, table := range tables {
		if n := l.count("SELECT count(*) FROM "+table+" WHERE ca_arn=?", arn); n != 0 {
			t.Fatalf("deleting the authority left %d rows in %s", n, table)
		}
	}
	l.refused("certificate of a deleted authority", "GetCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateArn": leafARN}, 400, "ResourceNotFoundException")
	l.refused("deleted authority", "DescribeCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn}, 400, "ResourceNotFoundException")
	if l.count("SELECT count(*) FROM aws_pca_keys WHERE ca_arn=?", kept) != 1 || l.describe(kept)["Status"] != "ACTIVE" {
		t.Fatal("deleting one authority must not touch another")
	}

	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending Root")
	l.ok("DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": pending})
	if n := l.count("SELECT count(*) FROM aws_pca_keys WHERE ca_arn=?", pending); n != 0 {
		t.Fatal("deleting a pending authority must remove its key")
	}
}

func TestPrivateCAUntagRemovesByKeyOrByMatchingValue(t *testing.T) {
	l := newPCALab(t)
	arn := l.create("ROOT", "EC_prime256v1", pcaEC, "Lab Root")
	tag := func(key, value string) map[string]any {
		if value == "" {
			return map[string]any{"Key": key}
		}
		return map[string]any{"Key": key, "Value": value}
	}
	keys := func() string {
		var out []string
		for _, item := range l.ok("ListTags", map[string]any{"CertificateAuthorityArn": arn})["Tags"].([]any) {
			out = append(out, str(item.(map[string]any)["Key"])+"="+str(item.(map[string]any)["Value"]))
		}
		return strings.Join(out, ",")
	}
	l.ok("TagCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Tags": []any{tag("a", "1"), tag("b", "2"), tag("c", "3")}})
	stored := l.snapshot()
	l.ok("UntagCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Tags": []any{tag("b", "other"), tag("missing", "")}})
	if l.snapshot() != stored || keys() != "a=1,b=2,c=3" {
		t.Fatalf("a different value or an unknown key removes nothing, got %s", keys())
	}
	l.ok("UntagCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Tags": []any{tag("a", ""), tag("b", "2")}})
	if keys() != "c=3" {
		t.Fatalf("a key alone and a matching value each remove their tag, got %s", keys())
	}
}

func TestPrivateCAStopsIssuingAtItsLocalCertificateBudget(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	other, _, _ := l.root("EC_prime256v1", pcaEC, "Other Root")
	request, _ := pcaRequest(t, "leaf.lab.example")
	if _, err := l.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_pca_certificates(ca_arn, serial, certificate, self_signed, issued_ms) SELECT ?, 'filler-'||i, x'00', 0, 0 FROM n`, maxPCACertificates-1, arn); err != nil {
		t.Fatal(err)
	}
	l.refused("one more than the per-authority limit", "IssueCertificate", pcaIssueInput(arn, request, pcaEC, "", pcaDays(30)), 400, "LimitExceededException")
	l.issue(other, request, pcaEC, "", 30)
	if _, err := l.db.Exec("UPDATE aws_pca_certificates SET certificate=zeroblob(?) WHERE ca_arn=? AND serial='filler-1'", maxPCACertificateBytes, arn); err != nil {
		t.Fatal(err)
	}
	l.refused("past the byte budget of the database", "IssueCertificate", pcaIssueInput(other, request, pcaEC, "", pcaDays(30)), 400, "LimitExceededException")
}

func TestPrivateCADoesNotCommitADecisionMadeOnAnAuthorityThatChanged(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending Root")
	_, pendingText, _ := l.get(pending, l.issue(pending, l.csr(pending), pcaEC, pcaRootTemplate, 365))
	request, _ := pcaRequest(t, "leaf.lab.example")
	leaf, _, _ := l.get(arn, l.issue(arn, request, pcaEC, "", 30))
	allow := l.engine.cfg.Authorize
	// between runs another request after this one read the authority and before it commits.
	between := func(action string, other func()) {
		l.engine.cfg.Authorize = func(ctx context.Context, principal, requested, resource string) (string, error) {
			if requested == action {
				l.engine.cfg.Authorize = allow
				other()
			}
			return allow(ctx, principal, requested, resource)
		}
	}
	disable := func() {
		l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Status": "DISABLED"})
	}
	enable := func() {
		l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "Status": "ACTIVE"})
	}

	between("acm-pca:IssueCertificate", disable)
	certificates := l.count("SELECT count(*) FROM aws_pca_certificates")
	expect(t, l.call("IssueCertificate", pcaIssueInput(arn, request, pcaEC, "", pcaDays(30))), 400, "InvalidStateException")
	if l.count("SELECT count(*) FROM aws_pca_certificates") != certificates {
		t.Fatal("a certificate was stored for an authority disabled before the commit")
	}
	enable()

	between("acm-pca:RevokeCertificate", disable)
	expect(t, l.call("RevokeCertificate", map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"}), 400, "ConcurrentModificationException")
	if l.count("SELECT count(*) FROM aws_pca_certificates WHERE revoked_ms IS NOT NULL") != 0 {
		t.Fatal("a revocation was stored for an authority disabled before the commit")
	}
	enable()

	between("acm-pca:UpdateCertificateAuthority", disable)
	expect(t, l.call("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": arn, "RevocationConfiguration": map[string]any{"CrlConfiguration": map[string]any{"Enabled": false}}}), 400, "ConcurrentModificationException")
	if _, stored := l.describe(arn)["RevocationConfiguration"]; stored {
		t.Fatal("an update overwrote an authority that changed before the commit")
	}

	between("acm-pca:ImportCertificateAuthorityCertificate", func() {
		l.ok("TagCertificateAuthority", map[string]any{"CertificateAuthorityArn": pending, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
	})
	expect(t, l.call("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": pending, "Certificate": []byte(pendingText)}), 400, "ConcurrentModificationException")
	if l.describe(pending)["Status"] != "PENDING_CERTIFICATE" || l.count("SELECT count(*) FROM aws_pca_authority_certificates WHERE ca_arn=?", pending) != 0 {
		t.Fatal("a certificate was installed on an authority that changed before the commit")
	}
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": pending, "Certificate": []byte(pendingText)})
}

// pcaCraft signs a certificate outside the simulator, as an external CA or a
// test holding the authority key would.
func pcaCraft(t *testing.T, template, parent *x509.Certificate, public crypto.PublicKey, signer crypto.Signer) (*x509.Certificate, string) {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, template, parent, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, strings.TrimRight(pcaEncode("CERTIFICATE", der), "\n")
}

func (l *pcaLab) authorityTemplate(serial int64, subject []byte) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(serial), RawSubject: subject, NotBefore: l.now.Add(-time.Hour), NotAfter: l.now.Add(365 * pcaDay),
		BasicConstraintsValid: true, IsCA: true, MaxPathLen: -1, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature}
}

func TestPrivateCAImportRefusesCertificatesThatCannotActAsTheRootAuthority(t *testing.T) {
	l := newPCALab(t)
	arn := l.create("ROOT", "EC_prime256v1", pcaEC, "Lab Root")
	key := l.key(arn)
	block, _ := pem.Decode([]byte(l.csr(arn)))
	csr, _ := x509.ParseCertificateRequest(block.Bytes)
	self := func(change func(*x509.Certificate)) string {
		template := l.authorityTemplate(7, csr.RawSubject)
		change(template)
		_, text := pcaCraft(t, template, template, key.Public(), key)
		return text
	}
	good := self(func(*x509.Certificate) {})
	stranger, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	strangerTemplate := l.authorityTemplate(8, csr.RawSubject)
	_, foreignKey := pcaCraft(t, strangerTemplate, strangerTemplate, stranger.Public(), stranger)
	issuerTemplate := l.authorityTemplate(9, nil)
	issuerTemplate.Subject = pkix.Name{CommonName: "External Root"}
	issuer, issuerText := pcaCraft(t, issuerTemplate, issuerTemplate, stranger.Public(), stranger)
	_, signedElsewhere := pcaCraft(t, l.authorityTemplate(10, csr.RawSubject), issuer, key.Public(), stranger)
	cases := []struct{ name, code, certificate, chain string }{
		{"text that is not PEM", "MalformedCertificateException", "hello", ""},
		{"text before the certificate", "MalformedCertificateException", "Certificate:\n" + good, ""},
		{"private key beside the certificate", "MalformedCertificateException", good + "\n" + pcaEncode("PRIVATE KEY", []byte{1}), ""},
		{"PEM block that holds no certificate", "MalformedCertificateException", pcaEncode("CERTIFICATE", []byte{1, 2, 3}), ""},
		{"two certificates", "MalformedCertificateException", good + "\n" + good, ""},
		{"certificate that is not a CA", "MalformedCertificateException", self(func(c *x509.Certificate) { c.IsCA, c.KeyUsage = false, x509.KeyUsageDigitalSignature }), ""},
		{"basic constraints that are not critical", "MalformedCertificateException", self(func(c *x509.Certificate) {
			c.BasicConstraintsValid, c.IsCA = false, false
			c.ExtraExtensions = []pkix.Extension{{Id: pcaBasicConstraints, Value: []byte{0x30, 0x03, 0x01, 0x01, 0xff}}}
		}), ""},
		{"key usage without certificate signing", "MalformedCertificateException", self(func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageDigitalSignature }), ""},
		{"expired certificate", "MalformedCertificateException", self(func(c *x509.Certificate) { c.NotBefore, c.NotAfter = l.now.Add(-2*pcaDay), l.now.Add(-pcaDay) }), ""},
		{"certificate that is not valid yet", "MalformedCertificateException", self(func(c *x509.Certificate) { c.NotBefore = l.now.Add(time.Hour) }), ""},
		{"critical extension outside the accepted list", "MalformedCertificateException", self(func(c *x509.Certificate) {
			c.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 3, 4}, Critical: true, Value: []byte{0x05, 0x00}}}
		}), ""},
		{"chain that is not PEM", "MalformedCertificateException", good, "hello"},
		{"certificate of another key", "CertificateMismatchException", foreignKey, ""},
		{"certificate another CA signed", "InvalidRequestException", signedElsewhere, ""},
		{"root certificate with a chain", "InvalidRequestException", good, issuerText},
	}
	for _, c := range cases {
		input := map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(c.certificate)}
		if c.chain != "" {
			input["CertificateChain"] = []byte(c.chain)
		}
		l.refused(c.name, "ImportCertificateAuthorityCertificate", input, 400, c.code)
	}
	if l.describe(arn)["Status"] != "PENDING_CERTIFICATE" {
		t.Fatal("refused imports must leave the authority pending")
	}
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte("\n" + good + "\n"), "CertificateChain": []byte(" \n")})
	if active := l.describe(arn); active["Status"] != "ACTIVE" || active["Serial"] != "07" {
		t.Fatalf("a self-signed certificate of the authority key is installed: %v", active)
	}
}

func TestPrivateCASubordinateAcceptsAnExternalChainOnlyWhenItVerifies(t *testing.T) {
	l := newPCALab(t)
	arn := l.create("SUBORDINATE", "EC_prime256v1", pcaEC, "Lab Issuing CA")
	key := l.key(arn)
	block, _ := pem.Decode([]byte(l.csr(arn)))
	csr, _ := x509.ParseCertificateRequest(block.Bytes)
	external := func(serial int64, name string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey, change func(*x509.Certificate)) (*x509.Certificate, string, *ecdsa.PrivateKey) {
		own, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		template := l.authorityTemplate(serial, nil)
		template.Subject = pkix.Name{CommonName: name}
		change(template)
		if parent == nil {
			parent, parentKey = template, own
		}
		certificate, text := pcaCraft(t, template, parent, own.Public(), parentKey)
		return certificate, text, own
	}
	plain := func(*x509.Certificate) {}
	root, rootText, rootKey := external(1, "External Root", nil, nil, plain)
	intermediate, intermediateText, intermediateKey := external(2, "External Intermediate", root, rootKey, plain)
	sub, subText := pcaCraft(t, l.authorityTemplate(3, csr.RawSubject), intermediate, csr.PublicKey, intermediateKey)
	_, selfSigned := pcaCraft(t, l.authorityTemplate(4, csr.RawSubject), l.authorityTemplate(4, csr.RawSubject), key.Public(), key)
	shallow, shallowText, shallowKey := external(5, "Shallow Root", nil, nil, func(c *x509.Certificate) { c.MaxPathLen, c.MaxPathLenZero = 0, true })
	deep, deepText, deepKey := external(6, "Too Deep Intermediate", shallow, shallowKey, plain)
	_, tooDeep := pcaCraft(t, l.authorityTemplate(7, csr.RawSubject), deep, csr.PublicKey, deepKey)
	_, marked, _ := external(8, "Marked Root", nil, nil, func(c *x509.Certificate) {
		c.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 3, 4}, Critical: true, Value: []byte{0x05, 0x00}}}
	})
	// pathLen0 issues the imported authority directly, so it leaves no room for it.
	pathLen := func(n int) func(*x509.Certificate) {
		return func(c *x509.Certificate) { c.MaxPathLen, c.MaxPathLenZero = n, n == 0 }
	}
	rootA, rootAText, rootAKey := external(9, "Path Root", nil, nil, plain)
	zero, zeroText, zeroKey := external(10, "Path Length Zero Issuer", rootA, rootAKey, pathLen(0))
	_, underZero := pcaCraft(t, l.authorityTemplate(11, csr.RawSubject), zero, csr.PublicKey, zeroKey)
	one, oneText, oneKey := external(12, "Path Length One Issuer", rootA, rootAKey, pathLen(1))
	middle, middleText, middleKey := external(14, "Path Length One Middle", rootA, rootAKey, pathLen(1))
	lower, lowerText, lowerKey := external(15, "Lower Intermediate", middle, middleKey, plain)
	_, underLower := pcaCraft(t, l.authorityTemplate(16, csr.RawSubject), lower, csr.PublicKey, lowerKey)
	upper, upperText, upperKey := external(17, "Plain Upper Intermediate", rootA, rootAKey, plain)
	nearer, nearerText, nearerKey := external(18, "Plain Lower Intermediate", upper, upperKey, plain)
	_, underNearer := pcaCraft(t, l.authorityTemplate(19, csr.RawSubject), nearer, csr.PublicKey, nearerKey)
	cases := []struct{ name, code, certificate, chain string }{
		{"valid chain with its two intermediates in the wrong order", "CertificateMismatchException", underNearer, upperText + "\n" + nearerText + "\n" + rootAText},
		{"issuer whose path length 0 leaves no room for the authority", "CertificateMismatchException", underZero, zeroText + "\n" + rootAText},
		{"three-level chain whose second certificate allows only one CA below it", "CertificateMismatchException", underLower, lowerText + "\n" + middleText + "\n" + rootAText},
		{"self-signed certificate for a subordinate", "InvalidRequestException", selfSigned, intermediateText + "\n" + rootText},
		{"no chain", "InvalidRequestException", subText, ""},
		{"chain from the root down", "CertificateMismatchException", subText, rootText + "\n" + intermediateText},
		{"chain that stops before its root", "CertificateMismatchException", subText, intermediateText},
		{"chain that contains the certificate", "InvalidRequestException", subText, subText + "\n" + intermediateText + "\n" + rootText},
		{"more certificates than the local limit", "InvalidRequestException", subText, intermediateText + strings.Repeat("\n"+rootText, maxPCAChainCertificates)},
		{"valid chain padded past the local byte limit", "InvalidRequestException", subText, intermediateText + strings.Repeat("\n", maxPCAChainBytes) + rootText},
		{"path longer than the root allows", "CertificateMismatchException", tooDeep, deepText + "\n" + shallowText},
		{"chain certificate with a critical extension outside the accepted list", "MalformedCertificateException", subText, intermediateText + "\n" + marked},
	}
	for _, c := range cases {
		input := map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(c.certificate)}
		if c.chain != "" {
			input["CertificateChain"] = []byte(c.chain)
		}
		l.refused(c.name, "ImportCertificateAuthorityCertificate", input, 400, c.code)
		if strings.Contains(c.name, "path length") || strings.Contains(c.name, "allows only one CA below") {
			if message := str(l.call("ImportCertificateAuthorityCertificate", input).body["message"]); !strings.Contains(message, "path length constraint") {
				t.Fatalf("%s: the refusal must name the path length, got %q", c.name, message)
			}
		}
	}

	if state := l.describe(arn); state["Status"] != "PENDING_CERTIFICATE" || state["Serial"] != nil {
		t.Fatalf("a refused import changed the authority: %v", state)
	}
	// An issuer with path length 1 leaves room for exactly the imported authority.
	other := l.create("SUBORDINATE", "EC_prime256v1", pcaEC, "Path Length One CA")
	otherBlock, _ := pem.Decode([]byte(l.csr(other)))
	otherCSR, _ := x509.ParseCertificateRequest(otherBlock.Bytes)
	_, underOne := pcaCraft(t, l.authorityTemplate(13, otherCSR.RawSubject), one, otherCSR.PublicKey, oneKey)
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": other, "Certificate": []byte(underOne), "CertificateChain": []byte(oneText + "\n" + rootAText)})
	if active := l.describe(other); active["Status"] != "ACTIVE" {
		t.Fatalf("authority under a path length 1 issuer %v", active)
	}
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(subText), "CertificateChain": []byte(intermediateText + "\n\n" + rootText + "\n")})
	installed := l.ok("GetCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn})
	if installed["Certificate"] != subText || installed["CertificateChain"] != intermediateText+"\n"+rootText {
		t.Fatalf("installed certificate and chain %v", installed)
	}
	if active := l.describe(arn); active["Status"] != "ACTIVE" || active["Serial"] != "03" || asText(active["NotAfter"]) != fmt.Sprint(sub.NotAfter.Unix()) {
		t.Fatalf("externally signed authority %v", active)
	}
	request, _ := pcaRequest(t, "leaf.lab.example", "leaf.lab.example")
	leaf, _, chain := l.get(arn, l.issue(arn, request, pcaEC, "", 30))
	if chain != subText+"\n"+intermediateText+"\n"+rootText {
		t.Fatalf("leaf chain %q", chain)
	}
	if err := l.verify(leaf, root, sub, intermediate); err != nil {
		t.Fatalf("leaf does not verify to the external root: %v", err)
	}
	if !bytes.Equal(leaf.AuthorityKeyId, sub.SubjectKeyId) {
		t.Fatal("the authority key identifier is the subject key identifier of the CA certificate")
	}
}

func TestPrivateCASubordinateTemplateHonoursThePathLengthOfTheImportedChain(t *testing.T) {
	for _, limit := range []int{1, 2} {
		l := newPCALab(t)
		arn := l.create("SUBORDINATE", "EC_prime256v1", pcaEC, "Imported CA")
		block, _ := pem.Decode([]byte(l.csr(arn)))
		csr, _ := x509.ParseCertificateRequest(block.Bytes)
		rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		rootTemplate := l.authorityTemplate(1, nil)
		rootTemplate.Subject = pkix.Name{CommonName: "Chain Root"}
		root, rootText := pcaCraft(t, rootTemplate, rootTemplate, rootKey.Public(), rootKey)
		issuerKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		issuerTemplate := l.authorityTemplate(2, nil)
		issuerTemplate.Subject = pkix.Name{CommonName: "Chain Issuer"}
		issuerTemplate.MaxPathLen, issuerTemplate.MaxPathLenZero = limit, false
		issuer, issuerText := pcaCraft(t, issuerTemplate, root, issuerKey.Public(), rootKey)
		_, subText := pcaCraft(t, l.authorityTemplate(3, csr.RawSubject), issuer, csr.PublicKey, issuerKey)
		l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(subText), "CertificateChain": []byte(issuerText + "\n" + rootText)})
		child := l.create("SUBORDINATE", "EC_prime256v1", pcaEC, "Issued CA")
		input := pcaIssueInput(arn, l.csr(child), pcaEC, pcaSubordinateTemplate, pcaDays(30))
		if limit == 1 {
			l.refused("CA certificate below a chain certificate with path length 1", "IssueCertificate", input, 400, "InvalidArgsException")
			if message := str(l.call("IssueCertificate", input).body["message"]); !strings.Contains(message, "path length constraint of 1") {
				t.Fatalf("the refusal must name the path length, got %q", message)
			}
			request, _ := pcaRequest(t, "leaf.lab.example", "leaf.lab.example")
			l.issue(arn, request, pcaEC, "", 30)
			continue
		}
		l.issue(arn, l.csr(child), pcaEC, pcaSubordinateTemplate, 30)
	}
}

func TestPrivateCAIssuingACACertificateFailsClosedOnAnUnreadableStoredChain(t *testing.T) {
	l := newPCALab(t)
	arn := l.create("SUBORDINATE", "EC_prime256v1", pcaEC, "Imported CA")
	block, _ := pem.Decode([]byte(l.csr(arn)))
	csr, _ := x509.ParseCertificateRequest(block.Bytes)
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTemplate := l.authorityTemplate(1, nil)
	rootTemplate.Subject = pkix.Name{CommonName: "Chain Root"}
	root, rootText := pcaCraft(t, rootTemplate, rootTemplate, rootKey.Public(), rootKey)
	_, subText := pcaCraft(t, l.authorityTemplate(2, csr.RawSubject), root, csr.PublicKey, rootKey)
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(subText), "CertificateChain": []byte(rootText)})
	child := l.create("SUBORDINATE", "EC_prime256v1", pcaEC, "Issued CA")
	input := pcaIssueInput(arn, l.csr(child), pcaEC, pcaSubordinateTemplate, pcaDays(30))

	// A row written by an earlier version that no longer parses.
	l.exec("UPDATE aws_pca_authority_certificates SET chain=? WHERE ca_arn=?", "not a certificate chain", arn)
	before := l.count("SELECT COUNT(*) FROM aws_pca_certificates")
	l.refused("CA certificate with an unreadable stored chain", "IssueCertificate", input, 400, "InvalidStateException")
	// IssueCertificate takes no CertificateChain member, so the refusal names
	// the CA's stored chain instead.
	if message := str(l.call("IssueCertificate", input).body["message"]); !strings.Contains(message, "stored certificate chain cannot be read") || strings.Contains(message, "CertificateChain") {
		t.Fatalf("the refusal must say the CA's stored chain cannot be read without naming a request member, got %q", message)
	}
	if after := l.count("SELECT COUNT(*) FROM aws_pca_certificates"); after != before {
		t.Fatalf("a refused IssueCertificate stored %d certificates", after-before)
	}
}

func TestPrivateCAAuthorityKeyIdentifierFallsBackToTheIssuerPublicKeyHash(t *testing.T) {
	l := newPCALab(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := l.authorityTemplate(1, nil)
	template.Subject = pkix.Name{CommonName: "CA Without Key Identifier"}
	parent, _ := pcaCraft(t, template, template, key.Public(), key)
	parent.SubjectKeyId = nil
	text, _ := pcaRequest(t, "leaf.lab.example")
	csr, err := pcaParseRequest([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	der, serial, err := pcaSign(pcaEndEntityTemplate, csr, l.now, l.now.Add(pcaDay), x509.ECDSAWithSHA256, &pcaAuthority{key: key, certificate: parent})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(leaf.AuthorityKeyId, pcaSHA1KeyID(t, parent)) || serial != hex.EncodeToString(leaf.SerialNumber.Bytes()) || len(serial) != 32 {
		t.Fatalf("authority key identifier %x, serial %s", leaf.AuthorityKeyId, serial)
	}
}

func TestPrivateCASerialNumbersAlwaysReadAsThirtyTwoHexadecimalDigits(t *testing.T) {
	seen := map[string]bool{}
	for range 4096 {
		serial := pcaSerial()
		text := hex.EncodeToString(new(big.Int).SetBytes(serial).Bytes())
		if len(serial) != 16 || len(text) != 32 || seen[text] {
			t.Fatalf("serial %x reads as %q, which is repeated or not 32 digits", serial, text)
		}
		seen[text] = true
	}
}

func (l *pcaLab) exec(statement string, args ...any) {
	l.t.Helper()
	if _, err := l.db.Exec(statement, args...); err != nil {
		l.t.Fatal(err)
	}
}

func TestPrivateCAStorageFailureIsAnInternalErrorThatStoresNothing(t *testing.T) {
	l := newPCALab(t)
	arn, _, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending Root")
	_, pendingText, _ := l.get(pending, l.issue(pending, l.csr(pending), pcaEC, pcaRootTemplate, 365))
	request, _ := pcaRequest(t, "leaf.lab.example")
	leaf, _, _ := l.get(arn, l.issue(arn, request, pcaEC, "", 30))
	tokened := func(token string) map[string]any {
		input := pcaIssueInput(arn, request, pcaEC, "", pcaDays(30))
		input["IdempotencyToken"] = token
		return input
	}
	l.ok("IssueCertificate", tokened("expired"))
	l.now = l.now.Add(6 * time.Minute)
	revoke := map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"}
	install := map[string]any{"CertificateAuthorityArn": pending, "Certificate": []byte(pendingText)}
	disable := map[string]any{"CertificateAuthorityArn": arn, "Status": "DISABLED"}
	for _, c := range []struct {
		name, fault, op string
		input           map[string]any
	}{
		// The certificate row was written before each of the next two failures.
		{"token cannot be stored", "INSERT ON aws_pca_issue_tokens", "IssueCertificate", tokened("fresh")},
		{"expired token cannot be pruned", "DELETE ON aws_pca_issue_tokens", "IssueCertificate", tokened("fresh")},
		{"certificate cannot be stored", "INSERT ON aws_pca_certificates", "IssueCertificate", tokened("fresh")},
		{"key cannot be stored", "INSERT ON aws_pca_keys", "CreateCertificateAuthority", pcaCreateInput(func(_, _, _ map[string]any) {})},
		{"CA certificate cannot be stored", "INSERT ON aws_pca_authority_certificates", "ImportCertificateAuthorityCertificate", install},
		// The CA certificate row was written before this failure.
		{"authority cannot be updated on import", "UPDATE ON aws_catalog_resources", "ImportCertificateAuthorityCertificate", install},
		{"authority cannot be updated", "UPDATE ON aws_catalog_resources", "UpdateCertificateAuthority", disable},
		{"revocation cannot be stored", "UPDATE ON aws_pca_certificates", "RevokeCertificate", revoke},
	} {
		l.exec("CREATE TRIGGER pca_fault BEFORE " + c.fault + " BEGIN SELECT RAISE(ABORT,'injected failure'); END")
		l.refused(c.name, c.op, c.input, 500, "InternalFailure")
		l.exec("DROP TRIGGER pca_fault")
	}
	// Nothing was left half-written: each request succeeds once storage works.
	l.ok("IssueCertificate", tokened("fresh"))
	l.ok("ImportCertificateAuthorityCertificate", install)
	l.ok("RevokeCertificate", revoke)
	l.ok("UpdateCertificateAuthority", disable)
	if n := l.count("SELECT count(*) FROM aws_pca_issue_tokens WHERE ca_arn=?", arn); n != 1 {
		t.Fatalf("the expired token is pruned with the stored one, got %d rows", n)
	}
}

func TestPrivateCAFailsClosedWhenStoredKeyMaterialCannotBeRead(t *testing.T) {
	l := newPCALab(t)
	arn, _, rootText := l.root("EC_prime256v1", pcaEC, "Lab Root")
	request, _ := pcaRequest(t, "leaf.lab.example")
	leafARN := l.issue(arn, request, pcaEC, "", 30)
	leaf, _, _ := l.get(arn, leafARN)
	target := map[string]any{"CertificateAuthorityArn": arn}
	issue := pcaIssueInput(arn, request, pcaEC, "", pcaDays(30))
	read := map[string]any{"CertificateAuthorityArn": arn, "CertificateArn": leafARN}
	revoke := map[string]any{"CertificateAuthorityArn": arn, "CertificateSerial": hex.EncodeToString(leaf.SerialNumber.Bytes()), "RevocationReason": "SUPERSEDED"}
	internal := func(name, op string, input map[string]any) {
		t.Helper()
		out := l.call(op, input)
		if out.status != 500 || out.code() != "InternalFailure" || strings.Contains(out.raw, "BEGIN") {
			t.Fatalf("%s: %s must fail closed with an internal error, got %d %s", name, op, out.status, out.raw)
		}
	}

	// A key that cannot sign is never replaced, and never mistaken for the
	// key-less authority of an earlier version.
	var pkcs8 []byte
	if err := l.db.QueryRow("SELECT pkcs8 FROM aws_pca_keys WHERE ca_arn=?", arn).Scan(&pkcs8); err != nil {
		t.Fatal(err)
	}
	exchange, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	notASigner, err := x509.MarshalPKCS8PrivateKey(exchange)
	if err != nil {
		t.Fatal(err)
	}
	for name, stored := range map[string][]byte{"bytes that are no key": {1, 2, 3}, "key agreement key": notASigner} {
		l.exec("UPDATE aws_pca_keys SET pkcs8=? WHERE ca_arn=?", stored, arn)
		internal(name, "GetCertificateAuthorityCsr", target)
		internal(name, "IssueCertificate", issue)
		internal(name, "GetCertificate", read)
	}
	l.exec("UPDATE aws_pca_keys SET pkcs8=? WHERE ca_arn=?", pkcs8, arn)
	l.ok("IssueCertificate", issue)

	// An issued certificate is not returned without the certificate that signed it.
	var der []byte
	if err := l.db.QueryRow("SELECT certificate FROM aws_pca_authority_certificates WHERE ca_arn=?", arn).Scan(&der); err != nil {
		t.Fatal(err)
	}
	l.exec("UPDATE aws_pca_authority_certificates SET certificate=x'010203' WHERE ca_arn=?", arn)
	internal("CA certificate that does not parse", "GetCertificateAuthorityCertificate", target)
	internal("CA certificate that does not parse", "GetCertificate", read)
	l.exec("DELETE FROM aws_pca_authority_certificates WHERE ca_arn=?", arn)
	internal("missing CA certificate", "GetCertificate", read)
	l.exec("INSERT INTO aws_pca_authority_certificates(ca_arn, certificate, chain) VALUES(?,?,'')", arn, der)
	if _, _, chain := l.get(arn, leafARN); chain != rootText {
		t.Fatalf("restored chain %q", chain)
	}

	// A failed read is an error, not an empty answer.
	l.exec("ALTER TABLE aws_pca_certificates RENAME TO aws_pca_certificates_away")
	internal("certificate store", "GetCertificate", read)
	internal("certificate store", "RevokeCertificate", revoke)
	internal("certificate store", "IssueCertificate", issue)
	l.exec("ALTER TABLE aws_pca_certificates_away RENAME TO aws_pca_certificates")
	l.exec("ALTER TABLE aws_pca_issue_tokens RENAME TO aws_pca_issue_tokens_away")
	tokened := pcaIssueInput(arn, request, pcaEC, "", pcaDays(30))
	tokened["IdempotencyToken"] = "t"
	internal("token store", "IssueCertificate", tokened)
	l.exec("ALTER TABLE aws_pca_issue_tokens_away RENAME TO aws_pca_issue_tokens")
	l.exec("ALTER TABLE aws_pca_authority_certificates RENAME TO aws_pca_authority_certificates_away")
	for _, op := range []string{"GetCertificateAuthorityCsr", "GetCertificateAuthorityCertificate"} {
		internal("CA certificate store", op, target)
	}
	internal("CA certificate store", "IssueCertificate", issue)
	internal("CA certificate store", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": arn, "Certificate": []byte(rootText)})
	l.exec("ALTER TABLE aws_pca_authority_certificates_away RENAME TO aws_pca_authority_certificates")
	l.exec("ALTER TABLE aws_pca_keys RENAME TO aws_pca_keys_away")
	internal("key store", "GetCertificateAuthorityCsr", target)
	l.exec("ALTER TABLE aws_pca_keys_away RENAME TO aws_pca_keys")
	if l.describe(arn)["Status"] != "ACTIVE" || l.count("SELECT count(*) FROM aws_pca_certificates WHERE ca_arn=? AND revoked_ms IS NOT NULL", arn) != 0 {
		t.Fatal("failed reads must leave the authority and its certificates as they were")
	}
	l.ok("RevokeCertificate", revoke)
}
