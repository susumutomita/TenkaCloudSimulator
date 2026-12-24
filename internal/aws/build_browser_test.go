package aws

import (
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// The database trusts an authority for servers only, and no certificate of a
// single server. Set BROWSER_TRUST_DIR to keep it, and give Chromium the parent
// of .pki as HOME.
func TestBrowserTrust(t *testing.T) {
	authority, leaf, err := hostCertificate([]string{"*.cloudfront.net", "127.0.0.1"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(authority))
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	one, err := x509.ParseCertificate(leaf.Certificate[0])
	if err != nil || len(one.IPAddresses) != 1 || len(one.DNSNames) != 1 || one.VerifyHostname("127.0.0.1") != nil || one.VerifyHostname("d1.cloudfront.net") != nil {
		t.Fatal("the names of the certificate", err)
	}
	data, err := browserTrust(authority + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Certificate[0]})))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cert9.db")
	if dir := os.Getenv("BROWSER_TRUST_DIR"); dir != "" {
		path = filepath.Join(dir, "cert9.db")
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	statement, _, err := db.Prepare("SELECT hex(a0), a11, a81, hex(ace536358), hex(ace536359), hex(ace5363b4) FROM nssPublic ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer statement.Close()
	var rows [][]string
	for statement.Step() {
		var row []string
		for column := range 6 {
			row = append(row, statement.ColumnText(column))
		}
		rows = append(rows, row)
	}
	sum := sha1.Sum(root.Raw)
	if len(rows) != 2 || rows[0][0] != "00000001" || rows[0][1] != string(root.Raw) || rows[0][2] != string(root.RawIssuer) ||
		rows[1][0] != "CE534353" || rows[1][3] != "CE534352" || rows[1][4] != "CE534353" || rows[1][5] != strings.ToUpper(hex.EncodeToString(sum[:])) {
		t.Fatalf("%q", rows)
	}
	if _, err := browserTrust("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"); err == nil {
		t.Error("an invalid authority was accepted")
	}
}
