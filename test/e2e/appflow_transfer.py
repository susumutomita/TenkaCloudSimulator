"""Run an on-demand AppFlow transfer between two local S3 buckets through the SDK, across a restart.

Also keeps connector profiles, and reads both in the console and through the API reference.
Needs dist/tenkacloud-simulator; the service-scripts job of a manual CI run starts it.
"""
import tempfile
from pathlib import Path

from botocore.config import Config
from botocore.exceptions import ClientError
from playwright.sync_api import expect
from aws_catalog import Team
from scalar_reference import Reference

PLAIN_S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required')


def definition(name, trigger='OnDemand', prefix='in/'):
    flow = {
        'flowName': name,
        'triggerConfig': {'triggerType': trigger},
        'sourceFlowConfig': {'connectorType': 'S3', 'sourceConnectorProperties': {'S3': {
            'bucketName': 'flow-source', 'bucketPrefix': prefix, 's3InputFormatConfig': {'s3InputFileType': 'CSV'}}}},
        'destinationFlowConfigList': [{'connectorType': 'S3', 'destinationConnectorProperties': {'S3': {
            'bucketName': 'flow-target', 'bucketPrefix': 'out/', 's3OutputFormatConfig': {'fileType': 'CSV'}}}}],
        'tasks': [{'taskType': 'Map_all', 'sourceFields': [], 'connectorOperator': {'S3': 'NO_OP'}}],
    }
    if trigger == 'Scheduled':
        flow['triggerConfig']['triggerProperties'] = {'Scheduled': {'scheduleExpression': 'rate(1days)'}}
    return flow


def profile(name, url='https://crm.example.test', **credentials):
    config = {'connectorProfileProperties': {'Salesforce': {'instanceUrl': url}}}
    if credentials:
        config['connectorProfileCredentials'] = {'Salesforce': credentials}
    return {'connectorProfileName': name, 'connectionMode': 'Public', 'connectorProfileConfig': config}


def code(call):
    try:
        call()
    except ClientError as error:
        return error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
    raise AssertionError('the call must fail')


