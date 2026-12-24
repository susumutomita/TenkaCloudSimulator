"""Page Lightsail disks and fill the static IP quota through boto3 against the built binary.

Run by hand (no CI step runs it): the fixture in catalog_fixtures/lightsail.json
is the CI-run lifecycle. This script adds a restart between pages of a listing,
the documented quota, refusal without side effects, and a second team whose
database and token authority are separate. It needs dist/tenkacloud-simulator
and the pinned boto3. Instances and attachments are covered by the fixture.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(call, code, **args):
    try:
        call(**args)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return
    raise AssertionError(f'{call.__name__} was accepted')


def main():
    with tempfile.TemporaryDirectory() as one, tempfile.TemporaryDirectory() as two:
        team, other = Team(one), Team(two)
        team.start()
        other.start()
        try:
            ls = team.client('lightsail')
            for i in range(30):
                ls.create_disk(diskName=f'disk-{i:02d}', availabilityZone='us-east-1a', sizeInGb=8 + i)
            first = ls.get_disks()
            assert len(first['disks']) == 25 and first['nextPageToken']
            team.stop()
            team.start()
            ls = team.client('lightsail')
            second = ls.get_disks(pageToken=first['nextPageToken'])
            assert [d['name'] for d in second['disks']] == [f'disk-{i:02d}' for i in range(25, 30)], second
            assert 'nextPageToken' not in second
            assert ls.get_disk(diskName='disk-29')['disk']['sizeInGb'] == 37
            for i in range(5):
                ls.allocate_static_ip(staticIpName=f'ip-{i}')
            refused(ls.allocate_static_ip, 'InvalidInputException', staticIpName='ip-5')
            addresses = {ls.get_static_ip(staticIpName=f'ip-{i}')['staticIp']['ipAddress'] for i in range(5)}
            assert len(addresses) == 5 and all(a.startswith('203.0.113.') for a in addresses)
            refused(ls.create_disk, 'InvalidInputException', diskName='bad-zone', availabilityZone='eu-west-1a', sizeInGb=8)
            assert len(ls.get_disks()['disks']) == 25
            assert not other.client('lightsail').get_disks()['disks']
            for i in range(30):
                ls.delete_disk(diskName=f'disk-{i:02d}')
            for i in range(5):
                ls.release_static_ip(staticIpName=f'ip-{i}')
            assert not ls.get_disks()['disks'] and not ls.get_static_ips()['staticIps']
        finally:
            team.stop()
            other.stop()
    print('Lightsail disk paging across a restart, static IP quota, refusal without change, team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
