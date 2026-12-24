"""Drive Amazon Security Lake through the built binary and boto3.

Data lakes in two Regions, AWS and custom log sources, subscribers, tags,
pagination, participant IAM policies (allow, implicit deny, explicit deny),
iam:PassRole, a restart and a second team's isolation. The second team then
collects its CloudTrail events, and a subscriber reads them with AssumeRole and
its external ID, but not the records of a source it does not subscribe to.
Run by hand: python3 -B test/e2e/securitylake_workflow.py (needs
dist/tenkacloud-simulator and the pinned boto3).
"""
import json
import tempfile
import time

from botocore.config import Config

from aws_catalog import Team, refused

META = 'arn:aws:iam::000000000000:role/lake-meta'
CRAWLER = 'arn:aws:iam::000000000000:role/lake-crawler'
EAST_LAKE = 'arn:aws:securitylake:us-east-1:000000000000:data-lake/default'


def participant(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statements})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def state(sl):
    subscribers = sl.list_subscribers()['subscribers']
    return (sl.list_data_lakes(regions=['us-east-1', 'ap-northeast-1'])['dataLakes'], subscribers,
            sl.list_log_sources(regions=['us-east-1', 'ap-northeast-1'])['sources'])


def signed(team, name, key='TCSIMOPERATOR', secret=None, token=None):
    """A client that only its SigV4 signature identifies."""
    return team.sdk.client(name, endpoint_url=team.endpoint, region_name='us-east-1', aws_access_key_id=key,
                           aws_secret_access_key=secret or team.token, aws_session_token=token,
                           config=Config(retries={'max_attempts': 0}, s3={'addressing_style': 'path'}))


