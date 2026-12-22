package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

func localSAMLSetupTestArgs(dir, callback string) []string {
	return []string{"--token-file", filepath.Join(dir, "operator"), "--fixture-dir", filepath.Join(dir, "fixture"), "--callback-url", callback}
}

func localSAMLSetupTestRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal("could not make synthetic fixture directory private")
	}
	return dir
}

func TestLocalSAMLSetupCanonicalArgumentsAndSeparateDemo(t *testing.T) {
	root := localSAMLSetupTestRoot(t)
	const callback = "https://127.0.0.1:18443/api/auth/callback/cognito"
	args := localSAMLSetupTestArgs(root, callback)
	got, err := parseLocalSAMLSetup(args, io.Discard)
	if err != nil || got.callback != callback || got.fixtureDir != filepath.Join(root, "fixture") {
		t.Fatal("could not admit a fixed canonical application callback", err)
	}
	for _, bad := range []string{
		"", "http://127.0.0.1:18443/callback", "https://localhost:18443/callback", "https://127.0.0.2:18443/callback",
		"https://127.0.0.1:001/callback", "https://127.0.0.1:65536/callback", "https://127.0.0.1:18443/",
		"https://127.0.0.1:18443/api//callback", "https://127.0.0.1:18443/api/../callback",
		"https://127.0.0.1:18443/api/%63allback", "https://127.0.0.1:18443/api/callback?fixed=1",
	} {
		if _, err := parseLocalSAMLSetup(localSAMLSetupTestArgs(root, bad), io.Discard); err == nil {
			t.Fatalf("accepted unintended callback %q", bad)
		}
	}
	var output bytes.Buffer
	for command, wanted := range map[string]string{
		localSAMLSetupCommand: "Usage: tenkacloud-simulator local-saml-setup",
		localSSOCommand:       "Usage: tenkacloud-simulator local-sso",
	} {
		output.Reset()
		if err := run(t.Context(), []string{command, "--help"}, &output); !errors.Is(err, flag.ErrHelp) || !strings.Contains(output.String(), wanted) {
			t.Fatal("wrong independent command help", err)
		}
	}
	output.Reset()
	const privateMarker = "synthetic-private-argument-marker"
	err = run(t.Context(), append([]string{localSAMLSetupCommand}, append(args, "--unsafe-no-auth="+privateMarker)...), &output)
	if err == nil || output.Len() != 0 || strings.Contains(err.Error(), privateMarker) {
		t.Fatal("invalid options were admitted or echoed")
	}
}

