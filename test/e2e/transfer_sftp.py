"""Drive the SFTP endpoint of an AWS Transfer Family server with real clients.

boto3 creates the bucket, the roles, the server and the users. paramiko and,
when `sftp` is on the PATH or named by SFTP_CLIENT, OpenSSH then sign in with a
key, move files, and are refused what the user may not do. The script restarts
the simulator in between and ends logins by deleting what they rest on. It is
run by hand; no CI step runs it, and paramiko is not a requirement of the
repository.
"""
import json
import os
import shutil
import stat
import subprocess
import tempfile
import time
from pathlib import Path

import paramiko
from botocore.exceptions import ClientError
from aws_catalog import Team

BUCKET = 'sftp-e2e'
SESSION_POLICY = {'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Action': ['s3:ListBucket'], 'Resource': ['arn:aws:s3:::${transfer:HomeBucket}'],
     'Condition': {'StringLike': {'s3:prefix': ['${transfer:HomeFolder}/*', '${transfer:HomeFolder}']}}},
    {'Effect': 'Allow', 'Action': ['s3:PutObject', 's3:GetObject', 's3:DeleteObject'],
     'Resource': 'arn:aws:s3:::${transfer:HomeDirectory}/*'}]}


def raises(kind, call, *args, **kwargs):
    try:
        call(*args, **kwargs)
    except kind as error:
        return error
    raise AssertionError(f'{call} was not refused')


def wait(condition):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        if found := condition():
            return found
        time.sleep(0.1)
    raise AssertionError('timed out')


class Server:
    """A Transfer Family server of a team."""

    def __init__(self, team, server):
        self.team, self.id = team, server

    def describe(self):
        return self.team.client('transfer').describe_server(ServerId=self.id)['Server']

    def port(self):
        listed = self.team.control('GET', '/_simulator/v1/local-ports')['ports']
        found = [p for p in listed if p['resource'].endswith(self.id)]
        assert all((p['protocol'], p['address'], p['tls']) == ('sftp', '127.0.0.1', False) for p in found), found
        return found[0]['port'] if found else None

    def connect(self, user, **credentials):
        """The host key must be the one that DescribeServer names."""
        transport = paramiko.Transport(('127.0.0.1', wait(self.port)))
        try:
            transport.start_client(timeout=10)
            assert transport.get_remote_server_key().fingerprint == self.describe()['HostKeyFingerprint']
            if 'password' in credentials:
                transport.auth_password(user, credentials['password'])
            else:
                transport.auth_publickey(user, credentials['key'])
        except BaseException:
            transport.close()
            raise
        return transport, paramiko.SFTPClient.from_transport(transport)


def openssh(client, server, user, key_file, commands, directory):
    """Run a batch and return its output. The host key is checked as well."""
    known = Path(directory, 'known_hosts')
    transport = paramiko.Transport(('127.0.0.1', wait(server.port)))
    transport.start_client(timeout=10)
    host_key = transport.get_remote_server_key()
    transport.close()
    known.write_text(f'[127.0.0.1]:{server.port()} {host_key.get_name()} {host_key.get_base64()}\n')
    return subprocess.run(
        [client, '-b', '-', '-F', '/dev/null', '-i', str(key_file), '-P', str(server.port()), '-o', 'IdentitiesOnly=yes', '-o', 'IdentityAgent=none',
         '-o', f'UserKnownHostsFile={known}', '-o', 'StrictHostKeyChecking=yes', *(['-S', str(Path(client).with_name('ssh'))] if '/' in client else []),
         f'{user}@127.0.0.1'], input='\n'.join(commands) + '\n', capture_output=True, text=True, timeout=60)


