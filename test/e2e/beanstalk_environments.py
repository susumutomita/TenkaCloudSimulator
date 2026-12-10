"""Drive the Elastic Beanstalk environment workflow with boto3 against the built binary.

The simulator deploys nothing, so every launch and update must end in a
recorded failure (Ready, Health Red, an ERROR event) after the 10 second
window of the engine clock. The script waits for real time, restarts the
process in the middle and cleans up. It is run by hand; no CI step runs it.
"""
import tempfile
import time

from aws_catalog import Team, refused

STACK = '64bit Amazon Linux 2023 v6.1.0 running Python 3.12'


def wait(sdk, status, **filters):
    deadline = time.monotonic() + 30
    while True:
        [env] = sdk.describe_environments(EnvironmentNames=['shop-prod'], **filters)['Environments']
        if env['Status'] == status:
            return env
        assert time.monotonic() < deadline, f"environment stayed {env['Status']}, wanted {status}"
        time.sleep(0.5)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('elasticbeanstalk')
            sdk.create_application(ApplicationName='shop')
            for label in ('v1', 'v2'):
                sdk.create_application_version(ApplicationName='shop', VersionLabel=label)
            env = sdk.create_environment(ApplicationName='shop', EnvironmentName='shop-prod', SolutionStackName=STACK,
                                         VersionLabel='v1', Tags=[{'Key': 'team', 'Value': 'web'}])
            assert env['Status'] == 'Launching' and env['Health'] == 'Grey' and env['EnvironmentId'].startswith('e-'), env
            refused('InvalidParameterValue', lambda: sdk.update_environment(EnvironmentName='shop-prod', Description='x'), 400)
            refused('InvalidParameterValue', lambda: sdk.terminate_environment(EnvironmentName='shop-prod'), 400)
            refused('OperationInProgressFailure', lambda: sdk.delete_application(ApplicationName='shop'), 400)
            ready = wait(sdk, 'Ready')
            assert ready['Health'] == 'Red' and ready['VersionLabel'] == 'v1', ready
            events = sdk.describe_events(EnvironmentName='shop-prod')['Events']
            assert [e['Severity'] for e in events] == ['ERROR', 'INFO'], events
            assert 'Failed to launch environment' in events[0]['Message']

            team.stop()
            team.start()
            sdk = team.client('elasticbeanstalk')
            assert sdk.describe_environments()['Environments'][0]['EnvironmentId'] == env['EnvironmentId']
            assert len(sdk.describe_events(EnvironmentName='shop-prod')['Events']) == 2

            updated = sdk.update_environment(EnvironmentName='shop-prod', VersionLabel='v2')
            assert updated['Status'] == 'Updating' and updated['VersionLabel'] == 'v1', updated
            after = wait(sdk, 'Ready')
            assert after['Health'] == 'Red' and after['VersionLabel'] == 'v1', after
            failed = sdk.describe_events(EnvironmentName='shop-prod', VersionLabel='v2', Severity='ERROR')['Events']
            assert len(failed) == 1 and 'Failed to deploy application version v2' in failed[0]['Message'], failed
            assert sdk.update_environment(EnvironmentId=env['EnvironmentId'], Description='blue')['Description'] == 'blue'
            tags = sdk.list_tags_for_resource(ResourceArn=env['EnvironmentArn'])['ResourceTags']
            assert tags == [{'Key': 'team', 'Value': 'web'}], tags

            assert sdk.terminate_environment(EnvironmentName='shop-prod')['Status'] == 'Terminating'
            done = wait(sdk, 'Terminated', IncludeDeleted=True)
            assert done['Health'] == 'Grey'
            assert sdk.describe_environments()['Environments'] == []
            sdk.delete_application(ApplicationName='shop')
            assert sdk.describe_applications()['Applications'] == []
        finally:
            team.stop()
    print('Environment launch and update failures, restart, termination and cleanup passed.')


if __name__ == '__main__':
    main()
