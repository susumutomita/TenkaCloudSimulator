"""The log of a Lambda function through the AWS SDK and CloudFormation, on owned local state.

SIMULATOR_BINARY=dist/tenkacloud-simulator python test/e2e/lambda_logs.py"""
import json
import re
import tempfile

import boto3
from botocore.config import Config
from sqs import Team

CODE = '''import json
def handler(event, context):
    print('tide', event['height'])
    if event['height'] > 9:
        raise ValueError('too high')
    return {'request': context.aws_request_id, 'stream': context.log_stream_name}
'''
TEMPLATE = json.dumps({
    'Resources': {
        'Logs': {'Type': 'AWS::Logs::LogGroup', 'Properties': {
            'LogGroupName': {'Fn::Sub': '/aws/lambda/${AWS::StackName}-gauge'}, 'RetentionInDays': 1}},
        'Role': {'Type': 'AWS::IAM::Role', 'Properties': {
            'AssumeRolePolicyDocument': {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Principal': {'Service': 'lambda.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]},
            'Policies': [{'PolicyName': 'logs', 'PolicyDocument': {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['logs:CreateLogStream', 'logs:PutLogEvents'],
                 'Resource': {'Fn::GetAtt': ['Logs', 'Arn']}}]}}]}},
        'Gauge': {'Type': 'AWS::Lambda::Function', 'Properties': {
            'FunctionName': {'Fn::Sub': '${AWS::StackName}-gauge'}, 'Runtime': 'python3.12', 'Handler': 'index.handler',
            'Role': {'Fn::GetAtt': ['Role', 'Arn']}, 'LoggingConfig': {'LogGroup': {'Ref': 'Logs'}},
            'Code': {'ZipFile': CODE}}}}})


def client(team, service):
    c = boto3.client(service, endpoint_url=team.endpoint, region_name='us-east-1',
                     aws_access_key_id='TCSIMLOGS', aws_secret_access_key='dummy-local-only',
                     config=Config(proxies={}, retries={'max_attempts': 0}))
    c.meta.events.register(f'before-send.{service}',
                           lambda request, **_: request.headers.update({'X-Simulator-Token': team.token}) or None)
    team.clients.append(c)
    return c


def messages(logs, group):
    stream, = logs.describe_log_streams(logGroupName=group)['logStreams']
    events = logs.get_log_events(logGroupName=group, logStreamName=stream['logStreamName'], startFromHead=True)
    return stream['logStreamName'], [event['message'] for event in events['events']]


def run():
    with tempfile.TemporaryDirectory(prefix='lambda-logs-') as folder:
        team = Team(folder)
        try:
            team.start()
            logs, functions, stacks = client(team, 'logs'), client(team, 'lambda'), client(team, 'cloudformation')
            stacks.create_stack(StackName='tide', TemplateBody=TEMPLATE, Capabilities=['CAPABILITY_IAM'])
            group, = logs.describe_log_groups()['logGroups']
            assert (group['logGroupName'], group['retentionInDays']) == ('/aws/lambda/tide-gauge', 1), group
            assert functions.get_function_configuration(FunctionName='tide-gauge')['LoggingConfig'] == {
                'LogFormat': 'Text', 'LogGroup': group['logGroupName']}
            answer = json.load(functions.invoke(FunctionName='tide-gauge', Payload=b'{"height":3}')['Payload'])
            stream, lines = messages(logs, group['logGroupName'])
            assert stream == answer['stream'], (stream, answer)
            assert lines[:3] == [f'START RequestId: {answer["request"]} Version: $LATEST', 'tide 3',
                                 f'END RequestId: {answer["request"]}'], lines
            assert re.fullmatch(r'REPORT RequestId: \S+\tDuration: [\d.]+ ms\tBilled Duration: \d+ ms\tMemory Size: 128 MB\t', lines[3]), lines
            assert functions.invoke(FunctionName='tide-gauge', Payload=b'{"height":10}')['FunctionError'] == 'Unhandled'
            _, lines = messages(logs, group['logGroupName'])
            assert lines[5:7] == ['tide 10', '[ERROR] ValueError: too high'], lines
            stacks.delete_stack(StackName='tide')
            assert logs.describe_log_groups()['logGroups'] == []
        finally:
            team.stop()
    print('Lambda logs: declared group with retention, function output, error and cleanup through the SDK passed.')


if __name__ == '__main__':
    run()
