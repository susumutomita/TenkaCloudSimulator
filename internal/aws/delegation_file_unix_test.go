//go:build unix

package aws

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDelegationPolicyFromAPipeIsRefusedAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipe.cedar")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := LoadDelegation(path)
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil || !strings.HasSuffix(err.Error(), ": not a regular file") {
			t.Errorf("error %v", err)
		}
	case <-time.After(10 * time.Second):
		// Let the blocked open return, so that the folder can be removed.
		if writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			writer.Close()
		}
		t.Fatal("the startup waits for a writer")
	}
}
