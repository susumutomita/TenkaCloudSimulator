package aws

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
	for _, flags := range [][]string{{"ecr=tenka", "lambda=tenka"}, {"*=tenka"}} {
		r, err := NewServiceRoutes(flags, "")
		if err != nil || !r.enabled("ecr") || !r.enabled("lambda") || r.external["ecr"] || r.external["lambda"] {
			t.Fatalf("unexpected ECR/Lambda routes for %v", flags)
		}
	}
}

// A wildcard covers each service that has a route, and an exact name wins over
// it wherever it stands.
func TestAWildcardLeavesNamedServicesAlone(t *testing.T) {
	for _, flags := range [][]string{{"*=aws-emulator", "states=tenka"}, {"states=tenka", "*=aws-emulator"}} {
		if r, err := assignRoutes(flags); err != nil || r.external["states"] || !r.enabled("states") || !r.external["dynamodb"] {
			t.Errorf("%v: %v", flags, err)
		}
	}
	if r, err := assignRoutes([]string{"*=aws-emulator"}); err != nil || !r.external["states"] {
		t.Errorf("Step Functions is not part of the wildcard: %v", err)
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

func TestServiceRoutesS3PublicAccessBlock(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		valid        bool
	}{
		{"PUT", "/example-bucket?publicAccessBlock", true},
		{"GET", "/example-bucket?publicAccessBlock=", true},
		{"DELETE", "/example-bucket?publicAccessBlock", true},
		{"HEAD", "/example-bucket?publicAccessBlock", false},
		{"POST", "/example-bucket?publicAccessBlock", false},
		{"GET", "/?publicAccessBlock", false},
		{"GET", "/example-bucket/object?publicAccessBlock", false},
		{"PUT", "/example-bucket?publicAccessBlock=true", false},
		{"DELETE", "/example-bucket?publicAccessBlock&publicAccessBlock", false},
		{"GET", "/example-bucket?publicAccessBlock&versioning", false},
		{"GET", "/example-bucket?publicAccessBlock&prefix=test", false},
		{"GET", "/example-bucket?publicAccessBlock&x-id=DeletePublicAccessBlock", false},
		{"GET", "/example-bucket?publicAccessBlock&x-id=GetPublicAccessBlock&x-id=GetPublicAccessBlock", false},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if q, ok := routedRequest(r, "s3"); ok != tc.valid || ok && q != "publicAccessBlock=" {
			t.Errorf("%s %s: %q %t", tc.method, tc.path, q, ok)
		}
	}
	r := httptest.NewRequest("PUT", "/example-bucket?x-id=PutPublicAccessBlock&publicAccessBlock", nil)
	if q, ok := routedRequest(r, "s3"); !ok || q != "publicAccessBlock=&x-id=PutPublicAccessBlock" {
		t.Errorf("SDK operation identifier: %q %t", q, ok)
	}
}

func TestServiceRoutesSignedControlRequests(t *testing.T) {
	const ecr = "AmazonEC2ContainerRegistry_V20150921.DescribeRepositories"
	const settings = "/2016-08-19/account-settings"
	for _, tc := range []struct{ service, method, path, media, target, body string }{
		{"application-autoscaling", "POST", "/", "application/x-amz-json-1.1", "AnyScaleFrontendService.DescribeScalableTargets", `{"ServiceNamespace":"dynamodb"}`},
		{"codepipeline", "POST", "/", "application/x-amz-json-1.1", "CodePipeline_20150709.ListPipelines", `{}`},
		{"ecr", "POST", "/", "application/x-amz-json-1.1", ecr, `{"maxResults":1}`},
		{"lambda", "GET", settings, "", "", ""},
		{"states", "POST", "/", "application/x-amz-json-1.0", "AWSStepFunctions.ListStateMachines", `{}`},
	} {
		t.Run(tc.service, func(t *testing.T) {
			owner := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.body || r.Method != tc.method || r.RequestURI != tc.path ||
					r.Header.Get("Content-Type") != tc.media || r.Header.Get("X-Amz-Target") != tc.target ||
					!strings.Contains(auth, "Credential=EMULATORONLY/") || !strings.Contains(auth, "/us-east-1/"+tc.service+"/aws4_request") ||
					strings.Contains(auth, "TCSIM") {
					t.Error("owner received a different operation or identity")
				}
				http.Error(w, "owner refusal", http.StatusForbidden)
			}))
			defer owner.Close()
			routes := &ServiceRoutes{external: map[string]bool{tc.service: true}, emulator: &localEmulator{
				host: owner.Listener.Addr().String(), transport: owner.Client().Transport.(*http.Transport),
				key: "EMULATORONLY", secret: "synthetic-owner",
			}}
			defer routes.Close()
			a := NewSTSAuthority(strings.Repeat("s", 40))
			listener := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request, _, err := a.AuthenticateRouted(r, routes)
				if err != nil || !routes.Forward(w, request) {
					t.Error("signed operator request did not reach its owner")
				}
			}))
			defer listener.Close()
			operator := localEmulator{host: listener.Listener.Addr().String(), transport: listener.Client().Transport.(*http.Transport),
				key: "TCSIMOPERATOR", secret: a.operator}
			resp, err := operator.invoke(t.Context(), "us-east-1", tc.service, tc.method, tc.path, tc.media, tc.target, []byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusForbidden || string(body) != "owner refusal\n" || resp.Header.Get("X-Simulator-AWS-Backend") != "aws-emulator" {
				t.Error("delegated error lost or replaced")
			}
		})
	}
}

