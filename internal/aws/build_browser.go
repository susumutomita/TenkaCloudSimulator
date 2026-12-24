package aws

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/x509"
	"encoding/asn1"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/ncruces/go-sqlite3"
	_ "github.com/ncruces/go-sqlite3/embed"
	"github.com/ncruces/go-sqlite3/ext/serdes"
)

// Every program that a build starts finds the certificate authority of the
// local services in an environment variable, except a browser. Chromium on Linux
// trusts its own roots and those in the NSS database in the home directory of
// the user. This writes such a database, as certutil -A -t "C,," does.
// https://chromium.googlesource.com/chromium/src/+/main/docs/linux/cert_management.md

// The columns are PKCS #11 attributes, by their number in hexadecimal.
const browserTrustLayout = `CREATE TABLE nssPublic (id PRIMARY KEY UNIQUE ON CONFLICT ABORT, a0, a1, a2, a3, a10, a11, a12, a80, a81, a82, a83, a84, a85, a86, a87, a88, a89, a8a, a8b, a90,
 a100, a101, a102, a103, a104, a105, a106, a107, a108, a109, a10a, a10b, a10c, a110, a111, a120, a121, a122, a123, a124, a125, a126, a127, a128, a129, a130, a131, a132, a133, a134,
 a160, a161, a162, a163, a164, a165, a166, a170, a180, a181, a200, a201, a202, a210, a300, a301, a302, a400, a401, a402, a403, a404, a405, a406, a480, a481, a482, a500, a501, a502, a503,
 a40000211, a40000212, a80000001, ace534351, ace534352, ace534353, ace534354, ace534355, ace534356, ace534357, ace534358, ace534364, ace534365, ace534366, ace534367, ace534368, ace534369,
 ace534373, ace534374, ace536351, ace536352, ace536353, ace536354, ace536355, ace536356, ace536357, ace536358, ace536359, ace53635a, ace53635b, ace53635c, ace53635d, ace53635e, ace53635f,
 ace536360, ace5363b4, ace5363b5, ad5a0db00);
CREATE INDEX issuer ON nssPublic (a81);
CREATE INDEX subject ON nssPublic (a101);
CREATE INDEX label ON nssPublic (a3);
CREATE INDEX ckaid ON nssPublic (a102);`

const (
	nssCertificate = 1          // CKO_CERTIFICATE
	nssTrust       = 0xce534353 // CKO_NSS_TRUST
	nssTrustedCA   = 0xce534352 // CKT_NSS_TRUSTED_DELEGATOR, for servers
	nssUndecided   = 0xce534353 // CKT_NSS_MUST_VERIFY_TRUST, for every other use
)

// browserTrust returns a database that trusts the certificate authorities in ca
// for servers and for nothing else.
func browserTrust(ca string) ([]byte, error) {
	db, err := sqlite3.Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := db.Exec(browserTrustLayout); err != nil {
		return nil, err
	}
	number := func(value uint32) []byte { return binary.BigEndian.AppendUint32(nil, value) }
	yes, no, none := []byte{1}, []byte{0}, []byte{0xa5, 0, 0x5a} // The last one is an empty value.
	id := int64(1)
	add := func(attributes map[string][]byte) error {
		var columns, marks strings.Builder
		var values [][]byte
		for name, value := range attributes {
			fmt.Fprintf(&columns, ", %s", name)
			marks.WriteString(", ?")
			values = append(values, value)
		}
		statement, _, err := db.Prepare(fmt.Sprintf("INSERT INTO nssPublic (id%s) VALUES (%d%s)", columns.String(), id, marks.String()))
		if err != nil {
			return err
		}
		defer statement.Close()
		for i, value := range values {
			if err := statement.BindBlob(i+1, value); err != nil {
				return err
			}
		}
		id++
		return statement.Exec()
	}
	for rest := []byte(ca); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		if !certificate.IsCA {
			continue // A certificate of one server is no authority.
		}
		serial, err := asn1.Marshal(certificate.SerialNumber)
		if err != nil {
			return nil, err
		}
		key, sha, md := sha1.Sum(certificate.RawSubjectPublicKeyInfo), sha1.Sum(certificate.Raw), md5.Sum(certificate.Raw)
		if err := add(map[string][]byte{"a0": number(nssCertificate), "a1": yes, "a2": no, "a3": []byte(certificate.Subject.CommonName), "a11": certificate.Raw, "a80": number(0),
			"a81": certificate.RawIssuer, "a82": serial, "a101": certificate.RawSubject, "a102": key[:], "a170": yes}); err != nil {
			return nil, err
		}
		if err := add(map[string][]byte{"a0": number(nssTrust), "a1": yes, "a2": no, "a3": none, "a81": certificate.RawIssuer, "a82": serial, "a170": yes,
			"ace536358": number(nssTrustedCA), "ace536359": number(nssUndecided), "ace53635a": number(nssUndecided), "ace53635b": number(nssUndecided), "ace536360": no,
			"ace5363b4": sha[:], "ace5363b5": md[:]}); err != nil {
			return nil, err
		}
	}
	return serdes.Serialize(db, "main")
}
