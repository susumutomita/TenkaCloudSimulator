"""Work of a function that takes long or many objects, through the real binary
and boto3: a custom resource that empties its bucket, and a run of 40 seconds."""
from concurrent.futures import ThreadPoolExecutor
import json
import tempfile
import time

from aws_catalog import Config, Team

TEMPLATE = '''
Resources:
  Data: {Type: AWS::S3::Bucket, Properties: {BucketName: emptied}}
  Role:
    Type: AWS::IAM::Role
    Properties:
      AssumeRolePolicyDocument: {Version: '2012-10-17', Statement: [{Effect: Allow, Principal: {Service: lambda.amazonaws.com}, Action: 'sts:AssumeRole'}]}
      Policies:
        - PolicyName: empty
          PolicyDocument: {Version: '2012-10-17', Statement: [{Effect: Allow, Action: ['s3:ListBucket', 's3:DeleteObject'], Resource: ['arn:aws:s3:::emptied', 'arn:aws:s3:::emptied/*']}]}
  Function:
    Type: AWS::Lambda::Function
    Properties:
      FunctionName: empty
      Runtime: python3.12
      Handler: index.handler
      Timeout: 60
      Role: !GetAtt Role.Arn
      Code:
        ZipFile: |
          import json, time, urllib.request
          import boto3
          from botocore.exceptions import ClientError
          s3 = boto3.client('s3')
          def refusal(call, **parameters):
              try:
                  call(**parameters)
              except ClientError as error:
                  return error.response['Error']['Code']
          def handler(event, context):
              if 'RequestType' not in event:
                  time.sleep(event['sleep'])
                  page = s3.list_objects_v2(Bucket='emptied', Prefix='part/', Delimiter='/', MaxKeys=2)
                  return [[p['Prefix'] for p in page['CommonPrefixes']], [o['Key'] for o in page['Contents']], page['IsTruncated'],
                          page['Contents'][0]['LastModified'].tzname(), refusal(s3.list_objects_v2, Bucket='other-bucket'),
                          s3.delete_objects(Bucket='other-bucket', Delete={'Objects': [{'Key': 'kept'}]})['Errors'][0]['Code']]
              status, reason, token = 'SUCCESS', 'OK', {}
              try:
                  while event['RequestType'] == 'Delete':
                      page = s3.list_objects_v2(Bucket=event['ResourceProperties']['Bucket'], **token)
                      if 'Contents' in page:
                          s3.delete_objects(Bucket=event['ResourceProperties']['Bucket'], Delete={'Objects': [{'Key': o['Key']} for o in page['Contents']]})
                      if not page['IsTruncated']:
                          break
                      token = {'ContinuationToken': page['NextContinuationToken']}
              except Exception as error:
                  status, reason = 'FAILED', str(error)
              body = json.dumps({'Status': status, 'Reason': reason, 'PhysicalResourceId': 'empty', 'StackId': event['StackId'],
                                 'RequestId': event['RequestId'], 'LogicalResourceId': event['LogicalResourceId']}).encode()
              request = urllib.request.Request(event['ResponseURL'], data=body, method='PUT', headers={'Content-Type': '', 'Content-Length': str(len(body))})
              urllib.request.urlopen(request, timeout=10)
  Empty: {Type: Custom::Empty, Properties: {ServiceToken: !GetAtt Function.Arn, Bucket: !Ref Data}}
'''


def settled(cfn, stack):
    """The status and reason of the stack at rest, or None once it is gone."""
    for _ in range(400):
        found = [s for s in cfn.describe_stacks()['Stacks'] if s['StackId'] == stack]
        if not found:
            return None
        if not found[0]['StackStatus'].endswith('_IN_PROGRESS'):
            return found[0]['StackStatus'], found[0].get('StackStatusReason', '')
        time.sleep(0.25)
    raise AssertionError('the stack did not settle')


def run(objects=1500):
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            cfn, s3 = team.client('cloudformation'), team.client('s3')
            functions = team.client('lambda', config=Config(read_timeout=90))
            stack = cfn.create_stack(StackName='empty', TemplateBody=TEMPLATE, Capabilities=['CAPABILITY_IAM'])['StackId']
            assert settled(cfn, stack) == ('CREATE_COMPLETE', '')
            s3.create_bucket(Bucket='other-bucket')
            s3.put_object(Bucket='other-bucket', Key='kept', Body=b'x')
            with ThreadPoolExecutor(8) as pool:
                started = time.monotonic()
                long = pool.submit(lambda: functions.invoke(FunctionName='empty', Payload=json.dumps({'sleep': 40})))
                keys = ['part/a/b', 'part/<c>&é', 'part/d'] + [f'data/{i:04}/'.ljust(100, 'x') for i in range(objects)]
                list(pool.map(lambda key: s3.put_object(Bucket='emptied', Key=key, Body=b'participant'), keys))
                answer = long.result()
                took = time.monotonic() - started
            result = json.loads(answer['Payload'].read())
            assert 'FunctionError' not in answer and result == [['part/a/'], ['part/<c>&é'], True, 'UTC', 'AccessDenied', 'AccessDenied'], result
            assert took > 40, took
            cfn.delete_stack(StackName='empty')
            assert settled(cfn, stack) is None
            assert [b['Name'] for b in s3.list_buckets()['Buckets']] == ['other-bucket']
            assert s3.get_object(Bucket='other-bucket', Key='kept')['Body'].read() == b'x'
        finally:
            if team.process:
                team.stop()
    print(json.dumps({'longRunSeconds': 40, 'emptiedObjects': objects + 3, 'otherBucketKept': True}))


if __name__ == '__main__':
    run()
