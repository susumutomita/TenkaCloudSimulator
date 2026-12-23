package catalog

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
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
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"
)

// acmLab drives ACM and Private CA on one database.
type acmLab struct{ *pcaLab }

func newACMLab(t *testing.T) *acmLab {
	t.Helper()
	return &acmLab{&pcaLab{harness: newHarness(t, acm, acmPCA)}}
}

func (l *acmLab) acm(op string, input any) reply {
	l.t.Helper()
	return l.json1("acm", op, input)
}

func (l *acmLab) acmOK(op string, input any) map[string]any {
	l.t.Helper()
	out := l.acm(op, input)
	expect(l.t, out, 200, "")
	return out.body
}

// activeRoot returns an ACTIVE root authority.
func (l *acmLab) activeRoot() string {
	l.t.Helper()
	arn, _, _ := l.root("RSA_2048", pcaRSA, "Lab Root")
	return arn
}

func (l *acmLab) request(authority string, extra map[string]any) string {
	l.t.Helper()
	input := map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": authority}
	for k, v := range extra {
		input[k] = v
	}
	return str(l.acmOK("RequestCertificate", input)["CertificateArn"])
}

func (l *acmLab) describeCertificate(arn string) map[string]any {
	l.t.Helper()
	return l.acmOK("DescribeCertificate", map[string]any{"CertificateArn": arn})["Certificate"].(map[string]any)
}

// state renders every row a certificate request could change.
func (l *acmLab) state() string {
	l.t.Helper()
	return fmt.Sprintf("resources=%d certificates=%d sequence=%s", l.count("SELECT count(*) FROM aws_catalog_resources WHERE service='acm'"),
		l.count("SELECT count(*) FROM aws_acm_certificates"), l.snapshot())
}

func (l *acmLab) refusedACM(name, op string, input any, status int, code string) {
	l.t.Helper()
	before := l.state()
	out := l.acm(op, input)
	if out.status != status || out.code() != code {
		l.t.Fatalf("%s: want %d %s, got %d %s: %s", name, status, code, out.status, out.code(), out.raw)
	}
	if after := l.state(); after != before {
		l.t.Fatalf("%s: a refused %s changed stored state", name, op)
	}
}

// decryptKey reads an ENCRYPTED PRIVATE KEY with its own parser, so the
// export is checked against RFC 8018 rather than against the encoder.
func decryptKey(t *testing.T, text string, passphrase string) (crypto.Signer, error) {
	t.Helper()
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "ENCRYPTED PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		t.Fatalf("not one ENCRYPTED PRIVATE KEY block: %q", text)
	}
	var outer struct {
		Algorithm struct {
			OID    asn1.ObjectIdentifier
			Params asn1.RawValue
		}
		Data []byte
	}
	if _, err := asn1.Unmarshal(block.Bytes, &outer); err != nil {
		t.Fatal(err)
	}
	if outer.Algorithm.OID.String() != "1.2.840.113549.1.5.13" {
		t.Fatalf("not PBES2: %v", outer.Algorithm.OID)
	}
	var params struct {
		KDF struct {
			OID    asn1.ObjectIdentifier
			Params struct {
				Salt  []byte
				Count int
				Len   int
				PRF   struct {
					OID  asn1.ObjectIdentifier
					Null asn1.RawValue
				}
			}
		}
		Scheme struct {
			OID asn1.ObjectIdentifier
			IV  []byte
		}
	}
	if _, err := asn1.Unmarshal(outer.Algorithm.Params.FullBytes, &params); err != nil {
		t.Fatal(err)
	}
	if params.KDF.OID.String() != "1.2.840.113549.1.5.12" || params.KDF.Params.PRF.OID.String() != "1.2.840.113549.2.9" || params.Scheme.OID.String() != "2.16.840.1.101.3.4.1.42" {
		t.Fatalf("unexpected PBES2 algorithms: %+v", params)
	}
	secret, err := pbkdf2.Key(sha256.New, passphrase, params.KDF.Params.Salt, params.KDF.Params.Count, params.KDF.Params.Len)
	if err != nil {
		t.Fatal(err)
	}
	cipherBlock, err := aes.NewCipher(secret)
	if err != nil {
		t.Fatal(err)
	}
	if len(outer.Data)%aes.BlockSize != 0 {
		t.Fatal("ciphertext is not block aligned")
	}
	plain := make([]byte, len(outer.Data))
	cipher.NewCBCDecrypter(cipherBlock, params.Scheme.IV).CryptBlocks(plain, outer.Data)
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || !bytes.Equal(plain[len(plain)-pad:], bytes.Repeat([]byte{byte(pad)}, pad)) {
		return nil, fmt.Errorf("bad padding")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(plain[:len(plain)-pad])
	if err != nil {
		return nil, err
	}
	return parsed.(crypto.Signer), nil
}

func TestACMPrivateCertificateIsSignedByTheLocalAuthority(t *testing.T) {
	l := newACMLab(t)
	authority, root, rootText := l.root("RSA_2048", pcaRSA, "Lab Root RSA")
	arn := l.request(authority, map[string]any{"SubjectAlternativeNames": []string{"api.lab.example", "www.lab.example"},
		"Tags": []map[string]string{{"Key": "team", "Value": "blue"}}})
	detail := l.describeCertificate(arn)
	for member, want := range map[string]string{"Status": "ISSUED", "Type": "PRIVATE", "CertificateAuthorityArn": authority, "DomainName": "www.lab.example",
		"KeyAlgorithm": "RSA_2048", "SignatureAlgorithm": "SHA256WITHRSA", "RenewalEligibility": "INELIGIBLE"} {
		if str(detail[member]) != want {
			t.Fatalf("%s = %v, want %s: %v", member, detail[member], want, detail)
		}
	}
	if _, present := detail["Options"]; present {
		t.Fatalf("a private certificate carries no public options: %v", detail)
	}
	if _, present := detail["DomainValidationOptions"]; present {
		t.Fatal("a private certificate needs no domain validation")
	}
	body := l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})
	leaf := pcaOne(t, strings.TrimSuffix(str(body["Certificate"]), "\n"))
	if str(body["CertificateChain"]) != rootText+"\n" || !strings.HasSuffix(str(body["Certificate"]), "-----END CERTIFICATE-----\n") {
		t.Fatalf("the chain is the authority certificate: %q", body["CertificateChain"])
	}
	if err := l.verify(leaf, root); err != nil {
		t.Fatal(err)
	}
	if leaf.Subject.CommonName != "www.lab.example" || strings.Join(leaf.DNSNames, ",") != "www.lab.example,api.lab.example" {
		t.Fatalf("names: %v %v", leaf.Subject, leaf.DNSNames)
	}
	if leaf.NotAfter.Sub(leaf.NotBefore) != acmPrivateValidity+pcaBackdate {
		t.Fatalf("validity %v", leaf.NotAfter.Sub(leaf.NotBefore))
	}
	if got := fmt.Sprint(detail["Serial"]); got != acmSerial(leaf) {
		t.Fatalf("serial %s, want %s", got, acmSerial(leaf))
	}
	tags := l.acmOK("ListTagsForCertificate", map[string]any{"CertificateArn": arn})["Tags"].([]any)
	if len(tags) != 1 {
		t.Fatalf("tags %v", tags)
	}
	// The stored key is the one the certificate certifies.
	var pkcs8 []byte
	if err := l.db.QueryRow("SELECT pkcs8 FROM aws_acm_certificates WHERE arn=?", arn).Scan(&pkcs8); err != nil {
		t.Fatal(err)
	}
	stored, err := x509.ParsePKCS8PrivateKey(pkcs8)
	if err != nil || !pcaSameKey(stored.(crypto.Signer).Public(), leaf.PublicKey) {
		t.Fatalf("stored key does not match the certificate: %v", err)
	}
	// Two requests never share a key or a serial number.
	other := l.request(authority, nil)
	if other == arn || l.count("SELECT count(DISTINCT pkcs8) FROM aws_acm_certificates") != 2 {
		t.Fatal("each certificate has its own key")
	}
	l.acmOK("DeleteCertificate", map[string]any{"CertificateArn": arn})
	if l.count("SELECT count(*) FROM aws_acm_certificates WHERE arn=?", arn) != 0 {
		t.Fatal("deleting a certificate must delete its key")
	}
	expect(t, l.acm("GetCertificate", map[string]any{"CertificateArn": arn}), 400, "ResourceNotFoundException")
}

