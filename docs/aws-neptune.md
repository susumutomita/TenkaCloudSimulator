# Amazon Neptune

Amazon Neptune has two APIs. Neptune Analytics (the `neptune-graph` API, rest-json, signing name `neptune-graph`, version 2023-11-29) is served natively: graphs, graph snapshots, tags, and an openCypher subset evaluated over graph data the simulator stores in SQLite. Neptune Database DB clusters and DB instances use the RDS Query API (`neptune` SDK client, signing name `rds`) and stay configuration records of the RDS specification, as [the RDS limits](aws-catalog-services.md) describe: no Neptune Database cluster runs, no DB cluster snapshot exists and the `neptunedata` data plane is not served.

Sources read for this contract: the official `neptune-graph` model of the pinned botocore 1.41.6 (operations, members, patterns, ranges, enumerations, errors with their HTTP status, and its documentation strings), its waiters and paginators, the AWS service authorization reference for `neptune-graph` (`https://servicereference.us-east-1.amazonaws.com/v1/neptune-graph/neptune-graph.json`), and these pages of the Neptune Analytics documentation as they read on 2026-12-11: the API reference pages of CreateGraph, DeleteGraph, ResetGraph, UpdateGraph, ListGraphs, ListGraphSnapshots, CreateGraphSnapshot, RestoreGraphFromSnapshot, ExecuteQuery and GetGraphSummary; the user guide pages "Limits for Neptune Analytics", "Which settings apply to both graph types?", "Create an empty Neptune graph", "Stopping a Neptune Analytics graph", "Starting a Neptune Analytics graph", "Deleting a Neptune Analytics graph", "Modifying a Neptune Analytics graph", "Graph snapshots" and its creating, restoring and deleting pages, "ExecuteQuery", "IAM role mappings", "Exceptions", "GraphSummary" and "Neptune Analytics openCypher data model"; the AWS CLI reference of `create-graph`; and the CloudFormation reference of `AWS::NeptuneGraph::Graph`. The current documentation describes `computeConfiguration` and Neptune Graph Sessions, which the pinned model does not have; the simulator follows the pinned model and serves provisioned graphs only.

## Operations

| Area | Operations | IAM action and resource |
| --- | --- | --- |
| Graphs | CreateGraph, GetGraph, ListGraphs, UpdateGraph, DeleteGraph, StartGraph, StopGraph, ResetGraph | the operation's own action on the graph ARN (`arn:aws:neptune-graph:<region>:<account>:graph/<id>`); ListGraphs on `arn:aws:neptune-graph:<region>:<account>:graph/*`; CreateGraph with tags also `TagResource` on the new graph |
| Snapshots | CreateGraphSnapshot, GetGraphSnapshot, ListGraphSnapshots, DeleteGraphSnapshot, RestoreGraphFromSnapshot | CreateGraphSnapshot on the graph and the new snapshot (`graph-snapshot/<id>`); RestoreGraphFromSnapshot on the snapshot and the new graph; with tags also `TagResource` on the new resource; ListGraphSnapshots on `arn:aws:neptune-graph:<region>:<account>:graph-snapshot/*` |
| Data | ExecuteQuery, GetGraphSummary | `ReadDataViaQuery` for MATCH, `WriteDataViaQuery` for CREATE or SET, `DeleteDataViaQuery` for DELETE; the "IAM role mappings" page names only these three actions, so this mapping from clauses to actions (MATCH with DELETE needs both Read and Delete) is the simulator's reading; `GetGraphSummary` |
| Tags | TagResource, UntagResource, ListTagsForResource | the operation's own action on the graph or snapshot ARN |

Every action is evaluated before anything is read, so a denied caller gets `AccessDeniedException` (HTTP 403) whether or not the graph or snapshot exists, and a refused call changes nothing. Condition keys such as `neptune-graph:PublicConnectivity` and `aws:RequestTag` are not evaluated.

ListQueries, GetQuery and CancelQuery answer HTTP 501 `UnknownOperationException` because every query runs synchronously inside its request and is never listed. CreateGraphUsingImportTask, StartImportTask, GetImportTask, ListImportTasks, CancelImportTask, StartExportTask, GetExportTask, ListExportTasks, CancelExportTask and the private graph endpoint operations answer HTTP 501 too: they need Amazon S3 import and export formats or a VPC endpoint that the simulator does not provide.

ExecuteQuery and GetGraphSummary carry the data API host prefix `{graphIdentifier}.` in the model. SDK clients must disable host-prefix injection (`botocore.config.Config(inject_host_prefix=False)`) so the request reaches the loopback endpoint; the graph identifier still travels in the `graphIdentifier` header.

## Graphs

