# Azure Monitor Logs

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). A Log Analytics workspace has custom tables. Records go into them through a data collection rule and the Logs Ingestion API, and come out through queries in the Kusto Query Language (KQL). The simulator evaluates the queries itself. Everything is kept across a restart with `--state`.

**Send dummy records only.** They are stored without encryption in the SQLite state file of the simulator.

## Connect

1. Create these resources through [Azure Resource Manager](azure-catalog.md), in this order: a workspace (`Microsoft.OperationalInsights/workspaces`), a table (`workspaces/tables`) and a data collection rule (`Microsoft.Insights/dataCollectionRules`) in the region of the workspace.
2. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-monitor` for both the ingestion and the query API. The address in `properties.endpoints.logsIngestion` of a rule only has the form of one of Azure; nothing listens there.
3. Send the header `X-Simulator-Token` in every request. The ingestion API also needs `api-version=2023-01-01`.

The rule needs `kind: Direct`. This one stores a stream in the table `App_CL`:

```json
{
  "location": "eastus",
  "kind": "Direct",
  "properties": {
    "streamDeclarations": {
      "Custom-App": {"columns": [{"name": "Time", "type": "datetime"}, {"name": "Message", "type": "string"}]}
    },
    "destinations": {
      "logAnalytics": [{"name": "logs", "workspaceResourceId": "/subscriptions/…/workspaces/logs"}]
    },
    "dataFlows": [{
      "streams": ["Custom-App"],
      "destinations": ["logs"],
      "outputStream": "Custom-App_CL",
      "transformKql": "source | project TimeGenerated=Time, Message"
    }]
  }
}
```

The official clients take the address of the simulator as their endpoint. A policy adds the token in the place of a sign-in:

```python
from azure.core.pipeline.policies import SansIOHTTPPolicy
from azure.monitor.ingestion import LogsIngestionClient
from azure.monitor.query import LogsQueryClient


class LocalToken(SansIOHTTPPolicy):
    def on_request(self, request):
        request.http_request.headers['X-Simulator-Token'] = token


