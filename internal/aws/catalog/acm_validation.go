package catalog

import (
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
)

// Domain validation of public certificates. ACM has no operation for it: it
// looks for the CNAME record of each domain by itself. The simulator looks
// when a request resolves or lists the certificate, in the only DNS it has:
// the public hosted zones of its own Route 53. A domain whose record is found
// stays validated, and a request whose domains are all validated is issued by
// the local test CA, which no client trusts unless it is told to.

// acmTestAuthoritySchema keeps the test CA of the database: one self-signed
// certificate per key family, so that an RSA certificate has an RSA signature
// and an ECDSA certificate an ECDSA one. Its key is read only to sign; no
// operation returns it.
const acmTestAuthoritySchema = `
CREATE TABLE IF NOT EXISTS aws_acm_test_authorities(
 family TEXT PRIMARY KEY CHECK(family IN ('RSA','ECDSA')),
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0),
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0));`

const (
	// acmPublicValidity is the validity of a public certificate (ACM user
	// guide: "ACM certificates are valid for 198 days").
	acmPublicValidity = 198 * 24 * time.Hour
	// acmTestAuthorityValidity is the simulator's own choice.
	acmTestAuthorityValidity = 3650 * 24 * time.Hour
)

// acmTestAuthorities are the key and the signature of the test CA per family.
var acmTestAuthorities = map[string]struct {
	algorithm string
	signature x509.SignatureAlgorithm
}{
	"RSA":   {"RSA_2048", x509.SHA256WithRSA},
	"ECDSA": {"EC_prime256v1", x509.ECDSAWithSHA256},
}

// acmAwaitValidation records the names of a public request and, for DNS, the
// CNAME record that proves each. The record depends on the account and the
// domain alone: AWS documents that it works for any Region and for a later
// certificate, and that a wildcard shares the record of its base domain. The
// CloudFormation reference documents EMAIL as the default method.
func acmAwaitValidation(document map[string]any, account string, names []string, method string) {
	if method == "" {
		method = "EMAIL"
	}
	alternatives, domains := make([]any, len(names)), make([]any, len(names))
	for i, name := range names {
		domain := map[string]any{"DomainName": name, "ValidationMethod": method, "ValidationStatus": "PENDING_VALIDATION"}
		if method == "DNS" {
			base := strings.ToLower(strings.TrimPrefix(name, "*."))
			token := sha256.Sum256([]byte(account + "/" + base))
			domain["ResourceRecord"] = map[string]any{"Type": "CNAME",
				"Name": fmt.Sprintf("_%x.%s.", token[:16], base), "Value": fmt.Sprintf("_%x.acm-validations.aws.", token[16:])}
		}
		alternatives[i], domains[i] = name, domain
	}
	document["SubjectAlternativeNames"], document["DomainValidationOptions"] = alternatives, domains
}

// acmUnvalidated returns the domains of a request that timed out: those that
// were not validated in time have failed.
func acmUnvalidated(stored any) any {
	domains, ok := stored.([]any)
	if !ok {
		// A request stored before the simulator validated domains has none.
		return stored
	}
	out := make([]any, len(domains))
	for i, item := range domains {
		domain := map[string]any{}
		if before, ok := item.(map[string]any); ok {
			maps.Copy(domain, before)
		}
		if domain["ValidationStatus"] != "SUCCESS" {
			domain["ValidationStatus"] = "FAILED"
		}
		out[i] = domain
	}
	return out
}

// acmDomains returns the stored validation of each domain of a public request.
func acmDomains(document map[string]any) []map[string]any {
	items, _ := document["DomainValidationOptions"].([]any)
	domains := make([]map[string]any, len(items))
	for i, item := range items {
		domains[i], _ = item.(map[string]any)
	}
	return domains
}

// acmValidate brings a pending DNS request up to date and returns the row as
// it is stored then. Any other certificate is returned as it is.
func (q *request) acmValidate(r row) (row, error) {
	domains := acmDomains(r.Document)
	if q.e.cfg.PublicCNAME == nil || len(domains) == 0 || domains[0]["ValidationMethod"] != "DNS" || acmStatus(r.Document, q.now()) != "PENDING_VALIDATION" {
		return r, nil
	}
	validated := false
	err := q.commit(func(tx *sql.Tx) (err error) {
		if r, err = q.acmReread(tx, r); err != nil || r.Document["Status"] != "PENDING_VALIDATION" {
			return err
		}
		domains := acmDomains(r.Document)
		proved, changed := 0, false
		for _, domain := range domains {
			if domain["ValidationStatus"] != "SUCCESS" {
				target, err := q.e.cfg.PublicCNAME(q.ctx, tx, dataText(lookupPath(domain, "ResourceRecord.Name")))
				if err != nil {
					return err
				}
				if target == "" || target != dataText(lookupPath(domain, "ResourceRecord.Value")) {
					continue
				}
				domain["ValidationStatus"], changed = "SUCCESS", true
			}
			proved++
		}
		validated = proved > 0 && proved == len(domains)
		if !changed {
			return nil
		}
		return acmWrite(tx, &r)
	})
	if err != nil || !validated {
		return r, err
	}
	return q.acmIssueValidated(r)
}