func TestACMSubordinateAuthorityChainIsReturned(t *testing.T) {
	l := newACMLab(t)
	root, _, rootText := l.root("RSA_2048", pcaRSA, "Lab Root")
	sub, subCert, subText := l.subordinate(root, pcaRSA, "RSA_2048", pcaRSA, "Lab Sub")
	arn := l.request(sub, nil)
	body := l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})
	if want := strings.TrimSpace(subText) + "\n" + strings.TrimSpace(rootText); strings.TrimSpace(str(body["CertificateChain"])) != want {
		t.Fatalf("chain\n%s\nwant\n%s", body["CertificateChain"], want)
	}
	leaf := pcaOne(t, strings.TrimSuffix(str(body["Certificate"]), "\n"))
	if err := leaf.CheckSignatureFrom(subCert); err != nil {
		t.Fatal(err)
	}
}

func TestACMExportEncryptsTheKeyWithThePassphrase(t *testing.T) {
	l := newACMLab(t)
	authority, root, _ := l.root("EC_prime256v1", pcaEC, "Lab Root")
	arn := l.request(authority, map[string]any{"KeyAlgorithm": "EC_prime256v1"})
	out := l.acmOK("ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("correct horse")})
	leaf := pcaOne(t, strings.TrimSuffix(str(out["Certificate"]), "\n"))
	if err := l.verify(leaf, root); err != nil {
		t.Fatal(err)
	}
	if len(pcaCertificates(t, str(out["CertificateChain"]))) != 1 {
		t.Fatal("the chain does not contain the exported certificate")
	}
	text := str(out["PrivateKey"])
	if strings.Contains(text, "BEGIN PRIVATE KEY") || !strings.HasPrefix(text, "-----BEGIN ENCRYPTED PRIVATE KEY-----") {
		t.Fatalf("the key must be encrypted PKCS #8: %q", text)
	}
	if !strings.HasSuffix(text, "-----END ENCRYPTED PRIVATE KEY-----\n") {
		t.Fatalf("the key PEM must end in a newline, as the official export guide concatenates it: %q", text[max(0, len(text)-40):])
	}
	key, err := decryptKey(t, text, "correct horse")
	if err != nil || !pcaSameKey(key.Public(), leaf.PublicKey) {
		t.Fatalf("the passphrase must decrypt the key of the certificate: %v", err)
	}
	if wrong, err := decryptKey(t, text, "wrong horse"); err == nil && wrong != nil {
		t.Fatal("a wrong passphrase must not decrypt the key")
	}
	if again := str(l.acmOK("ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("correct horse")})["PrivateKey"]); again == text {
		t.Fatal("each export uses a fresh salt and IV")
	}
	for _, passphrase := range []string{"abc", "has#hash", "has$dollar", "has%percent", "café au lait"} {
		l.refusedACM(passphrase, "ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte(passphrase)}, 400, "ValidationException")
	}
}

func TestACMPublicCertificateStaysPendingValidation(t *testing.T) {
	l := newACMLab(t)
	arn := str(l.acmOK("RequestCertificate", map[string]any{"DomainName": "public.lab.example"})["CertificateArn"])
	detail := l.describeCertificate(arn)
	if detail["Status"] != "PENDING_VALIDATION" || detail["Type"] != "AMAZON_ISSUED" {
		t.Fatalf("%v", detail)
	}
	for _, op := range []string{"GetCertificate", "ExportCertificate"} {
		input := map[string]any{"CertificateArn": arn}
		if op == "ExportCertificate" {
			input["Passphrase"] = []byte("passphrase")
		}
		l.refusedACM(op, op, input, 400, "RequestInProgressException")
	}
	if l.count("SELECT count(*) FROM aws_acm_certificates") != 0 {
		t.Fatal("a pending public certificate has no key and no certificate")
	}
	l.acmOK("UpdateCertificateOptions", map[string]any{"CertificateArn": arn, "Options": map[string]any{"CertificateTransparencyLoggingPreference": "DISABLED"}})
}

// A public certificate is issued by the local test CA, and only while the
// exact CNAME record of every domain exists. Its key leaves the simulator only
// through an export that the request opted in to.
func TestACMPublicCertificateNeedsTheExactRecords(t *testing.T) {
	l := newACMLab(t)
	zone := map[string]string{}
	l.engine.cfg.PublicCNAME = func(_ context.Context, _ *sql.Tx, name string) (string, error) { return zone[name], nil }
	request := func(extra map[string]any) string {
		input := map[string]any{"DomainName": "example.com", "SubjectAlternativeNames": []string{"*.example.com", "www.example.com"}}
		for k, v := range extra {
			input[k] = v
		}
		return str(l.acmOK("RequestCertificate", input)["CertificateArn"])
	}
	open := request(map[string]any{"ValidationMethod": "DNS", "Options": map[string]any{"Export": "ENABLED"}})
	closed := request(map[string]any{"ValidationMethod": "DNS", "KeyAlgorithm": "EC_prime256v1"})
	mail := request(nil)
	statuses := func(arn string) (certificate string, domains []string, records []map[string]any) {
		detail := l.describeCertificate(arn)
		for _, item := range detail["DomainValidationOptions"].([]any) {
			record, _ := item.(map[string]any)["ResourceRecord"].(map[string]any)
			domains, records = append(domains, str(item.(map[string]any)["ValidationStatus"])), append(records, record)
		}
		return str(detail["Status"]), domains, records
	}
	expectState := func(step, arn, certificate, domains string) {
		t.Helper()
		if got, each, _ := statuses(arn); got != certificate || strings.Join(each, " ") != domains {
			t.Fatalf("%s: want %s %s, got %s %v", step, certificate, domains, got, each)
		}
	}
	const pending = "PENDING_VALIDATION"
	_, _, records := statuses(open)
	if fmt.Sprint(records[0]) != fmt.Sprint(records[1]) || !strings.HasSuffix(str(records[2]["Name"]), ".www.example.com.") {
		t.Fatalf("a wildcard shares the record of its base domain: %v", records)
	}
	// Another value under the right name proves nothing.
	zone[str(records[0]["Name"])] = str(records[2]["Value"])
	expectState("wrong value", open, pending, pending+" "+pending+" "+pending)
	zone[str(records[0]["Name"])] = str(records[0]["Value"])
	expectState("two of three domains", open, pending, "SUCCESS SUCCESS "+pending)
	zone[str(records[2]["Name"])] = str(records[2]["Value"])
	l.policy.deny["acm:DescribeCertificate"] = true
	l.refusedACM("a denied read", "DescribeCertificate", map[string]any{"CertificateArn": open}, 403, "AccessDeniedException")
	delete(l.policy.deny, "acm:DescribeCertificate")
	expectState("all domains", open, "ISSUED", "SUCCESS SUCCESS SUCCESS")
	if listed := l.acmOK("ListCertificates", map[string]any{"CertificateStatuses": []string{"ISSUED"}, "Includes": map[string]any{"keyTypes": []string{"EC_prime256v1"}}}); len(listed["CertificateSummaryList"].([]any)) != 1 {
		t.Fatalf("a list also validates: %v", listed)
	}

	for arn, family := range map[string]string{open: "RSA", closed: "ECDSA"} {
		got := l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})
		leaf, root := pcaCertificates(t, str(got["Certificate"]))[0], pcaCertificates(t, str(got["CertificateChain"]))[0]
		roots := x509.NewCertPool()
		roots.AddCert(root)
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "shop.example.com", CurrentTime: l.now}); err != nil {
			t.Fatal(err)
		}
		issuer := "CN=Local simulator test CA " + family + " (not publicly trusted),O=TenkaCloudSimulator"
		if l.describeCertificate(arn)["Issuer"] != issuer || root.Subject.String() != issuer || leaf.NotAfter.Sub(l.now) != 198*24*time.Hour {
			t.Fatalf("issuer %q, root %q, until %v", leaf.Issuer, root.Subject, leaf.NotAfter)
		}
	}
	export := func(arn string) map[string]any {
		return map[string]any{"CertificateArn": arn, "Passphrase": []byte("passphrase")}
	}
	exported := l.acmOK("ExportCertificate", export(open))
	key, err := decryptKey(t, str(exported["PrivateKey"]), "passphrase")
	if err != nil || !pcaSameKey(key.Public(), pcaCertificates(t, str(exported["Certificate"]))[0].PublicKey) {
		t.Fatalf("the export holds the key of the certificate: %v", err)
	}
	l.refusedACM("no opt-in", "ExportCertificate", export(closed), 400, "ValidationException")
	l.refusedACM("a later opt-in", "UpdateCertificateOptions", map[string]any{"CertificateArn": closed, "Options": map[string]any{"Export": "ENABLED"}}, 400, "InvalidStateException")

	expectState("no email is sent", mail, pending, pending+" "+pending+" "+pending)
	l.now = l.now.Add(72 * time.Hour)
	expectState("after 72 hours", mail, "VALIDATION_TIMED_OUT", "FAILED FAILED FAILED")
	expectState("an issued certificate", open, "ISSUED", "SUCCESS SUCCESS SUCCESS")
}

