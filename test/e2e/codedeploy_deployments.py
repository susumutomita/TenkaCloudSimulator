"""Drive the CodeDeploy deployment workflow with boto3 against the built binary.

The simulator deploys to no instance, so a deployment must end Failed with
NO_INSTANCES ten seconds of the engine clock after its creation, unless it is
stopped first, and a requested rollback must report that nothing can be
rolled back. The script waits for real time, restarts the process in the
middle and cleans up. The service-scripts job of a manual CI run starts it.
"""
import re
import tempfile
import time

from aws_catalog import Team, refused
from aws_catalog_console import expect_record
from scalar_reference import Reference

ROLE = 'arn:aws:iam::000000000000:role/deploy'
REVISION = {'revisionType': 'S3', 's3Location': {'bucket': 'artifacts', 'key': 'web.zip', 'bundleType': 'zip'}}


def wait(sdk, deployment, status):
    deadline = time.monotonic() + 30
    while True:
        info = sdk.get_deployment(deploymentId=deployment)['deploymentInfo']
        if info['status'] == status:
            return info
        assert time.monotonic() < deadline, f"deployment stayed {info['status']}, wanted {status}"
        time.sleep(0.5)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('codedeploy')
            sdk.create_application(applicationName='web')
            group = sdk.create_deployment_group(
                applicationName='web', deploymentGroupName='prod', serviceRoleArn=ROLE,
                ec2TagFilters=[{'Key': 'Name', 'Value': 'web', 'Type': 'KEY_AND_VALUE'}],
                autoRollbackConfiguration={'enabled': True, 'events': ['DEPLOYMENT_FAILURE']})['deploymentGroupId']
            refused('InvalidLoadBalancerInfoException', lambda: sdk.create_deployment_group(
                applicationName='web', deploymentGroupName='lb', serviceRoleArn=ROLE,
                loadBalancerInfo={'elbInfoList': [{'name': 'web'}]}), 400)

            first = sdk.create_deployment(applicationName='web', deploymentGroupName='prod', revision=REVISION)['deploymentId']
            created = sdk.get_deployment(deploymentId=first)['deploymentInfo']
            assert created['status'] == 'Created' and 'startTime' not in created and 'rollbackInfo' not in created, created
            refused('DeploymentLimitExceededException', lambda: sdk.create_deployment(
                applicationName='web', deploymentGroupName='prod', revision=REVISION), 400)
            running = wait(sdk, first, 'InProgress')
            assert 'startTime' in running and 'completeTime' not in running, running

            team.stop()
            team.start()
            sdk = team.client('codedeploy')
            failed = wait(sdk, first, 'Failed')
            assert failed['errorInformation']['code'] == 'NO_INSTANCES', failed
            assert set(failed['rollbackInfo']) == {'rollbackMessage'}, failed
            assert failed['createTime'] == created['createTime'] and failed['completeTime'] > failed['startTime'], failed
            assert failed['deploymentOverview'] == {k: 0 for k in ('Pending', 'InProgress', 'Succeeded', 'Failed', 'Skipped', 'Ready')}
            refused('DeploymentAlreadyCompletedException', lambda: sdk.stop_deployment(deploymentId=first), 400)

            second = sdk.create_deployment(applicationName='web', deploymentGroupName='prod', revision=REVISION,
                                           autoRollbackConfiguration={'enabled': False})['deploymentId']
            assert sdk.stop_deployment(deploymentId=second)['status'] == 'Succeeded'
            stopped = sdk.get_deployment(deploymentId=second)['deploymentInfo']
            assert stopped['status'] == 'Stopped' and 'rollbackInfo' not in stopped and 'errorInformation' not in stopped, stopped
            third = sdk.create_deployment(applicationName='web', deploymentGroupName='prod', revision=REVISION)['deploymentId']
            assert sdk.stop_deployment(deploymentId=third, autoRollbackEnabled=True)['status'] == 'Succeeded'
            assert 'rollbackMessage' in sdk.get_deployment(deploymentId=third)['deploymentInfo']['rollbackInfo']

            pages = sdk.get_paginator('list_deployments').paginate(applicationName='web', deploymentGroupName='prod')
            assert [d for page in pages for d in page['deployments']] == [third, second, first]
            assert sdk.list_deployments(includeOnlyStatuses=['Failed'])['deployments'] == [first]
            infos = sdk.batch_get_deployments(deploymentIds=[first, third])['deploymentsInfo']
            assert [i['status'] for i in infos] == ['Failed', 'Stopped'], infos
            # The API reference and the console read the same deployments.
            with Reference(team) as reference:
                seen = reference.target('codedeploy', 'GetDeployment', {'deploymentId': first})['deploymentInfo']
                assert (seen['deploymentId'], seen['status'], seen['errorInformation']['code']) == (first, 'Failed', 'NO_INSTANCES'), seen
                with reference.console('AWS CodeDeploy') as page:
                    page.get_by_role('button', name=re.compile('^Application')).click()
                    page.get_by_role('option', name='web', exact=True).click()
                    page.get_by_role('row', name='prod', exact=True).get_by_role('radio').click()
                    expect_record(page, {'Deployment ID': first, 'Status': 'Failed', 'Error code': 'NO_INSTANCES'})
                    expect_record(page, {'Deployment ID': third, 'Status': 'Stopped', 'Error code': '-'})
            info = sdk.get_deployment_group(applicationName='web', deploymentGroupName='prod')['deploymentGroupInfo']
            assert info['deploymentGroupId'] == group and info['lastAttemptedDeployment']['deploymentId'] == third, info
            assert 'lastSuccessfulDeployment' not in info

            assert sdk.delete_deployment_group(applicationName='web', deploymentGroupName='prod')['hooksNotCleanedUp'] == []
            refused('DeploymentDoesNotExistException', lambda: sdk.get_deployment(deploymentId=first), 400)
            sdk.delete_application(applicationName='web')
            assert sdk.list_applications()['applications'] == [] and sdk.list_deployments()['deployments'] == []
        finally:
            team.stop()
    print('Deployment failure with NO_INSTANCES, stop, rollback state, restart and cleanup passed.')


if __name__ == '__main__':
    main()
