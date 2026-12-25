# Amazon Keyspaces (for Apache Cassandra)

The simulator serves the Amazon Keyspaces control plane: keyspaces, tables with their schema and settings, user-defined types (UDTs) and tags. The state lives in each team's SQLite database, is separate per Region and survives a restart. The operations use the official JSON 1.0 protocol (`X-Amz-Target: KeyspacesService.<Operation>`, signing name `cassandra`), so boto3, the console and the Scalar API reference work on the same records.

Rows are read and written by [CQL clients](#cql-clients) over the Apache Cassandra native protocol, on a [local port](local-ports.md) of `127.0.0.1`. The statements are the simulator's own bounded set: no Cassandra runs behind the port. The pinned botocore 1.41.6 model (`keyspaces`, API version 2022-02-10) has no operation that carries a CQL statement.

## Operations

Sources: the pinned model, the [API reference](https://docs.aws.amazon.com/keyspaces/latest/APIReference/Welcome.html), the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/cassandra/cassandra.json) and the developer guide pages named below, read on 2026-12-10.

| Operation | Behaviour | IAM checks (single-Region) |
| --- | --- | --- |
| [CreateKeyspace](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_CreateKeyspace.html) | Name unique per Region. `replicationSpecification` must be `SINGLE_REGION` without `regionList`. | `cassandra:Create` on the keyspace ARN; `cassandra:TagResource` on it when `tags` are sent |
| [GetKeyspace](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_GetKeyspace.html), [ListKeyspaces](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_ListKeyspaces.html) | Name, ARN and replication strategy. `nextToken` and `maxResults` page in creation order. | `cassandra:Select` on `.../keyspace/system_schema_mcs/table/keyspaces` |
| [DeleteKeyspace](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_DeleteKeyspace.html) | Deletes the keyspace with its tables and UDTs. | `cassandra:Drop` on the keyspace ARN |
| [CreateTable](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_CreateTable.html) | Stores the schema, comment, capacity mode, encryption, point-in-time recovery, TTL and client-side timestamp settings. ACTIVE at once. | `cassandra:Create` on the table ARN; `cassandra:TagResource` on it when `tags` are sent |
| [GetTable](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_GetTable.html) | The stored table. A member the table was created without is reported as in the `get-table` example of "Create a table in Amazon Keyspaces": `comment` `{"message": ""}`, `defaultTimeToLive` 0, `staticColumns` `[]`, and for a table that was always `PAY_PER_REQUEST` its creation time as `lastUpdateToPayPerRequestTimestamp`. These defaults are not stored. Earlier versions of the simulator did not record a change from `PROVISIONED` to `PAY_PER_REQUEST`, so a table they changed that way also reports its creation time there. | `cassandra:Select` on `.../system_schema_mcs/table/tables` and on the table ARN |
| [ListTables](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_ListTables.html) | Tables of one keyspace, paged. | `cassandra:Select` on `.../system_schema_mcs/table/tables` |
| [UpdateTable](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_UpdateTable.html) | Changes one setting, or adds columns with `addColumns`. | `cassandra:Alter` on the table ARN |
| [DeleteTable](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_DeleteTable.html) | Removes the table at once. | `cassandra:Drop` on the table ARN |
| [CreateType](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_CreateType.html) | Stores a UDT under its lowercase name. | `cassandra:Create` on the keyspace ARN |
| [GetType](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_GetType.html), [ListTypes](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_ListTypes.html) | Fields, status, and the tables and UDTs that use the type, computed on each read. | `cassandra:Select` on `.../system_schema_mcs/table/types` |
| [DeleteType](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_DeleteType.html) | Refused while a table or another UDT uses the type. | `cassandra:Drop` on the keyspace ARN |
| [TagResource](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_TagResource.html) | Adds or replaces tags of a keyspace or table. | `cassandra:Alter` and `cassandra:TagResource` on the resource ARN |
| [UntagResource](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_UntagResource.html) | Removes the given key and value pairs. | `cassandra:Alter` and `cassandra:UntagResource` on the resource ARN |
| [ListTagsForResource](https://docs.aws.amazon.com/keyspaces/latest/APIReference/API_ListTagsForResource.html) | Tags in key order, paged with `nextToken` and `maxResults`. | `cassandra:Select` on `.../system_schema_mcs/table/tags` and on the resource ARN |

ARNs are `arn:aws:cassandra:<region>:<account>:/keyspace/<keyspace>/` and `arn:aws:cassandra:<region>:<account>:/keyspace/<keyspace>/table/<table>`. A UDT has no ARN: the developer guide page "Configure permissions to work with user-defined types (UDTs) in Amazon Keyspaces" says its permissions are defined on the keyspace.

`RestoreTable`, `GetTableAutoScalingSettings` and `UpdateKeyspace` are official operations that the simulator does not implement; they answer HTTP 501 `UnknownOperationException`. There are no backups to restore, no auto scaling, and one Region per keyspace.

## CQL clients

A Region has a port while it has at least one keyspace. The first keyspace is therefore created with the API or the console; when the last one is deleted, the port closes and ends its connections. `GET /_simulator/v1/local-ports` lists the port with the protocol `cql`. AWS serves `cassandra.<region>.amazonaws.com:9142`; the simulator chooses another number, because each Region needs its own.

```python
import ssl
from cassandra import ConsistencyLevel
from cassandra.auth import PlainTextAuthProvider
from cassandra.cluster import EXEC_PROFILE_DEFAULT, Cluster, ExecutionProfile

context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
context.load_verify_locations('local-ports-ca.pem')
cluster = Cluster(['127.0.0.1'], port=PORT, ssl_context=context, ssl_options={'server_hostname': 'localhost'},
                  auth_provider=PlainTextAuthProvider('operator', TOKEN),
                  execution_profiles={EXEC_PROFILE_DEFAULT: ExecutionProfile(consistency_level=ConsistencyLevel.LOCAL_QUORUM)})
session = cluster.connect()
```

### Protocol and sign-in

- **Versions 3 and 4** of the native protocol, always over TLS. A client that starts with another version gets the protocol error on which drivers come down. Compression and tracing are refused. REGISTER is accepted, but no event is ever sent: read the schema again after a change that another client made.
- **User name and password.** AWS issues service-specific credentials for this. The simulator issues and stores none; it takes a credential that it already has, as [Local ports](local-ports.md#sign-in) describes.
- **SigV4 plugin.** The authentication plugins of Amazon Keyspaces work with an access key of the simulator, for example a session of its STS. The signature covers a nonce that is made for each connection, the Region of the port and a time of at most 15 minutes ago. The session token that the plugin sends is not compared.
- **cqlsh** 6 reads and writes with `--ssl` and `SSL_CERTFILE`. Its `DESCRIBE` asks for a server of Cassandra 4 and does not work; the drivers export the schema themselves.
- **Consistency.** Writes need `LOCAL_QUORUM`; reads take `ONE`, `LOCAL_ONE` and `LOCAL_QUORUM` ("Supported Apache Cassandra read and write consistency levels in Amazon Keyspaces"). Drivers often default to another level.

### Permissions

| Statement | IAM check |
| --- | --- |
| SELECT | `cassandra:Select` on the table ARN |
| INSERT, UPDATE, DELETE, each statement of a batch | `cassandra:Modify` on the table ARN |
| PREPARE of these | the same action, because the answer describes the columns |
| SELECT from a system table, as every driver sends it to connect | `cassandra:Select` on `.../keyspace/system.../table/<table>` |
| USE | `cassandra:Select` on `.../keyspace/system_schema/table/keyspaces` (a simulator choice) |
| CREATE, ALTER, DROP | the checks of the API operation |

An identity therefore needs `cassandra:Select` on `arn:aws:cassandra:<region>:<account>:/keyspace/system*` to connect, as the service authorization reference says. The credential and the permission are checked again for each statement, before the table is looked up; a denial is the CQL error `Unauthorized`, and a credential that is no longer valid ends the connection. CQL statements are not recorded in CloudTrail.

### Statements

| Statement | What is served |
| --- | --- |
| SELECT | `*`, columns, `AS`, `TTL(column)` and `COUNT(*)`. WHERE names no key at all, or the whole partition key with `=`, then clustering columns in their order with `=` and a range (`<`, `<=`, `>`, `>=`) on the last one. `ORDER BY` follows the clustering order or its reverse; without a direction a column keeps its clustering order. `LIMIT` and paging. |
| INSERT | `IF NOT EXISTS`, `USING TTL` |
| UPDATE | the whole primary key, `USING TTL`, `IF EXISTS`, `IF column <op> value AND ...` with `=`, `!=`, `<`, `<=`, `>`, `>=` |
| DELETE | a row, columns of a row, a partition or a range of rows; `IF EXISTS` and conditions on one row |
| BATCH | logged and unlogged, as a message, as `BEGIN BATCH` or as one prepared statement; all of it is applied or nothing |
| USE | |
| CREATE KEYSPACE, TABLE, TYPE; ALTER TABLE ADD or WITH `default_time_to_live`; DROP KEYSPACE, TABLE, TYPE | with `IF [NOT] EXISTS`, `CLUSTERING ORDER BY`, `default_time_to_live` and `comment`; run as the API operation. CREATE KEYSPACE takes `{'class': 'SingleRegionStrategy'}` only. |

- **Values.** Constants and bind markers (`?` and `:name`) of every scalar type but counter, `list`, `set`, `map`, `tuple` and user-defined types, which are written as a whole. The names of fields in the literal of a user-defined type follow the rule of all names: without double quotes they are read in lower case. The functions are `uuid()`, `now()`, `currentTimestamp()` and `toTimestamp(now())`.
- **Refused** with `Invalid` or a syntax error that says so: `ALLOW FILTERING`, `IN`, `token()`, `CONTAINS`, JSON, `DISTINCT`, `GROUP BY`, `PER PARTITION LIMIT`, `CAST`, `WRITETIME`, `USING TIMESTAMP`, aggregates, indexes, materialized views, triggers, functions, counters, writes to static columns, changes of a single element of a collection, and writes to a table with client-side timestamps. AWS supports several of these. Table options that CQL sets with `CUSTOM_PROPERTIES`, and tags, are set with the API.
- **`COUNT(*)`.** The developer guide lists aggregate functions as not supported and does not mention `COUNT(*)`. The simulator counts, which a check of written rows needs; do not take it as a sign that AWS does.
- **Time to Live.** `USING TTL` needs a table with `ttl` ENABLED or a default Time to Live, as in AWS. An expired value is gone at once for every read. `USING TTL null` is `USING TTL 0`, no end; a bind marker that is not set leaves the default of the table.
- **Order.** Rows of a partition follow the clustering order. The page "Order results with ORDER BY in Amazon Keyspaces" says: "If you don't specify the sort order in the query statement, the default ordering of the clustering column is used." So `ORDER BY c` on a column with `CLUSTERING ORDER BY (c DESC)` is descending. A SELECT without a partition key returns the partitions in the order of their keys, not of their tokens.
- **Conditions.** A statement that was not applied returns `[applied]` false with the values that decided; a batch returns `[applied]` only. To a condition on columns, every column of a row that does not exist is null, so `IF v = null` and `IF v != 5` apply there and write the row; `IF EXISTS` does not.
- **Conditional batches.** A logged batch may have conditions on several partitions and tables: the example of a conditional batch on the page "Use batch statements in Amazon Keyspaces" updates `id = 1` and `id = 2`, each `IF lastname = 'Doe'`. Cassandra refuses this. That conditions may also be on several tables is an inference: the page says that a logged batch can write to several tables, and shows conditions on one table only. The page shows no unlogged batch with conditions, so there Cassandra's rule holds: one partition of one table, or `Invalid`.
- **Prepared batches.** The same page calls preparing a whole `BEGIN BATCH` best suited to statements on a single table, and says to prepare each statement for a batch on several tables. That the simulator also prepares and runs a whole batch on several tables is its own choice; do not take it as a sign that AWS does.
- **Names of types.** CREATE TYPE and DROP TYPE refuse a name in double quotes that has capital letters, because the API operations of the simulator store names of types in lower case. AWS keeps the capital letters.

### System tables

`system.local`, `system.peers` and `system.peers_v2` describe one node: the peers are empty, the data center is the Region, `release_version` is 3.11.2 and the partitioner is Murmur3. `system_schema` and `system_schema_mcs` are computed from the stored keyspaces, tables and types at each read, one resource after the other, so a change during the read can show in a part of it; `system_schema_mcs.tables` has the `status`, always ACTIVE, that the developer guide polls after CREATE TABLE. The tables for functions, aggregates, triggers, indexes and views are empty. `system_multiregion_info` has no tables. A table that statements cannot use is left out, and a statement on it says why. The API stores such tables: with a key column of a type that cannot be in a key (`counter`, or a collection or user-defined type that is not frozen, such as `list<int>`), with data types nested more than 64 levels deep, or with more than 5,000 data types, counting those inside each use of a user-defined type. A table of an earlier release can also name a type that is missing or names itself. A client that names no page size gets up to 3 MB of a system table at once, because some drivers do not ask for a second page of the schema.

### Limits of rows

| Documented quota | Value |
| --- | --- |
| Row, with its keys | 1 MB |
| Partition key, clustering columns | 2,048 and 850 bytes |
| Regular columns of one INSERT or UPDATE | 225, or 166 on a table or a write with a Time to Live |
| Statements of a logged and an unlogged batch | 100 and 30 |
| Rows of one range DELETE | 1,000 |
| Data read for one page | 1 MB |
| `varint` | -10^38 to 10^38 |
| Time to Live | 630,720,000 seconds |

A logged batch changes a row in one statement only and has no range DELETE, as documented.

| Limit of the simulator | Value |
| --- | --- |
| Rows and bytes of a table | 10,000 and 16 MB |
| Rows and bytes of all tables | 40,000 and 64 MB |
| Rows that one statement or batch reads and writes | 32 MB |
| Message, and answer | 2 MB, or 64 KB before the sign-in, and 4 MB |
| Time from the first bytes of a message to its last | 10 seconds; then the connection ends |
| Prepared statement with the keyspace in use | 65,535 bytes |
| Rows of a page | 5,000 |
| Words, constants and signs of a statement, or of all statements of a batch | 65,536 |
| Values of all bind markers of a statement | 2 MB |
| Time that one statement or batch uses the store, and time that it reads the schema | 2 seconds each |
| Messages, the schemas that statements in progress use, and unread answers of all clients of all local ports | 128 MB |
| Types of a table's columns, with every use of a user-defined type | 5,000 |

A statement beyond a limit fails with `Invalid`, or with `Overloaded` when all clients together need too much memory, and changes nothing. A message counts as far as it has arrived, not with the size that it announces. Checking a collection with many small elements counts for more than its bytes, and so do the fields that the literal of a user-defined type leaves out: each is a null of four bytes in the row. Capacity is not metered and nothing is throttled.

Clients that read the schema wait for each other, and a driver reads all of it when it connects. The Python driver gives up when a part takes longer than 2 seconds. On a machine with 4 cores, 16 programs could connect at the same moment to 150 tables, or 32 programs to 50 tables; let more of them start one after the other. While many connections read the whole schema again and again, other statements wait, too: about 0.25 seconds with 10 such readers of 100 tables.

## Decisions taken from the official sources

- **Errors.** Every operation's "Errors" section in the API reference gives HTTP 400 for `AccessDeniedException`, `ConflictException`, `ResourceNotFoundException`, `ServiceQuotaExceededException` and `ValidationException`. The simulator answers all of them with 400, and the served API reference says the same.
- **Read permissions.** The developer guide page "How Amazon Keyspaces works with IAM" says that SDK operations such as `GetKeyspace`, `GetTable`, `ListKeyspaces` and `ListTables` need `cassandra:Select` on `arn:${Partition}:cassandra:${Region}:${Account}:/keyspace/system*`, and the model says the same of `GetType`, `ListTypes` and `ListTagsForResource`. That is a policy pattern; the exact resource AWS evaluates is not documented. The simulator evaluates `Select` on the `system_schema_mcs` table that the page "System keyspaces in Amazon Keyspaces" names for that metadata (`keyspaces`, `tables`, `types`, `tags`), so a policy with the documented `/keyspace/system*` resource allows the reads and a policy without it does not. `GetTable` and `ListTagsForResource` also need `Select` on the resource they name, as the model documents. The service authorization reference lists no action for `ListTagsForResource`; the simulator follows the model's description.
- **Multi-Region actions.** `CreateMultiRegionResource`, `AlterMultiRegionResource`, `DropMultiRegionResource`, `TagMultiRegionResource` and `UnTagMultiRegionResource` apply to multi-Region resources, which the simulator does not have. They are never evaluated.
- **One setting per update.** The model says of `UpdateTable`: "you can only update one specific table setting per update operation". A request with two of `addColumns`, `capacitySpecification`, `encryptionSpecification`, `pointInTimeRecovery`, `ttl`, `defaultTimeToLive` and `clientSideTimestamps` fails with `ValidationException`.
- **Quotas.** From the developer guide page "Quotas for Amazon Keyspaces (for Apache Cassandra)": 256 keyspaces per Region, 256 tables per Region across all keyspaces, 256 UDTs per Region across all keyspaces, 100 tables per UDT, 50 UDTs per table, 8 levels of nested UDTs, 10 direct child and 10 direct parent UDTs per UDT, and 8 nested frozen collections. The simulator enforces these with `ServiceQuotaExceededException`. The page does not say how nesting levels are counted: the simulator counts the UDTs on the longest chain of nested types, and the `frozen` keywords nested inside one another.
- **UDT names.** 1 to 48 characters, a letter first, then letters, digits and underscores, stored in lowercase ("Create a user-defined type (UDT) in Amazon Keyspaces"). Double-quoted names, which AWS also allows, are refused.
- **Tags.** From "Restrictions for using tags to label resources in Amazon Keyspaces": letters, white space, numbers and `+ - = . _ : /`; a key of at most 128 and a value of 1 to 256 characters; no `aws:` prefix; 50 tags per resource.
- **Deprecations.** The developer guide's document history lists no end of support or discontinued feature that affects these operations (searched for "deprecat", "end of support", "discontinu" and "no longer").

## Where AWS documents no rule

These are the simulator's choices, not AWS behaviour that was verified:

| Case | Simulator |
| --- | --- |
| A table column or UDT field names a UDT that does not exist in the keyspace | `ValidationException`. Words are separated by `<`, `>`, `,` and white space (spaces, tabs and line breaks, as the type check trims them). A word is a collection keyword only where `<` follows it, after any white space, so a UDT called `list`, `set`, `map`, `tuple` or `frozen` is named by `map` or `frozen<list>` and is resolved, reported by `GetType` and protected from `DeleteType` like any other UDT. |
| `DeleteType` on a type that a table or UDT uses (the API reference says only that it cannot be deleted) | `ConflictException` |
| `UntagResource` with a pair that is not a tag of the resource | `ValidationException`, nothing removed |
| A 51st tag | `ValidationException` |
| A tag operation on an ARN that is not a keyspace or table | `ValidationException` |
| `UpdateTable` without any setting | Accepted, nothing changes |
| A column name that is empty or contains a control character, or a UDT field name with a control character (field names also keep the model's length of 1 to 128) | `ValidationException`, nothing stored |
| A UDT directly inside an unfrozen collection, or unfrozen in a UDT field | `ValidationException`. A UDT as the whole type of a table column is accepted, the form of the `ALTER TABLE ... ADD` example in "Tables" (CQL language reference). |
| A condition on a column of a row that does not exist; `USING TTL null`; an unlogged batch with conditions on several partitions or tables | As Apache Cassandra 3.11: the column is null; no end; refused |
| `maxNestingDepth` of `GetType` | Not reported: the documentation does not define how it is counted |

## Limits

- Tables are ACTIVE and deleted at once; no CREATING, UPDATING, DELETING or RESTORING status occurs, and no background work runs.
- Not enforced: the daily limits on capacity decreases and encryption changes, the 40,000 unit throughput quotas, the 350 KB table schema and 25 KB UDT schema sizes, and, in the API, which data types a key may use: CQL refuses a table whose key has a counter or an unfrozen collection. A customer managed KMS key identifier is stored without contacting KMS.
- Not reported: `earliestRestorableTimestamp`, `latestStreamArn`, `cdcSpecification`, `replicaSpecifications`, `replicationGroupStatuses`, table size.
- Refused with `ValidationException`: `MULTI_REGION` keyspaces, `replicaSpecifications`, `cdcSpecification`, `autoScalingSpecification`.
- The system keyspaces (`system`, `system_schema`, `system_schema_mcs`, `system_multiregion_info`) cannot be created, and the API does not list them.
- Keyspace and table names are unique by exact spelling; the simulator does not fold their case.
- Column names are not checked against the CQL identifier rules and have no length limit of their own, because the API reference, the model and the quotas page state none (the stored description of a table has at most 64 KB); only empty names and control characters are refused.
- A database written by an earlier version of the simulator loads unchanged. Such a table or UDT may name a UDT that was never created: it is served as stored, and `UpdateTable` with `addColumns` on that table reports the missing type until it exists. Tags that an earlier version stored on a UDT are no longer reachable, because a UDT has no ARN. Earlier versions limited each keyspace to 50 tables and 50 UDTs and a Region to 50 keyspaces; the documented quotas above replace those. Earlier versions did not resolve references, so they could store a UDT that names itself, or UDTs that name each other. A UDT that names only itself can still be deleted. UDTs that name each other are each used by the other, so `DeleteType` refuses both with `ConflictException`, and only `DeleteKeyspace` removes them. A new UDT that names a UDT on such a cycle fails with `ServiceQuotaExceededException`, because a cycle counts as deeper than 8 levels. A stored UDT that names a UDT which did not exist yet is that UDT's direct parent once it is created: `CreateType` fails with `ServiceQuotaExceededException` when the new UDT would close a cycle with it, make its chain deeper than 8 levels, or have more than 10 direct parents. Nesting depth is computed once per UDT, so these checks stay fast on dense graphs of types.

## Console and verification

Open **AWS service catalog**, select **Amazon Keyspaces (for Apache Cassandra)**. The panel lists the keyspaces of the Region, the tables and UDTs of the selected keyspace, and the columns or fields of the selected table or type; it creates a keyspace and adds a column with the same API calls as the SDK.

- Go tests: `go test -count=1 -run TestKeyspaces ./internal/aws/catalog/`.
- SDK fixture, run by `make e2e` through `test/e2e/aws_catalog_fixtures.py`: `test/e2e/catalog_fixtures/keyspaces.json`.
- `test/e2e/keyspaces_schema.py` drives the workflow with boto3 against a built binary, including a restart. No CI step runs it; run it by hand: `python -B test/e2e/keyspaces_schema.py`.
- CQL: `internal/server/keyspaces_cql_test.go` and `internal/aws/catalog/keyspaces_rows_test.go`. `test/e2e/keyspaces_cql.py` drives the DataStax Python driver and the SigV4 plugin against a built binary; no CI step runs it.
- `formal/KeyspacesTypeUse.tla` is a bounded model of type references and deletion. It is not a proof of the Go code.
