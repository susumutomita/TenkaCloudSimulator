"""Exercise the signed Cognito group APIs using stock boto3 and two ephemeral local teams.

Set SIMULATOR_BINARY and SIMULATOR_BINARY_SHA256 to the verified build. The
fixture uses the CLI's generated private token only as its explicit local
signing credential. Temporary role credentials stay in memory.
"""
from contextlib import ExitStack
import json
import os
from pathlib import Path
import tempfile

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

from azure_queue_cli import running_cli, verify_binary
from sts_session_lifecycle import TRUST

REGION = 'us-east-1'


def client(stack, session, team, service, credentials=None):
    keys = credentials or {'aws_access_key_id': 'TCSIMOPERATOR', 'aws_secret_access_key': team.token}
    sdk = session.client(service, endpoint_url=team.endpoint, region_name=REGION,
        config=Config(proxies={}, retries={'total_max_attempts': 1}, connect_timeout=3, read_timeout=6), **keys)
    stack.callback(sdk.close)
    def before_send(request, **kwargs):
        assert request.url == team.endpoint + '/' and request.method == 'POST'
        assert request.headers['Authorization'].startswith(b'AWS4-HMAC-SHA256 ')
        assert all(name not in request.headers for name in (
            'X-Simulator-Principal', 'X-Simulator-Token', 'Cookie', 'X-Simulator-Service'))
    sdk.meta.events.register('before-send.' + sdk.meta.service_model.service_id.hyphenize(), before_send)
    return sdk


def refused(fn, code, status, **fields):
    try:
        fn(**fields)
    except ClientError as error:
        assert error.response['Error']['Code'] == code
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status
        return
    raise AssertionError('expected ' + code)


def new_pool(sdk):
    return sdk.create_user_pool(PoolName='practice-group-directory')['UserPool']


def selected(pool, group):
    return {'UserPoolId': pool['Id'], 'GroupName': group}


def exercise(binary, directory):
    session = boto3.Session()
    with running_cli(binary, directory/'peer') as peer, ExitStack() as peer_stack:
        remote = client(peer_stack, session, peer, 'cognito-idp')
        p = new_pool(remote)
        peer_stack.callback(remote.delete_user_pool, UserPoolId=p['Id'])
        peer_key = selected(p, 'operators')
        other = remote.create_group(**peer_key, Description='independent')['Group']
        with running_cli(binary, directory/'owner') as owner, ExitStack() as stack:
            cognito = client(stack, session, owner, 'cognito-idp')
            pool = new_pool(cognito)
            wide = selected(pool, '🌿' * 128)
            full = '🌱' * 2048
            assert cognito.create_group(**wide, Description=full)['Group']['Description'] == full
            assert cognito.update_group(**wide, Description=full, Precedence=0)['Group']['Precedence'] == 0
            refused(cognito.update_group, 'InvalidParameterException', 400, **wide, Description=full + '🌱')
            assert cognito.get_group(**wide)['Group']['Description'] == full
            cognito.delete_group(**wide)
            key = selected(pool, 'operators')
            created = cognito.create_group(**key, Precedence=0)['Group']
            assert created['Precedence'] == 0 and 'RoleArn' not in created and 'Description' not in created
            refused(cognito.create_group, 'GroupExistsException', 400, **key)
            cognito.create_group(**selected(pool, 'members'))
            changed = cognito.update_group(**key, Description='updated')['Group']
            assert changed['CreationDate'] == created['CreationDate'] and changed['Precedence'] == 0
            assert changed['Description'] == 'updated'
            assert cognito.get_group(**key)['Group'] == changed
            assert cognito.list_groups(UserPoolId=pool['Id'], Limit=0)['Groups'] == []
            page = cognito.list_groups(UserPoolId=pool['Id'], Limit=1)
            assert page['Groups'][0]['GroupName'] == 'members'
            cursor = page['NextToken']
            last = cognito.list_groups(UserPoolId=pool['Id'], Limit=1, NextToken=cursor)
            assert last['Groups'] == [changed] and 'NextToken' not in last
            iam = client(stack, session, owner, 'iam')
            sts = client(stack, session, owner, 'sts')
            role = iam.create_role(RoleName='PoolGroupReader', AssumeRolePolicyDocument=json.dumps(TRUST))['Role']
            stack.callback(iam.delete_role, RoleName=role['RoleName'])
            policy = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow',
                     'Action': ['cognito-idp:GetGroup','cognito-idp:ListGroups'], 'Resource':pool['Arn']}]}
            iam.put_role_policy(RoleName=role['RoleName'], PolicyName='groups', PolicyDocument=json.dumps(policy))
            stack.callback(iam.delete_role_policy, RoleName=role['RoleName'], PolicyName='groups')
            issued = sts.assume_role(RoleArn=role['Arn'], RoleSessionName='group-reader', DurationSeconds=900)['Credentials']
            reader = client(stack, session, owner, 'cognito-idp', {'aws_access_key_id':issued['AccessKeyId'],
                'aws_secret_access_key':issued['SecretAccessKey'], 'aws_session_token':issued['SessionToken']})
            assert reader.get_group(**key)['Group'] == changed
            refused(reader.delete_group, 'AccessDeniedException', 403, **key)
            refused(reader.list_groups, 'InvalidParameterException', 400, UserPoolId=pool['Id'],Limit=1,NextToken=cursor)
            assert remote.get_group(**peer_key)['Group'] == other
        with running_cli(binary, directory/'owner') as reopened, ExitStack() as stack:
            cognito = client(stack, session, reopened, 'cognito-idp')
            assert cognito.get_group(**key)['Group'] == changed
            refused(cognito.list_groups, 'InvalidParameterException', 400, UserPoolId=pool['Id'],Limit=1,NextToken=cursor)
            cognito.delete_group(**key)
            refused(cognito.get_group,'ResourceNotFoundException',400,**key)
            cognito.delete_user_pool(UserPoolId=pool['Id'])
            refused(cognito.list_groups,'ResourceNotFoundException',400,UserPoolId=pool['Id'])
            assert remote.get_group(**peer_key)['Group'] == other


if __name__ == '__main__':
    binary = verify_binary(os.environ.get('SIMULATOR_BINARY', 'dist/tenkacloud-simulator'),
                           os.environ.get('SIMULATOR_BINARY_SHA256'))
    with tempfile.TemporaryDirectory(prefix='cognito-groups-') as directory:
        exercise(binary, Path(directory))
    print('Cognito groups: five SDK operations, signed role denial, isolation, reopen and cleanup passed.')
