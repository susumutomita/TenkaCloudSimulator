package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExternalSAMLProvider(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "fixture")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(81), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"entra-saml", "--fixture-dir", dir, "--entity-id", "urn:library:checkout", "--acs-url", "https://127.0.0.1:24680/receive", "--signing-certificate", base64.StdEncoding.EncodeToString(der)}
	for _, tc := range []struct {
		index int
		value string
	}{
		{2, "relative"}, {2, parent}, {4, "https://service.invalid"}, {6, "https://example.invalid/receive"}, {6, "http://127.0.0.1:8100/receive"}, {8, "invalid"}, {8, "ABCD"},
	} {
		bad := append([]string{}, args...)
		bad[tc.index] = tc.value
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		var output bytes.Buffer
		err := run(ctx, bad, &output)
		cancel()
		if err == nil || output.Len() != 0 {
			t.Fatalf("accepted invalid input %d", tc.index)
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatal("fixture directory left after failed start")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	go func() { err := run(ctx, args, writer); writer.CloseWithError(err); done <- err }()
	var ready map[string]string
	if err := json.NewDecoder(reader).Decode(&ready); err != nil {
		t.Fatal(err)
	}
	if len(ready) != 4 || ready["subject"] == "" || !strings.HasSuffix(ready["email"], ".entra.invalid") || ready["entraMetadataUrl"] == "" || ready["signInUrl"] == "" {
		t.Fatal("unexpected readiness output")
	}
	for _, name := range []string{"local-ca.pem", "login-code"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() == 0 {
			t.Fatalf("missing private file %s", name)
		}
	}
	ca, err := os.ReadFile(filepath.Join(dir, "local-ca.pem"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("missing local CA")
	}
	client := localSAMLSetupNativeClient(t, roots, ready["entraMetadataUrl"])
	response, err := client.Get(ready["entraMetadataUrl"])
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(data), ready["signInUrl"]) {
		t.Fatal("SAML metadata is not reachable")
	}
	response, err = client.Get(ready["signInUrl"])
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode < 400 {
		t.Fatal("unsigned request accepted")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("expected clean shutdown")
	}
}

func TestDeferredRegistrationFromPrivateFile(t *testing.T) {
	parent := t.TempDir()
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "fixture")
	args := []string{"entra-saml", "--fixture-dir", dir, "--wait-for-sp"}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	input, out := io.Pipe()
	defer input.Close()
	done := make(chan error, 1)
	go func() { err := run(ctx, args, out); out.CloseWithError(err); done <- err }()
	dec := json.NewDecoder(input)
	var ready map[string]string
	if err := dec.Decode(&ready); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "login-code")); !os.IsNotExist(err) {
		t.Fatal("unexpected code before registration")
	}
	roots := x509.NewCertPool()
	ca, err := os.ReadFile(filepath.Join(dir, "local-ca.pem"))
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("missing CA")
	}
	client := localSAMLSetupNativeClient(t, roots, ready["entraMetadataUrl"])
	res, err := client.Get(ready["entraMetadataUrl"])
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("metadata must be available before SP registration")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(10), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"EntityID": "urn:library:shelf", "ACS": "https://127.0.0.1:24567/login", "LogoutACS": "https://127.0.0.1:24567/logout", "SigningCertificateDER": der})
	if err != nil || os.WriteFile(dir+".tmp", data, 0600) != nil || os.Rename(dir+".tmp", dir+".sp.json") != nil {
		t.Fatal("could not enroll")
	}
	var reply map[string]bool
	if dec.Decode(&reply) != nil || !reply["registered"] {
		t.Fatal("SP was not registered")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), args, io.Discard); err == nil {
		t.Fatal("stale registration accepted")
	}
}
