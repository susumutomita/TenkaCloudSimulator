package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	registerTestApp    = "00000000-0000-4000-8000-000000000001"
	registerTestClient = "00000000-0000-4000-8000-000000000002"
	registerTestSP     = "00000000-0000-4000-8000-000000000003"
	registerTestGraph  = "00000000-0000-4000-8000-000000000004"
	registerTestTenant = "00000000-0000-4000-8000-000000000005"
	registerTestSecret = "synthetic+value=&%/only"
	registerTestToken  = "synthetic-directory-access"
	registerTestName   = "Archive reader"
	registerTestPath   = "/v1.0/applications/" + registerTestApp
)

var registerTestAdmin = strings.Repeat("a1", 32)

type registerTestCall struct {
	method, path, bearer string
	input                any
	status               int
	reply                any
}

func registerTestPlan() []registerTestCall {
	app := map[string]string{"id": registerTestApp, "appId": registerTestClient, "displayName": registerTestName}
	return []registerTestCall{
		{"POST", "/v1.0/applications", registerTestAdmin, map[string]any{"displayName": registerTestName}, 201, app},
		{"POST", "/v1.0/servicePrincipals", registerTestAdmin, map[string]any{"appId": registerTestClient}, 201,
			map[string]string{"id": registerTestSP, "appId": registerTestClient}},
		{"POST", "/v1.0/servicePrincipals/" + registerTestSP + "/appRoleAssignments", registerTestAdmin,
			map[string]any{"principalId": registerTestSP, "resourceId": registerTestGraph, "appRoleId": "9a5d68dd-52b0-4cc2-bd40-abcf44ac3a30"}, 201, nil},
		{"POST", registerTestPath + "/addPassword", registerTestAdmin,
			map[string]any{"passwordCredential": map[string]any{"displayName": registerTestName}}, 200,
			map[string]string{"keyId": "00000000-0000-4000-8000-000000000006", "secretText": registerTestSecret}},
		{"POST", "/" + registerTestTenant + "/oauth2/v2.0/token", "", url.Values{
			"grant_type": {"client_credentials"}, "scope": {"https://graph.microsoft.com/.default"},
			"client_id": {registerTestClient}, "client_secret": {registerTestSecret},
		}, 200, map[string]string{"access_token": registerTestToken, "token_type": "Bearer"}},
		{"GET", registerTestPath, registerTestToken, nil, 200, app},
	}
}

