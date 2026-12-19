"""Drive the Amazon Managed Grafana workspace workflow with the real SDK against the built binary.

Run by hand (no CI step runs it): make build, then
  <venv>/bin/python -B test/e2e/grafana_workspace.py
It covers a workspace with a configuration, the version list and an upgrade,
permissions with per-instruction errors and pagination, documented refusals,
a participant policy with iam:PassRole, Region and team isolation, a restart
and cleanup.
"""
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/grafana-workspace'


def workspace(**extra):
    return {'accountAccessType': 'CURRENT_ACCOUNT', 'authenticationProviders': ['AWS_SSO'], 'permissionType': 'CUSTOMER_MANAGED', 'workspaceRoleArn': ROLE, **extra}


def user(n, kind='SSO_USER'):
    return {'id': '%08x-1111-2222-3333-444455556666' % n, 'type': kind}


def permissions(sdk, workspace_id, **filters):
    entries, token = [], None
    while True:
        page = sdk.list_permissions(workspaceId=workspace_id, maxResults=2, **filters, **({'nextToken': token} if token else {}))
        entries += [(entry['role'], entry['user']['type'], entry['user']['id']) for entry in page['permissions']]
        token = page.get('nextToken')
        if not token:
            return entries


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-grafana-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-grafana-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            sdk = a.client('grafana')
            assert sdk.list_versions()['grafanaVersions'] == ['9.4', '10.4', '12.4']
            created = sdk.create_workspace(workspaceName='ops', grafanaVersion='9.4', workspaceDataSources=['CLOUDWATCH', 'PROMETHEUS'],
                                           configuration='{"unifiedAlerting":{"enabled":true}}', tags={'team': 'a'}, **workspace())['workspace']
            wid = created['id']
            assert created['status'] == 'ACTIVE' and created['grafanaVersion'] == '9.4' and created['dataSources'] == ['CLOUDWATCH', 'PROMETHEUS'], created
            assert 'endpoint' not in created, created

            # Configuration and version: stored as sent, upgrade only.
            got = sdk.describe_workspace_configuration(workspaceId=wid)
            assert got['configuration'] == '{"unifiedAlerting":{"enabled":true}}' and got['grafanaVersion'] == '9.4', got
            assert sdk.list_versions(workspaceId=wid)['grafanaVersions'] == ['10.4', '12.4']
            answer = sdk.update_workspace_configuration(workspaceId=wid, configuration='{"plugins":{"pluginAdminEnabled":true}}', grafanaVersion='10.4')
            assert answer['ResponseMetadata']['HTTPStatusCode'] == 202, answer
            refused('ValidationException', lambda: sdk.update_workspace_configuration(workspaceId=wid, configuration='{}', grafanaVersion='9.4'), 400)
            refused('ValidationException', lambda: sdk.update_workspace_configuration(workspaceId=wid, configuration='{"auth":{"enabled":true}}'), 400)
            refused('ValidationException', lambda: sdk.create_workspace(grafanaVersion='8.4', **workspace()), 400)
            got = sdk.describe_workspace_configuration(workspaceId=wid)
            assert got['configuration'] == '{"plugins":{"pluginAdminEnabled":true}}' and got['grafanaVersion'] == '10.4', got
            assert sdk.describe_workspace(workspaceId=wid)['workspace']['grafanaVersion'] == '10.4'
            assert sdk.list_versions(workspaceId=wid)['grafanaVersions'] == ['12.4']
            sdk.update_workspace(workspaceId=wid, workspaceDataSources=['CLOUDWATCH'])
            assert sdk.describe_workspace(workspaceId=wid)['workspace']['dataSources'] == ['CLOUDWATCH']
            assert sdk.describe_workspace_configuration(workspaceId=wid)['configuration'] == '{"plugins":{"pluginAdminEnabled":true}}'

            # Permissions: one role per user or group, errors per instruction with HTTP 200.
            assert sdk.update_permissions(workspaceId=wid, updateInstructionBatch=[
                {'action': 'ADD', 'role': 'ADMIN', 'users': [user(1)]},
                {'action': 'ADD', 'role': 'EDITOR', 'users': [user(2), user(3, 'SSO_GROUP')]},
                {'action': 'ADD', 'role': 'VIEWER', 'users': [user(4), user(5)]}])['errors'] == []
            assert len(permissions(sdk, wid)) == 5
            assert permissions(sdk, wid, userType='SSO_GROUP') == [('EDITOR', 'SSO_GROUP', user(3)['id'])]
            assert permissions(sdk, wid, userId=user(1)['id']) == [('ADMIN', 'SSO_USER', user(1)['id'])]
            assert permissions(sdk, wid, groupId=user(1)['id']) == []
            errors = sdk.update_permissions(workspaceId=wid, updateInstructionBatch=[
                {'action': 'ADD', 'role': 'EDITOR', 'users': [user(1)]},
                {'action': 'REVOKE', 'role': 'ADMIN', 'users': [user(2)]}])['errors']
            assert [error['code'] for error in errors] == [409, 404] and errors[0]['causedBy']['users'] == [user(1)], errors
            assert sdk.update_permissions(workspaceId=wid, updateInstructionBatch=[
                {'action': 'REVOKE', 'role': 'ADMIN', 'users': [user(1)]}, {'action': 'ADD', 'role': 'EDITOR', 'users': [user(1)]}])['errors'] == []
            assert permissions(sdk, wid, userId=user(1)['id']) == [('EDITOR', 'SSO_USER', user(1)['id'])]
            refused('ValidationException', lambda: sdk.update_permissions(workspaceId=wid, updateInstructionBatch=[{'action': 'ADD', 'role': 'ADMIN', 'users': [{'id': 'not an id', 'type': 'SSO_USER'}]}]), 400)
            refused('ValidationException', lambda: sdk.list_permissions(workspaceId=wid, userId=user(1)['id'], groupId=user(3)['id']), 400)
            refused('ResourceNotFoundException', lambda: sdk.list_permissions(workspaceId='g-0123456789'), 404)

            # Nothing a Grafana server would have to produce is served.
            refused('UnknownOperationException', lambda: sdk.create_workspace_api_key(workspaceId=wid, keyName='k', keyRole='VIEWER', secondsToLive=60), 501)
            refused('UnknownOperationException', lambda: sdk.create_workspace_service_account(workspaceId=wid, name='sa', grafanaRole='VIEWER'), 501)
            refused('UnknownOperationException', lambda: sdk.describe_workspace_authentication(workspaceId=wid), 501)

            # A participant needs each documented action, including iam:PassRole on the workspace role.
            arn = 'arn:aws:grafana:us-east-1:000000000000:/workspaces/' + wid
            a.control('PUT', '/_simulator/v1/iam/principals/grafana-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['grafana:ListPermissions', 'grafana:DescribeWorkspaceConfiguration', 'grafana:ListVersions', 'grafana:CreateWorkspace'], 'Resource': '*'}]})
            reader = a.client('grafana', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'grafana-reader'})['AccessToken'])
            assert len(reader.list_permissions(workspaceId=wid)['permissions']) == 5
            assert reader.describe_workspace_configuration(workspaceId=wid)['grafanaVersion'] == '10.4'
            assert reader.list_versions()['grafanaVersions'] == ['9.4', '10.4', '12.4']
            refused('AccessDeniedException', lambda: reader.list_versions(workspaceId=wid), 403)
            refused('AccessDeniedException', lambda: reader.update_permissions(workspaceId=wid, updateInstructionBatch=[{'action': 'ADD', 'role': 'ADMIN', 'users': [user(9)]}]), 403)
            refused('AccessDeniedException', lambda: reader.update_workspace_configuration(workspaceId=wid, configuration='{}'), 403)
            refused('AccessDeniedException', lambda: reader.update_permissions(workspaceId='g-0123456789', updateInstructionBatch=[]), 403)
            refused('AccessDeniedException', lambda: reader.create_workspace(**workspace()), 403)
            a.control('PUT', '/_simulator/v1/iam/principals/grafana-admin/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'grafana:*', 'Resource': '*'}, {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': ROLE},
                {'Effect': 'Deny', 'Action': 'grafana:UpdatePermissions', 'Resource': arn}]})
            admin = a.client('grafana', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'grafana-admin'})['AccessToken'])
            second = admin.create_workspace(**workspace())['workspace']['id']
            assert admin.update_permissions(workspaceId=second, updateInstructionBatch=[{'action': 'ADD', 'role': 'ADMIN', 'users': [user(9)]}])['errors'] == []
            refused('AccessDeniedException', lambda: admin.update_permissions(workspaceId=wid, updateInstructionBatch=[{'action': 'ADD', 'role': 'ADMIN', 'users': [user(9)]}]), 403)
            refused('AccessDeniedException', lambda: admin.update_workspace(workspaceId=second, workspaceRoleArn='arn:aws:iam::000000000000:role/other'), 403)
            assert permissions(sdk, wid, userId=user(9)['id']) == []

            # Regions and teams are separate.
            tokyo = a.client('grafana', region='ap-northeast-1')
            assert tokyo.list_workspaces()['workspaces'] == []
            refused('ResourceNotFoundException', lambda: tokyo.list_permissions(workspaceId=wid), 404)
            refused('ResourceNotFoundException', lambda: tokyo.describe_workspace_configuration(workspaceId=wid), 404)
            other = b.client('grafana')
            assert other.list_workspaces()['workspaces'] == []
            refused('ResourceNotFoundException', lambda: other.list_permissions(workspaceId=wid), 404)
            try:
                b.client('grafana', token=a.token).list_workspaces()
                raise AssertionError('a token from another team was accepted')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401

            # State survives a restart of the same process database.
            before = permissions(sdk, wid)
            a.stop()
            a.start()
            sdk = a.client('grafana')
            assert permissions(sdk, wid) == before and len(before) == 5
            got = sdk.describe_workspace_configuration(workspaceId=wid)
            assert got['configuration'] == '{"plugins":{"pluginAdminEnabled":true}}' and got['grafanaVersion'] == '10.4', got
            assert permissions(sdk, second) == [('ADMIN', 'SSO_USER', user(9)['id'])]

            # Deleting a workspace removes its permissions and configuration.
            for workspace_id in (wid, second):
                assert sdk.delete_workspace(workspaceId=workspace_id)['workspace']['status'] == 'DELETING'
            assert sdk.list_workspaces()['workspaces'] == []
            refused('ResourceNotFoundException', lambda: sdk.list_permissions(workspaceId=wid), 404)
            refused('ResourceNotFoundException', lambda: sdk.describe_workspace_configuration(workspaceId=wid), 404)
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()
    print('Grafana workspace configuration, version list and upgrade, permissions with instruction errors and pagination, refusals, participant policy with iam:PassRole, Region and team isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()
