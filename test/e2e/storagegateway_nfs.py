"""Use an NFS file share of the built binary with the libnfs client tools and library.

Run by hand (it is not part of test/e2e/check.py or CI), after `apt-get install libnfs-utils`:
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/storagegateway_nfs.py
"""
import ctypes
import json
import re
import sqlite3
import subprocess
import tempfile
import time

from aws_catalog import Team
from storagegateway_appliance import activation_key

ROLE = 'arn:aws:iam::000000000000:role/share'
ALL = ['s3:ListBucket', 's3:GetObject', 's3:PutObject', 's3:DeleteObject']
CREATE, READ_WRITE = 0o100, 2


class Mount:
    """One mount by libnfs. A refused call raises OSError with the errno that a program would get."""
    lib = ctypes.CDLL('libnfs.so.14')
    lib.nfs_init_context.restype = lib.nfs_parse_url_dir.restype = ctypes.c_void_p
    lib.nfs_get_error.restype = ctypes.c_char_p

    def __init__(self, port, path, uid=1000):
        self.context = ctypes.c_void_p(self.lib.nfs_init_context())
        options = f'nfs://127.0.0.1{path}/?nfsport={port}&mountport={port}&version=3&uid={uid}&gid={uid}'
        assert self.lib.nfs_parse_url_dir(self.context, options.encode()), self.lib.nfs_get_error(self.context)
        self.lib.nfs_set_autoreconnect(self.context, 0)
        self.call('mount', b'127.0.0.1', path.encode())

    def call(self, name, *args):
        result = getattr(self.lib, 'nfs_' + name)(self.context, *args)
        if result < 0:
            raise OSError(-result, (self.lib.nfs_get_error(self.context) or b'').decode())
        return result

    def open(self, path, flags, mode=0o644):
        handle = ctypes.c_void_p()
        self.call('open2', path.encode(), flags, mode, ctypes.byref(handle))
        return handle

    def read(self, path):
        handle, data = self.open(path, 0), ctypes.create_string_buffer(8 << 20)
        size = self.call('pread', handle, ctypes.c_uint64(0), ctypes.c_uint64(len(data)), data)
        self.call('close', handle)
        return data.raw[:size]

    def write(self, path, data):
        handle = self.open(path, CREATE | READ_WRITE)
        assert self.call('pwrite', handle, ctypes.c_uint64(0), ctypes.c_uint64(len(data)), data) == len(data)
        self.call('fsync', handle)
        self.call('close', handle)

    def refused(self, errno, name, *args):
        try:
            self.call(name, *args)
        except OSError as error:
            assert error.errno == errno, error
            return
        raise AssertionError(name + ' was not refused')


def tool(name, *args, ok=True):
    done = subprocess.run([name, *args], capture_output=True, text=True, timeout=30)
    assert (done.returncode == 0) == ok, (name, done.returncode, done.stdout, done.stderr)
    return done.stdout


