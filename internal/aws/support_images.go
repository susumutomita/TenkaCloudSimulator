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
	everyBuildImage  = "aws/codebuild/*"

	supportImageTime = 20 * time.Minute // for downloads on a slow connection
)

// ImageBuilder returns a local image for a target of the simulator's own
// Dockerfile.
type ImageBuilder func(engine, target string) (string, error)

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
		ctx, cancel := context.WithTimeout(ctx, supportImageTime)
		defer cancel()
		command := exec.CommandContext(ctx, engine, "build", "--target", target, "--tag", tag, "-")
		command.WaitDelay = 5 * time.Second // for a program that the engine started
		var reason tailWriter
		command.Stdin, command.Stdout, command.Stderr = bytes.NewReader(supportImages), &reason, &reason
		if err := command.Run(); err != nil {
			return "", fmt.Errorf("the container engine cannot build the image %s: %w: %s", tag, errors.Join(ctx.Err(), err), reason.String())
		}
		return tag, nil
	}
}
