package aws

import (
	"slices"
	"strings"
)

// CompleteRoutes adds the work of the default policy to the routes of an
// operator who leaves AWS to the emulator and asks Tenka to fill in what its
// stacks lack: *=aws-emulator with cloudformation.resources=tenka. Such a start
// names no resource types, so types has those of the policy that these routes
// allow. A route that the operator names keeps its owner. completed is false for
// any other routes.
//
// cloudformation.resources and wafv2.cloudfront serve new stacks only, and only
// the logging of web ACLs. The resource types do the same for every stack.
func CompleteRoutes(flags []string, browser bool) (routes, types []string, completed bool, err error) {
	if !slices.Contains(flags, "*=aws-emulator") || !slices.Contains(flags, "cloudformation.resources=tenka") {
		return flags, nil, false, nil
	}
	if err := CheckServiceRoutes(flags); err != nil {
		return nil, nil, false, err
	}
	policy, err := DefaultDelegation(browser)
	if err != nil {
		return nil, nil, false, err
	}
	defaults, err := DelegationRoutes(policy)
	if err != nil {
		return nil, nil, false, err
	}
	if types, err = DelegationTypes(policy); err != nil {
		return nil, nil, false, err
	}
	named := map[string]bool{}
	for _, flag := range flags {
		name, _, _ := strings.Cut(flag, "=")
		named[name] = true
		if name != "cloudformation.resources" && name != "wafv2.cloudfront" {
			routes = append(routes, flag)
		}
	}
	// One route can need another one. What the operator's own routes rule out
	// stays with the AWS Emulator.
	for added := true; added; {
		added = false
		for _, route := range defaults {
			name, _, _ := strings.Cut(route, "=")
			if !named[name] && CheckServiceRoutes(append(slices.Clone(routes), route)) == nil {
				routes, named[name], added = append(routes, route), true, true
			}
		}
	}
	if !slices.Contains(routes, "browser.endpoints=aws-emulator") {
		types = slices.DeleteFunc(types, func(kind string) bool { return kind == namedDistribution })
	}
	return routes, types, true, nil
}
