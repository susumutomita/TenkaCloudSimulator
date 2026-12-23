package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const brokenPipeChild = "SIMULATOR_TEST_BROKEN_PIPE"

func localIdentityTestCertificate(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1006), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func localIdentityTestParent(t *testing.T) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(localSAMLSetupTestRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "operator"), []byte(localSSOEntropy()), 0600); err != nil {
		t.Fatal(err)
	}
	return parent
}

// The signal for a closed pipe reaches only the standard output of a process.
// So the test starts itself again as the real command.
func brokenPipeCommand(t *testing.T, args ...string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSignInCommandsCleanUpAfterABrokenPipe$")
	command.Env = append(os.Environ(), brokenPipeChild+"="+string(encoded))
	message := new(bytes.Buffer)
	command.Stderr = message
	return command, message
}

func TestSignInCommandsCleanUpAfterABrokenPipe(t *testing.T) {
	if encoded := os.Getenv(brokenPipeChild); encoded != "" {
		var args []string
		if err := json.Unmarshal([]byte(encoded), &args); err != nil {
			t.Fatal(err)
		}
		os.Args = append([]string{"simulator"}, args...)
		main()
		// The test itself would print its result to the output without a reader.
		os.Exit(0)
	}
	withoutReader := func(t *testing.T, command *exec.Cmd) {
		t.Helper()
		reader, output, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		reader.Close()
		defer output.Close()
		command.Stdout = output
		_ = command.Run()
	}
	// A command that a signal ends has the exit code -1.
	check := func(t *testing.T, command *exec.Cmd, message *bytes.Buffer, reason string) {
		t.Helper()
		if command.ProcessState.ExitCode() != 1 || !strings.Contains(message.String(), reason) {
			t.Errorf("%v: %v: %s", command.Args, command.ProcessState, message)
		}
	}
	gone := func(t *testing.T, path string) {
		t.Helper()
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Error("a private file is still there", path, err)
		}
	}
	der := localIdentityTestCertificate(t)
	const callback = "https://127.0.0.1:18443/api/auth/callback/cognito"

	for name, test := range map[string]struct {
		args   []string
		reason string
	}{
		"fixed service provider": {[]string{"entra-saml", "--entity-id", "urn:library:checkout", "--acs-url", "https://127.0.0.1:24680/receive",
			"--signing-certificate", base64.StdEncoding.EncodeToString(der)}, "could not publish local identity provider addresses"},
		"later service provider": {[]string{"entra-saml", "--wait-for-sp"}, "could not publish local identity provider addresses"},
		"managed setup":          {[]string{"local-saml-setup", "--callback-url", callback}, "could not publish local SAML setup readiness"},
		"interactive setup": {[]string{"local-saml-setup", "--callback-url", callback, "--logout-url", "https://127.0.0.1:18443/", "--interactive"},
			"could not publish local SAML setup readiness"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			parent := localIdentityTestParent(t)
			dir := filepath.Join(parent, "fixture")
			args := append(test.args, "--fixture-dir", dir)
			if args[0] == localSAMLSetupCommand {
				args = append(args, "--token-file", filepath.Join(parent, "operator"))
			}
			command, message := brokenPipeCommand(t, args...)
			withoutReader(t, command)
			check(t, command, message, test.reason)
			gone(t, dir)
		})
	}

	t.Run("registration without a reader", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(localIdentityTestParent(t), "fixture")
		command, message := brokenPipeCommand(t, "entra-saml", "--wait-for-sp", "--fixture-dir", dir)
		output, err := command.StdoutPipe()
		if err != nil || command.Start() != nil {
			t.Fatal("the command does not start", err)
		}
		if _, err := bufio.NewReader(output).ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		output.Close()
		sp, err := json.Marshal(map[string]any{"EntityID": "urn:library:checkout", "ACS": "https://127.0.0.1:24680/receive",
			"LogoutACS": "https://127.0.0.1:24680/signed-out", "SigningCertificateDER": der})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+".new", sp, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".new", dir+".sp.json"); err != nil {
			t.Fatal(err)
		}
		_ = command.Wait()
		check(t, command, message, "could not confirm registration")
		gone(t, dir)
	})

	t.Run("sample", func(t *testing.T) {
		t.Parallel()
		temporary := t.TempDir()
		command, message := brokenPipeCommand(t, localSSOCommand)
		command.Env = append(command.Env, "TMPDIR="+temporary)
		withoutReader(t, command)
		check(t, command, message, "broken pipe")
		if left, err := os.ReadDir(temporary); err != nil || len(left) != 0 {
			t.Error("private state is still there", left, err)
		}
	})

	// Nobody learns the ID of the new application, so it must not stay.
	t.Run("directory application", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(localIdentityTestParent(t), "directory")
		ctx, cancel := context.WithCancel(t.Context())
		ready, done := make(chan string, 1), make(chan error, 1)
		go func() {
			done <- run(ctx, []string{"entra-graph", "serve", "--directory", dir}, localSSODescriptorWriter{ready})
		}()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}()
		select {
		case <-ready:
		case <-time.After(30 * time.Second):
			t.Fatal("the directory does not start")
		}
		reg, err := openGraphRegistration(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer reg.client.CloseIdleConnections()
		applications := func() int {
			var list struct{ Value []struct{ ID string } }
			if !reg.request(t.Context(), "GET", "/v1.0/applications", reg.admin, nil, 200, &list) {
				t.Fatal("applications")
			}
			return len(list.Value)
		}
		before := applications()
		command, message := brokenPipeCommand(t, "entra-graph", "create-saml-application", "--directory", dir, "--tenant-id", reg.tenant, "--display-name", "Quay")
		withoutReader(t, command)
		check(t, command, message, "broken pipe")
		if after := applications(); after != before {
			t.Error("the application is still there", before, after)
		}
	})
}

