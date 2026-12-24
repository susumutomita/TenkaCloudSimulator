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
	flags.StringVar(&options.Engine, "build-engine", "", "Absolute path of a Docker-compatible command that runs every CodeBuild build in a local container (requires --aws-sdk-dir, and --build-image or --aws-support-dir)")
	flags.Func("build-image", "Local image for one CodeBuild image name, or for all names with the same beginning if it ends with * (name=image, repeatable); an image is never pulled and must contain node; with --aws-support-dir and without this option, the simulator builds one for aws/codebuild/amazonlinux* and one for the others", func(v string) error {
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

func registerFunctionFlags(flags *flag.FlagSet) *aws.FunctionOptions {
	options := &aws.FunctionOptions{}
	flags.StringVar(&options.Engine, "aws-lambda-engine", "", "Absolute path of a Docker-compatible command that runs the Lambda functions with a container image in the AWS Emulator (requires --aws-sdk-dir, --aws-lambda-agent-image or --aws-support-dir, and a policy that lets tenka provision AWS::Lambda::Function)")
	flags.StringVar(&options.AgentImage, "aws-lambda-agent-image", "", "Local image with node that connects these containers to this simulator; it is never pulled; with --aws-support-dir and without this option, the simulator builds one")
	flags.StringVar(&options.Network, "aws-lambda-network", "", "Container engine network for these functions; without it a function reaches only this simulator")
	return options
}

// attachContainers gives builds and functions the endpoint and the CA of the
// SDK profile.
func attachContainers(builds *aws.ContainerBuilds, functions *aws.FunctionContainers, address, profile string) error {
	if builds == nil && functions == nil {
		return nil
	}
	ca, err := os.ReadFile(filepath.Join(profile, "ca.pem"))
	if err != nil {
		return errors.New("containers cannot use the CA of the SDK profile")
	}
	return errors.Join(builds.Attach(address, ca), functions.Attach(address, ca))
}
