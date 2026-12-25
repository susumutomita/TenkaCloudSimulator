"""Drive the AWS Wickr directory with boto3 against the built binary.

The boto3 of scripts/requirements-test.txt has no Wickr client. It needs the
packages of test/e2e/requirements-newer-models.txt, with which the service-scripts
job of a manual CI run starts it (service_scripts.py --newer).
"""
from pathlib import Path
import secrets
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import CALLED, Team, call, refused

ARN = 'arn:aws:wickr:us-east-1:000000000000:network/'


def signed_in(team, name, *statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': list(statements)})
    return team.client('wickr', team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken'])


def allow(actions, resource='*', **more):
    return {'Effect': 'Allow', 'Action': actions, 'Resource': resource, **more}


def invalid(function, field):
    try:
        function()
    except ClientError as error:
        answer = error.response
        assert answer['Error']['Code'] == 'ValidationError' and answer['ResponseMetadata']['HTTPStatusCode'] == 422, answer
        assert [reason['field'] for reason in answer['reasons']] == [field], answer
        return
    raise AssertionError('expected ValidationError about ' + field)


def directory(wickr, password):
    """A network with a group, users and a bot; returns the IDs."""
    red = call(wickr, 'create_network', networkName='red', accessLevel='PREMIUM', tags={'team': 'red'}, clientToken='one')['networkId']
    assert wickr.create_network(networkName='red', accessLevel='PREMIUM', tags={'team': 'red'}, clientToken='one')['networkId'] == red
    invalid(lambda: wickr.create_network(networkName='green', accessLevel='PREMIUM', clientToken='one'), 'clientToken')
    invalid(lambda: wickr.create_network(networkName='x' * 21, accessLevel='PREMIUM'), 'networkName')
    invalid(lambda: wickr.create_network(networkName='x', accessLevel='STANDARD', enablePremiumFreeTrial=True), 'enablePremiumFreeTrial')
    call(wickr, 'update_network', networkId=red, networkName='crimson')
    network = call(wickr, 'get_network', networkId=red)
    assert network['networkArn'] == ARN + red and network['networkName'] == 'crimson' and network['tags'] == {'team': 'red'}, network
    call(wickr, 'tag_resource', arn=ARN + red, tags={'extra': 'x'})
    call(wickr, 'untag_resource', arn=ARN + red, tagKeys=['extra'])
    assert call(wickr, 'list_tags_for_resource', arn=ARN + red)['tags'] == {'team': 'red'}
    assert [n['networkId'] for n in call(wickr, 'list_networks')['networks']] == [red]

    call(wickr, 'update_network_settings', networkId=red, settings={'enableClientMetrics': True, 'readReceiptConfig': {'status': 'FORCE_ENABLED'}})
    settings = {s['optionName']: s['value'] for s in call(wickr, 'get_network_settings', networkId=red)['settings']}
    assert settings == {'dataRetention': 'false', 'enableClientMetrics': 'true', 'enableTrustedDataFormat': 'false', 'readReceiptConfig': '{"status":"FORCE_ENABLED"}'}, settings
    invalid(lambda: wickr.update_network_settings(networkId=red, settings={'dataRetention': True}), 'settings.dataRetention')

    home = call(wickr, 'list_security_groups', networkId=red)['securityGroups'][0]
    assert home['isDefault'] and home['name'] == 'Default', home
    ops = call(wickr, 'create_security_group', networkId=red, name='ops', securityGroupSettings={'lockoutThreshold': 5})['securityGroup']['id']
    changed = call(wickr, 'update_security_group', networkId=red, groupId=ops, name='field', securityGroupSettings={'globalFederation': True})['securityGroup']
    assert changed['name'] == 'field' and changed['securityGroupSettings']['lockoutThreshold'] == 5, changed
    invalid(lambda: wickr.update_security_group(networkId=red, groupId=ops, securityGroupSettings={'forceOpenAccess': True}), 'securityGroupSettings.forceOpenAccess')
    wickr.update_security_group(networkId=red, groupId=ops, securityGroupSettings={'enableFileDownload': True, 'maxAutoDownloadSize': 512000})
    off = wickr.update_security_group(networkId=red, groupId=ops, securityGroupSettings={'enableFileDownload': False})['securityGroup']['securityGroupSettings']
    assert off['enableFileDownload'] is False and 'maxAutoDownloadSize' not in off, off

    made = call(wickr, 'batch_create_user', networkId=red, users=[
        {'username': name, 'firstName': name.title(), 'securityGroupIds': [ops]} for name in ('ana', 'bo', 'cy', 'ana')])
    users = {u['username']: u['userId'] for u in made['successful']}
    assert sorted(users) == ['ana', 'bo', 'cy'] and [f['userId'] for f in made['failed']] == [users['ana']], made
    # A user is in one security group.
    failed = wickr.batch_create_user(networkId=red, users=[{'username': 'di', 'securityGroupIds': [ops, home['id']]}])
    assert failed['successful'] == [] and [(f['userId'], f['field']) for f in failed['failed']] == [('', 'securityGroupIds')], failed
    invalid(lambda: wickr.update_user(networkId=red, userId=users['bo'], userDetails={'securityGroupIds': [ops, home['id']]}), 'userDetails.securityGroupIds')
    call(wickr, 'update_user', networkId=red, userId=users['bo'], userDetails={'lastName': 'Li'})
    call(wickr, 'batch_toggle_user_suspend_status', networkId=red, suspend=True, userIds=[users['cy']])
    assert call(wickr, 'get_user', networkId=red, userId=users['bo'])['lastName'] == 'Li'
    pages = [[u['username'] for u in page['users']] for page in wickr.get_paginator('list_users').paginate(
        networkId=red, sortFields='username', sortDirection='ASC', PaginationConfig={'PageSize': 2})]
    CALLED.setdefault('wickr', set()).add('ListUsers')
    assert pages == [['ana', 'bo'], ['cy']], pages
    suspended = wickr.get_user(networkId=red, userId=users['cy'])
    assert suspended['suspended'] and suspended['status'] == 1, suspended
    unames = [u['uname'] for u in wickr.list_users(networkId=red, username='ANA')['users']]
    assert [u['username'] for u in call(wickr, 'batch_lookup_user_uname', networkId=red, unames=unames)['successful']] == ['ana']
    count = call(wickr, 'get_users_count', networkId=red)
    assert (count['pending'], count['active'], count['total'], count['remaining']) == (3, 0, 3, 27), count
    assert call(wickr, 'list_devices_for_user', networkId=red, userId=users['ana'])['devices'] == []

    invalid(lambda: wickr.create_bot(networkId=red, username='news', groupId=ops, challenge=password), 'username')
    bot = call(wickr, 'create_bot', networkId=red, username='newsbot', groupId=ops, challenge=password)['botId']
    call(wickr, 'update_bot', networkId=red, botId=bot, displayName='News', challenge=password + 'b')
    got = call(wickr, 'get_bot', networkId=red, botId=bot)
    assert got['displayName'] == 'News' and got['hasChallenge'] and got['groupId'] == ops, got
    assert call(wickr, 'get_bots_count', networkId=red)['total'] == 1 and len(call(wickr, 'list_bots', networkId=red)['bots']) == 1
    group = call(wickr, 'get_security_group', networkId=red, groupId=ops)['securityGroup']
    assert group['botMembers'] == 1 and group['activeMembers'] == 0, group
    assert len(call(wickr, 'list_security_group_users', networkId=red, groupId=ops)['users']) == 3

    # There are no messages, so there are no guests, and nothing for the operations that need another party.
    assert call(wickr, 'list_guest_users', networkId=red)['guestlist'] == []
    assert call(wickr, 'list_blocked_guest_users', networkId=red)['blocklist'] == []
    assert call(wickr, 'get_guest_user_history_count', networkId=red)['history'] == []
    refused('ResourceNotFoundError', lambda: wickr.update_guest_user(networkId=red, usernameHash='abc', block=True), 404)
    CALLED['wickr'].add('UpdateGuestUser')
    for operation, inputs in {'get_oidc_info': {}, 'get_opentdf_config': {}, 'get_data_retention_bot': {},
                              'batch_reset_devices_for_user': {'userId': users['ana'], 'appIds': ['1']}}.items():
        refused('UnknownOperationException', lambda: getattr(wickr, operation)(networkId=red, **inputs), 501)
    return red, home['id'], ops, users, bot


def denials(team, red):
    reader = signed_in(team, 'wickr-reader', allow(['wickr:Get*', 'wickr:ListUsers'], ARN + red))
    assert reader.get_network(networkId=red)['networkId'] == red and len(reader.list_users(networkId=red)['users']) == 3
    for denied in (lambda: reader.delete_network(networkId=red), lambda: reader.list_networks(), lambda: reader.get_network(networkId='00000000'),
                   lambda: reader.update_network(networkId=red, networkName='x'), lambda: reader.create_network(networkName='x', accessLevel='STANDARD')):
        refused('ForbiddenError', denied, 403)
    # Without wickr:TagResource, a network with tags is refused.
    maker = signed_in(team, 'wickr-maker', allow('wickr:CreateNetwork'))
    refused('ForbiddenError', lambda: maker.create_network(networkName='x', accessLevel='STANDARD', tags={'a': 'b'}), 403)
    renamer = signed_in(team, 'wickr-renamer', allow('wickr:UpdateNetworkDetails', ARN + red))
    renamer.update_network(networkId=red, networkName='crimson')
    # A condition on a tag grants nothing, although the tag is there.
    tagged = signed_in(team, 'wickr-tagged', allow('wickr:GetNetwork', Condition={'StringEquals': {'aws:ResourceTag/team': 'red'}}))
    refused('ForbiddenError', lambda: tagged.get_network(networkId=red), 403)


def main():
    password = secrets.token_hex(16)
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            red, home, ops, users, bot = directory(team.client('wickr'), password)
            denials(team, red)
            assert len(team.client('wickr').list_networks()['networks']) == 1
            stranger = other.client('wickr')
            assert stranger.list_networks()['networks'] == []
            refused('ResourceNotFoundError', lambda: stranger.get_network(networkId=red), 404)
            assert team.client('wickr', region='ap-northeast-1').list_networks()['networks'] == []

            team.stop()
            for file in Path(first).iterdir():
                assert password.encode() not in file.read_bytes(), f'{file.name} has the password of a bot'
            team.start()
            wickr = team.client('wickr')
            assert wickr.get_network(networkId=red)['networkName'] == 'crimson'
            assert wickr.create_network(networkName='red', accessLevel='PREMIUM', tags={'team': 'red'}, clientToken='one')['networkId'] == red
            assert wickr.get_user(networkId=red, userId=users['bo'])['lastName'] == 'Li'

            invalid(lambda: wickr.delete_security_group(networkId=red, groupId=home), 'groupId')
            call(wickr, 'delete_security_group', networkId=red, groupId=ops)
            assert wickr.get_user(networkId=red, userId=users['ana'])['securityGroupIds'] == [home]
            assert wickr.get_bot(networkId=red, botId=bot)['groupId'] == home
            gone = call(wickr, 'batch_delete_user', networkId=red, userIds=[users['ana'], '7'])
            assert [u['userId'] for u in gone['successful']] == [users['ana']] and [u['userId'] for u in gone['failed']] == ['7'], gone
            refused('ResourceNotFoundError', lambda: wickr.get_user(networkId=red, userId=users['ana']), 404)
            call(wickr, 'delete_bot', networkId=red, botId=bot)
            refused('ResourceNotFoundError', lambda: wickr.get_bot(networkId=red, botId=bot), 404)
            call(wickr, 'delete_network', networkId=red)
            assert wickr.list_networks()['networks'] == []
            for left in (lambda: wickr.get_network(networkId=red), lambda: wickr.get_user(networkId=red, userId=users['bo']),
                         lambda: wickr.list_security_groups(networkId=red), lambda: wickr.list_tags_for_resource(arn=ARN + red)):
                refused('ResourceNotFoundError', left, 404)
        finally:
            for one in (team, other):
                if one.process is not None:
                    one.stop()
    assert len(CALLED['wickr']) == 35, sorted(CALLED['wickr'])
    print('AWS Wickr: 35 operations passed through boto3')


if __name__ == '__main__':
    main()
