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

// A bad operator offerings file stops the start before any state is opened;
// a good one lets the simulator start.
func TestSavingsPlansOfferingsFileIsValidatedAtStartUp(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := write("good.json", `{"offerings":[{"offeringId":"11111111-1111-4111-8111-111111111111","productTypes":["SageMaker"],"planType":"SageMaker","description":"Synthetic","paymentOption":"No Upfront","durationSeconds":31536000,"currency":"USD","serviceCode":"SageMaker","usageType":"u","operation":"","properties":[],"rates":[]}]}`)
	for name, tc := range map[string]struct {
		file   string
		accept bool
	}{
		"valid":          {good, true},
		"missing":        {filepath.Join(dir, "none.json"), false},
		"unknown member": {write("unknown.json", `{"offerings":[],"price":1}`), false},
		"bad offering":   {write("bad.json", `{"offerings":[{"offeringId":"x"}]}`), false},
		"trailing data":  {write("trailing.json", `{"offerings":[]}{}`), false},
	} {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state.db")
			ctx, stop := context.WithTimeout(t.Context(), 45*time.Second)
			defer stop()
			output := readyOutput{make(chan string, 1)}
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", state,
					"--savingsplans-offerings-file", tc.file}, output)
			}()
			select {
			case msg := <-output.ready:
				if tc.accept {
					// The loaded file must reach the engine: a start-up that
					// dropped it would list no offering.
					endpoint := regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+`).FindString(msg)
					request, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/DescribeSavingsPlansOfferings", strings.NewReader("{}"))
					request.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/savingsplans/aws4_request, SignedHeaders=host, Signature=0")
					response, err := http.DefaultClient.Do(request)
					if err != nil {
						t.Fatal(err)
					}
					body, _ := io.ReadAll(response.Body)
					response.Body.Close()
					if response.StatusCode != 200 || !strings.Contains(string(body), "11111111-1111-4111-8111-111111111111") {
						t.Fatalf("the offerings file did not reach the service: %d %s", response.StatusCode, body)
					}
				}
				stop()
				if err := <-done; err != nil || !tc.accept {
					t.Fatalf("started with %s: accept=%v err=%v", name, tc.accept, err)
				}
			case err := <-done:
				if tc.accept || err == nil || !strings.Contains(err.Error(), "Savings Plans offerings file") {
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
