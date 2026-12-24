package main

import (
	"crypto/x509"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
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
	files, cleanup, err := localSAMLSetupWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	root := files.root
	for range 2 {
		code := localSSOEntropy()
		if err := files.publishCode(code); err != nil {
			t.Fatal(err)
		}
		if _, ok := files.written["login-code"]; !ok || len(files.written) != 1 {
			t.Fatal("an old code is still in memory", len(files.written))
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
	// An edited code is no longer the file of this run.
	if err := root.WriteFile("login-code", []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err == nil || !strings.Contains(err.Error(), "could not remove login-code from") {
		t.Error("the edited file is not reported", err)
	}
	if left, err := os.ReadFile(filepath.Join(dir, "login-code")); err != nil || string(left) != "edited" {
		t.Error("the edited file changed", string(left), err)
	}
}

// A new code that cannot take the place of the last one is not published. It is
// removed at once or with the workspace, unless somebody else changed it.
func TestLoginCodeThatCannotBeInstalled(t *testing.T) {
	const stage = ".login-code-next"
	for name, test := range map[string]struct {
		change, after func(*os.Root) error
		left          string
	}{
		"readable to others": {change: func(r *os.Root) error { return r.Chmod(stage, 0644) }},
		"edited":             {change: func(r *os.Root) error { return r.WriteFile(stage, []byte("other\n"), 0600) }, left: "other\n"},
		"removed at the end": {
			change: func(r *os.Root) error { return errors.Join(r.Rename(stage, "moved"), r.Mkdir(stage, 0700)) },
			after:  func(r *os.Root) error { return errors.Join(r.Remove(stage), r.Rename("moved", stage)) },
		},
	} {
		dir := filepath.Join(localSAMLSetupTestRoot(t), "fixture")
		files, cleanup, err := localSAMLSetupWorkspace(dir)
		if err != nil {
			t.Fatal(err)
		}
		root := files.root
		if err := errors.Join(files.publishCode("first"), files.write(stage, []byte("later\n")), test.change(root)); err != nil {
			t.Fatal(name, err)
		}
		if err := files.install(stage); err == nil || !strings.Contains(err.Error(), "could not publish") {
			t.Error(name, err)
		}
		if live, err := root.ReadFile("login-code"); err != nil || string(live) != "first\n" {
			t.Error(name, "the last code changed", string(live), err)
		}
		if test.after != nil {
			if err := test.after(root); err != nil {
				t.Fatal(name, err)
			}
		} else if _, recorded := files.written[stage]; recorded != (test.left != "") {
			t.Error(name, "recorded:", recorded)
		}
		err = cleanup()
		left, readErr := os.ReadFile(filepath.Join(dir, stage))
		if test.left == "" {
			if _, there := os.Lstat(dir); err != nil || !os.IsNotExist(there) {
				t.Error(name, "the workspace is still there", err, there)
			}
		} else if err == nil || !strings.Contains(err.Error(), "could not remove "+stage+" from") || string(left) != test.left {
			t.Error(name, err, string(left), readErr)
		}
		if err := files.publishCode("second"); err == nil {
			t.Error(name, "a code without a file is published")
		}
	}
}
