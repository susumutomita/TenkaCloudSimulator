package aws

import (
	"net/http/httptest"
	"testing"
)

func TestNativeSignedS3RequestScope(t *testing.T) {
	for _, tt := range []struct {
		method, target, query string
		ok                    bool
	}{
		{"GET", "/sample-bucket?publicAccessBlock", "publicAccessBlock=", true},
		{"PUT", "/sample-bucket?publicAccessBlock&x-id=PutPublicAccessBlock", "publicAccessBlock=&x-id=PutPublicAccessBlock", true},
		{"GET", "/sample-bucket/reports/latest.txt?x-id=GetObject", "x-id=GetObject", true},
		{"GET", "/sample-bucket/reports/latest.txt", "", true},
		{"PUT", "/sample-bucket", "", false},
		{"DELETE", "/sample-bucket?publicAccessBlock", "", false},
		{"GET", "/sample-bucket?publicAccessBlock&publicAccessBlock", "", false},
		{"GET", "/sample-bucket/file?publicAccessBlock", "", false},
		{"GET", "/sample-bucket/file?x-id=GetPublicAccessBlock", "", false},
		{"GET", "/sample-bucket/file?versionId=old", "", false},
		{"GET", "/sample-bucket/folder/../file", "", false},
		{"GET", "/sample-bucket/file?X-Amz-Credential=placeholder", "", false},
	} {
		r := httptest.NewRequest(tt.method, tt.target, nil)
		got, ok := nativeSignedS3Request(r)
		if ok != tt.ok || got != tt.query {
			t.Errorf("%s %s: query = %q, ok = %t", tt.method, tt.target, got, ok)
		}
	}
}
