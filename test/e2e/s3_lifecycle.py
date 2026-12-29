"""S3 lifecycle rules through the AWS SDK and CloudFormation, on owned local state.

SIMULATOR_BINARY=dist/tenkacloud-simulator python test/e2e/s3_lifecycle.py"""
import json
import sqlite3
import tempfile
import time

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError
from sqs import Team

TEMPLATE = json.dumps({
    'Metadata': {'purpose': {'text': 'nothing reads this'}},
    'Resources': {'Logs': {'Type': 'AWS::S3::Bucket', 'Properties': {
        'BucketEncryption': {'ServerSideEncryptionConfiguration': [
            {'ServerSideEncryptionByDefault': {'SSEAlgorithm': 'AES256'}}]},
        'LifecycleConfiguration': {'Rules': [
            {'Id': 'expire', 'Status': 'Enabled', 'ExpirationInDays': 7}]}}}},
    'Outputs': {'Bucket': {'Value': {'Ref': 'Logs'}}}})


def client(team, service):
    c = boto3.client(service, endpoint_url=team.endpoint, region_name='us-east-1',
                     aws_access_key_id='TCSIMLIFECYCLE', aws_secret_access_key='dummy-local-only',
                     config=Config(proxies={}, retries={'max_attempts': 0}, s3={'addressing_style': 'path'}))
    c.meta.events.register(f'before-send.{service}',
                           lambda request, **_: request.headers.update({'X-Simulator-Token': team.token}) or None)
    team.clients.append(c)
    return c


def keys(s3, bucket):
    return [item['Key'] for item in s3.list_objects_v2(Bucket=bucket).get('Contents', [])]


def run():
    with tempfile.TemporaryDirectory(prefix='s3-lifecycle-') as folder:
        team = Team(folder)
        try:
            team.start()
            s3, cloudformation = client(team, 's3'), client(team, 'cloudformation')
            s3.create_bucket(Bucket='by-sdk')
            rules = [{'ID': 'tmp', 'Status': 'Enabled', 'Filter': {'Prefix': 'tmp/'}, 'Expiration': {'Days': 1}}]
            s3.put_bucket_lifecycle_configuration(Bucket='by-sdk', LifecycleConfiguration={'Rules': rules})
            assert s3.get_bucket_lifecycle_configuration(Bucket='by-sdk')['Rules'] == rules
            cloudformation.create_stack(StackName='logs', TemplateBody=TEMPLATE)
            by_stack = cloudformation.describe_stacks(StackName='logs')['Stacks'][0]['Outputs'][0]['OutputValue']
            saved = s3.get_bucket_lifecycle_configuration(Bucket=by_stack)['Rules']
            assert saved == [{'ID': 'expire', 'Status': 'Enabled', 'Filter': {'Prefix': ''}, 'Expiration': {'Days': 7}}], saved
            for bucket in ('by-sdk', by_stack):
                for key in ('tmp/a', 'b'):
                    s3.put_object(Bucket=bucket, Key=key, Body=b'text')
            team.stop()

            # Three days pass while the simulator is stopped.
            written = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(time.time() - 3 * 86400))
            with sqlite3.connect(team.database) as state:
                for table in ('objects', 'aws_s3_versions'):
                    state.execute(f'UPDATE {table} SET modified=?', (written,))
            state.close()

            team.start()
            s3, cloudformation = client(team, 's3'), client(team, 'cloudformation')
            deadline = time.monotonic() + 10
            while keys(s3, 'by-sdk') != ['b'] and time.monotonic() < deadline:
                time.sleep(0.1)
            assert keys(s3, 'by-sdk') == ['b'] and keys(s3, by_stack) == ['b', 'tmp/a']
            s3.delete_bucket_lifecycle(Bucket='by-sdk')
            try:
                s3.get_bucket_lifecycle_configuration(Bucket='by-sdk')
                raise AssertionError('deleted rules were returned')
            except ClientError as err:
                assert err.response['Error']['Code'] == 'NoSuchLifecycleConfiguration', err
            for key in ('b', 'tmp/a'):
                s3.delete_object(Bucket=by_stack, Key=key)
            cloudformation.delete_stack(StackName='logs')
            assert [b['Name'] for b in s3.list_buckets()['Buckets']] == ['by-sdk']
        finally:
            team.stop()
    print('S3 lifecycle rules: SDK, CloudFormation, expiry at start and cleanup passed')


if __name__ == '__main__':
    run()
