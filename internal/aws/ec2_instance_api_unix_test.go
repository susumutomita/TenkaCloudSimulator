//go:build linux || darwin

package aws

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// instanceRequest signs a request to an AWS endpoint name as an SDK in a guest does.
func instanceRequest(credentials STSCredentials, method, url, payload, body string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(method, url, strings.NewReader(body))
	r.TLS, r.URL.Scheme, r.URL.Host, r.RequestURI = nil, "", "", r.URL.RequestURI() // as the proxy of the guest forwards it
	stamp := time.Now().UTC().Format("20060102T150405Z")
	r.Header.Set("X-Amz-Date", stamp)
	r.Header.Set("X-Amz-Security-Token", credentials.SessionToken)
	r.Header.Set("X-Amz-Content-Sha256", payload)
	names := []string{"host", "x-amz-content-sha256", "x-amz-date", "x-amz-security-token"}
	for name, value := range headers {
		r.Header.Set(name, value)
		names = append(names, strings.ToLower(name))
	}
	slices.Sort(names)
	s := sdkSignature{key: credentials.AccessKeyID, date: stamp[:8], region: "us-east-1", service: "s3", headers: strings.Join(names, ";")}
	s.scope = s.date + "/us-east-1/s3/aws4_request"
	mac := signatureMAC(s, credentials.SecretAccessKey, stamp, method, r.URL.EscapedPath(), r.URL.Query().Encode(), signedHeaderBlock(r, names), payload)
	r.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", s.key, s.scope, s.headers, hex.EncodeToString(mac)))
	return r
}

