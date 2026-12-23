# AWS Application Discovery Service

A team can import a server inventory from its local S3 bucket, query it, count it, export it to a ZIP archive and delete servers from it. The import and query operations are described in [AWS Migration Hub](aws-migration-hub.md), which shares the inventory. This page covers the other nine of the 14 served operations (28 are official). The rest answer HTTP 501 `UnknownOperationException`. This is part of [issue #226](https://github.com/susumutomita/TenkaCloudSimulator/issues/226).

The pinned model is botocore 1.41.6, `discovery` 2015-11-01, JSON 1.1. The inventory lives in the local home Region `us-east-1`; another Region answers `HomeRegionNotSetException` (`InvalidParameterException` for `BatchDeleteAgents`, which does not model it). AWS closed the service to new customers on November 7, 2025; existing customers continue to use it ([availability change](https://docs.aws.amazon.com/application-discovery/latest/userguide/application-discovery-service-availability-change.html)).

## Operations

Each operation checks its own action, `discovery:<Operation>`, on `*` before any lookup. The [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/discovery/discovery.json) lists no resource type for them. A denial answers `AuthorizationErrorException` with HTTP 400.

| Operation | Simulated behaviour |
| --- | --- |
| [GetDiscoverySummary](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_GetDiscoverySummary.html) | Counts the stored servers, applications, servers with an application, and agents by health. Active agents, connectors, collectors and tagged servers are 0, because none can exist here. |
| [StartExportTask](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StartExportTask.html) | Writes the archive before it returns. `filters`, `startTime`, `endTime` and `preferences` are refused with `InvalidParameterException`: they select collected agent data or EC2 recommendations, which do not exist here. AWS ignores the two times when no filter is sent. |
| [DescribeExportTasks](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_DescribeExportTasks.html) | Returns `SUCCEEDED` exports with their download URL, all of them or the given `exportIds`. `filters` is refused. |
| [StartBatchDeleteConfigurationTask](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StartBatchDeleteConfigurationTask.html) | Deletes up to 200 servers before it returns, with their application memberships and Migration Hub associations. More IDs answer `LimitExceededException`. Applications, import history and earlier exports stay. |
| [DescribeBatchDeleteConfigurationTask](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_DescribeBatchDeleteConfigurationTask.html) | Returns the `COMPLETED` task with the requested, deleted and failed IDs. An ID that names no server is in `failedConfigurations` with status code 404 (the simulator's choice). |
| [DescribeAgents](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_DescribeAgents.html) | Returns the reported agents. Filters: `agentId`, `hostName`, `version`, `health` and `collectionStatus` with the four documented conditions. |
| [StartDataCollectionByAgentIds](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StartDataCollectionByAgentIds.html), [StopDataCollectionByAgentIds](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StopDataCollectionByAgentIds.html) | Record or withdraw the instruction and answer per agent. An unknown agent has `operationSucceeded` false and the description `Failed`. |
| [BatchDeleteAgents](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_BatchDeleteAgents.html) | Deletes 1 to 50 agents. A `HEALTHY` or `UNHEALTHY` agent needs `force`, otherwise its entry is `AGENT_IN_USE`; an unknown one is `NOT_FOUND`. The inventory stays. |

A repeated ID in one request is refused. An unknown agent, export or deletion task ID in a `Describe` request answers the operation's validation error, because the model has no not-found error for it.

## Export archive

`configurationsDownloadUrl` is an address of this simulator, not an Amazon S3 URL: AWS uses a bucket it manages, and the simulator does not create one in the team's account. Fetch it with the simulator's access token. The caller needs `discovery:DescribeExportTasks`, the permission that also returns the URL. The URL does not expire.

```
curl -H "X-Simulator-Token: $TOKEN" -o export.zip "$URL"
```

The archive holds three of the [documented files](https://docs.aws.amazon.com/application-discovery/latest/userguide/export-server-data.html): `<account>_Server.csv`, `<account>_Application.csv` and `<account>_ApplicationResourceAssociation.csv`. AWS documents no column names, so the simulator uses the [configuration field names](https://docs.aws.amazon.com/application-discovery/latest/userguide/discovery-api-queries.html). The files for network interfaces, performance, tags, VMware and the import template are left out: the first four have no data here, and `ExternalId` of the source CSV is not exported. An archive never changes after its export. The latest 32 exports and the latest 32 deletion tasks are kept.

## Agents

No operation of the API registers an agent; the AWS Discovery Agent does it from its host. The simulator runs no agent. The team operator reports a synthetic one through a control that is not an AWS API. A participant token, an operator acting as another identity and a console session are refused with 403.

```
curl -X POST -H "X-Simulator-Token: $OPERATOR_TOKEN" http://127.0.0.1:<port>/_simulator/v1/discovery/agents \
  -d '{"hostName":"web.example","ipAddress":"10.0.0.5","macAddress":"02:00:00:00:00:05","version":"2.0.0","health":"HEALTHY"}'
```

All five members are required and `health` is `HEALTHY`, `UNHEALTHY` or `SHUTDOWN`. The first report of a host registers its agent and returns `agentId`; a later one updates it. A host whose agent was deleted gets a new ID, as `BatchDeleteAgents` documents. At most 100 agents are kept.

Health is the reported one. An agent without a report for over an hour is `UNKNOWN` unless it reported `SHUTDOWN`, as the [user guide](https://docs.aws.amazon.com/application-discovery/latest/userguide/sort-data-collectors.html) defines both.

`collectionStatus` is `STOPPED`, or `START_SCHEDULED` after a start instruction. AWS changes it to `STARTED` when the agent begins to send data. Nothing collects data here, so it never becomes `STARTED`, no agent is `RUNNING`, and an agent adds no server to the inventory.

## Not done

- The exercise collector that reads one Cloud Map service, planned in the comment of 2026-11-29 on the issue. Without it no configuration comes from an agent.
- Applications, tags, neighbours, the network graph and continuous export through the API.
- A console view of agents, exports and deletion tasks. The console panel of the service shows imports only; use an SDK or the API reference.
