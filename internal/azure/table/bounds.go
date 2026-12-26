package table

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"API version " + APIVersion + " with JSON only. Shared keys, shared access signatures, Microsoft Entra tokens and roles are not checked: only the configured local owner may call the account.",
	"The host configures the one storage account. It is not a resource of Azure Resource Manager.",
	"100 tables, 10,000 entities and 64 MiB of entities in the account; 1 MiB, 252 custom properties and 64 KiB for one text or binary value in an entity.",
	"A page has at most 1,000 items and 4 MiB of JSON. A filter has at most 15 comparisons, 32 levels and 32 KiB. A request has at most 4 MiB.",
	"A comparison is true only for a property of the same type as its constant: write 5L for an Edm.Int64 and 5.0 for an Edm.Double.",
	"Table access policies, service properties, service statistics, Atom feeds, X-HTTP-Method and the features of Azure Cosmos DB for Table are refused.",
}
