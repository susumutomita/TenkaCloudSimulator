package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// harbour stands in for the AWS Emulator. It issues sessions of two roles, and
// decides about a request with the policies of the role to which it issued the
// session. It checks no signature.
type harbour struct {
	mu       sync.Mutex
	objects  map[string][]byte // by path
	sessions map[string]string // access key and token to a role
	lines    []string
	denied   []string
}

const (
	harbourRole = "arn:aws:iam::000000000000:role/tide-report"
	gaugeRole   = "arn:aws:iam::000000000000:role/tide-gauge"
)

var (
	harbourRoles = map[string]core.Statements{
		harbourRole: {{Effect: "Allow", Action: core.StringList{"s3:GetObject"}, Resource: core.StringList{"arn:aws:s3:::harbour-data/*"}},
			{Effect: "Allow", Action: core.StringList{"s3:PutObject"}, Resource: core.StringList{"arn:aws:s3:::harbour-reports/*"}}},
		gaugeRole: {{Effect: "Allow", Action: core.StringList{"s3:GetObject"}, Resource: core.StringList{"arn:aws:s3:::harbour-data/gauge.bin", "arn:aws:s3:::harbour-data/missing.bin"}}},
	}
	// harbourBucket has the statements of the bucket policy by their principal.
	harbourBucket = map[string]core.Statements{
		harbourRole: {{Effect: "Deny", Action: core.StringList{"s3:GetObject"}, Resource: core.StringList{"arn:aws:s3:::harbour-data/closed.csv", "arn:aws:s3:::harbour-data/gauge.bin"}}},
	}
)

func (h *harbour) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	operation := r.Header.Get("X-Amz-Target")
	_, key, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	key, _, _ = strings.Cut(key, "/")
	role := h.sessions[key+r.Header.Get("X-Amz-Security-Token")]
	action := map[string]string{http.MethodGet: "s3:GetObject", http.MethodHead: "s3:GetObject", http.MethodPut: "s3:PutObject"}[r.Method]
	policy := core.Policy{Version: "2012-10-17", Statement: slices.Concat(harbourRoles[role], harbourBucket[role])}
	decision := core.Evaluate(policy, action, "arn:aws:s3:::"+strings.TrimPrefix(r.URL.Path, "/"))
	form, _ := url.ParseQuery(string(body))
	switch {
	case role == "" && form.Get("Action") == "GetRole":
		_, _ = fmt.Fprintf(w, "<GetRoleResponse><GetRoleResult><Role><Arn>arn:aws:iam::000000000000:role/%s</Arn><AssumeRolePolicyDocument>%s</AssumeRolePolicyDocument></Role></GetRoleResult></GetRoleResponse>", form.Get("RoleName"),
			url.PathEscape(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"codebuild.amazonaws.com"},"Action":"sts:AssumeRole"}]}`))
	case role == "" && form.Get("Action") == "AssumeRole":
		key, token := fmt.Sprintf("ASIATIDE%04d", len(h.sessions)), "synthetic-session-"+rand.Text()
		h.sessions[key+token] = form.Get("RoleArn")
		_, _ = fmt.Fprintf(w, "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>%s</AccessKeyId><SecretAccessKey>synthetic-secret</SecretAccessKey><SessionToken>%s</SessionToken><Expiration>%s</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>",
			key, token, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	case role == "":
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
	case operation == "Logs_20140328.PutLogEvents":
		var in struct {
			LogGroupName, LogStreamName string
			LogEvents                   []struct{ Message string }
		}
		_ = json.Unmarshal(body, &in)
		for _, event := range in.LogEvents {
			h.lines = append(h.lines, in.LogGroupName+" "+event.Message)
		}
		_, _ = w.Write([]byte("{}"))
	case strings.HasPrefix(operation, "Logs_20140328."):
		_, _ = w.Write([]byte("{}"))
	case decision != "allowed":
		h.denied = append(h.denied, decision+" "+r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code><Message>not allowed</Message></Error>"))
	case r.Method == http.MethodPut:
		h.objects[r.URL.Path] = body
	case h.objects[r.URL.Path] == nil:
		w.WriteHeader(http.StatusNotFound)
	default:
		object := h.objects[r.URL.Path]
		w.Header().Set("Content-Length", fmt.Sprint(len(object)))
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("ETag", `"object"`)
		_, _ = w.Write(object)
	}
}

func harbourArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for name, text := range files {
		member, err := w.Create(name)
		if err == nil {
			_, err = member.Write([]byte(text))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestContainerBuildsWithARealEngine is opt-in, because it needs a container
// engine and an image with node, bash, unzip and the AWS CLI. It pulls nothing.
func TestContainerBuildsWithARealEngine(t *testing.T) {
	engine, image := os.Getenv("TENKACLOUD_BUILD_ENGINE"), os.Getenv("TENKACLOUD_BUILD_IMAGE")
	if engine == "" || image == "" {
		t.Skip("set TENKACLOUD_BUILD_ENGINE to the absolute path of a Docker-compatible command and TENKACLOUD_BUILD_IMAGE to a local image with node, bash, unzip and the AWS CLI")
	}
	gauge := make([]byte, 100_000)
	for i := range gauge {
		gauge[i] = byte(i * 7 >> (i % 3)) // no text in any encoding
	}
	state := &harbour{sessions: map[string]string{}, objects: map[string][]byte{"/harbour-data/gauge.bin": gauge, "/harbour-data/closed.csv": []byte("closed"), "/harbour-data/scripts.zip": harbourArchive(t, map[string]string{
		"tides.csv": "north,3\nsouth,7\neast,5\n",
		"run.sh": `HIGHEST=$(awk -F, '$2 > top { top = $2; name = $1 } END { print name }' "$(dirname "${BASH_SOURCE[0]}")/tides.csv")
