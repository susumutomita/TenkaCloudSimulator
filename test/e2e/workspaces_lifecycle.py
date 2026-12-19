"""Drive Amazon WorkSpaces directories, images, bundles and WorkSpaces with boto3.

A directory is registered with native EC2 subnets and the native IAM role
workspaces_DefaultRole, a BYOL image is imported, a bundle is created and an
AutoStop WorkSpace is created, stopped and started. A participant whose policy
denies one WorkSpace is refused without a change, the process is restarted and
the state is read back, a second team's process (its own database and token
authority) and another Region see nothing, and everything is cleaned up.
No desktop exists: each asynchronous step settles after two seconds.
Run by hand: python3 -B test/e2e/workspaces_lifecycle.py
"""
import json
import tempfile
import time

from botocore.exceptions import ClientError
from aws_catalog import Team

TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'workspaces.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]})


def refused(code, function, **kwargs):
    try:
        function(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == 400, error.response
        return
    raise AssertionError(f'{function.__name__} unexpectedly succeeded')


def until(read, check, timeout=20):
    deadline = time.monotonic() + timeout
    while True:
        value = read()
        if check(value):
            return value
        assert time.monotonic() < deadline, f'did not settle: {value}'
        time.sleep(0.25)


def state(ws, workspace):
    found = ws.describe_workspaces(WorkspaceIds=[workspace])['Workspaces']
    return found[0]['State'] if found else None


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            ws, ec2, iam = team.client('workspaces'), team.client('ec2'), team.client('iam')
            vpc = ec2.create_vpc(CidrBlock='10.70.0.0/16')['Vpc']['VpcId']
            subnets = [ec2.create_subnet(VpcId=vpc, CidrBlock=f'10.70.{i}.0/24', AvailabilityZone=zone)['Subnet']['SubnetId']
                       for i, zone in ((1, 'us-east-1a'), (2, 'us-east-1b'), (3, 'us-east-1a'))]
            register = dict(WorkspaceDirectoryName='e2e corp', UserIdentityType='CUSTOMER_MANAGED', SubnetIds=subnets[:2])
            refused('WorkspacesDefaultRoleNotFoundException', ws.register_workspace_directory, **register)
            iam.create_role(RoleName='workspaces_DefaultRole', AssumeRolePolicyDocument=TRUST)
            refused('OperationNotSupportedException', ws.register_workspace_directory, **{**register, 'SubnetIds': [subnets[0], subnets[2]]})
            directory = ws.register_workspace_directory(**register)['DirectoryId']
            image = ws.import_workspace_image(Ec2ImageId='ami-0123456789abcdef0', IngestionProcess='BYOL_REGULAR',
                                              ImageName='e2e-win11', ImageDescription='Windows 11 BYOL')['ImageId']
            refused('ResourceUnavailableException', ws.create_workspace_bundle, BundleName='early', BundleDescription='early',
                    ImageId=image, ComputeType={'Name': 'VALUE'}, UserStorage={'Capacity': '10'})
            until(lambda: ws.describe_workspace_images(ImageIds=[image])['Images'][0]['State'], lambda s: s == 'AVAILABLE')
            until(lambda: ws.describe_workspace_directories(DirectoryIds=[directory])['Directories'][0]['State'], lambda s: s == 'REGISTERED')
            bundle = ws.create_workspace_bundle(BundleName='e2e-standard', BundleDescription='Standard', ImageId=image,
                                                ComputeType={'Name': 'STANDARD'}, UserStorage={'Capacity': '50'},
                                                RootStorage={'Capacity': '80'})['WorkspaceBundle']
            assert bundle['State'] == 'AVAILABLE' and bundle['CreationTime'].tzinfo is not None, bundle
            bundle = bundle['BundleId']
            created = ws.create_workspaces(Workspaces=[{'DirectoryId': directory, 'BundleId': bundle, 'UserName': 'e2e-user',
                                                        'WorkspaceProperties': {'RunningMode': 'AUTO_STOP'}}])
            assert not created['FailedRequests'], created
            workspace = created['PendingRequests'][0]['WorkspaceId']
            until(lambda: state(ws, workspace), lambda s: s == 'AVAILABLE')
            assert ws.describe_workspaces(DirectoryId=directory, UserName='E2E-USER')['Workspaces'][0]['WorkspaceId'] == workspace

            # A participant denied this WorkSpace is refused and nothing changes.
            arn = f'arn:aws:workspaces:us-east-1:000000000000:workspace/{workspace}'
            team.control('PUT', '/_simulator/v1/iam/principals/ws-operator/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'workspaces:*', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'workspaces:StopWorkspaces', 'Resource': arn}]})
            operator = team.client('workspaces', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'ws-operator'})['AccessToken'])
            refused('AccessDeniedException', operator.stop_workspaces, StopWorkspaceRequests=[{'WorkspaceId': workspace}])
            assert state(ws, workspace) == 'AVAILABLE'

            assert not ws.stop_workspaces(StopWorkspaceRequests=[{'WorkspaceId': workspace}])['FailedRequests']
            until(lambda: state(ws, workspace), lambda s: s == 'STOPPED')
            team.stop()
            team.start()
            ws = team.client('workspaces')
            assert state(ws, workspace) == 'STOPPED'
            assert ws.describe_workspace_bundles(BundleIds=[bundle])['Bundles'][0]['Name'] == 'e2e-standard'
            assert not ws.start_workspaces(StartWorkspaceRequests=[{'WorkspaceId': workspace}])['FailedRequests']
            until(lambda: state(ws, workspace), lambda s: s == 'AVAILABLE')

            for client in (other.client('workspaces'), team.client('workspaces', region='ap-northeast-1')):
                assert not client.describe_workspaces()['Workspaces']
                assert not client.describe_workspace_directories()['Directories']
                assert not client.describe_workspace_bundles()['Bundles']
                assert not client.describe_workspace_images()['Images']
            try:
                ws.reboot_workspaces(RebootWorkspaceRequests=[{'WorkspaceId': workspace}])
                raise AssertionError('RebootWorkspaces is not implemented')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 501, error.response

            refused('OperationNotSupportedException', ws.deregister_workspace_directory, DirectoryId=directory)
            assert not ws.terminate_workspaces(TerminateWorkspaceRequests=[{'WorkspaceId': workspace}])['FailedRequests']
            until(lambda: state(ws, workspace), lambda s: s is None)
            ws.delete_workspace_bundle(BundleId=bundle)
            ws.delete_workspace_image(ImageId=image)
            ws.deregister_workspace_directory(DirectoryId=directory)
            until(lambda: ws.describe_workspace_directories()['Directories'], lambda d: not d)
            for subnet in subnets:
                ec2.delete_subnet(SubnetId=subnet)
            ec2.delete_vpc(VpcId=vpc)
            iam.delete_role(RoleName='workspaces_DefaultRole')
            print('WorkSpaces lifecycle passed')
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()


if __name__ == '__main__':
    main()
