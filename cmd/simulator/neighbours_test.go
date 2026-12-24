package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

// privateNeighbourhood holds what a running simulator writes to its SDK
// directory when it completes the sign-ins of an AWS Emulator.
func privateNeighbourhood(t *testing.T) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(parent, 0o700) != nil || os.Mkdir(filepath.Join(parent, "sdk"), 0o700) != nil {
		t.Fatal("private parent")
	}
	for name, origin := range map[string]string{companionFile: "https://127.0.0.1:9328", signInForFile: "https://127.0.0.1:9328", signInFile: "https://127.0.0.1:24567"} {
		if err := os.WriteFile(filepath.Join(parent, "sdk", name), []byte(origin+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return parent
}

// startEntra runs a command until the end of the test and returns its lines.
func startEntra(t *testing.T, args ...string) *bufio.Reader {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	input, output := io.Pipe()
	done := make(chan error, 1)
	go func() { err := run(ctx, args, output); output.CloseWithError(err); done <- err }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return bufio.NewReader(input)
}

func TestLocalEntraProgramsShareTheUserOfTheirNeighbour(t *testing.T) {
	parent := privateNeighbourhood(t)
	lines := startEntra(t, "entra-graph", "serve", "--directory", filepath.Join(parent, "graph"))
	if _, err := lines.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	var directory signInRecord
	if line, err := lines.ReadString('\n'); err != nil || json.Unmarshal([]byte(line), &directory) != nil || directory.Subject == "" {
		t.Fatal("the directory beside a simulator signs nobody in", err)
	}
	issuers := map[string]bool{directory.Issuer: true}
	for _, name := range []string{"operator", "application"} {
		fixture := startEntra(t, "entra-saml", "--fixture-dir", filepath.Join(parent, name), "--wait-for-sp")
		var ready map[string]string
		if line, err := fixture.ReadString('\n'); err != nil || json.Unmarshal([]byte(line), &ready) != nil {
			t.Fatal(name, err)
		}
		issuer := ready["entraMetadataUrl"]
		if !strings.Contains(issuer, "/"+directory.TenantID+"/") || issuers[issuer] {
			t.Errorf("%s: %s must be a separate issuer of tenant %s", name, issuer, directory.TenantID)
		}
		issuers[issuer] = true
	}
}

func TestAServiceProviderOfTheEmulatorSignsInAtTheSimulator(t *testing.T) {
	root, err := os.OpenRoot(privateNeighbourhood(t))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, c := range []struct{ acs, logout, wantACS, wantLogout string }{
		{"https://127.0.0.1:9328/ships/saml2/idpresponse", "https://127.0.0.1:9328/ships/saml2/logout", "https://127.0.0.1:24567/ships/saml2/idpresponse", "https://127.0.0.1:24567/ships/saml2/logout"},
		{"https://127.0.0.1:9328/ships/saml2/idpresponse", "", "https://127.0.0.1:24567/ships/saml2/idpresponse", ""},
		// The addresses of other local applications stay.
		{"https://127.0.0.1:9329/login", "https://127.0.0.1:9329/logout", "https://127.0.0.1:9329/login", "https://127.0.0.1:9329/logout"},
		{"https://127.0.0.1:93280/login", "", "https://127.0.0.1:93280/login", ""},
		{"https://127.0.0.1:9328/login", "https://127.0.0.1:9329/logout", "https://127.0.0.1:9328/login", "https://127.0.0.1:9329/logout"},
	} {
		if sp := throughSignIn(root, entraidp.ServiceProvider{ACS: c.acs, LogoutACS: c.logout}); sp.ACS != c.wantACS || sp.LogoutACS != c.wantLogout {
			t.Errorf("%s, %s: got %s, %s", c.acs, c.logout, sp.ACS, sp.LogoutACS)
		}
	}
}