| Member | Rule |
| --- | --- |
| graphName, snapshotName | 1 to 63 lowercase letters, digits and single hyphens, starting with a letter and not ending with a hyphen (API reference); a graph name cannot start with `g-` and a snapshot name with `gs-` (model pattern). Unique per Region; a repeated name is refused with `ConflictException`. |
| provisionedMemory | 16 to 24576 m-NCUs (model range); stored and returned, no memory is reserved. |
| replicaCount | 0 to 2, default 1 (model documentation, CLI and CloudFormation references); stored only. |
| publicConnectivity | default false (CloudFormation reference); stored only, no endpoint is created. |
| deletionProtection | default true, as the console turns it on by default ("Which settings apply to both graph types?"); the API reference states no default. |
| vectorSearchConfiguration.dimension | 1 to 65536 (model range; the documentation string says 65,535); stored only, no vector index exists. |
| kmsKeyIdentifier | refused with `ValidationException`: the simulator encrypts nothing. |

Responses never contain `endpoint`, `buildNumber`, `statusReason` or `kmsKeyIdentifier`, because none of them exists. At most 10 graphs and 50 graph snapshots exist per Region and account, the default quotas of the "Limits for Neptune Analytics" page; a further one is refused with `ServiceQuotaExceededException` (HTTP 402, as modeled). Graph and snapshot identifiers are `g-` and `gs-` followed by 10 lowercase letters and digits.

### Lifecycle

The status is evaluated against the engine clock when a request arrives; no background work runs. Every asynchronous step takes a fixed 2 seconds, a simulator choice because AWS documents no duration (creation "can take up to 20 minutes").

| Operation | Needs | Then | Source |
| --- | --- | --- | --- |
| CreateGraph, RestoreGraphFromSnapshot | | CREATING, then AVAILABLE | API reference |
| StopGraph | AVAILABLE | STOPPING, then STOPPED | "Stopping a Neptune Analytics graph" |
| StartGraph | STOPPED | STARTING, then AVAILABLE | "Starting a Neptune Analytics graph" |
| UpdateGraph | AVAILABLE | UPDATING, then AVAILABLE when provisionedMemory or publicConnectivity changes; a deletionProtection change applies at once | simulator rule |
| ResetGraph | AVAILABLE | RESETTING, then AVAILABLE; the data is emptied | simulator rule for the state |
| CreateGraphSnapshot | AVAILABLE | the graph is SNAPSHOTTING and the snapshot CREATING, both for 2 seconds | simulator rule for the state |
| DeleteGraph | AVAILABLE or STOPPED, deletionProtection false | answers DELETING and removes the graph | simulator rule for the state |
| DeleteGraphSnapshot, RestoreGraphFromSnapshot | an AVAILABLE snapshot | | simulator rule |

An operation in any other state is refused with `ConflictException`. DeleteGraph on a protected graph is refused with `ValidationException` reason `CONSTRAINT_VIOLATION`. FAILED and IMPORTING never occur. A deleted graph or snapshot is removed at once, so the official `GraphDeleted` and `GraphSnapshotDeleted` waiters succeed on their first read. DeleteGraph and ResetGraph with `skipSnapshot` false are refused with `ValidationException` reason `UNSUPPORTED_OPERATION`: AWS does not document the name of the final snapshot, so take one with CreateGraphSnapshot first.

## Snapshots

