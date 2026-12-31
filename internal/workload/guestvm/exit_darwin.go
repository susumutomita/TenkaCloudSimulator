package guestvm

import (
	"bytes"
	"context"
	"os"

	"golang.org/x/sys/unix"
)

// The fixed emulator and its supervisor run as the Simulator user.
func processWithUUID(ctx context.Context, uuid string) (bool, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Geteuid())
	if err != nil {
		return false, err
	}
	self := false
	for _, p := range procs {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		pid := int(p.Proc.P_pid)
		if pid == os.Getpid() {
			self = true
		}
		if p.Proc.P_stat == 5 {
			continue
		} // SZOMB
		args, err := unix.SysctlRaw("kern.procargs2", pid)
		if err == unix.ESRCH {
			continue
		}
		if err != nil || len(args) <= 4 {
			return false, errVisibility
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
