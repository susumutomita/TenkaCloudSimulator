"""Drive WorkMail organizations, users and mailbox metadata with boto3 across a restart.

Run by hand against dist/tenkacloud-simulator (it is not a CI step; the
aws_catalog_fixtures.py sweep runs the shorter workmail fixture). No mail is
received, stored or sent: a mailbox is its state, address and quota, and its
size is always 0 MB. The run also covers a participant with a narrowed
policy and an explicit deny, a second team with its own process, database and
token, and a client that disconnects in the middle of a request body.
"""
import json
import socket
import tempfile
import urllib.error
import urllib.request

from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
from aws_catalog import Team, call, refused


def users(sdk, org, **filters):
    """Every user of the organization, through the SDK paginator, two per page."""
    pages = sdk.get_paginator('list_users').paginate(OrganizationId=org, PaginationConfig={'PageSize': 2}, **filters)
    return [user['Name'] for page in pages for user in page['Users']]


def disconnect_mid_body(team, org):
    """Send a signed CreateUser whose body stops short, then close the socket."""
    body = json.dumps({'OrganizationId': org, 'Name': 'never-stored', 'DisplayName': 'Never'}).encode()
    request = AWSRequest(method='POST', url=team.endpoint + '/', data=body,
                         headers={'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': 'WorkMailService.CreateUser',
                                  'X-Simulator-Token': team.token})
    SigV4Auth(Credentials('TCSIMCATALOG', 'dummy-local-only'), 'workmail', 'us-east-1').add_auth(request)
    prepared = request.prepare()
    head = f'POST / HTTP/1.1\r\nHost: 127.0.0.1:{team.port}\r\n'
    head += ''.join(f'{name}: {value}\r\n' for name, value in prepared.headers.items())
    with socket.create_connection(('127.0.0.1', team.port), timeout=5) as connection:
        connection.sendall(head.encode() + b'\r\n' + body[:10])


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_directory:
        team, other = Team(directory), Team(other_directory)
        team.start()
        other.start()
        try:
            sdk = team.client('workmail')
            org = call(sdk, 'create_organization', Alias='Mailroom')['OrganizationId']
            described = call(sdk, 'describe_organization', OrganizationId=org)
            assert described['State'] == 'Active' and described['DefaultMailDomain'] == 'mailroom.awsapps.com', described
            ids = {}
            for name in ['ann', 'bob', 'cy', 'dee', 'eve']:
                ids[name] = call(sdk, 'create_user', OrganizationId=org, Name=name, DisplayName=name.title())['UserId']
            refused('NameAvailabilityException', lambda: sdk.create_user(OrganizationId=org, Name='ann', DisplayName='Again'), 400)
            refused('InvalidParameterException', lambda: sdk.create_user(OrganizationId=org, Name='p', DisplayName='P', Role='SYSTEM_USER'), 400)
            assert users(sdk, org) == ['ann', 'bob', 'cy', 'dee', 'eve']

            # Enable two mailboxes; the address must be on the organization's domain and unused.
            refused('MailDomainNotFoundException', lambda: sdk.register_to_work_mail(OrganizationId=org, EntityId='ann', Email='ann@example.com'), 400)
            call(sdk, 'register_to_work_mail', OrganizationId=org, EntityId='ann', Email='ann@mailroom.awsapps.com')
            call(sdk, 'register_to_work_mail', OrganizationId=org, EntityId=ids['bob'], Email='bob@mailroom.awsapps.com')
            refused('EmailAddressInUseException', lambda: sdk.register_to_work_mail(OrganizationId=org, EntityId='cy', Email='ANN@mailroom.awsapps.com'), 400)
            refused('EntityAlreadyRegisteredException', lambda: sdk.register_to_work_mail(OrganizationId=org, EntityId='ann', Email='a2@mailroom.awsapps.com'), 400)
            assert users(sdk, org, Filters={'State': 'ENABLED'}) == ['ann', 'bob']
            ann = call(sdk, 'describe_user', OrganizationId=org, UserId='ann@mailroom.awsapps.com')
            assert ann['State'] == 'ENABLED' and ann['UserId'] == ids['ann'] and 'EnabledDate' in ann, ann
            box = call(sdk, 'get_mailbox_details', OrganizationId=org, UserId='ann')
            assert box['MailboxQuota'] == 51200 and box['MailboxSize'] == 0.0, box
            call(sdk, 'update_mailbox_quota', OrganizationId=org, UserId='ann', MailboxQuota=4096)
            refused('InvalidParameterException', lambda: sdk.update_mailbox_quota(OrganizationId=org, UserId='ann', MailboxQuota=51201), 400)
            refused('EntityStateException', lambda: sdk.update_mailbox_quota(OrganizationId=org, UserId='cy', MailboxQuota=10), 400)
            refused('EntityStateException', lambda: sdk.delete_user(OrganizationId=org, UserId='ann'), 400)
            call(sdk, 'update_user', OrganizationId=org, UserId='bob', JobTitle='Courier')

            # A participant may read users of this organization only; an explicit deny wins.
            arn = described['ARN']
            policy = {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['workmail:ListUsers', 'workmail:DescribeUser'], 'Resource': arn}]}
            team.control('PUT', '/_simulator/v1/iam/principals/mail-reader/policy', policy)
            reader = team.client('workmail', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'mail-reader'})['AccessToken'])
            assert [u['Name'] for u in reader.list_users(OrganizationId=org)['Users']] == ['ann', 'bob', 'cy', 'dee', 'eve']
            refused('AccessDeniedException', lambda: reader.create_user(OrganizationId=org, Name='x', DisplayName='X'), 403)
            refused('AccessDeniedException', lambda: reader.get_mailbox_details(OrganizationId=org, UserId='ann'), 403)
            refused('AccessDeniedException', lambda: reader.list_users(OrganizationId='m-' + '0' * 32), 403)
            policy['Statement'].append({'Effect': 'Deny', 'Action': 'workmail:DescribeUser', 'Resource': '*'})
            team.control('PUT', '/_simulator/v1/iam/principals/mail-reader/policy', policy)
            refused('AccessDeniedException', lambda: reader.describe_user(OrganizationId=org, UserId='ann'), 403)
            assert len(reader.list_users(OrganizationId=org)['Users']) == 5

            # The second team has its own process, database and token authority.
            other_sdk = other.client('workmail')
            assert call(other_sdk, 'list_organizations')['OrganizationSummaries'] == []
            refused('OrganizationNotFoundException', lambda: other_sdk.list_users(OrganizationId=org), 400)
            try:
                urllib.request.urlopen(urllib.request.Request(other.endpoint + '/_simulator/health',
                                                              headers={'X-Simulator-Token': team.token}), timeout=5)
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code
            else:
                raise AssertionError('a token crossed team authorities')
            other.stop()

            # A client that disconnects in the middle of a body stores nothing, and the process keeps answering.
            disconnect_mid_body(team, org)
            assert users(sdk, org) == ['ann', 'bob', 'cy', 'dee', 'eve']

            team.stop()
            team.start()
            sdk = team.client('workmail')
            assert users(sdk, org, Filters={'State': 'ENABLED'}) == ['ann', 'bob']
            assert call(sdk, 'get_mailbox_details', OrganizationId=org, UserId='ann')['MailboxQuota'] == 4096
            assert call(sdk, 'describe_user', OrganizationId=org, UserId='bob')['JobTitle'] == 'Courier'
            refused('OrganizationNotFoundException', lambda: team.client('workmail', region='ap-northeast-1').list_users(OrganizationId=org), 400)

            # Disable and delete: the address is released, then the user is gone.
            call(sdk, 'deregister_from_work_mail', OrganizationId=org, EntityId='ann')
            refused('EntityNotFoundException', lambda: sdk.get_mailbox_details(OrganizationId=org, UserId=ids['ann']), 400)
            call(sdk, 'register_to_work_mail', OrganizationId=org, EntityId='cy', Email='ann@mailroom.awsapps.com')
            call(sdk, 'delete_user', OrganizationId=org, UserId='ann')
            refused('EntityNotFoundException', lambda: sdk.describe_user(OrganizationId=org, UserId=ids['ann']), 400)
            refused('UnknownOperationException', lambda: sdk.list_groups(OrganizationId=org), 501)
            refused('UnknownOperationException', lambda: sdk.list_mail_domains(OrganizationId=org), 501)
            call(sdk, 'delete_organization', OrganizationId=org, DeleteDirectory=True, ForceDelete=True)
            refused('OrganizationNotFoundException', lambda: sdk.list_users(OrganizationId=org), 400)
            assert call(sdk, 'list_organizations')['OrganizationSummaries'] == []
            print('workmail mailboxes ok')
        finally:
            for running in (team, other):
                if running.process:
                    running.stop()


if __name__ == '__main__':
    main()
