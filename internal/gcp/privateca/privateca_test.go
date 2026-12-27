package privateca

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

type object = map[string]any

// service is an engine on a state file with a clock of its own.
type service struct {
	*testing.T
	engine *Engine
	db     *sql.DB
	serve  func(http.Handler, http.ResponseWriter, *http.Request)
	now    time.Time
}

// start opens the state file, or without a path a new one that serves each
// request with the storage faults first.
func start(t *testing.T, path string, now time.Time) *service {
	t.Helper()
	s := &service{T: t, now: now}
	if path == "" {
		faults := storagefault.Open(t)
		s.db, s.serve = faults.DB, faults.Serve
	} else {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		s.db, s.serve = store.Database(), http.Handler.ServeHTTP
	}
	var err error
	s.engine, err = New(s.db, Config{Project: "p", Owner: "owner", Locations: []string{"us-east1"},
		Subject: func(context.Context) (string, bool) { return "owner", true }, Now: func() time.Time { return s.now }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const parent = "projects/p/locations/us-east1/"

func (s *service) call(want int, method, path string, body object) object {
	s.Helper()
	raw := []byte{}
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, Prefix+parent+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.serve(s.engine, w, r)
	reply := object{}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != want {
		s.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return reply
}

func (s *service) refused(status, words, method, path string, body object) {
	s.Helper()
	code := map[string]int{"INVALID_ARGUMENT": 400, "FAILED_PRECONDITION": 400, "NOT_FOUND": 404, "ALREADY_EXISTS": 409}[status]
	failure := s.call(code, method, path, body)["error"].(object)
	if failure["status"] != status || !strings.Contains(failure["message"].(string), words) {
		s.Fatalf("%s %s: %v", method, path, failure)
	}
}

func (s *service) certificate(text any) *x509.Certificate {
	s.Helper()
	block, _ := pem.Decode([]byte(text.(string)))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		s.Fatal(err)
	}
	return cert
}

// authority makes a pool and in it an authority with the same ID.
func (s *service) authority(id, kind string, pool, options object) {
	s.Helper()
	s.call(200, "POST", "caPools?caPoolId="+id, pool)
	options["isCa"] = true
	body := object{"type": kind, "keySpec": object{"algorithm": "EC_P256_SHA256"}, "lifetime": "864000s",
		"config": object{"subjectConfig": object{"subject": object{"commonName": id, "organization": "Test"}},
			"x509Config": object{"caOptions": options, "keyUsage": object{"baseKeyUsage": object{"certSign": true, "crlSign": true}}}}}
	s.call(200, "POST", "caPools/"+id+"/certificateAuthorities?certificateAuthorityId="+id, body)
}

func (s *service) issue(pool, id string, body object) *x509.Certificate {
	s.Helper()
	return s.certificate(s.call(200, "POST", "caPools/"+pool+"/certificates?certificateId="+id, body)["pemCertificate"])
}

var begin = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

func newKey(t *testing.T) (*ecdsa.PrivateKey, object) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKIXPublicKey(key.Public())
	return key, object{"format": "PEM", "key": pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})}
}