func TestACMRequestRefusalsChangeNothing(t *testing.T) {
	l := newACMLab(t)
	active := l.activeRoot()
	pending := l.create("ROOT", "EC_prime256v1", pcaEC, "Pending")
	disabled := l.activeRoot()
	l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": disabled, "Status": "DISABLED"})
	legacy := "arn:aws:acm-pca:us-east-1:000000000000:certificate-authority/11111111-2222-4333-8444-555555555555"
	l.exec("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('acm-pca','us-east-1','certificateAuthority','','11111111-2222-4333-8444-555555555555','legacy',?,?,'{}',900,1)",
		legacy, `{"Arn":"`+legacy+`","Status":"ACTIVE","Type":"ROOT"}`)
	cases := []struct {
		name  string
		input map[string]any
		code  string
	}{
		{"missing authority", map[string]any{"CertificateAuthorityArn": strings.Replace(active, active[len(active)-36:], "99999999-2222-4333-8444-555555555555", 1)}, "InvalidArnException"},
		{"pending authority", map[string]any{"CertificateAuthorityArn": pending}, "InvalidParameterException"},
		{"disabled authority", map[string]any{"CertificateAuthorityArn": disabled}, "InvalidParameterException"},
		{"authority without key", map[string]any{"CertificateAuthorityArn": legacy}, "InvalidParameterException"},
		{"imported-only key algorithm", map[string]any{"CertificateAuthorityArn": active, "KeyAlgorithm": "RSA_4096"}, "InvalidParameterException"},
		{"options on a private certificate", map[string]any{"CertificateAuthorityArn": active, "Options": map[string]any{"Export": "ENABLED"}}, "InvalidParameterException"},
		{"domain validation options", map[string]any{"DomainValidationOptions": []map[string]any{{"DomainName": "www.lab.example", "ValidationDomain": "lab.example"}}}, "InvalidParameterException"},
		{"validation method", map[string]any{"ValidationMethod": "HTTP"}, "InvalidParameterException"},
		{"managed by", map[string]any{"ManagedBy": "CLOUDFRONT"}, "InvalidParameterException"},
	}
	for _, c := range cases {
		input := map[string]any{"DomainName": "www.lab.example"}
		for k, v := range c.input {
			input[k] = v
		}
		l.refusedACM(c.name, "RequestCertificate", input, 400, c.code)
	}
	// An ACTIVE authority in another Region is not found.
	tokyo := str(l.in("ap-northeast-1", "CreateCertificateAuthority", map[string]any{"CertificateAuthorityType": "ROOT", "CertificateAuthorityConfiguration": map[string]any{
		"KeyAlgorithm": "RSA_2048", "SigningAlgorithm": pcaRSA, "Subject": map[string]any{"CommonName": "Tokyo"}}}).body["CertificateAuthorityArn"])
	csr := str(l.in("ap-northeast-1", "GetCertificateAuthorityCsr", map[string]any{"CertificateAuthorityArn": tokyo}).body["Csr"])
	issued := str(l.in("ap-northeast-1", "IssueCertificate", pcaIssueInput(tokyo, csr, pcaRSA, pcaRootTemplate, pcaDays(3650))).body["CertificateArn"])
	text := str(l.in("ap-northeast-1", "GetCertificate", map[string]any{"CertificateAuthorityArn": tokyo, "CertificateArn": issued}).body["Certificate"])
	expect(t, l.in("ap-northeast-1", "ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": tokyo, "Certificate": []byte(text)}), 200, "")
	if l.in("ap-northeast-1", "DescribeCertificateAuthority", map[string]any{"CertificateAuthorityArn": tokyo}).body["CertificateAuthority"].(map[string]any)["Status"] != "ACTIVE" {
		t.Fatal("the authority in the other Region must be ACTIVE")
	}
	l.refusedACM("other region", "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": tokyo}, 400, "InvalidArnException")
}

func TestACMPrivateKeyFamilyMustMatchTheAuthority(t *testing.T) {
	l := newACMLab(t)
	rsaCA := l.activeRoot()
	ecCA, _, _ := l.root("EC_prime256v1", pcaEC, "Lab EC Root")
	for _, c := range []struct{ authority, algorithm string }{{rsaCA, "EC_prime256v1"}, {rsaCA, "EC_secp384r1"}, {ecCA, "RSA_2048"}} {
		l.refusedACM(c.algorithm, "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": c.authority, "KeyAlgorithm": c.algorithm}, 400, "InvalidParameterException")
	}
	l.refusedACM("default key", "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": ecCA}, 400, "InvalidParameterException")
	arn := l.request(ecCA, map[string]any{"KeyAlgorithm": "EC_secp384r1"})
	if detail := l.describeCertificate(arn); detail["KeyAlgorithm"] != "EC_secp384r1" || detail["SignatureAlgorithm"] != pcaEC {
		t.Fatalf("%v", detail)
	}
}

func TestACMDomainNameBecomesTheCommonNameAndStaysWithinSixtyFourOctets(t *testing.T) {
	l := newACMLab(t)
	authority := l.activeRoot()
	long := strings.Repeat("a", 60) + ".example.com"
	l.refusedACM("long name", "RequestCertificate", map[string]any{"DomainName": long, "CertificateAuthorityArn": authority}, 400, "InvalidParameterException")
	l.refusedACM("long public name", "RequestCertificate", map[string]any{"DomainName": long}, 400, "InvalidParameterException")
	l.request(authority, map[string]any{"DomainName": strings.Repeat("a", 52) + ".example.com", "SubjectAlternativeNames": []string{long}})
}

func TestACMRequestRefusesAnAuthorityThatExpiresBeforeTheCertificate(t *testing.T) {
	l := newACMLab(t)
	authority := l.create("ROOT", "RSA_2048", pcaRSA, "Short Root")
	issued := l.issue(authority, l.csr(authority), pcaRSA, pcaRootTemplate, 30)
	_, text, _ := l.get(authority, issued)
	l.ok("ImportCertificateAuthorityCertificate", map[string]any{"CertificateAuthorityArn": authority, "Certificate": []byte(text)})
	l.refusedACM("short authority", "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": authority}, 400, "InvalidParameterException")
}

func TestACMRequestAuthorizationPrecedesLookup(t *testing.T) {
	l := newACMLab(t)
	active := l.activeRoot()
	for _, op := range []string{"RequestCertificate"} {
		l.policy.deny["acm:"+op] = true
		for _, authority := range []string{active, strings.Replace(active, active[len(active)-36:], "99999999-2222-4333-8444-555555555555", 1)} {
			l.refusedACM(op, op, map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": authority}, 403, "AccessDeniedException")
		}
		delete(l.policy.deny, "acm:"+op)
	}
	arn := l.request(active, nil)
	for op, input := range map[string]map[string]any{
		"GetCertificate": {"CertificateArn": arn}, "ExportCertificate": {"CertificateArn": arn, "Passphrase": []byte("passphrase")},
		"RemoveTagsFromCertificate": {"CertificateArn": arn, "Tags": []map[string]string{{"Key": "a"}}},
	} {
		l.policy.deny["acm:"+op] = true
		l.refusedACM(op, op, input, 403, "AccessDeniedException")
		delete(l.policy.deny, "acm:"+op)
	}
	l.policy.deny["acm:ImportCertificate"] = true
	l.refusedACM("import", "ImportCertificate", map[string]any{"Certificate": []byte("x"), "PrivateKey": []byte("x")}, 403, "AccessDeniedException")
}

// acmImportable builds a self-signed or CA-signed certificate with its key.
type acmImportable struct {
	key         crypto.Signer
	certificate *x509.Certificate
	text        string
	keyText     string
}

func (l *acmLab) importable(t *testing.T, key crypto.Signer, change func(*x509.Certificate), issuer *acmImportable) *acmImportable {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "imported.lab.example", Organization: []string{"Lab"}},
		DNSNames: []string{"imported.lab.example", "alt.lab.example"}, NotBefore: l.now.Add(-time.Hour), NotAfter: l.now.Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if change != nil {
		change(template)
	}
	parent, signer := template, key
	if issuer != nil {
		parent, signer = issuer.certificate, issuer.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key.Public(), signer)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &acmImportable{key: key, certificate: certificate, text: pcaEncode("CERTIFICATE", der), keyText: pcaEncode("PRIVATE KEY", pkcs8)}
}

func ecKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestACMImportStoresTheCertificateAndItsKey(t *testing.T) {
	l := newACMLab(t)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	authority := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Import Root"}
		c.IsCA, c.KeyUsage, c.ExtKeyUsage, c.DNSNames = true, x509.KeyUsageCertSign, nil, nil
	}, nil)
	rsaAuthority := l.importable(t, rsaKey, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Import RSA Root"}
		c.IsCA, c.KeyUsage, c.ExtKeyUsage, c.DNSNames = true, x509.KeyUsageCertSign, nil, nil
	}, nil)
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]crypto.Signer{"rsa": leafKey, "p256": ecKey(t, elliptic.P256()), "p384": ecKey(t, elliptic.P384()), "p521": ecKey(t, elliptic.P521())} {
		signer := authority
		if name == "rsa" {
			signer = rsaAuthority
		}
		leaf := l.importable(t, key, nil, signer)
		arn := str(l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(leaf.text), "PrivateKey": []byte(leaf.keyText), "CertificateChain": []byte(signer.text),
			"Tags": []map[string]string{{"Key": "name", "Value": name}}})["CertificateArn"])
		detail := l.describeCertificate(arn)
		if detail["Status"] != "ISSUED" || detail["Type"] != "IMPORTED" || detail["DomainName"] != "imported.lab.example" || detail["RenewalEligibility"] != "INELIGIBLE" {
			t.Fatalf("%s: %v", name, detail)
		}
		want := map[string]string{"rsa": "RSA_2048", "p256": "EC_prime256v1", "p384": "EC_secp384r1", "p521": "EC_secp521r1"}[name]
		if detail["KeyAlgorithm"] != want || detail["ImportedAt"] == nil || detail["IssuedAt"] != nil || detail["Serial"] != acmSerial(leaf.certificate) {
			t.Fatalf("%s: %v", name, detail)
		}
		if usages := fmt.Sprint(detail["KeyUsages"], detail["ExtendedKeyUsages"]); !strings.Contains(usages, "DIGITAL_SIGNATURE") || !strings.Contains(usages, "TLS_WEB_SERVER_AUTHENTICATION") {
			t.Fatalf("%s: %s", name, usages)
		}
		got := l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})
		if strings.TrimSpace(str(got["Certificate"])) != strings.TrimSpace(leaf.text) || strings.TrimSpace(str(got["CertificateChain"])) != strings.TrimSpace(signer.text) {
			t.Fatalf("%s: GetCertificate must return what was imported", name)
		}
		l.refusedACM(name, "ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("passphrase")}, 400, "ValidationException")
		l.refusedACM(name, "UpdateCertificateOptions", map[string]any{"CertificateArn": arn, "Options": map[string]any{"CertificateTransparencyLoggingPreference": "ENABLED"}}, 400, "InvalidStateException")
	}
	// ListCertificates reports every stored certificate.
	if def := l.acmOK("ListCertificates", map[string]any{})["CertificateSummaryList"].([]any); len(def) != 1 {
		t.Fatalf("the default lists the one RSA_2048 certificate: %v", def)
	} else if list := l.acmOK("ListCertificates", map[string]any{"Includes": map[string]any{"keyTypes": []string{"RSA_2048", "EC_prime256v1", "EC_secp384r1", "EC_secp521r1"}}})["CertificateSummaryList"].([]any); len(list) != 4 {
		t.Fatalf("%v", list)
	} else if summary := list[0].(map[string]any); fmt.Sprint(summary["KeyUsages"]) != "[DIGITAL_SIGNATURE KEY_ENCIPHERMENT]" || fmt.Sprint(summary["ExtendedKeyUsages"]) != "[TLS_WEB_SERVER_AUTHENTICATION]" {
		t.Fatalf("the summary lists usage names: %v", summary)
	}
	// The private key is stored as PKCS #8 whatever its PEM form.
	pkcs1 := l.importable(t, rsaKey, nil, nil)
	pkcs1.keyText = pcaEncode("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey))
	l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(pkcs1.text), "PrivateKey": []byte(pkcs1.keyText)})
	ecDER, _ := x509.MarshalECPrivateKey(ecKey(t, elliptic.P256()))
	_ = ecDER
	selfSigned := l.importable(t, ecKey(t, elliptic.P256()), nil, nil)
	sec1, _ := x509.MarshalECPrivateKey(selfSigned.key.(*ecdsa.PrivateKey))
	selfSigned.keyText = pcaEncode("EC PRIVATE KEY", sec1)
	arn := str(l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(selfSigned.text), "PrivateKey": []byte(selfSigned.keyText)})["CertificateArn"])
	if got := l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn}); got["CertificateChain"] != nil {
		t.Fatalf("no chain was imported: %v", got)
	}
	l.acmOK("DeleteCertificate", map[string]any{"CertificateArn": arn})
	if l.count("SELECT count(*) FROM aws_acm_certificates WHERE arn=?", arn) != 0 {
		t.Fatal("deleting an imported certificate must delete its key")
	}
}

func TestACMImportRefusalsChangeNothing(t *testing.T) {
	l := newACMLab(t)
	good := l.importable(t, ecKey(t, elliptic.P256()), nil, nil)
	other := l.importable(t, ecKey(t, elliptic.P256()), nil, nil)
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	edCert := l.importable(t, ed, nil, nil)
	weak, err := rsa.GenerateKey(rand.Reader, 2560)
	if err != nil {
		t.Fatal(err)
	}
	weakCert := l.importable(t, weak, nil, nil)
	expired := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.NotAfter = l.now.Add(-time.Minute) }, nil)
	future := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.NotBefore = l.now.Add(time.Minute) }, nil)
	nameless := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.Subject, c.DNSNames = pkix.Name{Organization: []string{"x"}}, nil }, nil)
	authority := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.IsCA, c.KeyUsage = true, x509.KeyUsageCertSign }, nil)
	stranger := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.IsCA, c.KeyUsage = true, x509.KeyUsageCertSign }, nil)
	signed := l.importable(t, ecKey(t, elliptic.P256()), nil, authority)
	encrypted := pcaEncode("ENCRYPTED PRIVATE KEY", []byte("x"))
	legacy := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Headers: map[string]string{"Proc-Type": "4,ENCRYPTED"}, Bytes: []byte("x")}))
	cases := []struct {
		name  string
		input map[string]any
	}{
		{"reimport", map[string]any{"CertificateArn": "arn:aws:acm:us-east-1:000000000000:certificate/0f1e2d3c-aaaa-4bbb-8ccc-111122223333", "Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText)}},
		{"not pem", map[string]any{"Certificate": []byte("junk"), "PrivateKey": []byte(good.keyText)}},
		{"two certificates", map[string]any{"Certificate": []byte(good.text + other.text), "PrivateKey": []byte(good.keyText)}},
		{"key of another certificate", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(other.keyText)}},
		{"encrypted key", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(encrypted)}},
		{"legacy encrypted key", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(legacy)}},
		{"certificate as key", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.text)}},
		{"two keys", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText + good.keyText)}},
		{"junk key", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(pcaEncode("PRIVATE KEY", []byte("junk")))}},
		{"ed25519", map[string]any{"Certificate": []byte(edCert.text), "PrivateKey": []byte(edCert.keyText)}},
		{"rsa 2560", map[string]any{"Certificate": []byte(weakCert.text), "PrivateKey": []byte(weakCert.keyText)}},
		{"expired", map[string]any{"Certificate": []byte(expired.text), "PrivateKey": []byte(expired.keyText)}},
		{"not yet valid", map[string]any{"Certificate": []byte(future.text), "PrivateKey": []byte(future.keyText)}},
		{"no name", map[string]any{"Certificate": []byte(nameless.text), "PrivateKey": []byte(nameless.keyText)}},
		{"chain of a stranger", map[string]any{"Certificate": []byte(signed.text), "PrivateKey": []byte(signed.keyText), "CertificateChain": []byte(stranger.text)}},
		{"chain that is not pem", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText), "CertificateChain": []byte("junk")}},
		{"chain too long", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText), "CertificateChain": []byte(strings.Repeat(authority.text, maxACMChainCertificates+1))}},
	}
	for _, c := range cases {
		l.refusedACM(c.name, "ImportCertificate", c.input, 400, "InvalidParameterException")
		if strings.Contains(c.name, "encrypted") && !strings.Contains(l.acm("ImportCertificate", c.input).raw, "unencrypted") {
			t.Fatalf("%s: the refusal must say the key has to be unencrypted", c.name)
		}
	}
	// A certificate whose issuer name is empty is refused.
	noIssuer := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.Subject = pkix.Name{}; c.DNSNames = []string{"x.lab.example"} }, nil)
	l.refusedACM("empty issuer", "ImportCertificate", map[string]any{"Certificate": []byte(noIssuer.text), "PrivateKey": []byte(noIssuer.keyText)}, 400, "InvalidParameterException")
	// The tag limit and the certificate limit are enforced.
	tags := []map[string]string{}
	for i := 0; i < 51; i++ {
		tags = append(tags, map[string]string{"Key": fmt.Sprint("k", i), "Value": "v"})
	}
	if out := l.acm("ImportCertificate", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText), "Tags": tags}); out.status != 400 {
		t.Fatalf("%d %s", out.status, out.raw)
	}
	// Every refusal above changed nothing, so the good certificate imports once.
	l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText)})
	if l.count("SELECT count(*) FROM aws_acm_certificates") != 1 {
		t.Fatal("only the good certificate is stored")
	}
}

