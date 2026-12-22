package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func TestFunctionContainerFlags(t *testing.T) {
	root := t.TempDir()
	private := filepath.Join(root, "19400")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(private, "emulator_credentials"), []byte("[default]\naws_access_key_id = TESTONLY\naws_secret_access_key = synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for want, args := range map[string][]string{
		"--aws-lambda-agent-image and --aws-lambda-network require --aws-lambda-engine": {"--aws-lambda-agent-image=weather:1"},
		"--aws-lambda-engine requires a policy":                                         {"--aws-lambda-engine=/usr/bin/true", "--aws-lambda-agent-image=weather:1"},
	} {
		ctx, stop := context.WithCancel(t.Context())
		stop()
		err := run(ctx, append([]string{"--listen=127.0.0.1:0", "--token-file", filepath.Join(root, "operator")}, args...), &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}
	if err := attachContainers(nil, nil, "", "/no/such/profile"); err != nil {
		t.Errorf("a simulator without containers: %v", err)
	}
	if err := attachContainers(nil, &aws.FunctionContainers{}, "127.0.0.1:1", root); err == nil || !strings.Contains(err.Error(), "CA of the SDK profile") {
		t.Errorf("a profile without a CA: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "ca.pem"), []byte("none"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, both := range []struct {
		builds    *aws.ContainerBuilds
		functions *aws.FunctionContainers
	}{{&aws.ContainerBuilds{}, nil}, {nil, &aws.FunctionContainers{}}} {
		if err := attachContainers(both.builds, both.functions, "127.0.0.1:1", root); err == nil {
			t.Error("a CA that is none was accepted")
		}
	}
}
