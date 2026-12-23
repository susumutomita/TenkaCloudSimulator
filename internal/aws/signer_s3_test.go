package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// checkSignedPackage verifies a signed archive of one index.py with nothing but its own bytes.
func checkSignedPackage(t *testing.T, signed []byte, code string) {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(signed), int64(len(signed)))
	if err != nil || len(archive.File) != 2 {
		t.Fatal(archive, err)
	}
	entries := map[string][]byte{}
	for _, f := range archive.File {
		r, _ := f.Open()
		entries[f.Name], _ = io.ReadAll(r)
	}
	var env struct {
		Payload, Protected, Signature string
		Header                        struct{ X5C [][]byte }
	}
	if err := json.Unmarshal(entries["META-INF/tenkacloud-simulator-signature.json"], &env); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(env.Header.X5C[0])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha512.Sum384([]byte(env.Protected + "." + env.Payload))
	raw, _ := base64.RawURLEncoding.DecodeString(env.Signature)
	if len(raw) != 96 || !ecdsa.Verify(cert.PublicKey.(*ecdsa.PublicKey), digest[:], new(big.Int).SetBytes(raw[:48]), new(big.Int).SetBytes(raw[48:])) {
		t.Fatal("the signature does not verify with its certificate")
	}
	manifest, _ := base64.RawURLEncoding.DecodeString(env.Payload)
	if want := fmt.Sprintf(`{"sha384":{"index.py":"%x"}}`, sha512.Sum384([]byte(code))); string(entries["index.py"]) != code || string(manifest) != want {
		t.Fatalf("entry %q manifest %s", entries["index.py"], manifest)
	}
}

func TestSignerStartSigningJobSignsAVersionOfANativeObject(t *testing.T) {
	state, s3 := s3TestState(t)
	s3Enable(t, s3, "Enabled")
	var source bytes.Buffer
	w := zip.NewWriter(&source)
	f, _ := w.Create("index.py")
	_, _ = io.WriteString(f, "first")
	_ = w.Close()
	archive, err := s3.Put("versions-test", "app.zip", "application/zip", source.Bytes(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	text, err := s3.Put("versions-test", "app.zip", "text/plain", []byte("not an archive"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	denied := ""
	engine, err := catalog.New(state.Database(), catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "builder", SignerS3: LocalSignerS3,
		Authorize: func(_ context.Context, _, action, _ string) (string, error) {
			return map[bool]string{true: "explicit-deny", false: "allowed"}[action == denied], nil
		}}, slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "signer" }))
	if err == nil {
		err = s3.Create("signed-out", "us-east-1")
	}
	if err != nil {
		t.Fatal(err)
	}
	call := func(status int, method, path string, input any) (out map[string]any) {
		t.Helper()
		var body []byte
		if input != nil {
			body, _ = json.Marshal(input)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261223/us-east-1/signer/aws4_request, SignedHeaders=host, Signature=0")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		if _ = json.Unmarshal(w.Body.Bytes(), &out); w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return out
	}
	start := func(status int, token, bucket, version string) string {
		t.Helper()
		return fmt.Sprint(call(status, "POST", "/signing-jobs", map[string]any{"profileName": "release", "clientRequestToken": token,
			"source":      map[string]any{"s3": map[string]any{"bucketName": bucket, "key": "app.zip", "version": version}},
			"destination": map[string]any{"s3": map[string]any{"bucketName": "signed-out", "prefix": "signed/"}}})["jobId"])
	}
	call(200, "PUT", "/signing-profiles/release", map[string]any{"platformId": "AWSLambda-SHA384-ECDSA"})
	id := start(200, "one", "versions-test", archive.ID)
	signed, err := s3.Get("signed-out", "signed/"+id+".zip", "")
	if err != nil {
		t.Fatal(err)
	}
	checkSignedPackage(t, signed.Data, "first")

	// The token repeats the first answer; refused and denied calls leave no job and no object.
	if again := start(200, "one", "versions-test", text.ID); again != id {
		t.Fatal(again)
	}
	start(400, "two", "versions-test", text.ID)
	start(400, "two", "signed-out", "null")
	start(404, "two", "versions-test", "missing")
	for _, denied = range []string{"signer:StartSigningJob", "s3:GetObjectVersion", "s3:PutObject"} {
		start(403, "two", "versions-test", archive.ID)
	}
	denied = ""
	call(200, "PUT", "/signing-jobs/"+id+"/revoke", map[string]any{"reason": "withdrawn"})
	job, jobs := call(200, "GET", "/signing-jobs/"+id, nil), call(200, "GET", "/signing-jobs", nil)["jobs"].([]any)
	want := fmt.Sprint(map[string]any{"s3": map[string]any{"bucketName": "signed-out", "key": "signed/" + id + ".zip"}})
	var objects int
	_ = state.Database().QueryRow("SELECT count(*) FROM objects WHERE bucket='signed-out'").Scan(&objects)
	if objects != 1 || len(jobs) != 1 || jobs[0].(map[string]any)["isRevoked"] != true || fmt.Sprint(job["signedObject"]) != want || job["status"] != "Succeeded" {
		t.Fatal(objects, jobs, job)
	}
}
