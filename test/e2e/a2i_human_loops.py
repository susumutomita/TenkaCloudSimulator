"""Drive Amazon Augmented AI human loops through boto3, the operator's synthetic reviewer and a restart.

Run by hand against the built binary (it is not part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/a2i_human_loops.py

The workflow: an IAM role that trusts sagemaker.amazonaws.com and may write
the output prefix, an S3 bucket, a SageMaker human task UI and a custom-task
flow definition, StartHumanLoop, ListHumanLoops and DescribeHumanLoop, the
operator-only completion control POST /_simulator/v1/a2i/human-loops (not an
AWS API), the output.json read back from S3, a restart, StopHumanLoop and
DeleteHumanLoop. A participant without permissions is refused before any
change. No AWS account or network is used.
"""
import json
import tempfile
import urllib.error

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

TRUST = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'sagemaker.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
POLICY = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 's3:PutObject', 'Resource': 'arn:aws:s3:::a2i-e2e/reviews/*'}]}


def create_flow(team, name, ui_name, role='arn:aws:iam::000000000000:role/A2IE2EFlow', task_count=1):
    sagemaker = team.client('sagemaker')
    ui = sagemaker.create_human_task_ui(HumanTaskUiName=ui_name, UiTemplate={'Content': '<crowd-form><crowd-input name="ok"></crowd-input></crowd-form>'})['HumanTaskUiArn']
    return sagemaker.create_flow_definition(FlowDefinitionName=name, RoleArn=role, OutputConfig={'S3OutputPath': 's3://a2i-e2e/reviews/'},
        HumanLoopConfig={'WorkteamArn': 'arn:aws:sagemaker:us-east-1:000000000000:workteam/private-crowd/team', 'HumanTaskUiArn': ui,
                         'TaskTitle': 'Review', 'TaskDescription': 'Review the extracted value.', 'TaskCount': task_count})['FlowDefinitionArn']


def refused(code, function):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return
    raise AssertionError(f'expected {code}')


def complete(team, name, answers, status=200):
    try:
        return team.control('POST', '/_simulator/v1/a2i/human-loops', {'region': 'us-east-1', 'humanLoopName': name, 'answers': answers})
    except urllib.error.HTTPError as error:
        assert error.code == status, (error.code, error.read())
        return None


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            iam = team.client('iam')
            s3 = team.client('s3', config=Config(request_checksum_calculation='when_required', response_checksum_validation='when_required'))
            a2i = team.client('sagemaker-a2i-runtime')
            iam.create_role(RoleName='A2IE2EFlow', AssumeRolePolicyDocument=json.dumps(TRUST))
            iam.put_role_policy(RoleName='A2IE2EFlow', PolicyName='out', PolicyDocument=json.dumps(POLICY))
            s3.create_bucket(Bucket='a2i-e2e')
            flow = create_flow(team, 'invoice-review', 'invoice-ui', task_count=2)

            # A participant that may only read is refused before any change.
            team.control('PUT', '/_simulator/v1/iam/principals/a2i-reader/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['sagemaker:ListHumanLoops', 'sagemaker:DescribeHumanLoop'], 'Resource': '*'}]})
            reader = team.client('sagemaker-a2i-runtime', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'a2i-reader'})['AccessToken'])
            refused('AccessDeniedException', lambda: reader.start_human_loop(HumanLoopName='denied', FlowDefinitionArn=flow, HumanLoopInput={'InputContent': '{}'}))
            assert reader.list_human_loops(FlowDefinitionArn=flow)['HumanLoopSummaries'] == []

            arn = a2i.start_human_loop(HumanLoopName='invoice-1', FlowDefinitionArn=flow, HumanLoopInput={'InputContent': json.dumps({'total': '12.30'})},
                                       DataAttributes={'ContentClassifiers': ['FreeOfPersonallyIdentifiableInformation']})['HumanLoopArn']
            assert arn == 'arn:aws:sagemaker:us-east-1:000000000000:human-loop/invoice-1'
            assert a2i.start_human_loop(HumanLoopName='invoice-1', FlowDefinitionArn=flow, HumanLoopInput={'InputContent': json.dumps({'total': '12.30'})},
                                        DataAttributes={'ContentClassifiers': ['FreeOfPersonallyIdentifiableInformation']})['HumanLoopArn'] == arn
            refused('ConflictException', lambda: a2i.start_human_loop(HumanLoopName='invoice-1', FlowDefinitionArn=flow, HumanLoopInput={'InputContent': '{}'}))
            described = a2i.describe_human_loop(HumanLoopName='invoice-1')
            assert described['HumanLoopStatus'] == 'InProgress' and 'HumanLoopOutput' not in described, described
            refused('ValidationException', lambda: a2i.delete_human_loop(HumanLoopName='invoice-1'))

            # The operator's synthetic reviewers answer; TaskCount is 2.
            complete(team, 'invoice-1', [{'answerContent': {'ok': True}}], status=400)
            done = complete(team, 'invoice-1', [{'workerId': 'r1', 'answerContent': {'ok': True}}, {'workerId': 'r2', 'answerContent': {'ok': False}}])
            assert done['HumanLoopStatus'] == 'Completed', done
            bucket, key = done['OutputS3Uri'][len('s3://'):].split('/', 1)
            assert key.startswith('reviews/invoice-review/') and key.endswith('/invoice-1/output.json'), key
            output = json.loads(s3.get_object(Bucket=bucket, Key=key)['Body'].read())
            assert output['flowDefinitionArn'] == flow and output['humanLoopName'] == 'invoice-1' and output['inputContent'] == {'total': '12.30'}
            assert [a['workerId'] for a in output['humanAnswers']] == ['r1', 'r2'] and output['humanAnswers'][1]['answerContent'] == {'ok': False}

            a2i.start_human_loop(HumanLoopName='invoice-2', FlowDefinitionArn=flow, HumanLoopInput={'InputContent': '{}'})
            team.stop()
            team.start()
            loops = {s['HumanLoopName']: s['HumanLoopStatus'] for s in a2i.list_human_loops(FlowDefinitionArn=flow)['HumanLoopSummaries']}
            assert loops == {'invoice-1': 'Completed', 'invoice-2': 'InProgress'}, loops
            assert a2i.describe_human_loop(HumanLoopName='invoice-1')['HumanLoopOutput']['OutputS3Uri'] == done['OutputS3Uri']
            a2i.stop_human_loop(HumanLoopName='invoice-2')
            assert a2i.describe_human_loop(HumanLoopName='invoice-2')['HumanLoopStatus'] == 'Stopped'
            complete(team, 'invoice-2', [{'answerContent': {}}, {'answerContent': {}}], status=409)
            for name in ('invoice-1', 'invoice-2'):
                a2i.delete_human_loop(HumanLoopName=name)
            refused('ResourceNotFoundException', lambda: a2i.describe_human_loop(HumanLoopName='invoice-1'))
            assert a2i.list_human_loops(FlowDefinitionArn=flow)['HumanLoopSummaries'] == []
            # The output stays in S3 after the loop is deleted.
            assert s3.get_object(Bucket=bucket, Key=key)['Body'].read()
        finally:
            team.stop()
    print('Augmented AI human loops through boto3, the operator completion, S3 output, restart and cleanup passed.')


if __name__ == '__main__':
    main()
