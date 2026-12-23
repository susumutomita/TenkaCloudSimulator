package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// An operator names an AWS Emulator, a directory and an engine, and nothing
// that the simulator can prepare itself.
func TestStartNextToAnEmulator(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for the engine is a POSIX shell script")
	}
	root := t.TempDir()
	engine := filepath.Join(root, "engine")
	if err := os.WriteFile(engine, []byte(`#!/bin/sh
cd '`+root+`'
[ "$1" = build ] && echo "$3" >> built && exit
[ -e built ] && grep -q "$(echo "$5" | sed 's/.*aws-//; s/:.*//')" built && echo sha256:`+strings.Repeat("0", 64)+`
`), 0o700); err != nil {
		t.Fatal(err)
	}
	support := filepath.Join(root, "support")
	base := []string{"--listen=127.0.0.1:0", "--state=:memory:", "--token-file", filepath.Join(root, "operator")}
	emulator := []string{"--aws-emulator-dir", fakeEmulatorDir(t)}
	profile := []string{"--aws-sdk-dir", filepath.Join(root, "sdk")}
	engines := []string{"--build-engine", engine, "--aws-lambda-engine", engine}
	start := func(args ...[]string) (string, error) {
		var output bytes.Buffer
		err := run(canceled(t), slices.Concat(append([][]string{base}, args...)...), &output)
		return output.String(), err
	}
	for want, args := range map[string][][]string{
		"--aws-support-dir requires --aws-emulator-dir":                {{"--aws-support-dir", support}},
		"--build-engine and --aws-lambda-engine require --aws-sdk-dir": {emulator, engines, {"--aws-support-dir", support}},
		"--build-image, or --aws-support-dir to build an image":        {emulator, profile, engines[:2]},
		"a local image with node, or --aws-support-dir":                {emulator, profile, engines[2:]},
		"--entra-directory requires --aws-emulator-dir":                {engines[:2], {"--build-image", "tide", "--entra-directory", filepath.Join(root, "entra")}},
		"--aws-support-dir must be an absolute path":                   {emulator, {"--aws-support-dir", "support"}},
		"requires authenticated standalone loopback":                   {emulator, {"--unsafe-no-auth"}},
	} {
		if _, err := start(args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}
	for i, builds := range []int{3, 0} { // Two images for builds and one for functions.
		ctx, stop := context.WithTimeout(t.Context(), time.Minute)
		output := &startedOutput{stop: stop}
		err := run(ctx, slices.Concat(base, emulator, profile, engines, []string{"--aws-support-dir", support, "--entra-directory", filepath.Join(root, "entra")}), output)
		stop()
		if err != nil || strings.Count(output.String(), "Building the container image tenkacloud-simulator/aws-") != builds {
			t.Errorf("start %d: %v\n%s", i+1, err, output.String())
		}
		_, address, _ := strings.Cut(output.String(), "AWS simulation endpoint https://127.0.0.1:")
		address, _, _ = strings.Cut(address, "\n")
		if port, err := strconv.Atoi(address); err != nil || port < apartFrom || port >= apartTo {
			t.Errorf("start %d has the port %q, which a function can also get", i+1, address)
		}
	}
	// A start script can add owners of its own to the two routes of a companion.
	if err := os.Rename(engine, filepath.Join(root, "docker")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(filepath.ListSeparator)+os.Getenv("PATH"))
	for _, service := range []string{"codebuild", "ecr", "iam", "s3", "sts"} {
		ctx, stop := context.WithTimeout(t.Context(), time.Minute)
		output := &startedOutput{stop: stop}
		err := run(ctx, slices.Concat(base, emulator, profile, []string{"--aws-support-dir", support, "--build-privileged=false", "--aws-route=*=aws-emulator", "--aws-route=cloudformation.resources=tenka", "--aws-route=" + service + "=tenka"}), output)
		stop()
		if err != nil || !strings.Contains(output.String(), "completes the AWS Emulator") || strings.Contains(output.String(), "privileged") {
			t.Errorf("with %s: %v\n%s", service, err, output.String())
		}
	}
	// A state in a file has the default policy without the routes for browsers.
	if err := run(canceled(t), slices.Concat(base[:1], base[2:], emulator, profile, []string{"--state", filepath.Join(root, "state.db")}), io.Discard); err != nil {
		t.Errorf("a state in a file: %v", err)
	}
	for args, want := range map[string]bool{"": false, strings.Join(profile, " "): true} {
		output, err := start(strings.Fields("--print-aws-delegation " + args))
		if err != nil || strings.Contains(output, "cloudfront.viewers") != want || !strings.Contains(output, "iam.policy-conditions") {
			t.Errorf("default policy with %q: %v\n%s", args, err, output)
		}
	}
}

// startedOutput stops a simulator once it serves.
type startedOutput struct {
	bytes.Buffer
	stop func()
}

func (o *startedOutput) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte("AWS simulation endpoint")) {
		o.stop()
	}
	return o.Buffer.Write(data)
}

// WriteString hides the method of the buffer, which io.WriteString prefers.
func (o *startedOutput) WriteString(text string) (int, error) { return o.Write([]byte(text)) }

func canceled(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}
