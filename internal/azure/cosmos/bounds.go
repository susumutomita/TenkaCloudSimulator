package cosmos

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"Protocol versions 2018-12-31, 2020-07-15 and 2020-11-05, addressed by names. Primary keys, resource tokens, Microsoft Entra tokens and roles are not checked: a request with an Authorization header is refused, and only the configured local owner may call an account.",
	"Databases and containers are created with Azure Resource Manager. 20 databases in an account, 20 containers in a database, 10,000 documents and 64 MiB of documents in all accounts.",
	"A document has at most 2 MiB, 100,000 values and 128 levels. A partition key value has at most 2,048 bytes. A page has at most 1,000 items and 4 MiB.",
	"A query has at most 512 KiB, 20,000 terms and 10 JOINs, and 5 seconds, 200 million steps and 64 MiB of results for one page. At most 2 queries run at the same time.",
	"No request units: there is no x-ms-request-charge, and the throughput and the indexing policy have no effect. Every read is strongly consistent, in one region with one partition.",
	"Stored procedures, triggers, user-defined functions, patches, transactional batches, the change feed, query plans, hierarchical partition keys, and vector, full-text and spatial search are refused.",
}
