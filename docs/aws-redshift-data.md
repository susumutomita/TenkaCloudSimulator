# Amazon Redshift Data API

The Redshift Data API (`redshift-data`, JSON protocol, target prefix `RedshiftData`) runs SQL statements on provisioned clusters of the `redshift` model and on [Redshift Serverless workgroups](aws-redshift-serverless.md) of the `redshift-serverless` model. The simulator has no SQL engine and no warehouse. It evaluates one bounded statement form itself, stores the statement and its result in the team's SQLite database, and serves the statement lifecycle with the pinned botocore 1.41.6 shapes. Nothing leaves the process. [Using the Amazon Redshift Data API](https://docs.aws.amazon.com/redshift/latest/mgmt/data-api.html)

## Operations

| Operation | Local behaviour |
| --- | --- |
| ExecuteStatement | Requires ClusterIdentifier, Database and DbUser (a provisioned cluster with temporary credentials for a database user), or WorkgroupName (the name or ARN of a workgroup) and Database, without ClusterIdentifier and DbUser, to connect as the calling IAM identity. Refuses unsupported SQL, SecretArn, Parameters, SessionKeepAliveSeconds, SessionId, WithEvent true and ResultFormat CSV with `ValidationException` before anything is stored. A missing cluster or workgroup answers `ResourceNotFoundException` with ResourceId; a cluster that is not available or whose NodeType the Data API does not serve answers `ValidationException`. A ClientToken with control characters is refused like the other text members. The statement completes when it is submitted. [API_ExecuteStatement](https://docs.aws.amazon.com/redshift-data/latest/APIReference/API_ExecuteStatement.html) |
| DescribeStatement | Returns Id, ClusterIdentifier and DbUser or WorkgroupName, Database, QueryString, Status, Error, CreatedAt, UpdatedAt, HasResultSet, ResultRows, ResultSize (-1, not computed) and ResultFormat JSON. Duration, RedshiftPid, RedshiftQueryId, SecretArn, QueryParameters and SubStatements are not returned, and neither is the DbUser AWS derives from the IAM identity on a workgroup, because the simulator creates no database user. [API_DescribeStatement](https://docs.aws.amazon.com/redshift-data/latest/APIReference/API_DescribeStatement.html) |
| GetStatementResult | Returns the one result row, one ColumnMetadata entry per column and TotalNumRows 1. It issues no NextToken and refuses one. A failed statement has no result and answers `ValidationException`. [API_GetStatementResult](https://docs.aws.amazon.com/redshift-data/latest/APIReference/API_GetStatementResult.html) |
| CancelStatement | AWS cancels only a running query. No simulated statement is ever running, so it always answers `ValidationException` for a statement the caller can see. [API_CancelStatement](https://docs.aws.amazon.com/redshift-data/latest/APIReference/API_CancelStatement.html) |
| ListStatements | The caller's statements in the Region, newest first. Status defaults to FINISHED ("By default, only finished statements are shown.") and accepts ALL; StatementName is a case-sensitive prefix compared byte by byte, so prefixes of any characters match; ClusterIdentifier, WorkgroupName (a name or an ARN) and Database filter; WorkgroupName cannot be combined with ClusterIdentifier; RoleLevel false is refused. MaxResults is 0 to 100 (absent or 0 returns 100, a simulator choice). NextToken values are signed for the request and valid only in the process that issued them. [API_ListStatements](https://docs.aws.amazon.com/redshift-data/latest/APIReference/API_ListStatements.html) |

BatchExecuteStatement, GetStatementResultV2, DescribeTable, ListDatabases, ListSchemas, ListTables and every other official operation answer HTTP 501 `UnknownOperationException`.

## The supported statement

```
SELECT <integer literal in int4 range> [AS <identifier>] {, <integer literal> [AS <identifier>]} [;]
```

Keywords are case-insensitive. Whitespace is spaces, tabs and line breaks. An alias is an unquoted ASCII identifier (letters, digits, `_`, `$`, not starting with a digit or `$`) of at most 127 bytes and is folded to lowercase. Any word may follow AS, but an alias that is one of the Amazon Redshift reserved words (compared case-insensitively; START and CONNECT are not reserved) makes the statement FAILED with the simulator's message `syntax error at or near "word"`, because Redshift accepts reserved words only as delimited identifiers. [Reserved words](https://docs.aws.amazon.com/redshift/latest/dg/r_pg_keywords.html) A select list holds 1 to 1600 items (Redshift's documented columns-per-table quota, applied here as a simulator choice). FROM, WHERE, functions, strings, decimals, unary plus, `- 1`, comments, bare or quoted aliases, multiple statements and every other SQL are refused with `ValidationException`. Sql is at most 200 KB and may contain no control characters other than tab and line breaks.

The result is one row. Each column reports the members of the Data API documentation's GetStatementResult example for `SELECT 1`: `isCaseSensitive` false, `isCurrency` false, `isSigned` true, `label` and `name` `?column?` (or the alias), `nullable` 1, `precision` 10, `scale` 0, `schemaName` and `tableName` empty, `typeName` `int4` and `length` 0. Each value is a `longValue`.

A simulated cluster has exactly one database (its DBName, default `dev`) and one user (its MasterUsername). A workgroup has one database (the dbName of its namespace) and no database user to compare. A statement whose Database or DbUser names anything else is stored as FAILED with the simulator's message `database "name" does not exist` or `user "name" does not exist` (checked before a reserved-word alias, since the connection comes first), with HasResultSet false and ResultRows -1. No statement is ever SUBMITTED, PICKED, STARTED or ABORTED, so the documented limit of 1000 active statements per cluster cannot be reached.

## Clusters

CreateCluster of the `redshift` model returns ClusterStatus `creating`. Every later read reports `available` once one second has passed since ClusterCreateTime; the delay is a simulator choice and is evaluated on read against the engine clock, with no background work. A cluster stored by an earlier release (which kept every cluster `creating`) is read the same way, and its stored row is not rewritten. An available cluster still has no endpoint, address, port or node. ExecuteStatement runs only on the provisioned node types the Data API documentation lists: rg.large, rg.xlarge, rg.4xlarge, rg.12xlarge, ra3.large, ra3.xlplus, ra3.4xlarge and ra3.16xlarge (exact, case-sensitive match). Any other NodeType, such as dc2.large, answers `ValidationException`; the documentation gives no error text, so the message is the simulator's. CreateCluster itself still stores any NodeType.

## Authorization and isolation

ExecuteStatement checks `redshift-data:ExecuteStatement` on `arn:aws:redshift:<region>:<account>:cluster:<ClusterIdentifier>` (the service authorization reference lists the cluster and workgroup resource types for it) and `redshift:GetClusterCredentials` on `arn:aws:redshift:<region>:<account>:dbuser:<ClusterIdentifier>/<DbUser>`, because the ExecuteStatement documentation requires permission to call that operation when connecting as a database user. The reference lists no dependent action, so the second check follows the API documentation's text. On a workgroup it checks `redshift-data:ExecuteStatement` and, for the same reason, `redshift-serverless:GetCredentials` on `arn:aws:redshift-serverless:<region>:<account>:workgroup/<workgroupId>`. DescribeStatement, GetStatementResult, CancelStatement and ListStatements check their own action on `*`; the reference lists no resource type for them. Authorization happens before any cluster or statement is read. A workgroup name is first resolved to the ARN that contains its generated ID (a name that matches nothing is checked as `workgroup/<name>`), and a denied call answers `AccessDeniedException` without naming that ARN. AccessDeniedException is HTTP 403, as the Data API Common Errors page lists. [Service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/redshift-data/redshift-data.json) · [Common errors](https://docs.aws.amazon.com/redshift-data/latest/APIReference/CommonErrors.html)

AWS lets users with the same IAM role as the runner act on a statement. The simulator's callers are principals without IAM sessions, so a statement is visible only to the principal that ran it, in the Region where it ran. Another principal, another Region, an unknown Id and a batch sub-statement Id (`<id>:<n>`) all answer `ResourceNotFoundException` with ResourceId. Each team has its own process, database and token, so teams never see each other's statements.

## Limits and time

| Limit | Value | Source |
| --- | --- | --- |
| Statement retention | 24 hours; afterwards Describe, GetStatementResult and Cancel answer not found and ListStatements omits it. The next ExecuteStatement in the Region deletes expired rows. | Documented ("The maximum retention time for query results is 24 hours.") |
| Client token | A ClientToken repeated by the same principal within 8 hours returns the original statement; with different parameters it answers `ValidationException` (a simulator choice). After 8 hours the token starts a new statement. | Documented ("The maximum retention time for a client token ... is 8 hours.") |
| SQL size | 200 KB | Documented ("The maximum query statement size is 200 KB.") |
| Result size | One row of at most 1600 int4 values, far below the documented 500 MB and 64 KB per row. | Documented limits; the grammar bounds the result |
| Stored statements | At most 32 MiB (33,554,432 bytes) of statement text, statement names, results and error messages per Region across all callers of the team. ExecuteStatement that would exceed it answers `ValidationException` and stores nothing; a ClientToken replay stores nothing and is still answered. Expired statements are deleted first, so the budget frees as statements pass the 24-hour retention. | Simulator choice that bounds the team's database |
| TPS quotas | Not enforced. | Amazon Redshift quotas, "Quotas for Amazon Redshift Data API" |

Statements are rows of `aws_redshift_data_statements` and survive a restart.

## Console

Open **AWS service catalog** and select **Amazon Redshift Data API**. The panel lists every statement of the last 24 hours through ListStatements (following NextToken), runs a statement with ExecuteStatement, and shows the selected statement's DescribeStatement details and GetStatementResult rows. Selecting another statement aborts the load of the previous one. The panel's form names a cluster; run a statement on a workgroup from an SDK, the AWS CLI or the API reference, and the panel lists it with its result.

## Tests

- `go test -run 'TestRedshiftData|TestRedshiftCluster|TestRedshiftServerless' ./internal/aws/catalog/`: wire shapes, grammar, refusals without side effects, FAILED statements, ownership and Region isolation, retention, client tokens, concurrency, IAM allow and deny, pagination, 501 operations, restart and clusters stored by the previous release.
- `test/e2e/catalog_fixtures/redshift-data.json` (run by `test/e2e/aws_catalog_fixtures.py`): the SDK lifecycle against the built binary, a second team and a restart.
- `test/e2e/redshift_data_statements.py`: the SDK and the console panel in Chromium across a restart. No CI step runs it; it was run by hand.
- `node --test tools/console/test/redshift-data.test.mjs`: console helpers.
- `formal/RedshiftDataStatements.tla`: a finite model of availability, authorization, refusal frames, results, ownership, retention and client tokens. It models a cluster, not a workgroup, and is not a proof of the implementation.
