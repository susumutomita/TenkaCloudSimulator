package main

import (
	"errors"
	"os"
)

// The workspace is a fresh private os.Root. Replace only this run's file,
// never follow a link or publish a partial one-time code to the browser owner.
func localSAMLCodePublisher(workspace *os.Root) func(string) error {
	var last os.FileInfo
	return func(code string) error {
		const name = "login-code"
		current, statErr := workspace.Lstat(name)
		if last == nil && !errors.Is(statErr, os.ErrNotExist) ||
			last != nil && (statErr != nil || !os.SameFile(current, last)) {
			return errors.New("local sign-in code file ownership changed")
		}
		tmp := ".login-code-" + localSSOEntropy()
		if err := localSAMLSetupWrite(workspace, tmp, []byte(code+"\n")); err != nil {
			return err
		}
		next, err := workspace.Lstat(tmp)
		if err != nil || !next.Mode().IsRegular() || next.Mode().Perm()&0077 != 0 || workspace.Rename(tmp, name) != nil {
			_ = workspace.Remove(tmp)
			return errors.New("could not publish a fresh local sign-in code")
		}
		last = next
		return nil
	}
}
