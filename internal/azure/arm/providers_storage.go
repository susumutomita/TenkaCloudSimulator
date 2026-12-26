package arm

import (
	"regexp"
	"strings"
)

// Reviewed bounded specification of storage accounts, whose containers and
// queues are those of the local Blob and Queue services.

const (
	accountType   = "Microsoft.Storage/storageAccounts"
	containerType = "Microsoft.Storage/storageAccounts/blobServices/containers"
	queueType     = "Microsoft.Storage/storageAccounts/queueServices/queues"

	noKeys     = "the simulator has no storage account keys and no shared access signatures."
	noNetworks = "the local Blob and Queue services do not filter callers by network."
	noFeature  = "the local Blob and Queue services do not have this feature."
)

var storageAccounts = &Provider{
	Namespace: "Microsoft.Storage", APIVersion: "2026-09-01", Title: "Storage accounts", Issues: catalogIssue,
	Types: []*ResourceType{
		{Name: "storageAccounts", Title: "Storage accounts", Limit: 25, NamePattern: regexp.MustCompile(`^[a-z0-9]{3,24}$`), DataPlane: true,
			Generate: map[string]any{"properties.creationTime": "$created", "properties.statusOfPrimary": "available"},
			Unsupported: map[string]string{
				"extendedLocation":     "edge zones are not simulated.",
				"zones":                "zonal placement is not simulated.",
				"placement":            "zonal placement is not simulated.",
				"properties.sasPolicy": noKeys, "properties.keyPolicy": noKeys, "properties.allowSharedKeyAccessForServices": noKeys, "properties.allowCrossTenantDelegationSas": noKeys,
				"properties.customDomain":                          "the accounts are served only at the addresses in primaryEndpoints.",
				"properties.dualStackEndpointPreference":           "the accounts are served only at the addresses in primaryEndpoints.",
				"properties.routingPreference":                     "the accounts are served only at the addresses in primaryEndpoints.",
				"properties.azureFilesIdentityBasedAuthentication": "file shares are not simulated.",
				"properties.immutableStorageWithVersioning":        noFeature,
				"properties.turboTier":                             noFeature,
				"properties.geoPriorityReplicationStatus":          noFeature,
				"properties.dataCollaborationPolicyProperties":     noFeature,
			},
			First: []FirstChild{
				{Type: "storageAccounts/blobServices", Name: "default", Fixed: true, Body: func() map[string]any {
					return map[string]any{"properties": map[string]any{"cors": map[string]any{"corsRules": []any{}}, "deleteRetentionPolicy": map[string]any{"enabled": false}}}
				}},
				{Type: "storageAccounts/queueServices", Name: "default", Fixed: true, Body: func() map[string]any {
					return map[string]any{"properties": map[string]any{"cors": map[string]any{"corsRules": []any{}}}}
				}},
			},
			Check: storageAccountCheck, Form: []string{"sku.name", "kind"}, Defaults: map[string]any{"sku.name": "Standard_LRS", "kind": "StorageV2"}},
		{Name: "storageAccounts/blobServices", Title: "Blob services", Limit: 1, Check: blobServiceCheck},
		{Name: "storageAccounts/queueServices", Title: "Queue services", Limit: 1, Check: queueServiceCheck},
		{Name: "storageAccounts/blobServices/containers", Title: "Blob containers", Limit: 1000, DataPlane: true, Check: containerCheck, Form: []string{},
			Unsupported: map[string]string{
				"properties.defaultEncryptionScope":         "encryption scopes are not simulated.",
				"properties.denyEncryptionScopeOverride":    "encryption scopes are not simulated.",
				"properties.immutableStorageWithVersioning": noFeature,
				"properties.enableNfsV3RootSquash":          noFeature,
				"properties.enableNfsV3AllSquash":           noFeature,
				"properties.blobAccessPointConfiguration":   noFeature,
			}},
		{Name: "storageAccounts/queueServices/queues", Title: "Storage queues", Limit: 1000, DataPlane: true, Check: queueCheck, Form: []string{}},
	},
	Bindings: append(standard("storageAccounts", "StorageAccounts_Create", "StorageAccounts_GetProperties", "StorageAccounts_Update", "StorageAccounts_Delete", "StorageAccounts_ListByResourceGroup", "StorageAccounts_List", nil),
		Binding{Operation: "StorageAccounts_CheckNameAvailability", Kind: Available, Type: "storageAccounts"},
		Binding{Operation: "BlobServices_SetServiceProperties", Kind: Put, Type: "storageAccounts/blobServices"},
		Binding{Operation: "BlobServices_GetServiceProperties", Kind: Get, Type: "storageAccounts/blobServices"},
		Binding{Operation: "BlobServices_List", Kind: List, Type: "storageAccounts/blobServices"},
		Binding{Operation: "QueueServices_SetServiceProperties", Kind: Put, Type: "storageAccounts/queueServices"},
		Binding{Operation: "QueueServices_GetServiceProperties", Kind: Get, Type: "storageAccounts/queueServices"},
		Binding{Operation: "BlobContainers_Create", Kind: Put, Type: "storageAccounts/blobServices/containers"},
		Binding{Operation: "BlobContainers_Get", Kind: Get, Type: "storageAccounts/blobServices/containers"},
		Binding{Operation: "BlobContainers_Update", Kind: Patch, Type: "storageAccounts/blobServices/containers"},
		Binding{Operation: "BlobContainers_Delete", Kind: Delete, Type: "storageAccounts/blobServices/containers"},
		Binding{Operation: "BlobContainers_List", Kind: List, Type: "storageAccounts/blobServices/containers", Query: []string{pageSizeParameter, prefixParameter}},
		Binding{Operation: "Queue_Create", Kind: Put, Type: "storageAccounts/queueServices/queues"},
		Binding{Operation: "Queue_Get", Kind: Get, Type: "storageAccounts/queueServices/queues"},
		Binding{Operation: "Queue_Delete", Kind: Delete, Type: "storageAccounts/queueServices/queues"},
		Binding{Operation: "Queue_List", Kind: List, Type: "storageAccounts/queueServices/queues", Query: []string{pageSizeParameter, prefixParameter}}),
	Bounds: []string{
		"An account is real local storage: its containers and queues are those of the simulator's Blob and Queue services at the addresses in primaryEndpoints, with the limits of those services. Only the Azure owner of the simulator can use them, with the local access token.",
		"There is no account key and no shared access signature: listing or regenerating keys and creating signatures are not implemented (HTTP 501), as are failover, immutability, legal holds, leases, file shares and tables.",
		"Only the kind StorageV2 with a Standard SKU. The redundancy, accessTier, minimumTlsVersion, supportsHttpsTrafficOnly, allowSharedKeyAccess, allowBlobPublicAccess and encryption settings are recorded and change nothing: there is one copy, the endpoint is HTTP on this computer, and nothing is served anonymously. Zone redundancy cannot be changed by an update.",
		"Settings that would change how data is served are refused: network rules that deny, disabled public network access, hierarchical namespaces, SFTP, NFS, large file shares, customer-managed keys, public containers, versioning, soft delete, change feed and CORS rules.",
		"The account that the simulator starts with is not in the catalog, but its name is taken. Queue metadata is not stored.",
	},
}

