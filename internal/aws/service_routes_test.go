package aws

import (
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceRoutesConfiguration(t *testing.T) {
	if r, err := NewServiceRoutes(nil, ""); r != nil || err != nil {
		t.Fatal("routing should be opt-in")
	}
	for _, flags := range [][]string{
		{"s3=tenka", "s3=tenka"}, {"*=tenka", "*=aws-emulator"}, {"s3=cloud"}, {"unknown=aws-emulator"}, {"invalid=tenka"}, {"s3=aws-emulator"},
	} {
		if _, err := NewServiceRoutes(flags, ""); err == nil {
			t.Fatalf("accepted %v", flags)
		}
	}
	if _, err := NewServiceRoutes([]string{"s3=aws-emulator"}, "https://example.invalid/4566"); err == nil {
		t.Error("arbitrary endpoint")
	}
	r, err := NewServiceRoutes([]string{"s3=tenka"}, "")
	if err != nil || !r.enabled("s3") || r.enabled("codebuild") {
		t.Fatal("unexpected service map")
	}
}

func TestServiceRoutesS3CanonicalQuery(t *testing.T) {
	for _, tc := range []struct {
		url, want string
		valid     bool
	}{
		{"/bucket/source.zip?x-id=GetObject&versionId=ver%2B1", "versionId=ver%2B1&x-id=GetObject", true},
		{"/bucket?versioning", "versioning=", true},
		{"/bucket?prefix=a%20b%2F&list-type=2", "list-type=2&prefix=a%20b%2F", true},
		{"/_simulator/login", "", false}, {"/__admin/health", "", false},
		{"/bucket/../key", "", false}, {"/bucket?versionId=x&versionId=y", "", false},
		{"/bucket?other=unsupported", "", false},
	} {
		r := httptest.NewRequest("GET", tc.url, nil)
		if q, ok := routedRequest(r, "s3"); ok != tc.valid || q != tc.want {
			t.Errorf("%q: %q %t", tc.url, q, ok)
		}
	}
}

func TestSDKServiceRoutesUseOnlyExplicitSharedServices(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "profile")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	const generated = "[default]\naws_access_key_id = TCSIMOPERATOR\naws_secret_access_key = synthetic-test-only\n"
	write("emulator_credentials", generated)
	services := []string{"dynamodb", "logs"}
	for _, endpoint := range []string{"http://127.0.0.1:8000", "https://localhost:4566", "https://127.0.0.1:0", "https://127.0.0.1:65600", server.URL + "/"} {
		write("endpoint", endpoint+"\n")
		if _, err := NewSDKServiceRoutes(services, dir); err == nil {
			t.Fatal("noncanonical SDK endpoint accepted")
		}
	}
	write("endpoint", server.URL+"\n")
	for _, values := range [][]string{nil, {"*"}, {"unknown"}, {"logs", "logs"}} {
		if _, err := NewSDKServiceRoutes(values, dir); err == nil {
			t.Fatalf("unexpected service selection: %v", values)
		}
	}
	r, err := NewSDKServiceRoutes(services, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if !r.DelegatesTarget("DynamoDB_20120810.GetItem") || r.DelegatesTarget("AmazonSSM.GetParameter") || r.DelegatesTarget("AWSCognitoIdentityProviderService.ListUserPools") {
		t.Fatal("service selection not preserved")
	}
	if _, _, err := localProfileKeys(generated, false); err == nil {
		t.Fatal("SDK credentials accepted for direct AWS Emulator transport")
	}
	write("emulator_credentials", strings.ReplaceAll(generated, "TCSIMOPERATOR", "TEST-EMULATOR"))
	if _, err := NewSDKServiceRoutes(services, dir); err == nil {
		t.Fatal("wrong profile type accepted")
	}
}
