"""Run one visual Glue job against the built simulator: SDK, local S3, restart and refusals."""
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team

S3 = Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required', response_checksum_validation='when_required')
TRUST = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"glue.amazonaws.com"}}]}'
POLICY = ('{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::lake/raw/*"},'
          '{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::lake/curated/*"}]}')
CSV = 'id,name,qty,note\n1,apple,3,"red, sweet"\n2,pear,5,green\n'
JOB = {
    'Name': 'visual-etl', 'JobMode': 'VISUAL', 'Role': 'arn:aws:iam::000000000000:role/glue-job',
    'Command': {'Name': 'glueetl', 'ScriptLocation': 's3://lake/scripts/visual-etl.py'}, 'GlueVersion': '4.0',
    'CodeGenConfigurationNodes': {
        'src': {'S3CsvSource': {'Name': 'Source', 'Paths': ['s3://lake/raw/fruit.csv'], 'QuoteChar': 'quote', 'Separator': 'comma', 'WithHeader': True}},
        'map': {'ApplyMapping': {'Name': 'Map', 'Inputs': ['Source'], 'Mapping': [
            {'FromPath': ['id'], 'FromType': 'int', 'ToKey': 'fruit_id', 'ToType': 'long'},
            {'FromPath': ['name'], 'FromType': 'string', 'ToKey': 'label', 'ToType': 'string'},
            {'FromPath': ['note'], 'FromType': 'string', 'Dropped': True}]}},
        'dst': {'S3DirectTarget': {'Name': 'Target', 'Inputs': ['Map'], 'Path': 's3://lake/curated/fruit', 'Format': 'csv'}},
    },
}


def refused(call, code):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return error
    raise AssertionError('expected ' + code)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            glue, s3, iam = (team.client('glue'), team.client('s3', config=S3), team.client('iam'))
            s3.create_bucket(Bucket='lake')
            s3.put_object(Bucket='lake', Key='raw/fruit.csv', Body=CSV.encode())
            iam.create_role(RoleName='glue-job', AssumeRolePolicyDocument=TRUST)
            iam.put_role_policy(RoleName='glue-job', PolicyName='lake', PolicyDocument=POLICY)
            glue.create_job(**JOB)
            run_id = glue.start_job_run(JobName='visual-etl')['JobRunId']
            run = glue.get_job_run(JobName='visual-etl', RunId=run_id)['JobRun']
            assert run['JobRunState'] == 'SUCCEEDED' and run['JobMode'] == 'VISUAL', run
            key = f'curated/fruit/run-{run_id}-part-r-00000'
            body = s3.get_object(Bucket='lake', Key=key)['Body'].read().decode()
            assert body == 'fruit_id,label\n1,apple\n2,pear\n', body
            # A job that is not a visual S3 CSV pipeline is refused, not run.
            script_job = {'Name': 'script-etl', 'Role': JOB['Role'], 'Command': {'Name': 'glueetl', 'ScriptLocation': 's3://lake/scripts/x.py'}}
            glue.create_job(**script_job)
            refused(lambda: glue.start_job_run(JobName='script-etl'), 'InvalidInputException')
            # A role without access fails the run and writes nothing.
            iam.create_role(RoleName='glue-blind', AssumeRolePolicyDocument=TRUST)
            iam.put_role_policy(RoleName='glue-blind', PolicyName='none', PolicyDocument=POLICY.replace('lake/raw', 'other/raw'))
            blind = dict(JOB, Name='blind-etl', Role='glue-blind')
            glue.create_job(**blind)
            blind_run = glue.start_job_run(JobName='blind-etl')['JobRunId']
            failed = glue.get_job_run(JobName='blind-etl', RunId=blind_run)['JobRun']
            assert failed['JobRunState'] == 'FAILED' and 'Access denied' in failed['ErrorMessage'], failed
            listing = s3.list_objects_v2(Bucket='lake', Prefix='curated/')['Contents']
            assert [o['Key'] for o in listing] == [key], listing
            # Same state after a restart, same pagination.
            second = glue.start_job_run(JobName='visual-etl')['JobRunId']
            team.stop()
            team.start()
            glue = team.client('glue')
            page = glue.get_job_runs(JobName='visual-etl', MaxResults=1)
            assert [r['Id'] for r in page['JobRuns']] == [second] and page['NextToken'], page
            rest = glue.get_job_runs(JobName='visual-etl', MaxResults=1, NextToken=page['NextToken'])
            assert [r['Id'] for r in rest['JobRuns']] == [run_id] and 'NextToken' not in rest, rest
            assert glue.get_job_run(JobName='blind-etl', RunId=blind_run)['JobRun']['JobRunState'] == 'FAILED'
            glue.delete_job(JobName='visual-etl')
            refused(lambda: glue.get_job_run(JobName='visual-etl', RunId=run_id), 'EntityNotFoundException')
        finally:
            team.stop()
    print('Visual Glue job run, refusals, denied role, restart, pagination and cleanup passed.')


if __name__ == '__main__':
    main()
