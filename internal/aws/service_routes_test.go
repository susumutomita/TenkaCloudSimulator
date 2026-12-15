package aws

import (
	"net/http/httptest"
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