aws s3 cp s3://harbour-data/closed.csv /tmp/closed.csv && CLOSED=readable || CLOSED="refused with $?"
curl --silent --fail https://tides.example.test/now > now.txt
mkdir -p out && cp now.txt out/now.txt
`,
	})}}
	emulator := httptest.NewTLSServer(state)
	defer emulator.Close()
	tides := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "high water, asked as ", r.Host)
	}))
	defer tides.Close()

	root := t.TempDir()
	ca := func(server *httptest.Server) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	}
	_, port, _ := net.SplitHostPort(emulator.Listener.Addr().String())
	private := filepath.Join(root, port)
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{filepath.Join(private, "ca.pem"): ca(emulator), filepath.Join(root, "tides.pem"): ca(tides),
		filepath.Join(private, "emulator_credentials"): []byte("[default]\naws_access_key_id = TESTONLY\naws_secret_access_key = synthetic\n")} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	output, done := readyOutput{make(chan string, 16)}, make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--listen=127.0.0.1:0", "--token-file", filepath.Join(root, "operator"), "--aws-sdk-dir", filepath.Join(root, "sdk"), "--aws-emulator-dir", private,
			"--aws-route=*=aws-emulator", "--aws-route=codebuild=tenka", "--aws-route=sts.assumed-roles=aws-emulator",
			"--build-engine", engine, "--build-image", "aws/codebuild/standard:7.0=" + image, "--build-host", "tides.example.test=https://" + tides.Listener.Addr().String() + "," + filepath.Join(root, "tides.pem")}, output)
	}()
	endpoint := ""
	for endpoint == "" {
		select {
		case text := <-output.ready:
			if _, rest, found := strings.Cut(text, "AWS simulation endpoint "); found {
				endpoint = strings.TrimSpace(rest)
			}
		case err := <-done:
			t.Fatal(err)
		}
	}
	token, err := os.ReadFile(filepath.Join(root, "operator"))
	if err != nil {
		t.Fatal(err)
	}
	authority, err := os.ReadFile(filepath.Join(root, "sdk", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(authority)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	defer client.CloseIdleConnections()
	call := func(operation string, input any) map[string]any {
		t.Helper()
		body, _ := json.Marshal(input)
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/", bytes.NewReader(body))
		request.Header.Set("X-Simulator-Token", strings.TrimSpace(string(token)))
		request.Header.Set("Content-Type", "application/x-amz-json-1.1")
		request.Header.Set("X-Amz-Target", "CodeBuild_20161006."+operation)
		request.Header.Set("X-Simulator-Region", "us-east-1")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(response.Body).Decode(&out); err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v %v", operation, response.StatusCode, out, err)
		}
		return out
	}
	build := func(id string) map[string]any {
		return call("BatchGetBuilds", map[string]any{"ids": []string{id}})["builds"].([]any)[0].(map[string]any)
	}
	finished := func(id string) map[string]any {
		result := build(id)
		for deadline := time.Now().Add(2 * time.Minute); result["buildComplete"] != true && time.Now().Before(deadline); result = build(id) {
			time.Sleep(200 * time.Millisecond)
		}
		return result
	}
	containers := func() string {
		out, err := exec.Command(engine, "ps", "--all", "--quiet", "--filter", "name=tenkacloud-build-").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	call("CreateProject", map[string]any{"name": "tide-report", "serviceRole": harbourRole,
		"source": map[string]any{"type": "NO_SOURCE", "buildspec": `{"version":"0.2","env":{"shell":"bash","exported-variables":["HIGHEST","CLOSED","ENDED"]},
			"phases":{"build":{"commands":"set -euo pipefail\naws s3 cp \"$SCRIPT_URI\" /tmp/scripts.zip\nunzip -q /tmp/scripts.zip -d /tmp/scripts\n. /tmp/scripts/run.sh"},
			"post_build":{"commands":["ENDED=\"in $PWD with $CODEBUILD_BUILD_SUCCEEDING\""]}},
			"artifacts":{"files":["**/*"],"base-directory":"out"}}`},
		"artifacts": map[string]any{"type": "S3", "location": "harbour-reports", "path": "daily", "packaging": "NONE", "name": "latest"},
		"environment": map[string]any{"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "computeType": "BUILD_GENERAL1_SMALL", "privilegedMode": true,
			"environmentVariables": []any{map[string]any{"name": "SCRIPT_URI", "value": "s3://harbour-data/scripts.zip"}}}})

	t.Run("a build runs its commands as the service role", func(t *testing.T) {
		started := time.Now()
		first := call("StartBuild", map[string]any{"projectName": "tide-report"})["build"].(map[string]any)
		if first["buildStatus"] != "IN_PROGRESS" || time.Since(started) > 5*time.Second {
			t.Fatalf("StartBuild waited %v and returned %v", time.Since(started), first["buildStatus"])
		}
		result := finished(first["id"].(string))
		if containers() != "" {
			t.Error("the container outlived the build")
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		text := strings.Join(state.lines, "")
		exported, _ := json.Marshal(result["exportedEnvironmentVariables"])
		if result["buildStatus"] != "SUCCEEDED" || string(exported) != `[{"name":"HIGHEST","value":"south"},{"name":"CLOSED","value":"refused with 1"},{"name":"ENDED","value":"in /codebuild/output/src/src with 1"}]` {
			t.Fatalf("%v %s\n%v\n%s", result["buildStatus"], exported, result["phases"], text)
		}
		if !slices.Contains(state.denied, "explicitDeny HEAD /harbour-data/closed.csv") {
			t.Errorf("the role's refusal was not seen: %v", state.denied)
		}
		if got := string(state.objects["/harbour-reports/daily/latest/now.txt"]); got != "high water, asked as "+tides.Listener.Addr().String() {
			t.Errorf("artifact: %q", got)
		}
		if !strings.Contains(text, "/aws/codebuild/tide-report [Container] ") || !strings.Contains(text, "Phase complete: BUILD State: SUCCEEDED") || strings.Contains(text, "ASIATIDE") {
			t.Errorf("log:\n%s", text)
		}
	})
	t.Run("aws s3 cp copies an object as the role of its build", func(t *testing.T) {
		call("CreateProject", map[string]any{"name": "tide-gauge", "serviceRole": gaugeRole, "source": map[string]any{"type": "NO_SOURCE", "buildspec": "{}"},
			"artifacts": map[string]any{"type": "NO_ARTIFACTS"}, "environment": map[string]any{"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "computeType": "BUILD_GENERAL1_SMALL"}})
		for _, tc := range []struct{ project, object, option, status, copied, seen string }{
			{"tide-gauge", "gauge.bin", "", "SUCCEEDED", fmt.Sprintf("%x  -", sha256.Sum256(gauge)), "download: s3://harbour-data/gauge.bin to copy/gauge.bin"},
			{"tide-gauge", "missing.bin", "", "FAILED", "absent", "(404)"},
			{"tide-gauge", "scripts.zip", "", "FAILED", "absent", "implicitDeny HEAD /harbour-data/scripts.zip"}, // The policy of the other role allows it.
			{"tide-report", "gauge.bin", "", "FAILED", "absent", "explicitDeny HEAD /harbour-data/gauge.bin"},    // The role allows it, and the bucket refuses this role.
			{"tide-gauge", "gauge.bin", "--no-such-option", "FAILED", "absent", "Unknown options: --no-such-option"},
		} {
			state.mu.Lock()
			state.lines, state.denied = nil, nil
			state.mu.Unlock()
			result := finished(call("StartBuild", map[string]any{"projectName": tc.project, "buildspecOverride": `{"version":"0.2","env":{"exported-variables":["COPIED"]},"phases":{
				"build":{"commands":["aws s3 cp s3://harbour-data/` + tc.object + ` copy/gauge.bin ` + tc.option + `"]},
				"post_build":{"commands":["COPIED=$(test -e copy && sha256sum < copy/gauge.bin || echo absent)"]}}}`})["build"].(map[string]any)["id"].(string))
			exported, _ := json.Marshal(result["exportedEnvironmentVariables"])
			state.mu.Lock()
			text := strings.Join(state.lines, "") + strings.Join(state.denied, "\n")
			state.mu.Unlock()
			if result["buildStatus"] != tc.status || string(exported) != `[{"name":"COPIED","value":"`+tc.copied+`"}]` || !strings.Contains(text, tc.seen) {
				t.Errorf("%s %s of %s: %v %s\n%v\n%s", tc.object, tc.option, tc.project, result["buildStatus"], exported, result["phases"], text)
			}
		}
	})
	sleeping := func(t *testing.T) string {
		t.Helper()
		id := call("StartBuild", map[string]any{"projectName": "tide-report", "buildspecOverride": "version: 0.2\nphases:\n  build:\n    commands: echo asleep; sleep 600\n"})["build"].(map[string]any)["id"].(string)
		for deadline := time.Now().Add(time.Minute); build(id)["currentPhase"] != "BUILD"; time.Sleep(100 * time.Millisecond) {
			if now := build(id); now["buildComplete"] == true || time.Now().After(deadline) {
				t.Fatalf("the build does not reach its command: %v", now["phases"])
			}
		}
		return id
	}
	gone := func(t *testing.T) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); containers() != ""; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("a container is left")
			}
		}
	}
	t.Run("StopBuild ends a running command", func(t *testing.T) {
		id := sleeping(t)
		if stopped := call("StopBuild", map[string]any{"id": id})["build"].(map[string]any); stopped["buildStatus"] != "STOPPED" {
			t.Errorf("status %v", stopped["buildStatus"])
		}
		gone(t)
		if status := build(id)["buildStatus"]; status != "STOPPED" {
			t.Errorf("status %v after the container ended", status)
		}
	})
	t.Run("a container ends with the simulator", func(t *testing.T) {
		sleeping(t)
		if containers() == "" {
			t.Fatal("no container runs")
		}
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if containers() != "" {
			t.Error("a container is left")
		}
	})
}

func TestContainerBuildFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for the engine is a POSIX shell script")
	}
	root := t.TempDir()
	engine := filepath.Join(root, "engine")
	if err := os.WriteFile(engine, []byte("#!/bin/sh\necho sha256:"+strings.Repeat("0", 64)+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	routed := []string{"--listen=127.0.0.1:0", "--state=:memory:", "--token-file", filepath.Join(root, "operator"), "--aws-emulator-dir", fakeEmulatorDir(t),
		"--aws-route=*=aws-emulator", "--aws-route=codebuild=tenka", "--aws-route=sts.assumed-roles=aws-emulator"}
	profile := []string{"--aws-sdk-dir", filepath.Join(root, "sdk")}
	builds := []string{"--build-engine", engine, "--build-image", "a:1=b:1"}
	for want, args := range map[string][]string{
		"":                                 slices.Concat(routed, profile, builds),
		"require --build-engine":           slices.Concat(routed, profile, builds[2:]),
		"requires CodeBuild builds":        builds,
		"replaces --codebuild-worker-fd":   slices.Concat(routed, profile, builds, []string{"--codebuild-worker-fd=3"}),
		"requires --aws-sdk-dir":           slices.Concat(routed, builds),
		"CodeBuild builds in tenka, and I": slices.Concat(routed[:len(routed)-1], profile, builds),
	} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := run(ctx, args, io.Discard); (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}
}
