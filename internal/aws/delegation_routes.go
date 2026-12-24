package aws

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/delegation"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// Optional routes and the owner that implements each. The names equal the
// --aws-route names, so either form of configuration selects the same code.
var routeFeatures = map[string]delegation.Owner{
	"browser.endpoints":        delegation.AWS,
	"cloudfront.viewers":       delegation.AWS,
	"cognito.federation":       delegation.Tenka,
	"sts.assumed-roles":        delegation.AWS,
	"cloudformation.resources": delegation.Tenka,
	"iam.policy-conditions":    delegation.Tenka,
	"wafv2.cloudfront":         delegation.Tenka,
}

var routeBackends = map[delegation.Owner]string{delegation.AWS: "aws-emulator", delegation.Tenka: "tenka"}

func delegationUniverse() delegation.Universe {
	services := knownServices()
	others := slices.DeleteFunc(slices.Clone(signingNames), func(name string) bool { return slices.Contains(services, name) })
	operations := make(map[string][]string)
	for _, group := range routeGroups {
		operations[group.service] = slices.AppendSeq(operations[group.service], maps.Keys(group.operations))
	}
	return delegation.Universe{Services: services, Others: others, Operations: operations, Features: routeFeatures}
}

// LoadDelegation reads one operator-supplied Cedar document. Every decision
// it can influence is resolved here, before a listener opens.
func LoadDelegation(path string) (*delegation.Policy, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|openWithoutWaiting, 0)
	if err != nil {
		return nil, delegationFileError(path, err)
	}
	defer file.Close()
	document, err := readUnchanged(file)
	if err != nil {
		return nil, delegationFileError(path, err)
	}
	return delegation.Parse(path, document, delegationUniverse())
}

//go:embed default_delegation.cedar
var defaultDelegation []byte

// The routes for browsers need the certificates of an SDK profile, and end with
// the process.
//
//go:embed default_delegation_browser.cedar
var defaultBrowserDelegation []byte

// DefaultDelegation is the policy for an operator who names no owners. browser
// adds the routes for browsers.
func DefaultDelegation(browser bool) (*delegation.Policy, error) {
	document := defaultDelegation
	if browser {
		document = slices.Concat(document, defaultBrowserDelegation)
	}
	return delegation.Parse("the default delegation policy", document, delegationUniverse())
}

// The system's error repeats the path as it is, line breaks included.
func delegationFileError(path string, err error) error {
	var system *os.PathError
	if errors.As(err, &system) {
		err = system.Err
	}
	return fmt.Errorf("delegation policy %q: %w", path, err)
}

// readUnchanged returns up to one byte more than a policy may hold. A policy
// that is cut short can still be valid and name other owners, so two reads
// must agree, and so must the size and time before and after them. That finds
// most edits in place, not all: a writer can pause for longer than this takes.
// A writer that renames a finished file over the old one is never seen half
// way.
func readUnchanged(file interface {
	io.ReaderAt
	Stat() (os.FileInfo, error)
}) ([]byte, error) {
	before, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	document, err := io.ReadAll(io.NewSectionReader(file, 0, delegation.MaxPolicyBytes+1))
	if err != nil {
		return nil, err
	}
	again, err := io.ReadAll(io.NewSectionReader(file, 0, delegation.MaxPolicyBytes+1))
	if err != nil {
		return nil, err
	}
	after, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(again, document) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || int64(len(document)) != min(before.Size(), delegation.MaxPolicyBytes+1) {
		return nil, errors.New("the file changed while it was read")
	}
	return document, nil
}

// DelegationRoutes converts resolved decisions to route assignments. They
// pass the same startup checks as assignments given on the command line.
func DelegationRoutes(p *delegation.Policy) ([]string, error) {
	rows, err := p.Table()
	if err != nil {
		return nil, err
	}
	stacks, err := p.Serve("cloudformation")
	if err != nil {
		return nil, err
	}
	var routes []string
	for _, row := range rows {
		switch {
		case row.Action == delegation.Provision && row.Owner != stacks && (row.Owner != delegation.Tenka || !slices.Contains(provision.Types, row.Resource)):
			// The owner of a stack creates every resource in it, except the
			// types Tenka can prepare for the AWS Emulator. The optional routes
			// that move single resources have their own expose rows.
			return nil, fmt.Errorf("%s serves cloudformation and cannot leave %s to %s. Tenka can provision %s", stacks, row.Resource, row.Owner, strings.Join(provision.Types, ", "))
		case row.Action == delegation.Expose, row.Action == delegation.Serve && !strings.Contains(row.Resource, ":"):
			routes = append(routes, row.Resource+"="+routeBackends[row.Owner])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(routeGroups)) {
		split, err := groupLeavesService(p, routeGroups[name])
		if err != nil {
			return nil, err
		}
		if split {
			routes = append(routes, name+"=aws-emulator")
		}
	}
	return routes, nil
}

// DelegationTypes returns the resource types Tenka provisions in stacks that
// the AWS Emulator owns.
func DelegationTypes(p *delegation.Policy) ([]string, error) {
	stacks, err := p.Serve("cloudformation")
	if err != nil || stacks == delegation.Tenka {
		return nil, err
	}
	var types []string
	for _, kind := range provision.Types {
		owner, err := p.Provision(kind)
		if err != nil {
			return nil, err
		}
		if owner == delegation.Tenka {
			types = append(types, kind)
		}
	}
	return types, nil
}

// A group has one alternative owner: the AWS Emulator, while its service
// stays in Tenka. Its operations share state and cannot be divided.
func groupLeavesService(p *delegation.Policy, group routeGroup) (bool, error) {
	service, err := p.Serve(group.service)
	if err != nil {
		return false, err
	}
	moved := 0
	for operation := range group.operations {
		owner, err := p.ServeOperation(group.service, operation)
		if err != nil {
			return false, err
		}
		if owner != service {
			moved++
		}
	}
	if moved == 0 {
		return false, nil
	}
	if moved != len(group.operations) || service != delegation.Tenka {
		names := strings.Join(slices.Sorted(maps.Keys(group.operations)), ", ")
		return false, errors.New("unsupported split: " + group.service + " can only leave all of " + names + " to aws while tenka serves the rest")
	}
	return true, nil
}

// WriteDelegation prints the resolved owner of every decision.
func WriteDelegation(w io.Writer, p *delegation.Policy) error {
	rows, err := p.Table()
	if err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(w, "%-10s %-34s %s\n", row.Action, row.Resource, row.Owner); err != nil {
			return err
		}
	}
	return nil
}