func TestACMCertificateLimitIsEnforcedOnImport(t *testing.T) {
	l := newACMLab(t)
	good := l.importable(t, ecKey(t, elliptic.P256()), nil, nil)
	for i := 0; i < 100; i++ {
		l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText)})
	}
	l.refusedACM("limit", "ImportCertificate", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText)}, 400, "LimitExceededException")
}

func TestACMRemoveTagsRemovesByKeyOrMatchingValue(t *testing.T) {
	l := newACMLab(t)
	arn := l.request(l.activeRoot(), map[string]any{"Tags": []map[string]string{{"Key": "a", "Value": "1"}, {"Key": "b", "Value": "2"}, {"Key": "c", "Value": "3"}}})
	l.acmOK("RemoveTagsFromCertificate", map[string]any{"CertificateArn": arn, "Tags": []map[string]string{{"Key": "a"}, {"Key": "b", "Value": "other"}, {"Key": "c", "Value": "3"}, {"Key": "missing"}}})
	tags := l.acmOK("ListTagsForCertificate", map[string]any{"CertificateArn": arn})["Tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["Key"] != "b" {
		t.Fatalf("%v", tags)
	}
	l.acmOK("RemoveTagsFromCertificate", map[string]any{"CertificateArn": arn, "Tags": []map[string]string{{"Key": "missing"}}})
	expect(t, l.acm("RemoveTagsFromCertificate", map[string]any{"CertificateArn": arn + "x", "Tags": []map[string]string{{"Key": "a"}}}), 400, "ResourceNotFoundException")
}

func TestACMRefusesIdempotencyTokensAndUnsupportedOperations(t *testing.T) {
	l := newACMLab(t)
	for _, op := range []string{"ResendValidationEmail"} {
		expect(t, l.acm(op, map[string]any{"CertificateArn": "arn:aws:acm:us-east-1:000000000000:certificate/0f1e2d3c-aaaa-4bbb-8ccc-111122223333"}), 501, "UnknownOperationException")
	}
	authority := l.activeRoot()
	l.refusedACM("token", "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": authority, "IdempotencyToken": "token1"}, 400, "InvalidParameterException")
}

func TestACMStorageFailuresLeaveNoCertificate(t *testing.T) {
	l := newACMLab(t)
	authority := l.activeRoot()
	good := l.importable(t, ecKey(t, elliptic.P256()), nil, nil)
	inject(t, l.db, "CREATE TRIGGER acm_fail BEFORE INSERT ON aws_acm_certificates BEGIN SELECT RAISE(ABORT, 'disk'); END")
	l.refusedACM("request", "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": authority}, 500, "InternalFailure")
	l.refusedACM("import", "ImportCertificate", map[string]any{"Certificate": []byte(good.text), "PrivateKey": []byte(good.keyText)}, 500, "InternalFailure")
}

func TestACMDamagedStoredCertificateIsReported(t *testing.T) {
	l := newACMLab(t)
	arn := l.request(l.activeRoot(), nil)
	l.exec("DELETE FROM aws_acm_certificates WHERE arn=?", arn)
	out := l.acm("GetCertificate", map[string]any{"CertificateArn": arn})
	if out.status != 500 {
		t.Fatalf("%d %s", out.status, out.raw)
	}
}

func TestACMCertificatesSurviveARestart(t *testing.T) {
	l := newACMLab(t)
	authority := l.activeRoot()
	arn := l.request(authority, nil)
	before := l.acmOK("ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("passphrase")})
	engine, err := New(l.db, l.engine.cfg, []*Service{acm, acmPCA})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	after := l.acmOK("ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("passphrase")})
	if after["Certificate"] != before["Certificate"] || after["CertificateChain"] != before["CertificateChain"] {
		t.Fatal("the certificate must survive a restart")
	}
	if _, err := decryptKey(t, str(after["PrivateKey"]), "passphrase"); err != nil {
		t.Fatal(err)
	}
	if l.count("SELECT count(*) FROM aws_catalog_resources WHERE service='acm'") != 1 {
		t.Fatal("starting the engine must store no certificate row")
	}
}

func TestACMDeletingTheAuthorityKeepsIssuedCertificates(t *testing.T) {
	l := newACMLab(t)
	authority := l.activeRoot()
	arn := l.request(authority, nil)
	l.ok("UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": authority, "Status": "DISABLED"})
	l.ok("DeleteCertificateAuthority", map[string]any{"CertificateAuthorityArn": authority})
	l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})
	l.refusedACM("deleted authority", "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": authority}, 400, "InvalidArnException")
}

func TestACMImportNamesTheCertificateFromItsContents(t *testing.T) {
	l := newACMLab(t)
	authority := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "Name Root"}
		c.IsCA, c.KeyUsage, c.ExtKeyUsage, c.DNSNames = true, x509.KeyUsageCertSign, nil, nil
	}, nil)
	leaf := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) {
		c.Subject, c.DNSNames, c.SerialNumber = pkix.Name{}, []string{"only-san.lab.example"}, big.NewInt(0x123)
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		c.UnknownExtKeyUsage = []asn1.ObjectIdentifier{{1, 2, 3, 4}}
	}, authority)
	arn := str(l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(leaf.text), "PrivateKey": []byte(leaf.keyText), "CertificateChain": []byte(authority.text)})["CertificateArn"])
	detail := l.describeCertificate(arn)
	if detail["DomainName"] != "only-san.lab.example" || detail["Serial"] != "01:23" {
		t.Fatalf("%v", detail)
	}
	if fmt.Sprint(detail["ExtendedKeyUsages"]) != "[map[Name:TLS_WEB_CLIENT_AUTHENTICATION OID:1.3.6.1.5.5.7.3.2] map[Name:CUSTOM OID:1.2.3.4]]" {
		t.Fatalf("%v", detail["ExtendedKeyUsages"])
	}
}

func TestACMRequestReportsDamagedAuthorityState(t *testing.T) {
	l := newACMLab(t)
	root := l.activeRoot()
	for name, statement := range map[string]string{
		"key":         "UPDATE aws_pca_keys SET pkcs8=x'00' WHERE ca_arn=?",
		"certificate": "DELETE FROM aws_pca_authority_certificates WHERE ca_arn=?",
		"chain":       "UPDATE aws_pca_authority_certificates SET chain='junk' WHERE ca_arn=?",
	} {
		sub, _, _ := l.subordinate(root, pcaRSA, "RSA_2048", pcaRSA, "Sub "+name)
		l.exec(statement, sub)
		l.refusedACM(name, "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": sub}, 500, "InternalFailure")
	}
}

func TestACMRequestRefusesWhenTheAuthorityChangesBeforeCommit(t *testing.T) {
	l := newACMLab(t)
	authority := l.activeRoot()
	// The trigger changes the authority row inside the request's own transaction.
	inject(t, l.db, "CREATE TRIGGER acm_race AFTER INSERT ON aws_catalog_resources WHEN NEW.service='acm' BEGIN UPDATE aws_catalog_resources SET generation=generation+1 WHERE service='acm-pca'; END")
	l.refusedACM("changed authority", "RequestCertificate", map[string]any{"DomainName": "www.lab.example", "CertificateAuthorityArn": authority}, 400, "InvalidParameterException")
}

