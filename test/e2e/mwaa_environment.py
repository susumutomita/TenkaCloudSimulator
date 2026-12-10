"""Drive the Amazon MWAA environment workflow with the real SDK against the built binary.

Run by hand (no CI step runs it): make build, then
  <venv>/bin/python -B test/e2e/mwaa_environment.py
It covers create, read, paginated list, validated update, documented refusals,
a participant policy, a restart, a second team and cleanup.
"""
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/mwaa-execution'


def environment(**extra):
    return {'ExecutionRoleArn': ROLE, 'SourceBucketArn': 'arn:aws:s3:::dags', 'DagS3Path': 'dags',
            'NetworkConfiguration': {'SubnetIds': ['subnet-0a', 'subnet-0b'], 'SecurityGroupIds': ['sg-0a']}, **extra}


def mwaa(team, token=None, region='us-east-1'):
    # The official api. host prefix cannot address the loopback endpoint.
    return team.client('mwaa', token=token, region=region, config=Config(inject_host_prefix=False))


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-mwaa-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-mwaa-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            sdk = mwaa(a)
            arn = sdk.create_environment(Name='etl', EnvironmentClass='mw1.small', MinWorkers=1, MaxWorkers=4, Tags={'team': 'a'}, **environment())['Arn']
            assert arn == 'arn:aws:airflow:us-east-1:000000000000:environment/etl', arn
            got = sdk.get_environment(Name='etl')['Environment']
            assert got['Status'] == 'CREATING' and got['AirflowVersion'] == '3.0.6' and got['Schedulers'] == 2, got
            assert 'WebserverUrl' not in got and 'LastUpdate' not in got, got
            for name in ('b', 'c', 'd'):
                sdk.create_environment(Name=name, **environment())
            names, token = [], None
            while True:
                page = sdk.list_environments(MaxResults=2, **({'NextToken': token} if token else {}))
                names += page['Environments']
                token = page.get('NextToken')
                if not token:
                    break
            assert names == ['b', 'c', 'd', 'etl'] or sorted(names) == ['b', 'c', 'd', 'etl'], names

            # Documented rules are refused, and a refusal changes nothing.
            refused('ValidationException', lambda: sdk.create_environment(Name='bad', AirflowVersion='3.0.0', **environment()), 400)
            refused('ValidationException', lambda: sdk.create_environment(Name='bad', MaxWorkers=26, **environment()), 400)
            refused('ValidationException', lambda: sdk.create_environment(Name='bad', EnvironmentClass='mw1.micro', Schedulers=2, **environment()), 400)
            refused('ValidationException', lambda: sdk.update_environment(Name='etl', MinWorkers=5), 400)
            refused('ValidationException', lambda: sdk.update_environment(Name='etl', MinWebservers=1), 400)
            refused('ValidationException', lambda: sdk.update_environment(Name='etl', NetworkConfiguration={'SecurityGroupIds': ['sg-9']}), 400)
            refused('ResourceNotFoundException', lambda: sdk.get_environment(Name='bad'), 404)
            refused('UnknownOperationException', lambda: sdk.create_web_login_token(Name='etl'), 501)
            refused('UnknownOperationException', lambda: sdk.create_cli_token(Name='etl'), 501)
            assert sdk.get_environment(Name='etl')['Environment']['MaxWorkers'] == 4

            sdk.update_environment(Name='etl', MaxWorkers=8, WorkerReplacementStrategy='GRACEFUL')
            got = sdk.get_environment(Name='etl')['Environment']
            assert got['MaxWorkers'] == 8 and got['MinWorkers'] == 1 and got['Status'] == 'CREATING', got
            assert got['LastUpdate']['WorkerReplacementStrategy'] == 'GRACEFUL' and 'Status' not in got['LastUpdate'], got
            sdk.tag_resource(ResourceArn=arn, Tags={'stage': 'dev'})
            assert sdk.list_tags_for_resource(ResourceArn=arn)['Tags'] == {'team': 'a', 'stage': 'dev'}

            # A participant who may only read cannot change or delete.
            a.control('PUT', '/_simulator/v1/iam/principals/mwaa-reader/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['airflow:GetEnvironment', 'airflow:ListEnvironments'], 'Resource': '*'}]})
            reader = mwaa(a, token=a.control('POST', '/_simulator/v1/access', {'Principal': 'mwaa-reader'})['AccessToken'])
            assert reader.get_environment(Name='etl')['Environment']['MaxWorkers'] == 8
            refused('AccessDeniedException', lambda: reader.update_environment(Name='etl', MaxWorkers=2), 403)
            refused('AccessDeniedException', lambda: reader.delete_environment(Name='etl'), 403)
            refused('AccessDeniedException', lambda: reader.create_environment(Name='denied', **environment()), 403)

            # Regions and teams are separate.
            tokyo = mwaa(a, region='ap-northeast-1')
            assert tokyo.list_environments()['Environments'] == []
            other = mwaa(b)
            assert other.list_environments()['Environments'] == []
            try:
                mwaa(b, token=a.token).list_environments()
                raise AssertionError('a token from another team was accepted')
            except ClientError as error:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401

            # State survives a restart of the same process database.
            a.stop()
            a.start()
            sdk = mwaa(a)
            got = sdk.get_environment(Name='etl')['Environment']
            assert got['MaxWorkers'] == 8 and got['LastUpdate']['WorkerReplacementStrategy'] == 'GRACEFUL' and got['Tags'] == {'team': 'a', 'stage': 'dev'}, got

            for name in ('etl', 'b', 'c', 'd'):
                sdk.delete_environment(Name=name)
            assert sdk.list_environments()['Environments'] == []
            refused('ResourceNotFoundException', lambda: sdk.delete_environment(Name='etl'), 404)
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()
    print('MWAA create, paginated list, documented refusals, update with LastUpdate, participant policy, Region and team isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()
