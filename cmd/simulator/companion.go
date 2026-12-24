package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

// engineWait is short, because whoever starts the simulator waits for it.
const engineWait = 5 * time.Second

// companion is a start in which the operator leaves AWS to the emulator and
// asks Tenka to fill in what its stacks lack. The operator names only that, so
// the simulator chooses everything else. An option of the operator always wins.
type companion struct {
	emulatorDir, profileDir string
	buildable, runnable     bool // The routes let an engine run builds, and functions with an image.
	worker                  bool // The operator has a CodeBuild worker.
	privilege               bool // The operator has decided about privileged builds.
	support, entra          *string
	builds                  *aws.BuildOptions
	functions               *aws.FunctionOptions
	hosts                   *[]string
}

// choose sets the options. Each choice that has an effect outside of the two
// programs is told to the operator.
func (c companion) choose(ctx context.Context, output io.Writer) {
	fmt.Fprintln(output, "Tenka completes the AWS Emulator with its default policy, because cloudformation.resources=tenka accompanies *=aws-emulator.")
	if *c.support == "" {
		*c.support = filepath.Clean(c.emulatorDir) + ".tenkacloud"
		fmt.Fprintf(output, "Layers and settings are kept in %s.\n", *c.support)
	}
	if len(*c.hosts) == 0 {
		*c.hosts = []string{"*=direct"}
		fmt.Fprintln(output, "Lambda functions, and a browser with the published rules, reach public hosts over HTTPS, except those of AWS and of a local Entra.")
	}
	if c.builds.Engine != "" || c.functions.Engine != "" || c.worker || !c.buildable && !c.runnable {
		return
	}
	engine, err := findEngine(ctx, output)
	if err != nil {
		fmt.Fprintf(output, "Without a container engine, no CodeBuild build and no function with a container image can run: %v\n", err)
		return
	}
	c.giveMemory(ctx, engine, output)
	if c.buildable {
		c.builds.Engine, c.builds.Later = engine, true
		if c.builds.Network == "" {
			c.builds.Network = "bridge"
		}
		c.builds.Privileged = c.builds.Privileged || !c.privilege
		fmt.Fprintf(output, "CodeBuild builds run in containers of %s, in its network %s.\n", engine, c.builds.Network)
		if c.builds.Privileged {
			fmt.Fprintln(output, "A project in privileged mode gets a privileged container, which controls this engine.")
		}
	}
	if c.runnable {
		c.functions.Engine, c.functions.Later = engine, true
		if c.functions.Network == "" {
			c.functions.Network = "bridge"
		}
		fmt.Fprintf(output, "Lambda functions with a container image run in containers of %s, in its network %s.\n", engine, c.functions.Network)
	}
	fmt.Fprintln(output, "Tenka does not limit what a container reaches through its network: that can be your local network and AWS.")
}

// findEngine returns a Docker-compatible command that answers. A program that
// starts the simulator can give it another home directory. The engine's own
// settings, which name its address, are still those of the account.
func findEngine(ctx context.Context, output io.Writer) (string, error) {
	engine, err := exec.LookPath("docker")
	if err == nil {
		engine, err = filepath.Abs(engine)
	}
	if err != nil {
		return "", err
	}
	if account, err := user.Current(); err == nil && os.Getenv("DOCKER_HOST") == "" && os.Getenv("DOCKER_CONFIG") == "" && account.HomeDir != os.Getenv("HOME") {
		settings := filepath.Join(account.HomeDir, ".docker")
		if info, err := os.Stat(settings); err == nil && info.IsDir() && os.Setenv("DOCKER_CONFIG", settings) == nil {
			fmt.Fprintf(output, "The container engine uses the settings in %s, because HOME is another directory.\n", settings)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, engineWait)
	defer cancel()
	if message, err := exec.CommandContext(ctx, engine, "version", "--format", "{{.Server.Version}}").CombinedOutput(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", engine, errors.Join(ctx.Err(), err), strings.TrimSpace(string(message)))
	}
	return engine, nil
}

// neighbourhood returns the private directory that holds the SDK profile, in
// which the operator also starts a local Entra. Others can write to a directory
// that is not private.
func (c companion) neighbourhood() (string, bool) {
	parent := filepath.Dir(filepath.Clean(c.profileDir))
	info, err := os.Lstat(parent)
	return parent, *c.entra == "" && filepath.IsAbs(parent) && err == nil && info.IsDir() && info.Mode().Perm()&0o077 == 0
}