func TestServiceRoutesControlProtocolBounds(t *testing.T) {
	const settings = "/2016-08-19/account-settings"
	const ecr = "AmazonEC2ContainerRegistry_V20150921.DescribeRepositories"
	for _, tc := range []struct{ service, method, path, target, media string }{
		{"application-autoscaling", "POST", "/", "CodePipeline_20150709.ListPipelines", "application/x-amz-json-1.1"},
		{"codepipeline", "POST", "/", "AnyScaleFrontendService.DescribeScalableTargets", "application/x-amz-json-1.1"},
		{"ecr", "POST", "/", ecr, "application/x-amz-json-1.0"},
		{"ecr", "POST", "/", "AmazonSSM.GetParameter", "application/x-amz-json-1.1"},
		{"ecr", "POST", "/", ecr + ".Other", "application/x-amz-json-1.1"},
		{"ecr", "POST", settings, ecr, "application/x-amz-json-1.1"},
		{"lambda", "POST", settings, "", ""},
		{"lambda", "GET", settings + "?Qualifier=1", "", ""},
		{"lambda", "GET", settings + "/", "", ""},
		{"lambda", "GET", settings, ecr, ""},
		{"lambda", "GET", settings, "", "application/x-amz-json-1.1"},
		{"lambda", "GET", "/2015-03-31/functions", "", ""},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.target != "" {
			r.Header.Set("X-Amz-Target", tc.target)
		}
		if tc.media != "" {
			r.Header.Set("Content-Type", tc.media)
		}
		if _, valid := routedRequest(r, tc.service); valid {
			t.Errorf("accepted invalid route %+v", tc)
		}
	}
}

