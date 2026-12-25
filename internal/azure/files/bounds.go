package files

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"One storage account, the one of Blob Storage and Queue Storage. Shared keys, signatures, SAS, Entra tokens and roles are not checked: only the configured local owner may call it.",
	"REST only, in the versions " + versions[0] + " to " + APIVersion + ". Nothing listens for SMB or NFS, so a share cannot be mounted.",
	"100 shares, 10,000 files and directories, and 64 MiB of stored content, names, metadata and headers. Content is counted in blocks of 4 KiB; a block that was never written takes no room. A file can be 1 GiB long.",
	"4 MiB in one range, 8 KiB of metadata for one item, and 1 KiB for a content header.",
	"Snapshots, soft delete, share leases, access policies, security descriptors, links, handles, service properties, structured bodies and Put Range from URL do not exist. A copy needs a source in the same account and is complete at once.",
}
