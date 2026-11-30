package main

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This opt-in acceptance test uses a clean, actual Simulator binary and an
// explicitly supplied Chromium. It never downloads either program or changes
// host trust. See test/e2e/local_saml_setup_chromium.cjs for the invocation.
func TestLocalSAMLSetupExactResaveThroughProtectedRelyingPartyChromium(t *testing.T) {
	testManagedLocalSAMLChromium(t, false)
}

func TestLocalSAMLSetupRealSingleLogoutChromium(t *testing.T) {
	testManagedLocalSAMLChromium(t, true)
}

func testManagedLocalSAMLChromium(t *testing.T, logout bool) {
	t.Helper()
	mode := os.Getenv("LOCAL_SAML_CHROMIUM_E2E")
	if mode == "" {
		t.Skip("opt in with LOCAL_SAML_CHROMIUM_E2E=1 and explicit local Chromium dependencies")
	}
	if mode != "1" || runtime.GOOS != "linux" {
		t.Fatal("the opt-in Chromium/NSS witness requires LOCAL_SAML_CHROMIUM_E2E=1 on Linux")
	}
	path := func(key string) string {
		t.Helper()
		p := os.Getenv(key)
		if !filepath.IsAbs(p) {
			t.Fatalf("provide an absolute path in %s", key)
		}
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("the local dependency in %s is unavailable", key)
		}
		return p
	}
	program := func(name string) string {
		t.Helper()
		p, err := exec.LookPath(name)
		if err != nil || !filepath.IsAbs(p) {
			t.Fatalf("provide %s on the local PATH", name)
		}
		return p
	}
	w := &localSAMLSetupChromium{
		simulator: path("SIMULATOR_BINARY"), chromium: path("CHROMIUM_BINARY"), playwright: path("PLAYWRIGHT_MODULE"),
		node: program("node"), certutil: program("certutil"),
	}
	revision := os.Getenv("LOCAL_SAML_EXPECT_VCS")
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(revision) {
		t.Fatal("provide the clean Simulator commit as LOCAL_SAML_EXPECT_VCS")
	}
	info, err := buildinfo.ReadFile(w.simulator)
	if err != nil || info.Path != "github.com/susumutomita/TenkaCloudSimulator/cmd/simulator" {
		t.Fatal("SIMULATOR_BINARY is not the native standalone Simulator")
	}
	build := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		build[setting.Key] = setting.Value
	}
	if build["vcs"] != "git" || build["vcs.revision"] != revision || build["vcs.modified"] != "false" {
		t.Fatal("SIMULATOR_BINARY does not match the requested clean Git revision")
	}
	w.script, err = filepath.Abs("../../test/e2e/local_saml_setup_chromium.cjs")
	if err != nil {
		t.Fatal("could not resolve the Chromium witness source")
	}
	t.Logf("standalone Simulator clean VCS: %s", revision)
	testLocalSAMLSetupExactResaveProtected(t, w, logout)
}

type localSAMLSetupChromium struct {
	simulator, node, script, certutil, playwright, chromium string
}

// The Linux Chrome singleton places a pathname socket under TMPDIR. Its
// sockaddr_un permits at most 107 path bytes; testing.T.TempDir prefixes the
// long Go test name before the browser/tmp directories even get appended.
func localSAMLSetupChromiumSocketLength(root string) int {
	return len(filepath.Join(root, "browser", "tmp", "org.chromium.Chromium.XXXXXX", "SingletonSocket"))
}

func localSAMLSetupChromiumTestRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "tcs-saml-")
	if err != nil {
		t.Fatal("could not create a short private Chromium fixture directory")
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error("could not remove the private Chromium fixture directory")
		}
	})
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || localSAMLSetupChromiumSocketLength(root) > 107 {
		t.Fatal("Chromium fixture directory must be private and short enough for its Linux socket")
	}
	return root
}

func TestLocalSAMLSetupChromiumPrivateRootFitsSingletonSocket(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Chromium pathname bound")
	}
	previous := "/tmp/TestLocalSAMLSetupExactResaveThroughProtectedRelyingPartyChromium1/001"
	if localSAMLSetupChromiumSocketLength(previous) <= 107 {
		t.Fatal("expected the previous named Go fixture path to be too long even with one random digit")
	}
	var root string
	if !t.Run("fixture", func(t *testing.T) { root = localSAMLSetupChromiumTestRoot(t) }) {
		return
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("short private Chromium test directory was not removed on cleanup")
	}
	t.Logf("Linux Chromium socket path bound: previous minimum %d bytes, private root %d bytes (max 107)",
		localSAMLSetupChromiumSocketLength(previous), localSAMLSetupChromiumSocketLength(root))
}

// Accept only one bounded line and never relay child stdout/stderr verbatim.
// The child can write the single JSON descriptor in multiple pipe chunks.
type localSAMLSetupChildLine struct {
	notify    chan<- string
	buffer    []byte
	line      string
	complete  bool
	malformed bool
}

func (w *localSAMLSetupChildLine) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.complete || w.malformed || len(w.buffer)+len(p) > 4096 {
		w.malformed = true
		return len(p), nil
	}
	w.buffer = append(w.buffer, p...)
	if at := bytes.IndexByte(w.buffer, '\n'); at >= 0 {
		w.complete = true
		w.malformed = at == 0 || at+1 != len(w.buffer)
		if !w.malformed {
			w.line = string(w.buffer[:at])
			if w.notify != nil {
				w.notify <- w.line
			}
		}
		w.buffer = nil
	}
	return len(p), nil
}

func TestLocalSAMLSetupChromiumChildLineIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name       string
		chunks     []string
		line       string
		malformed  bool
		incomplete bool
	}{
		{name: "split", chunks: []string{"bounded", " fixture", "\n"}, line: "bounded fixture"},
		{name: "unterminated", chunks: []string{"partial"}, incomplete: true},
		{name: "too large", chunks: []string{strings.Repeat("x", 4096), "\n"}, malformed: true, incomplete: true},
		{name: "two in one write", chunks: []string{"first\nsecond\n"}, malformed: true},
		{name: "late output", chunks: []string{"first\n", "second\n"}, line: "first", malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready := make(chan string, 1)
			w := &localSAMLSetupChildLine{notify: ready}
			for _, chunk := range tc.chunks {
				if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
					t.Fatal("did not drain child output")
				}
			}
			if w.complete == tc.incomplete || w.malformed != tc.malformed || w.line != tc.line {
				t.Fatal("child output frame classification changed")
			}
			select {
			case got := <-ready:
				if tc.line == "" || got != tc.line {
					t.Fatal("unexpected readiness frame")
				}
			default:
				if tc.line != "" {
					t.Fatal("expected readiness frame was missed")
				}
			}
		})
	}
}

func localSAMLSetupChildEnvironment(root string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + root, "LANG=C.UTF-8", "TZ=UTC"}
}

func (w *localSAMLSetupChromium) startSimulator(t *testing.T, ctx context.Context, root string, argv []string, ready chan<- string, done chan<- error) {
	t.Helper()
	cmd := exec.Command(w.simulator, argv...)
	cmd.Dir, cmd.Env = root, localSAMLSetupChildEnvironment(root)
	sink := &localSAMLSetupChildLine{notify: ready}
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = sink, io.Discard, time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal("could not start the standalone local-saml-setup process")
	}
	go func() {
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		var err error
		select {
		case err = <-exited:
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case err = <-exited:
			case <-time.After(6 * time.Second):
				_ = cmd.Process.Kill()
				<-exited
				err = errors.New("local-saml-setup did not stop gracefully")
			}
		}
		if err != nil || !sink.complete || sink.malformed {
			done <- errors.New("standalone local-saml-setup did not publish one readiness line and stop cleanly")
			return
		}
		done <- nil
	}()
}

const localSAMLSetupChromiumPass = "PASS managed SAML Chromium: verified TLS, real Entra and ACS, verified app callback, protected 401/200/401 and isolated trust cleanup"

func (w *localSAMLSetupChromium) exercise(t *testing.T, ctx context.Context, root string, rpCA []byte, setup localSAMLSetupReady, authn, rpOrigin string, signout *url.URL) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "rp-ca.pem"), rpCA, 0600); err != nil {
		t.Fatal("could not save the independent relying-party public CA")
	}
	parameters := map[string]string{
		"root": root, "issuer": setup.Issuer, "entra": authn, "app": rpOrigin, "management": setup.ManagementURL,
	}
	if signout != nil {
		parameters["client"] = setup.ClientID
		parameters["logout"] = setup.LogoutURL
		parameters["idpLogout"] = signout.String()
	}
	input, err := json.Marshal(parameters)
	if err != nil {
		t.Fatal("could not pass bounded local browser fixture parameters")
	}
	cmd := exec.CommandContext(ctx, w.node, w.script)
	cmd.Dir = root
	cmd.Env = append(localSAMLSetupChildEnvironment(root), "PLAYWRIGHT_MODULE="+w.playwright, "CHROMIUM_BINARY="+w.chromium, "LOCAL_SAML_CERTUTIL="+w.certutil)
	cmd.Stdin = bytes.NewReader(input)
	sink := &localSAMLSetupChildLine{}
	cmd.Stdout, cmd.Stderr = sink, io.Discard
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 8 * time.Second
	expected := localSAMLSetupChromiumPass
	if signout != nil {
		expected += "; signed SAML logout and protected access revoked"
	}
	if err = cmd.Run(); err != nil || !sink.complete || sink.malformed || sink.line != expected {
		stage := strings.TrimPrefix(sink.line, "STOP managed SAML Chromium: ")
		switch stage {
		case "fixture inputs", "untrusted TLS refusal", "isolated NSS trust", "unprotected request refusal",
			"Entra sign-in form", "SAML and protected callback", "fresh browser refusal", "signed SAML logout", "isolated cleanup":
		default:
			stage = "browser process"
		}
		t.Fatalf("managed SAML Chromium proof stopped at %s", stage)
	}
	if _, err := os.Stat(filepath.Join(root, "browser")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the isolated Chromium trust directory was not removed")
	}
	t.Log(expected)
}

func (w *localSAMLSetupChromium) requireReleased(t *testing.T, endpoints ...string) {
	t.Helper()
	for _, endpoint := range endpoints {
		u, err := url.Parse(endpoint)
		if err != nil || u.Hostname() != "127.0.0.1" || !validLocalSSOPort(u.Port()) {
			t.Fatal("invalid numeric-loopback endpoint for listener cleanup check")
		}
		conn, err := net.DialTimeout("tcp4", u.Host, 500*time.Millisecond)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatal("a standalone managed SAML listener was not released")
		}
	}
}