def allow(iam, actions):
    iam.put_role_policy(RoleName='share', PolicyName='files', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': actions, 'Resource': ['arn:aws:s3:::team-files', 'arn:aws:s3:::team-files/*']}]}))


def port_of(team, arn, present=True):
    for _ in range(100):
        ports = [p['port'] for p in team.control('GET', '/_simulator/v1/local-ports')['ports'] if p['resource'] == arn]
        if bool(ports) == present:
            return ports[0] if ports else None
        time.sleep(0.1)
    raise AssertionError('the port did not open or close')


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            iam, s3, sdk = team.client('iam'), team.client('s3'), team.client('storagegateway')
            iam.create_role(RoleName='share', AssumeRolePolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Principal': {'Service': 'storagegateway.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}))
            allow(iam, ALL)
            s3.create_bucket(Bucket='team-files')
            s3.put_object(Bucket='team-files', Key='hello.txt', Body=b'from S3')
            gateway = sdk.activate_gateway(ActivationKey=activation_key(team), GatewayName='files', GatewayTimezone='GMT',
                                           GatewayRegion='us-east-1', GatewayType='FILE_S3')['GatewayARN']
            arn = sdk.create_nfs_file_share(ClientToken='share-1', GatewayARN=gateway, Role=ROLE, LocationARN='arn:aws:s3:::team-files')['FileShareARN']
            path = sdk.describe_nfs_file_shares(FileShareARNList=[arn])['NFSFileShareInfoList'][0]['Path']
            port = port_of(team, arn)

            # The command line tools: list, read and copy in both directions.
            url, options = f'nfs://127.0.0.1{path}', f'?nfsport={port}&mountport={port}&version=3'
            assert 'hello.txt' in tool('nfs-ls', url + options)
            assert tool('nfs-cat', url + '/hello.txt' + options) == 'from S3'
            with open(directory + '/big.bin', 'wb') as big:
                big.write(bytes(range(256)) * 4 * 1024 * 3)  # 3 MiB
            tool('nfs-cp', directory + '/big.bin', url + '/big.bin' + options)
            assert s3.get_object(Bucket='team-files', Key='big.bin')['Body'].read() == bytes(range(256)) * 4 * 1024 * 3
            tool('nfs-cp', url + '/big.bin' + options, directory + '/back.bin')
            assert open(directory + '/back.bin', 'rb').read() == open(directory + '/big.bin', 'rb').read()
            print('PASS libnfs tools list, read and write the objects of the bucket')

            # A wrong Path is no mount.
            tool('nfs-ls', 'nfs://127.0.0.1/team-files' + options, ok=False)
            tool('nfs-ls', url[:-1] + ('0' if url[-1] != '0' else '1') + options, ok=False)
            print('PASS a wrong Path is refused')

            share = Mount(port, path)
            share.call('mkdir', b'/reports')
            share.write('/reports/a.txt', b'one')
            share.call('rename', b'/reports/a.txt', b'/reports/b.txt')
            assert share.read('/reports/b.txt') == b'one'
            assert [o['Key'] for o in s3.list_objects_v2(Bucket='team-files', Prefix='reports/')['Contents']] == ['reports/', 'reports/b.txt']
            share.call('chmod', b'/reports/b.txt', 0o600)
            assert s3.head_object(Bucket='team-files', Key='reports/b.txt')['Metadata']['file-permissions'] == '0100600'
            other = Mount(port, path, uid=2000)
            try:
                other.open('/reports/b.txt', 0)
                raise AssertionError('mode 0600 lets another user read')
            except OSError as error:
                assert error.errno == 13, error
            share.call('truncate', b'/reports/b.txt', ctypes.c_uint64(2))
            assert s3.get_object(Bucket='team-files', Key='reports/b.txt')['Body'].read() == b'on'
            share.refused(39, 'rmdir', b'/reports')
            try:
                share.call('symlink', b'/hello.txt', b'/link')
                raise AssertionError('a symbolic link was made')
            except OSError:
                pass
            share.call('rename', b'/reports', b'/archive')
            assert share.read('/archive/b.txt') == b'on'
            s3.put_object(Bucket='team-files', Key='archive/direct.txt', Body=b'direct')
            assert share.read('/archive/direct.txt') == b'direct'
            print('PASS directories, rename, modes, truncate and changes made in S3')

            # The role decides on every operation.
            allow(iam, ['s3:ListBucket', 's3:GetObject'])
            assert share.read('/hello.txt') == b'from S3'
            share.refused(13, 'unlink', b'/hello.txt')
            share.refused(13, 'mkdir', b'/no')
            iam.delete_role_policy(RoleName='share', PolicyName='files')
            tool('nfs-ls', url + options, ok=False)
            allow(iam, ALL)
            print('PASS IAM denies per operation')

            team.stop()
            team.start()
            assert port_of(team, arn) == port
            share = Mount(port, path)
            assert share.read('/archive/b.txt') == b'on'
            print('PASS port, Path and files outlive a restart')

            team.client('storagegateway').delete_file_share(FileShareARN=arn)
            try:
                share.read('/hello.txt')
                raise AssertionError('a deleted share serves files')
            except OSError as error:
                print('PASS a deleted share serves nothing:', re.sub(r'\s+', ' ', str(error))[:80])
            port_of(team, arn, present=False)
            assert team.client('s3').get_object(Bucket='team-files', Key='hello.txt')['Body'].read() == b'from S3'
            team.stop()
            with sqlite3.connect(team.database) as state:
                assert state.execute('SELECT count(*) FROM aws_storagegateway_files').fetchone() == (0,)
        finally:
            if team.process:
                team.stop()


if __name__ == '__main__':
    main()
