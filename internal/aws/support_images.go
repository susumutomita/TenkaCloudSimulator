package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"
)

// supportImages has one target for each kind of container that the simulator
// starts.
//
//go:embed images/Dockerfile
var supportImages []byte

const (
	buildImageTarget = "build"
	agentImageTarget = "agent"

	supportImageTime = 20 * time.Minute // for downloads on a slow connection
)

// buildImageTargets has the target for each group of CodeBuild images. Their
// build commands expect the package manager of the group.
var buildImageTargets = map[string]string{
	"aws/codebuild/*":            buildImageTarget,
	"aws/codebuild/amazonlinux*": "build-amazonlinux",
}

// ImageBuilder returns a local image for a target of the simulator's own
// Dockerfile.
type ImageBuilder func(engine, target string) (string, error)

// laterImage is an image that is built while the simulator already serves. The
// first container that needs it waits. A build that failed runs again for the
// next container.
type laterImage struct {
	build func() (string, error)

	mu      sync.Mutex
	attempt *imageAttempt
}

type imageAttempt struct {
	done chan struct{}
	id   string
	err  error
}

func prepareLater(engine, target string, build ImageBuilder) *laterImage {
	image := &laterImage{build: func() (string, error) {
		tag, err := build(engine, target)
		if err != nil {
			return "", err
		}
		return localImage(engine, tag)
	}}
	image.start()
	return image
}

func (l *laterImage) start() *imageAttempt {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attempt != nil {
		select {
		case <-l.attempt.done:
			if l.attempt.err == nil {
				return l.attempt
			}
		default:
			return l.attempt
		}
	}
	attempt := &imageAttempt{done: make(chan struct{})}
	l.attempt = attempt
	go func() {
		defer close(attempt.done)
		attempt.id, attempt.err = l.build()
	}()
	return attempt
}

func (l *laterImage) wait(ctx context.Context) (string, error) {
	attempt := l.start()
	select {
	case <-attempt.done:
		return attempt.id, attempt.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// BuildImages returns a builder that builds each image once and leaves it in the
// container engine for the next start. A tag names the content of the
// Dockerfile, so a new release of the simulator builds its own image.
func (s *Support) BuildImages(ctx context.Context, progress io.Writer) ImageBuilder {
	return func(engine, target string) (string, error) {
		digest := sha256.Sum256(supportImages)
		tag := "tenkacloud-simulator/aws-" + target + ":" + hex.EncodeToString(digest[:6])
		if _, err := localImage(engine, tag); err == nil {
			return tag, nil
		}
		fmt.Fprintf(progress, "Building the container image %s. This happens once and can take some minutes.\n", tag)
		start := time.Now()
		ctx, cancel := context.WithTimeout(ctx, supportImageTime)
		defer cancel()
		command := exec.CommandContext(ctx, engine, "build", "--target", target, "--tag", tag, "-")
		command.WaitDelay = 5 * time.Second // for a program that the engine started
		var reason tailWriter
		command.Stdin, command.Stdout, command.Stderr = bytes.NewReader(supportImages), &reason, &reason
		if err := command.Run(); err != nil {
			fmt.Fprintf(progress, "The container image %s could not be built after %s. The build or function that needs it tells the reason.\n", tag, stopwatch(time.Since(start)))
			return "", fmt.Errorf("the container engine cannot build the image %s: %w: %s", tag, errors.Join(ctx.Err(), err), reason.String())
		}
		fmt.Fprintf(progress, "The container image %s is ready after %s.\n", tag, stopwatch(time.Since(start)))
		return tag, nil
	}
}
