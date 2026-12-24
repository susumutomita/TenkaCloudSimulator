package provision

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

const (
	webACLType  = "AWS::WAFv2::WebACL"
	loggingType = "AWS::WAFv2::LoggingConfiguration"

	// WebACLLoggingType takes the place of AWS::WAFv2::LoggingConfiguration. It
	// has the same physical ID and attributes.
	WebACLLoggingType = "Custom::TenkaWebAclLogging"

	// WebACLSettingsType changes the settings of a web ACL that the stack already
	// has. The emulator refuses every change of such a resource.
	WebACLSettingsType = "Custom::TenkaWebAclSettings"
	// WebACLSettingsSuffix ends its logical ID, after the web ACL's own.
	WebACLSettingsSuffix = "TenkaSettings"

	// WAFIDType is the resource that knows the ID of a WAF resource. The emulator
	// gives other resources of the stack the whole reference in its place.
	WAFIDType = "Custom::TenkaWafId"
	// WAFIDSuffix ends its logical ID, after the WAF resource's own.
	WAFIDSuffix = "TenkaId"

	wafID = "Id"
)

// wafTypes are the resources that a web ACL can name. Their reference is
// "name|id|scope".
var wafTypes = []string{"AWS::WAFv2::IPSet", "AWS::WAFv2::RegexPatternSet", "AWS::WAFv2::RuleGroup"}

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

// KeepWebACLs returns the web ACLs that need a helper for the update that leads
// from the template of was to t, the one of now. Render leaves such a web ACL
// the properties that the emulator knows, and the helper gets the new ones. The
// emulator compares results, so constants take the place of everything that the
// update could change. arns reads the ARNs of the WAF resources that the stack
// has now, by logical ID.
func (t *Template) KeepWebACLs(now, was Values, arns func() (map[string]string, error)) (changed []string, err error) {
	t.kept = map[string]map[string]any{}
	old := was.template.resources
	err = t.each([]string{webACLType}, func(id, _ string, _, properties map[string]any) (err error) {
		before, helper := fields(old[id]), fields(old[id+WebACLSettingsSuffix])
		if before["Type"] != webACLType {
			return nil
		}
		wanted, kept := fields(now.fixed(properties)), fields(was.fixed(before["Properties"]))
		same := func(name string) bool { return reflect.DeepEqual(wanted[name], kept[name]) }
		if !same("Name") || !same("Scope") || helper["Type"] != WebACLSettingsType && reflect.DeepEqual(wanted, kept) {
			return nil // The emulator replaces it, or has nothing to do.
		}
		if was.arns == nil {
			if was.arns, err = arns(); err != nil {
				return err
			}
		}
		if was.arns[id] == "" {
			return nil // A condition has kept it out of the stack until now.
		}
		if !same("Tags") {
			return errors.New("the simulator cannot change the Tags of a web ACL that exists. Keep them, or give the web ACL another Name")
		}
		if err := t.free(id + WebACLSettingsSuffix); err != nil {
			return err
		}
		kept = fields(was.fixed(kept))
		for _, name := range references(kept) {
			if old[name] != nil && t.resources[name] == nil {
				return fmt.Errorf("the emulator still reads the resource %s for the first settings of this web ACL. Keep %[1]s in the template, or give the web ACL another Name", name)
			}
		}
		t.kept[id] = kept
		changed = append(changed, id)
		return nil
	})
	return changed, err
}

// settings leaves out what identifies a web ACL and its tags. UpdateWebACL
// changes neither.
func settings(properties map[string]any) map[string]any {
	properties = maps.Clone(properties)
	for _, name := range []string{"Name", "Scope", "Tags"} {
		delete(properties, name)
	}
	return properties
}

// after returns the DependsOn of a resource whose properties move to a helper.
// It still comes after the resources that they name, so that the emulator
// deletes it before them.
func (t *Template) after(resource map[string]any) []any {
	names, _ := resource["DependsOn"].([]any)
	if name, ok := resource["DependsOn"].(string); ok {
		names = []any{name}
	}
	for _, name := range references(resource["Properties"]) {
		if t.resources[name] != nil && !slices.Contains(names, any(name)) {
			names = append(names, name)
		}
	}
	return names
}

// references returns the names that the functions in a value read, in order.
func references(value any) []string {
	found := map[string]bool{}
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				visit(item)
			}
		case map[string]any:
			name, _ := value["Ref"].(string)
			id, _ := attributeOf(value)
			found[name], found[id] = true, true
			text, own := value["Fn::Sub"], map[string]any{}
			if pair, _ := text.([]any); len(pair) == 2 {
				text, own = pair[0], fields(pair[1])
			}
			source, _ := text.(string)
			for _, name := range substitution.FindAllString(source, -1) {
				if name = name[2 : len(name)-1]; own[name] == nil {
					id, _, _ := strings.Cut(name, ".")
					found[id] = true
				}
			}
			for _, item := range value {
				visit(item)
			}
		}
	}
	visit(value)
	return slices.Sorted(maps.Keys(found))
}