func TestServiceRoutesLambdaKeepsNativeScope(t *testing.T) {
	const settings = "/2016-08-19/account-settings"
	a := NewSTSAuthority(strings.Repeat("l", 40))
	sign := func(path, media, body string) *http.Request {
		r := signedLambdaRequest("TCSIMOPERATOR", a.operator, "", "GET", path, media, []byte(body), time.Now())
		r.URL.Scheme, r.URL.Host, r.RequestURI = "", "", path
		return r
	}
	native, err := NewServiceRoutes([]string{"lambda=tenka"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.AuthenticateRouted(sign("/2015-03-31/functions", "", ""), native); err != nil {
		t.Fatal("native function request rejected", err)
	}
	if _, _, err := a.AuthenticateRouted(sign(settings, "", ""), native); err == nil {
		t.Fatal("delegated operation accepted as native")
	}
	external := &ServiceRoutes{external: map[string]bool{"lambda": true}}
	if _, _, err := a.AuthenticateRouted(sign(settings, "application/json", ""), external); err != nil {
		t.Fatal("signed optional content type rejected", err)
	}
	unsigned := sign(settings, "", "")
	unsigned.Header.Set("Content-Type", "application/json")
	for _, bad := range []*http.Request{unsigned, sign(settings, "", "{}"), sign("/2015-03-31/functions", "", "")} {
		if _, _, err := a.AuthenticateRouted(bad, external); err == nil {
			t.Fatal("accepted invalid delegated operation")
		}
	}
}

func TestServiceRoutesS3TransferOperations(t *testing.T) {
	for _, suffix := range []string{"", "&x-id=UploadPart", "&x-id=UploadPartCopy"} {
		r := httptest.NewRequest("PUT", "/maps-data/day.tif?partNumber=1&uploadId=first"+suffix, nil)
		r.Header.Set("X-Amz-Copy-Source", "/maps-data/previous.tif")
		if _, ok := routedRequest(r, "s3"); ok {
			t.Errorf("accepted UploadPartCopy as UploadPart with suffix %q", suffix)
		}
	}
	for _, tc := range []struct{ method, path, query string }{
		{"GET", "/maps-data?encryption", "encryption="},
		{"GET", "/maps-data?x-id=GetBucketEncryption&encryption=", "encryption=&x-id=GetBucketEncryption"},
		{"POST", "/maps-data/layers/day.tif?uploads", "uploads="},
		{"POST", "/maps-data/layers/day.tif?uploads=&x-id=CreateMultipartUpload", "uploads=&x-id=CreateMultipartUpload"},
		{"PUT", "/maps-data/night.tif?uploadId=a%2Bb%2Fc%3D&partNumber=10000&x-id=UploadPart", "partNumber=10000&uploadId=a%2Bb%2Fc%3D&x-id=UploadPart"},
		{"PUT", "/maps-data/day.tif?partNumber=1&uploadId=first", "partNumber=1&uploadId=first"},
		{"POST", "/maps-data/day.tif?uploadId=first", "uploadId=first"},
		{"DELETE", "/maps-data/day.tif?uploadId=first&x-id=AbortMultipartUpload", "uploadId=first&x-id=AbortMultipartUpload"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if q, ok := routedRequest(r, "s3"); !ok || q != tc.query {
			t.Errorf("%s %s: %q %t", tc.method, tc.path, q, ok)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{"PUT", "/maps-data?encryption"}, {"GET", "/maps-data?encryption=on"}, {"GET", "/maps-data/day.tif?encryption"},
		{"GET", "/maps-data?encryption&versioning"}, {"GET", "/maps-data?encryption&encryption"},
		{"POST", "/maps-data?uploads"}, {"POST", "/maps-data/?uploads"}, {"GET", "/maps-data/day?uploads"},
		{"POST", "/maps-data/day"}, {"POST", "/maps-data/day?x-id=CreateMultipartUpload"},
		{"POST", "/maps-data/day?uploads=yes"}, {"POST", "/maps-data/day?uploads&uploadId=u"},
		{"POST", "/maps-data/day?uploads&tagging"}, {"POST", "/maps-data/day?uploads&x-id=PutObject"},
		{"POST", "/maps-data/day?uploads&x-id=CreateMultipartUpload&x-id=CreateMultipartUpload"},
		{"POST", "/maps-data/day?uploadId="}, {"POST", "/maps-data/day?uploadId=x&partNumber=1"},
		{"GET", "/maps-data/day?uploadId=x"}, {"DELETE", "/maps-data/day?uploadId=x&partNumber=1"},
		{"PUT", "/maps-data/day?partNumber=1"}, {"PUT", "/maps-data/day?uploadId=x"},
		{"PUT", "/maps-data/day?uploadId=x&partNumber=0"}, {"PUT", "/maps-data/day?uploadId=x&partNumber=10001"},
		{"PUT", "/maps-data/day?uploadId=x&partNumber=1&partNumber=2"}, {"PUT", "/maps-data/day?uploadId=x&partNumber=1&versionId=y"},
		{"DELETE", "/maps-data/day?uploadId=x&uploadId=y"}, {"DELETE", "/maps-data/day?uploadId=x&x-id=CompleteMultipartUpload"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		if _, ok := routedRequest(r, "s3"); ok {
			t.Errorf("unexpectedly accepted %s %s", tc.method, tc.path)
		}
	}
}

func TestServiceRoutesLambdaSynchronousInvocation(t *testing.T) {
	const path = "/2015-03-31/functions/library-index/invocations"
	a := NewSTSAuthority(strings.Repeat("l", 40))
	external := &ServiceRoutes{external: map[string]bool{"lambda": true}}
	signed := func(path string, body []byte) *http.Request {
		r := signedLambdaRequest("TCSIMOPERATOR", a.operator, "", "POST", path, "application/json", body, time.Now())
		r.URL.Scheme, r.URL.Host, r.RequestURI = "", "", path
		return r
	}
	if _, _, err := a.AuthenticateRouted(signed(path, []byte("{}")), external); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{path + "/", path + "?Qualifier=live", "/2015-03-31/functions/", "/2015-03-31/functions/library-index/code"} {
		if _, ok := routedRequest(httptest.NewRequest("POST", bad, nil), "lambda"); ok {
			t.Errorf("accepted %s", bad)
		}
	}
	async := signed(path, nil)
	async.Header.Set("X-Amz-Invocation-Type", "Event")
	if _, ok := routedRequest(async, "lambda"); ok {
		t.Fatal("accepted asynchronous invocation")
	}
	if _, _, err := a.AuthenticateRouted(signed(path, make([]byte, routedLimit("lambda")+1)), external); err == nil {
		t.Fatal("accepted oversized invocation")
	}
}