// A name does not tell whose file it is.
func TestSignInCommandsKeepReplacedFiles(t *testing.T) {
	const callback = "https://127.0.0.1:18443/api/auth/callback/cognito"
	der := base64.StdEncoding.EncodeToString(localIdentityTestCertificate(t))
	for name, args := range map[string][]string{
		"entra-saml":       {"entra-saml", "--entity-id", "urn:library:checkout", "--acs-url", "https://127.0.0.1:24680/receive", "--signing-certificate", der},
		"local-saml-setup": {"local-saml-setup", "--callback-url", callback},
	} {
		for _, test := range []struct{ replaced, removed string }{{"login-code", "local-ca.pem"}, {"local-ca.pem", "login-code"}} {
			t.Run(name+" "+test.replaced, func(t *testing.T) {
				t.Parallel()
				parent := localIdentityTestParent(t)
				dir := filepath.Join(parent, "fixture")
				args := append([]string{}, args...)
				args = append(args, "--fixture-dir", dir)
				if args[0] == localSAMLSetupCommand {
					args = append(args, "--token-file", filepath.Join(parent, "operator"))
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ready, done := make(chan string, 1), make(chan error, 1)
				go func() { done <- run(ctx, args, localSSODescriptorWriter{ready}) }()
				select {
				case <-ready:
				case err := <-done:
					t.Fatal("the command stopped", err)
				case <-time.After(30 * time.Second):
					t.Fatal("the command does not start")
				}
				const other = "somebody else wrote this"
				path := filepath.Join(dir, test.replaced)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(other), 0600); err != nil {
					t.Fatal(err)
				}
				cancel()
				err := <-done
				if err == nil || !strings.Contains(err.Error(), "could not remove "+test.replaced+" from the private directory") {
					t.Error("the command does not report the file that it left", err)
				}
				if left, err := os.ReadFile(path); err != nil || string(left) != other {
					t.Error("the replaced file changed", string(left), err)
				}
				if _, err := os.Lstat(filepath.Join(dir, test.removed)); !os.IsNotExist(err) {
					t.Error("the file of the command is still there", err)
				}
			})
		}
	}
}
