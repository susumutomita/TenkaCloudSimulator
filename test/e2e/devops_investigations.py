"""Run a bounded alarm investigation against two local simulators.

Use the newer boto3/botocore (1.45.8) and point AWS_DATA_PATH at the pinned
botocore 1.41.6 data directory. It supplies the official CloudWatch Query
model. The newer SDK supplies devops-agent, absent from the earlier release.
"""
from contextlib import closing, contextmanager
from datetime import datetime, timedelta, timezone
import os
from pathlib import Path
import sqlite3
import tempfile

from botocore.exceptions import ClientError
from playwright.sync_api import expect

from aws_catalog import Team, refused
from devops_agent_spaces import ARN, LOCAL, allow, invalid, signed_in
from reflow import assert_reflow
from scalar_reference import Reference

MODEL = 'devops-agent'
NAME = 'shipping-lag'
SOURCE = 'arn:aws:cloudwatch:us-east-1:000000000000:alarm:' + NAME
NS, METRIC = 'Training/Shipping', 'QueueDepth'
MINUTE = timedelta(minutes=1)
DIM = [{'Name': 'Queue', 'Value': 'dispatch'}]
ALARM = dict(AlarmName=NAME, Namespace=NS, MetricName=METRIC, Dimensions=DIM, Unit='Count',
             Statistic='Average', Period=60, EvaluationPeriods=1, Threshold=7,
             ComparisonOperator='GreaterThanThreshold')


@contextmanager
def started(team):
    try:
        team.start()
        with closing(team.client(MODEL, config=LOCAL)) as agent:
            yield agent
    finally:
        if team.process is not None:
            team.stop()


def minute():
    return datetime.now(timezone.utc).replace(second=0, microsecond=0)


def completed(agent, task):
    assert task['status'] == 'COMPLETED' and task['version'] == 1
    key = dict(agentSpaceId=task['agentSpaceId'], taskId=task['taskId'])
    assert agent.get_backlog_task(**key)['task'] == task
    executions = agent.list_executions(**key, limit=1)
    [run] = executions['executions']
    assert not executions.get('nextToken')
    assert run['agentSpaceId'] == key['agentSpaceId'] and run['executionId'] == task['executionId']
    assert run['executionStatus'] == 'STOPPED' and run['agentSubTask'] == 'CloudWatchAlarm'
    return dict(agentSpaceId=key['agentSpaceId'], executionId=run['executionId'])


def measured(agent, cw, request):
    # If the clock crosses a minute, seed the next window with its own
    # observations and token. Never weaken the value or window assertions.
    for attempt in range(2):
        end = minute()

        def sample(age, value, dims=DIM):
            return dict(MetricName=METRIC, Unit='Count', Dimensions=dims, Value=value,
                        Timestamp=end - timedelta(seconds=age))

        cw.put_metric_data(Namespace=NS, MetricData=[
            sample(47, 5), sample(8, 11),
            sample(22, 90, [{'Name': 'Queue', 'Value': 'held'}]), sample(110, 99)])
        cw.put_metric_alarm(**ALARM)
        create = dict(request, clientToken=f'measured-{attempt}')
        high = agent.create_backlog_task(**create)['task']
        cw.put_metric_alarm(**dict(ALARM, Threshold=8))
        equal = agent.create_backlog_task(**request)['task']
        if minute() != end:
            continue
        journal = completed(agent, high)
        rows = agent.list_journal_records(**journal, order='ASC')['records']
        evidence, finding = rows
        assert [row['recordType'] for row in rows] == ['EVIDENCE', 'FINDING']
        assert evidence['recordId'] != finding['recordId']
        assert all(row['agentSpaceId'] == journal['agentSpaceId']
                   and row['executionId'] == journal['executionId'] for row in rows)
        data = evidence['content']
        assert data['alarmArn'] == SOURCE and data['namespace'] == NS and data['metricName'] == METRIC
        assert data['statistic'] == 'Average' and data['unit'] == 'Count'
        assert data['value'] == 8 and data['sampleCount'] == 2
        assert datetime.fromisoformat(data['end']) == end and datetime.fromisoformat(data['start']) == end - MINUTE
        assert finding['content'] == dict(state='ALARM', comparisonOperator='GreaterThanThreshold', threshold=7)
        changed = completed(agent, equal)
        assert changed != journal
        second = agent.list_journal_records(**changed, order='ASC')['records']
        assert second[0]['content'] == data
        assert second[1]['content'] == dict(state='OK', comparisonOperator='GreaterThanThreshold', threshold=8)
        return create, high, journal, rows
    raise AssertionError('two consecutive trials crossed minute boundaries')


