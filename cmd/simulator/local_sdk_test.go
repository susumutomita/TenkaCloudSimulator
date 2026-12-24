package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// The profile holds the operator token, so it must not outlive the server.
func TestLocalSDKProfileIsRemovedAfterABrokenPipe(t *testing.T) {
	start := func(t *testing.T) (profile string, args []string) {
		dir := t.TempDir()
		profile = filepath.Join(dir, "sdk")
		return profile, []string{"--listen", "127.0.0.1:0", "--state", filepath.Join(dir, "state.db"),
			"--token-file", filepath.Join(dir, "token"), "--aws-sdk-dir", profile}
	}
	removed := func(t *testing.T, profile string) {
		t.Helper()
		if _, err := os.Lstat(profile); !os.IsNotExist(err) {
			t.Error("the SDK profile is still there", err)
		}
	}
	closedPipe := func(t *testing.T) *os.File {
		t.Helper()
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		reader.Close()
		t.Cleanup(func() { writer.Close() })
		return writer
	}

	t.Run("before the start lines", func(t *testing.T) {
		t.Parallel()
		profile, args := start(t)
		command, message := brokenPipeCommand(t, args...)
		command.Stdout = closedPipe(t)
		_ = command.Run()
		if command.ProcessState.ExitCode() != 1 || !strings.Contains(message.String(), "could not print the console and endpoint addresses") {
			t.Errorf("%v: %s", command.ProcessState, message)
		}
		removed(t, profile)
	})

	// As after `2>&1 | head -5`: the server goes on, also when it writes a log line.
	t.Run("after the start lines", func(t *testing.T) {
		t.Parallel()
		profile, args := start(t)
		command, _ := brokenPipeCommand(t, args...)
		command.Stderr = closedPipe(t)
		output, err := command.StdoutPipe()
		if err != nil || command.Start() != nil {
			t.Fatal("the server does not start", err)
		}
		endpoint, lines := "", bufio.NewScanner(output)
		for endpoint == "" && lines.Scan() {
			_, endpoint, _ = strings.Cut(lines.Text(), "AWS simulation endpoint ")
		}
		output.Close()
		ca, err := os.ReadFile(filepath.Join(profile, "ca.pem"))
		roots := x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(ca) {
			t.Fatal("no certificate", err)
		}
		// The server logs the handshake that this client refuses.
		untrusting := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool()}}}
		if _, err := untrusting.Get(endpoint + "/_simulator/health"); err == nil {
			t.Fatal("a client without the certificate connected")
		}
		transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DisableKeepAlives: true}
		client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
		for range 3 {
			response, err := client.Get(endpoint + "/_simulator/health")
			if err != nil {
				t.Fatal("the server stopped", err)
			}
			response.Body.Close()
			time.Sleep(50 * time.Millisecond)
		}
		if err := command.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := command.Wait(); err != nil {
			t.Error("the server did not stop cleanly", err)
		}
		removed(t, profile)
	})
}

func TestTheListenerHasNoPortOfAFunction(t *testing.T) {
	port := func(address string, emulator bool) int {
		l, err := listenApart(address, emulator)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		return l.Addr().(*net.TCPAddr).Port
	}
	for range 20 {
		if got := port("127.0.0.1:0", true); got < apartFrom || got >= apartTo {
			t.Fatalf("port %d", got)
		}
	}
	chosen := port("127.0.0.1:0", false)
	if got := port(fmt.Sprintf("127.0.0.1:%d", chosen), true); got != chosen {
		t.Errorf("port %d in place of %d", got, chosen)
	}
}
