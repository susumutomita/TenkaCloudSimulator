"""Drive ECS tasks and services through the built simulator with the pinned boto3, across a restart.

Run by hand: python3 -B test/e2e/ecs_tasks_services.py (needs dist/tenkacloud-simulator).
No CI step runs this script; aws_catalog_fixtures.py (make e2e) covers the same operations with the ecs fixture.
"""
import tempfile
import time

from aws_catalog import Team, refused

NETWORK = {'awsvpcConfiguration': {'subnets': ['subnet-0e2e']}}


def task_state(sdk, arn):
    [task] = sdk.describe_tasks(cluster='e2e', tasks=[arn], include=['TAGS'])['tasks']
    return task


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('ecs')
            sdk.create_cluster(clusterName='e2e', capacityProviders=['FARGATE', 'FARGATE_SPOT'])
            sdk.register_task_definition(family='e2e-web', requiresCompatibilities=['FARGATE'], networkMode='awsvpc', cpu='256', memory='512',
                                         containerDefinitions=[{'name': 'web', 'image': 'public.ecr.aws/nginx/nginx:latest'}])
            run = sdk.run_task(cluster='e2e', taskDefinition='e2e-web', launchType='FARGATE', count=2, networkConfiguration=NETWORK,
                               startedBy='e2e', clientToken='e2e-run', tags=[{'key': 'team', 'value': 'a'}])
            arns = [t['taskArn'] for t in run['tasks']]
            assert len(arns) == 2 and all(t['lastStatus'] == 'PROVISIONING' for t in run['tasks']) and not run['failures'], run
            replay = sdk.run_task(cluster='e2e', taskDefinition='e2e-web', launchType='FARGATE', count=2, networkConfiguration=NETWORK,
                                  startedBy='e2e', clientToken='e2e-run', tags=[{'key': 'team', 'value': 'a'}])
            assert [t['taskArn'] for t in replay['tasks']] == arns
            refused('ConflictException', lambda: sdk.run_task(cluster='e2e', taskDefinition='e2e-web', launchType='FARGATE', networkConfiguration=NETWORK, clientToken='e2e-run'), 400)
            refused('InvalidParameterException', lambda: sdk.run_task(cluster='e2e', taskDefinition='e2e-web', launchType='EC2'))
            refused('ClusterNotFoundException', lambda: sdk.run_task(cluster='absent', taskDefinition='e2e-web', launchType='FARGATE', networkConfiguration=NETWORK))
            stopped = sdk.stop_task(cluster='e2e', task=arns[0], reason='e2e stop')['task']
            assert stopped['stopCode'] == 'UserInitiated' and stopped['stoppedReason'] == 'e2e stop', stopped
            assert sdk.list_tasks(cluster='e2e', startedBy='e2e')['taskArns'] == arns
            service = sdk.create_service(cluster='e2e', serviceName='api', taskDefinition='e2e-web', desiredCount=0, launchType='FARGATE',
                                         networkConfiguration=NETWORK)['service']
            assert service['status'] == 'ACTIVE' and service['deployments'][0]['rolloutState'] == 'COMPLETED', service
            refused('InvalidParameterException', lambda: sdk.update_service(cluster='e2e', service='api', desiredCount=1))
            refused('ClusterContainsServicesException', lambda: sdk.delete_cluster(cluster='e2e'))
            team.stop()
            team.start()
            sdk = team.client('ecs')
            deadline = time.monotonic() + 10
            while task_state(sdk, arns[1])['lastStatus'] != 'STOPPED':
                assert time.monotonic() < deadline, 'the task stayed PROVISIONING'
                time.sleep(0.25)
            failed = task_state(sdk, arns[1])
            assert failed['stopCode'] == 'TaskFailedToStart' and failed['tags'] == [{'key': 'team', 'value': 'a'}], failed
            assert task_state(sdk, arns[0])['stopCode'] == 'UserInitiated'
            assert set(sdk.list_tasks(cluster='e2e', desiredStatus='STOPPED')['taskArns']) == set(arns)
            assert sdk.list_services(cluster='e2e')['serviceArns'] == [service['serviceArn']]
            assert sdk.describe_clusters(clusters=['e2e'])['clusters'][0]['activeServicesCount'] == 1
            updated = sdk.update_service(cluster='e2e', service='api', forceNewDeployment=True)['service']
            assert updated['deployments'][0]['id'] != service['deployments'][0]['id']
            assert sdk.delete_service(cluster='e2e', service='api')['service']['status'] == 'INACTIVE'
            assert sdk.list_services(cluster='e2e')['serviceArns'] == []
            other = team.client('ecs', region='ap-northeast-1')
            refused('ClusterNotFoundException', lambda: other.describe_tasks(cluster='e2e', tasks=arns))
            sdk.delete_cluster(cluster='e2e')
            sdk.deregister_task_definition(taskDefinition='e2e-web:1')
            assert sdk.list_clusters()['clusterArns'] == []
        finally:
            team.stop()
    print('ECS RunTask with replay and conflict, StopTask, TaskFailedToStart after restart, a desiredCount 0 service, deployment, deletion and cleanup passed.')


if __name__ == '__main__':
    main()
