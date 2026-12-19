# Amazon Keyspaces (for Apache Cassandra)

The simulator serves the Amazon Keyspaces control plane: keyspaces, tables with their schema and settings, user-defined types (UDTs) and tags. The state lives in each team's SQLite database, is separate per Region and survives a restart. The operations use the official JSON 1.0 protocol (`X-Amz-Target: KeyspacesService.<Operation>`, signing name `cassandra`), so boto3, the console and the Scalar API reference work on the same records.

**No CQL data plane exists.** Amazon Keyspaces reads and writes rows only over the Apache Cassandra native protocol (TLS, port 9142); the pinned botocore 1.41.6 model (`keyspaces`, API version 2022-02-10) has no operation that carries a CQL statement. The simulator has no native-protocol listener, so no row can be inserted or selected, and the "bounded CQL read/write chain" named in issue #126 is not implemented. Nothing in the simulator pretends otherwise: a table is a schema and settings record with no data, size or throughput.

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
| `maxNestingDepth` of `GetType` | Not reported: the documentation does not define how it is counted |

## Limits

- Tables are ACTIVE and deleted at once; no CREATING, UPDATING, DELETING or RESTORING status occurs, and no background work runs.
- Not enforced: the daily limits on capacity decreases and encryption changes, the 40,000 unit throughput quotas, the 350 KB table schema and 25 KB UDT schema sizes, and which data types a key may use. A customer managed KMS key identifier is stored without contacting KMS.
- Not reported: `earliestRestorableTimestamp`, `latestStreamArn`, `cdcSpecification`, `replicaSpecifications`, `replicationGroupStatuses`, table size.
- Refused with `ValidationException`: `MULTI_REGION` keyspaces, `replicaSpecifications`, `cdcSpecification`, `autoScalingSpecification`.
- The system keyspaces (`system`, `system_schema`, `system_schema_mcs`, `system_multiregion_info`) cannot be created, listed or queried.
- Keyspace and table names are unique by exact spelling; the simulator does not fold their case.
- Column names are not checked against the CQL identifier rules and have no length limit, because the model and the quotas page state none; only empty names and control characters are refused.
- A database written by an earlier version of the simulator loads unchanged. Such a table or UDT may name a UDT that was never created: it is served as stored, and `UpdateTable` with `addColumns` on that table reports the missing type until it exists. Tags that an earlier version stored on a UDT are no longer reachable, because a UDT has no ARN. Earlier versions limited each keyspace to 50 tables and 50 UDTs and a Region to 50 keyspaces; the documented quotas above replace those. Earlier versions did not resolve references, so they could store a UDT that names itself, or UDTs that name each other. A UDT that names only itself can still be deleted. UDTs that name each other are each used by the other, so `DeleteType` refuses both with `ConflictException`, and only `DeleteKeyspace` removes them. A new UDT that names a UDT on such a cycle fails with `ServiceQuotaExceededException`, because a cycle counts as deeper than 8 levels. A stored UDT that names a UDT which did not exist yet is that UDT's direct parent once it is created: `CreateType` fails with `ServiceQuotaExceededException` when the new UDT would close a cycle with it, make its chain deeper than 8 levels, or have more than 10 direct parents. Nesting depth is computed once per UDT, so these checks stay fast on dense graphs of types.

## Console and verification

Open **AWS service catalog**, select **Amazon Keyspaces (for Apache Cassandra)**. The panel lists the keyspaces of the Region, the tables and UDTs of the selected keyspace, and the columns or fields of the selected table or type; it creates a keyspace and adds a column with the same API calls as the SDK.

- Go tests: `go test -count=1 -run TestKeyspaces ./internal/aws/catalog/`.
- SDK fixture, run by `make e2e` through `test/e2e/aws_catalog_fixtures.py`: `test/e2e/catalog_fixtures/keyspaces.json`.
- `test/e2e/keyspaces_schema.py` drives the workflow with boto3 against a built binary, including a restart. No CI step runs it; run it by hand: `python -B test/e2e/keyspaces_schema.py`.
- `formal/KeyspacesTypeUse.tla` is a bounded model of type references and deletion. It is not a proof of the Go code.
