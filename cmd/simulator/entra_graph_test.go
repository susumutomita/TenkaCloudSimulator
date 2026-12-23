package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Both sides use the real CLI and an isolated CA. The operator credential
// stays with the directory; a second registration must not overwrite output.
func TestEntraGraphDirectoryIntegration(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "directory")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"entra-graph", "serve", "--directory", dir}, io.Discard) }()
	for {
		if st, err := os.Stat(filepath.Join(dir, "endpoint")); err == nil && st.Size() > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("server stopped: %v", err)
		case <-ctx.Done():
			t.Fatal("server did not start")
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("directory still running")
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Error("directory settings survived shutdown")
		}
	})
	dst := filepath.Join(parent, "result.json")
	args := []string{"entra-graph", "register-application", "--directory", dir, "--permission", "Application.Read.All", "--display-name", "Inventory client", "--output", dst}
	if err := run(ctx, args, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Without an option there is no sign-in for the applications.
	for _, name := range []string{"saml.json", "login-code"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Error("unexpected file", name, err)
		}
	}
	if info, err := os.Stat(dst); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("expected private registration result")
	}
	data, err := os.ReadFile(dst)
	var config map[string]string
	if err != nil || json.Unmarshal(data, &config) != nil || len(config) != 3 || config["clientSecret"] == "" || !graphRegisterID.MatchString(config["clientId"]) || !graphRegisterID.MatchString(config["tenantId"]) {
		t.Fatal("invalid registration result")
	}
	if run(ctx, args, io.Discard) == nil {
		t.Error("reused output path")
	}
	if run(ctx, []string{"entra-graph", "serve", "--directory", dir}, io.Discard) == nil {
		t.Error("adopted active directory")
	}
}
