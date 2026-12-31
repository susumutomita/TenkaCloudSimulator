package server

func nativeCommandCapabilities(enabled bool) map[string]any {
	operations := []string{}
	if enabled {
		operations = []string{"SendCommand", "GetCommandInvocation", "ListCommands"}
	}
	return map[string]any{
		"enabled": enabled, "operations": operations,
		"document":          "AWS-RunShellScript only; stored custom documents are not executed",
		"targetsPerCommand": 8, "sameDeploymentOnly": true, "retainedCommands": 128,
		"listFilter":          "exactly one InvokedAfter; MaxResults 1–50",
		"visibility":          "same role incarnation and region; narrower than AWS account-wide listing",
		"authentication":      "verified temporary assumed-role signature and current IAM policy",
		"uncertainSubmission": "discover original command; never automatically resubmit",
		"physicalReadiness":   "configuration is not evidence of guest execution",
	}
}

func nativeSessionCapabilities(enabled bool) map[string]any {
	operations := []string{}
	if enabled {
		operations = []string{"StartSession", "ResumeSession", "TerminateSession"}
	}
	return map[string]any{
		"enabled": enabled, "operations": operations,
		"transport":         "signed ssmmessages data channel for the AWS session-manager-plugin; bounded local WebSocket for the console",
		"authentication":    "verified temporary role, or target-bound one-use terminal handoff",
		"physicalReadiness": "configured image pin does not establish a live guest relay",
	}
}

func nativeInventoryCapabilities(enabled bool) map[string]any {
	operations := []string{}
	if enabled {
		operations = []string{"PutInventory", "ListInventoryEntries"}
	}
	return map[string]any{"enabled": enabled, "operations": operations, "reference": "/_simulator/docs/ssm-inventory.html",
		"scope":          "Customer-supplied custom inventory on an eligible managed node; one type per request, schema 1.0, up to 128 entries and 64 KiB.",
		"authentication": "Temporary role with the current inventory action on * or an inventory-only handoff pinned to its original role and node generation."}
}