func TestACMImportRefusesAlgorithmFamiliesThatDiffer(t *testing.T) {
	l := newACMLab(t)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaCA := l.importable(t, rsaKey, func(c *x509.Certificate) {
		c.Subject = pkix.Name{CommonName: "RSA Root"}
		c.IsCA, c.KeyUsage, c.ExtKeyUsage, c.DNSNames = true, x509.KeyUsageCertSign, nil, nil
	}, nil)
	ecLeaf := l.importable(t, ecKey(t, elliptic.P256()), nil, rsaCA)
	rsaLeaf := l.importable(t, func() crypto.Signer { k, _ := rsa.GenerateKey(rand.Reader, 2048); return k }(), nil, rsaCA)
	for name, chain := range map[string][]byte{"with the chain": []byte(rsaCA.text), "without a chain": nil} {
		input := map[string]any{"Certificate": []byte(ecLeaf.text), "PrivateKey": []byte(ecLeaf.keyText)}
		if chain != nil {
			input["CertificateChain"] = chain
		}
		l.refusedACM(name, "ImportCertificate", input, 400, "InvalidParameterException")
	}
	l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(rsaLeaf.text), "PrivateKey": []byte(rsaLeaf.keyText), "CertificateChain": []byte(rsaCA.text)})
	oversized := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.OCSPServer = []string{"http://" + strings.Repeat("a", 1000)} }, nil)
	l.refusedACM("ocsp", "ImportCertificate", map[string]any{"Certificate": []byte(oversized.text), "PrivateKey": []byte(oversized.keyText)}, 400, "InvalidParameterException")
	exact := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.OCSPServer = []string{"http://" + strings.Repeat("a", 993)} }, nil)
	l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(exact.text), "PrivateKey": []byte(exact.keyText)})
}

func TestACMListCertificatesDefaultsToRSAKeysAndAppliesIncludes(t *testing.T) {
	l := newACMLab(t)
	rsaCA := l.activeRoot()
	ecCA, _, _ := l.root("EC_prime256v1", pcaEC, "Lab EC Root")
	rsaCert := l.request(rsaCA, nil)
	ecCert := l.request(ecCA, map[string]any{"KeyAlgorithm": "EC_prime256v1"})
	public := str(l.acmOK("RequestCertificate", map[string]any{"DomainName": "public.lab.example"})["CertificateArn"])
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	smallCert := l.importable(t, small, nil, nil)
	rsa1024 := str(l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(smallCert.text), "PrivateKey": []byte(smallCert.keyText)})["CertificateArn"])
	listed := func(input map[string]any) string {
		arns := []string{}
		for _, item := range l.acmOK("ListCertificates", input)["CertificateSummaryList"].([]any) {
			arns = append(arns, str(item.(map[string]any)["CertificateArn"]))
		}
		return strings.Join(arns, ",")
	}
	if got := listed(map[string]any{}); got != rsaCert+","+public+","+rsa1024 {
		t.Fatalf("the default lists RSA_1024 and RSA_2048 certificates only: %s", got)
	}
	if got := listed(map[string]any{"Includes": map[string]any{"keyTypes": []string{"EC_prime256v1"}}}); got != ecCert {
		t.Fatalf("keyTypes: %s", got)
	}
	if got := listed(map[string]any{"Includes": map[string]any{"keyTypes": []string{"EC_prime256v1", "RSA_2048"}}, "CertificateStatuses": []string{"ISSUED"}}); got != rsaCert+","+ecCert {
		t.Fatalf("statuses: %s", got)
	}
	l.refusedACM("usage filter", "ListCertificates", map[string]any{"Includes": map[string]any{"keyUsage": []string{"DIGITAL_SIGNATURE"}}}, 400, "ValidationException")
	// A private certificate reports whether it has been exported.
	summary := func(arn string) map[string]any {
		for _, item := range l.acmOK("ListCertificates", map[string]any{"Includes": map[string]any{"keyTypes": []string{"RSA_2048", "EC_prime256v1"}}})["CertificateSummaryList"].([]any) {
			if str(item.(map[string]any)["CertificateArn"]) == arn {
				return item.(map[string]any)
			}
		}
		t.Fatal("not listed")
		return nil
	}
	if summary(rsaCert)["Exported"] != false || summary(public)["Exported"] != nil {
		t.Fatalf("Exported exists for private certificates only: %v %v", summary(rsaCert), summary(public))
	}
	l.acmOK("ExportCertificate", map[string]any{"CertificateArn": rsaCert, "Passphrase": []byte("tab\tallowed")})
	if summary(rsaCert)["Exported"] != true || summary(ecCert)["Exported"] != false {
		t.Fatal("an export marks only its own certificate as exported")
	}
}

// Concurrent exports of a certificate that was never exported all succeed,
// as AWS serves them: the row is read again inside the transaction, so only
// the first export records Exported and none answers ConflictException.
func TestACMConcurrentFirstExportsAllSucceed(t *testing.T) {
	l := newACMLab(t)
	arn := l.request(l.activeRoot(), nil)
	generation := func() int {
		return l.count("SELECT generation FROM aws_catalog_resources WHERE service='acm' AND arn=?", arn)
	}
	before := generation()
	const callers = 8
	start := make(chan struct{})
	replies := make(chan reply, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			replies <- l.acm("ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("passphrase")})
		}()
	}
	close(start)
	wg.Wait()
	close(replies)
	for out := range replies {
		if out.status != 200 {
			t.Fatalf("a concurrent first export failed: %d %s", out.status, out.raw)
		}
		if _, err := decryptKey(t, str(out.body["PrivateKey"]), "passphrase"); err != nil {
			t.Fatal(err)
		}
	}
	if got := generation(); got != before+1 {
		t.Fatalf("only the first export writes the row: generation %d, was %d", got, before)
	}
	for _, item := range l.acmOK("ListCertificates", map[string]any{})["CertificateSummaryList"].([]any) {
		if summary := item.(map[string]any); summary["CertificateArn"] == arn && summary["Exported"] != true {
			t.Fatalf("the certificate is not marked exported: %v", summary)
		}
	}
}

// A certificate past NotAfter reads as EXPIRED on the engine clock in
// DescribeCertificate, in ListCertificates and in its status filter, without
// a stored change. Private and imported certificates expire alike.
func TestACMCertificatePastNotAfterReadsAsExpired(t *testing.T) {
	l := newACMLab(t)
	private := l.request(l.activeRoot(), nil)
	imported := l.importable(t, ecKey(t, elliptic.P256()), func(c *x509.Certificate) { c.NotAfter = l.now.Add(2 * time.Hour) }, nil)
	importedARN := str(l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(imported.text), "PrivateKey": []byte(imported.keyText)})["CertificateArn"])
	every := map[string]any{"Includes": map[string]any{"keyTypes": []string{"RSA_2048", "EC_prime256v1"}}}
	statuses := func(filter ...string) map[string]string {
		input := map[string]any{"Includes": every["Includes"]}
		if filter != nil {
			input["CertificateStatuses"] = filter
		}
		out := map[string]string{}
		for _, item := range l.acmOK("ListCertificates", input)["CertificateSummaryList"].([]any) {
			summary := item.(map[string]any)
			out[str(summary["CertificateArn"])] = str(summary["Status"])
		}
		return out
	}
	stored := func() string {
		var documents []string
		rows, err := l.db.Query("SELECT document FROM aws_catalog_resources WHERE service='acm' ORDER BY arn")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var document string
			if err := rows.Scan(&document); err != nil {
				t.Fatal(err)
			}
			documents = append(documents, document)
		}
		return strings.Join(documents, "\n")
	}
	if got := statuses(); got[private] != "ISSUED" || got[importedARN] != "ISSUED" {
		t.Fatalf("both are issued before NotAfter: %v", got)
	}
	l.now = l.now.Add(3 * time.Hour)
	before := stored()
	if got := statuses(); got[private] != "ISSUED" || got[importedARN] != "EXPIRED" {
		t.Fatalf("the imported certificate is past NotAfter: %v", got)
	}
	if got := statuses("EXPIRED"); len(got) != 1 || got[importedARN] != "EXPIRED" {
		t.Fatalf("CertificateStatuses EXPIRED: %v", got)
	}
	if got := statuses("ISSUED"); len(got) != 1 || got[private] != "ISSUED" {
		t.Fatalf("CertificateStatuses ISSUED: %v", got)
	}
	if got := l.describeCertificate(importedARN)["Status"]; got != "EXPIRED" {
		t.Fatalf("DescribeCertificate of the imported certificate: %v", got)
	}
	l.now = l.now.Add(400 * 24 * time.Hour)
	if got := l.describeCertificate(private)["Status"]; got != "EXPIRED" {
		t.Fatalf("DescribeCertificate of the private certificate after 395 days: %v", got)
	}
	if got := statuses("EXPIRED"); len(got) != 2 {
		t.Fatalf("both have expired: %v", got)
	}
	if after := stored(); after != before {
		t.Fatal("reading an expired certificate changed its stored row")
	}
}

// restartACM starts a new engine with both services on the same database.
func (l *acmLab) restartACM() {
	l.t.Helper()
	engine, err := New(l.db, l.engine.cfg, []*Service{acm, acmPCA})
	if err != nil {
		l.t.Fatal(err)
	}
	l.engine = engine
}

