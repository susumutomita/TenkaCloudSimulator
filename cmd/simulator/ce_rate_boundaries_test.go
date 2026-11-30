package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCostExplorerRateFlagBoundaries(t *testing.T) {
	for _, tc := range []struct {
		rate    string
		accept  bool
		enabled bool
	}{
		{"-1", false, false},
		{"0", true, false},
		{"1", true, true},
		{"1000000", true, true},
		{"1000001", false, false},
	} {
		t.Run(tc.rate, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state.db")
			ctx, stop := context.WithTimeout(t.Context(), 45*time.Second)
			defer stop()
			output := readyOutput{make(chan string, 1)}
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, []string{"--unsafe-no-auth", "--listen", "127.0.0.1:0", "--state", state,
					"--ce-s3-microusd-per-byte-day", tc.rate}, output)
			}()
			select {
			case msg := <-output.ready:
				stop()
				if err := <-done; err != nil || !tc.accept || !strings.Contains(msg, "AWS simulation endpoint http://127.0.0.1:") {
					t.Fatalf("unexpected ready message %q, shutdown error %v", msg, err)
				}
			case err := <-done:
				if tc.accept || err == nil || !strings.Contains(err.Error(), "local Cost Explorer rate") {
					t.Fatalf("startup failed before readiness: %v", err)
				}
				return
			case <-ctx.Done():
				t.Fatal("timed out waiting for rate validation")
			}
			db, err := sql.Open("sqlite3", state)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var enabled bool
			err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_ce_observations')").Scan(&enabled)
			if err != nil || enabled != tc.enabled {
				t.Fatalf("persisted observation store initialized = %v, %v, want %v", enabled, err, tc.enabled)
			}
		})
	}
}
