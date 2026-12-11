"""Drive an EMR cluster with S3DistCp steps through the built binary and boto3.

Run by hand (no CI step runs it): SIMULATOR_BINARY=dist/tenkacloud-simulator
python3 -B test/e2e/emr_cluster_steps.py. Two teams own separate processes and
databases. The script copies real S3 objects with the instance profile role,
cancels a step, terminates a cluster, restarts the process and checks that a
second team and a second Region see nothing.
"""
import json
import tempfile
import time

from botocore.config import Config
from aws_catalog import Team, refused

S3_CONFIG = Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required', response_checksum_validation='when_required')

EC2_TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'Service': 'ec2.amazonaws.com'}}]})
EMR_TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'Service': 'elasticmapreduce.amazonaws.com'}}]})
COPY_POLICY = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['s3:ListBucket', 's3:GetObject', 's3:PutObject'],
                                                                   'Resource': ['arn:aws:s3:::emr-e2e', 'arn:aws:s3:::emr-e2e/*']}]})


def step(name, src, dst):
    return {'Name': name, 'ActionOnFailure': 'CONTINUE', 'HadoopJarStep': {
        'Jar': 'command-runner.jar', 'Args': ['s3-dist-cp', '--src=s3://' + src, '--dest=s3://' + dst]}}


def wait_state(emr, cluster, step_id, wanted, seconds=40):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        state = emr.describe_step(ClusterId=cluster, StepId=step_id)['Step']['Status']['State']
        if state in wanted:
            return state
        time.sleep(0.5)
    raise AssertionError('step stayed ' + state)