func (l *acmLab) export(arn string) map[string]any {
	l.t.Helper()
	return l.acmOK("ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("passphrase")})
}

// The model: "only exported private certificates can be renewed with the
// RenewCertificate command". A renewal signs a new certificate with a new key
// from the same local authority and keeps the ARN.
func TestACMRenewCertificateReissuesAnExportedPrivateCertificate(t *testing.T) {
	l := newACMLab(t)
	authority, root, _ := l.root("RSA_2048", pcaRSA, "Lab Root")
	arn := l.request(authority, map[string]any{"SubjectAlternativeNames": []string{"api.lab.example"}})
	if got := l.describeCertificate(arn)["RenewalEligibility"]; got != "INELIGIBLE" {
		t.Fatalf("a certificate that was never exported is not eligible: %v", got)
	}
	l.refusedACM("not exported", "RenewCertificate", map[string]any{"CertificateArn": arn}, 400, "ValidationException")
	first := l.export(arn)
	firstKey, err := decryptKey(t, str(first["PrivateKey"]), "passphrase")
	if err != nil {
		t.Fatal(err)
	}
	before := l.describeCertificate(arn)
	if before["RenewalEligibility"] != "ELIGIBLE" {
		t.Fatalf("an exported private certificate is eligible: %v", before["RenewalEligibility"])
	}
	l.now = l.now.Add(30*24*time.Hour + 250*time.Millisecond)
	if out := l.acmOK("RenewCertificate", map[string]any{"CertificateArn": arn}); len(out) != 0 {
		t.Fatalf("RenewCertificate has no output: %v", out)
	}
	after := l.describeCertificate(arn)
	if after["CertificateArn"] != arn || after["Serial"] == before["Serial"] || after["Status"] != "ISSUED" || after["Type"] != "PRIVATE" {
		t.Fatalf("the renewal keeps the ARN and changes the serial: %v", after)
	}
	if after["NotBefore"] == before["NotBefore"] || after["NotAfter"] == before["NotAfter"] || after["Issuer"] != before["Issuer"] || after["DomainName"] != before["DomainName"] {
		t.Fatalf("the renewal re-signs the same names from the same authority: %v / %v", before, after)
	}
	if fmt.Sprint(after["SubjectAlternativeNames"]) != fmt.Sprint(before["SubjectAlternativeNames"]) || after["CreatedAt"] != before["CreatedAt"] {
		t.Fatalf("names and creation time are kept: %v", after)
	}
	leaf := pcaOne(t, strings.TrimSuffix(str(l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})["Certificate"]), "\n"))
	if err := l.verify(leaf, root); err != nil {
		t.Fatal(err)
	}
	if acmSerial(leaf) != after["Serial"] {
		t.Fatal("GetCertificate returns the renewed certificate")
	}
	second := l.export(arn)
	secondKey, err := decryptKey(t, str(second["PrivateKey"]), "passphrase")
	if err != nil || !pcaSameKey(secondKey.Public(), leaf.PublicKey) || pcaSameKey(secondKey.Public(), firstKey.Public()) {
		t.Fatalf("the renewed certificate has a new key that the export returns: %v", err)
	}
	// A second renewal works too, and both survive a restart.
	l.now = l.now.Add(time.Hour)
	l.acmOK("RenewCertificate", map[string]any{"CertificateArn": arn})
	third := l.describeCertificate(arn)
	l.restartACM()
	if got := l.describeCertificate(arn); got["Serial"] != third["Serial"] || got["Serial"] == after["Serial"] {
		t.Fatalf("after restart %v", got)
	}
}

func TestACMRenewRefusesIneligibleCertificatesWithoutChanges(t *testing.T) {
	l := newACMLab(t)
	authority := l.activeRoot()
	public := str(l.acmOK("RequestCertificate", map[string]any{"DomainName": "public.lab.example"})["CertificateArn"])
	l.refusedACM("public", "RenewCertificate", map[string]any{"CertificateArn": public}, 400, "RequestInProgressException")
	imported := l.importable(t, ecKey(t, elliptic.P256()), nil, nil)
	importedARN := str(l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(imported.text), "PrivateKey": []byte(imported.keyText)})["CertificateArn"])
	l.refusedACM("imported", "RenewCertificate", map[string]any{"CertificateArn": importedARN}, 400, "ValidationException")
	expired := l.request(authority, nil)
	l.export(expired)
	missing := "arn:aws:acm:us-east-1:000000000000:certificate/0f1e2d3c-aaaa-4bbb-8ccc-111122223333"
	l.refusedACM("missing", "RenewCertificate", map[string]any{"CertificateArn": missing}, 400, "ResourceNotFoundException")
	// An authority that is no longer ACTIVE cannot sign the renewal.
	l.json1("acm-pca", "UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": authority, "Status": "DISABLED"})
	// RenewCertificate models no InvalidParameterException, so the engine answers ValidationException.
	l.refusedACM("disabled authority", "RenewCertificate", map[string]any{"CertificateArn": expired}, 400, "ValidationException")
	l.json1("acm-pca", "UpdateCertificateAuthority", map[string]any{"CertificateAuthorityArn": authority, "Status": "ACTIVE"})
	// Past NotAfter the certificate reads EXPIRED and is not eligible.
	l.now = l.now.Add(acmPrivateValidity + time.Hour)
	if got := l.describeCertificate(expired)["RenewalEligibility"]; got != "INELIGIBLE" {
		t.Fatalf("an expired certificate is not eligible: %v", got)
	}
	l.refusedACM("expired", "RenewCertificate", map[string]any{"CertificateArn": expired}, 400, "ValidationException")
}

// The guide page "Revoke an AWS Certificate Manager public certificate": only
// exported certificates can be revoked, a reason is required, and revocation
// is permanent.
func TestACMRevokeCertificateIsPermanentAndNeedsAnExport(t *testing.T) {
	l := newACMLab(t)
	arn := l.request(l.activeRoot(), nil)
	l.refusedACM("not exported", "RevokeCertificate", map[string]any{"CertificateArn": arn, "RevocationReason": "SUPERSEDED"}, 400, "ConflictException")
	l.export(arn)
	for _, reason := range []string{"KEY_COMPROMISE", "CA_COMPROMISE", "SUPERCEDED", "CERTIFICATE_HOLD", "REMOVE_FROM_CRL", "PRIVILEGE_WITHDRAWN", "A_A_COMPROMISE"} {
		l.refusedACM(reason, "RevokeCertificate", map[string]any{"CertificateArn": arn, "RevocationReason": reason}, 400, "ValidationException")
	}
	l.refusedACM("no reason", "RevokeCertificate", map[string]any{"CertificateArn": arn}, 400, "ValidationException")
	l.now = l.now.Add(1500 * time.Millisecond)
	out := l.acmOK("RevokeCertificate", map[string]any{"CertificateArn": arn, "RevocationReason": "CESSATION_OF_OPERATION"})
	if out["CertificateArn"] != arn {
		t.Fatalf("RevokeCertificate returns the ARN: %v", out)
	}
	detail := l.describeCertificate(arn)
	if detail["Status"] != "REVOKED" || detail["RevocationReason"] != "CESSATION_OF_OPERATION" || fmt.Sprint(detail["RevokedAt"]) != fmt.Sprintf("%d.%d", l.now.Unix(), l.now.Nanosecond()/100000000) || detail["RenewalEligibility"] != "INELIGIBLE" {
		t.Fatalf("revoked detail %v", detail)
	}
	l.refusedACM("again", "RevokeCertificate", map[string]any{"CertificateArn": arn, "RevocationReason": "UNSPECIFIED"}, 400, "ConflictException")
	l.refusedACM("renew revoked", "RenewCertificate", map[string]any{"CertificateArn": arn}, 400, "ValidationException")
	l.refusedACM("export revoked", "ExportCertificate", map[string]any{"CertificateArn": arn, "Passphrase": []byte("passphrase")}, 400, "ValidationException")
	l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})
	listed := l.acmOK("ListCertificates", map[string]any{"CertificateStatuses": []string{"REVOKED"}})["CertificateSummaryList"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["CertificateArn"] != arn {
		t.Fatalf("CertificateStatuses REVOKED: %v", listed)
	}
	// Revocation is permanent: past NotAfter it still reads REVOKED, and after a restart.
	l.now = l.now.Add(acmPrivateValidity + time.Hour)
	l.restartACM()
	if got := l.describeCertificate(arn)["Status"]; got != "REVOKED" {
		t.Fatalf("a revoked certificate stays revoked: %v", got)
	}
	imported := l.importable(t, ecKey(t, elliptic.P256()), nil, nil)
	importedARN := str(l.acmOK("ImportCertificate", map[string]any{"Certificate": []byte(imported.text), "PrivateKey": []byte(imported.keyText)})["CertificateArn"])
	l.refusedACM("imported", "RevokeCertificate", map[string]any{"CertificateArn": importedARN, "RevocationReason": "UNSPECIFIED"}, 400, "ConflictException")
	public := str(l.acmOK("RequestCertificate", map[string]any{"DomainName": "public.lab.example"})["CertificateArn"])
	l.refusedACM("public", "RevokeCertificate", map[string]any{"CertificateArn": public, "RevocationReason": "UNSPECIFIED"}, 400, "ConflictException")
}

