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

// A bad operator Trusted Advisor file stops the start before any state is
// opened; a good one lets the simulator start and reaches the service.
func TestTrustedAdvisorDataFileIsValidatedAtStartUp(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := write("good.json", `{"checks":[{"id":"synthetic-check","name":"Synthetic","description":"Synthetic","awsServices":["s3"],"pillars":["security"],"source":"manual","metadata":{}}],"recommendations":[]}`)
	for name, tc := range map[string]struct {
		file   string
		accept bool
	}{
		"valid":          {good, true},
		"missing":        {filepath.Join(dir, "none.json"), false},
		"unknown member": {write("unknown.json", `{"checks":[],"price":1}`), false},
		"bad check":      {write("bad.json", `{"checks":[{"id":"x y"}]}`), false},
		"trailing data":  {write("trailing.json", `{"checks":[]}{}`), false},
	} {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state.db")
			ctx, stop := context.WithTimeout(t.Context(), 45*time.Second)
			defer stop()
			output := readyOutput{make(chan string, 1)}
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", state,
					"--trustedadvisor-data-file", tc.file}, output)
			}()
			select {
			case msg := <-output.ready:
				if tc.accept {
					// The loaded file must reach the engine: a start-up that
					// dropped it would list no check.
					endpoint := regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+`).FindString(msg)
					request, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/v1/checks", nil)
					request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/trustedadvisor/aws4_request, SignedHeaders=host, Signature=0")
					response, err := http.DefaultClient.Do(request)
					if err != nil {
						t.Fatal(err)
					}
					body, _ := io.ReadAll(response.Body)
					response.Body.Close()
					if response.StatusCode != 200 || !strings.Contains(string(body), "synthetic-check") {
						t.Fatalf("the data file did not reach the service: %d %s", response.StatusCode, body)
					}
				}
				stop()
				if err := <-done; err != nil || !tc.accept {
					t.Fatalf("started with %s: accept=%v err=%v", name, tc.accept, err)
				}
			case err := <-done:
				if tc.accept || err == nil || !strings.Contains(err.Error(), "Trusted Advisor data file") {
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
