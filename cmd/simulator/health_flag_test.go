package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A bad operator AWS Health events file stops the start before any state is
// opened; a good one lets the simulator start and serve its events.
func TestHealthEventsFileIsValidatedAtStartUp(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	event := func(region string) string {
		return `{"eventTypes":[{"service":"EC2","code":"AWS_EC2_SYNTHETIC","category":"issue"}],"events":[{"arn":"arn:aws:health:` + region +
			`::event/EC2/AWS_EC2_SYNTHETIC/SYNTHETIC_ONE","startTime":"2026-11-01T00:00:00Z","lastUpdatedTime":"2026-11-01T00:00:00Z","eventScopeCode":"PUBLIC"}]}`
	}
	good := write("good.json", event("us-west-2"))
	for name, tc := range map[string]struct {
		file   string
		accept bool
	}{
		"valid":           {good, true},
		"missing":         {filepath.Join(dir, "none.json"), false},
		"unknown member":  {write("unknown.json", `{"eventTypes":[],"events":[],"notes":1}`), false},
		"bad event":       {write("bad.json", `{"eventTypes":[],"events":[{"arn":"x"}]}`), false},
		"unserved Region": {write("region.json", event("sa-east-1")), false},
		"trailing data":   {write("trailing.json", `{"eventTypes":[],"events":[]}{}`), false},
	} {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state.db")
			ctx, stop := context.WithTimeout(t.Context(), 45*time.Second)
			defer stop()
			output := readyOutput{make(chan string, 1)}
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", state,
					"--health-events-file", tc.file}, output)
			}()
			select {
			case msg := <-output.ready:
				if tc.accept {
					// The loaded file must reach the engine: a start-up that
					// dropped it would list no event.
					endpoint := regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+`).FindString(msg)
					request, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/", strings.NewReader("{}"))
					request.Header.Set("X-Amz-Target", "AWSHealth_20160804.DescribeEvents")
					request.Header.Set("Content-Type", "application/x-amz-json-1.1")
					request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/health/aws4_request, SignedHeaders=host, Signature=0")
					response, err := http.DefaultClient.Do(request)
					if err != nil {
						t.Fatal(err)
					}
					body, _ := io.ReadAll(response.Body)
					response.Body.Close()
					if response.StatusCode != 200 || !strings.Contains(string(body), "SYNTHETIC_ONE") {
						t.Fatalf("the events file did not reach the service: %d %s", response.StatusCode, body)
					}
				}
				stop()
				if err := <-done; err != nil || !tc.accept {
					t.Fatalf("started with %s: accept=%v err=%v", name, tc.accept, err)
				}
			case err := <-done:
				if tc.accept || err == nil || !strings.Contains(err.Error(), "AWS Health events file") {
					t.Fatalf("start-up failed with the wrong error: %v", err)
				}
				if _, statErr := os.Stat(state); statErr == nil {
					t.Fatal("a refused start opened the state database")
				}
			case <-ctx.Done():
				t.Fatal("timed out")
			}
		})
	}
}
