package main

import (
	"context"
	"os"
	"path/filepath"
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
	good := write("good.json", `{"offerings":[]}`)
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
			case <-output.ready:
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