def records(team):
    sl, s3 = team.client('securitylake'), team.client('s3', config=Config(s3={'addressing_style': 'path'}))
    bucket = sl.create_data_lake(configurations=[{'region': 'us-east-1'}], metaStoreManagerRoleArn=META)['dataLakes'][0]['s3BucketArn'].split(':')[-1]
    sl.create_aws_log_source(sources=[{'sourceName': 'CLOUD_TRAIL_MGMT', 'regions': ['us-east-1']}])
    for name in ('firewall', 'app:prod'):
        sl.create_custom_log_source(sourceName=name, configuration={
            'crawlerConfiguration': {'roleArn': CRAWLER}, 'providerIdentity': {'principal': '111122223333', 'externalId': 'ext-1'}})
        s3.put_object(Bucket=bucket, Key=f'ext/{name}/record.json', Body=b'{}')
    # The operator's SDK key belongs to account 999999999999, another account.
    sub = sl.create_subscriber(subscriberName='siem', accessTypes=['S3'], subscriberIdentity={'principal': '999999999999', 'externalId': 'ext-siem'},
                               sources=[{'awsLogSource': {'sourceName': 'CLOUD_TRAIL_MGMT'}}, {'customLogSource': {'sourceName': 'app:prod'}}])['subscriber']
    queue = sl.create_subscriber_notification(subscriberId=sub['subscriberId'], configuration={'sqsNotificationConfiguration': {}})['subscriberEndpoint'].split(':')[-1]
    role = sub['roleArn'].split('/')[-1]
    sqs = team.client('sqs', team.control('POST', '/_simulator/v1/access', {'Principal': role})['AccessToken'])
    url = sqs.get_queue_url(QueueName=queue)['QueueUrl']
    deadline, messages = time.monotonic() + 40, []
    while not messages:
        assert time.monotonic() < deadline, 'no notification of a new object'
        messages = sqs.receive_message(QueueUrl=url, WaitTimeSeconds=1).get('Messages', [])
    key = json.loads(messages[0]['Body'])['detail']['object']['key']
    sts = signed(team, 'sts')
    refused('AccessDenied', lambda: sts.assume_role(RoleArn=sub['roleArn'], RoleSessionName='siem', ExternalId='wrong'), 403)
    issued = sts.assume_role(RoleArn=sub['roleArn'], RoleSessionName='siem', ExternalId='ext-siem')['Credentials']
    reader = signed(team, 's3', issued['AccessKeyId'], issued['SecretAccessKey'], issued['SessionToken'])
    lines = [json.loads(line) for line in reader.get_object(Bucket=bucket, Key=key)['Body'].read().splitlines()]
    assert lines and all(line['class_uid'] == 6003 and line['metadata']['version'] == '1.1.0' for line in lines)
    assert reader.get_object(Bucket=bucket, Key='ext/app:prod/record.json')['Body'].read() == b'{}'
    refused('AccessDenied', lambda: reader.get_object(Bucket=bucket, Key='ext/firewall/record.json'), 403)
    sl.delete_subscriber(subscriberId=sub['subscriberId'])
    try:
        reader.get_object(Bucket=bucket, Key=key)
    except reader.exceptions.ClientError:
        return
    raise AssertionError('the credentials outlived the subscriber')


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-sl-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-sl-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            sl = a.client('securitylake')
            tokyo = a.client('securitylake', region='ap-northeast-1')
            lakes = sl.create_data_lake(configurations=[{'region': 'us-east-1'}, {'region': 'ap-northeast-1'}],
                                        metaStoreManagerRoleArn=META, tags=[{'key': 'team', 'value': 'blue'}])['dataLakes']
            assert [l['region'] for l in lakes] == ['us-east-1', 'ap-northeast-1']
            assert all(l['createStatus'] == 'COMPLETED' and l['s3BucketArn'].startswith(f"arn:aws:s3:::aws-security-data-lake-{l['region']}-") for l in lakes)
            # The aws: prefix is reserved and tag text has a documented character set.
            lake_arn = lakes[0]['dataLakeArn']
            for bad in ({'key': 'aws:x', 'value': 'v'}, {'key': 'k', 'value': 'aws:v'}, {'key': 'a*b', 'value': 'v'}):
                refused('BadRequestException', lambda: sl.tag_resource(resourceArn=lake_arn, tags=[bad]), 400)
                refused('BadRequestException', lambda: sl.create_subscriber(subscriberName='tagged', sources=[], tags=[bad],
                        subscriberIdentity={'principal': '444455556666', 'externalId': 'ext-t'}), 400)
            assert sl.list_tags_for_resource(resourceArn=lake_arn)['tags'] == [{'key': 'team', 'value': 'blue'}]
            failed = sl.create_aws_log_source(sources=[{'sourceName': 'ROUTE53', 'sourceVersion': '2.0',
                                                        'regions': ['us-east-1', 'ap-northeast-1'],
                                                        'accounts': ['000000000000', '999999999999']}])['failed']
            assert failed == ['999999999999']
            refused('ConflictException', lambda: sl.create_aws_log_source(sources=[{'sourceName': 'ROUTE53', 'sourceVersion': '1.0', 'regions': ['us-east-1']}]), 409)
            source = sl.create_custom_log_source(sourceName='firewall', eventClasses=['NETWORK_ACTIVITY'], configuration={
                'crawlerConfiguration': {'roleArn': CRAWLER}, 'providerIdentity': {'principal': '111122223333', 'externalId': 'ext-1'}})['source']
            assert source == {'sourceName': 'firewall'}
            refused('BadRequestException', lambda: sl.create_custom_log_source(sourceName='x' * 21, configuration={
                'crawlerConfiguration': {'roleArn': CRAWLER}, 'providerIdentity': {'principal': '111122223333', 'externalId': 'ext-1'}}), 400)
            ids = []
            for i in range(3):
                sub = sl.create_subscriber(subscriberName=f'reader-{i}', subscriberIdentity={'principal': '444455556666', 'externalId': f'ext-{i}'},
                                           sources=[{'awsLogSource': {'sourceName': 'ROUTE53'}}, {'customLogSource': {'sourceName': 'firewall'}}])['subscriber']
                assert sub['sources'][0] == {'awsLogSource': {'sourceName': 'ROUTE53', 'sourceVersion': '2.0'}}
                assert 'roleArn' not in sub and 'subscriberStatus' not in sub
                ids.append(sub['subscriberId'])
            first = sl.list_subscribers(maxResults=2)
            second = sl.list_subscribers(maxResults=2, nextToken=first['nextToken'])
            assert [s['subscriberId'] for s in first['subscribers'] + second['subscribers']] == ids and 'nextToken' not in second
            refused('ResourceNotFoundException', lambda: tokyo.get_subscriber(subscriberId=ids[0]), 404)
            refused('ResourceNotFoundException', lambda: tokyo.create_subscriber(subscriberName='t', subscriberIdentity={'principal': '444455556666', 'externalId': 'ext-t'},
                                                                               sources=[{'customLogSource': {'sourceName': 'firewall'}}]), 404)
            sl.update_subscriber(subscriberId=ids[0], subscriberDescription='SIEM', sources=[{'customLogSource': {'sourceName': 'firewall'}}])
            assert sl.get_subscriber(subscriberId=ids[0])['subscriber']['subscriberDescription'] == 'SIEM'
            sources = sl.get_data_lake_sources()['dataLakeSources']
            assert [(s['sourceName'], s['sourceStatuses'][0]['status']) for s in sources] == [('ROUTE53', 'NOT_COLLECTING'), ('firewall', 'NOT_COLLECTING')]

            # Participants: read-only, explicit deny on one subscriber, PassRole refused.
            reader = a.client('securitylake', participant(a, 'lake-reader', [
                {'Effect': 'Allow', 'Action': ['securitylake:Get*', 'securitylake:List*'], 'Resource': '*'}]))
            before = state(sl)
            assert len(reader.list_subscribers()['subscribers']) == 3
            refused('AccessDeniedException', lambda: reader.create_subscriber(subscriberName='x', subscriberIdentity={'principal': '444455556666', 'externalId': 'ext-x'}, sources=[]), 403)
            refused('AccessDeniedException', lambda: reader.delete_subscriber(subscriberId=ids[1]), 403)
            guarded = a.client('securitylake', participant(a, 'lake-guarded', [
                {'Effect': 'Allow', 'Action': 'securitylake:*', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'securitylake:DeleteSubscriber', 'Resource': f'arn:aws:securitylake:us-east-1:000000000000:subscriber/{ids[1]}'}]))
            refused('AccessDeniedException', lambda: guarded.delete_subscriber(subscriberId=ids[1]), 403)
            refused('AccessDeniedException', lambda: guarded.create_custom_log_source(sourceName='other', configuration={
                'crawlerConfiguration': {'roleArn': CRAWLER}, 'providerIdentity': {'principal': '111122223333', 'externalId': 'ext-1'}}), 403)
            assert state(sl) == before

            sl.tag_resource(resourceArn=EAST_LAKE, tags=[{'key': 'owner', 'value': 'sec'}])
            sl.untag_resource(resourceArn=EAST_LAKE, tagKeys=['team'])
            assert b.client('securitylake').list_data_lakes()['dataLakes'] == []

            a.stop()
            a.start()
            sl = a.client('securitylake')
            assert state(sl) == before
            assert sl.list_tags_for_resource(resourceArn=EAST_LAKE)['tags'] == [{'key': 'owner', 'value': 'sec'}]
            for sub in ids:
                sl.delete_subscriber(subscriberId=sub)
            sl.delete_custom_log_source(sourceName='firewall')
            sl.delete_aws_log_source(sources=[{'sourceName': 'ROUTE53', 'regions': ['us-east-1', 'ap-northeast-1']}])
            sl.delete_data_lake(regions=['us-east-1', 'ap-northeast-1'])
            assert state(sl) == ([], [], [])
            records(b)
            print('Security Lake workflow passed')
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


if __name__ == '__main__':
    main()
