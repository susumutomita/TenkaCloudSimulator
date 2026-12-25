package arm

import "strings"

// cognitiveServices holds the Azure OpenAI accounts and their deployments. The
// package internal/azure/openai answers their chat completions.
var cognitiveServices = &Provider{
	Namespace: "Microsoft.CognitiveServices", APIVersion: "2025-09-01", Title: "Azure OpenAI", Issues: catalogIssue,
	Types: []*ResourceType{{
		Name: "accounts", Title: "Azure OpenAI accounts", Limit: 10, GlobalName: true,
		// The name is a part of the host name of the account.
		NamePattern: name(`^[A-Za-z0-9][A-Za-z0-9-]{0,62}[A-Za-z0-9]$`),
		Unsupported: map[string]string{
			"properties.migrationToken":                "accounts are not migrated.",
			"properties.encryption":                    "nothing of a request is stored that could be encrypted.",
			"properties.userOwnedStorage":              "nothing of a request is stored.",
			"properties.amlWorkspace":                  "Azure Machine Learning is not in the catalog.",
			"properties.apiProperties":                 "these are settings of services other than Azure OpenAI.",
			"properties.dynamicThrottlingEnabled":      "there is no quota that could be extended.",
			"properties.restrictOutboundNetworkAccess": "an account makes no request to another host.",
			"properties.allowedFqdnList":               "an account makes no request to another host.",
			"properties.restore":                       "deleted accounts are not kept.",
			"properties.locations":                     "there is one region for an account.",
			"properties.raiMonitorConfig":              "content filters are not simulated.",
			"properties.networkInjections":             "agents are not simulated.",
			"properties.allowProjectManagement":        "Azure AI Foundry projects are not simulated.",
			"properties.defaultProject":                "Azure AI Foundry projects are not simulated.",
			"properties.associatedProjects":            "Azure AI Foundry projects are not simulated.",
		},
		Refs:     []Ref{{Path: "properties.networkAcls.virtualNetworkRules[].id", Type: "Microsoft.Network/virtualNetworks/subnets"}},
		Check:    checkAccount,
		Form:     []string{"kind", "sku.name", "properties.customSubDomainName"},
		Defaults: map[string]any{"kind": "OpenAI", "sku.name": "S0"},
	}, {
		Name: "accounts/deployments", Title: "Model deployments", Limit: 32,
		NamePattern: name(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}[A-Za-z0-9]$`),
		Unsupported: map[string]string{
			"properties.scaleSettings":           "name the scale in 'sku'.",
			"properties.capacitySettings":        "there is no reserved capacity.",
			"properties.raiPolicyName":           "content filters are not simulated.",
			"properties.currentCapacity":         "name the capacity in 'sku.capacity'.",
			"properties.parentDeploymentName":    "a deployment has no parent.",
			"properties.spilloverDeploymentName": "there is no quota after which another deployment could answer.",
			"properties.model.publisher":         "only models of the format OpenAI have an address here.",
			"properties.model.source":            "fine-tuned models are not simulated.",
			"properties.model.sourceAccount":     "fine-tuned models are not simulated.",
		},
		Check:    checkDeployment,
		Form:     []string{"sku.name", "sku.capacity", "properties.model.format", "properties.model.name", "properties.model.version"},
		Defaults: map[string]any{"sku.name": "Standard", "sku.capacity": int64(1), "properties.model.format": "OpenAI", "properties.model.name": "gpt-4o"},
	}},
	Bindings: append(standard("accounts", "Accounts_Create", "Accounts_Get", "Accounts_Update", "Accounts_Delete", "Accounts_ListByResourceGroup", "Accounts_List", nil),
		Binding{Operation: "Deployments_CreateOrUpdate", Kind: Put, Type: "accounts/deployments"}, Binding{Operation: "Deployments_Get", Kind: Get, Type: "accounts/deployments"},
		Binding{Operation: "Deployments_Update", Kind: Patch, Type: "accounts/deployments"}, Binding{Operation: "Deployments_Delete", Kind: Delete, Type: "accounts/deployments"},
		Binding{Operation: "Deployments_List", Kind: List, Type: "accounts/deployments"}),
	Bounds: []string{
		"Accounts of kind OpenAI with the SKU S0, and deployments of models of the format OpenAI. A deployment answers chat completions only when the operator started the simulator with a local backend and mapped the name of its model to a local model.",
		"There are no keys: listKeys and regenerateKey are not implemented (HTTP 501), and disableLocalAuth changes nothing. Nothing listens at the endpoint of the resource.",
		"The capacity and the version of a deployment and versionUpgradeOption are stored without an effect: no quota is applied and no model changes.",
		"An account with publicNetworkAccess Disabled, or with networkAcls.defaultAction Deny, refuses every request to its deployments.",
		"Deleting an account is immediate and permanent, with its deployments. Deleted accounts, content filters, projects, private endpoints, fine-tuning and other kinds of Azure AI services are refused or not implemented.",
	},
}

func checkAccount(c *Change) error {
	if text(c.Document, "kind") != "OpenAI" {
		return refuse("Member 'kind' must be OpenAI: other Azure AI services are not simulated.")
	}
	if text(c.Document, "sku.name") != "S0" {
		return refuse("Member 'sku.name' must be S0, the SKU of Azure OpenAI.")
	}
	if domain := text(c.Document, "properties.customSubDomainName"); domain != "" && !strings.EqualFold(domain, c.Name) {
		return refuse("Member 'properties.customSubDomainName' must be the name of the account: the simulator finds an account by its name.")
	}
	assign(c.Document, "properties.endpoint", "https://"+strings.ToLower(c.Name)+".openai.azure.com/")
	return nil
}

// modelName takes the names of models that the operator can map: they are a
// part of the key of the mapping.
var modelName = name(`^[A-Za-z0-9-]{1,63}(\.[A-Za-z0-9-]{1,63})?$`)

func checkDeployment(c *Change) error {
	if text(c.Document, "properties.model.format") != "OpenAI" {
		return refuse("Member 'properties.model.format' must be OpenAI.")
	}
	if !modelName.MatchString(text(c.Document, "properties.model.name")) {
		return refuse("Member 'properties.model.name' must be the name of a model, such as gpt-4o.")
	}
	if !equalsAny(text(c.Document, "sku.name"), "Standard", "GlobalStandard", "DataZoneStandard") {
		return refuse("Member 'sku.name' must be Standard, GlobalStandard or DataZoneStandard: there is no provisioned throughput and no batch.")
	}
	if _, given := lookup(c.Document, "sku.capacity"); !given {
		assign(c.Document, "sku.capacity", int64(1))
	}
	return rangeCheck(c, "sku.capacity", 1, 1_000_000)
}
