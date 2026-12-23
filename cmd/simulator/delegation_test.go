package main

import (
	"bytes"
	"context"
	"errors"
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
	functions := delegated + `forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::Lambda::Function");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::Lambda::Function");`
	const layer = "arn:aws:lambda:us-east-1:123456789012:layer:Example:1="
	emulator := []string{"--aws-emulator-dir", fakeEmulatorDir(t), "--aws-sdk-dir", filepath.Join(t.TempDir(), "sdk")}
	viewers := delegated + `permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"cloudfront.viewers");`
	for name, tc := range map[string]struct {
		args    []string
		message string
	}{
		"print the routes":     {[]string{"--print-aws-delegation", "--aws-route", "s3=tenka"}, "cannot be combined"},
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
		"layer without policy": {[]string{"--aws-lambda-layer", layer + "none.zip"}, "requires a policy that lets tenka provision AWS::Lambda::Function"},
		"missing layer file":   {append(slices.Clone(emulator), "--aws-delegation-policy", writePolicy(t, functions), "--aws-lambda-layer", layer+filepath.Join(t.TempDir(), "none.zip")), "layer archive: open"},
		"layer is a directory": {append(slices.Clone(emulator), "--aws-delegation-policy", writePolicy(t, functions), "--aws-lambda-layer", layer+t.TempDir()), "must be a regular file"},
		"host without policy":  {[]string{"--aws-lambda-host", "api.example.com=direct"}, "requires a policy that lets tenka provision AWS::Lambda::Function"},
		"host without CA":      {append(slices.Clone(emulator), "--aws-delegation-policy", writePolicy(t, functions), "--aws-lambda-host", "api.example.com=direct", "--aws-lambda-host", "id.example.com=https://127.0.0.1:8443"), "id.example.com requires --aws-lambda-host-ca"},
		"missing host CA":      {append(slices.Clone(emulator), "--aws-delegation-policy", writePolicy(t, functions), "--aws-lambda-host", "api.example.com=direct", "--aws-lambda-host-ca", filepath.Join(t.TempDir(), "none.pem")), "must name a PEM file"},
	} {
		if err := run(ctx, append(slices.Clone(state), tc.args...), io.Discard); err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: error %v, want %q", name, err, tc.message)
		}
	}
	if err := run(ctx, append(append(slices.Clone(state), emulator...), "--aws-delegation-policy", writePolicy(t, functions)), io.Discard); err != nil {
		t.Errorf("a policy that lets tenka provision functions was refused: %v", err)
	}
	if err := run(ctx, append(append(slices.Clone(state), emulator...), "--aws-delegation-policy", writePolicy(t, functions), "--aws-lambda-host", "api.example.com=direct"), io.Discard); err != nil {
		t.Errorf("a host for functions was refused: %v", err)
	}
	// The printed list is where an operator checks the spelling of these names.
	printed := append(slices.Clone(state), "--print-aws-delegation", "--aws-delegation-policy", writePolicy(t, delegated+
		`forbid (principal == Emulator::"tenka", action == Action::"provision", resource in Service::"AWS::New") when { resource == ResourceType::"AWS::New::Kind" };`))
	var table bytes.Buffer
	if err := run(ctx, printed, &table); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(table.String(), "tenka\n") || strings.Contains(table.String(), "endpoint") {
		t.Errorf("unexpected table\n%s", table.String())
	}
	rows := map[string]int{}
	for _, line := range strings.Split(table.String(), "\n") {
		rows[strings.Join(strings.Fields(line), " ")]++
	}
	for _, want := range []string{"provision AWS::New::* aws", "provision AWS::New::Kind aws", "provision AWS::StepFunctions::* aws", "provision * aws", "serve ssm aws"} {
		if rows[want] != 1 {
			t.Errorf("%d rows %q in\n%s", rows[want], want, table.String())
		}
	}
	reader, writer := io.Pipe()
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, printed, writer); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("a failed write returned %v", err)
	}
}