func TestIssueUnderAuthorities(t *testing.T) {
	s := start(t, "", begin)
	s.authority("root", selfSigned, object{"tier": "ENTERPRISE"}, object{"maxIssuerPathLength": 1})
	s.authority("sub", subordinate, object{"tier": "ENTERPRISE"}, object{"maxIssuerPathLength": 0})
	const root, sub = "caPools/root/certificateAuthorities/root", "caPools/sub/certificateAuthorities/sub"
	key, public := newKey(t)
	host := object{"lifetime": "3600s", "config": object{"publicKey": public, "subjectConfig": object{"subjectAltName": object{"dnsNames": []string{"a.example.com"}}}}}

	// The root signs the request of the other authority while it is staged. Only a
	// request that names it can get that.
	request := s.call(200, "GET", sub+":fetch", nil)["pemCsr"]
	asked := object{"lifetime": "999999s", "pemCsr": request}
	s.refused("FAILED_PRECONDITION", "ENABLED", "POST", "caPools/root/certificates?certificateId=sub", asked)
	signed := s.call(200, "POST", "caPools/root/certificates?certificateId=sub&issuingCertificateAuthorityId=root", asked)["pemCertificate"]
	anchor := s.certificate(s.call(200, "GET", root, nil)["pemCaCertificates"].([]any)[0])
	if cert := s.certificate(signed); !cert.NotAfter.Equal(anchor.NotAfter) || !cert.IsCA || !cert.MaxPathLenZero {
		t.Fatal(cert.NotAfter, cert.IsCA)
	}
	under := object{"certificateAuthority": parent + root}
	other := s.call(200, "POST", "caPools/root/certificates?certificateId=other&issuingCertificateAuthorityId=root", host)["pemCertificate"]
	s.refused("INVALID_ARGUMENT", "modified", "POST", sub+":activate", object{"pemCaCertificate": other, "subordinateConfig": under})
	s.refused("FAILED_PRECONDITION", "AWAITING_USER_ACTIVATION", "POST", sub+":enable", nil)
	s.call(200, "POST", sub+":activate", object{"pemCaCertificate": signed, "subordinateConfig": under})
	s.refused("FAILED_PRECONDITION", "STAGED", "GET", sub+":fetch", nil)
	s.call(200, "POST", sub+":enable", nil)

	reply := s.call(200, "POST", "caPools/sub/certificates?certificateId=host", host)
	leaf, roots, others := s.certificate(reply["pemCertificate"]), x509.NewCertPool(), x509.NewCertPool()
	chain := reply["pemCertificateChain"].([]any)
	others.AddCert(s.certificate(chain[0]))
	roots.AddCert(anchor)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "a.example.com", Roots: roots, Intermediates: others, CurrentTime: begin}); err != nil || len(chain) != 2 {
		t.Fatal(err, len(chain))
	}
	if !key.PublicKey.Equal(leaf.PublicKey) || leaf.NotAfter.Sub(leaf.NotBefore) != 3599*time.Second || leaf.IsCA || !leaf.BasicConstraintsValid {
		t.Fatal(leaf.NotBefore, leaf.NotAfter, leaf.IsCA)
	}
	s.refused("ALREADY_EXISTS", "host", "POST", "caPools/sub/certificates?certificateId=host", host)

	// Only the one that signed a certificate is its issuer: not the authority
	// itself, and not another one below the same root.
	give := func(chain ...string) object {
		return object{"subordinateConfig": object{"pemIssuerChain": object{"pemCertificates": chain}}}
	}
	const change = sub + "?updateMask=subordinateConfig"
	between := s.issue("root", "between&issuingCertificateAuthorityId=root", object{"lifetime": "3600s", "config": object{"publicKey": public,
		"subjectConfig": object{"subject": object{"commonName": "between"}}, "x509Config": object{"caOptions": object{"isCa": true}, "keyUsage": object{"baseKeyUsage": object{"certSign": true}}}}})
	s.refused("INVALID_ARGUMENT", "chain of issuers", "PATCH", change, give(encodePEM(between), encodePEM(anchor)))
	s.refused("INVALID_ARGUMENT", "chain of issuers", "PATCH", change, object{"subordinateConfig": object{"certificateAuthority": parent + sub}})
	s.refused("INVALID_ARGUMENT", "chain of issuers", "PATCH", change, give(encodePEM(anchor), encodePEM(between), encodePEM(anchor)))
	s.call(200, "PATCH", change, give(encodePEM(anchor)))
	// The time to check a signature grows with the key, and all services wait.
	huge := &rsa.PublicKey{N: new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 16384), big.NewInt(1)), E: 65537}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1)}, &x509.Certificate{}, huge, key)
	if err != nil {
		t.Fatal(err)
	}
	heavy := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	s.refused("INVALID_ARGUMENT", "8192 bits", "PATCH", change, give(heavy))
	s.refused("INVALID_ARGUMENT", "8192 bits", "POST", sub+":activate", object{"pemCaCertificate": heavy, "subordinateConfig": under})
	// Such a root says that it never expires, which is more than a time.Duration has.
	der, err = x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: begin, NotAfter: time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)}, &x509.Certificate{}, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	endless := s.certificate(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	if got := description(endless).(object)["subjectDescription"].(object)["lifetime"]; got != "251629977600s" {
		t.Fatal(got)
	}
	s.call(200, "POST", sub+":disable", nil)
	s.refused("FAILED_PRECONDITION", "DISABLED", "PATCH", sub+"?updateMask=labels", object{"labels": object{"team": "red"}})
	s.call(200, "POST", sub+":enable", nil)

	// An authority that expired does not keep a pool from issuing under the next.
	s.call(200, "POST", "caPools?caPoolId=turn", object{"tier": "ENTERPRISE", "issuancePolicy": object{"allowedKeyTypes": []object{{"ellipticCurve": object{"signatureAlgorithm": "EC_SIGNATURE_ALGORITHM_UNSPECIFIED"}}}}})
	for id, lifetime := range map[string]string{"old": "3600s", "new": "864000s"} {
		s.call(200, "POST", "caPools/turn/certificateAuthorities?certificateAuthorityId="+id, object{"type": "SELF_SIGNED", "keySpec": object{"algorithm": "EC_P256_SHA256"}, "lifetime": lifetime,
			"config": object{"subjectConfig": object{"subject": object{"commonName": id}}, "x509Config": object{"caOptions": object{"isCa": true}, "keyUsage": object{"baseKeyUsage": object{"certSign": true, "crlSign": true}}}}})
		s.call(200, "POST", "caPools/turn/certificateAuthorities/"+id+":enable", nil)
	}
	s.now = begin.Add(2 * time.Hour)
	for _, id := range []string{"a", "b", "c"} {
		if by := s.call(200, "POST", "caPools/turn/certificates?certificateId="+id, host)["issuerCertificateAuthority"]; by != parent+"caPools/turn/certificateAuthorities/new" {
			t.Fatal(by)
		}
	}
	s.now = begin

	// The path below the second authority has no room for a third.
	host["config"].(object)["x509Config"] = object{"caOptions": object{"isCa": true}}
	s.refused("INVALID_ARGUMENT", "maxIssuerPathLength", "POST", "caPools/sub/certificates?certificateId=third", host)
}

