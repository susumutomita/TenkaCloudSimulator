//go:build unix

package aws

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAnAuthorityFromAPipeIsRefusedAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := metadataAuthorities(func() []string { return []string{path} })()
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil {
			t.Error("accepted a pipe")
		}
	case <-time.After(10 * time.Second):
		// Let the blocked open return, so that the folder can be removed.
		if writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			writer.Close()
		}
		t.Fatal("a sign-in waits for a writer")
	}
}
