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
	tmp := ".login-code-" + localSSOEntropy()
	if err := f.write(tmp, []byte(code+"\n")); err != nil {
		return err
	}
	_, published := f.written[signInCodeFile]
	_, statErr := f.root.Lstat(signInCodeFile)
	if published && !f.owns(signInCodeFile) || !published && !errors.Is(statErr, os.ErrNotExist) {
		_ = f.drop(tmp)
		return errors.New("local sign-in code file ownership changed")
	}
	next, err := f.root.Lstat(tmp)
	if err != nil || next.Mode().Perm()&0077 != 0 || !f.owns(tmp) || f.root.Rename(tmp, signInCodeFile) != nil {
		_ = f.drop(tmp)
		return errors.New("could not publish a fresh local sign-in code")
	}
	f.written[signInCodeFile] = f.written[tmp]
	delete(f.written, tmp)
	return nil
}
