"""Release an S3 object through a three-stage pipeline of the real binary, with a restart and a second team.

Run by hand: it is not part of test/e2e/check.py or CI.
"""
import json
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required',
            s3={'addressing_style': 'path'})
ROLE = 'arn:aws:iam::000000000000:role/release-pipeline'


def action(name, category, provider, **more):
    return {'name': name, 'actionTypeId': {'category': category, 'owner': 'AWS', 'provider': provider, 'version': '1'}, **more}


def declaration(key='live/app.zip'):
    return {'name': 'release', 'roleArn': ROLE, 'artifactStore': {'type': 'S3', 'location': 'release-artifacts'}, 'stages': [
        {'name': 'Source', 'actions': [action('Fetch', 'Source', 'S3', outputArtifacts=[{'name': 'app'}], configuration={
            'S3Bucket': 'release-source', 'S3ObjectKey': 'app.zip', 'PollForSourceChanges': 'false'})]},
        {'name': 'Gate', 'actions': [action('Review', 'Approval', 'Manual')]},
        {'name': 'Release', 'actions': [action('Publish', 'Deploy', 'S3', inputArtifacts=[{'name': 'app'}], configuration={
            'BucketName': 'release-site', 'Extract': 'false', 'ObjectKey': key})]}]}


def refused(code, call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return
    raise AssertionError(f'expected {code}')


def status(cp, execution):
    return cp.get_pipeline_execution(pipelineName='release', pipelineExecutionId=execution)['pipelineExecution']['status']


def token(cp):
    return cp.get_pipeline_state(name='release')['stageStates'][1]['actionStates'][0]['latestExecution']['token']


def answer(cp, value, result):
    cp.put_approval_result(pipelineName='release', stageName='Gate', actionName='Review', token=value,
                           result={'summary': 'reviewed by the script', 'status': result})


def main():
    with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
        team, other = Team(a), Team(b)
        team.start()
        other.start()
        try:
            cp, s3, iam = team.client('codepipeline'), team.client('s3', config=S3), team.client('iam')
            for bucket in ('release-source', 'release-artifacts', 'release-site'):
                s3.create_bucket(Bucket=bucket)
            s3.put_bucket_versioning(Bucket='release-source', VersioningConfiguration={'Status': 'Enabled'})
            first = s3.put_object(Bucket='release-source', Key='app.zip', Body=b'release one')['VersionId']
            iam.create_role(RoleName='release-pipeline', AssumeRolePolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'Service': 'codepipeline.amazonaws.com'}}]}))
            cp.create_pipeline(pipeline=declaration())
            # Without a role policy the source action fails and nothing is stored.
            denied = cp.start_pipeline_execution(name='release')['pipelineExecutionId']
            assert status(cp, denied) == 'Failed'
            failure = cp.get_pipeline_state(name='release')['stageStates'][0]['actionStates'][0]['latestExecution']['errorDetails']
            assert failure['code'] == 'PermissionError', failure
            assert 'Contents' not in s3.list_objects_v2(Bucket='release-artifacts')
            iam.put_role_policy(RoleName='release-pipeline', PolicyName='release', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['s3:GetBucketVersioning', 's3:GetObject', 's3:GetObjectVersion'],
                 'Resource': ['arn:aws:s3:::release-source', 'arn:aws:s3:::release-source/*']},
                {'Effect': 'Allow', 'Action': ['s3:PutObject', 's3:GetObject'], 'Resource': 'arn:aws:s3:::release-artifacts/*'},
                {'Effect': 'Allow', 'Action': 's3:PutObject', 'Resource': 'arn:aws:s3:::release-site/*'}]}))
            # The source runs at once; the approval holds the stage and the deploy.
            one = cp.start_pipeline_execution(name='release')['pipelineExecutionId']
            execution = cp.get_pipeline_execution(pipelineName='release', pipelineExecutionId=one)['pipelineExecution']
            assert execution['status'] == 'InProgress' and execution['artifactRevisions'][0]['revisionId'] == first, execution
            [artifact] = s3.list_objects_v2(Bucket='release-artifacts')['Contents']
            assert s3.get_object(Bucket='release-artifacts', Key=artifact['Key'])['Body'].read() == b'release one'
            assert 'Contents' not in s3.list_objects_v2(Bucket='release-site')
            # A newer source version waits in front of the gate; a third supersedes it.
            second = s3.put_object(Bucket='release-source', Key='app.zip', Body=b'release two')['VersionId']
            two = cp.start_pipeline_execution(name='release')['pipelineExecutionId']
            s3.put_object(Bucket='release-source', Key='app.zip', Body=b'release three')
            three = cp.start_pipeline_execution(name='release')['pipelineExecutionId']
            assert status(cp, two) == 'Superseded' and status(cp, three) == 'InProgress'
            gate = cp.get_pipeline_state(name='release')['stageStates'][1]
            assert gate['inboundExecution']['pipelineExecutionId'] == three and gate['latestExecution']['pipelineExecutionId'] == one, gate
            pending = token(cp)
            team.stop()
            team.start()
            cp, s3 = team.client('codepipeline'), team.client('s3', config=S3)
            assert status(cp, one) == 'InProgress' and token(cp) == pending
            answer(cp, pending, 'Approved')
            assert status(cp, one) == 'Succeeded'
            assert s3.get_object(Bucket='release-site', Key='live/app.zip')['Body'].read() == b'release one'
            refused('ApprovalAlreadyCompletedException', cp.put_approval_result, pipelineName='release', stageName='Gate', actionName='Review',
                    token=pending, result={'summary': 'again', 'status': 'Approved'})
            # The third execution now holds the gate. Updating the pipeline cancels
            # it once its approval completes; the new version deploys elsewhere.
            assert cp.update_pipeline(pipeline=declaration('next/app.zip'))['pipeline']['version'] == 2
            assert cp.get_pipeline(name='release', version=1)['pipeline']['stages'][2]['actions'][0]['configuration']['ObjectKey'] == 'live/app.zip'
            answer(cp, token(cp), 'Approved')
            assert status(cp, three) == 'Cancelled'
            four = cp.start_pipeline_execution(name='release')['pipelineExecutionId']
            answer(cp, token(cp), 'Approved')
            assert status(cp, four) == 'Succeeded'
            assert s3.get_object(Bucket='release-site', Key='next/app.zip')['Body'].read() == b'release three'
            assert s3.get_object(Bucket='release-site', Key='live/app.zip')['Body'].read() == b'release one'
            # Stop and wait, then abandon; a rejected approval fails.
            five = cp.start_pipeline_execution(name='release')['pipelineExecutionId']
            cp.stop_pipeline_execution(pipelineName='release', pipelineExecutionId=five, reason='hold')
            assert status(cp, five) == 'Stopping'
            refused('DuplicatedStopRequestException', cp.stop_pipeline_execution, pipelineName='release', pipelineExecutionId=five)
            cp.stop_pipeline_execution(pipelineName='release', pipelineExecutionId=five, abandon=True)
            assert status(cp, five) == 'Stopped'
            six = cp.start_pipeline_execution(name='release')['pipelineExecutionId']
            answer(cp, token(cp), 'Rejected')
            assert status(cp, six) == 'Failed'
            history = [page for page in cp.get_paginator('list_pipeline_executions').paginate(pipelineName='release', PaginationConfig={'PageSize': 2})]
            summaries = [s for page in history for s in page['pipelineExecutionSummaries']]
            assert len(history) == 4 and [s['status'] for s in summaries] == ['Failed', 'Stopped', 'Succeeded', 'Cancelled', 'Superseded', 'Succeeded', 'Failed'], summaries
            assert summaries[5]['sourceRevisions'][0]['revisionId'] == first and summaries[4]['sourceRevisions'][0]['revisionId'] == second
            actions = [d for page in cp.get_paginator('list_action_executions').paginate(pipelineName='release', PaginationConfig={'PageSize': 5})
                       for d in page['actionExecutionDetails']]
            assert len(actions) == 14 and actions[-1]['status'] == 'Failed' and actions[0]['actionName'] == 'Review', len(actions)
            # What the engine does not run is refused, not recorded.
            refused('ValidationException', cp.start_pipeline_execution, name='release', variables=[{'name': 'v', 'value': '1'}])
            refused('UnknownOperationException', cp.retry_stage_execution, pipelineName='release', stageName='Gate', pipelineExecutionId=six,
                    retryMode='FAILED_ACTIONS')
            # Another team and another Region see nothing of it.
            assert other.client('codepipeline').list_pipelines()['pipelines'] == []
            assert team.client('codepipeline', region='ap-northeast-1').list_pipelines()['pipelines'] == []
            refused('PipelineNotFoundException', other.client('codepipeline').get_pipeline_state, name='release')
            cp.delete_pipeline(name='release')
            assert cp.list_pipelines()['pipelines'] == []
            refused('PipelineNotFoundException', cp.list_pipeline_executions, pipelineName='release')
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('S3 source, stored artifact, approval, S3 deploy, superseding, restart, update and cancel, stop, reject, pagination, isolation and cleanup passed.')


if __name__ == '__main__':
    main()
