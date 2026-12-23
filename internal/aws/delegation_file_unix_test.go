//go:build unix

package aws

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Somebody replaces a file with a pipe between two looks at its path. An open
// that waits for a writer would never return.
func TestAPipeInPlaceOfAnInputKeepsNobodyWaiting(t *testing.T) {
	archive, err := os.ReadFile(zipFile(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "4566")
	files := map[string][]byte{"layer.zip": archive, "ca.pem": []byte("no certificate"), "emulator_credentials": []byte("[default]\n")}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := errors.Join(os.WriteFile(filepath.Join(dir, name), data, 0o600), os.WriteFile(filepath.Join(dir, name+".file"), data, 0o600), syscall.Mkfifo(filepath.Join(dir, name+".pipe"), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	for name, read := range map[string]func() error{
		"layer.zip": func() error { _, err := readLayerArchive(filepath.Join(dir, "layer.zip")); return err },
		"ca.pem":    func() error { _, err := openLocalEmulator(dir); return err },
	} {
		path := filepath.Join(dir, name)
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := errors.Join(os.Link(path+[]string{".pipe", ".file"}[i%2], path+".next"), os.Rename(path+".next", path)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
		done := make(chan struct{})
		var pipes, others int
		go func() {
			defer close(done)
			for end := time.Now().Add(time.Second); time.Now().Before(end); {
				// A file is accepted, or refused for what it holds.
				if err := read(); err == nil || strings.Contains(err.Error(), "invalid local AWS Emulator CA") {
					others++
				} else {
					pipes++
				}
			}
		}()
		select {
		case <-done:
			if pipes == 0 || others == 0 {
				t.Errorf("%s: met %d pipes and %d files", name, pipes, others)
			}
		case <-time.After(30 * time.Second):
			t.Errorf("%s: the reader waits for a writer", name)
		}
		close(stop)
		soon(t, "the end of the exchanges", stopped)
		for waiting := true; waiting; {
			// Let a blocked open return, so that the folder can be removed.
			if writer, err := os.OpenFile(path+".pipe", os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				writer.Close()
			}
			select {
			case <-done:
				waiting = false
			case <-time.After(time.Millisecond):
			}
		}
	}
}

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
