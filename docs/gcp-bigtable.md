# Google Cloud Bigtable

Issue [#337](https://github.com/susumutomita/TenkaCloudSimulator/issues/337). Tables hold real rows: they are written, filtered, changed and garbage collected here, and they are kept across a restart with `--state`. Instances, clusters and app profiles are configuration. No node runs, and nothing is replicated.

## Which clients connect

The simulator serves two REST APIs:

| API | Endpoint |
| --- | --- |
| Bigtable Admin API v2 | `/_simulator/providers/gcp/bigtableadmin/v2/` |
| REST mapping of the Bigtable Data API v2 | `/_simulator/providers/gcp/bigtable/v2/` |

**The gRPC client libraries of the Data API, such as `google-cloud-bigtable`, and the `cbt` tool do not connect.** The simulator has no gRPC server. With `BIGTABLE_EMULATOR_HOST`, as for the [Bigtable emulator](https://docs.cloud.google.com/bigtable/docs/emulator), the Python library also uses a channel without credentials, and the simulator needs its access token in every request.

A REST client works, for example `google-api-python-client` with `api_endpoint` set to one of the endpoints without `v2/`. Every request needs the header `X-Simulator-Token`. Names and members follow `bigtableadmin.v2`, revision 20260725, of `google-api-python-client` 2.199.0, and the public [discovery document](https://bigtable.googleapis.com/$discovery/rest?version=v2) of the Data API, revision 20261216, which that package does not hold.

## Operations

| Admin API method | Google IAM permission |
| --- | --- |
| [`projects.instances.create`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances/create) | `bigtable.instances.create`, `bigtable.clusters.create` |
| [`projects.instances.get`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances/get), [`list`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances/list), [`delete`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances/delete) | `bigtable.instances.get`, `list`, `delete` |
| [`projects.instances.partialUpdateInstance`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances/partialUpdateInstance) | `bigtable.instances.update` |
| [`clusters.create`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.clusters/create), [`get`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.clusters/get), [`list`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.clusters/list), [`delete`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.clusters/delete) | `bigtable.clusters.create`, `get`, `list`, `delete` |
| [`clusters.partialUpdateCluster`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.clusters/partialUpdateCluster) | `bigtable.clusters.update` |
| [`appProfiles.create`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.appProfiles/create), [`get`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.appProfiles/get), [`list`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.appProfiles/list), [`patch`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.appProfiles/patch), [`delete`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.appProfiles/delete) | `bigtable.appProfiles.create`, `get`, `list`, `update`, `delete` |
| [`tables.create`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.tables/create), [`get`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.tables/get), [`list`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.tables/list), [`delete`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.tables/delete) | `bigtable.tables.create`, `get`, `list`, `delete` |
| [`tables.patch`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.tables/patch) (`deletionProtection`), [`modifyColumnFamilies`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.tables/modifyColumnFamilies) | `bigtable.tables.update` |
| [`tables.dropRowRange`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/projects.instances.tables/dropRowRange) | `bigtable.tables.mutateRows` |
| [`operations.get`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/operations/get), [`operations.projects.operations.list`](https://docs.cloud.google.com/bigtable/docs/reference/admin/rest/v2/operations.projects.operations/list) | The method pages name none |

| Data API method | Google IAM permission |
| --- | --- |
| [`tables.readRows`](https://docs.cloud.google.com/bigtable/docs/reference/data/rpc/google.bigtable.v2#google.bigtable.v2.Bigtable.ReadRows) | `bigtable.tables.readRows` |
| [`tables.sampleRowKeys`](https://docs.cloud.google.com/bigtable/docs/reference/data/rpc/google.bigtable.v2#google.bigtable.v2.Bigtable.SampleRowKeys) (`GET`) | `bigtable.tables.sampleRowKeys` |
| [`tables.mutateRow`](https://docs.cloud.google.com/bigtable/docs/reference/data/rpc/google.bigtable.v2#google.bigtable.v2.Bigtable.MutateRow), [`mutateRows`](https://docs.cloud.google.com/bigtable/docs/reference/data/rpc/google.bigtable.v2#google.bigtable.v2.Bigtable.MutateRows) | `bigtable.tables.mutateRows` |
| [`tables.checkAndMutateRow`](https://docs.cloud.google.com/bigtable/docs/reference/data/rpc/google.bigtable.v2#google.bigtable.v2.Bigtable.CheckAndMutateRow), [`readModifyWriteRow`](https://docs.cloud.google.com/bigtable/docs/reference/data/rpc/google.bigtable.v2#google.bigtable.v2.Bigtable.ReadModifyWriteRow) | `bigtable.tables.readRows`, `bigtable.tables.mutateRows` |

The pages of `partialUpdateInstance`, `partialUpdateCluster` and `tables.patch` name no permission; those above are the update permissions of the [IAM reference](https://docs.cloud.google.com/iam/docs/roles-permissions/bigtable). The simulator does not evaluate Google IAM. The owner of the configured project can use every method, and any other identity receives `403 PERMISSION_DENIED` with the names of the permissions before the simulator looks for the resource.

## Instances, clusters and app profiles

- `state` is `READY` because the simulator serves the requests to the tables. It does not mean that a node runs. `serveNodes` and the autoscaling configuration are stored as requested. The zones are those of `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.
- Creating and changing an instance or a cluster, and changing an app profile or a table, return an operation. The work ends in the same request, so the operation is `done` at once. The newest 500 can be read.
- A new instance has the app profile `default`: with one cluster it routes to it and allows single-row transactions, with more it routes to any cluster. It cannot be deleted. `checkAndMutateRow` and `readModifyWriteRow` need a profile with `allowTransactionalWrites`. Every profile reaches the same rows.
- The `etag` of an app profile changes with every update. An old one is refused with `409 ABORTED`.
- The last cluster, and a cluster that an app profile names, cannot be deleted. `ignoreWarnings` changes nothing, because the simulator has no safety checks.
- `deletionProtection` of a table refuses to delete the table, its column families and its instance. Rows can still be deleted.

## Rows

```json
{"rowKey": "dXNlciMx", "mutations": [{"setCell": {
  "familyName": "data", "columnQualifier": "bmFtZQ==", "timestampMicros": "-1", "value": "QWxpY2U="}}]}
```

- Row keys, qualifiers and values are bytes, written in base64. Rows are in the order of the bytes of their keys, and the cells of a column are newest first.
- `timestampMicros` is `-1` for the server time, `0` if it is absent, and otherwise a multiple of 1,000, because tables keep milliseconds.
- The mutations of one row are applied together or not at all. `mutateRows` gives each entry its own status. The mutations are `setCell`, `deleteFromColumn`, `deleteFromFamily` and `deleteFromRow`.
- `readRows`, `mutateRows` and `sampleRowKeys` stream their replies in gRPC. Here the answer is one JSON array of these replies; Google does not document the form for Bigtable. Each reply of `readRows` is one whole row.
- `readRows` takes `rowKeys`, `rowRanges`, `rowsLimit` and these [filters](https://docs.cloud.google.com/bigtable/docs/using-filters): `chain`, `interleave`, `condition`, `passAllFilter`, `blockAllFilter`, `stripValueTransformer`, the four regular expression filters, `columnRangeFilter`, `valueRangeFilter`, `timestampRangeFilter`, `cellsPerRowOffsetFilter`, `cellsPerRowLimitFilter` and `cellsPerColumnLimitFilter`. Expressions have the RE2 syntax of Go with `\C` for any byte, and must match the whole text.
- `sampleRowKeys` returns a key about every 1 MiB and then an empty key for the end of the table. The sizes count 128 bytes for each cell beside its content.

### Garbage collection

The [rules](https://docs.cloud.google.com/bigtable/docs/garbage-collection) `maxNumVersions`, `maxAge`, `union` and `intersection` are applied whenever a row is read or changed, so a cell that a rule selects is never returned. **Bigtable differs: it can return such cells for up to about a week, and its guide advises a filter in every read.** Test that filter against Bigtable itself. The next write to the row deletes the garbage; until then it counts as stored, and a looser rule shows it again.

## Limits

IDs, labels, row keys (4 KiB) and the depth of filters (20) have the documented [limits of Bigtable](https://docs.cloud.google.com/bigtable/quotas). A qualifier can have 16 KiB, which Bigtable recommends. These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Instances; clusters, app profiles and tables of an instance | 20; 20, 100, 100 |
| Column families of a table | 100 |
| One row | 5,000 cells and 4 MiB |
| All tables together | 32 MiB, with 128 bytes for each cell beside its content |
| Request body | 1 MiB for the Data API, 64 KiB for the Admin API |
| One request | 5,000 mutations, 1,000 entries, 2,000 row keys and ranges |
| Answer of `readRows` | 8 MiB. A larger one is refused with `429 RESOURCE_EXHAUSTED`; read it in parts |
| Filter, garbage collection rule | 32 KiB and 4 KiB of JSON. The work of a filter in one request is limited too |
| Page of a list | 100 |

## What is refused

A member that the simulator does not read is refused with `400 INVALID_ARGUMENT` and its path:

- Data API: the filters `sink`, `rowSampleFilter`, `applyLabelTransformer` and `valueBitmaskFilter`, the mutations `addToCell` and `mergeToCell`, `reversed`, `idempotency`, request statistics, and authorized and materialized views.
- Admin API: `encryptionConfig` (CMEK), tags, the in-memory tier, `dataBoostIsolationReadOnly`, `rowAffinity`, `initialSplits` (there are no tablets), aggregate families (`valueType`), `changeStreamConfig`, `automatedBackupPolicy`, `tieredStorageConfig` and `rowKeySchema`. The only views of a table are `NAME_ONLY` and `SCHEMA_VIEW`.

Every other method returns `501 UNIMPLEMENTED`: backups, `undelete`, IAM policies, consistency tokens, authorized, logical and materialized views, schema bundles, hot tablets, `instances.update`, `clusters.update`, SQL queries, change streams and `ping`.

## Console

Select **Google Cloud → Bigtable** as the project owner. The page creates and deletes instances and tables, shows clusters and app profiles, reads the first 50 rows with a key prefix, writes a cell as text and deletes a row. Other changes need the API. The [API reference](/_simulator/docs/gcp-bigtable.html) can send every request.