def main():
    with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
        team, other = Team(a), Team(b)
        team.start()
        other.start()
        try:
            iam, s3, emr = team.client('iam'), team.client('s3', config=S3_CONFIG), team.client('emr')
            iam.create_role(RoleName='emr-service', AssumeRolePolicyDocument=EMR_TRUST)
            iam.create_role(RoleName='emr-ec2', AssumeRolePolicyDocument=EC2_TRUST)
            iam.put_role_policy(RoleName='emr-ec2', PolicyName='copy', PolicyDocument=COPY_POLICY)
            iam.create_instance_profile(InstanceProfileName='emr-ec2')
            iam.add_role_to_instance_profile(InstanceProfileName='emr-ec2', RoleName='emr-ec2')
            s3.create_bucket(Bucket='emr-e2e')
            payload = bytes(range(256))
            s3.put_object(Bucket='emr-e2e', Key='in/data.bin', Body=payload, ContentType='application/x-emr-test')
            s3.put_object(Bucket='emr-e2e', Key='in/nested/doc.json', Body=b'{"a":1}', ContentType='text/x-emr-doc')
            # The empty object goes last: botocore keeps the previous status line when the next request also sends Expect: 100-continue and misreads the 100 Continue then 200 OK (Content-Length 0) reply that follows an empty-body PUT, so the request after it hangs.
            s3.put_object(Bucket='emr-e2e', Key='in/nested/empty.txt', Body=b'', ContentType='text/plain')

            run = dict(Name='e2e', ReleaseLabel='emr-6.15.0', ServiceRole='emr-service', JobFlowRole='emr-ec2',
                       Instances={'KeepJobFlowAliveWhenNoSteps': True, 'InstanceGroups': [
                           {'InstanceRole': 'MASTER', 'InstanceType': 'm5.xlarge', 'InstanceCount': 1}]})
            refused('ValidationException', lambda: emr.run_job_flow(**{**run, 'ReleaseLabel': 'emr-7.0.0'}), 400)
            refused('ValidationException', lambda: emr.run_job_flow(**{**run, 'Steps': [step('x', 'emr-e2e/in/', 'emr-e2e/in/sub/')]}), 400)
            assert not emr.list_clusters()['Clusters'], 'a refused request stored a cluster'
            created = emr.run_job_flow(**run, Steps=[step('copy', 'emr-e2e/in/', 'emr-e2e/out/')], Tags=[{'Key': 'team', 'Value': 'a'}])
            cluster = created['JobFlowId']
            assert created['ClusterArn'].endswith(':cluster/' + cluster)
            [first] = emr.list_steps(ClusterId=cluster)['Steps']
            assert emr.describe_cluster(ClusterId=cluster)['Cluster']['Status']['State'] in ('STARTING', 'RUNNING')
            assert wait_state(emr, cluster, first['Id'], ('COMPLETED', 'FAILED')) == 'COMPLETED'
            assert emr.describe_cluster(ClusterId=cluster)['Cluster']['Status']['State'] == 'WAITING'
            copied = s3.get_object(Bucket='emr-e2e', Key='out/data.bin')
            assert copied['Body'].read() == payload and copied['ContentType'] == 'application/x-emr-test'
            assert s3.get_object(Bucket='emr-e2e', Key='out/nested/empty.txt')['Body'].read() == b''
            assert s3.get_object(Bucket='emr-e2e', Key='out/nested/doc.json')['Body'].read() == b'{"a":1}'

            # A step added later is cancelled before it starts: nothing is copied.
            [late] = emr.add_job_flow_steps(JobFlowId=cluster, Steps=[step('late', 'emr-e2e/in/', 'emr-e2e/late/')])['StepIds']
            info = emr.cancel_steps(ClusterId=cluster, StepIds=[late, 's-ABCDEFGHIJKLM'])['CancelStepsInfoList']
            assert [i['Status'] for i in info] == ['SUBMITTED', 'FAILED'], info
            assert wait_state(emr, cluster, late, ('CANCELLED',)) == 'CANCELLED'
            assert 'Contents' not in s3.list_objects_v2(Bucket='emr-e2e', Prefix='late/')

            # A step the role may not perform fails and writes nothing.
            [denied] = emr.add_job_flow_steps(JobFlowId=cluster, Steps=[step('denied', 'emr-e2e/in/', 'other-bucket/out/')])['StepIds']
            assert wait_state(emr, cluster, denied, ('FAILED',)) == 'FAILED'
            failure = emr.describe_step(ClusterId=cluster, StepId=denied)['Step']['Status']['FailureDetails']
            assert failure['Reason'] == 'NoSuchBucket', failure

            # Restart: the cluster, the steps and the copied bytes survive.
            team.stop()
            team.start()
            emr = team.client('emr')
            s3 = team.client('s3', config=S3_CONFIG)
            assert emr.describe_step(ClusterId=cluster, StepId=first['Id'])['Step']['Status']['State'] == 'COMPLETED'
            assert emr.describe_cluster(ClusterId=cluster)['Cluster']['Tags'] == [{'Key': 'team', 'Value': 'a'}]
            assert s3.get_object(Bucket='emr-e2e', Key='out/data.bin')['Body'].read() == payload

            # Region and team isolation.
            refused('InvalidRequestException', lambda: team.client('emr', region='ap-northeast-1').describe_cluster(ClusterId=cluster), 400)
            assert not other.client('emr').list_clusters()['Clusters']
            refused('InvalidRequestException', lambda: other.client('emr').describe_cluster(ClusterId=cluster), 400)

            emr.terminate_job_flows(JobFlowIds=[cluster])
            emr.terminate_job_flows(JobFlowIds=[cluster])
            deadline = time.monotonic() + 10
            while emr.describe_cluster(ClusterId=cluster)['Cluster']['Status']['State'] != 'TERMINATED':
                assert time.monotonic() < deadline
                time.sleep(0.3)
            refused('ValidationException', lambda: emr.add_job_flow_steps(JobFlowId=cluster, Steps=[step('x', 'emr-e2e/in/', 'emr-e2e/z/')]), 400)
            refused('UnknownOperationException', lambda: emr.list_instance_groups(ClusterId=cluster), 501)

            for key in ('in/data.bin', 'in/nested/empty.txt', 'in/nested/doc.json', 'out/data.bin', 'out/nested/empty.txt', 'out/nested/doc.json'):
                s3.delete_object(Bucket='emr-e2e', Key=key)
            s3.delete_bucket(Bucket='emr-e2e')
        finally:
            team.stop()
            other.stop()
    print('EMR cluster, S3DistCp copy by the instance profile role, cancel, failure, restart, Region and team isolation, terminate passed.')


if __name__ == '__main__':
    main()
