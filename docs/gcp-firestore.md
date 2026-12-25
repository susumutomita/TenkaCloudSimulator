# Google Cloud Firestore

Issue [#338](https://github.com/susumutomita/TenkaCloudSimulator/issues/338). Documents are written, read, queried and changed in transactions here, and they are kept across a restart with `--state`. Databases, backup schedules and composite indexes are resources of the [Google Cloud catalog](gcp-catalog.md): create a database there first, with the type `FIRESTORE_NATIVE`. Its documents go when it is deleted.

## Which clients connect

The endpoint is `/_simulator/providers/gcp/firestore/v1/`. It is the REST mapping of the Firestore API v1; names and members follow the public [discovery document](https://firestore.googleapis.com/$discovery/rest?version=v1), revision 20261210. Every request needs the header `X-Simulator-Token`.

A REST client works, for example `google-api-python-client` with `api_endpoint` set to the endpoint without `v1/`. That library refuses the root of the documents as the parent of `runQuery`, `runAggregationQuery` and `listCollectionIds`, also for Google; send these requests yourself.

The Python library `google-cloud-firestore` uses gRPC, which the simulator does not have, but it can be given its own REST transport. `credentials` is an object that adds the header:

```python
transport = FirestoreRestTransport(host="http://127.0.0.1:4566/_simulator/providers/gcp/firestore", url_scheme="http", credentials=credentials)
db = firestore.Client(project="tenkacloud-local", credentials=credentials)
db._firestore_api_internal = FirestoreClient(transport=transport)  # not a public member
```

Documents, batches, transactions, queries, aggregations and `recursive_delete` work this way. `on_snapshot`, `get_partitions` and pipelines do not. **Libraries that have only gRPC or WebChannel, such as the web and mobile SDKs, do not connect.**

## Operations

| Method, after `projects.databases.documents.` | Google IAM permission |
| --- | --- |
| [`get`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/get), [`batchGet`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/batchGet) | `datastore.entities.get` |
| [`list`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/list), [`listCollectionIds`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/listCollectionIds) | `datastore.entities.list` |
| [`createDocument`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/createDocument) | `datastore.entities.create` |
| [`patch`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/patch), [`commit`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/commit), [`batchWrite`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/batchWrite) | `datastore.entities.create`, `update` and `delete`, as the writes need them |
| [`delete`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/delete) | `datastore.entities.delete` |
| [`beginTransaction`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/beginTransaction), [`rollback`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/rollback) | `datastore.databases.get` |
| [`runQuery`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/runQuery), [`runAggregationQuery`](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/projects.databases.documents/runAggregationQuery) | `datastore.entities.get`, `datastore.entities.list` |

The simulator evaluates neither Google IAM nor security rules. The owner of the configured project can use every method, and any other identity receives `403 PERMISSION_DENIED` before the simulator looks for the document.

## Documents

```json
{"fields": {"name": {"stringValue": "San Francisco"}, "population": {"integerValue": "860000"},
            "tags": {"arrayValue": {"values": [{"stringValue": "west_coast"}]}}}}
```

- Every [type](https://docs.cloud.google.com/firestore/native/docs/concepts/data-types) of a value is stored: null, booleans, integers, doubles, timestamps, text, bytes, references, geographical points, arrays, maps and vectors. Values of different types have the documented order. Timestamps keep microseconds.
- A `Document` in a reply has `createTime` and `updateTime`. A write that changes nothing keeps `updateTime`. No two commits of a database have the same time.
- `updateMask` names the fields that change; one that the request does not give is deleted. Without it the whole document is replaced. `currentDocument` is a precondition on `exists` or `updateTime`.
- The [field transforms](https://docs.cloud.google.com/firestore/docs/reference/rest/v1/Write#FieldTransform) are `setToServerValue`, `increment`, `maximum`, `minimum`, `appendMissingElements` and `removeAllFromArray`.
- `commit` makes all its writes or none, in their order. In `batchWrite` each write has its own status, and a document can appear once.
- `showMissing` of `list` also returns documents that do not exist but have others below them.

## Transactions

A transaction reads one state of the database. Every request in it checks that nothing it read has changed, and otherwise answers `409 ABORTED`; so does the commit. Run the whole transaction again then, as the client libraries do. A query in a transaction counts as reading its whole collection.

**Firestore differs: by default, the server libraries lock what they read, so another writer waits.** Here nobody waits; the transaction that commits second is aborted. The mode `PESSIMISTIC` in a request is refused, and `concurrencyMode` of the database has no effect. `retryTransaction` is accepted without effect. Transactions end when the simulator stops, and after 270 seconds or 60 seconds without a request, as in Firestore.

## Queries

`runQuery` takes `select`, `from`, `where`, `orderBy`, `startAt`, `endAt`, `offset` and `limit`. It serves all operators: comparisons, `IN`, `NOT_IN`, `ARRAY_CONTAINS`, `ARRAY_CONTAINS_ANY`, the unary ones, `AND` and `OR`, and collection groups with `allDescendants`. `runAggregationQuery` serves `count`, `sum` and `avg`.

- As in Firestore, a query returns only documents that have all the fields it orders by, a range only finds values of the type of its operand, and the [limits](https://docs.cloud.google.com/firestore/quotas) of the Standard edition apply: 30 disjunctions, 100 filters and orders, ranges on 10 fields, 10 values for `NOT_IN`, 5 aggregations.
- A bound on `__name__` can have the ID `__id-9223372036854775808__`, also in a collection whose ID ends with a zero byte. The client libraries find a collection with all that is below it in this way.
- A query that needs a [composite index](https://docs.cloud.google.com/firestore/native/docs/concepts/index-overview) which the database does not have is refused with `400 FAILED_PRECONDITION` and the fields of the index. Create it with `projects.databases.collectionGroups.indexes.create`; it serves at once. The rules for merged and for reversed indexes are applied.
- **Two needs for an index are not checked.** Firestore also wants an index of the collection group scope for a filter on one field across a collection group, and sometimes one for an aggregation of a field. Test these against Firestore itself.
- Texts and bytes are compared by their first 1,500 bytes, as in the indexes of Firestore. Arrays and maps are compared by the first 4 KiB of their content.
- `runQuery`, `runAggregationQuery` and `batchGet` stream their replies in gRPC. Here the answer is one JSON array of them, as from Google.

## Limits

IDs (1,500 bytes), names (6 KiB), field names (1,500 bytes), the depth of maps and arrays (20), a document (1 MiB of storage size) and its transforms in a request (500) have the documented [limits of Firestore](https://docs.cloud.google.com/firestore/quotas). These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| All documents together | 10,000, and 64 MiB of JSON with 128 bytes for each document |
| JSON text of a document | 4 MiB |
| Request body | 4 MiB; 1 MiB for a query |
| Writes of a request, documents of `batchGet` | 500 and 1,000 |
| Page of a list | 300, 20 if none is given |
| Reply | 16 MiB of documents. A larger one is refused with `429 RESOURCE_EXHAUSTED` |
| Work of a request | 256 MiB of JSON to read or compare, then `429 RESOURCE_EXHAUSTED`; 10 seconds, then `504 DEADLINE_EXCEEDED` |
| Requests at a time | 1 writes and 2 query; others wait up to 10 seconds, then `503 UNAVAILABLE` |
| Open transactions | 50. Each can read 50 collections with queries and about 3,000 documents one by one |

## What is refused

- `400 INVALID_ARGUMENT`, with the path of the member: `readTime` (there are no old versions), `requestOptions`, `explainOptions`, and `findNearest`. An order that names `__name__` before another field, or that leaves out a field with a range while it names `__name__`, is refused too.
- `400 FAILED_PRECONDITION`: documents of a database in Datastore mode or of the Enterprise edition.
- `501 UNIMPLEMENTED`: `listen` and `write`, which are streams, `partitionQuery` and `executePipeline`.

Export, import, backups, TTL policies, single field index settings and triggers do not exist.
