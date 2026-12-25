//go:build !unix

package main

// Windows has no umask: files take the access list of their directory.
func keepFilesPrivate() {}