func (c *Change) off(reason string, members ...string) error {
	for _, member := range members {
		if value, _ := lookup(c.Document, member); value == true {
			return refuse("Member '%s' cannot be true: %s", member, reason)
		}
	}
	return nil
}

func (c *Change) only(reason, member string, values ...string) error {
	if value := text(c.Document, member); value != "" && !equalsAny(value, values...) {
		return refuse("Member '%s' must be %s: %s", member, strings.Join(values, " or "), reason)
	}
	return nil
}

func storageAccountCheck(c *Change) error {
	sku := text(c.Document, "sku.name")
	if text(c.Document, "kind") != "StorageV2" {
		return refuse("Member 'kind' must be StorageV2: general-purpose v1 and Blob Storage accounts are retired, and premium and file accounts are not simulated.")
	}
	if !equalsAny(sku, "Standard_LRS", "Standard_GRS", "Standard_RAGRS", "Standard_ZRS", "Standard_GZRS", "Standard_RAGZRS") {
		return refuse("Member 'sku.name' must be a Standard SKU of a general-purpose v2 account.")
	}
	if before := text(c.Previous, "sku.name"); before != "" && strings.HasSuffix(before, "ZRS") != strings.HasSuffix(sku, "ZRS") {
		return fail(400, "InvalidRequestContent", "A change of the zone redundancy, from '%s' to '%s', needs a conversion, which the simulator does not have.", before, sku)
	}
	if err := c.off(noFeature, "properties.isHnsEnabled", "properties.isSftpEnabled", "properties.isLocalUserEnabled", "properties.isNfsV3Enabled", "properties.enableExtendedGroups"); err != nil {
		return err
	}
	for _, rule := range []error{
		c.only(noNetworks, "properties.publicNetworkAccess", "Enabled"),
		c.only(noNetworks, "properties.networkAcls.defaultAction", "Allow"),
		c.only("file shares are not simulated.", "properties.largeFileSharesState", "Disabled"),
		c.only("the accounts are served only at the addresses in primaryEndpoints.", "properties.dnsEndpointType", "Standard"),
		c.only("customer-managed keys are not simulated.", "properties.encryption.keySource", "Microsoft.Storage"),
	} {
		if rule != nil {
			return rule
		}
	}
	for _, rules := range []string{"virtualNetworkRules", "ipRules", "ipv6Rules", "resourceAccessRules"} {
		if len(objects(c.Document, []string{"properties", "networkAcls", rules, "[]"})) > 0 {
			return refuse("Member 'properties.networkAcls.%s' must be empty: %s", rules, noNetworks)
		}
	}
	if present(c.Document, "properties.encryption.keyvaultproperties") || present(c.Document, "properties.encryption.identity") {
		return refuse("Member 'properties.encryption' cannot name a key: customer-managed keys are not simulated.")
	}
	assign(c.Document, "sku.tier", "Standard")
	assign(c.Document, "properties.primaryLocation", c.Document["location"])
	return nil
}

