package appconfig

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"API version " + APIVersion + " only. HMAC signatures, Microsoft Entra tokens and roles are not checked: only the configured local owner may call the stores.",
	"A store must exist in the resource catalog. Deleting it, or its resource group, deletes its content at once; deleted stores are not kept.",
	"1,000 key-values and 100 snapshots in a store, 32 MiB of key-values and snapshots in all stores, 10 KB for a key-value, 1 MB for a snapshot, 100 items on a page.",
	"The history of a store holds the newest 5,000 replaced revisions and 8 MiB, for 7 days in the tiers Free and Developer and for 30 days in the others. The history of all stores holds 32 MiB; the oldest is dropped first.",
	"Snapshots are ready at once. Key Vault references and feature flags are stored and returned as they are, not resolved or evaluated.",
	"A store with publicNetworkAccess Disabled refuses every request to its key-values with 403. A store with disableLocalAuth refuses requests that are signed with an access key with 401. Replicas, customer-managed keys, events, request quotas and access keys do not exist.",
}
