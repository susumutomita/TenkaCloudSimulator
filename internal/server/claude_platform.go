package server

import (
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
)

// claudePlatformCapabilities reports what the Claude Platform on AWS endpoint
// serves and its local limits.
func claudePlatformCapabilities() map[string]any {
	return map[string]any{
		"protocol":   "REST/JSON /v1, SigV4 service name " + claudeplatform.Service,
		"operations": aws.ClaudePlatformOperations(),
		"console":    false,
		"reference":  "/_simulator/docs/claude-platform.html",
		"limits": map[string]int{"workspaces": claudeplatform.MaxWorkspaces, "workspaceRecords": claudeplatform.MaxWorkspaceRecords, "tagsPerWorkspace": claudeplatform.MaxTags,
			"fileBytes": claudeplatform.MaxFileBytes, "storedBytes": claudeplatform.MaxStoredBytes, "files": claudeplatform.MaxFiles},
	}
}
