package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The emulator gets the memory that functions need, and the operator learns it.
func TestTheEmulatorGetsEnoughMemory(t *testing.T) {
	const gib = 1 << 30
	for name, tc := range map[string]struct {
		container          string
		limit, swap, total int64
		refuse             bool
		update, tell       string
	}{
		"raised":               {"c0ffee", 2 * gib, 4 * gib, 16 * gib, false, "update --memory 4294967296 --memory-swap 6442450944 c0ffee", "It now has 4096 MiB"},
		"without a swap limit": {"c0ffee", 2 * gib, -1, 16 * gib, false, "update --memory 4294967296 --memory-swap -1 c0ffee", "It now has 4096 MiB"},
		"half of a small one":  {"c0ffee", 2 * gib, 2 * gib, 6 * gib, false, "update --memory 3221225472 --memory-swap 3221225472 c0ffee", "It now has 3072 MiB"},
		"nothing to give":      {"c0ffee", 2 * gib, 4 * gib, 4 * gib, false, "", "has only 2048 MiB of memory, and the container engine has no more"},
		"refused":              {"c0ffee", 2 * gib, 4 * gib, 16 * gib, true, "update --memory 4294967296 --memory-swap 6442450944 c0ffee", "update --memory 4294967296 --memory-swap 6442450944 c0ffee\n"},
		"enough":               {"c0ffee", 6 * gib, 6 * gib, 16 * gib, false, "", ""},
		"no limit":             {"c0ffee", 0, 0, 16 * gib, false, "", ""},
		"no container":         {"", 2 * gib, 4 * gib, 16 * gib, false, "", ""},
		"two containers":       {`c0ffee\ndecaf`, 2 * gib, 4 * gib, 16 * gib, false, "", ""},
		"another host port":    {"decaf", 2 * gib, 4 * gib, 16 * gib, false, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			engine, updated := filepath.Join(directory, "docker"), filepath.Join(directory, "updated")
			script := fmt.Sprintf(`#!/bin/sh
case "$1" in
ps) [ "$*" = "ps --quiet --no-trunc --filter publish=9328" ] && printf '%[1]s' ;;
inspect) case "$4" in c0ffee) echo '%[2]d %[3]d 443 9328' ;; *) echo '%[2]d %[3]d 32768' ;; esac ;;
info) echo %[4]d ;;
update) echo "$*" >'%[5]s'; %[6]s ;;
esac
`, tc.container, tc.limit, tc.swap, tc.total, updated, map[bool]string{true: "exit 1", false: "exit 0"}[tc.refuse])
			if err := os.WriteFile(engine, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			var output strings.Builder
			companion{emulatorDir: "/tide/9328/"}.giveMemory(t.Context(), engine, &output)
			if update, _ := os.ReadFile(updated); strings.TrimSpace(string(update)) != tc.update {
				t.Errorf("%q, not %q", update, tc.update)
			}
			if text := output.String(); !strings.Contains(text, tc.tell) || (tc.tell == "") != (text == "") {
				t.Errorf("%q, not %q", text, tc.tell)
			}
		})
	}
}
