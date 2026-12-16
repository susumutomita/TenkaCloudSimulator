package aws

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExecuteAPIUsesOnlyBoundInvocation(t *testing.T) {
	a := LocalExecuteAPI{"127.0.0.1:43210", "us-east-1", "LOCALTEST", "fixture-only"}
	body := []byte(`{"item":"record"}`)
	for _, headers := range []string{"host;x-amz-date", "content-type;host;x-amz-date", "content-type;host;x-amz-content-sha256;x-amz-date"} {
		r := httptest.NewRequest("POST", "https://"+a.host+"/orders", nil)
		now := time.Now().UTC()
		stamp := now.Format("20060102T150405Z")
		s := sdkSignature{key: a.key, region: a.region, service: "execute-api", date: stamp[:8], scope: stamp[:8] + "/" + a.region + "/execute-api/aws4_request", headers: headers}
		r.Header.Set("X-Amz-Date", stamp)
		r.Header.Set("Content-Type", "application/json")
		hash := sha256.Sum256(body)
		payload := hex.EncodeToString(hash[:])
		r.Header.Set("X-Amz-Content-Sha256", payload)
		mac := signatureMAC(s, a.secret, stamp, r.Method, r.URL.Path, "", signedHeaderBlock(r, strings.Split(headers, ";")), payload)
		r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", a.key, s.scope, headers, mac))
		if !a.Authorize(r, body) {
			t.Fatalf("signed %s rejected", headers)
		}
		if a.Authorize(r, []byte("{}")) {
			t.Fatal("body mismatch accepted")
		}
		r.Host = "127.0.0.1:23456"
		if a.Authorize(r, body) {
			t.Fatal("wrong host")
		}
		r.Host = a.host
		r.URL.Path = "/shipments"
		if a.Authorize(r, body) {
			t.Fatal("wrong path")
		}
	}
}

func TestLocalServiceTargetsAreExplicit(t *testing.T) {
	routes := &ServiceRoutes{external: map[string]bool{"dynamodb": true, "ssm": false}}
	if !routes.DelegatesTarget("DynamoDB_20120810.GetItem") {
		t.Fatal("missing selected target")
	}
	for _, target := range []string{"AmazonSSM.GetParameter", "AWSCognitoIdentityProviderService.DescribeUserPool", "Unknown.Read"} {
		if routes.DelegatesTarget(target) {
			t.Fatal("crossed service boundary")
		}
	}
}

func TestExecuteAPIBindsOnlySupportedRegions(t *testing.T) {
	for _, region := range append([]string{"", "unsupported"}, Regions...) {
		_, err := NewLocalExecuteAPI(strings.Repeat("x", 40), "127.0.0.1:4566", region)
		if (err != nil) != (region == "" || region == "unsupported") {
			t.Fatalf("unexpected admission for %q", region)
		}
	}
}