options = {
    'endpoint': 'http://127.0.0.1:4566/_simulator/providers/azure-monitor',
    'credential': object(),  # is not used
    'authentication_policy': LocalToken(),
}
LogsIngestionClient(**options).upload(rule.immutable_id, 'Custom-App', [{'Message': 'started'}])
LogsQueryClient(**options).query_workspace(workspace.customer_id, 'App_CL | count', timespan=None)
```

**The simulator checks no Microsoft Entra token and no role.** Only the configured Azure owner (`--cloud-storage-owner`) may call these APIs. Any other identity gets `403` before the simulator looks for the workspace or the rule, and a request without a valid access token gets `401`.

## Operations

The names are those of the official specifications of the [ingestion](https://github.com/Azure/azure-rest-api-specs/tree/8254fa29b6360b48084554122a7c49f6c4237d84/specification/monitor/data-plane/Ingestion/stable/2023-01-01) and the [query API](https://github.com/Azure/azure-rest-api-specs/tree/8254fa29b6360b48084554122a7c49f6c4237d84/specification/monitor/data-plane/OperationalInsights/stable/v1).

| Operations | Path |
| --- | --- |
| `Upload` | `POST /dataCollectionRules/{immutable ID}/streams/{stream}` |
| `Query_Get`, `Query_Execute` | `GET` and `POST /v1/workspaces/{customer ID}/query` |
| `Metadata_Get`, `Metadata_Post` | `GET` and `POST /v1/workspaces/{customer ID}/metadata` |

## Tables and records

- **Tables** have a name that ends with `_CL`, at most 500 columns, and the column `TimeGenerated` of the type `dateTime`. Columns can be added and removed later, but the type of a column cannot change. A query also shows the columns `TenantId`, with the customer ID of the workspace, and `Type`, with the name of the table.
- **A request** is a JSON array of objects, compressed with gzip or not. The members that the stream declares are converted to their types, and a value that cannot be converted is null. Members that the stream does not declare are dropped. The names of members have letter case.
- **A request is stored as a whole or not at all**, in all tables of the rule, and a query sees it at once. Azure needs some time for that.
- **`TimeGenerated`** is the time of arrival when a record has none, or one that is more than two days old or more than one day ahead, as in Azure.
- **Long values**: text over 64 KB is cut, as in Azure. A longer `dynamic` value becomes the start of its JSON text.
- **A GUID** is stored and queried as a string, as in Azure.
- **An array or an object** for a column of the type `string` is kept as its JSON text. This is the choice of the simulator.
- **Transformations** can use the operators `where`, `extend`, `project`, `project-away`, `project-rename`, `print` and `datatable`, and the functions of the Azure list that the simulator has. That list does not have `between`, `in~`, `has_any`, `has_all`, `hasprefix`, `hassuffix` and literals of the type `dynamic`, which are refused here. The rule is refused when its transformation is not valid, does not make the column `TimeGenerated`, or makes a column with another type than the table has. A column that the table does not have is not stored.

### Retention

A table follows the retention of its workspace, 30 days without a setting, until it gets `retentionInDays` (4 to 730) of its own. The value -1 goes back to that of the workspace. Older records are not shown. They are deleted with the next request that adds records, or at the next start. Deleting a table or a workspace deletes its records at once and for good. Long-term retention, search jobs and restore are refused.

## Queries

These parts of KQL work:

- **Sources**: a table, `print`, `range`, `datatable`, `union` (with `kind` and `withsource`), `let` for values and tables, `toscalar()` and `materialize()`.
- **Operators**: `where`, `project`, `project-away`, `project-keep`, `project-rename`, `extend`, `distinct`, `summarize … by`, `sort`, `top`, `take`, `count`, `union` and `join` with all kinds (`innerunique` is the default). `render` is accepted at the end and draws nothing.
- **Comparisons**: `==`, `!=`, `=~`, `!~`, `<`, `<=`, `>`, `>=`, `between`, `in`, `in~`, `has`, `has_any`, `has_all`, `hasprefix`, `hassuffix`, `contains`, `startswith`, `endswith`, `matches regex`, and the negated (`!has`) and case-sensitive (`has_cs`) forms that the language has.
- **Aggregations**: `count`, `countif`, `sum`, `sumif`, `avg`, `avgif`, `min`, `minif`, `max`, `maxif`, `dcount`, `dcountif`, `make_list`, `make_set`, `take_any`, `arg_max` and `arg_min`.
- **Functions**: the common ones for text, numbers, JSON, conversions, conditions, dates and times, such as `strcat`, `split`, `extract`, `replace_regex`, `parse_json`, `bin`, `iff`, `case`, `ago`, `startofday`, `datetime_diff` and `format_datetime`.

Everything else is refused with `400`, and the message has the line and the column. Among these are `parse`, `mv-expand`, `make-series`, `lookup`, `percentile`, `search`, `evaluate`, `externaldata`, functions in `let`, and the type `decimal`.

The parameter `timespan` limits `TimeGenerated` of every table, besides the conditions of the query. It is an ISO 8601 duration such as `P1D` or `PT1H`, or an interval such as `2026-01-01T00:00:00Z/P1D`. Years and months are refused.

The simulator chooses these behaviors, where the documentation of Azure leaves them open or the simulator differs:

- `dcount` is exact. In Azure it is an estimate.
- An overflow of a whole number is an error, and a division of whole numbers by zero is null.
- `summarize`, `distinct` and `join` do not take a `dynamic` value as a key. Convert it, for example with `tostring()`.
- The pattern of a regular expression must be a constant. `\d`, `\w`, `\s` and `\b` know ASCII characters only.
- A column of the type `dynamic` is returned as JSON text.
- `tostring()` writes a real number without an exponent from 0.0001 up to 1e15.
- Without `sort` or `top`, the order of the rows is not promised.

## Limits

Azure sets these limits: 1 MB for an ingestion request, 20 streams, 20 data flows and 10 workspaces for a rule, 15,360 characters for a transformation, 500 columns for a table, 45 characters for the name of a column of a table, and 1,024 characters for a name in a query.

These limits are the simulator's own:

| Item | Limit |
| --- | --- |
| Tables of a workspace, and rules of a resource group | 50 each |
| Records of a table | 100,000 and 16 MiB |
| Records of all tables | 64 MiB |
| What one request adds to the tables | 16 MiB |
| An ingestion request after decompression | 2 MiB |
| A request with a query | 256 KiB |
| Rows of a result | 10,000 and 16 MiB |
| Arrays and objects inside each other in a `dynamic` value | 100 levels |
| Length of a string that a query makes | 1 MiB |
| Time of a query, or of a transformation | 10 seconds, or the shorter `wait` of the header `Prefer` |
| Requests that compute at the same time | 2; the next one waits, for at most 10 seconds |

- A request that would fill a table gets `409` with the code `QuotaExceeded`. Azure has no such limit.
- A result over the limit is cut. It has the status `200` and the error `PartialError`, which the official client shows as a partial result.
- An ingestion request with a deeper `dynamic` value gets `400`, and nothing of it is stored.
- The simulator counts what a query reads, makes, compares and keeps. A query that needs too much gets `400` with the inner code `LimitExceeded`, and one that takes too long gets `504`. A request that has waited for 10 seconds gets `429`.

## What is different or refused

- There are no tables of Azure services, no agents, no data collection endpoints and no associations of rules. No other simulated service writes logs into a workspace.
- Only custom tables with the plan `Analytics` exist. The plans `Basic` and `Auxiliary` are refused.
- The daily cap of a workspace is stored and has no effect.
- A workspace with `publicNetworkAccessForIngestion` or `publicNetworkAccessForQuery` `Disabled` answers `403` to the API that it closes, because the simulator has no private link.
- Refused with `501`: batches, queries for a resource, queries over several workspaces, and the statistics and the visualization of a query.
- The specification does not list the codes of errors. Those of the ingestion API are the simulator's own.
- There is no console page for records and queries. The [API reference](/_simulator/docs/azure-data.html) lists the operations and sends requests. Tables and rules can be created in the console view of [Azure Resource Manager](azure-catalog.md).

## Test

`test/e2e/azure_monitor_logs.py` calls every operation, most of them through the official Python clients, with a restart and a second team.
