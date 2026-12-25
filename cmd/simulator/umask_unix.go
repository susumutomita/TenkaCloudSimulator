//go:build unix

package main

import "syscall"

// keepFilesPrivate makes every file of this process readable by its owner only.
// SQLite creates its journal, which holds earlier pages of the state, with the
// umask alone; the state file itself has mode 0600.
func keepFilesPrivate() { syscall.Umask(0o077) }