func registerTestFiles(t *testing.T, calls []registerTestCall) (string, string, []string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ca, _, certs, err := localSSOTLS(1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "registration.json")
	var count atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := int(count.Add(1)) - 1
		if index >= len(calls) {
			t.Error("unexpected request")
			w.WriteHeader(400)
			return
		}
		step := calls[index]
		auth := ""
		if step.bearer != "" {
			auth = "Bearer " + step.bearer
		}
		if r.Method != step.method || r.RequestURI != step.path || r.Header.Get("Authorization") != auth {
			t.Errorf("incorrect request at step %d", index)
		}
		if _, err := os.Lstat(out); !os.IsNotExist(err) {
			t.Error("registration published before verification")
		}
		switch input := step.input.(type) {
		case nil:
			if r.ContentLength != 0 {
				t.Error("unexpected request body")
			}
		case url.Values:
			if r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || r.ParseForm() != nil || !reflect.DeepEqual(r.PostForm, input) {
				t.Error("incorrect client credentials form")
			}
		default:
			var data any
			if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&data) != nil || !reflect.DeepEqual(data, input) {
				t.Errorf("incorrect request body at step %d", index)
			}
		}
		if step.status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/refused-target")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.status)
		if step.reply != nil {
			_ = json.NewEncoder(w).Encode(step.reply)
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{Certificates: certs, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	t.Cleanup(func() {
		server.Close()
		if got := int(count.Load()); got != len(calls) {
			t.Errorf("saw %d requests, want %d", got, len(calls))
		}
	})
	for name, data := range map[string]string{
		"endpoint": server.URL + "\n", "admin-token": registerTestAdmin + "\n",
		"ca.pem": string(ca), "tenant-id": registerTestTenant + "\n", "graph-id": registerTestGraph + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, out, []string{"--directory", dir, "--display-name", registerTestName, "--permission", "Application.Read.All", "--output", out}
}

func registerTestRun(t *testing.T, args []string) error {
	t.Helper()
	var output bytes.Buffer
	err := runEntraGraphRegister(t.Context(), args, &output)
	for _, value := range []string{registerTestAdmin, registerTestSecret, registerTestToken, "private-response-marker"} {
		if strings.Contains(output.String(), value) || (err != nil && strings.Contains(err.Error(), value)) {
			t.Fatal("private registration data was exposed")
		}
	}
	return err
}

func TestEntraGraphRegister(t *testing.T) {
	_, out, args := registerTestFiles(t, registerTestPlan())
	if err := registerTestRun(t, args); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(out)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatal("missing private output")
	}
	data, err := os.ReadFile(out)
	var got map[string]string
	if err != nil || json.Unmarshal(data, &got) != nil || !reflect.DeepEqual(got, map[string]string{
		"tenantId": registerTestTenant, "clientId": registerTestClient, "clientSecret": registerTestSecret,
	}) {
		t.Fatal("incorrect registration result")
	}
	if registerTestRun(t, args) == nil {
		t.Fatal("existing output was accepted")
	}
	if current, err := os.ReadFile(out); err != nil || !bytes.Equal(data, current) {
		t.Fatal("existing output was changed")
	}
}

func TestEntraGraphRegisterRollsBack(t *testing.T) {
	for _, test := range []struct {
		name          string
		index, status int
		reply         any
	}{
		{"creation refused", 0, 403, "private-response-marker"},
		{"wrong principal", 1, 201, map[string]string{"appId": registerTestGraph, "id": registerTestSP}},
		{"role refused", 2, 403, "private-response-marker"},
		{"missing password", 3, 200, map[string]string{}},
		{"token redirect", 4, 307, "private-response-marker"},
		{"token refused", 4, 401, "private-response-marker"},
		{"operator authority refused", 4, 200, map[string]string{"access_token": registerTestAdmin, "token_type": "Bearer"}},
		{"wrong object", 5, 200, map[string]string{"id": registerTestSP, "appId": registerTestClient, "displayName": registerTestName}},
		{"wrong client", 5, 200, map[string]string{"id": registerTestApp, "appId": registerTestSP, "displayName": registerTestName}},
		{"wrong name", 5, 200, map[string]string{"id": registerTestApp, "appId": registerTestClient, "displayName": "other"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan := registerTestPlan()[:test.index+1]
			plan[test.index].status, plan[test.index].reply = test.status, test.reply
			if test.index != 0 {
				plan = append(plan, registerTestCall{"DELETE", registerTestPath, registerTestAdmin, nil, 204, nil})
			}
			_, out, args := registerTestFiles(t, plan)
			if registerTestRun(t, args) == nil {
				t.Fatal("failed registration was accepted")
			}
			if _, err := os.Lstat(out); !os.IsNotExist(err) {
				t.Fatal("failed registration left an output")
			}
		})
	}
}

func TestEntraGraphRegisterRefusesUnsafeInputs(t *testing.T) {
	dir, out, args := registerTestFiles(t, nil)
	reject := func(a []string) {
		t.Helper()
		if registerTestRun(t, a) == nil {
			t.Fatal("unsafe registration accepted")
		}
	}
	for index, value := range map[int]string{1: "relative", 3: " ", 5: "User.Read.All", 7: "relative"} {
		bad := append([]string(nil), args...)
		bad[index] = value
		reject(bad)
	}
	reject(args[:6])
	reject(append(args, "--permission", "Application.Read.All"))
	reject(append(args, "--unexpected"))
	if err := os.Symlink(filepath.Join(dir, "absent"), out); err != nil {
		t.Fatal(err)
	}
	reject(args)
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	reject(append([]string{"--directory", link}, args[2:]...))
	reject(append(args[:6:6], "--output", filepath.Join(link, "registration.json")))
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	reject(args)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	endpoint := filepath.Join(dir, "endpoint")
	original, err := os.ReadFile(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"http://127.0.0.1:443", "https://localhost:443", "https://127.0.0.2:443", "https://127.0.0.1:0", "https://127.0.0.1:65536", "https://127.0.0.1:443/path", "https://user@127.0.0.1:443"} {
		if err := os.WriteFile(endpoint, []byte(bad+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		reject(args)
	}
	if err := os.WriteFile(endpoint, original, 0600); err != nil {
		t.Fatal(err)
	}
	admin := filepath.Join(dir, "admin-token")
	if err := os.Chmod(admin, 0644); err != nil {
		t.Fatal(err)
	}
	reject(args)
	if err := os.Chmod(admin, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(admin, admin+".other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(admin+".other", admin); err != nil {
		t.Fatal(err)
	}
	reject(args)
}

func TestEntraGraphRegisterRequiresDedicatedCA(t *testing.T) {
	dir, _, args := registerTestFiles(t, nil)
	ca, _, _, err := localSSOTLS(1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), ca, 0600); err != nil {
		t.Fatal(err)
	}
	if registerTestRun(t, args) == nil {
		t.Fatal("accepted a different directory's CA")
	}
}

func TestEntraGraphRegisterHelp(t *testing.T) {
	var output bytes.Buffer
	if runEntraGraphRegister(context.Background(), []string{"--help"}, &output) == nil || !strings.Contains(output.String(), "entra-graph register-application ") {
		t.Fatal("registration help missing")
	}
}

func TestEntraGraphDirectoryInputs(t *testing.T) {
	var help bytes.Buffer
	if err := run(t.Context(), []string{"entra-graph", "--help"}, &help); err != nil ||
		!strings.Contains(help.String(), "entra-graph serve") || !strings.Contains(help.String(), "register-application") {
		t.Fatal("missing directory CLI commands")
	}
	dir, out, args := registerTestFiles(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runEntraGraphRegister(ctx, args, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatal("registration did not honor cancellation")
	}
	for _, path := range []string{"relative", filepath.Join(dir, "absent", "directory")} {
		if run(ctx, []string{"entra-graph", "serve", "--directory", path}, io.Discard) == nil {
			t.Fatal("accepted invalid directory")
		}
	}
	for _, tc := range []struct{ file, value string }{
		{"graph-id", registerTestGraph},
		{"tenant-id", "invalid\n"},
		{"ca.pem", "not a certificate\n"},
		{"ca.pem", "-----BEGIN CERTIFICATE-----\nAQID\n-----END CERTIFICATE-----\n"},
	} {
		path := filepath.Join(dir, tc.file)
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(tc.value), 0600); err != nil {
			t.Fatal(err)
		}
		if registerTestRun(t, args) == nil {
			t.Errorf("accepted malformed %s", tc.file)
		}
		if err := os.WriteFile(path, saved, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatal("invalid input produced a registration")
	}
}

func TestEntraGraphRegisterReportsCleanupFailure(t *testing.T) {
	plan := registerTestPlan()[:1]
	plan[0].reply = map[string]string{"id": registerTestApp, "appId": registerTestClient, "displayName": "Unexpected"}
	plan = append(plan, registerTestCall{"DELETE", registerTestPath, registerTestAdmin, nil, 500, "private-response-marker"})
	_, out, args := registerTestFiles(t, plan)
	err := registerTestRun(t, args)
	if err == nil || !strings.Contains(err.Error(), "invalid synthetic Entra application") || !strings.Contains(err.Error(), "cleanup failed") {
		t.Fatal("expected registration and cleanup failures")
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatal("incomplete application published")
	}
}

func TestEntraGraphAssignmentRegistrationRollback(t *testing.T) {
	const assignment = "06b708a9-e830-4db3-a914-8e69da51d44f"
	for _, scenario := range []string{"consent refused", "missing", "duplicate", "wrong resource", "wrong principal", "wrong role"} {
		t.Run(scenario, func(t *testing.T) {
			base := registerTestPlan()
			extra := base[2]
			extra.input = map[string]any{"principalId": registerTestSP, "resourceId": registerTestGraph, "appRoleId": assignment}
			plan := append([]registerTestCall{}, base[:3]...)
			if scenario == "consent refused" {
				extra.status = 403
				plan = append(plan, extra)
			} else {
				plan = append(plan, extra)
				plan = append(plan, base[3:]...)
				second := map[string]any{"principalId": registerTestSP, "resourceId": registerTestGraph, "appRoleId": assignment}
				grants := []any{base[2].input, second}
				switch scenario {
				case "missing":
					grants = grants[:1]
				case "duplicate":
					grants[1] = grants[0]
				case "wrong resource":
					second["resourceId"] = registerTestSP
				case "wrong principal":
					second["principalId"] = registerTestGraph
				case "wrong role":
					second["appRoleId"] = registerTestGraph
				}
				plan = append(plan, registerTestCall{"GET", extra.path, registerTestToken, nil, 200, map[string]any{"value": grants}})
			}
			plan = append(plan, registerTestCall{"DELETE", registerTestPath, registerTestAdmin, nil, 204, nil})
			_, out, args := registerTestFiles(t, plan)
			args = append(args, "--tenant-id", registerTestTenant, "--assignment-permission", "AppRoleAssignment.ReadWrite.All")
			if registerTestRun(t, args) == nil {
				t.Fatal("accepted inconsistent grant")
			}
			if _, err := os.Lstat(out); !os.IsNotExist(err) {
				t.Fatal("published unverified registration")
			}
		})
	}
}
