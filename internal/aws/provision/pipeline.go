package provision

import (
	"errors"
	"fmt"
	"slices"
)

const (
	pipelineType = "AWS::CodePipeline::Pipeline"

	// PipelineType takes the place of AWS::CodePipeline::Pipeline. It has the
	// same physical ID and attributes.
	PipelineType = "Custom::TenkaPipeline"

	ruleType = "AWS::CodeStarNotifications::NotificationRule"

	// NotificationRuleType takes the place of
	// AWS::CodeStarNotifications::NotificationRule. It has the same physical ID.
	NotificationRuleType = "Custom::TenkaNotificationRule"
)

var pipelineProperties = []string{"ArtifactStore", "ArtifactStores", "DisableInboundStageTransitions", "ExecutionMode", "Name", "PipelineType",
	"RestartExecutionOnUpdate", "RoleArn", "Stages", "Tags", "Triggers", "Variables"}

var ruleProperties = []string{"DetailType", "EventTypeIds", "Name", "Resource", "Status", "Tags", "Targets"}

// checkRule refuses what a custom resource would take without a word.
func checkRule(properties map[string]any) error {
	for name := range properties {
		if !slices.Contains(ruleProperties, name) {
			return fmt.Errorf("the simulator does not know the property %s of a notification rule", name)
		}
	}
	for _, name := range []string{"DetailType", "EventTypeIds", "Name", "Resource", "Targets"} {
		if properties[name] == nil {
			return errors.New("a notification rule needs " + name)
		}
	}
	return nil
}

// checkPipeline refuses what a custom resource would take without a word.
func checkPipeline(properties map[string]any) error {
	for name := range properties {
		if !slices.Contains(pipelineProperties, name) {
			return fmt.Errorf("the simulator does not know the property %s of a pipeline", name)
		}
	}
	switch {
	case properties["RoleArn"] == nil || properties["Stages"] == nil:
		return errors.New("a pipeline needs RoleArn and Stages")
	case !absent(properties["DisableInboundStageTransitions"]):
		return errors.New("the simulator cannot disable the transition into a stage of a pipeline")
	}
	return nil
}
