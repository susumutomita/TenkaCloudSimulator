"""Signed Cognito administrator directory SDK workflow on two private local teams."""
from contextlib import ExitStack
import json
import os
from pathlib import Path
import tempfile
from uuid import UUID

import boto3

from azure_queue_cli import running_cli, verify_binary
from cognito_groups import client, new_pool, refused
from sts_session_lifecycle import TRUST


def create_user(sdk, pool, name):
    response = sdk.admin_create_user(UserPoolId=pool, Username=name, MessageAction='SUPPRESS')
    user = response['User']
    assert user['UserStatus'] == 'FORCE_CHANGE_PASSWORD' and user['Enabled']
    assert user['Username'] == name and user['UserLastModifiedDate'] == user['UserCreateDate']
    assert len(user['Attributes']) == 1 and user['Attributes'][0]['Name'] == 'sub'
    assert UUID(subject(user)).version == 4
    return user


def subject(user):
    return user['Attributes'][0]['Value']


def directory(sdk):
    pool = new_pool(sdk)
    first = create_user(sdk, pool['Id'], 'alpha')
    second = create_user(sdk, pool['Id'], 'beta')
    group = sdk.create_group(UserPoolId=pool['Id'], GroupName='readers', Precedence=0)['Group']
    for user in (first, second):
        sdk.admin_add_user_to_group(UserPoolId=pool['Id'], Username=subject(user), GroupName='readers')
    return pool, first, second, group


def read_directory(sdk, pool, first, second, group):
    key = {'UserPoolId': pool['Id']}
    found = sdk.admin_get_user(**key, Username=subject(first))
    assert found['Username'] == first['Username'] and found['UserAttributes'] == first['Attributes']
    assert found['UserCreateDate'] == first['UserCreateDate']
    groups = sdk.admin_list_groups_for_user(**key, Username=first['Username'])['Groups']
    assert groups == [group]
    page = sdk.list_users_in_group(**key, GroupName='readers', Limit=1)
    assert page['Users'] == [first] and page['NextToken']
    last = sdk.list_users_in_group(**key, GroupName='readers', Limit=1, NextToken=page['NextToken'])
    assert last['Users'] == [second] and 'NextToken' not in last
    return page['NextToken']


def restricted_reader(stack, session, team, pool):
    iam = client(stack, session, team, 'iam')
    sts = client(stack, session, team, 'sts')
    role = iam.create_role(RoleName='DirectoryReader', AssumeRolePolicyDocument=json.dumps(TRUST))['Role']
    stack.callback(iam.delete_role, RoleName=role['RoleName'])
    policy = {'Version':'2012-10-17', 'Statement':[{'Effect':'Allow', 'Action':[
        'cognito-idp:AdminGetUser', 'cognito-idp:ListUsersInGroup'], 'Resource':pool['Arn']},
        {'Effect':'Deny', 'Action':'cognito-idp:AdminDeleteUser', 'Resource':'*'}]}
    iam.put_role_policy(RoleName=role['RoleName'], PolicyName='Directory', PolicyDocument=json.dumps(policy))
    stack.callback(iam.delete_role_policy, RoleName=role['RoleName'], PolicyName='Directory')
    temp = sts.assume_role(RoleArn=role['Arn'], RoleSessionName='directory-reader', DurationSeconds=900)['Credentials']
    return client(stack, session, team, 'cognito-idp', {'aws_access_key_id':temp['AccessKeyId'],
        'aws_secret_access_key':temp['SecretAccessKey'], 'aws_session_token':temp['SessionToken']})


def exercise(binary, base):
    session = boto3.Session()
    with running_cli(binary, base/'peer') as peer, ExitStack() as peer_scope:
        remote = client(peer_scope, session, peer, 'cognito-idp')
        foreign = directory(remote)
        peer_scope.callback(remote.delete_user_pool, UserPoolId=foreign[0]['Id'])
        with running_cli(binary, base/'owner') as owner, ExitStack() as scope:
            sdk = client(scope, session, owner, 'cognito-idp')
            pool, first, second, group = directory(sdk)
            key = {'UserPoolId':pool['Id']}
            sub = subject(first)
            assert sub != subject(foreign[1])
            token = read_directory(sdk, pool, first, second, group)
            reader = restricted_reader(scope, session, owner, pool)
            assert reader.admin_get_user(**key, Username='alpha')['UserAttributes'] == first['Attributes']
            refused(reader.admin_delete_user, 'AccessDeniedException', 403, **key, Username='alpha')
            refused(reader.admin_add_user_to_group, 'AccessDeniedException', 403, **key, Username='missing', GroupName='readers')
            refused(reader.list_users_in_group, 'InvalidParameterException', 400, **key, GroupName='readers', Limit=1, NextToken=token)
            refused(sdk.admin_create_user, 'UsernameExistsException', 400, **key, Username='alpha', MessageAction='SUPPRESS')
            read_directory(remote, *foreign)
        with running_cli(binary, base/'owner') as reopened, ExitStack() as scope:
            sdk = client(scope, session, reopened, 'cognito-idp')
            scope.callback(sdk.delete_user_pool, **key)
            read_directory(sdk, pool, first, second, group)
            refused(sdk.list_users_in_group, 'InvalidParameterException', 400, **key, GroupName='readers', Limit=1, NextToken=token)
            sdk.admin_remove_user_from_group(**key, Username=sub, GroupName='readers')
            assert sdk.list_users_in_group(**key, GroupName='readers')['Users'] == [second]
            assert sdk.admin_list_groups_for_user(**key, Username='alpha')['Groups'] == []
            sdk.admin_add_user_to_group(**key, Username=sub, GroupName='readers')
            sdk.admin_delete_user(**key, Username=sub)
            refused(sdk.admin_get_user, 'UserNotFoundException', 400, **key, Username=sub)
            refused(sdk.admin_create_user, 'UsernameExistsException', 400, **key, Username=sub, MessageAction='SUPPRESS')
            recreated = create_user(sdk, pool['Id'], 'alpha')
            assert subject(recreated) != sub
            assert sdk.admin_list_groups_for_user(**key, Username='alpha')['Groups'] == []
            sdk.delete_group(**key, GroupName='readers')
            assert sdk.admin_list_groups_for_user(**key, Username=subject(second))['Groups'] == []
            sdk.create_group(**key, GroupName='readers')
            assert sdk.list_users_in_group(**key, GroupName='readers')['Users'] == []
            read_directory(remote, *foreign)


if __name__ == '__main__':
    exe = verify_binary(os.environ.get('SIMULATOR_BINARY', 'dist/tenkacloud-simulator'),
                        os.environ.get('SIMULATOR_BINARY_SHA256'))
    with tempfile.TemporaryDirectory(prefix='cognito-directory-') as workspace:
        exercise(exe, Path(workspace))
    print('Cognito native directory: seven SDK operations, signed scope, physical subjects, two teams, restart and cleanup passed.')
