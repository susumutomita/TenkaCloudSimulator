package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

type companionChoice struct {
	support, entra string
	builds         aws.BuildOptions
	functions      aws.FunctionOptions
	hosts          []string
}

func (c *companionChoice) make(t *testing.T, worker bool, change ...func(*companion)) string {
	t.Helper()
	var output strings.Builder
	start := companion{emulatorDir: "/tide/9328/", buildable: true, runnable: true, worker: worker,
		support: &c.support, entra: &c.entra, builds: &c.builds, functions: &c.functions, hosts: &c.hosts}
	for _, apply := range change {
		apply(&start)
	}
	start.choose(t.Context(), &output)
	return output.String()
}

func TestTheSimulatorChoosesWhatTheOperatorLeavesOpen(t *testing.T) {
	directory := t.TempDir()
	engine := filepath.Join(directory, "docker")
	write := func(script string) {
		t.Helper()
		if err := os.WriteFile(engine, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", directory)

	var without companionChoice
	if text := without.make(t, false); without.builds.Engine != "" || without.functions.Engine != "" || !strings.Contains(text, "Without a container engine") {
		t.Errorf("without an engine: %+v, %s", without, text)
	}
	write("echo the daemon is away >&2; exit 1")
	var away companionChoice
	if text := away.make(t, false); away.builds.Engine != "" || !strings.Contains(text, "the daemon is away") {
		t.Errorf("with an engine that is away: %+v, %s", away, text)
	}

	write("echo 29.0.0")
	var open companionChoice
	text := open.make(t, false)
	if open.support != "/tide/9328.tenkacloud" || !slices.Equal(open.hosts, []string{"*=direct"}) {
		t.Errorf("directory and hosts: %+v", open)
	}
	if b := open.builds; b.Engine != engine || b.Network != "bridge" || !b.Privileged || !b.Later {
		t.Errorf("builds: %+v", b)
	}
	if f := open.functions; f.Engine != engine || f.Network != "bridge" || !f.Later {
		t.Errorf("functions: %+v", f)
	}
	for _, effect := range []string{"/tide/9328.tenkacloud", "public hosts", "privileged container", "in its network bridge", "your local network"} {
		if !strings.Contains(text, effect) {
			t.Errorf("the operator does not learn of %q: %s", effect, text)
		}
	}

	own := companionChoice{support: "/tide/own", hosts: []string{"api.example.com=direct"}, functions: aws.FunctionOptions{Engine: "/tide/podman"}}
	if own.make(t, false); own.support != "/tide/own" || own.hosts[0] != "api.example.com=direct" || own.functions.Engine != "/tide/podman" || own.builds.Engine != "" {
		t.Errorf("the operator's choice changed: %+v", own)
	}
	var plain companionChoice
	if text := plain.make(t, false, func(c *companion) { c.privilege, c.runnable = true, false }); plain.builds.Engine != engine || plain.builds.Privileged || plain.functions.Engine != "" || strings.Contains(text, "privileged") {
		t.Errorf("without privileged builds and images: %+v, %s", plain, text)
	}
	var worker companionChoice
	if worker.make(t, true); worker.builds.Engine != "" {
		t.Errorf("builds have a worker already: %+v", worker.builds)
	}
}

func TestOnlyAPrivateDirectoryIsANeighbourhood(t *testing.T) {
	parent := t.TempDir()
	entra := ""
	c := companion{profileDir: filepath.Join(parent, "sdk"), entra: &entra}
	for mode, private := range map[os.FileMode]bool{0o700: true, 0o750: false, 0o707: false} {
		if err := os.Chmod(parent, mode); err != nil {
			t.Fatal(err)
		}
		if found, ok := c.neighbourhood(); ok != private || found != parent {
			t.Errorf("%o: %s %v", mode, found, ok)
		}
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	entra = "/tide/entra"
	if _, ok := c.neighbourhood(); ok {
		t.Error("the operator's directory is not the only one")
	}
}
