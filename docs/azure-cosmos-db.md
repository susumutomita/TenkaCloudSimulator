# Azure Cosmos DB for NoSQL

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). Containers hold real JSON documents with partition keys, entity tags and lifetimes. Queries in the [query language](https://learn.microsoft.com/en-us/cosmos-db/query/) are parsed and evaluated over these documents, within one partition or across all. Everything is kept across a restart with `--state`.

## Connect

1. Create an account, a database and a container through [Azure Resource Manager](azure-catalog.md) as `Microsoft.DocumentDB/databaseAccounts`, `sqlDatabases` and `containers`, for example with `azure-mgmt-cosmosdb`.
2. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-cosmos/<account>`.
3. Send the header `X-Simulator-Token`, and **no `Authorization` header**.

**The simulator checks no key, resource token, Microsoft Entra token or role.** It cannot check a signature with a primary key, because it has no such key. So it does not pretend to: a request with an `Authorization` header gets `401`. Only the configured Azure owner (`--cloud-storage-owner`) may call the accounts. Any other identity gets `403` before the simulator looks for the account, and a request without a valid access token gets `401`.

The official client for JavaScript signs nothing when it has no key:

```js
const { CosmosClient } = require('@azure/cosmos');
const client = new CosmosClient({
  endpoint: 'http://127.0.0.1:4566/_simulator/providers/azure-cosmos/acct',
  defaultHeaders: { 'X-Simulator-Token': token },
});
const orders = client.database('shop').container('orders');
await orders.items.upsert({ id: 'order-1', city: 'Seattle', total: 12.5 });
```

The one for Python always signs its requests. Give it a dummy key and a transport that takes the header away before it leaves the program:

```python
from azure.core.pipeline.transport import RequestsTransport
from azure.cosmos import CosmosClient
import requests
from requests.adapters import HTTPAdapter


class Simulator(HTTPAdapter):
    def send(self, request, **options):
        request.headers.pop('Authorization', None)
        request.headers['X-Simulator-Token'] = token
        return super().send(request, **options)


session = requests.Session()
session.trust_env = False  # no proxy of the environment gets the token and the documents
session.mount('http://127.0.0.1:4566', Simulator())
client = CosmosClient('http://127.0.0.1:4566/_simulator/providers/azure-cosmos/acct', 'ZHVtbXk=',
                      transport=RequestsTransport(session=session, use_env_settings=False))
orders = client.get_database_client('shop').get_container_client('orders')
orders.upsert_item({'id': 'order-1', 'city': 'Seattle', 'total': 12.5})
rows = list(orders.query_items('SELECT c.city, COUNT(1) AS n FROM c GROUP BY c.city', enable_cross_partition_query=True))
```

## Operations

The names are the titles in the [REST reference](https://learn.microsoft.com/en-us/rest/api/cosmos-db/). The protocol versions are `2018-12-31`, `2020-07-15` and `2020-11-05`.

| Operations | Path |
| --- | --- |
| Get Database Account | `/` |
| List Databases, Get a Database | `/dbs`, `/dbs/{db}` |
| List Collections, Get a Collection | `/dbs/{db}/colls`, `/dbs/{db}/colls/{coll}` |
| Get Partition Key Ranges | `/dbs/{db}/colls/{coll}/pkranges` |
| Create a Document (also as an upsert), List Documents, Query Documents | `/dbs/{db}/colls/{coll}/docs` |
| Get, Replace and Delete a Document | `/dbs/{db}/colls/{coll}/docs/{id}` |

- **Partition key**: every operation on one document needs `x-ms-documentdb-partitionkey`, as in `["Seattle"]`, and the value must be that of the document (`400` with the substatus 1001). `[{}]` stands for a document without the property. An `id` is unique in its partition. A replacement can change the `id`, and not the partition key value.
- **Entity tags**: `If-Match` for a replacement, a deletion and an upsert of a document that exists (`412`), and `If-None-Match` for a read (`304`).
- **Lifetime**: `defaultTtl` of the container and `ttl` of a document, as [documented](https://learn.microsoft.com/en-us/cosmos-db/time-to-live). Nobody can read a document after its end. Its row is deleted with the next request to the container, or when a write needs the space.
- **Pages**: `x-ms-max-item-count` and `x-ms-continuation`. A page can have fewer items than asked for, also none, while there is a continuation. A token is good only for the same container, partition key value, query and parameters.
- **System properties**: `_rid`, `_self`, `_etag`, `_ts` and `_attachments`. A change keeps `_rid`.

## Queries

A query without a partition key needs `x-ms-documentdb-query-enablecrosspartition: True`. The container has one physical partition, so `ORDER BY`, `GROUP BY`, `DISTINCT` and aggregates over all partitions are answered in full, without a query plan of the client.

- **Clauses**: `SELECT` with `DISTINCT`, `TOP`, `VALUE` and `*`; `FROM` with a path, `IN` and a subquery; `JOIN`; `WHERE`; `GROUP BY`; `ORDER BY`; `OFFSET LIMIT`; parameters.
- **Operators**: arithmetic, bitwise, comparison, `AND`, `OR`, `NOT`, `||`, `??`, `? :`, `IN`, `BETWEEN`, `LIKE` with `ESCAPE`, `EXISTS`, `ARRAY(…)` and subqueries that stand for one value.
- **Aggregates**: `AVG`, `COUNT`, `MAX`, `MIN`, `SUM`.
- **Functions**: `ABS`, `ARRAY_CONCAT`, `ARRAY_CONTAINS`, `ARRAY_LENGTH`, `ARRAY_SLICE`, `CEILING`, `CONCAT`, `CONTAINS`, `ENDSWITH`, `FLOOR`, `GETCURRENTDATETIME`, `GETCURRENTTIMESTAMP`, `IIF`, `INDEX_OF`, `IS_ARRAY`, `IS_BOOL`, `IS_DEFINED`, `IS_FINITE_NUMBER`, `IS_INTEGER`, `IS_NULL`, `IS_NUMBER`, `IS_OBJECT`, `IS_PRIMITIVE`, `IS_STRING`, `LEFT`, `LENGTH`, `LOWER`, `LTRIM`, `PI`, `POWER`, `REPLACE`, `REPLICATE`, `REVERSE`, `RIGHT`, `ROUND`, `RTRIM`, `SIGN`, `SQRT`, `SQUARE`, `STARTSWITH`, `STRINGEQUALS`, `STRINGTOBOOLEAN`, `STRINGTONUMBER`, `SUBSTRING`, `TOSTRING`, `TRIM`, `TRUNC`, `UPPER`.

A query with anything else gets `400` with the place of the first word that the simulator does not know.

The documentation leaves some points open. The simulator decides them like this:

- It does not say how bitwise operators, `||`, comparisons and `NOT` bind next to each other. `a & b | c`, `a = b = c` and `NOT a = b` need parentheses.
- `ORDER BY` takes properties only, and not next to `JOIN`, `GROUP BY` or an aggregate. The order of the types is undefined, null, boolean, number, text, array, object. Arrays are equal to each other in it, and so are objects.
- `MIN` and `MAX` use the same order, and are undefined when a value is an array or an object. `SUM` of nothing is 0.
- NaN and the infinities can be in no result. They are left out like an undefined value.
- Lengths and positions of texts count Unicode characters.
- `ORDER BY` with two properties needs no composite index here. **In Azure it does**, so a query that works in the simulator can fail there.

A query reads the documents in batches and does not lock them. A document that changes while a query runs can be in the answer with its old or its new content.

## Limits

Azure sets these limits: 2 MB for a request and a document, 128 levels, 1,023 bytes for an `id`, 2,048 bytes for a partition key value, 1,000 items and 4 MB for a page, 512 KB for the text of a query, 10 `JOIN`s, 5 seconds for an operation, and 10,000 characters for `REPLICATE`.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Databases of an account, containers of a database | 20 each |
| Documents of all accounts | 10,000, and 64 MiB |
| Values in one document | 100,000 |
| Terms in a query, levels of parentheses and subqueries | 20,000 and 64 |
| Expressions of `GROUP BY`, properties of `ORDER BY` | 10 each |
| Steps of a query for one page (a term, a comparison, or a byte that is read, searched, compared or made) | 200 million |
| Memory that a query keeps for `ORDER BY`, `GROUP BY` and `DISTINCT` | 64 MiB |
| Memory that the expressions make from one document | 64 MiB |
| Queries that run at the same time | 2; the next one waits, for at most 10 seconds, and then gets `429` |

A write over the limit of the documents gets `403`. A query without `ORDER BY`, `DISTINCT`, `GROUP BY`, aggregates, `TOP` and `LIMIT` that reaches the limit of its time or steps answers with the documents that it finished and a continuation. Any other query gets `408` for the time and `400` for the rest, and it runs again from the start for each page.

## What is different or refused

- **No request units.** There is no `x-ms-request-charge`, because the simulator does not know what a request costs in Azure. The throughput is a stored setting, and nothing answers `429` because of it.
- **No session token and one region.** Every read sees the last write, so each consistency level holds. A request may ask for a level that is not stronger than that of the account.
- The indexing policy is a stored setting. Every query reads every document of its partition, and `x-ms-indexing-directive: Exclude` is refused.
- Databases and containers are created, changed and deleted only with Azure Resource Manager (`501` in the data plane).
- Refused with `501`: patches, transactional batches, the change feed, query plans, feed ranges, stored procedures, triggers, user-defined functions, users, permissions, offers, conflicts and attachments.
- Refused when a container is created: hierarchical partition keys, unique keys, a conflict resolution other than last writer wins on `/_ts`, the analytical store, client encryption, computed properties, and vector and full-text indexes.
- Refused in a query: regular expressions, dates beyond the current time, trigonometry, sets, and spatial, vector and full-text functions.
- A document with a repeated member is refused.
- An account with `publicNetworkAccess` `Disabled`, with `ipRules` or with a virtual network filter answers `403`, because no rule can let a caller of the simulator in.
- The APIs for MongoDB, Cassandra, Gremlin and Table do not exist.
- **Deleting a container, a database, an account or its resource group deletes the documents at once.** There is no backup.
- There is no console page for documents. The [API reference](/_simulator/docs/azure-data.html) lists the operations and sends requests.

Documents are stored without encryption in the state file. Use dummy data only.

## Test

`test/e2e/azure_cosmos.py` calls every operation through the official Python client `azure-cosmos`, with a restart and a second team. `internal/azure/cosmos` checks the examples of the query documentation.
