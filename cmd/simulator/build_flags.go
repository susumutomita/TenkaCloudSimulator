package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func registerBuildFlags(flags *flag.FlagSet) *aws.BuildOptions {
	options := &aws.BuildOptions{}
	flags.StringVar(&options.Engine, "build-engine", "", "Absolute path of a Docker-compatible command that runs every CodeBuild build in a local container (requires --aws-sdk-dir and --build-image)")
	flags.Func("build-image", "Local image for one CodeBuild image name (name=image, repeatable); an image is never pulled and must contain node", func(v string) error {
		options.Images = append(options.Images, v)
		return nil
	})
	flags.StringVar(&options.Network, "build-network", "", "Container engine network for builds; without it a build reaches only this simulator and the build hosts")
	flags.Func("build-host", "Lead HTTPS requests of a build for one host name to a local service (name=https://127.0.0.1:<port>,<CA file>, repeatable)", func(v string) error {
		options.Hosts = append(options.Hosts, v)
		return nil
	})
	flags.BoolVar(&options.Privileged, "build-privileged", false, "Run a project in privileged mode in a privileged container, for docker build; such a build controls the host of the container engine")
	return options
}

// attachBuilds gives builds the endpoint and the CA of the SDK profile.
func attachBuilds(builds *aws.ContainerBuilds, address, profile string) error {
	if builds == nil {
		return nil
	}
	ca, err := os.ReadFile(filepath.Join(profile, "ca.pem"))
	if err != nil {
		return errors.New("container builds cannot read the CA of the SDK profile")
	}
	return builds.Attach(address, ca)
}
