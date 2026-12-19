"""Drive AWS Device Farm device pools with boto3 against the built simulator.

Creates projects and device pools in us-west-2, the only Device Farm Region,
pages through ListDevicePools, refuses an unsupported rule operator, another
Region and the unimplemented run operations, restarts the process, checks
that a second team sees none of the first team's state, and deletes a project
together with its pools. No AWS account, device or network is used; the SDK
is held to the loopback origin. No device fleet exists: pool rules are stored
and returned, never evaluated, and no test runs.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def pools_of(client, project):
    found, token = [], None
    while True:
        page = client.list_device_pools(arn=project, **({'nextToken': token} if token else {}))
        found += [pool['name'] for pool in page['devicePools']]
        token = page.get('nextToken')
        if not token:
            return found


def main():
    android = [{'attribute': 'PLATFORM', 'operator': 'EQUALS', 'value': '"ANDROID"'}]
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            dfc = team.client('devicefarm')
            assert dfc.meta.region_name == 'us-west-2'
            project = dfc.create_project(name='app')['project']['arn']
            spare = dfc.create_project(name='spare')['project']['arn']
            pool = dfc.create_device_pool(projectArn=project, name='phones', description='Android phones', maxDevices=3,
                                          rules=android + [{'attribute': 'OS_VERSION', 'operator': 'GREATER_THAN_OR_EQUALS', 'value': '"12"'}])['devicePool']
            assert pool['type'] == 'PRIVATE' and pool['maxDevices'] == 3 and len(pool['rules']) == 2, pool
            assert pool['arn'].startswith('arn:aws:devicefarm:us-west-2:') and ':devicepool:' + project.rsplit(':', 1)[1] + '/' in pool['arn']
            refused(lambda: dfc.create_device_pool(projectArn=project, name='bad',
                                                   rules=[{'attribute': 'PLATFORM', 'operator': 'CONTAINS', 'value': 'x'}]), 'ArgumentException')
            refused(lambda: dfc.update_device_pool(arn=pool['arn'], maxDevices=2, clearMaxDevices=True), 'ArgumentException')
            updated = dfc.update_device_pool(arn=pool['arn'], name='tablets', clearMaxDevices=True,
                                             rules=[{'attribute': 'FORM_FACTOR', 'operator': 'EQUALS', 'value': '"TABLET"'}])['devicePool']
            assert updated['name'] == 'tablets' and 'maxDevices' not in updated and updated['description'] == 'Android phones', updated
            for i in range(55):
                dfc.create_device_pool(projectArn=project, name=f'p{i:02d}', rules=android)
            dfc.create_device_pool(projectArn=spare, name='spare-pool', rules=android)
            first_page = dfc.list_device_pools(arn=project)
            assert len(first_page['devicePools']) == 50 and first_page['nextToken']
            names = pools_of(dfc, project)
            assert names == ['tablets'] + [f'p{i:02d}' for i in range(55)], names
            assert dfc.list_device_pools(arn=project, type='CURATED')['devicePools'] == []
            dfc.tag_resource(ResourceARN=pool['arn'], Tags=[{'Key': 'team', 'Value': 'a'}])
            # Device Farm has one endpoint, in us-west-2; runs and uploads are not implemented.
            east = team.client('devicefarm', region='us-east-1')
            refused(lambda: east.list_projects(), 'ArgumentException')
            refused(lambda: dfc.schedule_run(projectArn=project, devicePoolArn=pool['arn'], test={'type': 'BUILTIN_FUZZ'}),
                    'UnknownOperationException', 501)
            refused(lambda: dfc.create_upload(projectArn=project, name='app.apk', type='ANDROID_APP'), 'UnknownOperationException', 501)

            # The second team has its own process, database and token.
            assert other.client('devicefarm').list_projects()['projects'] == []
            refused(lambda: other.client('devicefarm').get_device_pool(arn=pool['arn']), 'NotFoundException')

            team.stop()
            team.start()
            dfc = team.client('devicefarm')
            assert dfc.get_device_pool(arn=pool['arn'])['devicePool']['name'] == 'tablets'
            assert dfc.list_tags_for_resource(ResourceARN=pool['arn'])['Tags'] == [{'Key': 'team', 'Value': 'a'}]
            assert len(pools_of(dfc, project)) == 56

            dfc.delete_device_pool(arn=pool['arn'])
            refused(lambda: dfc.get_device_pool(arn=pool['arn']), 'NotFoundException')
            dfc.delete_project(arn=project)
            refused(lambda: dfc.list_device_pools(arn=project), 'NotFoundException')
            assert pools_of(dfc, spare) == ['spare-pool']
            dfc.delete_project(arn=spare)
            assert dfc.list_projects()['projects'] == []
        finally:
            team.stop()
            other.stop()
    print('Device pools, refusals, paging, restart, team isolation and project cleanup passed.')


if __name__ == '__main__':
    main()
