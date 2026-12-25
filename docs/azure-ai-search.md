# Azure AI Search

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Search services hold real indexes, documents and synonym maps. The simulator analyzes the texts and computes full-text search with BM25, filters, facets, highlights, suggestions and completed terms. Everything is kept across a restart with `--state`. There are no vectors and no semantic ranking.

**Use practice data only.** The documents are stored without encryption in the SQLite state file of the simulator.

## Connect

1. Create a service through [Azure Resource Manager](azure-catalog.md) as `Microsoft.Search/searchServices`.
2. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-search/<service>`.
3. Send the header `X-Simulator-Token` and `api-version=2026-10-01` in every request. This is the only served version; `azure-search-documents` 12.1.0 for Python uses it by default.

The official clients send a token only to an `https` address. The simulator also writes `@odata.nextLink` and `@odata.context` as `https://<service>.search.windows.net/…`. So the client needs an adapter that sends these addresses to the simulator:

```python
import time
from urllib.parse import urlsplit

from azure.core.credentials import AccessToken
from azure.core.pipeline.transport import RequestsTransport
from azure.search.documents import SearchClient
import requests
from requests.adapters import HTTPAdapter


class Simulator(HTTPAdapter):
    def send(self, request, **options):
        target = urlsplit(request.url)
        service = target.hostname.removesuffix('.search.windows.net')
        request.url = f'http://127.0.0.1:4566/_simulator/providers/azure-search/{service}{target.path}?{target.query}'
        return super().send(request, **options)


class NoSignIn:
    def get_token(self, *scopes, **options):
        return AccessToken('not-checked', int(time.time()) + 3600)


session = requests.Session()
session.trust_env = False  # no proxy of the environment gets the token
session.headers['X-Simulator-Token'] = token
session.mount('https://', Simulator())
client = SearchClient('https://search-1.search.windows.net', 'hotels', NoSignIn(), transport=RequestsTransport(session=session, use_env_settings=False))
```

`SearchIndexClient` takes the same arguments without the name of the index. Without the adapter, a program that follows `@odata.nextLink` leaves the simulator. Never send the simulator's token to such an address.

**The simulator has no API keys.** A request with the header `api-key` gets `403`, so that nobody takes an unchecked key for a checked one. The simulator does not read the bearer token and checks no Microsoft Entra token and no role. Only the configured Azure owner (`--cloud-storage-owner`) may call the services. Any other identity gets `403` before the simulator looks for the service, and a request without a valid access token gets `401`.

## Operations

