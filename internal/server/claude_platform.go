package server

import (
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
)

// claudePlatformCapabilities reports what the Claude Platform on AWS endpoint
// serves and its local limits.
func claudePlatformCapabilities(runtime *aws.BedrockRuntime, showConsole bool) map[string]any {
	models := runtime.ClaudeModelIDs()
	return map[string]any{
		"protocol":   "REST/JSON /v1, SigV4 service name " + claudeplatform.Service,
		"operations": aws.ClaudePlatformOperations(),
		"console":    showConsole,
		"reference":  "/_simulator/docs/claude-platform.html",
		"inference": map[string]any{"enabled": len(models) > 0, "models": models, "streaming": false, "content": "text only",
			"answeredBy": "a local model that the operator selected, not Claude", "persistence": "none: prompts and answers are not stored or logged"},
		"limits": map[string]int{"workspaces": claudeplatform.MaxWorkspaces, "workspaceRecords": claudeplatform.MaxWorkspaceRecords, "tagsPerWorkspace": claudeplatform.MaxTags,
			"fileBytes": claudeplatform.MaxFileBytes, "storedBytes": claudeplatform.MaxStoredBytes, "files": claudeplatform.MaxFiles},
	}
}
