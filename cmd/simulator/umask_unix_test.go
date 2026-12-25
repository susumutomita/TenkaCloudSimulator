//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestStateJournalIsPrivate(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o022))
	keepFilesPrivate()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tx, err := store.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO buckets VALUES('b','r','now')"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path + "-journal"); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("journal: %v, %v", info, err)
	}
}
