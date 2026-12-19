"""Drive Amazon Athena query executions with boto3 against two real binaries.

Covers StartQueryExecution, GetQueryExecution, StopQueryExecution,
GetQueryResults (with the SDK paginator) and ListQueryExecutions on the
built-in table, a participant limited to one workgroup, a second team with its
own process, database and token, a restart of the owning process and cleanup.
Run by hand with the pinned boto3 after building dist/tenkacloud-simulator;
no CI step runs this file.
"""
import tempfile
import time

from aws_catalog import Team, refused

SALES = 'SimulatorLocal.demo.sales'
MANAGED = {'ManagedQueryResultsConfiguration': {'Enabled': True}}


def wait_for(client, execution, state):
    deadline = time.monotonic() + 20
    while True:
        status = client.get_query_execution(QueryExecutionId=execution)['QueryExecution']['Status']
        if status['State'] == state:
            return status
        assert status['State'] in ('QUEUED', 'RUNNING') and time.monotonic() < deadline, status
        time.sleep(0.2)


def cells(pages):
    return [[datum['VarCharValue'] for datum in row['Data']] for page in pages for row in page['ResultSet']['Rows']]


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-athena-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-athena-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            athena = a.client('athena')
            athena.create_work_group(Name='e2e-managed', Configuration=MANAGED)
            athena.create_work_group(Name='e2e-other', Configuration=MANAGED)
            athena.create_work_group(Name='e2e-s3', Configuration={'ResultConfiguration': {'OutputLocation': 's3://e2e-results/'}})
            athena.create_work_group(Name='e2e-bare')
            for group in ('e2e-s3', 'e2e-bare', 'e2e-missing'):
                refused('InvalidRequestException', lambda: athena.start_query_execution(QueryString='SELECT * FROM ' + SALES, WorkGroup=group), 400)
            refused('InvalidRequestException', lambda: athena.start_query_execution(QueryString='SELECT * FROM ' + SALES), 400)
            refused('InvalidRequestException', lambda: athena.start_query_execution(QueryString='SELECT count(*) FROM ' + SALES, WorkGroup='e2e-managed'), 400)
            refused('InvalidRequestException', lambda: athena.start_query_execution(QueryString='SELECT * FROM ' + SALES, WorkGroup='e2e-managed',
                                                                                 ResultConfiguration={'OutputLocation': 's3://e2e-results/'}), 400)

            # Statements inside the length limit but beyond the parser's element
            # limits are refused, and the process keeps answering; 990 conditions
            # once made the embedded SQLite panic and hung every later request.
            for statement in ('SELECT order_id FROM ' + SALES + ' WHERE ' + ' OR '.join(['quantity=1'] * 990),
                              'SELECT order_id FROM ' + SALES + ' WHERE ' + ' AND '.join(['quantity=1'] * 1000),
                              'SELECT ' + ','.join(['region'] * 2001) + ' FROM ' + SALES,
                              'SELECT order_id FROM ' + SALES + ' ORDER BY ' + ','.join(['region'] * 2000)):
                assert len(statement) <= 16384
                refused('InvalidRequestException', lambda: athena.start_query_execution(QueryString=statement, WorkGroup='e2e-managed'), 400)
                athena.list_work_groups()
            athena.create_work_group(Name='e2e-wide', Configuration=MANAGED)
            widest = athena.start_query_execution(WorkGroup='e2e-wide',
                QueryString='SELECT ' + ','.join(['region'] * 100) + ' FROM ' + SALES + ' WHERE ' + ' OR '.join(['quantity=12'] * 100) + ' ORDER BY ' + ','.join(['region'] * 100))['QueryExecutionId']
            wait_for(athena, widest, 'SUCCEEDED')
            assert cells([athena.get_query_results(QueryExecutionId=widest)]) == [['region'] * 100, ['nagoya'] * 100]
            athena.delete_work_group(WorkGroup='e2e-wide', RecursiveDeleteOption=True)

            # Two different statements over the same rows give different, computed answers.
            first = athena.start_query_execution(WorkGroup='e2e-managed',
                QueryString="SELECT product, quantity FROM " + SALES + " WHERE region = 'osaka' AND quantity > 4 ORDER BY quantity DESC")['QueryExecutionId']
            assert athena.get_query_execution(QueryExecutionId=first)['QueryExecution']['Status']['State'] in ('QUEUED', 'RUNNING')
            refused('InvalidRequestException', lambda: athena.get_query_results(QueryExecutionId=first), 400)
            status = wait_for(athena, first, 'SUCCEEDED')
            assert status['CompletionDateTime'] > status['SubmissionDateTime']
            assert cells([athena.get_query_results(QueryExecutionId=first)]) == [['product', 'quantity'], ['mouse', '10'], ['monitor', '8'], ['keyboard', '6']]
            second = athena.start_query_execution(WorkGroup='e2e-managed', QueryExecutionContext={'Catalog': 'SimulatorLocal', 'Database': 'demo'},
                QueryString='SELECT order_id, region FROM sales WHERE quantity <= 2 OR product = \'laptop\' ORDER BY order_id')['QueryExecutionId']
            wait_for(athena, second, 'SUCCEEDED')
            pages = list(athena.get_paginator('get_query_results').paginate(QueryExecutionId=second, PaginationConfig={'PageSize': 3}))
            assert len(pages) == 2, len(pages)
            assert cells(pages) == [['order_id', 'region'], ['3', 'tokyo'], ['4', 'nagoya'], ['5', 'osaka'], ['8', 'tokyo'], ['11', 'fukuoka']], cells(pages)
            assert [c['Type'] for c in pages[0]['ResultSet']['ResultSetMetadata']['ColumnInfo']] == ['integer', 'varchar']

            # Stop a query before it finishes; its results never appear.
            stopped = athena.start_query_execution(WorkGroup='e2e-managed', QueryString='SELECT * FROM ' + SALES)['QueryExecutionId']
            athena.stop_query_execution(QueryExecutionId=stopped)
            assert athena.get_query_execution(QueryExecutionId=stopped)['QueryExecution']['Status']['State'] == 'CANCELLED'
            time.sleep(2.2)
            assert athena.get_query_execution(QueryExecutionId=stopped)['QueryExecution']['Status']['State'] == 'CANCELLED'
            refused('InvalidRequestException', lambda: athena.get_query_results(QueryExecutionId=stopped), 400)
            athena.stop_query_execution(QueryExecutionId=first)
            assert athena.get_query_execution(QueryExecutionId=first)['QueryExecution']['Status']['State'] == 'SUCCEEDED'

            # A table the built-in database does not hold fails when the query runs.
            failed = athena.start_query_execution(WorkGroup='e2e-managed', QueryString='SELECT a FROM SimulatorLocal.demo.orders')['QueryExecutionId']
            status = wait_for(athena, failed, 'FAILED')
            assert status['AthenaError']['ErrorType'] == 1110 and 'TABLE_NOT_FOUND' in status['StateChangeReason'], status
            refused('InvalidRequestException', lambda: athena.get_query_results(QueryExecutionId=failed), 400)

            # An idempotency token replays; changed parameters are refused.
            token = 'e2e-athena-idempotency-token-000001'
            again = athena.start_query_execution(WorkGroup='e2e-other', QueryString='SELECT * FROM ' + SALES, ClientRequestToken=token)['QueryExecutionId']
            assert athena.start_query_execution(WorkGroup='e2e-other', QueryString='SELECT * FROM ' + SALES, ClientRequestToken=token)['QueryExecutionId'] == again
            refused('InvalidRequestException', lambda: athena.start_query_execution(WorkGroup='e2e-other', QueryString='SELECT product FROM ' + SALES, ClientRequestToken=token), 400)

            listed = [i for page in athena.get_paginator('list_query_executions').paginate(WorkGroup='e2e-managed', PaginationConfig={'PageSize': 3}) for i in page['QueryExecutionIds']]
            assert listed == [failed, stopped, second, first], listed
            assert athena.list_query_executions(WorkGroup='e2e-other')['QueryExecutionIds'] == [again]

            # A participant allowed on one workgroup only, with results explicitly denied.
            arn = 'arn:aws:athena:us-east-1:000000000000:workgroup/'
            a.control('PUT', '/_simulator/v1/iam/principals/athena-analyst/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'athena:*', 'Resource': arn + 'e2e-managed'},
                {'Effect': 'Deny', 'Action': 'athena:GetQueryResults', 'Resource': arn + 'e2e-managed'}]})
            analyst = a.client('athena', a.control('POST', '/_simulator/v1/access', {'Principal': 'athena-analyst'})['AccessToken'])
            own = analyst.start_query_execution(WorkGroup='e2e-managed', QueryString='SELECT * FROM ' + SALES)['QueryExecutionId']
            assert analyst.get_query_execution(QueryExecutionId=own)['QueryExecution']['WorkGroup'] == 'e2e-managed'
            assert own in analyst.list_query_executions(WorkGroup='e2e-managed')['QueryExecutionIds']
            analyst.stop_query_execution(QueryExecutionId=own)
            refused('AccessDeniedException', lambda: analyst.get_query_results(QueryExecutionId=first), 403)
            for call in (lambda: analyst.start_query_execution(WorkGroup='e2e-other', QueryString='SELECT * FROM ' + SALES),
                         lambda: analyst.get_query_execution(QueryExecutionId=again), lambda: analyst.stop_query_execution(QueryExecutionId=again),
                         lambda: analyst.list_query_executions(WorkGroup='e2e-other'),
                         lambda: analyst.get_query_execution(QueryExecutionId='00000000-0000-4000-8000-000000000000'),
                         lambda: analyst.list_query_executions(WorkGroup='e2e-missing')):
                refused('AccessDeniedException', call, 403)
            assert athena.get_query_execution(QueryExecutionId=again)['QueryExecution']['Status']['State'] in ('QUEUED', 'RUNNING', 'SUCCEEDED')

            # The other team has its own process, database and token.
            other = b.client('athena')
            refused('InvalidRequestException', lambda: other.get_query_execution(QueryExecutionId=first), 400)
            refused('InvalidRequestException', lambda: other.list_query_executions(WorkGroup='e2e-managed'), 400)
            assert other.list_work_groups()['WorkGroups'] == []
            refused('401', lambda: a.client('athena', b.token).list_query_executions(WorkGroup='e2e-managed'), 401)
            # Another Region of the same team is separate too.
            tokyo = a.client('athena', region='ap-northeast-1')
            refused('InvalidRequestException', lambda: tokyo.get_query_execution(QueryExecutionId=first), 400)
            refused('InvalidRequestException', lambda: tokyo.list_query_executions(WorkGroup='e2e-managed'), 400)

            refused('UnknownOperationException', lambda: athena.batch_get_query_execution(QueryExecutionIds=[first]), 501)
            refused('UnknownOperationException', lambda: athena.get_query_runtime_statistics(QueryExecutionId=first), 501)

            pending = athena.start_query_execution(WorkGroup='e2e-managed', QueryString='SELECT region FROM ' + SALES + ' LIMIT 1')['QueryExecutionId']
            a.stop()
            a.start()
            athena = a.client('athena')
            states = {i: athena.get_query_execution(QueryExecutionId=i)['QueryExecution']['Status']['State'] for i in (first, second, stopped, failed)}
            assert states == {first: 'SUCCEEDED', second: 'SUCCEEDED', stopped: 'CANCELLED', failed: 'FAILED'}, states
            wait_for(athena, pending, 'SUCCEEDED')
            assert cells([athena.get_query_results(QueryExecutionId=pending)]) == [['region'], ['tokyo']]
            assert cells([athena.get_query_results(QueryExecutionId=first)])[1] == ['mouse', '10']
            assert athena.list_query_executions(WorkGroup='e2e-managed')['QueryExecutionIds'] == [pending, own, failed, stopped, second, first]

            refused('InvalidRequestException', lambda: athena.delete_work_group(WorkGroup='e2e-managed'), 400)
            for group in ('e2e-managed', 'e2e-other', 'e2e-s3', 'e2e-bare'):
                athena.delete_work_group(WorkGroup=group, RecursiveDeleteOption=True)
            refused('InvalidRequestException', lambda: athena.get_query_execution(QueryExecutionId=first), 400)
            assert athena.list_work_groups()['WorkGroups'] == []
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
    print('Athena start, get, stop, results, list, idempotency, a limited participant, two teams, two Regions, a restart and cleanup passed.')


if __name__ == '__main__':
    main()
