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

// A file that fails the rules checked while it is loaded stops the start
// before any state is opened; a good one reaches the AWS Artifact service.
// The account of a customer agreement ARN is checked later, when the engine
// starts: that file also stops the start, after the state database exists.
func TestArtifactDocumentsFileIsValidatedAtStartUp(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := write("good.json", `{"reports":[{"id":"report-AAAAAAAAAAAAAAAA","version":1,"name":"Synthetic start-up report"}]}`)
	for name, tc := range map[string]struct {
		file   string
		accept bool
		late   bool
	}{
		"valid":             {good, true, false},
		"foreign agreement": {write("foreign.json", `{"customerAgreements":[{"id":"customer-agreement-0000000000000001","arn":"arn:aws:artifact::111111111111:customer-agreement/customer-agreement-0000000000000001"}]}`), false, true},
		"missing":           {filepath.Join(dir, "none.json"), false, false},
		"unknown member":    {write("unknown.json", `{"reports":[],"documents":[]}`), false, false},
		"bad report":        {write("bad.json", `{"reports":[{"id":"x","version":1}]}`), false, false},
		"trailing data":     {write("trailing.json", `{"reports":[]}{}`), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state.db")
			ctx, stop := context.WithTimeout(t.Context(), 45*time.Second)
			defer stop()
			output := readyOutput{make(chan string, 1)}
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", state,
					"--artifact-documents-file", tc.file}, output)
			}()
			select {
			case msg := <-output.ready:
				if tc.accept {
					// The loaded file must reach the engine: a start-up that
					// dropped it would list no report.
					endpoint := regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+`).FindString(msg)
					request, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/v1/report/list", nil)
					request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/artifact/aws4_request, SignedHeaders=host, Signature=0")
					response, err := http.DefaultClient.Do(request)
					if err != nil {
						t.Fatal(err)
					}
					body, _ := io.ReadAll(response.Body)
					response.Body.Close()
					if response.StatusCode != 200 || !strings.Contains(string(body), "Synthetic start-up report") {
						t.Fatalf("the documents file did not reach the service: %d %s", response.StatusCode, body)
					}
				}
				stop()
				if err := <-done; err != nil || !tc.accept {
					t.Fatalf("started with %s: accept=%v err=%v", name, tc.accept, err)
				}
			case err := <-done:
				if tc.accept || err == nil || !strings.Contains(err.Error(), "Artifact documents file") {
					t.Fatalf("start-up failed with the wrong error: %v", err)
				}
				if _, statErr := os.Stat(state); statErr == nil && !tc.late {
					t.Fatal("a refused start opened the state database")
				}
			case <-ctx.Done():
				t.Fatal("timed out")
			}
		})
	}
}
