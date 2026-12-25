"""Azure Monitor Logs through the official azure-monitor-ingestion and azure-monitor-query clients.

Every served operation is called on the built simulator: records go through a
data collection rule into tables and come back through Kusto queries. The
refusals, a restart, a second team and the deletion of a table are checked too.
"""
from datetime import datetime, timedelta, timezone
import gzip
import io
import json

from azure.core.rest import HttpRequest
from azure.monitor.ingestion import LogsIngestionClient
from azure.monitor.query import LogsQueryClient, LogsQueryStatus

from azure_catalog_fixtures import DummyCredential, LocalToken, SUBSCRIPTION, client as management
from azure_data import GROUP, outsider, refused, teams

STREAM = 'Custom-Raw'


def connect(kind, team, token=None):
    """The official client. The simulator's token takes the place of the sign-in."""
    options = {'endpoint': team.endpoint + '/_simulator/providers/azure-monitor', 'credential': DummyCredential()}
    return kind(**options, authentication_policy=LocalToken(team, token or team.token, set()), retry_total=0)


def columns(**types):
    return [{'name': name, 'type': kind} for name, kind in types.items()]


def table(team, name, **types):
    body = {'properties': {'schema': {'name': name, 'columns': columns(TimeGenerated='dateTime', **types)}}}
    return management(team, 'loganalytics').tables.begin_create_or_update(GROUP, 'logs', name, body).result()


def prepare(team):
    """A workspace, two tables, and a rule that splits a stream over them."""
    workspace = management(team, 'loganalytics').workspaces.begin_create_or_update(GROUP, 'logs', {'location': 'eastus'}).result()
    table(team, 'Requests_CL', Path='string', Status='int', Took='real', Tags='dynamic')
    table(team, 'Errors_CL', Path='string', Text='string')
    flow = {'streams': [STREAM], 'destinations': ['logs']}
    rule = management(team, 'monitor').data_collection_rules.create(GROUP, 'rule', {
        'location': 'eastus', 'kind': 'Direct', 'properties': {
            'streamDeclarations': {STREAM: {'columns': columns(Time='datetime', Path='string', Status='int', Took='real', Tags='dynamic', Error='string')}},
            'destinations': {'logAnalytics': [{'name': 'logs', 'workspaceResourceId': workspace.id}]},
            'dataFlows': [
                {**flow, 'outputStream': 'Custom-Requests_CL', 'transformKql': 'source | project TimeGenerated=Time, Path=tolower(Path), Status, Took, Tags'},
                {**flow, 'outputStream': 'Custom-Errors_CL', 'transformKql': 'source | where Status >= 500 | project TimeGenerated=Time, Path, Text=Error'}]}})
    assert rule.immutable_id.startswith('dcr-') and rule.endpoints.logs_ingestion.startswith('https://')
    return workspace.customer_id, rule.immutable_id


def rows(client, workspace, query, timespan=None, **options):
    result = client.query_workspace(workspace, query, timespan=timespan, **options)
    assert result.status == LogsQueryStatus.SUCCESS, result
    return [list(row) for row in result.tables[0].rows]


def write(team, rule):
    now = datetime.now(timezone.utc).replace(microsecond=123000)
    logs = [{'Time': (now - timedelta(minutes=minute)).isoformat(), 'Path': '/Shop' if minute % 2 else '/Cart', 'Status': 500 if minute % 10 == 9 else 200,
             'Took': minute / 4, 'Tags': {'minute': minute, 'list': [1, 'x', None]}, 'Error': f'failure {minute}' if minute % 10 == 9 else None}
            for minute in range(100)]
    client = connect(LogsIngestionClient, team)
    client.upload(rule, STREAM, logs)
    # A stream of the caller, compressed and not.
    client.upload(rule, STREAM, io.BytesIO(gzip.compress(json.dumps([{'Path': '/packed', 'Status': 204}]).encode())))
    client.upload(rule, STREAM, io.BytesIO(json.dumps([{'Path': '/plain', 'Status': 204}]).encode()))
    # More than one request: the client cuts the list and compresses each part.
    client.upload(rule, STREAM, [{'Path': '/bulk', 'Status': 201, 'Tags': 'x' * 30} for _ in range(20000)])
    failed = []
    client.upload(rule, 'Custom-None', logs[:3], on_error=failed.append)
    assert failed[0].error.error.code == 'InvalidStream' and len(failed[0].failed_logs) == 3, failed
    refused(404, client.upload, 'dcr-' + '0' * 32, STREAM, logs[:1])
    refused(400, client.upload, rule, STREAM, io.BytesIO(b'{"Path": "no array"}'))
    refused(413, client.upload, rule, STREAM, io.BytesIO(b'[' + b' ' * (1 << 20) + b']'))
    return now


