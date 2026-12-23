package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type readyOutput struct{ ready chan string }

func (w readyOutput) Write(data []byte) (int, error) { w.ready <- string(data); return len(data), nil }
func TestLifecycleServesRealRequestsAndStops(t *testing.T) {
	t.Run("default", func(t *testing.T) { testLocalLifecycle(t, false) })
	t.Run("with Firehose delivery", func(t *testing.T) { testLocalLifecycle(t, true) })
}

func testLocalLifecycle(t *testing.T, firehoseEnabled bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := readyOutput{make(chan string, 1)}
	done := make(chan error, 1)
	go func() {
		args := []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", t.TempDir() + "/state.db"}
		if firehoseEnabled {
			args = append(args, "--firehose-s3-delivery")
		}
		done <- run(ctx, args, output)
	}()
	var message string
	select {
	case message = <-output.ready:
	case err := <-done:
		t.Fatalf("server failed before readiness: %v", err)
	// Cold SQLite/Wasm compilation under -race can exceed 10s on shared CI CPUs.
	case <-time.After(45 * time.Second):
		t.Fatal("server did not become ready")
	}
	_, endpoint, ok := strings.Cut(message, "AWS simulation endpoint ")
	if !ok {
		t.Fatal(message)
	}
	endpoint = strings.TrimSpace(endpoint)
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Get(endpoint + "/_simulator/health")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || !bytes.Contains(body, []byte(`"status":"ok"`)) {
		t.Fatalf("unhealthy listener: %d %s %v", response.StatusCode, body, err)
	}
	request, err := http.NewRequest("PUT", endpoint+"/cli-created", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err = client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatal(response.StatusCode)
	}
	producer, err := http.NewRequest("POST", endpoint+"/", strings.NewReader(`{"DeliveryStreamName":"missing","Record":{"Data":"YQ=="}}`))
	if err != nil {
		t.Fatal(err)
	}
	producer.Header.Set("X-Amz-Target", "Firehose_20150804.PutRecord")
	producer.Header.Set("Content-Type", "application/x-amz-json-1.1")
	response, err = client.Do(producer)
	if err != nil {
		t.Fatal(err)
	}
	body, err = io.ReadAll(response.Body)
	response.Body.Close()
	code, want := 500, "ServiceUnavailableException"
	if firehoseEnabled {
		code, want = 400, "ResourceNotFoundException"
	}
	if err != nil || response.StatusCode != code || !bytes.Contains(body, []byte(want)) {
		t.Fatalf("Firehose readiness %d %s: %v", response.StatusCode, body, err)
	}
	cancel()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("graceful shutdown did not finish")
	}
	if response, err = client.Get(endpoint + "/_simulator/health"); err == nil {
		response.Body.Close()
		t.Fatal("listener remained open after shutdown")
	}
}

// A client may open a spare connection and never use it.
func TestShutdownWaitsForRequestsOnly(t *testing.T) {
	for name, test := range map[string]struct {
		request string
		want    error
	}{
		"connection without a request": {"", nil},
		"request without its body":     {"POST / HTTP/1.1\r\nHost: 127.0.0.1\r\nX-Amz-Target: AmazonSSM.PutParameter\r\nContent-Length: 9\r\n\r\n", context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			output := readyOutput{make(chan string, 1)}
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", filepath.Join(t.TempDir(), "state.db")}, output)
			}()
			var endpoint string
			select {
			case message := <-output.ready:
				_, endpoint, _ = strings.Cut(strings.TrimSpace(message), "AWS simulation endpoint ")
			case err := <-done:
				t.Fatal("server failed before readiness", err)
			case <-time.After(45 * time.Second):
				t.Fatal("server did not become ready")
			}
			open, err := net.Dial("tcp", strings.TrimPrefix(endpoint, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			defer open.Close()
			if _, err := io.WriteString(open, test.request); err != nil {
				t.Fatal(err)
			}
			// The server accepts connections in order, so it has the first one now.
			client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			response, err := client.Get(endpoint + "/_simulator/health")
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, test.want) {
					t.Errorf("shutdown: %v, want %v", err, test.want)
				}
			case <-time.After(20 * time.Second):
				t.Error("the server did not stop")
			}
		})
	}
}

