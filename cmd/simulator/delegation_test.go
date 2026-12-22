package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writePolicy(t *testing.T, document string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegation.cedar")
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDelegationPolicyStartup(t *testing.T) {
	// A policy that is accepted by mistake must stop at once, not listen.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	state := []string{"--listen=127.0.0.1:0", "--state=:memory:", "--token-file", filepath.Join(t.TempDir(), "operator")}
	const native = `permit (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision"], resource);`
	delegated := strings.ReplaceAll(native, "tenka", "aws")
	viewers := delegated + `permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"cloudfront.viewers");`
	for name, tc := range map[string]struct {
		args    []string
		message string
	}{
		"print without policy": {[]string{"--print-aws-delegation"}, "requires --aws-delegation-policy"},
		"both forms":           {[]string{"--aws-delegation-policy", writePolicy(t, native), "--aws-route", "s3=tenka"}, "cannot be combined"},
		"empty name":           {[]string{"--aws-delegation-policy=", "--aws-route", "s3=tenka"}, "expected one policy file"},
		"emptied name":         {[]string{"--aws-delegation-policy", writePolicy(t, native), "--aws-delegation-policy="}, "expected one policy file"},
		"two files":            {[]string{"--aws-delegation-policy", writePolicy(t, native), "--aws-delegation-policy", writePolicy(t, native)}, "expected one policy file"},
		"print cannot start":   {[]string{"--aws-delegation-policy", writePolicy(t, strings.Replace(viewers, "cloudfront.viewers", "browser.endpoints", 1)), "--print-aws-delegation"}, "browser endpoints require delegated viewers"},
		"missing file":         {[]string{"--aws-delegation-policy", filepath.Join(t.TempDir(), "none")}, "delegation policy"},
		"undecided":            {[]string{"--aws-delegation-policy", writePolicy(t, `permit (principal == Emulator::"aws", action, resource == Service::"s3");`)}, "no emulator may serve"},
		"without emulator":     {[]string{"--aws-delegation-policy", writePolicy(t, delegated)}, "--aws-emulator-dir"},
		"without auth":         {[]string{"--aws-delegation-policy", writePolicy(t, native), "--unsafe-no-auth"}, "requires authenticated standalone loopback"},
		"viewers without SDK":  {[]string{"--aws-delegation-policy", writePolicy(t, viewers)}, "require an ephemeral simulator with --aws-sdk-dir"},
	} {
		if err := run(ctx, append(slices.Clone(state), tc.args...), io.Discard); err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: error %v, want %q", name, err, tc.message)
		}
	}
	var table bytes.Buffer
	if err := run(ctx, append(slices.Clone(state), "--aws-delegation-policy", writePolicy(t, delegated), "--print-aws-delegation"), &table); err != nil {
		t.Fatal(err)
	}
	if strings.Count(table.String(), "aws\n") == 0 || strings.Contains(table.String(), "tenka\n") || strings.Contains(table.String(), "endpoint") {
		t.Fatalf("unexpected table\n%s", table.String())
	}
}
