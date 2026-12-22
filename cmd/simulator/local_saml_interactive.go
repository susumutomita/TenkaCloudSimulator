package main

import (
	"errors"
	"os"
)

const signInCodeFile = "login-code"

func localSAMLCodePublisher(workspace *os.Root) func(string) error {
	return newRunFiles(workspace).publishCode
}

// publishCode replaces only this run's file in a fresh private os.Root. It
// never follows a link or shows a partial one-time code to the browser owner.
func (f *runFiles) publishCode(code string) error {
	last := f.owned[signInCodeFile]
	current, statErr := f.root.Lstat(signInCodeFile)
	if last == nil && !errors.Is(statErr, os.ErrNotExist) ||
		last != nil && (statErr != nil || !unchangedFile(last, current)) {
		return errors.New("local sign-in code file ownership changed")
	}
	tmp := ".login-code-" + localSSOEntropy()
	if err := localSAMLSetupWrite(f.root, tmp, []byte(code+"\n")); err != nil {
		return err
	}
	next, err := f.root.Lstat(tmp)
	if err != nil || !next.Mode().IsRegular() || next.Mode().Perm()&0077 != 0 || f.root.Rename(tmp, signInCodeFile) != nil {
		_ = f.root.Remove(tmp)
		return errors.New("could not publish a fresh local sign-in code")
	}
	f.owned[signInCodeFile] = next
	return nil
}
