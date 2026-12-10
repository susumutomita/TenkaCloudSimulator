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

// A bad operator Control Catalog file stops the start before any state is
// opened; a good one reaches the Control Catalog service.
func TestControlCatalogFileIsValidatedAtStartUp(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	const arn = "arn:aws:controlcatalog:::control/synthetic1"
	good := write("good.json", `{"controls":[{"Arn":"`+arn+`","Name":"Synthetic","Description":"Synthetic","Behavior":"DETECTIVE","RegionConfiguration":{"Scope":"GLOBAL"}}]}`)
	for name, tc := range map[string]struct {
		file   string
		accept bool
	}{
		"valid":          {good, true},
		"missing":        {filepath.Join(dir, "none.json"), false},
		"unknown member": {write("unknown.json", `{"controls":[],"version":1}`), false},
		"bad control":    {write("bad.json", `{"controls":[{"Arn":"x"}]}`), false},
		"trailing data":  {write("trailing.json", `{"controls":[]}{}`), false},
	} {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state.db")
			ctx, stop := context.WithTimeout(t.Context(), 45*time.Second)
			defer stop()
			output := readyOutput{make(chan string, 1)}
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", state,
					"--controlcatalog-controls-file", tc.file}, output)
			}()
			select {
			case msg := <-output.ready:
				if tc.accept {
					endpoint := regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+`).FindString(msg)
					request, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/list-controls", strings.NewReader("{}"))
					request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/controlcatalog/aws4_request, SignedHeaders=host, Signature=0")
					response, err := http.DefaultClient.Do(request)
					if err != nil {
						t.Fatal(err)
					}
					body, _ := io.ReadAll(response.Body)
					response.Body.Close()
					if response.StatusCode != 200 || !strings.Contains(string(body), arn) {
						t.Fatalf("the controls file did not reach the service: %d %s", response.StatusCode, body)
					}
				}
				stop()
				if err := <-done; err != nil || !tc.accept {
					t.Fatalf("started with %s: accept=%v err=%v", name, tc.accept, err)
				}
			case err := <-done:
				if tc.accept || err == nil || !strings.Contains(err.Error(), "Control Catalog file") {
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