func TestIssuancePolicies(t *testing.T) {
	s := start(t, "", begin)
	oid := object{"objectIdPath": []int{1, 2, 3, 4}}
	s.authority("p", selfSigned, object{"tier": "ENTERPRISE", "issuancePolicy": object{
		"maximumLifetime": "7200s", "backdateDuration": "600s", "allowedKeyTypes": []object{{"ellipticCurve": object{"signatureAlgorithm": "ECDSA_P256"}}},
		"baselineValues":        object{"caOptions": object{"isCa": false}},
		"passthroughExtensions": object{"knownExtensions": []string{"BASE_KEY_USAGE", "EXTENDED_KEY_USAGE"}},
	}}, object{})
	s.call(200, "POST", "caPools/p/certificateAuthorities/p:enable", nil)
	s.authority("open", selfSigned, object{"tier": "DEVOPS"}, object{})
	s.call(200, "POST", "caPools/open/certificateAuthorities/open:enable", nil)
	key, public := newKey(t)

	// What the policy sets wins over the request, and what it does not name goes.
	config := object{"publicKey": public, "subjectConfig": object{"subject": object{"commonName": "me"}, "subjectAltName": object{"dnsNames": []string{"b.example.com"}}},
		"x509Config": object{"caOptions": object{"isCa": true}, "keyUsage": object{"baseKeyUsage": object{"digitalSignature": true}}, "policyIds": []object{oid}}}
	cert := s.issue("p", "one", object{"lifetime": "9000s", "config": config})
	if cert.IsCA || cert.KeyUsage != x509.KeyUsageDigitalSignature || len(cert.Policies) != 0 || !cert.NotBefore.Equal(begin.Add(-10*time.Minute)) || cert.NotAfter.Sub(cert.NotBefore) != 7199*time.Second {
		t.Fatal(cert.IsCA, cert.KeyUsage, cert.Policies, cert.NotBefore, cert.NotAfter)
	}
	twice := object{"objectId": oid, "value": []byte{5, 0}}
	for _, wrong := range [][]object{{twice, twice}, {{"objectId": object{"objectIdPath": []int{9, 9}}, "value": []byte{5, 0}}}} {
		s.refused("INVALID_ARGUMENT", "", "POST", "caPools/open/certificates", object{"lifetime": "60s", "config": object{"publicKey": public, "subjectConfig": config["subjectConfig"], "x509Config": object{"additionalExtensions": wrong}}})
	}
	other, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "other"}}, other)
	if err != nil {
		t.Fatal(err)
	}
	s.refused("INVALID_ARGUMENT", "type of key", "POST", "caPools/p/certificates?certificateId=x", object{"lifetime": "60s", "pemCsr": string(pem.EncodeToMemory(&pem.Block{Type: requestBlock, Bytes: der}))})

	// What crypto/x509 skips does not get lost: name constraints with a directory
	// name or a distance, a policy with a URL or a large number, and a URL that is
	// not that of an OCSP server.
	constraints, policies, access := []int{2, 5, 29, 30}, []int{2, 5, 29, 32}, []int{1, 3, 6, 1, 5, 5, 7, 1, 1}
	for value, want := range map[string]int{
		"\x30\x06\x30\x04\x06\x02\x2a\x03": 200,
		"\x30\x17\x30\x15\x06\x02\x2a\x03\x30\x0f\x30\x0d\x06\x08\x2b\x06\x01\x05\x05\x07\x02\x01\x16\x01x": 400,
		"\x30\x0b\x30\x09\x06\x07\x69\xa0\x80\x80\x80\x80\x00":                                              400,
		"\x30\x16\x30\x14\x06\x08\x2b\x06\x01\x05\x05\x07\x30\x01\x86\x08http://a":                          200,
		"\x30\x16\x30\x14\x06\x08\x2b\x06\x01\x05\x05\x07\x30\x05\x86\x08http://a":                          400,
		"\x30\x0b\xa0\x09\x30\x07\x82\x05a.org":                                                             200,
		"\x30\x11\xa0\x0f\x30\x07\x82\x05a.org\x30\x04\xa4\x02\x30\x00":                                     400,
		"\x30\x0e\xa0\x0c\x30\x0a\x82\x05a.org\x81\x01\x01":                                                 400,
	} {
		id := constraints
		if strings.Contains(value, "http") {
			id = access
		} else if !strings.Contains(value, "a.org") {
			id = policies
		}
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "c"}, ExtraExtensions: []pkix.Extension{{Id: id, Value: []byte(value)}}}, key)
		if err != nil {
			t.Fatal(err)
		}
		s.call(want, "POST", "caPools/open/certificates", object{"lifetime": "60s", "pemCsr": string(pem.EncodeToMemory(&pem.Block{Type: requestBlock, Bytes: der}))})
	}

	// A usage stays when only crypto/x509 has a name for it, or neither has.
	usages, err := asn1.Marshal([]asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 2}, {1, 3, 6, 1, 5, 5, 7, 3, 5}, {1, 2, 3}})
	if err != nil {
		t.Fatal(err)
	}
	der, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "u"}, ExtraExtensions: []pkix.Extension{{Id: []int{2, 5, 29, 37}, Value: usages}}}, key)
	if err != nil {
		t.Fatal(err)
	}
	cert = s.issue("open", "usages", object{"lifetime": "60s", "pemCsr": string(pem.EncodeToMemory(&pem.Block{Type: requestBlock, Bytes: der}))})
	if !slices.Equal(cert.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageIPSECEndSystem}) || len(cert.UnknownExtKeyUsage) != 1 {
		t.Fatal(cert.ExtKeyUsage, cert.UnknownExtKeyUsage)
	}

	// The template takes the alternative names away and sets an extension of its
	// own. One that sets what the pool sets, or what the pool does not pass, is in
	// conflict with it.
	usage := object{"keyUsage": object{"extendedKeyUsage": object{"clientAuth": true}}}
	for id, values := range map[string]object{"good": usage, "twice": {"caOptions": object{"isCa": false}}, "closed": {"policyIds": []object{oid}}} {
		s.call(200, "POST", "certificateTemplates?certificateTemplateId="+id, object{"predefinedValues": values, "identityConstraints": object{"allowSubjectPassthrough": true}, "maximumLifetime": "3600s"})
	}
	der, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "me"}, DNSNames: []string{"b.example.com"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	asked := object{"lifetime": "9000s", "pemCsr": string(pem.EncodeToMemory(&pem.Block{Type: requestBlock, Bytes: der})), "certificateTemplate": parent + "certificateTemplates/good"}
	cert = s.issue("p", "two", asked)
	if len(cert.DNSNames) != 0 || cert.Subject.CommonName != "me" || !reflect.DeepEqual(cert.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) || cert.NotAfter.Sub(cert.NotBefore) != 3599*time.Second {
		t.Fatal(cert.DNSNames, cert.Subject, cert.ExtKeyUsage, cert.NotAfter)
	}
	for _, id := range []string{"twice", "closed"} {
		asked["certificateTemplate"] = parent + "certificateTemplates/" + id
		s.refused("INVALID_ARGUMENT", "conflict", "POST", "caPools/p/certificates?certificateId=x", asked)
	}

	// The constraints of an authority hold for all below it.
	s.call(200, "POST", "caPools?caPoolId=d", object{"tier": "DEVOPS"})
	s.call(200, "POST", "caPools/d/certificateAuthorities?certificateAuthorityId=d", object{"type": "SELF_SIGNED", "keySpec": object{"algorithm": "EC_P384_SHA384"}, "lifetime": "864000s",
		"config": object{"subjectConfig": object{"subject": object{"commonName": "d"}}, "x509Config": object{"caOptions": object{"isCa": true},
			"keyUsage": object{"baseKeyUsage": object{"certSign": true, "crlSign": true}}, "nameConstraints": object{"critical": true, "permittedDnsNames": []string{"example.org"}}}}})
	s.call(200, "POST", "caPools/d/certificateAuthorities/d:enable", nil)
	s.refused("INVALID_ARGUMENT", "under its issuer", "POST", "caPools/d/certificates", object{"lifetime": "60s", "config": config})
	config["subjectConfig"] = object{"subjectAltName": object{"dnsNames": []string{"a.example.org"}}}
	config["x509Config"] = object{}
	if s.call(200, "POST", "caPools/d/certificates", object{"lifetime": "60s", "config": config})["pemCertificate"] == nil {
		t.Fatal("no certificate")
	}
	s.refused("FAILED_PRECONDITION", "DEVOPS", "GET", "caPools/d/certificates", nil)

	// Labels count in the room for certificates. The other ones that expired make
	// room, and not the one that changes.
	if _, err := s.db.Exec(`INSERT INTO gcp_ca_certificates(authority, pool, id, serial, spec, certificate, created, updated, expires)
		SELECT authority, pool, 'big', '0', '{}', zeroblob(?-(SELECT sum(length(CAST(spec AS BLOB))+length(certificate)) FROM gcp_ca_certificates)-12), created, updated, expires
		FROM gcp_ca_certificates WHERE id='one'`, maxIssuedBytes); err != nil {
		t.Fatal(err)
	}
	labels := object{"labels": object{"team": "a-long-name"}}
	s.call(429, "PATCH", "caPools/p/certificates/one?updateMask=labels", labels)
	if s.call(200, "GET", "caPools/p/certificates/one", nil)["labels"] != nil {
		t.Fatal("changed without room")
	}
	s.now = begin.Add(3 * time.Hour)
	s.call(200, "PATCH", "caPools/p/certificates/one?updateMask=labels", labels)
	if s.call(200, "GET", "caPools/p/certificates/one", nil)["labels"] == nil {
		t.Fatal("not changed")
	}
	s.call(404, "GET", "caPools/p/certificates/big", nil)
}

func TestRevokeAndDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s := start(t, path, begin)
	s.authority("a", selfSigned, object{"tier": "ENTERPRISE", "publishingOptions": object{"publishCrl": true}}, object{})
	const pool, ca = "caPools/a", "caPools/a/certificateAuthorities/a"
	s.call(200, "POST", ca+":enable", nil)
	anchor := s.certificate(s.call(200, "GET", ca, nil)["pemCaCertificates"].([]any)[0])
	_, public := newKey(t)
	ask := func(lifetime string) object {
		return object{"lifetime": lifetime, "config": object{"publicKey": public, "subjectConfig": object{"subject": object{"commonName": "x"}}}}
	}
	short, long := s.issue("a", "short", ask("60s")), s.issue("a", "long", ask("172800s"))
	entries := func(want int) []x509.RevocationListEntry {
		t.Helper()
		all := s.call(200, "GET", ca+"/certificateRevocationLists", nil)["certificateRevocationLists"].([]any)
		last := all[len(all)-1].(object)
		block, _ := pem.Decode([]byte(last["pemCrl"].(string)))
		list, err := x509.ParseRevocationList(block.Bytes)
		if err != nil || len(all) != want || last["state"] != "ACTIVE" || list.CheckSignatureFrom(anchor) != nil || list.NextUpdate.Sub(list.ThisUpdate) != 7*24*time.Hour {
			t.Fatal(err, len(all), last)
		}
		return list.RevokedCertificateEntries
	}
	if len(entries(1)) != 0 {
		t.Fatal("an entry before the first revocation")
	}
	s.call(200, "POST", pool+"/certificates/short:revoke", object{"reason": "KEY_COMPROMISE"})
	s.call(200, "POST", pool+"/certificates/long:revoke", object{"reason": "PRIVILEGE_WITHDRAWN"})
	s.refused("FAILED_PRECONDITION", "already", "POST", pool+"/certificates/long:revoke", object{"reason": 1})
	if list := entries(3); len(list) != 2 || list[0].SerialNumber.Cmp(short.SerialNumber) != 0 || list[0].ReasonCode != 1 || list[1].ReasonCode != 9 {
		t.Fatal(list)
	}
	// The next daily list leaves out what has expired.
	s.now = begin.Add(24 * time.Hour)
	if list := entries(4); len(list) != 1 || list[0].SerialNumber.Cmp(long.SerialNumber) != 0 {
		t.Fatal(list)
	}

	// A deleted authority keeps its key for 30 days and hides its certificates.
	s.issue("a", "active", ask("86400s"))
	s.refused("FAILED_PRECONDITION", "ENABLED", "DELETE", ca, nil)
	s.call(200, "POST", ca+":disable", nil)
	s.refused("FAILED_PRECONDITION", "1 active", "DELETE", ca, nil)
	s.call(200, "DELETE", ca+"?ignoreActiveCertificates=true", nil)
	s.refused("NOT_FOUND", "active", "GET", pool+"/certificates/active", nil)
	s.refused("FAILED_PRECONDITION", "grace period", "DELETE", pool, nil)
	if state := s.call(200, "POST", ca+":undelete", nil)["response"].(object)["state"]; state != "DISABLED" {
		t.Fatal(state)
	}
	s.call(200, "GET", pool+"/certificates/active", nil)

	var material []byte
	if err := s.db.QueryRow("SELECT data FROM gcp_ca_keys").Scan(&material); err != nil {
		t.Fatal(err)
	}
	kept := func() bool {
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(file, material[len(material)/3:][:32])
	}
	s.call(200, "DELETE", ca+"?ignoreActiveCertificates=true", nil)
	if !kept() {
		t.Fatal("the key is not where the test looks")
	}
	// The refusal of this call does not bring the key back.
	s.now = s.now.Add(gracePeriod)
	s.refused("NOT_FOUND", "certificateAuthorities/a", "POST", ca+":undelete", nil)
	if kept() {
		t.Fatal("the key is still in the file")
	}
	s.call(200, "DELETE", pool, nil)
}