def pages(agent, key, rows):
    assert agent.list_journal_records(**key)['records'] == rows[::-1]
    for row in rows:
        assert agent.list_journal_records(**key, recordType=row['recordType'])['records'] == [row]
    first = agent.list_journal_records(**key, order='ASC', limit=1)
    assert first['records'] == rows[:1]
    cursor = first['nextToken']
    follow = agent.list_journal_records(**key, order='ASC', nextToken=cursor, limit=1)
    assert follow['records'] == rows[1:] and not follow.get('nextToken')
    invalid(lambda: agent.list_journal_records(**key, order='DESC', nextToken=cursor))
    invalid(lambda: agent.list_journal_records(**key, order='ASC', recordType='FINDING', nextToken=cursor))


def layout(page, width):
    page.set_viewport_size({'width': width, 'height': 960})
    assert_reflow(page)
    if os.environ.get('AXE_SCRIPT'):
        violations = page.evaluate("""async () => (await axe.run(document,
            {runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)""")
        assert not violations, (width, violations)
    if os.environ.get('SIMULATOR_REPORTS'):
        page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'devops-investigations-{width}.png',
                        full_page=True)


def browser(team, agent, task, rows):
    space = task['agentSpaceId']
    with Reference(team) as ref:
        outside = []

        def local(route):
            if route.request.url.startswith(team.endpoint + '/'):
                route.continue_()
            else:
                outside.append(route.request.resource_type)
                route.abort()

        ref.context.route('**/*', local)
        with ref.console('AWS DevOps Agent') as page:
            panel = page.get_by_role('region', name='Alarm investigations', exact=True)
            panel.get_by_label('Agent space ID', exact=True).fill(space)
            panel.get_by_label('Task ID', exact=True).fill(task['taskId'])
            panel.get_by_role('button', name='View investigation', exact=True).click()
            result = panel.get_by_role('region', name='Investigation results', exact=True)
            for text in (task['executionId'], SOURCE, 'ALARM', '8'):
                expect(result.get_by_text(text, exact=True)).to_be_visible()
            if os.environ.get('AXE_SCRIPT'):
                page.evaluate(Path(os.environ['AXE_SCRIPT']).read_text())
            layout(page, 1440)
            layout(page, 390)
            panel.get_by_label('Alarm name', exact=True).fill(NAME)
            url = team.endpoint + '/backlog/agent-space/' + space + '/tasks'
            with page.expect_response(lambda r: r.url == url and r.request.method == 'POST') as response:
                panel.get_by_role('button', name='Investigate alarm', exact=True).click()
            assert response.value.status == 201
            created = response.value.json()['task']
            expect(result.get_by_text(created['executionId'], exact=True)).to_be_visible()
            expect(result.get_by_text('INSUFFICIENT_DATA', exact=True)).to_be_visible()
            actual = agent.get_backlog_task(agentSpaceId=space, taskId=created['taskId'])['task']
            assert actual['executionId'] == created['executionId'] != task['executionId']
            evidence, finding = agent.list_journal_records(**completed(agent, actual), order='ASC')['records']
            assert evidence['content']['sampleCount'] == 0 and evidence['content']['value'] is None
            assert finding['content']['state'] == 'INSUFFICIENT_DATA'
        sent = ref.rest(MODEL, 'ListJournalRecords', 'POST', '/journal/agent-space/{agentSpaceId}/journalRecords',
                        {'agentSpaceId': space}, body={'executionId': task['executionId'], 'order': 'ASC'})
        assert [(r['recordId'], r['content']) for r in sent['records']] == [(r['recordId'], r['content']) for r in rows]
        assert not outside, outside


