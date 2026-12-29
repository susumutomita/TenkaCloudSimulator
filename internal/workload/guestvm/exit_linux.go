package guestvm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// A completed acquisition has already exec'd our fixed, non-daemonizing
// Invocation. It never changes its -uuid, nor can a guest change host argv.
// Inspect only the original host's PID namespace. Never signal a PID obtained
// from a scan: it could have been reused even before the read returns.
func processWithUUID(ctx context.Context, uuid string) (bool, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs("/proc", &fs); err != nil || fs.Type != unix.PROC_SUPER_MAGIC {
		return false, errVisibility
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || bytes.Contains(mounts, []byte("hidepid=")) {
		return false, errVisibility
	}
	pids, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	self := false
	for _, entry := range pids {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		dir := "/proc/" + entry.Name()
		args, err := readArguments(dir)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			if _, gone := os.Stat(dir); errors.Is(gone, os.ErrNotExist) {
				continue
			}
		}
		if err != nil {
			return false, err
		}
		if pid == os.Getpid() {
			self = len(args) > 0
		}
		if bytes.Contains(args, []byte("\x00-uuid\x00"+uuid+"\x00")) {
			return true, nil
		}
	}
	if !self {
		return false, errVisibility
	}
	return false, ctx.Err()
}

func readArguments(dir string) ([]byte, error) {
	f, err := os.Open(dir + "/cmdline")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// Allow the full executable path plus the fixed arguments through -uuid.
	args, err := io.ReadAll(io.LimitReader(f, unix.PathMax+512))
	if err != nil || len(args) > 0 {
		return args, err
	}
	// Only zombies and kernel threads have no arguments. A live emulator
	// with unreadable arguments must never be mistaken for an exited one.
	stat, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return nil, err
	}
	fields := bytes.Fields(stat[bytes.LastIndexByte(stat, ')')+1:])
	if len(fields) < 7 {
		return nil, errVisibility
	}
	flags, err := strconv.ParseUint(string(fields[6]), 10, 64)
	const kernelThread = 0x00200000 // PF_KTHREAD
	if err != nil || (string(fields[0]) != "Z" && flags&kernelThread == 0) {
		return nil, errVisibility
	}
	return nil, nil
}
