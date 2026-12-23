# AWS Application Discovery Service

A team can import a server inventory from its local S3 bucket, query it, count it, export it to a ZIP archive and delete servers from it. With one start option the simulator also runs an [exercise collector](#exercise-collector), which adds the servers that an AWS Cloud Map service declares. The import and query operations are described in [AWS Migration Hub](aws-migration-hub.md), which shares the inventory. This page covers the other nine of the 14 served operations (28 are official). The rest answer HTTP 501 `UnknownOperationException`. This is part of [issue #226](https://github.com/susumutomita/TenkaCloudSimulator/issues/226).

The pinned model is botocore 1.41.6, `discovery` 2015-11-01, JSON 1.1. The inventory lives in the local home Region `us-east-1`; another Region answers `HomeRegionNotSetException` (`InvalidParameterException` for `BatchDeleteAgents`, which does not model it). AWS closed the service to new customers on November 7, 2025; existing customers continue to use it ([availability change](https://docs.aws.amazon.com/application-discovery/latest/userguide/application-discovery-service-availability-change.html)).

## Operations

Each operation checks its own action, `discovery:<Operation>`, on `*` before any lookup. The [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/discovery/discovery.json) lists no resource type for them. A denial answers `AuthorizationErrorException` with HTTP 400.

| Operation | Simulated behaviour |
| --- | --- |
| [GetDiscoverySummary](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_GetDiscoverySummary.html) | Counts the stored servers, applications, servers with an application, and agents by health. Active agents are the ones that collect, which only the exercise collector does. Connectors, AWS collectors and tagged servers are 0, because none can exist here. |
| [StartExportTask](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StartExportTask.html) | Writes the archive before it returns. `filters`, `startTime`, `endTime` and `preferences` are refused with `InvalidParameterException`: they select detailed agent data (processes, connections, performance) or EC2 recommendations, which do not exist here. AWS ignores the two times when no filter is sent. |
| [DescribeExportTasks](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_DescribeExportTasks.html) | Returns `SUCCEEDED` exports with their download URL, all of them or the given `exportIds`. `filters` is refused. |
| [StartBatchDeleteConfigurationTask](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StartBatchDeleteConfigurationTask.html) | Deletes up to 200 servers, imported or collected, before it returns, with their application memberships and Migration Hub associations. More IDs answer `LimitExceededException`. Applications, agents, import history and earlier exports stay. A collector that is `STARTED` finds a deleted server again, under a new ID, while its instance is registered. |
| [DescribeBatchDeleteConfigurationTask](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_DescribeBatchDeleteConfigurationTask.html) | Returns the `COMPLETED` task with the requested, deleted and failed IDs. An ID that names no server is in `failedConfigurations` with status code 404 (the simulator's choice). |
| [DescribeAgents](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_DescribeAgents.html) | Returns the exercise collectors and the reported agents. Filters: `agentId`, `hostName`, `version`, `health` and `collectionStatus` with the four documented conditions. |
| [StartDataCollectionByAgentIds](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StartDataCollectionByAgentIds.html), [StopDataCollectionByAgentIds](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_StopDataCollectionByAgentIds.html) | Record or withdraw the instruction and answer per agent. An unknown agent has `operationSucceeded` false and the description `Failed`. An agent that already had the instruction has `operationSucceeded` true, and the description says so. |
| [BatchDeleteAgents](https://docs.aws.amazon.com/application-discovery/latest/APIReference/API_BatchDeleteAgents.html) | Deletes 1 to 50 agents. A `HEALTHY`, `UNHEALTHY` or `RUNNING` agent needs `force`, otherwise its entry is `AGENT_IN_USE`; an unknown one is `NOT_FOUND`. The inventory stays. |

A repeated ID in one request is refused. An unknown agent, export or deletion task ID in a `Describe` request answers the operation's validation error, because the model has no not-found error for it.

## Export archive

`configurationsDownloadUrl` is an address of this simulator, not an Amazon S3 URL: AWS uses a bucket it manages, and the simulator does not create one in the team's account. Fetch it with the simulator's access token. The caller needs `discovery:DescribeExportTasks`, the permission that also returns the URL. The URL does not expire.

```
curl -H "X-Simulator-Token: $TOKEN" -o export.zip "$URL"
```

The archive holds three of the [documented files](https://docs.aws.amazon.com/application-discovery/latest/userguide/export-server-data.html): `<account>_Server.csv`, `<account>_Application.csv` and `<account>_ApplicationResourceAssociation.csv`. `<account>_NetworkInterface.csv` is added when a collected server has an address. AWS documents no column names, so the simulator uses the [configuration field names](https://docs.aws.amazon.com/application-discovery/latest/userguide/discovery-api-queries.html). The files for performance, tags, VMware and the import template are left out: the first three have no data here, and `ExternalId` of the source CSV is not exported. An archive never changes after its export. The latest 32 exports and the latest 32 deletion tasks are kept.

## Exercise collector

The team operator names one existing Cloud Map HTTP service by its ID when the simulator starts:

```
tenkacloud-simulator --state team.sqlite --discovery-cloud-map-service srv-0123456789abcdef
```

A worker of the simulator then registers as an agent and contacts Discovery every second. It is an explicit feature of this product, not the AWS Discovery Agent: it does not speak the protocol of the AWS agent, scans no host, measures nothing and opens no connection. It only reads what the registered instances of that service declare in the same team's database. Without the option no collector runs.

- **The service must exist at the first start that names it.** Its ID is generated, so a missing service can never appear later under that ID: the start stops with a message. The service must be in `us-east-1` of the database that `--state` names, so an in-memory database has none. The option takes one ID and is refused twice, empty, or with `--rds-owned-postgres-config`, which serves no AWS catalog. A service that an earlier start of the same database accepted may be gone: a participant can delete it, and this does not stop the next start. The simulator then starts and the agent is `UNHEALTHY` and `STOPPED`; name another service to collect again.
- **What an instance declares.** Its attribute `hostName` is the server name; `AWS_INSTANCE_IPV4` and `AWS_INSTANCE_IPV6` are its addresses. An instance without a valid name or without an address declares no server and is left out. Participants change and check the source with the normal [Cloud Map operations and permissions](cloud-map.md). Cloud Map accepts at most 100 instances per service.
- **Agent.** `hostName` is `<service ID>.cloud-map-collector.simulator`, `version` is `exercise-1`, and it has no network details. `lastHealthPingTime` is renewed every 15 seconds. A new agent is `HEALTHY` and `STOPPED`.
- **Start and stop.** An instruction is `START_SCHEDULED` or `STOP_SCHEDULED` until the worker received it. The change to `STARTED` (health `RUNNING`) and the collected servers are stored in one transaction. After a stop the worker reads nothing, so later changes of the source appear only after the next start.
- **Collected servers.** `ListConfigurations`, `DescribeConfigurations`, `GetDiscoverySummary`, the export and Migration Hub read them like imported ones. They also have `server.agentId`, `server.timeOfCreation` (the first collection) and, in `DescribeConfigurations`, `server.networkInterfaceInfo`. `ListConfigurations` filters by `server.agentId`.
- **Identity.** The name identifies a server, as in an import. Instances with one name are one server with several addresses, and a new name is a new server. An imported server gains the addresses of the instance that declares its name; when its import is deleted it stays as a collected server, without its applications. An import of a name that was already collected is refused, as for every name that exists.
- **No automatic deletion.** The collector never deletes a server, also when its instance is deregistered; use `StartBatchDeleteConfigurationTask`. At most 1000 collected servers are kept, including imported ones that the collector also found. A collection beyond that stores nothing and makes the agent `UNHEALTHY`.
- **Deleted agent.** `BatchDeleteAgents` with `force` keeps the servers. The running worker registers again within about a second under a new ID, `STOPPED`; the old ID accepts no instruction.
- **Errors.** While a collection fails, for example because the database cannot be written, nothing of it is stored, the agent is `UNHEALTHY` and the instruction stays `START_SCHEDULED`. After its service was deleted the agent is `UNHEALTHY` and `STOPPED`, and every start instruction is withdrawn. The reason is in the log of the simulator.
- **Restart.** A start that names the same service keeps the instruction. A start without the option or with another service shows the earlier agent as `SHUTDOWN` and `STOPPED` and withdraws its instruction. A service that was created again, also under the same name, has a new ID and gets a new, stopped agent.

## Reported agents

No operation of the API registers an agent; the AWS Discovery Agent does it from its host. The team operator can report a synthetic one through a control that is not an AWS API. A participant token, an operator acting as another identity and a console session are refused with 403.

```
curl -X POST -H "X-Simulator-Token: $OPERATOR_TOKEN" http://127.0.0.1:<port>/_simulator/v1/discovery/agents \
  -d '{"hostName":"web.example","ipAddress":"10.0.0.5","macAddress":"02:00:00:00:00:05","version":"2.0.0","health":"HEALTHY"}'
```

All five members are required and `health` is `HEALTHY`, `UNHEALTHY` or `SHUTDOWN`. The first report of a host registers its agent and returns `agentId`; a later one updates it. A host whose agent was deleted gets a new ID, as `BatchDeleteAgents` documents. At most 100 agents are kept.

Health is the reported one. An agent without a report for over an hour is `UNKNOWN` unless it reported `SHUTDOWN`, as the [user guide](https://docs.aws.amazon.com/application-discovery/latest/userguide/sort-data-collectors.html) defines both.

`collectionStatus` is `STOPPED`, or `START_SCHEDULED` after a start instruction. AWS changes it to `STARTED` when the agent begins to send data. A reported agent collects nothing, so it never becomes `STARTED` or `RUNNING` and adds no server to the inventory.

## Not done

- Process, connection and performance data, operating systems and MAC addresses. The exercise collector only knows declared names and addresses.
- Applications, tags, neighbours, the network graph and continuous export through the API.
- A console view of exports and deletion tasks. The console panel of the service shows the imports, the agents with a button that starts or stops their collection, and the collected servers with their addresses. Use an SDK or the API reference for the rest.