func TestInvalidConfigurationDoesNotStartAListener(t *testing.T) {
	for _, args := range [][]string{
		{"--codebuild-worker-fd", "3"},
		{"--codebuild-allow-action", "s3:*"},
		{"--codebuild-allow-action", "s3:GetObject", "--codebuild-allow-action", "s3:GetObject"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "3", "--codebuild-allow-action", "codebuild:StartBuild"},
		{"--codebuild-allow-action", "dynamodb:GetItem"},
		{"--codebuild-allow-action", "dynamodb:PutItem"},
		{"--codebuild-allow-action", "ssm:GetParameter"},
		{"--codebuild-history-env", "JOB_ID"},
		{"--codebuild-history-env", "JOB_ID", "--codebuild-history-env", "JOB_ID"},
		{"--codebuild-history-env", "AWS_SECRET_ACCESS_KEY"},
		{"--codebuild-history-env", "*"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "3", "--codebuild-allow-action", "ssm:GetParameter"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "3", "--codebuild-allow-action", "dynamodb:GetItem"},
		{"--codebuild-child-worker-fd", "3"},
		{"--codebuild-allow-action", "s3:GetObject"},
		{"--codebuild-allow-action", "s3:PutObject"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "3", "--codebuild-child-worker-fd", "3"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "3", "--codebuild-child-worker-fd", "1024"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "2"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "1024"},
		{"--aws-route", "codebuild=tenka", "--codebuild-worker-fd", "3", "--unsafe-no-auth"},
		{"--aws-route", "s3=tenka", "--unsafe-no-auth"}, {"--allow-remote", "--aws-route", "s3=tenka"}, {"--aws-route", "s3=unknown"}, {"--aws-route", "s3=aws-emulator"}, {"--unknown-option"}, {"unexpected"}, {"--listen", "invalid"}, {"--listen", "0.0.0.0:0"}, {"--listen", "localhost:0"}} {
		if err := run(context.Background(), args, io.Discard); err == nil {
			t.Fatalf("invalid arguments succeeded: %v", args)
		}
	}
	if err := run(context.Background(), []string{"--help"}, io.Discard); err != flag.ErrHelp {
		t.Fatalf("help returned %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err = run(context.Background(), []string{"--listen", listener.Addr().String()}, io.Discard); err == nil {
		t.Fatal("occupied port succeeded")
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	probe.Close()
	if err = run(context.Background(), []string{"--listen", address, "--state", t.TempDir()}, io.Discard); err == nil {
		t.Fatal("directory accepted as SQLite state")
	}
	recovered, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal("failed state initialization leaked its listener", err)
	}
	recovered.Close()
}

// New worker SDK operations use the common action option. Do not make
// application or downstream service switches part of the simulator CLI.
func TestCodeBuildWorkerCLIContract(t *testing.T) {
	var usage bytes.Buffer
	if err := run(context.Background(), []string{"-help"}, &usage); err != flag.ErrHelp {
		t.Fatal(err)
	}
	want := map[string]bool{
		"-codebuild-worker-fd": true, "-codebuild-child-worker-fd": true,
		"-codebuild-allow-action": true, "-codebuild-history-env": true,
	}
	for line := range strings.SplitSeq(usage.String(), "\n") {
		option, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if !strings.HasPrefix(option, "-codebuild-") {
			continue
		}
		if !want[option] {
			t.Errorf("unexpected CodeBuild option %s, register SDK operations in the provider", option)
		}
		delete(want, option)
	}
	if len(want) != 0 {
		t.Errorf("missing options: %v", want)
	}
}

// fakeEmulatorDir writes the files a local AWS Emulator leaves for its port.
func fakeEmulatorDir(t *testing.T) string {
	t.Helper()
	backend := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(backend.Close)
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), port)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: backend.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), ca, 0600); err != nil {
		t.Fatal(err)
	}
	profile := "[default]\naws_access_key_id = TESTONLY\naws_secret_access_key = synthetic\n"
	if err := os.WriteFile(filepath.Join(dir, "emulator_credentials"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCodeBuildProjectRoutingWithoutWorker(t *testing.T) {
	root, dir := t.TempDir(), fakeEmulatorDir(t)

	policy := writePolicy(t, `permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);
forbid (principal == Emulator::"aws", action, resource == Service::"codebuild");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codebuild");`)
	for form, owners := range map[string][]string{
		"flags":  {"--aws-route=*=aws-emulator", "--aws-route=codebuild=tenka", "--aws-route=codebuild.projects=aws-emulator"},
		"policy": {"--aws-delegation-policy", policy},
	} {
		// Start the regular binary's listener and stop as soon as it is ready.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var output bytes.Buffer
		args := append([]string{"--listen=127.0.0.1:0", "--state=:memory:", "--token-file", filepath.Join(root, "operator-"+form),
			"--aws-sdk-dir", filepath.Join(root, "sdk-"+form), "--aws-emulator-dir", dir}, owners...)
		if err := run(ctx, args, &output); err != nil {
			t.Fatalf("%s: %v", form, err)
		}
		if !strings.Contains(output.String(), "AWS simulation endpoint https://127.0.0.1:") {
			t.Fatalf("%s: missing SDK endpoint", form)
		}
	}
}