// acmWrite stores a changed row and keeps it usable for a later write.
func acmWrite(tx *sql.Tx, r *row) error {
	if err := updateRow(tx, *r); err != nil {
		return err
	}
	r.Generation++
	return nil
}

// acmIssueValidated has the local test CA sign the certificate of a request
// whose domains are all validated. The keys are generated outside the write
// transaction; a request that another one issued meanwhile keeps that result.
func (q *request) acmIssueValidated(r row) (row, error) {
	algorithm := dataText(r.Document["KeyAlgorithm"])
	family := pcaKeyAlgorithms[algorithm].family
	now := q.now()
	issued := now.Truncate(time.Second)
	notAfter := issued.Add(acmPublicValidity)
	authority, err := q.acmTestAuthority(family, issued, notAfter)
	if err != nil {
		return r, err
	}
	// The certificate holds the validated names and no other.
	var names []string
	for _, domain := range acmDomains(r.Document) {
		names = append(names, dataText(domain["DomainName"]))
	}
	material, certificate, err := acmLeaf(authority, acmTestAuthorities[family].signature, algorithm, names, issued, notAfter)
	if err != nil {
		return r, err
	}
	err = q.commit(func(tx *sql.Tx) (err error) {
		if r, err = q.acmReread(tx, r); err != nil || r.Document["Status"] != "PENDING_VALIDATION" {
			return err
		}
		acmDescribe(r.Document, certificate, algorithm)
		r.Document["Status"] = "ISSUED"
		r.Document["IssuedAt"] = now.Format(time.RFC3339Nano)
		r.Document["Exported"] = false
		if err := acmWrite(tx, &r); err != nil {
			return err
		}
		return material.store(tx, r.ARN)
	})
	return r, err
}

// acmTestAuthority returns the test CA of a key family, valid from issued to
// notAfter. The first certificate of the family creates it; one that would
// expire too early is replaced, and the certificates it signed keep their chain.
func (q *request) acmTestAuthority(family string, issued, notAfter time.Time) (*pcaAuthority, error) {
	authority, err := acmStoredTestAuthority(q.e.store.db, family, issued, notAfter)
	if err != nil || authority != nil {
		return authority, err
	}
	key, err := pcaKeyAlgorithms[acmTestAuthorities[family].algorithm].generate()
	if err != nil {
		return nil, err
	}
	subject := pkix.Name{Organization: []string{"TenkaCloudSimulator"}, CommonName: "Local simulator test CA " + family + " (not publicly trusted)"}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: subject}, key)
	if err != nil {
		return nil, err
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, err
	}
	signed, _, err := pcaSign(pcaRootTemplate, csr, issued, issued.Add(acmTestAuthorityValidity), acmTestAuthorities[family].signature, &pcaAuthority{key: key})
	if err != nil {
		return nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) (err error) {
		// Another request may have created the authority meanwhile.
		if authority, err = acmStoredTestAuthority(tx, family, issued, notAfter); err != nil || authority != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT OR REPLACE INTO aws_acm_test_authorities(family, certificate, pkcs8) VALUES(?,?,?)", family, signed, pkcs8)); err != nil {
			return err
		}
		authority, err = acmStoredTestAuthority(tx, family, issued, notAfter)
		return err
	})
	return authority, err
}

// acmStoredTestAuthority reads the stored test CA of a key family, or nil when
// there is none that is valid from issued to notAfter.
func acmStoredTestAuthority(db querier, family string, issued, notAfter time.Time) (*pcaAuthority, error) {
	var der, pkcs8 []byte
	err := db.QueryRow("SELECT certificate, pkcs8 FROM aws_acm_test_authorities WHERE family=?", family).Scan(&der, &pkcs8)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, errors.New("the stored local test CA certificate is unusable")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(pkcs8)
	key, ok := parsed.(crypto.Signer)
	if err != nil || !ok {
		return nil, errors.New("the stored local test CA key is unusable")
	}
	if issued.Before(certificate.NotBefore) || notAfter.After(certificate.NotAfter) {
		return nil, nil
	}
	return &pcaAuthority{key: key, certificate: certificate}, nil
}
