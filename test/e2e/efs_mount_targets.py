"""Drive Amazon EFS file systems, access points and mount targets with boto3, across a restart.

Mount targets are placed in subnets and security groups of the native EC2 store. Run by hand
against the built binary (it is not part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/efs_mount_targets.py
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(call, code, status, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        got = error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
        assert got == (code, status), got
        return error.response
    raise AssertionError('expected ' + code)


def native_network(team):
    """A native EC2 VPC with one subnet and one security group for the catalog fixture."""
    ec2 = team.client('ec2')
    vpc = ec2.create_vpc(CidrBlock='10.40.0.0/16')['Vpc']['VpcId']
    subnet = ec2.create_subnet(VpcId=vpc, CidrBlock='10.40.1.0/24', AvailabilityZone='us-east-1a')['Subnet']['SubnetId']
    group = ec2.create_security_group(GroupName='efs-fixture', Description='EFS fixture', VpcId=vpc)['GroupId']
    return {'subnet': subnet, 'group': group}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            ec2, efs = team.client('ec2'), team.client('efs')
            vpc = ec2.create_vpc(CidrBlock='10.20.0.0/16')['Vpc']['VpcId']
            subnet_a = ec2.create_subnet(VpcId=vpc, CidrBlock='10.20.1.0/24', AvailabilityZone='us-east-1a')['Subnet']['SubnetId']
            subnet_b = ec2.create_subnet(VpcId=vpc, CidrBlock='10.20.2.0/28', AvailabilityZone='us-east-1b')['Subnet']['SubnetId']
            group = ec2.create_security_group(GroupName='efs-e2e', Description='EFS mount targets', VpcId=vpc)['GroupId']
            other_vpc = ec2.create_vpc(CidrBlock='10.30.0.0/16')['Vpc']['VpcId']
            foreign_group = ec2.create_security_group(GroupName='efs-e2e-other', Description='other VPC', VpcId=other_vpc)['GroupId']

            fs = efs.create_file_system(CreationToken='e2e-shared', Encrypted=True, ThroughputMode='elastic',
                                        Tags=[{'Key': 'Name', 'Value': 'shared'}])
            fs_id = fs['FileSystemId']
            assert fs['LifeCycleState'] == 'available' and fs['Name'] == 'shared' and fs['NumberOfMountTargets'] == 0, fs
            assert fs['CreationTime'].year >= 2026, fs['CreationTime']
            dup = refused(efs.create_file_system, 'FileSystemAlreadyExists', 409, CreationToken='e2e-shared')
            assert dup['FileSystemId'] == fs_id, dup

            ap = efs.create_access_point(ClientToken='e2e-ap', FileSystemId=fs_id, PosixUser={'Uid': 1000, 'Gid': 1000},
                                         RootDirectory={'Path': '/app', 'CreationInfo': {'OwnerUid': 1000, 'OwnerGid': 1000, 'Permissions': '750'}})
            refused(efs.create_access_point, 'BadRequest', 400, ClientToken='e2e-bad', FileSystemId=fs_id, RootDirectory={'Path': '/.hidden'})

            mt_a = efs.create_mount_target(FileSystemId=fs_id, SubnetId=subnet_a, SecurityGroups=[group])
            assert mt_a['IpAddress'] == '10.20.1.4' and mt_a['VpcId'] == vpc and mt_a['AvailabilityZoneName'] == 'us-east-1a', mt_a
            mt_b = efs.create_mount_target(FileSystemId=fs_id, SubnetId=subnet_b, SecurityGroups=[group], IpAddress='10.20.2.10')
            refused(efs.create_mount_target, 'MountTargetConflict', 409, FileSystemId=fs_id, SubnetId=subnet_a, SecurityGroups=[group])
            refused(efs.create_mount_target, 'SubnetNotFound', 400, FileSystemId=fs_id, SubnetId='subnet-0123456789abcdef0', SecurityGroups=[group])
            refused(efs.modify_mount_target_security_groups, 'SecurityGroupNotFound', 400, MountTargetId=mt_a['MountTargetId'], SecurityGroups=[foreign_group])
            refused(efs.delete_file_system, 'FileSystemInUse', 409, FileSystemId=fs_id)

            pages = list(efs.get_paginator('describe_mount_targets').paginate(FileSystemId=fs_id, PaginationConfig={'PageSize': 1}))
            assert [m['MountTargetId'] for p in pages for m in p['MountTargets']] == [mt_a['MountTargetId'], mt_b['MountTargetId']], pages
            efs.tag_resource(ResourceId=ap['AccessPointId'], Tags=[{'Key': 'stage', 'Value': 'e2e'}])
            assert efs.list_tags_for_resource(ResourceId=fs['FileSystemArn'])['Tags'] == [{'Key': 'Name', 'Value': 'shared'}]
            assert efs.describe_file_systems(FileSystemId=fs_id)['FileSystems'][0]['NumberOfMountTargets'] == 2
            assert efs.describe_file_systems(FileSystemId=fs_id, CreationToken='e2e-shared')['FileSystems'][0]['FileSystemId'] == fs_id
            # Another Region sees none of it.
            assert team.client('efs', region='ap-northeast-1').describe_file_systems()['FileSystems'] == []

            team.stop()
            team.start()
            efs = team.client('efs')
            after = efs.describe_file_systems(FileSystemId=fs_id)['FileSystems'][0]
            assert after['NumberOfMountTargets'] == 2 and after['CreationToken'] == 'e2e-shared' and after['ThroughputMode'] == 'elastic', after
            assert efs.describe_mount_target_security_groups(MountTargetId=mt_b['MountTargetId'])['SecurityGroups'] == [group]
            [point] = efs.describe_access_points(FileSystemId=fs_id)['AccessPoints']
            assert point['RootDirectory']['Path'] == '/app' and {'Key': 'stage', 'Value': 'e2e'} in point['Tags'], point

            efs.delete_mount_target(MountTargetId=mt_a['MountTargetId'])
            efs.delete_mount_target(MountTargetId=mt_b['MountTargetId'])
            refused(efs.delete_file_system, 'FileSystemInUse', 409, FileSystemId=fs_id)
            efs.delete_access_point(AccessPointId=ap['AccessPointId'])
            efs.delete_file_system(FileSystemId=fs_id)
            refused(efs.describe_file_systems, 'FileSystemNotFound', 404, FileSystemId=fs_id)
            assert efs.describe_file_systems()['FileSystems'] == []
            refused(efs.put_lifecycle_configuration, 'UnknownOperationException', 501, FileSystemId=fs_id, LifecyclePolicies=[])
            print('efs mount targets: ok')
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    main()