func TestInstanceRoleReachesItsBucketFromTheGuest(t *testing.T) {
	f := newEMRFixture(t)
	role := f.role("web", emrEC2Trust, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::backup/*"}]}`)
	profile := f.profile("web", role)
	for _, bucket := range []string{"backup", "private"} {
		if err := f.s3.Create(bucket, "us-east-1"); err != nil {
			t.Fatal(err)
		}
	}
	owner := leaseOwner()
	owner.ProfileName, owner.ProfileID = profile.InstanceProfileName, profile.InstanceProfileID
	authority := NewSTSAuthority(strings.Repeat("o", 64))
	gateway := &Gateway{Store: f.state, S3: f.s3, Roles: f.iam, Identities: core.NewIdentities(f.state)}
	api := new(InstanceAPI)
	service := &ec2MetadataService{ctx: t.Context(), owner: owner, tokens: map[string]time.Time{"t": time.Now().Add(time.Hour)}, api: api, role: &instanceRole{api: api, db: f.state.Database(), owner: owner}}
	send := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		service.ServeHTTP(w, r)
		return w
	}
	metadata := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-aws-ec2-metadata-token", "t")
		return send(r)
	}
	empty := payloadHash(nil)
	if w := send(httptest.NewRequest("GET", "http://s3.us-east-1.amazonaws.com/", nil)); w.Code != 503 {
		t.Fatal("API before its identities", w.Code)
	}
	api.Admit(authority, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, _, err := authority.AuthenticateRouted(r, nil)
		if err != nil {
			RefuseSignedS3(w, r, err)
			return
		}
		gateway.serveS3(w, request)
	}))

	if w := metadata("/latest/meta-data/iam/security-credentials/"); w.Code != 200 || w.Body.String() != "web" {
		t.Fatal(w.Code, w.Body)
	}
	if w := metadata("/latest/meta-data/iam/info"); !strings.Contains(w.Body.String(), profile.Arn) {
		t.Fatal(w.Code, w.Body)
	}
	if w := metadata("/latest/meta-data/iam/security-credentials/other"); w.Code != 404 {
		t.Fatal("credentials of another role", w.Code)
	}
	var answer struct{ Code, AccessKeyId, SecretAccessKey, Token, Expiration string }
	first := metadata("/latest/meta-data/iam/security-credentials/web").Body.String()
	if err := json.Unmarshal([]byte(first), &answer); err != nil || answer.Code != "Success" || first != metadata("/latest/meta-data/iam/security-credentials/web").Body.String() {
		t.Fatal(err, "credentials are not those of the next question")
	}
	credentials := STSCredentials{AccessKeyID: answer.AccessKeyId, SecretAccessKey: answer.SecretAccessKey, SessionToken: answer.Token}

	checksum := base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE([]byte("seed data"))))
	trailer := map[string]string{"X-Amz-Trailer": "x-amz-checksum-crc32", "X-Amz-Decoded-Content-Length": "9", "Content-Encoding": "aws-chunked", "X-Amz-Sdk-Checksum-Algorithm": "CRC32"}
	crt := map[string]string{"Content-Length": "0", "Amz-Sdk-Request": "attempt=1", "X-Amz-Checksum-Mode": "enabled"} // what "aws s3 cp" signs
	framed := "4\r\nseed\r\n5\r\n data\r\n0\r\nx-amz-checksum-crc32:" + checksum + "\r\n\r\n"
	for _, tt := range []struct {
		name string
		r    *http.Request
		code int
		text string
	}{
		{"upload with a trailer", instanceRequest(credentials, "PUT", "https://backup.s3.us-east-1.amazonaws.com/a%20b.sql", unsignedTrailer, framed, trailer), 200, ""},
		{"read by path", instanceRequest(credentials, "GET", "https://s3.us-east-1.amazonaws.com/backup/a%20b.sql", empty, "", nil), 200, "seed data"},
		{"read at the metadata address", instanceRequest(credentials, "GET", "http://169.254.169.254/backup/a%20b.sql", empty, "", nil), 200, "seed data"},
		{"unsigned at the metadata address", httptest.NewRequest("GET", "http://169.254.169.254/backup/a%20b.sql", nil), 401, ""},
		{"read by host", instanceRequest(credentials, "GET", "https://backup.s3.amazonaws.com/a%20b.sql", empty, "", nil), 200, "seed data"},
		{"read by the AWS CLI", instanceRequest(credentials, "GET", "https://backup.s3.us-east-1.amazonaws.com/a%20b.sql", unsignedPayload, "", crt), 200, "seed data"},
		{"upload in parts", instanceRequest(credentials, "POST", "https://backup.s3.us-east-1.amazonaws.com/x?uploads", unsignedPayload, "", nil), 200, "<UploadId>"},
		{"read by a dual-stack host", instanceRequest(credentials, "GET", "https://backup.s3.dualstack.us-east-1.amazonaws.com/a%20b.sql", empty, "", nil), 200, "seed data"},
		{"another kind of S3 host", instanceRequest(credentials, "GET", "https://reports.s3-accesspoint.us-east-1.amazonaws.com/backup/a%20b.sql", empty, "", nil), 501, "NotImplemented"},
		{"another bucket", instanceRequest(credentials, "GET", "https://private.s3.amazonaws.com/a%20b.sql", empty, "", nil), 403, "AccessDenied"},
		{"an action outside the policy", instanceRequest(credentials, "DELETE", "https://backup.s3.amazonaws.com/a%20b.sql", empty, "", nil), 403, "AccessDenied"},
		{"changed content", instanceRequest(credentials, "PUT", "https://backup.s3.amazonaws.com/x", unsignedTrailer, strings.Replace(framed, "seed", "sEed", 1), trailer), 400, "BadDigest"},
		{"cut content", instanceRequest(credentials, "PUT", "https://backup.s3.amazonaws.com/x", unsignedTrailer, framed[:12], trailer), 400, "InvalidRequest"},
		{"another secret", instanceRequest(STSCredentials{AccessKeyID: credentials.AccessKeyID, SecretAccessKey: "x", SessionToken: credentials.SessionToken}, "GET", "https://backup.s3.amazonaws.com/x", empty, "", nil), 403, "SignatureDoesNotMatch"},
	} {
		if w := send(tt.r); w.Code != tt.code || !strings.Contains(w.Body.String(), tt.text) {
			t.Fatalf("%s: %d %s", tt.name, w.Code, w.Body)
		}
	}
	// A body without a signed hash is for TLS and for the network of the guest.
	for _, plain := range []*http.Request{
		instanceRequest(credentials, "PUT", "http://127.0.0.1:4566/backup/x", unsignedTrailer, framed, trailer),
		instanceRequest(credentials, "PUT", "http://127.0.0.1:4566/backup/x", unsignedPayload, "seed data", nil),
	} {
		if _, _, err := authority.AuthenticateRouted(plain, nil); err == nil {
			t.Fatal("unsigned body without TLS")
		}
	}

	// The credentials follow the role: its trust and the profile.
	if err := f.iam.UpdateTrust(t.Context(), "web", emrSvcTrust); err != nil {
		t.Fatal(err)
	}
	if w := metadata("/latest/meta-data/iam/security-credentials/web"); w.Code != 200 || !strings.Contains(w.Body.String(), "AssumeRoleUnauthorizedAccess") || strings.Contains(w.Body.String(), "Token") {
		t.Fatal(w.Code, w.Body)
	}
	if err := f.iam.ChangeInstanceProfileRole(t.Context(), "web", profile.InstanceProfileID, role.RoleName, role.RoleID, false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/latest/meta-data/iam/security-credentials/", "/latest/meta-data/iam/info"} {
		if w := metadata(path); w.Code != 404 {
			t.Fatal(path, w.Code)
		}
	}
}

func TestMetadataTokensStayBounded(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 24*time.Hour)
	defer cancel()
	service := &ec2MetadataService{ctx: ctx, tokens: map[string]time.Time{}}
	issue := func(ttl int) string {
		r := httptest.NewRequest("PUT", "/latest/api/token", nil)
		r.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", fmt.Sprint(ttl))
		w := httptest.NewRecorder()
		service.ServeHTTP(w, r)
		token, _ := io.ReadAll(w.Body)
		if _, kept := service.tokens[string(token)]; w.Code != 200 || !kept || len(service.tokens) > metadataTokens || len(service.issued) != len(service.tokens) {
			t.Fatal(w.Code, kept, len(service.tokens), len(service.issued))
		}
		return string(token)
	}
	kept := func(token string) bool { _, ok := service.tokens[token]; return ok }
	oldest := issue(21600)
	ended := issue(1)
	last := ""
	for i := range metadataTokens - 2 {
		last = issue(21000 - i) // so the newest ends first
	}
	service.tokens[ended] = time.Now()
	if issue(300); !kept(oldest) || kept(ended) {
		t.Fatal("a live token went before one that has ended")
	}
	if issue(300); kept(oldest) || !kept(last) {
		t.Fatal("the oldest token must go first")
	}
}
