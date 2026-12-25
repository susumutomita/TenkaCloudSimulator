"""Drive the agent spaces of AWS DevOps Agent with boto3 against the built binary.

The boto3 of scripts/requirements-test.txt has no DevOps Agent client. The
service-scripts job of a manual CI run starts this with the newer SDK of
test/e2e/requirements-newer-models.txt.
"""
import io
import sqlite3
import tempfile
import zipfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team, call, refused

ARN = 'arn:aws:aidevops:us-east-1:000000000000:agentspace/'
# The model puts cp. or dp. before the host, which no loopback address can have.
LOCAL = Config(inject_host_prefix=False)
SKILL = '---\nname: rds-latency\ndescription: Steps for a slow database.\n---\n# Steps\n'


def signed_in(team, service, name, *statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': list(statements)})
    return team.client(service, team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken'], config=LOCAL)


def allow(actions, resource='*'):
    return {'Effect': 'Allow', 'Action': actions, 'Resource': resource}


def invalid(function, status=400, code='ValidationException'):
    try:
        function()
    except ClientError as error:
        assert (error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']) == (code, status), error.response
        return
    raise AssertionError('expected ' + code)


def archive(files):
    out = io.BytesIO()
    with zipfile.ZipFile(out, 'w', zipfile.ZIP_DEFLATED) as pack:
        for name, body in files.items():
            pack.writestr(name, body)
    return {'zip': {'zipFile': out.getvalue()}}


def text(path, body):
    return {'file': {'path': path, 'body': {'text': body}}}


def fill(agent):
    """An agent space with every kind of record; returns the IDs."""
    made = call(agent, 'create_agent_space', name='ops', description='on call', tags={'team': 'red'}, preferences={'elevatedActionsEnabled': False}, clientToken='one')
    space = made['agentSpace']['agentSpaceId']
    assert made['tags'] == {'team': 'red'}
    assert agent.create_agent_space(name='ops', description='on call', tags={'team': 'red'}, preferences={'elevatedActionsEnabled': False}, clientToken='one')['agentSpace']['agentSpaceId'] == space
    invalid(lambda: agent.create_agent_space(name='ops', kmsKeyArn='arn:aws:kms:us-east-1:000000000000:key/12345678-1234-1234-1234-123456789012'))
    call(agent, 'update_agent_space', agentSpaceId=space, name='operations', locale='ja-JP')
    call(agent, 'tag_resource', resourceArn=ARN + space, tags={'extra': 'x'})
    call(agent, 'untag_resource', resourceArn=ARN + space, tagKeys=['extra'])
    assert call(agent, 'list_tags_for_resource', resourceArn=ARN + space)['tags'] == {'team': 'red'}
    got = call(agent, 'get_agent_space', agentSpaceId=space)
    assert got['agentSpace']['name'] == 'operations' and got['agentSpace']['description'] == 'on call' and got['tags'] == {'team': 'red'}, got
    assert [s['agentSpaceId'] for s in call(agent, 'list_agent_spaces')['agentSpaces']] == [space]
    here = {'agentSpaceId': space}

    assert len(call(agent, 'list_asset_types')['items']) == 8
    skill = call(agent, 'create_asset', **here, assetType='skill', metadata={'agent_types': ['GENERIC']},
                 content=archive({'SKILL.md': SKILL, 'references/a.md': 'first', 'assets/x.bin': b'\0\1'}))['asset']
    assert skill['version'] == 1 and skill['metadata']['name'] == 'rds-latency' and skill['metadata']['status'] == 'ACTIVE', skill
    this = {**here, 'assetId': skill['assetId']}
    assert call(agent, 'update_asset', **this, metadata={'status': 'INACTIVE'})['asset']['version'] == 2
    call(agent, 'update_asset_file', **this, path='references/a.md', content={'text': 'second'})
    call(agent, 'create_asset_file', **this, path='references/b.md', content={'text': 'b'})
    call(agent, 'delete_asset_file', **this, path='references/b.md')
    assert call(agent, 'get_asset_file', **this, path='references/a.md')['file']['content'] == {'text': 'second'}
    assert agent.get_asset_file(**this, path='references/a.md', assetVersion=1)['file']['content'] == {'text': 'first'}
    assert agent.get_asset_file(**this, path='assets/x.bin')['file']['content'] == {'bytes': b'\0\1'}
    assert [f['path'] for f in call(agent, 'list_asset_files', **this)['items']] == ['SKILL.md', 'assets/x.bin', 'references/a.md']
    assert [v['version'] for v in call(agent, 'list_asset_versions', **this)['items']] == [1, 2, 3, 4, 5]
    packed = zipfile.ZipFile(io.BytesIO(call(agent, 'get_asset_content', **this, assetVersion=1)['content']['zipFile']))
    assert {n: packed.read(n) for n in packed.namelist()} == {'SKILL.md': SKILL.encode(), 'references/a.md': b'first', 'assets/x.bin': b'\0\1'}
    for path in ('../out.md', '/etc/out', 'scripts/run.sh'):
        invalid(lambda: agent.create_asset(**here, assetType='skill', metadata={'agent_types': ['GENERIC']}, content=archive({'SKILL.md': SKILL, path: 'x'})))
    invalid(lambda: agent.create_asset(**here, assetType='skill', metadata={'agent_types': ['GENERIC']},
                                       content=archive({'SKILL.md': SKILL, 'assets/zero': bytes(6 << 20)})), 413, 'ContentSizeExceededException')
    invalid(lambda: agent.create_asset(**here, assetType='skill', metadata={'agent_types': ['GENERIC']}, content={'sourceUrl': {'url': 'https://github.com/o/r'}}))
    # A file far above the 256 KiB of an ordinary request.
    big = bytes(range(256)) * 16384
    picture = call(agent, 'create_asset', **here, assetType='attachment', metadata={'filename': 'x.png', 'extension': 'png', 'size': len(big)},
                   content={'file': {'path': 'x.png', 'body': {'bytes': big}}})['asset']['assetId']
    assert agent.get_asset_file(**here, assetId=picture, path='x.png')['file']['content']['bytes'] == big

    invalid(lambda: agent.create_asset(**here, assetType='custom_agent', metadata={'name': 'dba', 'skills': ['rds-latency']}, content=text('AGENT.md', 'Look at the database.')))
    custom = agent.create_asset(**here, assetType='custom_agent', metadata={'name': 'dba', 'skills': [skill['assetId']]}, content=text('AGENT.md', 'Look at the database.'))['asset']['assetId']
    assert call(agent, 'get_asset', **here, assetId=custom)['asset']['metadata'] == {'name': 'dba', 'skills': [skill['assetId']], 'tools': [], 'memory_stores': []}
    assert [a['assetId'] for a in call(agent, 'list_assets', **here, assetType='custom_agent')['items']] == [custom]
    invalid(lambda: agent.delete_asset(**this), 409, 'ConflictException')

    action = {'actionType': 'create:task', 'task': {'agent': 'custom:' + custom}}
    window = {'timeRange': {'startAfter': '09:00', 'startBefore': '10:00', 'recurrence': {'weekly': {'dayOfWeek': 'MONDAY'}}}}
    trigger = call(agent, 'create_trigger', **here, type='TIME_BASED', condition={'schedule': {'spec': window}}, action=action)['trigger']
    assert trigger['condition']['schedule'] == {'expression': 'cron(0 9 ? * MON *)', 'spec': window} and trigger['status'] == 'Inactive', trigger
    invalid(lambda: agent.create_trigger(**here, type='TIME_BASED', condition={'schedule': {'expression': 'every day'}}, action=action))
    invalid(lambda: agent.update_trigger(**here, triggerId=trigger['triggerId'], status='Active'))
    assert call(agent, 'update_trigger', **here, triggerId=trigger['triggerId'], status='Inactive')['trigger']['agentSpaceId'] == space
    assert call(agent, 'get_trigger', **here, triggerId=trigger['triggerId'])['trigger']['action'] == action
    assert call(agent, 'list_triggers', **here, status='Active')['items'] == []

    task = call(agent, 'create_backlog_task', **here, taskType='INVESTIGATION', title='slow checkout', priority='HIGH')['task']
    assert task['status'] == 'PENDING_START' and task['version'] == 1, task
    invalid(lambda: agent.update_backlog_task(**here, taskId=task['taskId'], taskStatus='COMPLETED'))
    assert call(agent, 'update_backlog_task', **here, taskId=task['taskId'], taskStatus='CANCELED')['task']['version'] == 2
    assert call(agent, 'get_backlog_task', **here, taskId=task['taskId'])['task']['status'] == 'CANCELED'
    assert len(call(agent, 'list_backlog_tasks', **here, filter={'status': ['CANCELED']})['tasks']) == 1

    # No agent has worked, so nothing is reported.
    assert call(agent, 'list_executions', **here, taskId=task['taskId'])['executions'] == []
    assert call(agent, 'list_goals', **here)['goals'] == [] and call(agent, 'list_recommendations', **here)['recommendations'] == []
    assert call(agent, 'list_associations', **here)['associations'] == []
    invalid(lambda: agent.list_journal_records(**here, executionId='e1'), 404, 'ResourceNotFoundException')
    assert call(agent, 'get_account_usage')['monthlyAccountInvestigationHours'] == {'limit': -1, 'usage': 0.0}
    refused('UnknownOperationException', lambda: agent.create_chat(**here), 501)
    refused('UnknownOperationException', lambda: agent.list_services(), 501)
    return space, skill['assetId'], trigger['triggerId']


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            space, skill, trigger = fill(team.client('devops-agent', config=LOCAL))
            reader = signed_in(team, 'devops-agent', 'agent-reader', allow(['aidevops:Get*', 'aidevops:ListAssets'], ARN + space))
            assert reader.get_asset(agentSpaceId=space, assetId=skill)['asset']['version'] == 5
            for denied in (lambda: reader.delete_asset(agentSpaceId=space, assetId=skill), lambda: reader.list_agent_spaces(),
                           lambda: reader.get_asset(agentSpaceId='unknown', assetId=skill), lambda: reader.create_backlog_task(agentSpaceId=space, taskType='EVALUATION', title='x', priority='LOW')):
                refused('AccessDeniedException', denied, 403)
            stranger = other.client('devops-agent', config=LOCAL)
            assert stranger.list_agent_spaces()['agentSpaces'] == []
            refused('ResourceNotFoundException', lambda: stranger.get_asset(agentSpaceId=space, assetId=skill), 404)
            assert team.client('devops-agent', region='ap-northeast-1', config=LOCAL).list_agent_spaces()['agentSpaces'] == []

            team.stop()
            team.start()
            agent = team.client('devops-agent', config=LOCAL)
            assert agent.get_agent_space(agentSpaceId=space)['agentSpace']['name'] == 'operations'
            assert agent.get_asset_file(agentSpaceId=space, assetId=skill, path='references/a.md', assetVersion=1)['file']['content'] == {'text': 'first'}
            call(agent, 'delete_trigger', agentSpaceId=space, triggerId=trigger)
            for asset in reversed(agent.list_assets(agentSpaceId=space)['items'][1:]):
                call(agent, 'delete_asset', agentSpaceId=space, assetId=asset['assetId'])
            call(agent, 'delete_agent_space', agentSpaceId=space)
            refused('ResourceNotFoundException', lambda: agent.get_asset(agentSpaceId=space, assetId=skill), 404)
            assert agent.list_agent_spaces()['agentSpaces'] == []
            team.stop()
            with sqlite3.connect(team.database) as state:
                for table in ('aws_devops_agent_files', 'aws_devops_agent_bodies', 'aws_devops_agent_versions', "aws_catalog_resources WHERE service='devops-agent'"):
                    assert state.execute('SELECT count(*) FROM ' + table).fetchone() == (0,), table
        finally:
            for simulator in (team, other):
                if simulator.process:
                    simulator.stop()
    print('AWS DevOps Agent agent spaces: ok')


if __name__ == '__main__':
    main()