func noCORS(c *Change) error {
	if len(objects(c.Document, []string{"properties", "cors", "corsRules", "[]"})) > 0 {
		return refuse("Member 'properties.cors.corsRules' must be empty: %s", noFeature)
	}
	return nil
}

func queueServiceCheck(c *Change) error { return noCORS(c) }

func containerCheck(c *Change) error {
	return c.only("nothing is served anonymously.", "properties.publicAccess", "None")
}

func queueCheck(c *Change) error {
	if metadata, _ := lookup(c.Document, "properties.metadata"); metadata != nil && len(metadata.(map[string]any)) > 0 {
		return refuse("Member 'properties.metadata' must be empty: the local Queue service keeps no queue metadata.")
	}
	return nil
}

func blobServiceCheck(c *Change) error {
	if err := noCORS(c); err != nil {
		return err
	}
	if present(c.Document, "properties.defaultServiceVersion") {
		return refuse("Member 'properties.defaultServiceVersion' is not supported: each request must name its version.")
	}
	return c.off(noFeature, "properties.isVersioningEnabled", "properties.automaticSnapshotPolicyEnabled", "properties.deleteRetentionPolicy.enabled", "properties.deleteRetentionPolicy.allowPermanentDelete",
		"properties.containerDeleteRetentionPolicy.enabled", "properties.changeFeed.enabled", "properties.restorePolicy.enabled", "properties.lastAccessTimeTrackingPolicy.enable", "properties.staticWebsite.enabled")
}