func TestLocalSAMLSetupSeparatePrivateFilesAndCleanup(t *testing.T) {
	dir := localSAMLSetupTestRoot(t)
	token := filepath.Join(dir, "operator")
	fixture := filepath.Join(dir, "fixture")
	const secret = "test-fixture-only-abcdefghijklmnopqrstuvwxyz"
	if _, err := readLocalSAMLSetupToken(token); err == nil {
		t.Fatal("would initialize a missing management token")
	}
	if _, err := os.Stat(token); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing token was not preserved")
	}
	if err := os.WriteFile(token, []byte(secret+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if actual, err := readLocalSAMLSetupToken(token); err != nil || actual != secret {
		t.Fatal("did not read existing private management credential", err)
	}
	if err := os.Chmod(token, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalSAMLSetupToken(token); err == nil {
		t.Fatal("would use nonprivate token")
	}
	if err := os.Chmod(token, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(token, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readLocalSAMLSetupToken(link); err == nil {
		t.Fatal("would use linked token")
	}
	files, cleanup, err := localSAMLSetupWorkspace(fixture)
	if err != nil {
		t.Fatal(err)
	}
	root := files.root
	clean := false
	t.Cleanup(func() {
		if !clean {
			_ = cleanup()
		}
	})
	if _, _, err := localSAMLSetupWorkspace(fixture); err == nil {
		t.Fatal("reused an existing fixture directory")
	}
	if err := localSAMLSetupWrite(root, "login-code", []byte("synthetic\n")); err != nil {
		t.Fatal(err)
	}
	if err := localSAMLSetupWrite(root, "login-code", []byte("change")); err == nil {
		t.Fatal("overwrote a credential file")
	}
	private, err := root.Lstat("login-code")
	if err != nil || !private.Mode().IsRegular() || private.Mode().Perm() != 0600 {
		t.Fatal("fixture code was not private", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	clean = true
	if _, err := os.Stat(fixture); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("did not retire owned fixture directory")
	}
	if actual, err := readLocalSAMLSetupToken(token); err != nil || actual != secret {
		t.Fatal("fixture cleanup modified the caller's management token", err)
	}
}

// troubledFile stops after some bytes, or runs something when it is closed.
type troubledFile struct {
	io.WriteCloser
	limit int
	close func() error
}

func (f troubledFile) Write(b []byte) (int, error) {
	if len(b) <= f.limit {
		return f.WriteCloser.Write(b)
	}
	n, err := f.WriteCloser.Write(b[:f.limit])
	return n, errors.Join(err, errors.New("no space"))
}

func (f troubledFile) Close() error { return errors.Join(f.WriteCloser.Close(), f.close()) }

// A failed save leaves no part of a private file. Other contents stay and are
// reported, also when they came before the file was closed.
func TestLocalSAMLSetupRemovesAFileItCouldNotSave(t *testing.T) {
	const contents = "synthetic"
	full := errors.New("could not close")
	for name, test := range map[string]struct {
		limit         int
		during, after func(*os.Root) error
		failed        error
		left          string
	}{
		"saved":                {limit: 99},
		"nothing written":      {},
		"a part written":       {limit: 4},
		"not closed":           {limit: 99, failed: full},
		"changed":              {limit: 99, during: rewrite("operator-owned"), left: "operator-owned"},
		"changed, not closed":  {limit: 99, during: rewrite("operator-owned"), failed: full, left: "operator-owned"},
		"changed, same length": {limit: 99, during: rewrite("SYNTHETIC"), left: "SYNTHETIC"},
		"a part, then changed": {limit: 4, during: rewrite("SYNT"), left: "SYNT"},
		"removed at the next try": {limit: 99, failed: full,
			during: func(r *os.Root) error { return errors.Join(r.Rename("code", "moved"), r.Mkdir("code", 0700)) },
			after:  func(r *os.Root) error { return errors.Join(r.Remove("code"), r.Rename("moved", "code")) },
		},
	} {
		root, err := os.OpenRoot(localSAMLSetupTestRoot(t))
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		created, err := root.Create("code")
		if err != nil {
			t.Fatal(err)
		}
		files := newRunFiles(root)
		err = files.fill("code", troubledFile{created, test.limit, func() error {
			if test.during != nil {
				if err := test.during(root); err != nil {
					t.Fatal(name, err)
				}
			}
			return test.failed
		}}, []byte(contents))
		if saved := test.limit > len(contents) && test.failed == nil; (err == nil) != saved {
			t.Error(name, "saved:", err)
		}
		if _, there := root.Lstat("code"); err != nil && test.during == nil && !os.IsNotExist(there) {
			t.Error(name, "a failed file is still there", there)
		}
		if test.after != nil {
			if err := test.after(root); err != nil {
				t.Fatal(name, err)
			}
		}
		err = files.remove()
		left, readErr := root.ReadFile("code")
		if test.left == "" && (err != nil || !os.IsNotExist(readErr)) ||
			test.left != "" && (err == nil || !strings.Contains(err.Error(), "could not remove code from") || string(left) != test.left) {
			t.Error(name, err, string(left), readErr)
		}
	}
}

func rewrite(contents string) func(*os.Root) error {
	return func(root *os.Root) error { return root.WriteFile("code", []byte(contents), 0600) }
}

func TestLocalSAMLSetupDoesNotDeleteUnownedFilesInFixtureDirectory(t *testing.T) {
	path := filepath.Join(localSAMLSetupTestRoot(t), "fixture")
	files, cleanup, err := localSAMLSetupWorkspace(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := localSAMLSetupWrite(files.root, "login-code", []byte("synthetic")); err != nil {
		t.Fatal(err)
	}
	for _, foreign := range []string{"notes", "state.sqlite", "state.sqlite-journal", "state.sqlite-wal", "state.sqlite-shm"} {
		if err := os.WriteFile(filepath.Join(path, foreign), []byte("operator-owned"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanup(); !errors.Is(err, errLocalSSORemoveState) {
		t.Fatal("cleanup should report a retained nonempty directory", err)
	}
	for _, foreign := range []string{"notes", "state.sqlite", "state.sqlite-journal", "state.sqlite-wal", "state.sqlite-shm"} {
		if b, err := os.ReadFile(filepath.Join(path, foreign)); err != nil || string(b) != "operator-owned" {
			t.Fatal("cleanup removed an unrelated file", err)
		}
	}
	if _, err := os.Stat(filepath.Join(path, "login-code")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cleanup retained the one-time fixture credential")
	}
}

func TestLocalSAMLSetupDoesNotSendBrowserOrBearerToSignedManagement(t *testing.T) {
	const host = "127.0.0.1:18443"
	arrived := 0
	handler := localSAMLSetupManagement(host, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// This marker says the actual verifier was selected, not that the
		// fabricated signature here is a credential or was verified.
		arrived++
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
		want   int
	}{
		{"signed native update", func(*http.Request) {}, http.StatusNoContent},
		{"hostname alias", func(r *http.Request) { r.Host = "localhost:18443" }, http.StatusNotFound},
		{"remote peer", func(r *http.Request) { r.RemoteAddr = "192.0.2.1:45893" }, http.StatusNotFound},
		{"no TLS", func(r *http.Request) { r.TLS = nil }, http.StatusNotFound},
		{"browser login", func(r *http.Request) { r.URL.Path = "/_simulator/login" }, http.StatusNotFound},
		{"ordinary console", func(r *http.Request) { r.URL.Path = "/_simulator/console/" }, http.StatusNotFound},
		{"forwarded", func(r *http.Request) { r.Header.Set("X-Forwarded-Host", host) }, http.StatusForbidden},
		{"cookie", func(r *http.Request) { r.Header.Set("Cookie", "session=fixture") }, http.StatusForbidden},
		{"browser origin", func(r *http.Request) { r.Header.Set("Origin", "https://"+host) }, http.StatusForbidden},
		{"browser fetch", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }, http.StatusForbidden},
		{"bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer test-only") }, http.StatusForbidden},
		{"token header", func(r *http.Request) { r.Header.Set("X-Simulator-Token", "test-only") }, http.StatusForbidden},
		{"password operation", func(r *http.Request) { r.Header.Set("X-Amz-Target", cognitoidp.TargetPrefix+"InitiateAuth") }, http.StatusNotFound},
		{"wrong target namespace", func(r *http.Request) { r.Header.Set("X-Amz-Target", "UpdateUserPoolClient") }, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.Host, r.RemoteAddr, r.TLS = host, "127.0.0.1:45893", &tls.ConnectionState{}
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 delegated-test-only")
			r.Header.Set("X-Amz-Target", cognitoidp.TargetPrefix+"UpdateUserPoolClient")
			tc.change(r)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("got transport status %d, want %d", w.Code, tc.want)
			}
		})
	}
	if arrived != 1 {
		t.Fatal("unexpected native handler selection count", arrived)
	}
}

func TestLocalSAMLSetupProvisionNativeClientBeforeManualFirstIdP(t *testing.T) {
	const pool = "us-east-1_RealLocalPool"
	const client = "abcdef0123456789abcdef01"
	const callback = "https://127.0.0.1:18443/callback"
	for _, tc := range []struct {
		name, breakAt string
		operations    []string
	}{
		{"native success", "", []string{"CreateUserPool", "CreateUserPoolClient", "DescribeUserPoolClient"}},
		{"missing dormant support", "create", []string{"CreateUserPool", "CreateUserPoolClient"}},
		{"bootstrap gets an already active client", "active-create", []string{"CreateUserPool", "CreateUserPoolClient"}},
		{"stored client differs", "describe", []string{"CreateUserPool", "CreateUserPoolClient", "DescribeUserPoolClient"}},
		{"stored list is null", "null-describe", []string{"CreateUserPool", "CreateUserPoolClient", "DescribeUserPoolClient"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var operations []string
			native := func(_ context.Context, op string, input, output any) error {
				operations = append(operations, op)
				fields := input.(map[string]any)
				var response any = map[string]any{"UserPool": map[string]string{"Id": pool}}
				profile := localSAMLSetupClient{ID: client, Pool: pool, Name: "Local managed SAML application", OAuth: true,
					Providers: []string{}, Callbacks: []string{callback}, Flows: []string{"code"}, Scopes: []string{"openid", "email"}}
				switch op {
				case "CreateUserPool":
					if len(fields) != 1 || fields["PoolName"] != "Local SAML setup" {
						t.Fatal("pool bootstrap had unexpected mutable inputs")
					}
				case "CreateUserPoolClient":
					providers, ok := fields["SupportedIdentityProviders"].([]string)
					if len(fields) != 8 || !ok || providers == nil || len(providers) != 0 || fields["GenerateSecret"] != false || fields["UserPoolId"] != pool ||
						!slices.Equal(fields["CallbackURLs"].([]string), profile.Callbacks) || !slices.Equal(fields["AllowedOAuthScopes"].([]string), profile.Scopes) {
						t.Fatal("app client did not use explicit dormant native profile")
					}
					if tc.breakAt == "create" {
						return errors.New("dormant native operation refused")
					}
					if tc.breakAt == "active-create" {
						profile.Providers = []string{"Entra"}
					}
					response = map[string]any{"UserPoolClient": profile}
				case "DescribeUserPoolClient":
					if len(fields) != 2 || fields["UserPoolId"] != pool || fields["ClientId"] != client {
						t.Fatal("did not re-read the same native client")
					}
					if tc.breakAt == "describe" {
						profile.ID = "0123456789abcdef01234567"
					}
					if tc.breakAt == "null-describe" {
						profile.Providers = nil
					}
					response = map[string]any{"UserPoolClient": profile}
				default:
					t.Fatalf("launcher must not perform %s", op)
				}
				data, err := json.Marshal(response)
				if err != nil {
					return err
				}
				return json.Unmarshal(data, output)
			}
			gotPool, gotClient, err := localSAMLSetupBootstrap(t.Context(), native, callback, nil)
			if !slices.Equal(operations, tc.operations) {
				t.Fatal("unexpected bootstrap operations", operations)
			}
			if tc.breakAt == "" {
				if err != nil || gotPool != pool || gotClient != client {
					t.Fatal("valid dormant native identity did not survive readback", err)
				}
			} else if err == nil || gotPool != "" || gotClient != "" {
				t.Fatal("provisioning failure was not closed before publishing identifiers")
			}
		})
	}
}

type localSAMLSetupTestListener struct{ closed int }

func (*localSAMLSetupTestListener) Accept() (net.Conn, error) {
	return nil, errors.New("test fixture does not listen")
}
func (l *localSAMLSetupTestListener) Close() error { l.closed++; return nil }
func (*localSAMLSetupTestListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 23443}
}

func TestLocalSAMLSetupPartialBindFailurePublishesNothingAndCleans(t *testing.T) {
	root := localSAMLSetupTestRoot(t)
	args := localSAMLSetupTestArgs(root, "https://127.0.0.1:18443/callback")
	const secret = "test-setup-only-abcdefghijklmnopqrstuvwxyz"
	if err := os.WriteFile(args[1], []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	var stub localSAMLSetupTestListener
	var calls int
	err := runLocalSAMLSetupWithListener(t.Context(), args, &output, func(network, address string) (net.Listener, error) {
		calls++
		if network != "tcp4" || address != "127.0.0.1:0" {
			t.Fatal("would bind outside direct loopback")
		}
		if calls == 1 {
			return &stub, nil
		}
		return nil, errors.New(secret) // private lower-layer value must not escape
	})
	if err == nil || strings.Contains(err.Error(), secret) || output.Len() != 0 ||
		strings.Contains(err.Error(), args[1]) || strings.Contains(err.Error(), args[3]) || calls != 2 || stub.closed != 1 {
		t.Fatal("startup did not refuse privately and retire prior listener")
	}
	if _, err := os.Stat(args[3]); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed startup left disposable state")
	}
}

func TestLocalSAMLSetupReadySchemaContainsNoSecretOrPrivatePath(t *testing.T) {
	data, err := json.Marshal(localSAMLSetupReady{})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	fields := []string{"managementUrl", "issuer", "userPoolId", "clientId", "clientName", "callbackUrl", "identityProvider", "scope",
		"spMetadataUrl", "entraMetadataUrl", "attributeMapping"}
	if len(got) != len(fields) {
		t.Fatal("local SAML setup published unexpected fields")
	}
	for _, field := range fields {
		if _, ok := got[field]; !ok {
			t.Fatal("missing setup handoff field", field)
		}
	}
}

func TestLocalSAMLSetupRequiresAnExactDistinctLogoutPath(t *testing.T) {
	root := localSAMLSetupTestRoot(t)
	const callback = "https://127.0.0.1:18443/auth/callback"
	const valid = "https://127.0.0.1:18443/signed-out"
	for _, tc := range []struct {
		name, value, wantError string
	}{
		{"normal", valid, ""},
		{"explicit root", "https://127.0.0.1:18443/", ""},
		{"missing slash", "https://127.0.0.1:18443", "exact distinct sign-out URL"},
		{"root another port", "https://127.0.0.1:18444/", "exact distinct sign-out URL"},
		{"root with query", "https://127.0.0.1:18443/?return=other", "exact distinct sign-out URL"},
		{"root with fragment", "https://127.0.0.1:18443/#", "exact distinct sign-out URL"},
		{"double slash", "https://127.0.0.1:18443//", "sign-out path is not canonical"},
		{"same path", callback, "exact distinct sign-out URL"},
		{"another application port", "https://127.0.0.1:18444/signed-out", "exact distinct sign-out URL"},
		{"different scheme", "http://127.0.0.1:18443/signed-out", "exact distinct sign-out URL"},
		{"duplicated slash", "https://127.0.0.1:18443/return//signed-out", "sign-out path is not canonical"},
		{"relative path segment", "https://127.0.0.1:18443/return/../signed-out", "sign-out path is not canonical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := append(localSAMLSetupTestArgs(root, callback), "--logout-url", tc.value)
			opts, err := parseLocalSAMLSetup(a, io.Discard)
			if tc.wantError == "" {
				if err != nil || opts.logoutURL != tc.value {
					t.Fatal("valid exact logout URL not retained", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatal("wrong result for an unsupported logout profile", err)
			}
		})
	}
}

func TestLocalSAMLSetupPrivateInputFailuresBeforeBinding(t *testing.T) {
	root := localSAMLSetupTestRoot(t)
	const callback = "https://127.0.0.1:18443/callback"
	good := localSAMLSetupTestArgs(root, callback)
	private := []byte("unused-synthetic-operator-test-value-aaaaaaaaaa")
	if err := os.WriteFile(good[1], private, 0600); err != nil {
		t.Fatal(err)
	}
	openDir := filepath.Join(root, "open")
	if err := os.Mkdir(openDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openDir, 0755); err != nil {
		t.Fatal(err)
	}
	nonprivateParentToken := filepath.Join(openDir, "operator")
	if err := os.WriteFile(nonprivateParentToken, private, 0600); err != nil {
		t.Fatal(err)
	}
	conflictingDir := filepath.Join(root, "existing")
	if err := os.Mkdir(conflictingDir, 0700); err != nil {
		t.Fatal(err)
	}
	badToken := filepath.Join(root, "short-token")
	if err := os.WriteFile(badToken, nil, 0600); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name, expect string
		ctx          context.Context
		args         []string
	}{
		{"canceled", context.Canceled.Error(), canceled, good},
		{"missing token", "existing private management token", t.Context(), []string{"--token-file", filepath.Join(root, "missing"), "--fixture-dir", good[3], "--callback-url", callback}},
		{"nonprivate token parent", "existing private management token", t.Context(), []string{"--token-file", nonprivateParentToken, "--fixture-dir", good[3], "--callback-url", callback}},
		{"invalid token", "invalid local SAML setup management token", t.Context(), []string{"--token-file", badToken, "--fixture-dir", good[3], "--callback-url", callback}},
		{"nonprivate state parent", "existing private directory", t.Context(), []string{"--token-file", good[1], "--fixture-dir", filepath.Join(openDir, "fixture"), "--callback-url", callback}},
		{"already existing state", "fixture directory must be new and private", t.Context(), []string{"--token-file", good[1], "--fixture-dir", conflictingDir, "--callback-url", callback}},
		{"nonabsolute path", "requires explicit absolute", t.Context(), []string{"--token-file", "operator", "--fixture-dir", good[3], "--callback-url", callback}},
		{"unrecognized trailing argument", "invalid local SAML setup arguments", t.Context(), append(slices.Clone(good), "extra")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := runLocalSAMLSetupWithListener(tc.ctx, tc.args, &out, func(string, string) (net.Listener, error) {
				t.Fatal("unsuitable configuration reached a listener")
				return nil, nil
			})
			if err == nil || !strings.Contains(err.Error(), tc.expect) || strings.Contains(err.Error(), root) || out.Len() != 0 {
				t.Fatal("launcher did not refuse unsuitable inputs before publishing availability", err)
			}
		})
	}
	if content, err := os.ReadFile(good[1]); err != nil || !bytes.Equal(content, private) {
		t.Fatal("failed setup changed caller-owned management token", err)
	}
	if _, err := os.Stat(conflictingDir); err != nil {
		t.Fatal("failed setup touched the existing directory", err)
	}
}

func TestLocalSAMLSetupRejectsUnconfirmedPoolBeforeAppEnrollment(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		readErr       error
	}{
		{"native refusal", "could not create the local SAML setup pool", errors.New("synthetic pool operation refused")},
		{"missing pool ID", "invalid local SAML setup pool", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, client, err := localSAMLSetupBootstrap(t.Context(), func(_ context.Context, op string, _, _ any) error {
				if op != "CreateUserPool" {
					t.Fatal("client enrolled before the native pool was confirmed")
				}
				return tc.readErr
			}, "https://127.0.0.1:18443/callback", nil, "https://127.0.0.1:18443/signed-out")
			if pool != "" || client != "" || err == nil || err.Error() != tc.message {
				t.Fatal("unconfirmed setup disclosed identifiers or failed to refuse", err)
			}
		})
	}
}

