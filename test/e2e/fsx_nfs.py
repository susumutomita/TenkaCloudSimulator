"""Use the volumes of an FSx for OpenZFS file system of the built binary with libnfs.

Run by hand (it is not part of test/e2e/check.py or CI), after `apt-get install libnfs-utils`:
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/fsx_nfs.py
"""
import ctypes
import os
import sqlite3
import tempfile

from aws_catalog import Team, refused
from storagegateway_nfs import Mount, port_of, tool

SERVER = {'DeploymentType': 'SINGLE_AZ_1', 'ThroughputCapacity': 64}
OPEN = [{'ClientConfigurations': [{'Clients': '*', 'Options': ['rw', 'crossmnt', 'no_root_squash']}]}]
ALL = 'DELETE_CHILD_VOLUMES_AND_SNAPSHOTS'


def missing(errno, call, *args):
    try:
        call(*args)
    except OSError as error:
        assert error.errno == errno, error
        return
    raise AssertionError('the file is there')


def root_of(fsx, system):
    return next(v for v in fsx.describe_volumes(Filters=[{'Name': 'file-system-id', 'Values': [system]}])['Volumes'] if v['Name'] == 'fsx')


def path_of(volume):
    return volume['OpenZFSConfiguration']['VolumePath']


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as elsewhere:
        team, other = Team(directory), Team(elsewhere)
        team.start()
        other.start()
        try:
            fsx = team.client('fsx')
            system = fsx.create_file_system(FileSystemType='OPENZFS', StorageCapacity=64, SubnetIds=['subnet-0a1b2c3d'],
                                            OpenZFSConfiguration={**SERVER, 'RootVolumeConfiguration': {'NfsExports': OPEN}})['FileSystem']
            identity, arn = system['FileSystemId'], system['ResourceARN']
            port = port_of(team, arn)
            [shown] = fsx.describe_file_systems(FileSystemIds=[identity])['FileSystems']
            assert (shown['Lifecycle'], shown['OpenZFSConfiguration']['EndpointIpAddress']) == ('AVAILABLE', '127.0.0.1'), shown
            root = root_of(fsx, identity)
            volume = fsx.create_volume(VolumeType='OPENZFS', Name='work', OpenZFSConfiguration={'ParentVolumeId': root['VolumeId'], 'NfsExports': OPEN})['Volume']
            path = path_of(volume)
            assert fsx.describe_volumes(VolumeIds=[volume['VolumeId']])['Volumes'][0]['Lifecycle'] == 'AVAILABLE'

            url, options = f'nfs://127.0.0.1{path}', f'?nfsport={port}&mountport={port}&version=3&uid=0&gid=0'
            big = os.urandom(3 << 20)
            with open(directory + '/big.bin', 'wb') as file:
                file.write(big)
            tool('nfs-cp', directory + '/big.bin', url + '/big.bin' + options)
            assert 'big.bin' in tool('nfs-ls', url + options) and 'work' in tool('nfs-ls', f'nfs://127.0.0.1{path_of(root)}' + options)
            tool('nfs-cp', url + '/big.bin' + options, directory + '/back.bin')
            assert open(directory + '/back.bin', 'rb').read() == big
            tool('nfs-ls', 'nfs://127.0.0.1/fsx' + options, ok=False)
            tool('nfs-ls', f'nfs://127.0.0.1/fsx-{"0" * 32}' + options, ok=False)
            print('PASS libnfs tools list, write and read a volume, and only by its path')

            share = Mount(port, path, uid=0)
            share.call('mkdir', b'/reports')
            share.write('/reports/a.txt', b'one')
            share.call('rename', b'/reports/a.txt', b'/reports/b.txt')
            share.call('symlink', b'reports/b.txt', b'/link')
            share.call('chmod', b'/reports/b.txt', 0o600)
            missing(13, Mount(port, path, uid=2000).read, '/reports/b.txt')
            share.call('truncate', b'/reports/b.txt', ctypes.c_uint64(2))
            share.refused(39, 'rmdir', b'/reports')
            assert share.read('/link') == b'on'
            print('PASS directories, rename, symbolic links, modes and truncate')

            snapshot = fsx.create_snapshot(Name='before', VolumeId=volume['VolumeId'])['Snapshot']
            share.write('/reports/b.txt', b'later')
            share.write('/new.txt', b'new')
            assert share.read('/.zfs/snapshot/before/reports/b.txt') == b'on'
            clone = fsx.create_volume(VolumeType='OPENZFS', Name='clone', OpenZFSConfiguration={
                'ParentVolumeId': root['VolumeId'], 'NfsExports': OPEN, 'OriginSnapshot': {'SnapshotARN': snapshot['ResourceARN'], 'CopyStrategy': 'CLONE'}})['Volume']
            assert Mount(port, path_of(clone), uid=0).read('/reports/b.txt') == b'on'
            refused('BadRequest', lambda: fsx.delete_snapshot(SnapshotId=snapshot['SnapshotId']))
            backup = fsx.create_backup(FileSystemId=identity)['Backup']
            assert backup['SizeInBytes'] >= len(big), backup
            answer = fsx.restore_volume_from_snapshot(VolumeId=volume['VolumeId'], SnapshotId=snapshot['SnapshotId'])
            assert answer['Lifecycle'] == 'AVAILABLE', answer
            assert share.read('/reports/b.txt') == b'on'
            missing(2, share.read, '/new.txt')
            print('PASS snapshots are read, cloned and restored')

            fsx.update_volume(VolumeId=volume['VolumeId'], OpenZFSConfiguration={'NfsExports': [{'ClientConfigurations': [{'Clients': '*', 'Options': ['ro', 'no_root_squash']}]}]})
            share.refused(30, 'unlink', b'/reports/b.txt')
            refused('BadRequest', lambda: fsx.update_volume(VolumeId=volume['VolumeId'], OpenZFSConfiguration={
                'NfsExports': [{'ClientConfigurations': [{'Clients': '*', 'Options': ['rw', 'sec=krb5']}]}]}))
            fsx.update_volume(VolumeId=volume['VolumeId'], OpenZFSConfiguration={'NfsExports': OPEN})
            print('PASS exports decide on every operation')

            team.stop()
            team.start()
            fsx = team.client('fsx')
            assert port_of(team, arn) == port
            share = Mount(port, path, uid=0)
            assert share.read('/big.bin') == big and share.read('/.zfs/snapshot/before/reports/b.txt') == b'on'
            print('PASS port, path and files outlive a restart')

            refused('SnapshotNotFound', lambda: other.client('fsx').describe_snapshots(SnapshotIds=[snapshot['SnapshotId']]))
            assert other.control('GET', '/_simulator/v1/local-ports')['ports'] == []
            team.control('PUT', '/_simulator/v1/iam/principals/viewer/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'fsx:*', 'Resource': 'arn:aws:fsx:*:*:snapshot/*'}]})
            token = team.control('POST', '/_simulator/v1/access', {'Principal': 'viewer'})['AccessToken']
            viewer = team.client('fsx', token=token)
            refused('AccessDeniedException', lambda: viewer.create_snapshot(Name='mine', VolumeId=volume['VolumeId']), 403)
            refused('AccessDeniedException', lambda: viewer.restore_volume_from_snapshot(VolumeId=volume['VolumeId'], SnapshotId=snapshot['SnapshotId']), 403)
            refused('AccessDeniedException', viewer.describe_volumes, 403)
            assert team.control('GET', '/_simulator/v1/local-ports', token=token)['ports'] == []
            print('PASS another team and a participant without permission see neither files nor ports')

            fsx.delete_file_system(FileSystemId=identity, OpenZFSConfiguration={'SkipFinalBackup': True, 'Options': [ALL]})
            port_of(team, arn, present=False)
            restored = fsx.create_file_system_from_backup(BackupId=backup['BackupId'], SubnetIds=['subnet-0a1b2c3d'])['FileSystem']
            port = port_of(team, restored['ResourceARN'])
            top = path_of(root_of(fsx, restored['FileSystemId']))
            assert top != path_of(root)
            assert Mount(port, top + '/work', uid=0).read('/reports/b.txt') == b'later'
            print('PASS a backup brings back the files under a new path')

            fsx.delete_file_system(FileSystemId=restored['FileSystemId'], OpenZFSConfiguration={'SkipFinalBackup': True, 'Options': [ALL]})
            fsx.delete_backup(BackupId=backup['BackupId'])
            port_of(team, restored['ResourceARN'], present=False)
            team.stop()
            with sqlite3.connect(team.database) as state:
                assert state.execute('SELECT (SELECT count(*) FROM aws_fsx_trees),(SELECT count(*) FROM aws_fsx_blocks),bytes,records FROM aws_fsx_usage').fetchone() == (0, 0, 0, 0)
            print('PASS deletion leaves no file data')
        finally:
            for started in (team, other):
                if started.process:
                    started.stop()


if __name__ == '__main__':
    main()
