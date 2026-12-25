package registry

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"The registry API of the OCI Distribution Specification 1.1 and the API version " + APIVersion + " for attributes. Tokens, admin credentials, scope maps and roles are neither issued nor checked: only the configured local owner may call the registries.",
	"A registry must exist in the resource catalog. Deleting it, or its resource group, deletes its images at once. A registry with publicNetworkAccess Disabled or networkRuleSet.defaultAction Deny refuses every request with 403.",
	"Docker, ORAS and other clients that need a registry at the root of a host cannot reach it: it is below the path of its provider.",
	"64 MiB in a blob, 4 MiB in a manifest and 1,000 references from it. All registries together hold 256 MiB, 100 repositories, 5,000 blobs, 2,000 manifests and 5,000 tags. The storage and layer sizes of the tiers do not apply.",
	"50 uploads can be open. One that was not changed for 24 hours ends when the next begins.",
	"Digests are sha256. Manifests are OCI manifests and indexes, and Docker manifests and manifest lists of version 2. What they refer to must be in the repository, except a subject and a layer with urls.",
	"Tasks, imports, replications, webhooks, connected registries, retention and quarantine policies, content trust and vulnerability scans do not exist. No image runs.",
}
