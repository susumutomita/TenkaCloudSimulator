"""Drive an AWS DMS full load between two local S3 buckets through boto3 and a restart.

Run by hand against the built binary (it is not part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/dms_full_load.py

The workflow: an IAM service access role that trusts dms.amazonaws.com, a
source bucket with CSV files and a target bucket, a replication instance, two
S3 endpoints and a full-load task. The first run loads one table and records
the other as Table error; after the data is fixed and the simulator restarted,
resume-processing loads only the errored table. A DMS Serverless replication
then loads the same source. A participant without permissions is refused
before anything changes. No AWS account or network is used.
"""
import json
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

TRUST = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'dms.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
POLICY = {'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Action': 's3:ListBucket', 'Resource': 'arn:aws:s3:::dms-e2e-source'},
    {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::dms-e2e-source/landing/*'},
    {'Effect': 'Allow', 'Action': 's3:PutObject', 'Resource': 'arn:aws:s3:::dms-e2e-target/*'}]}
DEFINITION = {'TableCount': '2', 'Tables': [
    {'TableName': 'employee', 'TablePath': 'hr/employee/', 'TableOwner': 'hr', 'TableColumnsTotal': '3', 'TableColumns': [
        {'ColumnName': 'id', 'ColumnType': 'INT8', 'ColumnIsPk': 'true'},
        {'ColumnName': 'name', 'ColumnType': 'STRING', 'ColumnLength': '30'},
        {'ColumnName': 'hired', 'ColumnType': 'DATE'}]},
    {'TableName': 'dept', 'TablePath': 'hr/dept/', 'TableOwner': 'hr', 'TableColumnsTotal': '2', 'TableColumns': [
        {'ColumnName': 'id', 'ColumnType': 'INT4'},
        {'ColumnName': 'budget', 'ColumnType': 'NUMERIC', 'ColumnPrecision': '8', 'ColumnScale': '2'}]}]}
MAPPINGS = {'rules': [{'rule-type': 'selection', 'rule-id': '1', 'rule-name': 'hr', 'object-locator': {'schema-name': 'hr', 'table-name': '%'}, 'rule-action': 'include'}]}
EMPLOYEES = '101,Smith,2014-06-04\n102,"Lee, Ann",2015-01-31\n'


def refused(code, function):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return
    raise AssertionError(f'expected {code}')


def stats(dms, task):
    return {s['TableName']: s for s in dms.describe_table_statistics(ReplicationTaskArn=task)['TableStatistics']}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            iam = team.client('iam')
            s3 = team.client('s3', config=Config(request_checksum_calculation='when_required', response_checksum_validation='when_required'))
            dms = team.client('dms')
            role = iam.create_role(RoleName='DmsE2EAccess', AssumeRolePolicyDocument=json.dumps(TRUST))['Role']['Arn']
            iam.put_role_policy(RoleName='DmsE2EAccess', PolicyName='s3', PolicyDocument=json.dumps(POLICY))
            for bucket in ('dms-e2e-source', 'dms-e2e-target'):
                s3.create_bucket(Bucket=bucket)
            s3.put_object(Bucket='dms-e2e-source', Key='landing/hr/employee/LOAD001.csv', Body=EMPLOYEES.encode())
            s3.put_object(Bucket='dms-e2e-source', Key='landing/hr/dept/LOAD001.csv', Body=b'1,100.5\n2,not-a-number\n')

            instance = dms.create_replication_instance(ReplicationInstanceIdentifier='e2e-rep', ReplicationInstanceClass='dms.t3.medium')['ReplicationInstance']
            assert instance['ReplicationInstanceStatus'] == 'available', instance
            dms.get_waiter('replication_instance_available').wait(Filters=[{'Name': 'replication-instance-id', 'Values': ['e2e-rep']}])
            source = dms.create_endpoint(EndpointIdentifier='e2e-src', EndpointType='source', EngineName='s3',
                S3Settings={'ServiceAccessRoleArn': role, 'BucketName': 'dms-e2e-source', 'BucketFolder': 'landing',
                            'ExternalTableDefinition': json.dumps(DEFINITION)})['Endpoint']['EndpointArn']
            target = dms.create_endpoint(EndpointIdentifier='e2e-dst', EndpointType='target', EngineName='s3',
                S3Settings={'ServiceAccessRoleArn': role, 'BucketName': 'dms-e2e-target', 'AddColumnName': True})['Endpoint']['EndpointArn']
            task = dms.create_replication_task(ReplicationTaskIdentifier='e2e-hr', SourceEndpointArn=source, TargetEndpointArn=target,
                ReplicationInstanceArn=instance['ReplicationInstanceArn'], MigrationType='full-load', TableMappings=json.dumps(MAPPINGS))['ReplicationTask']['ReplicationTaskArn']
            dms.get_waiter('replication_task_ready').wait(Filters=[{'Name': 'replication-task-arn', 'Values': [task]}])

            # A participant that may only read is refused before any change, and
            # one that may create endpoints still needs iam:PassRole on the role.
            team.control('PUT', '/_simulator/v1/iam/principals/dms-reader/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['dms:Describe*', 'dms:CreateEndpoint'], 'Resource': '*'}]})
            reader = team.client('dms', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'dms-reader'})['AccessToken'])
            assert reader.describe_replication_tasks()['ReplicationTasks'][0]['Status'] == 'ready'
            refused('AccessDeniedException', lambda: reader.start_replication_task(ReplicationTaskArn=task, StartReplicationTaskType='start-replication'))
            refused('AccessDeniedException', lambda: reader.create_endpoint(EndpointIdentifier='e2e-other', EndpointType='target', EngineName='s3',
                S3Settings={'ServiceAccessRoleArn': role, 'BucketName': 'dms-e2e-target'}))
            refused('ResourceNotFoundFault', lambda: reader.describe_endpoints(Filters=[{'Name': 'endpoint-id', 'Values': ['e2e-other']}]))
            assert not s3.list_objects_v2(Bucket='dms-e2e-target').get('Contents')

            run = dms.start_replication_task(ReplicationTaskArn=task, StartReplicationTaskType='start-replication')['ReplicationTask']
            assert run['Status'] == 'stopped' and run['ReplicationTaskStats']['TablesErrored'] == 1, run
            dms.get_waiter('replication_task_stopped').wait(Filters=[{'Name': 'replication-task-arn', 'Values': [task]}])
            loaded = s3.get_object(Bucket='dms-e2e-target', Key='hr/employee/LOAD00000001.csv')['Body'].read().decode()
            assert loaded == 'id,name,hired\n' + EMPLOYEES, loaded
            refused('NoSuchKey', lambda: s3.get_object(Bucket='dms-e2e-target', Key='hr/dept/LOAD00000001.csv'))
            got = stats(dms, task)
            assert got['employee']['TableState'] == 'Table completed' and got['employee']['FullLoadRows'] == 2, got
            assert got['dept']['TableState'] == 'Table error', got
            refused('InvalidResourceStateFault', lambda: dms.start_replication_task(ReplicationTaskArn=task, StartReplicationTaskType='start-replication'))
            refused('InvalidResourceStateFault', lambda: dms.stop_replication_task(ReplicationTaskArn=task))

            # The checkpoint survives a restart; resume-processing loads only the errored table.
            s3.put_object(Bucket='dms-e2e-source', Key='landing/hr/dept/LOAD001.csv', Body=b'1,100.5\n2,20.25\n')
            s3.put_object(Bucket='dms-e2e-source', Key='landing/hr/employee/LOAD002.csv', Body=b'103,Later,2020-01-01\n')
            team.stop()
            team.start()
            assert stats(dms, task)['dept']['TableState'] == 'Table error'
            resumed = dms.start_replication_task(ReplicationTaskArn=task, StartReplicationTaskType='resume-processing')['ReplicationTask']
            assert resumed['ReplicationTaskStats']['TablesLoaded'] == 2 and resumed['ReplicationTaskStats']['FullLoadProgressPercent'] == 100, resumed
            assert s3.get_object(Bucket='dms-e2e-target', Key='hr/dept/LOAD00000001.csv')['Body'].read().decode() == 'id,budget\n1,100.5\n2,20.25\n'
            assert 'Later' not in s3.get_object(Bucket='dms-e2e-target', Key='hr/employee/LOAD00000001.csv')['Body'].read().decode()
            dms.start_replication_task(ReplicationTaskArn=task, StartReplicationTaskType='reload-target')
            assert 'Later' in s3.get_object(Bucket='dms-e2e-target', Key='hr/employee/LOAD00000001.csv')['Body'].read().decode()

            # DMS Serverless runs the same full load from a replication configuration.
            config = dms.create_replication_config(ReplicationConfigIdentifier='e2e-serverless', SourceEndpointArn=source, TargetEndpointArn=target,
                ComputeConfig={'MaxCapacityUnits': 2}, ReplicationType='full-load', TableMappings=json.dumps(MAPPINGS))['ReplicationConfig']['ReplicationConfigArn']
            assert dms.describe_replications()['Replications'][0]['Status'] == 'created'
            replication = dms.start_replication(ReplicationConfigArn=config, StartReplicationType='start-replication')['Replication']
            assert replication['Status'] == 'stopped' and replication['ReplicationStats']['TablesLoaded'] == 2, replication
            assert len(dms.describe_replication_table_statistics(ReplicationConfigArn=config)['ReplicationTableStatistics']) == 2

            # Cleanup in dependency order; endpoints in use are refused first.
            refused('InvalidResourceStateFault', lambda: dms.delete_endpoint(EndpointArn=source))
            dms.delete_replication_config(ReplicationConfigArn=config)
            dms.delete_replication_task(ReplicationTaskArn=task)
            dms.get_waiter('replication_task_deleted').wait(Filters=[{'Name': 'replication-task-arn', 'Values': [task]}])
            for arn in (source, target):
                dms.delete_endpoint(EndpointArn=arn)
            dms.get_waiter('endpoint_deleted').wait(Filters=[{'Name': 'endpoint-arn', 'Values': [source]}])
            dms.delete_replication_instance(ReplicationInstanceArn=instance['ReplicationInstanceArn'])
            dms.get_waiter('replication_instance_deleted').wait(Filters=[{'Name': 'replication-instance-id', 'Values': ['e2e-rep']}])
            assert s3.get_object(Bucket='dms-e2e-target', Key='hr/dept/LOAD00000001.csv')['Body'].read()
        finally:
            team.stop()
    print('DMS full load between local S3 buckets, checkpoint resume across a restart, serverless replication and cleanup passed.')


if __name__ == '__main__':
    main()
