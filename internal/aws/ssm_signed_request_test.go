package aws

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"
)

// Signs actual SSM wire bytes; Authenticate verifies them before Gateway sees
// any authority. No direct context injection or skipped provider auth is used.
func positiveCommandSigned(c STSCredentials, operation, body string) *http.Request {
	at := time.Now().UTC()
	r := httptest.NewRequest("POST", "http://127.0.0.1:4566/", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-amz-json-1.1")
	r.Header.Set("X-Amz-Date", at.Format("20060102T150405Z"))
	r.Header.Set("X-Amz-Security-Token", c.SessionToken)
	r.Header.Set("X-Amz-Target", "AmazonSSM."+operation)
	headers := "content-type;host;x-amz-date;x-amz-security-token;x-amz-target"
	canonical := "content-type:application/x-amz-json-1.1\nhost:127.0.0.1:4566\nx-amz-date:" + r.Header.Get("X-Amz-Date") + "\nx-amz-security-token:" + c.SessionToken + "\nx-amz-target:AmazonSSM." + operation + "\n"
	digest := sha256.Sum256([]byte(body))
	request := "POST\n/\n\n" + canonical + "\n" + headers + "\n" + hex.EncodeToString(digest[:])
	hash := sha256.Sum256([]byte(request))
	date := at.Format("20060102")
	scope := date + "/us-east-1/ssm/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + r.Header.Get("X-Amz-Date") + "\n" + scope + "\n" + hex.EncodeToString(hash[:])
	key := sdkHMAC(sdkHMAC(sdkHMAC([]byte("AWS4"+c.SecretAccessKey), date), "us-east-1"), "ssm")
	signature := sdkHMAC(sdkHMAC(key, "aws4_request"), toSign)
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%x", c.AccessKeyID, scope, headers, signature))
	return r
}
