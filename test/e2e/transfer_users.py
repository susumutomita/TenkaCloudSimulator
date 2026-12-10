"""Drive AWS Transfer Family users, SSH public keys and accesses through boto3.

Two teams own separate simulator processes, databases and tokens. The script
creates a server, a user with keys and a directory-group access, restarts the
process, reads everything back, checks that the other team sees none of it and
that the endpoint operations stay unimplemented, then cleans up. It is run by
hand; no CI step runs it.
"""
import base64
import os
import struct
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

ROLE = 'arn:aws:iam::000000000000:role/transfer-e2e'


def public_key(comment):
    """A fresh ssh-ed25519 public key body; nothing holds its private half."""
    kind = b'ssh-ed25519'
    blob = struct.pack('>I', len(kind)) + kind + struct.pack('>I', 32) + os.urandom(32)
    return 'ssh-ed25519 ' + base64.b64encode(blob).decode() + ' ' + comment


def refused(code, call, **args):
    try:
        call(**args)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return error.response
    raise AssertionError(f'{call.__name__} was not refused with {code}')


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            sdk = team.client('transfer')
            server = sdk.create_server()['ServerId']
            directory = sdk.create_server(IdentityProviderType='AWS_DIRECTORY_SERVICE',
                                          IdentityProviderDetails={'DirectoryId': 'd-0123456789'})['ServerId']
            key = public_key('alice@laptop')
            created = sdk.create_user(ServerId=server, UserName='alice', Role=ROLE, SshPublicKeyBody=key,
                                      HomeDirectoryType='LOGICAL',
                                      HomeDirectoryMappings=[{'Entry': '/', 'Target': '/bucket/alice'}],
                                      Tags=[{'Key': 'team', 'Value': 'a'}])
            assert (created['ServerId'], created['UserName']) == (server, 'alice')
            second_key = sdk.import_ssh_public_key(ServerId=server, UserName='alice',
                                                   SshPublicKeyBody=public_key('alice@desktop'))['SshPublicKeyId']
            refused('ResourceExistsException', sdk.import_ssh_public_key, ServerId=server, UserName='alice', SshPublicKeyBody=key)
            refused('InvalidRequestException', sdk.import_ssh_public_key, ServerId=server, UserName='alice',
                    SshPublicKeyBody='ssh-ed25519 AAAA')
            refused('ResourceExistsException', sdk.create_user, ServerId=server, UserName='alice', Role=ROLE)
            refused('InvalidRequestException', sdk.create_user, ServerId=directory, UserName='alice', Role=ROLE)
            refused('InvalidRequestException', sdk.create_access, ServerId=server, ExternalId='S-1-5-21-1', Role=ROLE)
            sdk.create_access(ServerId=directory, ExternalId='S-1-5-21-1', Role=ROLE, HomeDirectory='/bucket/group',
                              HomeDirectoryType='PATH')
            sdk.update_access(ServerId=directory, ExternalId='S-1-5-21-1', Policy='{"Statement":[]}')
            for index in range(5):
                sdk.create_user(ServerId=server, UserName=f'user{index}', Role=ROLE)
            names = [user['UserName'] for page in sdk.get_paginator('list_users').paginate(
                ServerId=server, PaginationConfig={'PageSize': 2}) for user in page['Users']]
            assert names == ['alice', 'user0', 'user1', 'user2', 'user3', 'user4'], names
            assert sdk.describe_server(ServerId=server)['Server']['UserCount'] == 6

            # The endpoint, transfers and identity tests have no local backend.
            for call, args in ((sdk.start_server, {'ServerId': server}), (sdk.stop_server, {'ServerId': server}),
                               (sdk.test_identity_provider, {'ServerId': server, 'UserName': 'alice'}),
                               (sdk.start_file_transfer, {'ConnectorId': 'c-0123456789abcdef0', 'SendFilePaths': ['/b/f']})):
                assert refused('UnknownOperationException', call, **args)['ResponseMetadata']['HTTPStatusCode'] == 501
            assert sdk.describe_server(ServerId=server)['Server']['State'] == 'OFFLINE'

            # The other team has its own process, database and token.
            refused('ResourceNotFoundException', other.client('transfer').describe_user, ServerId=server, UserName='alice')
            assert other.client('transfer').list_servers()['Servers'] == []

            before = sdk.describe_user(ServerId=server, UserName='alice')['User']
            team.stop()
            team.start()
            sdk = team.client('transfer')
            after = sdk.describe_user(ServerId=server, UserName='alice')['User']
            assert after == before, (before, after)
            assert [k['SshPublicKeyBody'] for k in after['SshPublicKeys']][0] == key and len(after['SshPublicKeys']) == 2
            assert after['HomeDirectoryMappings'] == [{'Entry': '/', 'Target': '/bucket/alice', 'Type': 'DIRECTORY'}]
            assert after['Tags'] == [{'Key': 'team', 'Value': 'a'}]
            access = sdk.describe_access(ServerId=directory, ExternalId='S-1-5-21-1')['Access']
            assert access['Policy'] == '{"Statement":[]}' and access['HomeDirectory'] == '/bucket/group'
            assert sdk.list_accesses(ServerId=directory)['Accesses'][0]['ExternalId'] == 'S-1-5-21-1'

            sdk.delete_ssh_public_key(ServerId=server, UserName='alice', SshPublicKeyId=second_key)
            refused('ResourceNotFoundException', sdk.delete_ssh_public_key, ServerId=server, UserName='alice', SshPublicKeyId=second_key)
            sdk.update_user(ServerId=server, UserName='alice', HomeDirectoryType='PATH', HomeDirectory='/bucket/alice')
            updated = sdk.describe_user(ServerId=server, UserName='alice')['User']
            assert 'HomeDirectoryMappings' not in updated and len(updated['SshPublicKeys']) == 1
            sdk.delete_user(ServerId=server, UserName='user0')
            assert sdk.describe_server(ServerId=server)['Server']['UserCount'] == 5

            # Deleting a server deletes its users and accesses.
            sdk.delete_server(ServerId=server)
            sdk.delete_server(ServerId=directory)
            refused('ResourceNotFoundException', sdk.describe_user, ServerId=server, UserName='alice')
            refused('ResourceNotFoundException', sdk.list_accesses, ServerId=directory)
            assert sdk.list_servers()['Servers'] == []
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Transfer Family users, SSH public keys, accesses, paging, restart, team isolation, 501 refusals and cleanup passed.')


if __name__ == '__main__':
    main()
