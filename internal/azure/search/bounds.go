package search

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"API version 2026-10-01. Only the configured local owner may call the services. API keys are not checked: a request with the header api-key is refused. A Microsoft Entra token is not read. A service with publicNetworkAccess Disabled or with IP rules refuses every request with 403.",
	"A search service must exist in the resource catalog. Deleting it, or its resource group, deletes its indexes, documents and synonym maps at once. Documents are stored without encryption in the state file. Use practice data only.",
	"3 indexes and 3 synonym maps in a service, 1000 fields and 10,000 documents in an index, 16 MiB and 2,000,000 terms of documents in an index, 1 MiB and 100,000 terms in a document, 64 MiB in all services. A document counts with 256 bytes and each of its values with 32 bytes besides its JSON.",
	"1000 documents and 16 MiB in an indexing request, 1000 results on a page, 50 by default. Two requests that search or index run at a time; one that waits for 10 seconds gets 503. A request has 10 seconds, a limit for its work and memory, and an answer of at most 4 MiB.",
	"Full-text search with the simple and the full Lucene syntax, BM25, OData filters, order, facets, highlights, suggestions and completed terms. Synonym maps and text weights of scoring profiles are applied.",
	"Analyzers: standard.lucene, simple, stop, keyword, whitespace, pattern and custom ones. There are no analyzers for a language: an index that names one, such as ja.lucene, is refused. For Japanese, make a custom analyzer from the tokenizer standard_v2 and the token filters cjk_width, lowercase and cjk_bigram.",
	"Vectors, semantic ranking, scoring functions, geo.intersects, moreLikeThis, CORS, customer-managed keys, indexers, data sources, skillsets, aliases and knowledge bases do not exist.",
}