def main():
    with tempfile.TemporaryDirectory() as first_dir, tempfile.TemporaryDirectory() as second_dir:
        team, other = Team(first_dir), Team(second_dir)
        team.start()
        other.start()
        try:
            s3, flows = team.client('s3', config=PLAIN_S3), team.client('appflow')
            for bucket in ('flow-source', 'flow-target'):
                s3.create_bucket(Bucket=bucket)
            s3.put_object(Bucket='flow-source', Key='in/a.csv', Body=b'id\n1\n')
            s3.put_object(Bucket='flow-source', Key='in/nested/b.csv', Body=b'id\n22\n')
            s3.put_object(Bucket='flow-source', Key='skipped.csv', Body=b'x')
            flows.create_flow(**definition('copy'))
            flows.create_flow(**definition('nightly', 'Scheduled'))
            assert code(lambda: flows.start_flow(flowName='nightly')) == ('ConflictException', 409)
            assert code(lambda: flows.start_flow(flowName='absent')) == ('ResourceNotFoundException', 404)

            run = flows.start_flow(flowName='copy', clientToken='token-1')
            assert flows.start_flow(flowName='copy', clientToken='token-1')['executionId'] == run['executionId']
            for key, body in (('out/a.csv', b'id\n1\n'), ('out/nested/b.csv', b'id\n22\n')):
                assert s3.get_object(Bucket='flow-target', Key=key)['Body'].read() == body
            assert 'Contents' not in s3.list_objects_v2(Bucket='flow-target', Prefix='out/skipped')
            records = flows.describe_flow_execution_records(flowName='copy')['flowExecutions']
            assert [r['executionId'] for r in records] == [run['executionId']], records
            assert records[0]['executionStatus'] == 'Successful' and records[0]['executionResult']['bytesWritten'] == 11
            assert flows.describe_flow(flowName='copy')['lastRunExecutionDetails']['mostRecentExecutionStatus'] == 'Successful'
            assert flows.describe_flow_execution_records(flowName='nightly')['flowExecutions'] == []

            arn = flows.create_connector_profile(connectorType='Salesforce', **profile('crm', accessToken='synthetic-access'))['connectorProfileArn']
            assert code(lambda: flows.create_connector_profile(connectorType='Salesforce', **profile('crm'))) == ('ConflictException', 409)
            assert flows.update_connector_profile(**profile('crm', 'https://new.example.test', refreshToken='synthetic-refresh'))['connectorProfileArn'] == arn

            # Records, the token, the copied objects and the profile survive a restart.
            team.stop()
            team.start()
            s3, flows = team.client('s3', config=PLAIN_S3), team.client('appflow')
            assert flows.start_flow(flowName='copy', clientToken='token-1')['executionId'] == run['executionId']
            assert len(flows.describe_flow_execution_records(flowName='copy')['flowExecutions']) == 1
            assert s3.get_object(Bucket='flow-target', Key='out/a.csv')['Body'].read() == b'id\n1\n'
            stored, = flows.describe_connector_profiles(connectorProfileNames=['crm', 'absent'])['connectorProfileDetails']
            assert stored['connectorProfileArn'] == arn and stored['connectorProfileProperties'] == {'Salesforce': {'instanceUrl': 'https://new.example.test'}}
            assert 'credentialsArn' not in stored
            for file in Path(first_dir).rglob('*'):
                held = file.read_bytes() if file.is_file() else b''
                assert not any(secret in held for secret in (b'synthetic-access', b'synthetic-refresh')), f'{file} holds a credential'

            # A second team has its own process, database and token.
            assert code(lambda: other.client('appflow').describe_flow(flowName='copy'))[0] == 'ResourceNotFoundException'
            assert other.client('appflow').describe_connector_profiles()['connectorProfileDetails'] == []

            second = flows.start_flow(flowName='copy')
            page = flows.describe_flow_execution_records(flowName='copy', maxResults=1)
            assert page['flowExecutions'][0]['executionId'] == second['executionId'] and page['nextToken']
            rest = flows.describe_flow_execution_records(flowName='copy', maxResults=1, nextToken=page['nextToken'])
            assert rest['flowExecutions'][0]['executionId'] == run['executionId'] and 'nextToken' not in rest

            with Reference(team) as reference:
                sent = reference.rest('appflow', 'DescribeFlowExecutionRecords', 'POST', '/describe-flow-execution-records', body={'flowName': 'copy'})
                assert [r['executionId'] for r in sent['flowExecutions']] == [second['executionId'], run['executionId']], sent
                sent = reference.rest('appflow', 'DescribeConnectorProfiles', 'POST', '/describe-connector-profiles', body={'connectorType': 'Salesforce'})
                assert [p['connectorProfileArn'] for p in sent['connectorProfileDetails']] == [arn], sent
                with reference.console('Amazon AppFlow') as page:
                    page.get_by_role('link', name='copy', exact=True).click()
                    for execution in (second, run):
                        row = page.get_by_role('row').filter(has_text=execution['executionId'])
                        expect(row).to_contain_text('Successful')
                        expect(row.get_by_role('cell').last).to_have_text('11')
                with reference.console('Amazon AppFlow') as page:
                    page.get_by_role('tab', name='Connector profiles', exact=True).click()
                    page.get_by_role('link', name='crm', exact=True).click()
                    expect(page.get_by_text('https://new.example.test').first).to_be_visible()

            # A missing destination refuses the whole run.
            for key in ('out/a.csv', 'out/nested/b.csv'):
                s3.delete_object(Bucket='flow-target', Key=key)
            s3.delete_bucket(Bucket='flow-target')
            assert code(lambda: flows.start_flow(flowName='copy')) == ('ResourceNotFoundException', 404)
            assert len(flows.describe_flow_execution_records(flowName='copy')['flowExecutions']) == 2

            flows.delete_connector_profile(connectorProfileName='crm')
            assert flows.describe_connector_profiles()['connectorProfileDetails'] == []
            flows.delete_flow(flowName='copy')
            flows.delete_flow(flowName='nightly')
            assert code(lambda: flows.describe_flow_execution_records(flowName='copy'))[0] == 'ResourceNotFoundException'
            for key in ('in/a.csv', 'in/nested/b.csv', 'skipped.csv'):
                s3.delete_object(Bucket='flow-source', Key=key)
            s3.delete_bucket(Bucket='flow-source')
        finally:
            for t in (team, other):
                if t.process:
                    t.stop()
    print('On-demand S3 transfer, token replay, history paging, connector profiles, refusals, restart, team isolation, console, API reference and cleanup passed.')


if __name__ == '__main__':
    main()
