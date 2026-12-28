// stack-user-data prints the start script of the instance in a CloudFormation
// template as the simulator would hand it to the guest. An image builder runs it
// once to learn what the instance needs from the Internet.
//
//	go run ./tools/stack-user-data TEMPLATE [Parameter=Value ...]
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "stack-user-data:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: stack-user-data TEMPLATE [Parameter=Value ...]")
	}
	template, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	parameters := map[string]string{}
	for _, argument := range args[1:] {
		name, value, ok := strings.Cut(argument, "=")
		if !ok {
			return fmt.Errorf("%q is not Parameter=Value", argument)
		}
		parameters[name] = value
	}
	script, err := aws.StackUserData(string(template), parameters)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(script)
	return err
}
