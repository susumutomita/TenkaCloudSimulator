"""Signed local Firehose, IAM and S3 clients exercise deferred and immediate delivery."""
from contextlib import ExitStack
import json
from pathlib import Path
import tempfile
import time

from botocore.config import Config
from aws_catalog import Team

FLAGS = ('--firehose-s3-delivery',)
BUCKET = 'firehose-exercise-output'
ROLE = 'firehose-exercise-role'
STREAM = 'firehose-exercise-stream'


def make_inputs(team, stack):
    s3 = team.client('s3', config=Config(response_checksum_validation='when_required', request_checksum_calculation='when_required'))
    iam, firehose = team.client('iam'), team.client('firehose')
    for client in (s3, iam, firehose):
        stack.callback(client.close)
    s3.create_bucket(Bucket=BUCKET)
    trust = {'Version':'2012-10-17','Statement':[{'Effect':'Allow','Action':'sts:AssumeRole','Principal':{'Service':'firehose.amazonaws.com'}}]}
    role = iam.create_role(RoleName=ROLE, AssumeRolePolicyDocument=json.dumps(trust))['Role']
    policy = {'Version':'2012-10-17','Statement':[
        {'Effect':'Allow','Action':'s3:GetBucketLocation','Resource':'arn:aws:s3:::'+BUCKET},
        {'Effect':'Allow','Action':'s3:PutObject','Resource':'arn:aws:s3:::'+BUCKET+'/records/*'}]}
    iam.put_role_policy(RoleName=ROLE,PolicyName='deliver',PolicyDocument=json.dumps(policy))
    return s3, iam, firehose, role['Arn']


def new_stream(firehose, role, seconds, stream=STREAM):
    result = firehose.create_delivery_stream(DeliveryStreamName=stream, DeliveryStreamType='DirectPut',
          ExtendedS3DestinationConfiguration={'RoleARN':role,'BucketARN':'arn:aws:s3:::'+BUCKET,'Prefix':'records/',
                                              'BufferingHints':{'SizeInMBs':1,'IntervalInSeconds':seconds}})
    desc = firehose.describe_delivery_stream(DeliveryStreamName=stream)['DeliveryStreamDescription']
    assert desc['DeliveryStreamARN']==result['DeliveryStreamARN'] and desc['DeliveryStreamStatus']=='ACTIVE'
    return result['DeliveryStreamARN']


def objects(s3):
    return {item['Key']:s3.get_object(Bucket=BUCKET,Key=item['Key'])['Body'].read()
            for item in s3.list_objects_v2(Bucket=BUCKET).get('Contents',[])}


def wait_for_output(s3, expected):
    deadline=time.monotonic()+10
    while time.monotonic()<deadline:
        current=objects(s3)
        if expected in current.values():
            return current
        time.sleep(.1)
    raise AssertionError('native S3 did not expose the expected bytes')


def cleanup(s3,iam,firehose,streams):
    for stream in streams:
        firehose.delete_delivery_stream(DeliveryStreamName=stream)
    assert not firehose.list_delivery_streams()['DeliveryStreamNames']
    for key in objects(s3):
        s3.delete_object(Bucket=BUCKET,Key=key)
    s3.delete_bucket(Bucket=BUCKET)
    iam.delete_role_policy(RoleName=ROLE,PolicyName='deliver')
    iam.delete_role(RoleName=ROLE)


def native_case():
    with tempfile.TemporaryDirectory(prefix='firehose-records-') as directory:
        team=Team(Path(directory))
        team.start(FLAGS)
        try:
            with ExitStack() as stack:
                s3,iam,firehose,role=make_inputs(team,stack)
                new_stream(firehose,role,2)
                a=firehose.put_record(DeliveryStreamName=STREAM,Record={'Data':b'\x00A\xff'})['RecordId']
                b=firehose.put_record_batch(DeliveryStreamName=STREAM,Records=[{'Data':b'line\n'},{'Data':'日本'.encode()}])
                assert b['FailedPutCount']==0 and len({a,*[r['RecordId'] for r in b['RequestResponses']]})==3
                team.stop()
                team.start(FLAGS)
                result=wait_for_output(s3,b'\x00A\xffline\n'+'日本'.encode())
                assert len(result)==1
                new_stream(firehose,role,0,STREAM+'-immediate')
                first=firehose.list_delivery_streams(DeliveryStreamType='DirectPut',Limit=1)
                assert first['DeliveryStreamNames']==[STREAM] and first['HasMoreDeliveryStreams']
                last=firehose.list_delivery_streams(ExclusiveStartDeliveryStreamName=STREAM,Limit=10000)
                assert last['DeliveryStreamNames']==[STREAM+'-immediate'] and not last['HasMoreDeliveryStreams']
                described=firehose.describe_delivery_stream(DeliveryStreamName=STREAM,Limit=1)['DeliveryStreamDescription']
                destination,=described['Destinations']
                tail=firehose.describe_delivery_stream(DeliveryStreamName=STREAM,ExclusiveStartDestinationId=destination['DestinationId'])['DeliveryStreamDescription']
                assert tail['Destinations']==[] and not tail['HasMoreDestinations']
                firehose.put_record(DeliveryStreamName=STREAM+'-immediate',Record={'Data':b'again'})
                before=objects(s3)
                assert len(before)==2 and b'again' in before.values()
                cleanup(s3,iam,firehose,[STREAM,STREAM+'-immediate'])
        finally:
            if team.process is not None:
                team.stop()
    return {'PutRecord','PutRecordBatch'}


if __name__=='__main__':
    native_case()
    print('Firehose signed SDK retained ordered native S3 bytes through restart and cleanup.')
