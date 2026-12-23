package provision

import (
	"errors"
	"fmt"
	"slices"
)

const (
	webACLType  = "AWS::WAFv2::WebACL"
	loggingType = "AWS::WAFv2::LoggingConfiguration"

	// WebACLLoggingType takes the place of AWS::WAFv2::LoggingConfiguration. It
	// has the same physical ID and attributes.
	WebACLLoggingType = "Custom::TenkaWebAclLogging"
)

// loggingProperties lists every property of a logging configuration.
var loggingProperties = []string{"LogDestinationConfigs", "LoggingFilter", "RedactedFields", "ResourceArn"}

// checkLogging reads what nobody else checks, because a custom resource takes
// every property.
func checkLogging(properties map[string]any) error {
	for name := range properties {
		if !slices.Contains(loggingProperties, name) {
			return fmt.Errorf("the simulator does not know the property %s of a logging configuration", name)
		}
	}
	if properties["ResourceArn"] == nil || properties["LogDestinationConfigs"] == nil {
		return errors.New("a logging configuration needs ResourceArn and LogDestinationConfigs")
	}
	return nil
}

// RuleVersion is one version of a managed rule group.
type RuleVersion struct{ Scope, Vendor, Name, Version string }

// eachItem visits the items of a list, or the one item that stands for a list.
func eachItem(value any, visit func(any)) {
	results(value, func(item any) any { visit(item); return item })
}

// eachRuleGroup visits the managed rule groups of a web ACL.
func eachRuleGroup(properties map[string]any, visit func(map[string]any)) {
	eachItem(properties["Rules"], func(rule any) {
		eachBranch(fields(rule)["Statement"], func(statement any) {
			eachBranch(fields(statement)["ManagedRuleGroupStatement"], func(group any) {
				if group := fields(group); group != nil {
					visit(group)
				}
			})
		})
	})
}

// DropRuleVersions removes each constant version that lacking confirms from the
// rules of the web ACLs. A rule without a version uses the default one.
func (t *Template) DropRuleVersions(selected []string, lacking func(RuleVersion) (bool, error)) (changed bool, err error) {
	if !slices.Contains(selected, webACLType) {
		return false, nil
	}
	err = t.each([]string{webACLType}, func(_, _ string, _, properties map[string]any) (failed error) {
		scope, _ := t.constant(properties["Scope"])
		eachRuleGroup(properties, func(group map[string]any) {
			vendor, _ := t.constant(group["VendorName"])
			name, _ := t.constant(group["Name"])
			version, stated := t.constant(group["Version"])
			if failed != nil || !stated {
				return
			}
			drop := false
			if drop, failed = lacking(RuleVersion{scope, vendor, name, version}); drop && failed == nil {
				delete(group, "Version")
				changed = true
			}
		})
		return failed
	})
	return changed, err
}

// localHostRule refuses a request for a host such as localhost. The AWS
// Emulator shows a web ACL the loopback address of the distribution as the
// host, so there this rule refuses every request. In AWS the host is a name of
// the distribution, and the rule refuses none.
const localHostRule = "Host_localhost_HEADER"

// CountLocalHosts lets localHostRule only count in the web ACLs of
// distributions, unless the template states what this rule does.
func (t *Template) CountLocalHosts(selected []string) (changed bool) {
	if !slices.Contains(selected, webACLType) {
		return false
	}
	states := func(rules any) (stated bool) {
		eachItem(rules, func(rule any) {
			if rule := fields(rule); rule["Name"] != nil {
				name, constant := t.constant(rule["Name"])
				stated = stated || !constant || name == localHostRule
			}
		})
		return stated
	}
	var count func(overrides any) any
	count = func(overrides any) any {
		if branches := conditional(fields(overrides)); branches != nil {
			branches[1], branches[2] = count(branches[1]), count(branches[2])
			return overrides
		}
		list, isList := overrides.([]any)
		if overrides != nil && !isList && fields(overrides)["Ref"] != "AWS::NoValue" || states(list) {
			return overrides
		}
		changed = true
		return append(slices.Clip(list), map[string]any{"Name": localHostRule, "ActionToUse": map[string]any{"Count": map[string]any{}}})
	}
	_ = t.each([]string{webACLType}, func(_, _ string, _, properties map[string]any) error {
		if scope, _ := t.constant(properties["Scope"]); scope != "CLOUDFRONT" {
			return nil
		}
		eachRuleGroup(properties, func(group map[string]any) {
			vendor, _ := t.constant(group["VendorName"])
			name, _ := t.constant(group["Name"])
			if vendor != "AWS" || name != "AWSManagedRulesKnownBadInputsRuleSet" || states(group["ExcludedRules"]) {
				return
			}
			if overrides := count(group["RuleActionOverrides"]); overrides != nil {
				group["RuleActionOverrides"] = overrides
			}
		})
		return nil
	})
	return changed
}
