package main

import (
	"crypto/x509"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

func TestLocalSAMLInteractiveIsExplicitAndRequiresLogout(t *testing.T) {
	args := localSAMLSetupTestArgs(localSAMLSetupTestRoot(t), "https://127.0.0.1:18443/callback")
	if _, err := parseLocalSAMLSetup(append(args, "--interactive"), io.Discard); err == nil {
		t.Fatal("interactive run without logout")
	}
	args = append(args, "--logout-url", "https://127.0.0.1:18443/signed-out")
	if _, err := parseLocalSAMLSetup(append(args, "--parallel-sign-ins"), io.Discard); err == nil {
		t.Fatal("parallel sign-ins enabled outside interactive mode")
	}
	if cfg, err := parseLocalSAMLSetup(append(args, "--interactive", "--parallel-sign-ins"), io.Discard); err != nil || !cfg.interactive || !cfg.parallelSignIns {
		t.Fatal("explicit parallel sign-ins unavailable")
	}
	if cfg, err := parseLocalSAMLSetup(args, io.Discard); err != nil || cfg.interactive {
		t.Fatal("changed default setup mode")
	}
	if cfg, err := parseLocalSAMLSetup(append(args, "--interactive"), io.Discard); err != nil || !cfg.interactive || cfg.parallelSignIns {
		t.Fatal("could not select interactive setup")
	}
	now := time.Now()
	_, _, certs, err := localSSOTLSFor(3, now, entraidp.InteractiveLifetime+5*time.Minute)
	if err != nil || len(certs) != 3 {
		t.Fatal("missing interactive trust")
	}
	for _, c := range certs {
		leaf, parseErr := x509.ParseCertificate(c.Certificate[0])
		if parseErr != nil || !leaf.NotAfter.After(now.Add(entraidp.InteractiveLifetime)) {
			t.Fatal("listener certificate expires during the interactive run")
		}
	}
}

func TestLocalSAMLInteractiveRotatesOnlyOwnedPrivateFile(t *testing.T) {
	dir := filepath.Join(localSAMLSetupTestRoot(t), "fixture")
	root, cleanup, err := localSAMLSetupWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
	}()
	publish := localSAMLCodePublisher(root)
	for range 2 {
		code := localSSOEntropy()
		if err := publish(code); err != nil {
			t.Fatal(err)
		}
		info, err := root.Lstat("login-code")
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			t.Fatal("nonprivate code file")
		}
		content, err := root.ReadFile("login-code")
		if err != nil || string(content) != code+"\n" {
			t.Fatal("incomplete rotation")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal("unexpected rotation residue")
	}
}