CreateGraphSnapshot copies the graph's data at the moment of the request; later writes do not reach the snapshot. The snapshot keeps the graph's provisionedMemory and vectorSearchConfiguration and outlives the graph. RestoreGraphFromSnapshot creates a new graph with the snapshot's data and `sourceSnapshotId`; its provisionedMemory defaults to the snapshot's (a simulator choice, AWS documents no default) and replicaCount, publicConnectivity and deletionProtection take the defaults above. ListGraphs and ListGraphSnapshots return 10 items per page when maxResults is omitted (the simulator's page size; AWS documents none) and a `nextToken` that is valid only for the same operation, Region and filter. The `graphIdentifier` filter of ListGraphSnapshots matches the source graph without checking that it still exists.

## openCypher subset

ExecuteQuery accepts `language` `OPEN_CYPHER` and runs one query synchronously over the stored data while the graph is AVAILABLE or SNAPSHOTTING. In any other state it is refused with `ValidationException` reason `BAD_REQUEST`; this is the simulator's choice, because AWS does not document the answer. A graph identifier that does not exist is refused with `ValidationException`, because the pinned ExecuteQuery model declares no `ResourceNotFoundException`; GetGraphSummary answers `ResourceNotFoundException`. This differs from the user guide's openCypher "Exceptions" page, which lists a query-side `ResourceNotFoundException` (HTTP 404, "Requested resource is not available"); the simulator follows the API model so that SDK clients get only modeled errors.

```
query   := [MATCH pattern {, pattern} [WHERE condition]]
           [CREATE pattern {, pattern} | SET var.key = value {, ...} | [DETACH] DELETE var {, var}]
           [RETURN item {, item} [ORDER BY column [ASC|DESC] {, ...}] [SKIP n] [LIMIT n]] [;]
pattern := node {(-[rel]-> | <-[rel]-) node}
node    := ( [var] {:Label} [{key: value, ...}] )
rel     := [ [var] [:TYPE] [{key: value, ...}] ]
value   := 'string' | "string" | integer | float | true | false | null | $parameter
item    := * | var | var.key | count(*) | count(var) | count(var.key)   with an optional AS alias
condition uses =, <>, <, <=, >, >=, IS NULL, IS NOT NULL, AND, OR, NOT and parentheses
```

A query needs RETURN, CREATE, SET or DELETE. Semantics follow openCypher: three-valued logic with null, numbers compared by value, relationships used at most once per MATCH, a created relationship has exactly one type, a node with relationships needs DETACH DELETE (otherwise `CONSTRAINT_VIOLATION`), SET to null removes a property, ORDER BY sorts nulls last when ascending. As the openCypher data model page documents, a vertex exists only while it has a label, a property or a relationship: `CREATE (n)` stores nothing. Node and relationship identifiers are generated UUIDs; `~id` and every other key starting with `~` are refused. Results use the documented form `{"results":[...]}` with nodes as `~id`, `~entityType`, `~labels`, `~properties` and relationships as `~id`, `~entityType`, `~start`, `~end`, `~type`, `~properties`, and column names are the item text or its alias.

Property values are strings, integers, floats and booleans. Parameters are a JSON object; numbers without a fraction or exponent are read exactly as 64-bit integers, others as 64-bit floats, and a number outside those ranges is refused with reason `ILLEGAL_ARGUMENT`, and lists and maps are refused where they are used. RETURN returns either only count items or none (no grouping), ORDER BY names returned columns, and SKIP and LIMIT take integer literals. Everything else — OPTIONAL MATCH, MERGE, WITH, UNWIND, CALL and the algorithms, REMOVE, functions, expressions, variable-length and undirected patterns, named paths, label changes, lists and maps — is refused with `ValidationException` reason `UNSUPPORTED_OPERATION`, and a syntax error with reason `MALFORMED_QUERY`, before the graph is read. A refused or failed query changes nothing.

`explainMode` and `planCache` `ENABLED` are refused with reason `UNSUPPORTED_OPERATION` (there is no planner or plan cache); `planCache` `AUTO` and `DISABLED` change nothing. `queryTimeoutMilliseconds` bounds the evaluation; an expired query is refused with `UnprocessableException` reason `QUERY_TIMEOUT`.

Simulator limits, none documented by AWS: a query is at most 65536 bytes (`ValidationException` reason `QUERY_TOO_LARGE`); a graph holds at most 5000 nodes, 10000 relationships and 4 MiB of stored data (`UnprocessableException` reason `STORAGE_LIMIT_EXCEEDED`); a query builds at most 10000 rows and a 16 MiB result (reason `INTERNAL_LIMIT_EXCEEDED`). A request body is at most 256 KiB, so a single string is shorter than the documented 1,048,062-byte maximum.

GetGraphSummary computes the BASIC or DETAILED summary from the stored data when it is called; `version` is `v1` and `lastStatisticsComputationTime` is that moment.

## Tags

Tag keys follow the model pattern `[a-zA-Z+-=._:/]+` without the `aws:` prefix (the model's look-ahead is checked by the simulator), values are at most 256 characters without NUL, and a graph or snapshot holds at most 50 tags (`ValidationException` beyond). A resource ARN of another Region or account, or one that names no graph or snapshot, is `ResourceNotFoundException` and nothing is read or changed.

## Console and checks

The AWS catalog console has a Neptune Analytics panel: it pages through graphs with `nextToken`, creates graphs, stops, starts, resets and deletes them, toggles deletion protection, lists, creates, restores and deletes snapshots, and runs openCypher queries. The boto3 fixture `test/e2e/catalog_fixtures/neptune-graph.json` runs in `test/e2e/aws_catalog_fixtures.py`; `test/e2e/neptune_graph.py` drives the SDK, a denied participant, the console query and a restart against the built binary and is run by hand, not by CI. The finite model `formal/NeptuneGraphLifecycle.tla` checks the quotas, the stop and start transitions, writes only on a running graph, deletion protection, point-in-time snapshots, restores and refused writes; it abstracts the data and the query language.

## End of support

None of the pages read above announces an end of support or a deprecation of provisioned graphs or of a member the simulator serves; a separate end-of-support page for Neptune Analytics was not looked for.
