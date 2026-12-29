package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// signedS3 signs the target as an SDK does. Its path has to be escaped already.
func signedS3(c aws.STSCredentials, at time.Time, region, method, target, body string) *http.Request {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Host = "127.0.0.1:4566"
	payload := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	stamp := at.UTC().Format("20060102T150405Z")
	headers := "host:" + r.Host + "\nx-amz-content-sha256:" + payload + "\nx-amz-date:" + stamp + "\n"
	names := "host;x-amz-content-sha256;x-amz-date"
	if c.SessionToken != "" { // The operator has none.
		headers, names = headers+"x-amz-security-token:"+c.SessionToken+"\n", names+";x-amz-security-token"
		r.Header.Set("X-Amz-Security-Token", c.SessionToken)
	}
	scope := stamp[:8] + "/" + region + "/s3/aws4_request"
	request := method + "\n" + r.URL.EscapedPath() + "\n" + r.URL.Query().Encode() + "\n" + headers + "\n" + names + "\n" + payload
	key := []byte("AWS4" + c.SecretAccessKey)
	for _, part := range append(strings.Split(scope, "/"), fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", stamp, scope, sha256.Sum256([]byte(request)))) {
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	for name, value := range map[string]string{"X-Amz-Content-Sha256": payload, "X-Amz-Date": stamp,
		"Authorization": fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", c.AccessKeyID, scope, names, key)} {
		r.Header.Set(name, value)
	}
	return r
}

// A signed role reaches the bucket of its policy with three operations. Every
// refusal says whether the signature, the operation or the permission is wrong.
func TestSignedS3RoleIsBoundToItsBucketAndSeesWhyItIsRefused(t *testing.T) {
	s := instance(t)
	for _, bucket := range []string{"records", "private"} {
		status(t, s, "PUT", "/"+bucket, "", 200, nil)
		status(t, s, "PUT", "/"+bucket+"/a%20b%2B.txt", "content of "+bucket, 200, nil)
	}
	operator := aws.STSCredentials{AccessKeyID: "TCSIMOPERATOR", SecretAccessKey: strings.Repeat("a", 64)}
	owner := httptest.NewTLSServer(http.NotFoundHandler())
	defer owner.Close()
	served := func(dir string, flags ...string) *Access {
		routes, err := aws.NewServiceRoutes(flags, dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(routes.Close)
		access, err := NewAccessWithRoutes(s.Config.Handler, operator.SecretAccessKey, false, routes)
		if err != nil {
			t.Fatal(err)
		}
		return access
	}
	access, routed, delegated := served(""), served("", "s3=tenka"), served(emulatorDirectory(t, owner), "s3=aws-emulator")
	live := true
	issue := func(access *Access, resources ...string) aws.STSCredentials {
		c, err := access.sdk.Issue(aws.STSSessionRequest{Principal: "player", RoleARN: "arn:aws:iam::000000000000:role/player", RoleID: "AROA-player", SessionName: "drill", Duration: 15 * time.Minute,
			Validate: func(context.Context) error {
				if !live {
					return errors.New("storage is broken")
				}
				return nil
			}, Snapshot: func(context.Context) (core.Policy, error) {
				return core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"s3:*"}, Resource: resources}}}, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	const bucket, objects = "arn:aws:s3:::records", "arn:aws:s3:::records/*"
	c := issue(access, bucket, objects)
	remote := issue(delegated, bucket, objects)
	const block = "?publicAccessBlock"
	now, open := time.Now(), `<PublicAccessBlockConfiguration><BlockPublicAcls>false</BlockPublicAcls></PublicAccessBlockConfiguration>`
	forged, unknown, remoteForged := c, c, remote
	forged.SecretAccessKey, unknown.AccessKeyID, remoteForged.SecretAccessKey = strings.Repeat("0", 64), "TCSIMASIA"+strings.Repeat("0", 32), strings.Repeat("0", 64)
	signed := func(method, target, body string) *http.Request {
		return signedS3(c, now, "us-east-1", method, target, body)
	}
	changed := func(r *http.Request, change func(*http.Request)) *http.Request { change(r); return r }
	type row struct {
		name    string
		request *http.Request
		status  int
		code    string
	}
	check := func(access *Access, rows []row) {
		t.Helper()
		for _, want := range rows {
			w := httptest.NewRecorder()
			access.ServeHTTP(w, want.request)
			var refusal struct {
				XMLName         xml.Name `xml:"Error"`
				Code, RequestId string
			}
			_ = xml.Unmarshal(w.Body.Bytes(), &refusal)
			if w.Code != want.status || refusal.Code != want.code || want.code != "" && refusal.RequestId != w.Header().Get("X-Amz-Request-Id") {
				t.Errorf("%s: %d %s", want.name, w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), c.SessionToken) || strings.Contains(w.Body.String(), "content of private") {
				t.Errorf("%s: the response discloses a value", want.name)
			}
		}
	}
	check(access, []row{
		{"object", signed("GET", "/records/a%20b%2B.txt", ""), 200, ""},
		{"change", signed("PUT", "/records"+block, open), 200, ""},
		{"read", signed("GET", "/records"+block, ""), 200, ""},
		// The SDK for JavaScript ends the path of a bucket with "/". The bucket is what the policy has to allow.
		{"bucket with a slash", signedS3(issue(access, bucket), now, "us-east-1", "PUT", "/records/"+block, open), 200, ""},
		{"bucket with a slash, objects allowed", signedS3(issue(access, objects), now, "us-east-1", "GET", "/records/"+block, ""), 403, "AccessDenied"},
		{"absent object", signed("GET", "/records/absent", ""), 404, "NoSuchKey"},
		{"absent object, bucket not allowed", signedS3(issue(access, objects), now, "us-east-1", "GET", "/records/absent", ""), 403, "AccessDenied"},
		{"object of another bucket", signed("GET", "/private/a%20b%2B.txt", ""), 403, "AccessDenied"},
		{"change of another bucket", signed("PUT", "/private"+block, open), 403, "AccessDenied"},
		{"allowed by the policy, not served", signed("GET", "/records?policy", ""), 501, "NotImplemented"},
		{"upload", signed("PUT", "/records/new.txt", "x"), 200, ""},
		{"list", signed("GET", "/records?list-type=2", ""), 200, ""},
		{"list, objects allowed", signedS3(issue(access, objects), now, "us-east-1", "GET", "/records?list-type=2", ""), 403, "AccessDenied"},
		{"delete of another bucket", signed("DELETE", "/private/a%20b%2B.txt", ""), 403, "AccessDenied"},
		{"two spellings", signed("GET", "/records/%61%20b.txt", ""), 501, "NotImplemented"},
		{"local identity", changed(signed("GET", "/records/a%20b%2B.txt", ""), func(r *http.Request) { r.Header.Set("X-Simulator-Access-Role", "operator") }), 501, "NotImplemented"},
		{"object with a body", signed("GET", "/records/a%20b%2B.txt", "x"), 403, "SignatureDoesNotMatch"},
		{"more than 4 KiB", signed("PUT", "/records"+block, open+strings.Repeat(" ", 4<<10)), 400, "MalformedXML"},
		{"wrong secret", signedS3(forged, now, "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 403, "SignatureDoesNotMatch"},
		{"object signed, bucket sent", changed(signed("GET", "/records/a%20b%2B.txt", ""), func(r *http.Request) { r.URL.Path, r.URL.RawPath = "/private/a b+.txt", "/private/a%20b%2B.txt" }), 403, "SignatureDoesNotMatch"},
		{"header added", changed(signed("GET", "/records/a%20b%2B.txt", ""), func(r *http.Request) { r.Header.Set("X-Amz-Checksum-Mode", "ENABLED") }), 403, "SignatureDoesNotMatch"},
		{"payload not hashed", changed(signed("PUT", "/records"+block, open), func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD") }), 403, "SignatureDoesNotMatch"},
		{"unknown key", signedS3(unknown, now, "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 403, "InvalidAccessKeyId"},
		{"other token", changed(signed("GET", "/records/a%20b%2B.txt", ""), func(r *http.Request) { r.Header.Set("X-Amz-Security-Token", "other") }), 403, "InvalidAccessKeyId"},
		{"old", signedS3(c, now.Add(-6*time.Minute), "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 403, "RequestTimeTooSkewed"},
		{"early", signedS3(c, now.Add(6*time.Minute), "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 403, "RequestTimeTooSkewed"},
		{"unserved Region", signedS3(c, now, "eu-central-1", "GET", "/records/a%20b%2B.txt", ""), 400, "AuthorizationHeaderMalformed"},
		{"second identity", changed(signed("GET", "/records/a%20b%2B.txt", ""), func(r *http.Request) { r.Header.Set("X-Simulator-Token", "any") }), 400, "InvalidRequest"},
	})
	// A route changes who serves S3. A right signature is never called wrong.
	check(routed, []row{
		{"operator, object", signedS3(operator, now, "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 200, ""},
		{"operator, bucket with a slash", signedS3(operator, now, "us-east-1", "GET", "/records/"+block, ""), 200, ""},
		{"operator, not served", signedS3(operator, now, "us-east-1", "GET", "/records?acl", ""), 501, "NotImplemented"},
	})
	check(delegated, []row{
		{"role, S3 of the emulator", signedS3(remote, now, "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 501, "NotImplemented"},
		{"role, S3 of the emulator, wrong secret", signedS3(remoteForged, now, "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 403, "SignatureDoesNotMatch"},
		{"operator, old", signedS3(operator, now.Add(-6*time.Minute), "us-east-1", "GET", "/records/a%20b%2B.txt", ""), 403, "RequestTimeTooSkewed"},
	})
	for bucket, want := range map[string]string{"records": "<BlockPublicAcls>false<", "private": "<BlockPublicAcls>true<"} {
		if _, stored := call(t, s, "GET", "/"+bucket+block, "", nil); !strings.Contains(string(stored), want) {
			t.Errorf("%s: %s", bucket, stored)
		}
	}
	live = false
	check(access, []row{{"role that cannot be read", signed("GET", "/records/a%20b%2B.txt", ""), 500, "InternalError"}})
}