def read(team, workspace, now):
    client = connect(LogsQueryClient, team)
    assert rows(client, workspace, 'Requests_CL | summarize Count=count() by Status | order by Status asc') == [[200, 90], [201, 20000], [204, 2], [500, 10]]
    first = rows(client, workspace, 'Requests_CL | where Status == 200 | top 1 by TimeGenerated | project-away TenantId, Type')
    assert first == [[now, '/cart', 200, 0.0, '{"list":[1,"x",null],"minute":0}']], first
    # The timespan is applied besides the query.
    assert rows(client, workspace, 'Requests_CL | where Path == "/shop" | count', timedelta(minutes=9, seconds=30)) == [[5]]
    assert rows(client, workspace, 'Requests_CL | where Path has "shop" | count', (now - timedelta(minutes=3), now)) == [[2]]
    assert rows(client, workspace, 'Requests_CL | where Path has "shop" | count', (now - timedelta(minutes=4), timedelta(minutes=2))) == [[1]]
    joined = rows(client, workspace, '''
        let slow = Requests_CL | where Took > 20 | extend minute = toint(Tags.minute);
        Errors_CL
        | extend minute = toint(extract(@"(\\d+)$", 1, Text))
        | join kind=inner slow on minute
        | summarize Paths=make_set(Path), Slowest=max(Took), Hours=dcount(bin(TimeGenerated, 1d)) > 0 by Type''')
    assert joined == [['Errors_CL', '["/Shop"]', 24.75, True]], joined
    result = client.query_workspace(workspace, 'print t=1h, d=datetime(2026-01-02), g=guid(74be27de-1e4e-49d9-b579-fe0b331d3642), n=long(null)', timespan=None, server_timeout=5)
    assert (result.tables[0].name, result.tables[0].columns_types) == ('PrimaryResult', ['timespan', 'datetime', 'guid', 'long']), result.tables[0].columns_types
    assert list(result.tables[0].rows[0]) == ['01:00:00', datetime(2026, 1, 2, tzinfo=timezone.utc), '74be27de-1e4e-49d9-b579-fe0b331d3642', None]

    partial = client.query_workspace(workspace, 'Requests_CL', timespan=None)
    assert partial.status == LogsQueryStatus.PARTIAL and len(partial.partial_data[0].rows) == 10000 and partial.partial_error.code == 'PartialError'
    for query, code, place in (('Requests_CL | wher Status == 1', 'SyntaxError', 'column 15'), ('Requests_CL | where Nothing == 1', 'SemanticError', 'column 21'),
                               ('Requests_CL | evaluate autocluster()', None, 'evaluate'), ('range a from 1 to 10000000 step 1 | sort by a', 'LimitExceeded', '')):
        error = refused(400, client.query_workspace, workspace, query, timespan=None)
        inner = error.response.json()['error']['innererror']
        assert code in (None, inner['code']) and place in inner['message'], (query, inner)
    refused(404, client.query_workspace, '11111111-1111-4111-8111-111111111111', 'print 1', timespan=None)
    refused(501, client.query_workspace, workspace, 'print 1', timespan=None, include_statistics=True)
    refused(501, client.query_workspace, workspace, 'print 1', timespan=None, include_visualization=True)
    refused(501, client.query_workspace, workspace, 'print 1', timespan=None, additional_workspaces=['other'])
    refused(501, client.query_batch, [{'workspace_id': workspace, 'query': 'print 1', 'timespan': None}])
    refused(501, client.query_resource, f'/subscriptions/{SUBSCRIPTION}/resourceGroups/{GROUP}', 'print 1', timespan=None)

    # The operations that the client has no method for.
    for request in (HttpRequest('GET', f'workspaces/{workspace}/query', params={'query': 'print 1', 'timespan': 'PT1H'}),
                    HttpRequest('GET', f'workspaces/{workspace}/metadata'), HttpRequest('POST', f'workspaces/{workspace}/metadata')):
        response = client.send_request(request)
        response.raise_for_status()
        body = response.json()
        assert body['tables'][0].get('rows') == [[1]] or [t['name'] for t in body['tables']] == ['Requests_CL', 'Errors_CL'], body


def main():
    with teams() as (a, b):
        workspace, rule = prepare(a)
        now = write(a, rule)
        read(a, workspace, now)
        for token, status in ((outsider(a), 403), ('not-a-token', 401), (b.token, 401)):
            refused(status, connect(LogsIngestionClient, a, token).upload, rule, STREAM, [{'Path': '/other'}])
            refused(status, connect(LogsQueryClient, a, token).query_workspace, workspace, 'Requests_CL', timespan=None)
        other, _ = prepare(b)
        assert rows(connect(LogsQueryClient, b), other, 'union Requests_CL, Errors_CL | count') == [[0]], 'a team sees the records of another team'
        refused(404, connect(LogsQueryClient, b).query_workspace, workspace, 'Requests_CL', timespan=None)

        a.stop()
        a.start()
        client = connect(LogsQueryClient, a)
        assert rows(client, workspace, 'Errors_CL | count') == [[10]]
        tables = management(a, 'loganalytics').tables
        # Records older than the retention of their table are not shown any more.
        tables.begin_update(GROUP, 'logs', 'Errors_CL', {'properties': {'retentionInDays': 4}}).result()
        connect(LogsIngestionClient, a).upload(rule, STREAM, [{'Time': (now - timedelta(days=1)).isoformat(), 'Status': 503, 'Error': 'yesterday'}])
        assert rows(client, workspace, 'Errors_CL | where TimeGenerated < ago(12h) | project Text') == [['yesterday']]
        tables.begin_delete(GROUP, 'logs', 'Errors_CL').result()
        refused(404, connect(LogsIngestionClient, a).upload, rule, STREAM, [{'Status': 500}])
        refused(400, client.query_workspace, workspace, 'Errors_CL', timespan=None)
        table(a, 'Errors_CL', Path='string', Text='string')
        assert rows(client, workspace, 'Errors_CL | count') == [[0]], 'a new table has the records of the deleted one'
        management(a, 'loganalytics').workspaces.begin_delete(GROUP, 'logs').result()
        refused(404, client.query_workspace, workspace, 'Requests_CL', timespan=None)
    print('Azure Monitor Logs passed: tables, rules, ingestion, queries, metadata, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
