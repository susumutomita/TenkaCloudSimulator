"""Run an on-demand AppFlow transfer between two local S3 buckets through the SDK, across a restart.

Run by hand after building dist/tenkacloud-simulator; no CI step runs it.
"""
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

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

            # Records, the token and the copied objects survive a restart.
            team.stop()
            team.start()
            s3, flows = team.client('s3', config=PLAIN_S3), team.client('appflow')
            assert flows.start_flow(flowName='copy', clientToken='token-1')['executionId'] == run['executionId']
            assert len(flows.describe_flow_execution_records(flowName='copy')['flowExecutions']) == 1
            assert s3.get_object(Bucket='flow-target', Key='out/a.csv')['Body'].read() == b'id\n1\n'

            # A second team has its own process, database and token.
            assert code(lambda: other.client('appflow').describe_flow(flowName='copy'))[0] == 'ResourceNotFoundException'

            second = flows.start_flow(flowName='copy')
            page = flows.describe_flow_execution_records(flowName='copy', maxResults=1)
            assert page['flowExecutions'][0]['executionId'] == second['executionId'] and page['nextToken']
            rest = flows.describe_flow_execution_records(flowName='copy', maxResults=1, nextToken=page['nextToken'])
            assert rest['flowExecutions'][0]['executionId'] == run['executionId'] and 'nextToken' not in rest

            # A missing destination refuses the whole run.
            for key in ('out/a.csv', 'out/nested/b.csv'):
                s3.delete_object(Bucket='flow-target', Key=key)
            s3.delete_bucket(Bucket='flow-target')
            assert code(lambda: flows.start_flow(flowName='copy')) == ('ResourceNotFoundException', 404)
            assert len(flows.describe_flow_execution_records(flowName='copy')['flowExecutions']) == 2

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
    print('On-demand S3 transfer, token replay, history paging, refusals, restart, team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
