package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/xml"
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
	headers := "host:" + r.Host + "\nx-amz-content-sha256:" + payload + "\nx-amz-date:" + stamp + "\nx-amz-security-token:" + c.SessionToken + "\n"
	const names = "host;x-amz-content-sha256;x-amz-date;x-amz-security-token"
	scope := stamp[:8] + "/" + region + "/s3/aws4_request"
	request := method + "\n" + r.URL.EscapedPath() + "\n" + r.URL.Query().Encode() + "\n" + headers + "\n" + names + "\n" + payload
	key := []byte("AWS4" + c.SecretAccessKey)
	for _, part := range append(strings.Split(scope, "/"), fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", stamp, scope, sha256.Sum256([]byte(request)))) {
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	for name, value := range map[string]string{"X-Amz-Content-Sha256": payload, "X-Amz-Date": stamp, "X-Amz-Security-Token": c.SessionToken,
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
		status(t, s, "PUT", "/"+bucket+"/a%20b.txt", "content of "+bucket, 200, nil)
	}
	access, err := NewAccess(s.Config.Handler, strings.Repeat("a", 64), false)
	if err != nil {
		t.Fatal(err)
	}
	live := true
	c, err := access.sdk.Issue(aws.STSSessionRequest{Principal: "player", RoleARN: "arn:aws:iam::000000000000:role/player", RoleID: "AROA-player", SessionName: "drill", Duration: 15 * time.Minute,
		Validate: func(context.Context) error {
			if !live {
				return http.ErrNoCookie
			}
			return nil
		}, Snapshot: func(context.Context) (core.Policy, error) {
			return core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"s3:*"}, Resource: core.StringList{"arn:aws:s3:::records", "arn:aws:s3:::records/*"}}}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	const block = "?publicAccessBlock"
	now, open := time.Now(), `<PublicAccessBlockConfiguration><BlockPublicAcls>false</BlockPublicAcls></PublicAccessBlockConfiguration>`
	forged, unknown := c, c
	forged.SecretAccessKey, unknown.AccessKeyID = strings.Repeat("0", 64), "TCSIMASIA"+strings.Repeat("0", 32)
	signed := func(method, target, body string) *http.Request {
		return signedS3(c, now, "us-east-1", method, target, body)
	}
	changed := func(r *http.Request, change func(*http.Request)) *http.Request { change(r); return r }
	for _, want := range []struct {
		name    string
		request *http.Request
		status  int
		code    string
	}{
		{"object", signed("GET", "/records/a%20b.txt", ""), 200, ""},
		{"change", signed("PUT", "/records"+block, open), 200, ""},
		{"read", signed("GET", "/records"+block, ""), 200, ""},
		{"object of another bucket", signed("GET", "/private/a%20b.txt", ""), 403, "AccessDenied"},
		{"change of another bucket", signed("PUT", "/private"+block, open), 403, "AccessDenied"},
		{"allowed by the policy, not served", signed("PUT", "/records/new.txt", "x"), 501, "NotImplemented"},
		{"list", signed("GET", "/records?list-type=2", ""), 501, "NotImplemented"},
		{"remove the block", signed("DELETE", "/records"+block, ""), 501, "NotImplemented"},
		{"two spellings", signed("GET", "/records/%61%20b.txt", ""), 501, "NotImplemented"},
		{"wrong secret", signedS3(forged, now, "us-east-1", "GET", "/records/a%20b.txt", ""), 403, "SignatureDoesNotMatch"},
		{"object signed, bucket sent", changed(signed("GET", "/records/a%20b.txt", ""), func(r *http.Request) { r.URL.Path = "/private/a b.txt" }), 403, "SignatureDoesNotMatch"},
		{"header added", changed(signed("GET", "/records/a%20b.txt", ""), func(r *http.Request) { r.Header.Set("X-Amz-Checksum-Mode", "ENABLED") }), 403, "SignatureDoesNotMatch"},
		{"payload not hashed", changed(signed("PUT", "/records"+block, open), func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD") }), 403, "SignatureDoesNotMatch"},
		{"unknown key", signedS3(unknown, now, "us-east-1", "GET", "/records/a%20b.txt", ""), 403, "InvalidAccessKeyId"},
		{"other token", changed(signed("GET", "/records/a%20b.txt", ""), func(r *http.Request) { r.Header.Set("X-Amz-Security-Token", "other") }), 403, "InvalidAccessKeyId"},
		{"old", signedS3(c, now.Add(-6*time.Minute), "us-east-1", "GET", "/records/a%20b.txt", ""), 403, "RequestTimeTooSkewed"},
		{"early", signedS3(c, now.Add(6*time.Minute), "us-east-1", "GET", "/records/a%20b.txt", ""), 403, "RequestTimeTooSkewed"},
		{"unserved Region", signedS3(c, now, "eu-central-1", "GET", "/records/a%20b.txt", ""), 400, "AuthorizationHeaderMalformed"},
		{"second identity", changed(signed("GET", "/records/a%20b.txt", ""), func(r *http.Request) { r.Header.Set("X-Simulator-Token", "any") }), 400, "InvalidRequest"},
	} {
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
	for bucket, want := range map[string]string{"records": "<BlockPublicAcls>false<", "private": "<BlockPublicAcls>true<"} {
		if _, stored := call(t, s, "GET", "/"+bucket+block, "", nil); !strings.Contains(string(stored), want) {
			t.Errorf("%s: %s", bucket, stored)
		}
	}
	live = false
	w := httptest.NewRecorder()
	access.ServeHTTP(w, signed("GET", "/records/a%20b.txt", ""))
	if w.Code != 403 || !strings.Contains(w.Body.String(), "InvalidAccessKeyId") {
		t.Errorf("a session of a deleted role: %d %s", w.Code, w.Body)
	}
}
