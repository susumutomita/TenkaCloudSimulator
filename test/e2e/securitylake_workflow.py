"""Drive Amazon Security Lake configuration through the built binary and boto3.

Data lakes in two Regions, AWS and custom log sources, subscribers, tags,
pagination, participant IAM policies (allow, implicit deny, explicit deny),
iam:PassRole, a restart and a second team's isolation. No security record is
collected or queried: the simulator serves the configuration API only.
Run by hand: python3 -B test/e2e/securitylake_workflow.py (needs
dist/tenkacloud-simulator and the pinned boto3).
"""
import tempfile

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
            assert all(l['createStatus'] == 'COMPLETED' and 's3BucketArn' not in l for l in lakes)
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
            print('Security Lake workflow passed')
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


if __name__ == '__main__':
    main()
