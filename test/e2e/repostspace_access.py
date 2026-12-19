"""Drive re:Post Private access records through the pinned boto3 client against the built binary."""
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team, refused


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-repost-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-repost-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            sdk = a.client('repostspace')
            space = sdk.create_space(name='ops', subdomain='ops', tier='BASIC')['spaceId']
            other = sdk.create_space(name='audit', subdomain='audit', tier='BASIC')['spaceId']
            channel = sdk.create_channel(spaceId=space, channelName='general')['channelId']
            sdk.register_admin(spaceId=space, adminId='admin-1')
            added = sdk.batch_add_role(spaceId=space, accessorIds=['user-1', 'user-2'], role='MODERATOR')
            assert added['addedAccessorIds'] == ['user-1', 'user-2'] and added['errors'] == []
            sdk.batch_add_channel_role_to_accessors(spaceId=space, channelId=channel, accessorIds=['user-1'], channelRole='ASKER')
            got = sdk.get_space(spaceId=space)
            assert got['userAdmins'] == ['admin-1'] and got['roles'] == {'user-1': ['MODERATOR'], 'user-2': ['MODERATOR']}, got
            assert 'groupAdmins' not in got
            assert sdk.get_channel(spaceId=space, channelId=channel)['channelRoles'] == {'user-1': ['ASKER']}
            assert 'userAdmins' not in sdk.get_space(spaceId=other)
            # An invitation would send email; nothing is sent, so the call is refused.
            refused('UnknownOperationException', lambda: sdk.send_invites(spaceId=space, accessorIds=['user-1'], title='Join', body='Please join'), 501)
            # A channel of another space is not reachable through this space.
            foreign = sdk.create_channel(spaceId=other, channelName='private')['channelId']
            refused('ResourceNotFoundException', lambda: sdk.batch_add_channel_role_to_accessors(
                spaceId=space, channelId=foreign, accessorIds=['user-1'], channelRole='ASKER'), 404)
            # A participant allowed to administer one space only cannot touch the other.
            a.control('PUT', '/_simulator/v1/iam/principals/space-admin/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['repostspace:GetSpace', 'repostspace:RegisterAdmin', 'repostspace:BatchAddRole'],
                 'Resource': 'arn:aws:repostspace:us-east-1:000000000000:space/' + space}]})
            token = a.control('POST', '/_simulator/v1/access', {'Principal': 'space-admin'})['AccessToken']
            limited = a.client('repostspace', token=token)
            limited.register_admin(spaceId=space, adminId='admin-2')
            refused('AccessDeniedException', lambda: limited.register_admin(spaceId=other, adminId='admin-2'), 403)
            refused('AccessDeniedException', lambda: limited.batch_remove_role(spaceId=space, accessorIds=['user-1'], role='MODERATOR'), 403)
            refused('AccessDeniedException', lambda: limited.batch_add_role(spaceId=other, accessorIds=['x'], role='EXPERT'), 403)
            assert 'userAdmins' not in sdk.get_space(spaceId=other) and sdk.get_space(spaceId=space)['roles']['user-1'] == ['MODERATOR']
            # Another Region and another team hold their own records.
            assert a.client('repostspace', region='ap-northeast-1').list_spaces()['spaces'] == []
            assert b.client('repostspace').list_spaces()['spaces'] == []
            try:
                b.client('repostspace', token=a.token).list_spaces()
                raise AssertionError('a token from another team was accepted')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401
            a.stop()
            a.start()
            sdk = a.client('repostspace')
            got = sdk.get_space(spaceId=space)
            assert got['userAdmins'] == ['admin-1', 'admin-2'] and got['roles']['user-2'] == ['MODERATOR'], got
            assert sdk.get_channel(spaceId=space, channelId=channel)['channelRoles'] == {'user-1': ['ASKER']}
            sdk.batch_remove_role(spaceId=space, accessorIds=['user-1', 'user-2'], role='MODERATOR')
            sdk.deregister_admin(spaceId=space, adminId='admin-1')
            sdk.deregister_admin(spaceId=space, adminId='admin-2')
            sdk.batch_remove_channel_role_from_accessors(spaceId=space, channelId=channel, accessorIds=['user-1'], channelRole='ASKER')
            got = sdk.get_space(spaceId=space)
            assert 'roles' not in got and 'userAdmins' not in got
            assert 'channelRoles' not in sdk.get_channel(spaceId=space, channelId=channel)
            sdk.delete_space(spaceId=space)
            sdk.delete_space(spaceId=other)
            assert sdk.list_spaces()['spaces'] == []
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
    print('re:Post Private administrators, space and channel roles, scoped denial, restart, team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
