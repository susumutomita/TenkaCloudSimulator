package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// openedBrowser runs the command of an operator with a program that writes down
// how it was called. It returns the arguments and the output.
func openedBrowser(t *testing.T, sdk string, status string, args ...string) (called []string, output string, err error) {
	t.Helper()
	dir := t.TempDir()
	program, record, temporary := filepath.Join(dir, "a browser"), filepath.Join(dir, "called"), filepath.Join(dir, "tmp")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" >'" + record + "'\nls -d \"" + temporary + "\"/* >>'" + record + "'\necho noise\nexit " + status + "\n"
	if err := os.Mkdir(temporary, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(filepath.Join(sdk, openBrowserFile), args...)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "CHROME_PATH=" + program, "TMPDIR=" + temporary}
	data, err := command.CombinedOutput()
	if left, readErr := os.ReadDir(temporary); readErr != nil || len(left) != 0 {
		t.Errorf("the profile stays: %v, %v", left, readErr)
	}
	text, _ := os.ReadFile(record)
	return strings.Split(strings.TrimSpace(string(text)), "\n"), string(data), err
}

func TestTheOperatorOpensABrowserWithOneCommand(t *testing.T) {
	sdk := filepath.Join(t.TempDir(), "the operator's sdk")
	if err := os.Mkdir(sdk, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(files map[string]string) {
		t.Helper()
		for name, text := range files {
			if err := writeBrowserFile(sdk, name, []byte(text)); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(map[string]string{openBrowserFile: string(openBrowser)})
	refused := func(why string) {
		t.Helper()
		if called, output, err := openedBrowser(t, sdk, "0"); err == nil || called[0] != "" || !strings.Contains(output, why) {
			t.Errorf("%v, called %q: %s", err, called, output)
		}
	}
	refused("no resources for a browser yet")
	write(map[string]string{"browser-rules": "MAP *.example.invalid:443 127.0.0.1:1, MAP * ~NOTFOUND", "browser-pins": "one,two", "browser-pages": "\n"})
	refused("no page is published yet")
	write(map[string]string{"browser-pages": "https://127.0.0.1:43110/\nhttps://127.0.0.1:43210/\n"})
	for name, tc := range map[string]struct{ args, want []string }{
		"every page":    {nil, []string{"https://127.0.0.1:43110/", "https://127.0.0.1:43210/"}},
		"an own choice": {[]string{"--incognito", "https://127.0.0.1:1/a b"}, []string{"--incognito", "https://127.0.0.1:1/a b"}},
	} {
		called, output, err := openedBrowser(t, sdk, "0", tc.args...)
		if err != nil || strings.Contains(output, "noise") {
			t.Fatalf("%s: %v, %s", name, err, output)
		}
		last := len(called) - 1
		profile := called[last]
		want := append([]string{"--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check", "--disable-background-networking", "--disable-sync", "--no-proxy-server",
			"--host-resolver-rules=MAP *.example.invalid:443 127.0.0.1:1, MAP * ~NOTFOUND", "--ignore-certificate-errors-spki-list=one,two"}, tc.want...)
		if strings.Join(called[:last], "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: %q, not %q", name, called[:last], want)
		}
	}
	if _, output, err := openedBrowser(t, sdk, "7"); err == nil || !strings.Contains(output, "ended with status 7") {
		t.Errorf("%v, %s", err, output)
	}
}