def main():
    client = os.environ.get('SFTP_CLIENT') or shutil.which('sftp')
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            iam, s3, sdk = team.client('iam'), team.client('s3'), team.client('transfer')

            def role(name, trusted, *actions):
                iam.create_role(RoleName=name, AssumeRolePolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
                    {'Effect': 'Allow', 'Principal': {'Service': trusted}, 'Action': 'sts:AssumeRole'}]}))
                iam.put_role_policy(RoleName=name, PolicyName='files', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
                    {'Effect': 'Allow', 'Action': list(actions), 'Resource': [f'arn:aws:s3:::{BUCKET}', f'arn:aws:s3:::{BUCKET}/*']}]}))
                return f'arn:aws:iam::000000000000:role/{name}'

            def stored(key):
                try:
                    return s3.get_object(Bucket=BUCKET, Key=key)
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'NoSuchKey', error.response
                    return None

            s3.create_bucket(Bucket=BUCKET)
            s3.put_object(Bucket=BUCKET, Key='private.txt', Body=b'private')
            full = role('sftp-full', 'transfer.amazonaws.com', 's3:*')
            reading = role('sftp-reading', 'transfer.amazonaws.com', 's3:GetObject', 's3:ListBucket')
            server = Server(team, sdk.create_server(PreAuthenticationLoginBanner='authorized users only')['ServerId'])
            key, other = paramiko.RSAKey.generate(3072), paramiko.ECDSAKey.generate()
            public = f'{key.get_name()} {key.get_base64()} e2e'
            key_file = Path(directory, 'user-key')
            key.write_private_key_file(str(key_file))
            sdk.create_user(ServerId=server.id, UserName='alice', Role=full, SshPublicKeyBody=public, HomeDirectoryType='LOGICAL',
                            HomeDirectoryMappings=[{'Entry': '/', 'Target': f'/{BUCKET}/' + '${transfer:UserName}'}])
            sdk.create_user(ServerId=server.id, UserName='bob', Role=full, SshPublicKeyBody=public, HomeDirectory=f'/{BUCKET}/bob',
                            Policy=json.dumps(SESSION_POLICY))
            sdk.create_user(ServerId=server.id, UserName='carol', Role=reading, SshPublicKeyBody=public, HomeDirectory=f'/{BUCKET}')
            wait(lambda: server.describe()['State'] == 'ONLINE')
            assert sdk.list_servers()['Servers'][0]['State'] == 'ONLINE'

            # Nothing but a registered key of the user signs in.
            for user, credentials in (('alice', {'key': other}), ('nobody', {'key': key}), ('alice', {'password': team.token})):
                raises(paramiko.AuthenticationException, server.connect, user, **credentials)

            transport, sftp = server.connect('alice', key=key)
            assert transport.get_banner().strip() == b'authorized users only'
            data = os.urandom(3 * 1024 * 1024 + 17)
            local = Path(directory, 'local.bin')
            local.write_bytes(data)
            sftp.put(str(local), 'big.bin')
            head = stored('alice/big.bin')
            assert head['Body'].read() == data
            assert head['Metadata'] == {'user-agent': 'AWSTransfer', 'user-agent-id': f'alice@{server.id}'}
            sftp.get('big.bin', str(local))
            assert local.read_bytes() == data
            sftp.mkdir('docs')
            with sftp.open('docs/a.txt', 'w') as file:
                file.write('hello')
            assert sorted((e.filename, stat.S_ISDIR(e.st_mode)) for e in sftp.listdir_attr('.')) == [('big.bin', False), ('docs', True)]
            sftp.rename('docs/a.txt', 'docs/b.txt')
            assert sftp.listdir('docs') == ['b.txt'] and stored('alice/docs/a.txt') is None
            raises(OSError, sftp.rename, 'big.bin', 'docs/b.txt')
            raises(OSError, sftp.rmdir, 'docs')
            raises(OSError, sftp.chmod, 'big.bin', 0o600)
            raises(OSError, sftp.open, 'big.bin', 'a')
            raises(FileNotFoundError, sftp.stat, '../private.txt')
            raises(FileNotFoundError, sftp.stat, '/none')
            assert sftp.normalize('../..') == '/'
            raises(paramiko.SSHException, transport.open_session().exec_command, 'id')
            raises(paramiko.ChannelException, transport.open_channel, 'direct-tcpip', ('127.0.0.1', team.port), ('127.0.0.1', 1))
            sdk.update_server(ServerId=server.id, ProtocolDetails={'SetStatOption': 'ENABLE_NO_OP'})
            sftp.chmod('big.bin', 0o600)

            # A connection that is lost in the middle of a file stores nothing.
            lost, writing = server.connect('alice', key=key)
            file = writing.open('lost.bin', 'w')
            file.write(b'x' * 100000)
            file.flush()
            lost.close()
            del file

            # The session policy keeps bob at home, and the role lets carol read only.
            for user, allowed, denied in (('bob', 'bob.txt', f'/{BUCKET}/alice/docs/b.txt'), ('carol', None, 'carol.txt')):
                scoped, files = server.connect(user, key=key)
                if allowed:
                    files.putfo(open(local, 'rb'), allowed)
                    assert files.listdir('.') == [allowed]
                    raises(PermissionError, files.listdir, f'/{BUCKET}')
                    raises(PermissionError, files.stat, denied)
                else:
                    assert files.open('private.txt').read() == b'private'
                    raises(PermissionError, files.open, denied, 'w')
                    raises(PermissionError, files.remove, 'private.txt')
                scoped.close()

            if client:
                done = openssh(client, server, 'alice', key_file, [
                    'pwd', f'put {local} copy.bin', f'get copy.bin {local}.back', 'mkdir more', 'rename copy.bin more/copy.bin', 'ls -l', 'ls more',
                    '-rmdir docs', 'rm more/copy.bin', 'rmdir more', '-chmod 600 big.bin', 'cd docs', 'ls'], directory)
                assert done.returncode == 0, (done.stdout, done.stderr)
                assert Path(f'{local}.back').read_bytes() == data and 'more/copy.bin' in done.stdout, done.stdout
                print(done.stdout + done.stderr)
                refused = openssh(client, server, 'nobody', key_file, ['pwd'], directory)
                assert refused.returncode != 0 and 'Permission denied (publickey)' in refused.stderr, refused.stderr

            # The host key and the files outlive a restart.
            fingerprint = server.describe()['HostKeyFingerprint']
            team.stop()
            team.start()
            sdk, s3 = team.client('transfer'), team.client('s3')
            assert server.describe()['HostKeyFingerprint'] == fingerprint
            transport, sftp = server.connect('alice', key=key)
            assert sftp.open('docs/b.txt').read() == b'hello'
            assert stored('alice/lost.bin') is None

            # What a login rests on ends it.
            file = sftp.open('late.txt', 'w')
            file.write('late')
            for stored_key in sdk.describe_user(ServerId=server.id, UserName='alice')['User']['SshPublicKeys']:
                sdk.delete_ssh_public_key(ServerId=server.id, UserName='alice', SshPublicKeyId=stored_key['SshPublicKeyId'])
            file.close()  # paramiko does not report that this was refused
            raises((OSError, EOFError, paramiko.SSHException), sftp.listdir, '.')
            assert stored('alice/late.txt') is None
            raises(paramiko.AuthenticationException, server.connect, 'alice', key=key)
            transport, sftp = server.connect('bob', key=key)
            sdk.delete_user(ServerId=server.id, UserName='bob')
            raises((OSError, EOFError, paramiko.SSHException), sftp.listdir, '.')
            sdk.stop_server(ServerId=server.id)
            wait(lambda: server.port() is None and server.describe()['State'] == 'OFFLINE')
            team.stop()
            team.start()
            sdk = team.client('transfer')
            time.sleep(2)
            assert server.port() is None, 'a stopped server opened its port after a restart'
            sdk.start_server(ServerId=server.id)
            transport, sftp = server.connect('carol', key=key)
            sdk.delete_server(ServerId=server.id)
            raises((OSError, EOFError, paramiko.SSHException), sftp.listdir, '.')
            wait(lambda: server.port() is None)
        finally:
            if team.process is not None:
                team.stop()
    print('Transfer Family SFTP passed with paramiko' + (' and OpenSSH.' if client else '. No OpenSSH client was found.'))


if __name__ == '__main__':
    main()
