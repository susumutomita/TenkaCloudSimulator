"""Drive Amazon GameLift Servers builds, Anywhere fleets and computes with boto3.

Two teams run the built simulator. Team A uploads a build zip to its local S3
bucket, creates a build from it with an IAM role that trusts GameLift, creates
an Anywhere fleet on a custom location, registers and lists computes, survives
a restart and cleans up. Team B sees none of it. A participant without
permissions is refused before anything is stored. Run by hand:

    python -B test/e2e/gamelift_hosting.py   (needs dist/tenkacloud-simulator)
"""
import io
import json
import secrets
import tempfile
import zipfile

from botocore.exceptions import ClientError

from aws_catalog import Team

TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Principal': {'Service': 'gamelift.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]})


def fixture_values(team):
    """Create the bucket, build zip and storage role a CreateBuild step needs."""
    suffix = secrets.token_hex(4)
    bucket, key, role = f'game-builds-{suffix}', 'arena/build.zip', f'gamelift-build-{suffix}'
    archive = io.BytesIO()
    with zipfile.ZipFile(archive, 'w') as files:
        files.writestr('arena-server', '#!/bin/sh\necho arena\n')
    s3, iam = team.client('s3'), team.client('iam')
    s3.create_bucket(Bucket=bucket)
    s3.put_object(Bucket=bucket, Key=key, Body=archive.getvalue())
    arn = iam.create_role(RoleName=role, AssumeRolePolicyDocument=TRUST)['Role']['Arn']
    iam.put_role_policy(RoleName=role, PolicyName='build', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['s3:GetObject', 's3:GetObjectVersion'], 'Resource': f'arn:aws:s3:::{bucket}/arena/*'}]}))
    return {'buildBucket': bucket, 'buildKey': key, 'buildRole': arn}


def refused(call, code, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return error.response
    raise AssertionError(f'{call.__name__} was not refused')


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-gl-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-gl-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            values = fixture_values(a)
            gl = a.client('gamelift')
            location = {'Bucket': values['buildBucket'], 'Key': values['buildKey'], 'RoleArn': values['buildRole']}

            # A participant without GameLift permissions stores nothing.
            a.control('PUT', '/_simulator/v1/iam/principals/gl-nobody/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = a.client('gamelift', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'gl-nobody'})['AccessToken'])
            refused(nobody.create_build, 'AccessDeniedException', Name='x', OperatingSystem='AMAZON_LINUX_2023', StorageLocation=location)
            assert gl.list_builds()['Builds'] == []

            # The storage role must be able to read the file.
            missing = dict(location, Key='arena/missing.zip')
            refused(gl.create_build, 'InvalidRequestException', Name='x', OperatingSystem='AMAZON_LINUX_2023', StorageLocation=missing)
            refused(gl.create_build, 'InvalidRequestException', Name='x', OperatingSystem='AMAZON_LINUX_2023')
            build = gl.create_build(Name='arena', Version='1.0', OperatingSystem='AMAZON_LINUX_2023', StorageLocation=location,
                                    Tags=[{'Key': 'team', 'Value': 'a'}])['Build']
            assert build['Status'] == 'READY' and build['SizeOnDisk'] == 0 and build['ServerSdkVersion'] == '4.0.2', build
            assert gl.update_build(BuildId=build['BuildArn'], Version='1.1')['Build']['Version'] == '1.1'

            gl.create_location(LocationName='custom-home-lab')
            fleet = gl.create_fleet(Name='lab', ComputeType='ANYWHERE', Locations=[{'Location': 'custom-home-lab'}],
                                    AnywhereConfiguration={'Cost': '0.25'})
            attributes = fleet['FleetAttributes']
            assert attributes['Status'] == 'ACTIVE' and fleet['LocationStates'] == [{'Location': 'custom-home-lab', 'Status': 'ACTIVE'}], fleet
            fleet_id = attributes['FleetId']
            refused(gl.create_fleet, 'InvalidRequestException', Name='ec2', Locations=[{'Location': 'custom-home-lab'}])
            for name in ('box-1', 'box-2', 'box-3'):
                compute = gl.register_compute(FleetId=fleet_id, ComputeName=name, IpAddress='192.0.2.10', Location='custom-home-lab')['Compute']
                assert compute['ComputeStatus'] == 'Active' and 'GameLiftServiceSdkEndpoint' not in compute, compute
            refused(gl.register_compute, 'ConflictException', FleetId=fleet_id, ComputeName='box-1', IpAddress='192.0.2.11', Location='custom-home-lab')
            first = gl.list_compute(FleetId=fleet_id, Limit=2)
            rest = gl.list_compute(FleetId=fleet_id, Limit=2, NextToken=first['NextToken'])
            assert [c['ComputeName'] for c in first['ComputeList'] + rest['ComputeList']] == ['box-1', 'box-2', 'box-3'] and 'NextToken' not in rest
            refused(gl.delete_location, 'InvalidRequestException', LocationName='custom-home-lab')
            # No game server process has been reported, so no session can be hosted.
            refused(gl.create_game_session, 'FleetCapacityExceededException', FleetId=fleet_id, Location='custom-home-lab', MaximumPlayerSessionCount=2)

            # Team B shares no state with team A.
            other = b.client('gamelift')
            assert other.list_builds()['Builds'] == [] and other.list_fleets()['FleetIds'] == []

            a.stop()
            a.start()
            gl = a.client('gamelift')
            assert gl.describe_build(BuildId=build['BuildId'])['Build']['Version'] == '1.1'
            assert gl.describe_compute(FleetId=fleet_id, ComputeName='box-2')['Compute']['Location'] == 'custom-home-lab'
            assert gl.list_tags_for_resource(ResourceARN=build['BuildArn'])['Tags'] == [{'Key': 'team', 'Value': 'a'}]

            gl.deregister_compute(FleetId=fleet_id, ComputeName='box-3')
            gl.delete_fleet(FleetId=fleet_id)
            gl.delete_location(LocationName='custom-home-lab')
            gl.delete_build(BuildId=build['BuildId'])
            assert gl.list_builds()['Builds'] == [] and gl.list_fleets()['FleetIds'] == []
            refused(gl.describe_compute, 'NotFoundException', FleetId=fleet_id, ComputeName='box-1')
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
    print('GameLift build from local S3, Anywhere fleet, computes, denial, two-team isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()
