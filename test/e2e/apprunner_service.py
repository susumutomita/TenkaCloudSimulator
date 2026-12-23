"""Drive an App Runner service through the built simulator with the pinned boto3, across restarts.

Run by hand: python3 -B test/e2e/apprunner_service.py (needs dist/tenkacloud-simulator).
No CI step runs this script; aws_catalog_fixtures.py covers the same operations in CI.
"""
import tempfile
import time
import urllib.error
import urllib.request

from botocore.exceptions import ClientError
from aws_catalog import Team

# A runnable image source, which aws_catalog_console.py uses too.
IMAGE = {'ImageRepository': {
    'ImageIdentifier': 'public.ecr.aws/docker/library/python:3.12', 'ImageRepositoryType': 'ECR_PUBLIC', 'ImageConfiguration': {
        'StartCommand': "python3 -c 'from wsgiref.simple_server import make_server; make_server(\"\", 8080, "
                        "lambda request, start: (start(\"200 OK\", []), [b\"hello\"])[1]).serve_forever()'"}}}


def settle(client, arn, status):
    deadline = time.monotonic() + 30
    while True:
        service = client.describe_service(ServiceArn=arn)['Service']
        if service['Status'] == status:
            return service
        assert time.monotonic() < deadline, f'service stayed {service["Status"]}, wanted {status}'
        time.sleep(0.25)


def refused(code, function, **kwargs):
    try:
        function(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return
    raise AssertionError(f'expected {code}')


def send(team, url, **headers):
    """The status of a request to the service and its body."""
    request = urllib.request.Request(f'{team.endpoint}/_apprunner/{url}/', headers={
        'X-Simulator-Service': 'apprunner', **{name.replace('_', '-'): value for name, value in headers.items()}})
    try:
        with urllib.request.urlopen(request, timeout=120) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as error:
        with error:
            return error.code, error.read()


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('apprunner')
            scaling = sdk.create_auto_scaling_configuration(AutoScalingConfigurationName='e2e-scale', MaxSize=4)['AutoScalingConfiguration']['AutoScalingConfigurationArn']
            created = sdk.create_service(ServiceName='e2e-service', SourceConfiguration=IMAGE, AutoScalingConfigurationArn=scaling,
                                         Tags=[{'Key': 'team', 'Value': 'a'}])
            arn = created['Service']['ServiceArn']
            assert created['Service']['Status'] == 'OPERATION_IN_PROGRESS'
            refused('InvalidStateException', sdk.pause_service, ServiceArn=arn)
            refused('InvalidRequestException', sdk.delete_auto_scaling_configuration, AutoScalingConfigurationArn=scaling)
            url = settle(sdk, arn, 'RUNNING')['ServiceUrl']
            # The Authorization of a service never stands for the simulator token.
            assert send(team, url, X_Simulator_Token=team.token, Authorization='Bearer own-key') == (200, b'hello')
            for authorization in ('Bearer own-key', 'Bearer ' + team.token):
                assert send(team, url, Authorization=authorization)[0] == 401, 'a request without the simulator token was served'
            team.stop()
            team.start()
            sdk = team.client('apprunner')
            assert sdk.describe_service(ServiceArn=arn)['Service']['Status'] == 'RUNNING'
            sdk.pause_service(ServiceArn=arn)
            settle(sdk, arn, 'PAUSED')
            refused('InvalidStateException', sdk.update_service, ServiceArn=arn, InstanceConfiguration={'Cpu': '2 vCPU', 'Memory': '4 GB'})
            team.stop()
            team.start()
            sdk = team.client('apprunner')
            assert sdk.describe_service(ServiceArn=arn)['Service']['Status'] == 'PAUSED'
            sdk.resume_service(ServiceArn=arn)
            settle(sdk, arn, 'RUNNING')
            sdk.update_service(ServiceArn=arn, InstanceConfiguration={'Cpu': '2 vCPU', 'Memory': '4 GB'})
            settle(sdk, arn, 'RUNNING')
            sdk.start_deployment(ServiceArn=arn)
            settle(sdk, arn, 'RUNNING')
            types = [o['Type'] for o in sdk.list_operations(ServiceArn=arn)['OperationSummaryList']]
            assert types == ['START_DEPLOYMENT', 'UPDATE_SERVICE', 'RESUME_SERVICE', 'PAUSE_SERVICE', 'CREATE_SERVICE'], types
            assert [s['ServiceArn'] for s in sdk.list_services()['ServiceSummaryList']] == [arn]
            assert not team.client('apprunner', region='eu-west-1').list_services()['ServiceSummaryList']
            sdk.delete_service(ServiceArn=arn)
            assert settle(sdk, arn, 'DELETED')['DeletedAt']
            assert not sdk.list_services()['ServiceSummaryList']
            sdk.delete_auto_scaling_configuration(AutoScalingConfigurationArn=scaling)
        finally:
            team.stop()
    print('App Runner create, pause, resume, update, deployment and delete across three restarts passed.')


if __name__ == '__main__':
    main()
