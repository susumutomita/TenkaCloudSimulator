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
		{"GET", "/sample-bucket/region%3Dus-east-1/latest.txt", "", true},
		{"GET", "/sample-bucket/region=us-east-1/latest.txt", "", false},
		{"GET", "/sample-bucket/region%3dus-east-1/latest.txt", "", false},
		{"GET", "/sample-bucket/%72egion/latest.txt", "", false},
		{"GET", "/sample-bucket/ext/app%3Aprod/record.json", "", true},
		{"GET", "/sample-bucket/ext/app:prod/record.json", "", false},
		{"GET", "/sample-bucket%3Aother/record.json", "", false},
		{"GET", "/sample-bucket/a%20b%2B%E6%97%A5~%2520.txt", "", true},
		{"GET", "/sample-bucket/a+b.txt", "", false},
		{"GET", "/sample-bucket%2Ffile", "", false},
		{"GET", "/sample-bucket/folder%2Ffile", "", false},
		{"GET", "/sample-bucket/%2E%2E/file", "", false},
		{"GET", "/sample-bucket//file", "", false},
		{"GET", "/sample-bucket/?publicAccessBlock", "publicAccessBlock=", true},
		{"GET", "/sample-bucket//?publicAccessBlock", "", false},
		{"GET", "/", "", true},
		{"GET", "/sample-bucket/", "", true},
		{"GET", "/sample-bucket?list-type=2&prefix=a+b&delimiter=%2F", "delimiter=%2F&list-type=2&prefix=a%20b", true},
		{"HEAD", "/sample-bucket/file", "", true},
		{"PUT", "/sample-bucket/file", "", true},
		{"DELETE", "/sample-bucket/file", "", true},
		{"POST", "/sample-bucket/file", "", false},
		{"GET", "/sample-bucket?policy", "", false},
		{"DELETE", "/sample-bucket?publicAccessBlock", "publicAccessBlock=", true},
		{"GET", "/sample-bucket?publicAccessBlock&publicAccessBlock", "", false},
		{"GET", "/sample-bucket/file?publicAccessBlock", "", false},
		{"GET", "/sample-bucket/file?versionId=old", "versionId=old", true},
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
