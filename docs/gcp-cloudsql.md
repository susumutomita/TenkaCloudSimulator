# Google Cloud SQL

Issue [#341](https://github.com/susumutomita/TenkaCloudSimulator/issues/341). The Cloud SQL Admin API v1 keeps the configuration of MySQL and PostgreSQL instances with their requested databases, users and backups. The simulator has no database server, so nothing here can be connected to.

The endpoint is `/_simulator/providers/gcp/sqladmin/v1/`. Names and members follow `sqladmin.v1`, revision 20260722, of `google-api-python-client` 2.199.0.

## What the states mean

An instance stays [`PENDING_CREATE`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/instances#SqlInstanceState) and never becomes `RUNNABLE`. What needs a database server is recorded, and its operation waits:

| Request | Result |
| --- | --- |
| Create an instance, a database or a user | Stored as requested. The operation stays [`PENDING`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/operations#SqlOperationStatus) with an `apiWarning` that gives the reason |
| Request a backup | The run stays `ENQUEUED` and its operation `PENDING`. No data is saved |
| Change the configuration of an instance | Carried out on the stored configuration. The operation is `DONE`, with an `apiWarning` that no server took the change |
| Delete any of these | Carried out. The operation is `DONE`, and the operation that waited for the target ends with the error code `WITHDRAWN`, which is the simulator's own |

A client that waits for the end of a create operation therefore waits until its own timeout. Cloud SQL differs in two ways: it runs [one operation of an instance at a time](https://docs.cloud.google.com/sql/docs/troubleshooting), and it accepts databases, users, backups and changes only when the instance runs.

No IP address, server certificate or service account is returned, because none exists.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`instances.insert`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/instances/insert) | `cloudsql.instances.create` |
| [`instances.get`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/instances/get) | `cloudsql.instances.get` |
| [`instances.list`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/instances/list) | `cloudsql.instances.list` |
| [`instances.patch`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/instances/patch) | `cloudsql.instances.get`, `cloudsql.instances.update` |
| [`instances.delete`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/instances/delete) | `cloudsql.instances.delete` |
| [`databases.insert`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/databases/insert), [`get`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/databases/get), [`list`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/databases/list), [`delete`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/databases/delete) | `cloudsql.databases.create`, `get`, `list`, `delete` |
| [`users.insert`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/users/insert), [`get`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/users/get), [`list`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/users/list), [`delete`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/users/delete) | `cloudsql.users.create`, `get`, `list`, `delete` |
| [`backupRuns.insert`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/backupRuns/insert), [`get`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/backupRuns/get), [`list`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/backupRuns/list), [`delete`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/backupRuns/delete) | `cloudsql.backupRuns.create`, `get`, `list`, `delete` |
| [`operations.get`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/operations/get) | `cloudsql.instances.get` |
| [`operations.list`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/operations/list), also of one `instance` | `cloudsql.instances.get` or `cloudsql.instances.list` |
| [`flags.list`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/flags/list), [`tiers.list`](https://docs.cloud.google.com/sql/docs/postgres/admin-api/rest/v1/tiers/list) | None |

The permissions are those that the [Cloud SQL permission reference](https://docs.cloud.google.com/sql/docs/postgres/iam-permissions) lists for the methods, with these exceptions. It names the `cloudsql.backupRuns` permissions for the `backups` methods, says that tiers need none only for the `gcloud` command, and has no line for `users.get`; `cloudsql.users.get` is in the [IAM reference of Cloud SQL](https://docs.cloud.google.com/iam/docs/roles-permissions/cloudsql), which does not name the method. The simulator does not evaluate Google IAM. The owner of the configured project can use every method, and any other identity receives `403 notAuthorized` with the names of the permissions before the simulator looks for the instance. `flags.list` is open to every authenticated identity, and so is `tiers.list` for the configured project.

## Create and change an instance

```json
{"name": "orders", "databaseVersion": "POSTGRES_15", "settings": {"tier": "db-custom-1-3840"}}
```

- The regions are `us-central1` (the default), `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.
- The versions are MySQL 5.6, 5.7, 8.0, 8.4 and 9.7, and PostgreSQL 9.6 and 10 to 18. `databaseVersion` is required.
- Without an `edition`, PostgreSQL 16 and MySQL 8.4 and later get `ENTERPRISE_PLUS`, and older versions `ENTERPRISE`. The [machine type](https://docs.cloud.google.com/sql/docs/postgres/machine-series-overview) must belong to the edition: `db-perf-optimized-N-CPUS` for Enterprise Plus, and `db-f1-micro`, `db-g1-small` or `db-custom-CPUS-MEMORY` for Enterprise.
- `settings` also reads the disk type, size and automatic growth, `availabilityType`, `activationPolicy`, `deletionProtectionEnabled`, `backupConfiguration`, `ipConfiguration`, `locationPreference`, `maintenanceWindow`, `databaseFlags` and `userLabels`, with the documented [instance settings](https://docs.cloud.google.com/sql/docs/postgres/instance-settings). Automated backups are off unless the request sets them, and none ever runs.
- `databaseFlags` takes the flags that `flags.list` returns: 25 for PostgreSQL and 23 for MySQL, a part of the documented [PostgreSQL](https://docs.cloud.google.com/sql/docs/postgres/flags) and [MySQL](https://docs.cloud.google.com/sql/docs/mysql/flags) flags.
- `privateNetwork` must be a VPC network in the [Compute Engine catalog](gcp-catalog.md) of the simulator. The private services connection that Cloud SQL needs is not checked, and the network can still be deleted.
- `instances.patch` merges objects and labels, replaces lists, and removes a member that is `null`. The name, region, version and disk type cannot change, the disk can only grow, and a private network cannot be removed. A `settingsVersion` that is not the current one is refused with `412`.

## Passwords

`rootPassword` and the `password` of a user are checked and dropped while the request is decoded. They are not stored, not even as a hash, and never returned or logged.

A MySQL user needs a `host`, and a PostgreSQL user has none. The databases and users that a server creates itself, such as `postgres` and `root`, are neither listed nor accepted.

## Limits

| Item | Limit |
| --- | --- |
| Instances | 50 |
| Databases, users and backup runs of an instance | 100 of each |
| Request body | 64 KiB |
| Authorized networks and labels of an instance | 100, 50 |
| Page of a list | 100, newest first |
| Kept operations | The newest 1,000, and every one that waits |

## What is refused

A member that the simulator does not read is refused with `400 invalid` and its path, for example `instance.settings.dataCacheConfig`. The query parameters `filter`, `location` and those of a final backup are refused too. The API reference does not list the reasons of its errors, so the `reason` texts are not confirmed against Cloud SQL.

Every other method returns `501`:

- `instances.restart`, `failover`, `clone`, `import`, `export`, `executeSql`, `restoreBackup`, replicas and the other actions need a running server.
- `sslCerts` would certify nothing, because no server checks a certificate.
- `instances.update`, `databases.patch` and `update`, `users.update`, `operations.cancel`, `backups` and `connect` are not implemented.

SQL Server, IAM database users, read pools, external servers and the `v1beta4` paths are not supported. The [owned PostgreSQL workload of Amazon RDS](design/rds-owned-workload.md) is not connected to Cloud SQL: it runs a fixed read-only query for one RDS instance and has no entrance for the statements that databases, users and backups need.

## Console

Select **Google Cloud → Cloud SQL** as the project owner. The page lists and creates instances, and shows the settings, databases, users and operations of one. Databases and users can be added and deleted there. The page does not refresh by itself; choose **Refresh**. The [API reference](/_simulator/docs/gcp-cloudsql.html) can send every request above.