// The model's Status documentation: "ACM makes repeated attempts to validate
// a certificate for 72 hours and then times out." The simulator never
// validates, so a public request reads VALIDATION_TIMED_OUT from then on.
func TestACMPublicRequestTimesOutAfterSeventyTwoHours(t *testing.T) {
	l := newACMLab(t)
	l.now = l.now.Add(321 * time.Millisecond)
	arn := str(l.acmOK("RequestCertificate", map[string]any{"DomainName": "public.lab.example"})["CertificateArn"])
	stored := func() string {
		var document string
		if err := l.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", arn).Scan(&document); err != nil {
			t.Fatal(err)
		}
		return document
	}
	before := stored()
	l.now = l.now.Add(acmValidationWindow - time.Millisecond)
	if got := l.describeCertificate(arn)["Status"]; got != "PENDING_VALIDATION" {
		t.Fatalf("before 72 hours: %v", got)
	}
	l.now = l.now.Add(time.Millisecond)
	for _, later := range []time.Duration{0, 1000 * time.Hour} {
		l.now = l.now.Add(later)
		if got := l.describeCertificate(arn)["Status"]; got != "VALIDATION_TIMED_OUT" {
			t.Fatalf("after 72 hours: %v", got)
		}
		listed := l.acmOK("ListCertificates", map[string]any{"CertificateStatuses": []string{"VALIDATION_TIMED_OUT"}})["CertificateSummaryList"].([]any)
		if len(listed) != 1 || listed[0].(map[string]any)["Status"] != "VALIDATION_TIMED_OUT" {
			t.Fatalf("CertificateStatuses VALIDATION_TIMED_OUT: %v", listed)
		}
		if pending := l.acmOK("ListCertificates", map[string]any{"CertificateStatuses": []string{"PENDING_VALIDATION"}})["CertificateSummaryList"].([]any); len(pending) != 0 {
			t.Fatalf("a timed-out request is not pending: %v", pending)
		}
	}
	if stored() != before {
		t.Fatal("the timeout is evaluated on read and stores nothing")
	}
	l.acmOK("DeleteCertificate", map[string]any{"CertificateArn": arn})
}

func TestACMRenewAndRevokeAuthorizeBeforeLookup(t *testing.T) {
	l := newACMLab(t)
	arn := l.request(l.activeRoot(), nil)
	l.export(arn)
	missing := "arn:aws:acm:us-east-1:000000000000:certificate/0f1e2d3c-aaaa-4bbb-8ccc-111122223333"
	// Renew runs before Revoke: a revoked certificate can no longer be renewed,
	// so a map's random order made this test fail about half the time.
	for _, c := range []struct {
		op    string
		input map[string]any
	}{
		{"RenewCertificate", map[string]any{"CertificateArn": arn}},
		{"RevokeCertificate", map[string]any{"CertificateArn": arn, "RevocationReason": "UNSPECIFIED"}},
	} {
		op, input := c.op, c.input
		l.policy.deny["acm:"+op] = true
		l.refusedACM(op, op, input, 403, "AccessDeniedException")
		input["CertificateArn"] = missing
		l.refusedACM(op+" missing", op, input, 403, "AccessDeniedException")
		delete(l.policy.deny, "acm:"+op)
		l.policy.calls = nil
		input["CertificateArn"] = arn
		expect(t, l.acm(op, input), 200, "")
		if got := strings.Join(l.policy.calls, "\n"); got != "simulator-admin acm:"+op+" "+arn {
			t.Fatalf("%s authorizes exactly its own action on the certificate: %s", op, got)
		}
	}
}

// Concurrent renewals and a revocation of one certificate never answer 500:
// each either commits or sees the change and answers RequestInProgressException.
func TestACMConcurrentRenewalsAndRevocationNeverFailInternally(t *testing.T) {
	l := newACMLab(t)
	arn := l.request(l.activeRoot(), nil)
	l.export(arn)
	const callers = 8
	start := make(chan struct{})
	replies := make(chan reply, callers+1)
	var wg sync.WaitGroup
	for i := range callers + 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if i == callers {
				replies <- l.acm("RevokeCertificate", map[string]any{"CertificateArn": arn, "RevocationReason": "SUPERSEDED"})
				return
			}
			replies <- l.acm("RenewCertificate", map[string]any{"CertificateArn": arn})
		}()
	}
	close(start)
	wg.Wait()
	close(replies)
	committed := 0
	for out := range replies {
		switch {
		case out.status == 200:
			committed++
		case out.status == 400 && (out.code() == "RequestInProgressException" || out.code() == "ValidationException" || out.code() == "ConflictException"):
		default:
			t.Fatalf("unexpected reply %d %s", out.status, out.raw)
		}
	}
	if committed == 0 {
		t.Fatal("at least one change commits")
	}
	detail := l.describeCertificate(arn)
	leaf := pcaOne(t, strings.TrimSuffix(str(l.acmOK("GetCertificate", map[string]any{"CertificateArn": arn})["Certificate"]), "\n"))
	if acmSerial(leaf) != detail["Serial"] {
		t.Fatalf("the stored certificate and its description disagree: %v", detail)
	}
}

// A certificate renewed or revoked between the read that authorizes a
// renewal and its write is not overwritten: the write sees the change and
// answers RequestInProgressException.
func TestACMRenewalRefusesACertificateChangedBeforeCommit(t *testing.T) {
	l := newACMLab(t)
	arn := l.request(l.activeRoot(), nil)
	l.export(arn)
	cfg := l.engine.cfg
	swapped := false
	cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if action == "acm:RenewCertificate" && !swapped {
			swapped = true
			inject(t, l.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.Serial','00:11') WHERE arn='`+arn+`'`)
		}
		return "allowed", nil
	}
	engine, err := New(l.db, cfg, []*Service{acm, acmPCA})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	stored := func() (string, string) {
		var serial string
		var certificate []byte
		if err := l.db.QueryRow("SELECT json_extract(r.document,'$.Serial'), c.certificate FROM aws_catalog_resources r JOIN aws_acm_certificates c ON c.arn=r.arn WHERE r.arn=?", arn).Scan(&serial, &certificate); err != nil {
			t.Fatal(err)
		}
		return serial, fmt.Sprintf("%x", sha256.Sum256(certificate))
	}
	_, certificate := stored()
	out := l.acm("RenewCertificate", map[string]any{"CertificateArn": arn})
	if out.status != 400 || out.code() != "RequestInProgressException" {
		t.Fatalf("%d %s", out.status, out.raw)
	}
	if serial, after := stored(); serial != "00:11" || after != certificate {
		t.Fatalf("a renewal of a changed certificate wrote state: %s", serial)
	}
}

// A certificate deleted after the renewal read it answers not found, and a
// certificate renewed after a revocation read it is not revoked.
func TestACMRenewAndRevokeSeeDeletionsAndChangesBeforeCommit(t *testing.T) {
	l := newACMLab(t)
	renewed := l.request(l.activeRoot(), nil)
	revoked := l.request(l.activeRoot(), map[string]any{"DomainName": "other.lab.example"})
	l.export(renewed)
	l.export(revoked)
	cfg := l.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		switch {
		case action == "acm:RenewCertificate" && resource == renewed:
			inject(t, l.db, `DELETE FROM aws_catalog_resources WHERE arn='`+renewed+`'`)
		case action == "acm:RevokeCertificate" && resource == revoked:
			inject(t, l.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.Serial','00:22') WHERE arn='`+revoked+`'`)
		}
		return "allowed", nil
	}
	engine, err := New(l.db, cfg, []*Service{acm, acmPCA})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	expect(t, l.acm("RenewCertificate", map[string]any{"CertificateArn": renewed}), 400, "ResourceNotFoundException")
	expect(t, l.acm("RevokeCertificate", map[string]any{"CertificateArn": revoked, "RevocationReason": "UNSPECIFIED"}), 400, "ConflictException")
	var status string
	if err := l.db.QueryRow("SELECT json_extract(document,'$.Status') FROM aws_catalog_resources WHERE arn=?", revoked).Scan(&status); err != nil || status != "ISSUED" {
		t.Fatalf("a revocation of a changed certificate wrote %q: %v", status, err)
	}
}