def run(team, peer):
    with started(team) as agent, started(peer) as other, closing(team.client('cloudwatch')) as cw:
        assert cw.meta.service_model.resolved_protocol == 'query', 'Set AWS_DATA_PATH to botocore 1.41.6 data'
        space = agent.create_agent_space(name='operations')['agentSpace']['agentSpaceId']
        request = dict(agentSpaceId=space, taskType='INVESTIGATION', priority='HIGH',
                       title='Check queue depth', description='Investigate ' + SOURCE)
        permission = allow(['aidevops:CreateBacklogTask', 'aidevops:GetBacklogTask', 'aidevops:ListExecutions',
                            'aidevops:ListJournalRecords'], ARN + space)
        read = allow('cloudwatch:DescribeAlarms', SOURCE)
        invalid(lambda: agent.create_backlog_task(**dict(request, taskType='EVALUATION')))
        invalid(lambda: agent.create_backlog_task(**dict(request, description=request['description'].replace(
            'us-east-1', 'us-west-2'))))
        refused('ResourceNotFoundException', lambda: agent.create_backlog_task(**request), 404)
        with closing(signed_in(team, MODEL, 'source-only', read)) as denied:
            refused('AccessDeniedException', lambda: denied.create_backlog_task(**request), 403)
        assert agent.list_backlog_tasks(agentSpaceId=space)['tasks'] == []

        with closing(signed_in(team, MODEL, 'analyst', permission, read)) as analyst:
            create, task, key, rows = measured(analyst, cw, request)
            pages(analyst, key, rows)
            # Changing the source grant must affect the next request, including a replay.
            team.control('PUT', '/_simulator/v1/iam/principals/analyst/policy', {
                'Version': '2012-10-17', 'Statement': [permission, allow('cloudwatch:DescribeAlarms', SOURCE + '-other')]})
            before = agent.list_backlog_tasks(agentSpaceId=space)['tasks']
            refused('AccessDeniedException', lambda: analyst.list_journal_records(**key), 403)
            refused('AccessDeniedException', lambda: analyst.create_backlog_task(**create), 403)
            refused('AccessDeniedException', lambda: analyst.create_backlog_task(**request), 403)
            assert agent.list_backlog_tasks(agentSpaceId=space)['tasks'] == before

        refused('ConflictException', lambda: agent.create_backlog_task(**dict(create, title='Other title')), 409)
        invalid(lambda: agent.update_backlog_task(agentSpaceId=space, taskId=task['taskId'], taskStatus='CANCELED'))
        pending = agent.create_backlog_task(**dict(request, description='Needs manual review'))['task']
        assert pending['status'] == 'PENDING_START'
        plain = dict(agentSpaceId=space, taskId=pending['taskId'])
        assert agent.update_backlog_task(**plain, taskStatus='CANCELED')['task']['status'] == 'CANCELED'
        assert agent.list_executions(**plain)['executions'] == []
        sibling = agent.create_agent_space(name='billing')['agentSpace']['agentSpaceId']
        refused('ResourceNotFoundException', lambda: agent.list_journal_records(**dict(key, agentSpaceId=sibling)), 404)
        refused('ResourceNotFoundException', lambda: other.list_journal_records(**key), 404)
        assert other.list_agent_spaces()['agentSpaces'] == []
        with closing(team.client(MODEL, region='us-west-2', config=LOCAL)) as west:
            refused('ResourceNotFoundException', lambda: west.list_journal_records(**key), 404)
        with closing(peer.client(MODEL, token=team.token, config=LOCAL)) as wrong_team:
            try:
                wrong_team.list_journal_records(**key)
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401
            else:
                raise AssertionError('cross-team token accepted')

        # Read the original investigation and submit a new one without any matching observations.
        cw.put_metric_alarm(**dict(ALARM, MetricName='NoSamples'))
        assert agent.create_backlog_task(**create)['task'] == task
        browser(team, agent, task, rows)
        cw.delete_alarms(AlarmNames=[NAME])
        assert not cw.describe_alarms(AlarmNames=[NAME]).get('MetricAlarms')
        agent.delete_agent_space(agentSpaceId=sibling)

    with started(team) as agent:
        assert agent.create_backlog_task(**create)['task'] == task
        assert completed(agent, task) == key
        pages(agent, key, rows)
        with closing(signed_in(team, MODEL, 'space-only', permission)) as denied:
            refused('AccessDeniedException', lambda: denied.list_journal_records(**key), 403)
        agent.delete_agent_space(agentSpaceId=space)
        refused('ResourceNotFoundException', lambda: agent.list_journal_records(**key), 404)
        assert agent.list_agent_spaces()['agentSpaces'] == []

    with closing(sqlite3.connect(team.database)) as state:
        assert state.execute('SELECT count(*) FROM aws_devops_investigations').fetchone() == (0,)
        assert state.execute("SELECT count(*) FROM aws_catalog_resources WHERE service='devops-agent'").fetchone() == (0,)


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        run(Team(first), Team(second))
    print('DevOps investigation passed SDK measurements, findings, IAM, console, Scalar, isolation, restart and cleanup.')