The names are those of the [official specification](https://github.com/Azure/azure-rest-api-specs/tree/8254fa29b6360b48084554122a7c49f6c4237d84/specification/search). Paths without quotation marks, such as `/indexes/hotels/docs/search`, work too.

| Operations | Path |
| --- | --- |
| `Indexes_Create`, `Indexes_List`, `Indexes_Get`, `Indexes_CreateOrUpdate`, `Indexes_Delete` | `/indexes`, `/indexes('{indexName}')` |
| `Indexes_GetStatistics`, `Indexes_Analyze` | `/indexes('{indexName}')/search.stats`, `…/search.analyze` |
| `Documents_Index`, `Documents_Get`, `Documents_Count` | `/indexes('{indexName}')/docs/search.index`, `…/docs('{key}')`, `…/docs/$count` |
| `Documents_SearchPost`, `Documents_SearchGet` | `…/docs/search.post.search`, `…/docs` |
| `Documents_SuggestPost`, `Documents_SuggestGet` | `…/docs/search.post.suggest`, `…/docs/search.suggest` |
| `Documents_AutocompletePost`, `Documents_AutocompleteGet` | `…/docs/search.post.autocomplete`, `…/docs/search.autocomplete` |
| `SynonymMaps_Create`, `SynonymMaps_List`, `SynonymMaps_Get`, `SynonymMaps_CreateOrUpdate`, `SynonymMaps_Delete` | `/synonymmaps`, `/synonymmaps('{synonymMapName}')` |
| `GetServiceStatistics`, `GetIndexStatsSummary` | `/servicestats`, `/indexstats` |

- **Indexes**: fields of the types `Edm.String`, `Int32`, `Int64`, `Double`, `Boolean`, `DateTimeOffset`, `GeographyPoint` and `ComplexType`, and collections of them. An index follows the [documented update rules](https://learn.microsoft.com/en-us/rest/api/searchservice/indexes/create-or-update): new fields can be added; of an existing field only `retrievable`, `searchAnalyzer` and `synonymMaps` can change; new analyzers and other values of `k1` and `b` need `allowIndexDowntime=true`.
- **Documents**: `upload`, `merge`, `mergeOrUpload` and `delete`. Each document has its own status, and the response is `207` if one failed. A `delete` ignores all members besides the key. A document can be found as soon as the request ends.
- **Search**: the [simple syntax](https://learn.microsoft.com/en-us/azure/search/query-simple-syntax) and the [full Lucene syntax](https://learn.microsoft.com/en-us/azure/search/query-lucene-syntax) with fields, boosts, phrases with a distance, fuzzy terms, wildcards and regular expressions. A prefix, a wildcard, a regular expression and a fuzzy term have the constant score 1 and are not analyzed. `Hotel*` does not find `hotel` in a field whose analyzer writes lower case: the simulator follows the page on the full syntax, while the page on the simple syntax says that `*` ignores the case. A fuzzy term is written in lower case first.
- **Filters**: OData comparisons, `and`, `or`, `not`, `any`, `all`, `search.in`, `search.ismatch`, `search.ismatchscoring` and `geo.distance`. `$orderby` also takes `search.score()`.
- **Facets**: `count`, `sort`, `values`, `interval` and `timeoffset`. In the simulator, a week starts on Monday and a field can have one facet in a request.
- **Highlights** return the sentences that match, five for a field by default. The simulator cuts at `.`, `!` and `?` before a space, at `。`, `！` and `？`, and at the end of a line.
- **Pages**: `top` is at most 1000 and 50 by default. If there are more results, the response has `@odata.nextLink` and `@search.nextPageParameters`, which the official clients follow.
- **Errors** have the form `{"error":{"code":…,"message":…}}`. The specification does not list the codes, so they are a choice of the simulator.

## Analyzers and Japanese

The simulator has the analyzers `standard.lucene`, `simple`, `stop`, `keyword`, `whitespace` and `pattern`, and custom analyzers from these parts:

| Part | Names |
| --- | --- |
| Tokenizers | `standard_v2`, `keyword_v2`, `whitespace`, `letter`, `lowercase`, `nGram`, `edgeNGram` |
| Token filters | `lowercase`, `uppercase`, `cjk_width`, `cjk_bigram`, `reverse`, `length`, `stopwords`, `nGram_v2`, `edgeNGram_v2` |
| Normalizers | `lowercase`, `uppercase`, and custom ones from `lowercase`, `uppercase` and `cjk_width` |

**There are no analyzers for a language.** An index that names `ja.lucene`, `ja.microsoft`, `en.microsoft` or any other name that is not listed is refused with `400`: the simulator does not replace it by something that finds other results. The default analyzer makes a term of each Japanese character except for Katakana words. For Japanese texts, use pairs of characters, as the CJK analyzer of Apache Lucene does:

```json
{"analyzers": [{"@odata.type": "#Microsoft.Azure.Search.CustomAnalyzer", "name": "japanese", "tokenizer": "standard_v2", "tokenFilters": ["cjk_width", "lowercase", "cjk_bigram"]}],
 "fields": [{"name": "text", "type": "Edm.String", "analyzer": "japanese"}]}
```

`東京都` becomes `東京` and `京都`. So a search for `京都` also finds `東京都`; put a word in quotation marks to search for all its pairs in a row. The same index works in Azure.

## Scores

The score of a term is the formula of BM25 with `k1` and `b` of the index and the logarithm of Apache Lucene, times the weight of the field. The scores of the fields are added. The numbers are not those of Azure, which rounds the length of a text and counts the documents of each shard. Documents with the same score are in the order in which they came into the index.

## Limits

These are the [limits of Azure](https://learn.microsoft.com/en-us/azure/search/search-limits-quotas-capacity): 1000 documents and 16 MB in an indexing request, 1000 fields in an index, 10 levels of fields, 40 complex collections, 3000 objects in the complex collections of a document, 32,766 bytes for a term, 100,000 characters in a search text, `$skip` up to 100,000, and 3 indexes and 3 synonym maps with 5000 rules, as for a free service. They do not depend on the SKU.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Documents of an index | 10,000, with 16 MiB and 2,000,000 terms. Over it, a document gets the status `429` |
| One document | 1 MiB and 100,000 terms |
| Terms of one text | 100,000 for an analyzer with n-grams. Over it, a document gets the status `400` |
| Indexes, documents and synonym maps of all services | 64 MiB. Over it, the request gets `429` |
| Size of a document | Its JSON, 256 bytes, and 32 bytes for each value |
| Search text | 3000 terms; 1000 characters for a wildcard or a regular expression, and 10,000 after the repetitions of a regular expression are written out |
| Filter | 1 MiB, 3000 comparisons or other conditions, 100 levels. Azure stops at about 2000 comparisons, or 800 in one chain of `and` or `or` |
| Facets of a request | 100 |
| Requests that search or index at the same time | 2. Another one waits for up to 10 seconds and then gets `503` |
| Work of a request | 10 seconds, about 600 million bytes read or compared, 48 MiB of results in memory, and an answer of 4 MiB. Over it, the request gets `400` with the code `RequestTooExpensive` |

A search reads all documents of its index. It does so outside of the transaction, so that other requests to the simulator do not wait for it.

## What is different or refused

- These are refused with `400`: vector fields and queries, semantic ranking, answers and captions, scoring functions and `scoringParameters`, `moreLikeThis`, `geo.intersects`, character filters, CORS, customer-managed keys, and the headers for access control on documents.
- Indexers, data sources, skillsets, aliases, knowledge bases and knowledge sources get `501`.
- Any other member of a request body, query parameter or option of a component that the simulator does not know is refused with `400`. `pageSize` of a list is refused too: a list has at most 3 items.
- The `weights` of a scoring profile cannot name two fields that differ only in letter case.
- `sessionId`, `scoringStatistics` and `minimumCoverage` are accepted and change nothing: an index has one shard and one copy. With `minimumCoverage`, `@search.coverage` is 100.
- In a regular expression, `~`, `&`, `@`, `#`, `<`, `>`, `"`, `^`, `$` and classes such as `\d` are refused, because they mean something else in Apache Lucene.
- An index cannot name a synonym map that does not exist. If the map is deleted later, a search in the field gets `404`.
- A service with `publicNetworkAccess` `Disabled`, or with IP rules, answers `403` to every request for its content. The simulator has no private endpoint, so nothing reaches it.
- Deleting a service, or its resource group, deletes its content at once.
- There is no console page. The [API reference](/_simulator/docs/azure-data.html) lists the operations and sends requests.

## Test

`test/e2e/azure_ai_search.py` calls every operation through the official Python client, with a restart and a second team.
