# Google BigQuery

Issue [#389](https://github.com/susumutomita/TenkaCloudSimulator/issues/389). Datasets, tables and rows are stored in the team database, and query jobs really run over those rows. The simulator has its own parser and evaluator for a subset of the GoogleSQL `SELECT` statement, so no text of a caller becomes SQL of the SQLite database.

The endpoint is `/_simulator/providers/gcp/bigquery/v2/`. Names, members and errors follow `bigquery.v2`, revision 20260731, of `google-api-python-client` 2.199.0.

## Operations

| Method | Google IAM permission |
| --- | --- |
| [`datasets.insert`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/insert) | `bigquery.datasets.create` on the project |
| [`datasets.get`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/get), [`datasets.list`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/list) | `bigquery.datasets.get` |
| [`datasets.patch`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/patch) | `bigquery.datasets.update`, `bigquery.datasets.get` |
| [`datasets.delete`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/delete) | `bigquery.datasets.delete`, and `bigquery.tables.delete` with `deleteContents=true` |
| [`tables.insert`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/insert) | `bigquery.tables.create` on the dataset |
| [`tables.get`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/get) | `bigquery.tables.get` |
| [`tables.list`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/list) | `bigquery.tables.list` on the dataset |
| [`tables.patch`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/patch) | `bigquery.tables.update`, `bigquery.tables.get` |
| [`tables.delete`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tables/delete) | `bigquery.tables.delete` |
| [`tabledata.insertAll`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tabledata/insertAll) | `bigquery.tables.updateData`, `bigquery.tables.get`, `bigquery.datasets.get` |
| [`tabledata.list`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/tabledata/list) | `bigquery.tables.getData` |
| [`jobs.insert`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/jobs/insert) for a query, [`jobs.query`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/jobs/query) | `bigquery.jobs.create` on the project and `bigquery.tables.getData` on every table of the query |
| [`jobs.get`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/jobs/get), [`jobs.getQueryResults`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/jobs/getQueryResults) | `bigquery.jobs.get`; the creator of a job needs only `bigquery.jobs.create` |
| [`jobs.list`](https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/jobs/list) | None for own jobs |

The simulator does not evaluate Google IAM. The owner of the configured project holds every permission of it. Any other identity receives `403 accessDenied` with the name of the first missing permission, before the simulator looks for the resource, and so does a query that names a table of another project.

## Datasets, tables and rows

- A dataset has a location: `US` (the default), `EU`, `us-central1`, `us-east1`, `us-west1`, `europe-west1` or `asia-northeast1`. Datasets and tables also have `friendlyName`, `description` and `labels`. A patch is a JSON merge patch, and `If-Match` with an old `etag` returns `412`.
- A table needs a schema. Its columns are `NULLABLE` or `REQUIRED` and have the type `STRING`, `INTEGER` (`INT64`), `FLOAT` (`FLOAT64`), `BOOLEAN` (`BOOL`), `DATE` or `TIMESTAMP`. A [schema change](https://docs.cloud.google.com/bigquery/docs/managing-table-schemas) keeps every column, can add `NULLABLE` columns and can relax `REQUIRED`.
- `tabledata.insertAll` checks each value against its column and reports refused rows in `insertErrors`. Rows are readable at once: there is no streaming buffer. An `insertId` that the table received within the last minute is not stored again. A `TIMESTAMP` is given as text, for example `2026-01-31 09:00:00+09:00`.
- `numBytes` is the [logical size](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/data-types#data_type_sizes) of the stored values.
- The default form of a `TIMESTAMP` in a cell is seconds in a float, which can round microseconds. `formatOptions.useInt64Timestamp=true` returns exact microseconds.

## Queries

```sql
SELECT c.region, COUNT(*) AS orders, SUM(o.amount) AS total
FROM shop.orders AS o
LEFT JOIN shop.customers AS c ON o.customer = c.id
WHERE o.day >= '2026-01-01' AND o.state NOT IN ('cancelled', 'draft')
GROUP BY c.region
HAVING total > 100
ORDER BY total DESC
LIMIT 10
```

The [query syntax](https://docs.cloud.google.com/bigquery/docs/reference/standard-sql/query-syntax) that runs:

- One `SELECT` with expressions, aliases, `*` and `table.*`, `FROM` with `[INNER] JOIN` and `LEFT [OUTER] JOIN … ON`, `WHERE`, `GROUP BY` and `ORDER BY` with expressions, aliases or item numbers, `HAVING`, `ASC`, `DESC`, `NULLS FIRST`, `NULLS LAST`, `LIMIT` and `OFFSET`.
- Tables named `dataset.table`, `project.dataset.table` or, with `defaultDataset`, `table`, with or without backticks.
- `+ - * /`, `= != <> < <= > >=`, `AND`, `OR`, `NOT`, `[NOT] BETWEEN`, `[NOT] IN (list)`, `[NOT] LIKE`, `IS [NOT] NULL`, `IS [NOT] TRUE` and `IS [NOT] FALSE`.
- `COUNT(*)`, `COUNT`, `SUM` and `AVG` (with `DISTINCT` too), `MIN` and `MAX`.
- Number, string, `TRUE`, `FALSE`, `NULL`, `DATE '…'` and `TIMESTAMP '…'` literals and all three kinds of comments. A string literal beside a `DATE` or `TIMESTAMP` becomes one.

Without `FROM`, a query has only a `SELECT` list without aggregate functions, and `LIMIT`. A `SELECT` alias hides a column of the same name in `HAVING` and `ORDER BY`. There the argument of an aggregate function can name an alias only if it stands for a column: after `SUM(price) AS price`, `HAVING SUM(price) > 10` is refused, and `HAVING SUM(orders.price) > 10` reads the column.

Everything else is refused with the reason `invalidQuery` and its position: `SELECT DISTINCT`, subqueries, `WITH`, `UNION`, window functions, other functions, `CAST`, `CASE`, date arithmetic, other joins, query parameters, wildcard tables, `INFORMATION_SCHEMA`, scripts, DML and DDL. Legacy SQL is the default of the API, so a request sets `useLegacySql` to `false`, or the query begins with `#standardSQL`.

A query runs before the reply, so a stored job is always `DONE`. `jobs.insert` returns a refused query as a job with `status.errorResult`; `jobs.query` and `jobs.getQueryResults` return its error. `jobs.get` and `jobs.getQueryResults` without `location` find only jobs in `US` and `EU`. `timeoutMs`, `requestId`, `useQueryCache` and `jobCreationMode` are accepted without effect: the reply always waits for the end of the query, `cacheHit` is always `false`, and every result has a job.

`totalBytesProcessed` is what the simulator counted: the logical size of the columns that the query names, over all rows of its tables. It ignores the minimum charges and the storage format of BigQuery. A dry run returns the same number without a job. Slots and billed bytes are absent.

## Limits

| Item | Limit |
| --- | --- |
| Datasets, tables of a dataset, columns | 100, 100, 100 |
| Stored rows of a table | 10,000 and 4 MiB; 32 MiB in the project |
| Request body | 64 KiB; 1 MiB for `insertAll` |
| Statement | 16 KiB, 4 tables, 32 nested expressions, 100 output columns, 10 items each of `GROUP BY` and `ORDER BY` |
| One query | 8 MiB of stored rows read, 4,000,000 compared pairs and 50,000 rows of a join, 10,000 groups, 50,000,000 evaluation steps, 10 seconds |
| Result | 10,000 rows and 1 MiB |
| Stored jobs with their results | The newest 50 |

Queries take turns, one at a time. A query that has no turn within 10 seconds, or that runs or waits when the simulator stops, returns `503 backendError` and leaves no job. A query over a limit fails with `resourcesExceeded`, `responseTooLarge` or `timeout`.

## What is refused

A member or query parameter that the simulator does not read is refused with `400 invalid` and its name. This covers load, extract and copy jobs, `destinationTable` and dispositions, `BATCH` priority, `maximumBytesBilled`, sessions, views, external tables, partitioning, clustering, expiration, constraints, nested and repeated columns, encryption, dataset `access`, `selectedFields`, `templateSuffix` and nested `fields` masks. Other methods, including `datasets.update`, `datasets.undelete`, `tables.update`, `jobs.cancel`, `jobs.delete`, routines, models and row access policies, return `501`. `selfLink`, `access` and `user_email` are absent from replies.

## Console

**BigQuery** in the Google Cloud console has a query editor with the first 100 rows of the result, and an explorer with the tables of a dataset, their schemas and a preview of their rows. Datasets, tables and rows are created with the API or in the [API reference](/_simulator/docs/gcp-bigquery.html).
