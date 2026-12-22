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

// DropRuleVersions removes each constant version that lacking confirms from the
// rules of the web ACLs. A rule without a version uses the default one.
func (t *Template) DropRuleVersions(selected []string, lacking func(RuleVersion) (bool, error)) (changed bool, err error) {
	if !slices.Contains(selected, webACLType) {
		return false, nil
	}
	err = t.each([]string{webACLType}, func(_, _ string, _, properties map[string]any) (failed error) {
		scope, _ := t.constant(properties["Scope"])
		eachItem(properties["Rules"], func(rule any) {
			eachBranch(fields(rule)["Statement"], func(statement any) {
				eachBranch(fields(statement)["ManagedRuleGroupStatement"], func(value any) {
					group := fields(value)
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
			})
		})
		return failed
	})
	return changed, err
}
