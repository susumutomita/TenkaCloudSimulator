//go:build unix

package aws

import "syscall"

// Opening a pipe that nobody writes to must not stop the startup.
const openWithoutWaiting = syscall.O_NONBLOCK
