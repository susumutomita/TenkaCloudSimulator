package provision

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

const projectType = "AWS::CodeBuild::Project"

// The properties of a project that are numbers and booleans, at any depth.
var (
	projectNumbers = []string{"AutoRetryLimit", "ConcurrentBuildLimit", "Disk", "GitCloneDepth", "MaximumBuildsAllowed", "Memory", "QueuedTimeoutInMinutes", "TimeoutInMins", "TimeoutInMinutes", "VCpu"}
	projectFlags   = []string{"BadgeEnabled", "CombineArtifacts", "EncryptionDisabled", "ExcludeMatchedPattern", "FetchSubmodules", "InsecureSsl", "OverrideArtifactName", "PrivilegedMode", "ReportBuildStatus", "Webhook"}
)

var errUntyped = errors.New("a build project has a number or boolean as text")

// UntypedProjects reports that TypeProjects needs the values of the parameters.
func (t *Template) UntypedProjects(selected []string) bool {
	_, err := t.TypeProjects(selected, func() (Values, error) { return Values{}, errUntyped })
	return err != nil
}

// TypeProjects states the numbers and booleans of build projects as such. In AWS a
// text will do, such as the one that Ref returns for a parameter, but the AWS
// Emulator refuses it. A value that is unknown before the stack exists stays. values
// is asked for only if a project has such a text.
func (t *Template) TypeProjects(selected []string, values func() (Values, error)) (changed bool, err error) {
	if !slices.Contains(selected, projectType) {
		return false, nil
	}
	var known *Values
	var visit func(value any) error
	visit = func(value any) error {
		if list, ok := value.([]any); ok {
			for _, one := range list {
				if err := visit(one); err != nil {
					return err
				}
			}
			return nil
		}
		properties := fields(value)
		for name, one := range properties {
			number, flag := slices.Contains(projectNumbers, name), slices.Contains(projectFlags, name)
			if !number && !flag {
				if err := visit(one); err != nil {
					return err
				}
				continue
			}
			switch one.(type) {
			case json.Number, bool, nil:
				continue
			}
			if known == nil {
				found, err := values()
				if err != nil {
					return err
				}
				known = &found
			}
			settled, stated, ok := known.settle(one)
			if !ok || !stated {
				continue
			}
			text, ok := known.text(settled)
			if _, err := strconv.ParseInt(text, 10, 64); ok && number && err == nil {
				properties[name], changed = json.Number(text), true
			} else if on := strings.EqualFold(text, "true"); ok && flag && (on || strings.EqualFold(text, "false")) {
				properties[name], changed = on, true
			}
		}
		return nil
	}
	err = t.each([]string{projectType}, func(_, _ string, _, properties map[string]any) error { return visit(properties) })
	return changed, err
}