func TestLocalSAMLSetupRefusesDuplicateListenerOrigins(t *testing.T) {
	root := localSAMLSetupTestRoot(t)
	args := localSAMLSetupTestArgs(root, "https://127.0.0.1:18443/callback")
	if err := os.WriteFile(args[1], []byte("test-setup-only-abcdefghijklmnopqrstuvwxyz"), 0600); err != nil {
		t.Fatal(err)
	}
	var set [2]localSAMLSetupTestListener
	var count int
	var out bytes.Buffer
	err := runLocalSAMLSetupWithListener(t.Context(), args, &out, func(string, string) (net.Listener, error) {
		if count >= len(set) {
			t.Fatal("attempted a third listener after the origin collision")
		}
		x := &set[count]
		count++
		return x, nil
	})
	if err == nil || !strings.Contains(err.Error(), "listener origins must be distinct") || out.Len() != 0 ||
		count != 2 || set[0].closed != 1 || set[1].closed != 1 {
		t.Fatal("duplicate listeners did not refuse the launch and close both partial listeners", err)
	}
	if _, err := os.Stat(args[3]); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("duplicate listener failure left fixture state")
	}
}

func TestLocalSAMLSetupClientScopesDoNotRegisterProviders(t *testing.T) {
	args := localSAMLSetupTestArgs(localSAMLSetupTestRoot(t), "https://127.0.0.1:18443/callback")
	if _, err := parseLocalSAMLSetup(append(args, "--register-provider"), io.Discard); err == nil {
		t.Fatal("launcher accepted a request to register a provider")
	}
	var help bytes.Buffer
	if _, err := parseLocalSAMLSetup([]string{"--help"}, &help); !errors.Is(err, flag.ErrHelp) ||
		!strings.Contains(help.String(), "--client-scopes") || strings.Contains(help.String(), "--register-provider") {
		t.Fatal("help did not describe independent client scopes")
	}
	for _, preToken := range []bool{false, true} {
		input := append(args, "--client-scopes", "openid email profile files/read")
		if preToken {
			input = append(input, "--pre-token-generation")
		}
		cfg, err := parseLocalSAMLSetup(input, io.Discard)
		if err != nil || cfg.preToken != preToken || !slices.Equal(cfg.scopes, []string{"openid", "email", "profile", "files/read"}) {
			t.Fatal("launcher failed to preserve the explicit client scopes")
		}
	}
	for _, scopes := range []string{
		"", "openid", "email", "openid  email", "openid email email", "openid email files/*",
		"openid email /read", "openid email files/read/extra", "openid email offline_access",
		"openid email a/a a/b a/c a/d a/e a/f a/g a/h a/i a/j a/k a/l a/m a/n a/o",
	} {
		if _, err := parseLocalSAMLSetup(append(args, "--client-scopes", scopes), io.Discard); err == nil {
			t.Fatal("unsupported client scope configuration accepted")
		}
	}
}
