package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// enoughMemory is what the emulator needs for the functions of several
// applications. At its limit it stops to answer, without a message.
const enoughMemory = 4 << 30

// giveMemory raises the memory limit of the container in which the AWS Emulator
// runs, if somebody gave it less. The engine keeps at least half of its memory
// for builds and functions. Without such a container nothing happens.
func (c companion) giveMemory(ctx context.Context, engine string, output io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, engineWait)
	defer cancel()
	ask := func(args ...string) (string, error) {
		answer, err := exec.CommandContext(ctx, engine, args...).Output()
		return strings.TrimSpace(string(answer)), err
	}
	// The directory of an emulator has the name of its port.
	port := filepath.Base(filepath.Clean(c.emulatorDir))
	container, err := ask("ps", "--quiet", "--no-trunc", "--filter", "publish="+port)
	if err != nil || container == "" || strings.ContainsAny(container, "\n ") {
		return
	}
	var limit, swap, total int64
	settings, err := ask("inspect", "--format", "{{.HostConfig.Memory}} {{.HostConfig.MemorySwap}}{{range .NetworkSettings.Ports}}{{range .}} {{.HostPort}}{{end}}{{end}}", container)
	if _, scanErr := fmt.Sscan(settings, &limit, &swap); err != nil || scanErr != nil || limit <= 0 {
		return
	}
	// The filter of an engine can mean the port inside the container.
	if !slices.Contains(strings.Fields(settings)[2:], port) {
		return
	}
	memory, err := ask("info", "--format", "{{.MemTotal}}")
	if _, scanErr := fmt.Sscan(memory, &total); err != nil || scanErr != nil {
		return
	}
	next := min(enoughMemory, total/2)
	if next <= limit {
		if limit < enoughMemory {
			fmt.Fprintf(output, "The AWS Emulator has only %d MiB of memory, and the container engine has no more to give. It can stop to answer when many functions run.\n", limit>>20)
		}
		return
	}
	if swap >= limit { // Memory and swap have one limit.
		swap += next - limit
	}
	if _, err := ask("update", "--memory", fmt.Sprint(next), "--memory-swap", fmt.Sprint(swap), container); err != nil {
		fmt.Fprintf(output, "The AWS Emulator has only %d MiB of memory. At this limit it stops to answer. To raise it: %s update --memory %d --memory-swap %d %.12s\n", limit>>20, engine, next, swap, container)
		return
	}
	fmt.Fprintf(output, "The container of the AWS Emulator had a limit of %d MiB of memory. It now has %d MiB, until somebody creates it again, because at its limit it stops to answer.\n", limit>>20, next>>20)
}
