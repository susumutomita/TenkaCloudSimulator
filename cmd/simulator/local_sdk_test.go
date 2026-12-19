package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSSMLocalKeyLifetime(t *testing.T) {
	dir := t.TempDir()
	key, token, state := dir+"/ssm.key", dir+"/operator", dir+"/state.db"
	load := func() []byte {
		t.Helper()
		b, err := loadSSMKey(key, token, state)
		if err != nil || len(b) != 32 {
			t.Fatal("expected local service key", err)
		}
		return b
	}
	first := load()
	if !bytes.Equal(first, load()) {
		t.Fatal("service key changed on restart")
	}
	if err := os.Symlink(key, dir+"/link"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir + "/link", token, state, dir} {
		if _, err := loadSSMKey(path, token, state); err == nil {
			t.Fatal("accepted unsafe path")
		}
	}
	if err := os.Chmod(key, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSSMKey(key, token, state); err == nil {
		t.Fatal("accepted a shared key")
	}
	if err := os.Chmod(key, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSSMKey(key, token, state); err == nil {
		t.Fatal("replaced an invalid key")
	}
}

func TestLocalSDKRejectsIncompatibleModes(t *testing.T) {
	dir := t.TempDir()
	for _, option := range []string{"--ssm-key-file", "--aws-sdk-dir"} {
		for _, conflict := range []string{"--allow-remote", "--unsafe-no-auth", "--show-token", "--listen=0.0.0.0:0"} {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := run(ctx, []string{"--listen=127.0.0.1:0", "--state", dir + "/state", "--token-file", dir + "/token", option, dir + "/private", conflict}, io.Discard); err == nil {
				t.Fatal("unexpectedly allowed", option, conflict)
			}
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("invalid flags created files")
	}
}

func TestLocalSDKListenerLifecycle(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, "sdk")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := readyOutput{make(chan string, 16)}
	done := make(chan error, 1)
	args := []string{"--listen", "127.0.0.1:0", "--aws-sdk-dir", profile, "--ssm-key-file", dir + "/key", "--state", dir + "/state", "--token-file", dir + "/operator"}
	go func() { done <- run(ctx, args, out) }()
	deadline := time.After(45 * time.Second)
	var endpoint string
	for endpoint == "" {
		select {
		case line := <-out.ready:
			if _, v, ok := strings.Cut(line, "AWS simulation endpoint "); ok {
				endpoint = strings.TrimSpace(v)
			}
		case err := <-done:
			t.Fatal("listener failed", err)
		case <-deadline:
			t.Fatal("listener was not ready")
		}
	}
	read := func(name string) string {
		t.Helper()
		file := filepath.Join(profile, name)
		if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("not a private file", name)
		}
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !strings.HasPrefix(endpoint, "https://127.0.0.1:") || strings.TrimSpace(read("endpoint")) != endpoint || !strings.Contains(read("config"), endpoint) || !strings.Contains(read("emulator_credentials"), "TCSIMOPERATOR") {
		t.Fatal("incomplete SDK profile")
	}
	for _, setting := range []string{"request_checksum_calculation = when_required", "addressing_style = path", "payload_signing_enabled = true"} {
		if !strings.Contains(read("config"), setting) {
			t.Fatalf("missing S3 profile option %q", setting)
		}
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(read("ca.pem"))) {
		t.Fatal("missing CA")
	}
	c := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	defer c.CloseIdleConnections()
	resp, err := c.Get(endpoint + "/_simulator/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatal("unauthenticated health status", resp.StatusCode)
	}
	token, err := os.ReadFile(dir + "/operator")
	if err != nil || !strings.Contains(read("emulator_credentials"), "aws_secret_access_key = "+strings.TrimSpace(string(token))+"\n") {
		t.Fatal("profile identity does not match operator")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/_simulator/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Simulator-Token", strings.TrimSpace(string(token)))
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal("health status", resp.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-deadline:
		t.Fatal("shutdown timeout")
	}
	if _, err := os.Stat(profile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("profile survived shutdown")
	}
	if _, err := os.Stat(dir + "/key"); err != nil {
		t.Fatal("service key must survive shutdown")
	}
}

func TestLocalSDKViewersRequireEphemeralProfile(t *testing.T) {
	dir := t.TempDir()
	for _, flags := range [][]string{
		{"--state=:memory:"},
		{"--state", dir + "/persistent", "--aws-sdk-dir", dir + "/sdk"},
	} {
		args := append([]string{"--listen=127.0.0.1:0", "--token-file", dir + "/operator", "--aws-route=cloudfront.viewers=aws-emulator"}, flags...)
		if err := run(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "ephemeral simulator with --aws-sdk-dir") {
			t.Fatalf("expected viewer profile rejection, got %v", err)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("invalid viewer flags created state")
	}
}
