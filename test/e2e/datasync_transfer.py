"""Copy a bounded S3 fixture with AWS DataSync through the real binary, with failure, cancel and a restart.

Run by hand: it is not part of test/e2e/check.py or CI.
"""
import json
import tempfile
import time

from botocore.config import Config
from aws_catalog import Team, refused
from scalar_reference import Reference

S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required',
            s3={'addressing_style': 'path'})
ROLE = 'arn:aws:iam::000000000000:role/datasync-e2e'
TRUST = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:AssumeRole',
                                                  'Principal': {'Service': 'datasync.amazonaws.com'}}]}
SOURCE = {f'photos/{year}/img-{i}.jpg': f'{year}-{i}-'.encode() * (i + 1) for year in (2024, 2025) for i in range(4)}
SOURCE['photos/tmp/scratch.tmp'] = b'never copied'


def policy(put_allowed):
    actions = ['s3:ListBucket', 's3:GetObject'] + (['s3:PutObject'] if put_allowed else [])
    return json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': actions, 'Resource': [
        'arn:aws:s3:::ds-e2e-src', 'arn:aws:s3:::ds-e2e-src/*', 'arn:aws:s3:::ds-e2e-dst', 'arn:aws:s3:::ds-e2e-dst/*']}]})


def wait(datasync, arn, timeout=30):
    expires = time.monotonic() + timeout
    while True:
        got = datasync.describe_task_execution(TaskExecutionArn=arn)
        if got['Status'] in ('SUCCESS', 'ERROR'):
            return got
        assert got['Status'] in ('LAUNCHING', 'QUEUED'), got['Status']
        assert time.monotonic() < expires, f'{arn} did not finish'
        time.sleep(0.5)


def destination(s3):
    keys = [o['Key'] for o in s3.list_objects_v2(Bucket='ds-e2e-dst').get('Contents', [])]
    return {k: s3.get_object(Bucket='ds-e2e-dst', Key=k)['Body'].read() for k in keys}


def main():
    with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
        team, other = Team(a), Team(b)
        team.start()
        other.start()
        try:
            iam, s3, datasync = team.client('iam'), team.client('s3', config=S3), team.client('datasync')
            iam.create_role(RoleName='datasync-e2e', AssumeRolePolicyDocument=json.dumps(TRUST))
            iam.put_role_policy(RoleName='datasync-e2e', PolicyName='buckets', PolicyDocument=policy(False))
            for bucket in ('ds-e2e-src', 'ds-e2e-dst'):
                s3.create_bucket(Bucket=bucket)
            for key, body in SOURCE.items():
                s3.put_object(Bucket='ds-e2e-src', Key=key, Body=body)
            s3.put_object(Bucket='ds-e2e-dst', Key='backup/keep.txt', Body=b'unrelated')
            src = datasync.create_location_s3(S3BucketArn='arn:aws:s3:::ds-e2e-src', Subdirectory='/photos', S3Config={'BucketAccessRoleArn': ROLE})['LocationArn']
            dst = datasync.create_location_s3(S3BucketArn='arn:aws:s3:::ds-e2e-dst', Subdirectory='backup', S3Config={'BucketAccessRoleArn': ROLE})['LocationArn']
            task = datasync.create_task(SourceLocationArn=src, DestinationLocationArn=dst, Name='photos',
                                        Excludes=[{'FilterType': 'SIMPLE_PATTERN', 'Value': '/tmp'}])['TaskArn']
            before = destination(s3)

            # Without s3:PutObject the run fails and writes nothing.
            failed = wait(datasync, datasync.start_task_execution(TaskArn=task)['TaskExecutionArn'])
            assert failed['Status'] == 'ERROR' and failed['Result']['ErrorCode'] == 'SimulatorAccessDenied', failed
            assert failed['Result']['TransferStatus'] == 'ERROR' and failed['BytesWritten'] == 0, failed
            assert destination(s3) == before

            # Cancelling a launching execution leaves the destination untouched too.
            iam.put_role_policy(RoleName='datasync-e2e', PolicyName='buckets', PolicyDocument=policy(True))
            cancelled = datasync.start_task_execution(TaskArn=task)['TaskExecutionArn']
            queued = datasync.start_task_execution(TaskArn=task)['TaskExecutionArn']
            assert datasync.describe_task_execution(TaskExecutionArn=queued)['Status'] == 'QUEUED'
            datasync.cancel_task_execution(TaskExecutionArn=cancelled)
            got = datasync.describe_task_execution(TaskExecutionArn=cancelled)
            assert got['Status'] == 'ERROR' and got['Result']['ErrorCode'] == 'SimulatorCancelled', got
            refused('InvalidRequestException', lambda: datasync.cancel_task_execution(TaskExecutionArn=cancelled), 400)

            # The queued execution launches when the first is cancelled and copies every non-excluded object.
            done = wait(datasync, queued)
            copied = {k: v for k, v in SOURCE.items() if '/tmp/' not in k}
            assert done['Status'] == 'SUCCESS' and done['FilesTransferred'] == len(copied), done
            assert done['FilesVerified'] == len(copied) and done['BytesWritten'] == sum(map(len, copied.values())), done
            want = {'backup/' + k.removeprefix('photos/'): v for k, v in copied.items()}
            assert destination(s3) == {**before, **want}
            with Reference(team) as reference:
                seen = reference.target('datasync', 'DescribeTaskExecution', {'TaskExecutionArn': queued})
                assert (seen['Status'], seen['FilesTransferred'], seen['BytesWritten']) == ('SUCCESS', len(copied), done['BytesWritten']), seen

            # A changed source object is the only one copied by the next run.
            s3.put_object(Bucket='ds-e2e-src', Key='photos/2025/img-0.jpg', Body=b'edited')
            again = wait(datasync, datasync.start_task_execution(TaskArn=task)['TaskExecutionArn'])
            assert again['Status'] == 'SUCCESS' and again['FilesTransferred'] == 1, again
            listed = datasync.list_task_executions(TaskArn=task, MaxResults=2)
            rest = datasync.list_task_executions(TaskArn=task, MaxResults=2, NextToken=listed['NextToken'])
            assert [e['Status'] for e in listed['TaskExecutions'] + rest['TaskExecutions']] == ['ERROR', 'ERROR', 'SUCCESS', 'SUCCESS']

            team.stop()
            team.start()
            s3, datasync = team.client('s3', config=S3), team.client('datasync')
            assert datasync.describe_task(TaskArn=task)['Status'] == 'AVAILABLE'
            assert datasync.describe_task_execution(TaskExecutionArn=queued)['FilesTransferred'] == len(copied)
            assert destination(s3)['backup/2025/img-0.jpg'] == b'edited'
            # Another team and another Region see nothing of this state.
            assert other.client('datasync').list_tasks()['Tasks'] == []
            assert team.client('datasync', region='ap-northeast-1').list_locations()['Locations'] == []
            refused('InvalidRequestException', lambda: other.client('datasync').describe_task(TaskArn=task), 400)

            datasync.delete_task(TaskArn=task)
            for location in (src, dst):
                datasync.delete_location(LocationArn=location)
            assert datasync.list_locations()['Locations'] == [] and datasync.list_tasks()['Tasks'] == []
        finally:
            for t in (team, other):
                if t.process:
                    t.stop()
    print('A denied run, a cancelled run, a queued copy of eight objects, an incremental run, restart, isolation and cleanup passed.')


if __name__ == '__main__':
    main()
