"""Run one AWS Clean Rooms aggregation query against the built simulator.

boto3 creates a Glue text table over local S3 data, a collaboration whose
creator can query and receive results, the membership, a configured table
with an aggregation analysis rule and its association, then runs a protected
query, reads the CSV result from S3, restarts the process, reads the query
again and cleans up. It also checks that a group below the rule's minimum is
removed, that a query the rule does not allow and a reader role without S3
access fail with nothing written, and that a denied caller changes nothing.
No CI step runs this script; it is run by hand.
"""
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team

S3 = Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required', response_checksum_validation='when_required')
TRUST = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"cleanrooms.amazonaws.com"}}]}'
READ = ('{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"glue:GetTable","Resource":"*"},'
        '{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::cr-data"},'
        '{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::cr-data/orders/*"}]}')
WRITE = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::cr-results/out/*"}]}'
DATA = 'customer,region,amount\nc1,east,10\nc2,east,20\nc3,east,30\nc1,west,5\nc4,west,7\nc5,north,1\n'
QUERY = 'SELECT region, COUNT(DISTINCT customer) AS customers, SUM(amount) AS total FROM orders GROUP BY region'
RULE = {'v1': {'aggregation': {
    'aggregateColumns': [{'columnNames': ['customer'], 'function': 'COUNT_DISTINCT'}, {'columnNames': ['amount'], 'function': 'SUM'}],
    'joinColumns': [], 'dimensionColumns': ['region'], 'scalarFunctions': [],
    'outputConstraints': [{'columnName': 'customer', 'minimum': 2, 'type': 'COUNT_DISTINCT'}]}}}


def refused(call, code):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return
    raise AssertionError('expected ' + code)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            cr, glue, s3, iam = team.client('cleanrooms'), team.client('glue'), team.client('s3', config=S3), team.client('iam')
            for bucket in ('cr-data', 'cr-results'):
                s3.create_bucket(Bucket=bucket)
            s3.put_object(Bucket='cr-data', Key='orders/part-0.csv', Body=DATA.encode())
            iam.create_role(RoleName='cr-reader', AssumeRolePolicyDocument=TRUST)
            iam.put_role_policy(RoleName='cr-reader', PolicyName='read', PolicyDocument=READ)
            iam.create_role(RoleName='cr-writer', AssumeRolePolicyDocument=TRUST)
            iam.put_role_policy(RoleName='cr-writer', PolicyName='write', PolicyDocument=WRITE)
            glue.create_database(DatabaseInput={'Name': 'sales'})
            glue.create_table(DatabaseName='sales', TableInput={'Name': 'orders', 'Parameters': {'skip.header.line.count': '1'},
                'StorageDescriptor': {'Location': 's3://cr-data/orders/', 'InputFormat': 'org.apache.hadoop.mapred.TextInputFormat',
                    'Columns': [{'Name': 'customer', 'Type': 'string'}, {'Name': 'region', 'Type': 'string'}, {'Name': 'amount', 'Type': 'bigint'}],
                    'SerdeInfo': {'SerializationLibrary': 'org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe', 'Parameters': {'field.delim': ','}}}})
            collaboration = cr.create_collaboration(name='study', description='joint study', creatorDisplayName='Creator', queryLogStatus='DISABLED',
                members=[{'accountId': '111122223333', 'memberAbilities': [], 'displayName': 'Partner'}],
                creatorMemberAbilities=['CAN_QUERY', 'CAN_RECEIVE_RESULTS'])['collaboration']
            assert collaboration['memberStatus'] == 'INVITED', collaboration
            membership = cr.create_membership(collaborationIdentifier=collaboration['id'], queryLogStatus='DISABLED',
                defaultResultConfiguration={'roleArn': 'arn:aws:iam::000000000000:role/cr-writer',
                    'outputConfiguration': {'s3': {'resultFormat': 'CSV', 'bucket': 'cr-results', 'keyPrefix': 'out'}}})['membership']
            members = cr.list_members(collaborationIdentifier=collaboration['id'])['memberSummaries']
            assert [m['status'] for m in members] == ['ACTIVE', 'INVITED'], members
            table = cr.create_configured_table(name='orders', analysisMethod='DIRECT_QUERY', allowedColumns=['customer', 'region', 'amount'],
                tableReference={'glue': {'databaseName': 'sales', 'tableName': 'orders'}})['configuredTable']
            cr.create_configured_table_analysis_rule(configuredTableIdentifier=table['id'], analysisRuleType='AGGREGATION', analysisRulePolicy=RULE)
            association = cr.create_configured_table_association(membershipIdentifier=membership['id'], configuredTableIdentifier=table['id'],
                name='orders', roleArn='arn:aws:iam::000000000000:role/cr-reader')['configuredTableAssociation']
            query = cr.start_protected_query(membershipIdentifier=membership['id'], type='SQL', sqlParameters={'queryString': QUERY})['protectedQuery']
            assert query['status'] == 'SUCCESS', query
            location = query['result']['output']['s3']['location']
            assert location == f"s3://cr-results/out/{query['id']}/result.csv", location
            body = s3.get_object(Bucket='cr-results', Key=location.split('/', 3)[3])['Body'].read().decode()
            # north has one customer, below the minimum of two, so it is removed.
            assert body == 'region,customers,total\neast,3,60\nwest,2,12\n', body
            # A query the rule does not allow fails and writes nothing.
            bad = cr.start_protected_query(membershipIdentifier=membership['id'], type='SQL',
                sqlParameters={'queryString': 'SELECT customer, SUM(amount) FROM orders GROUP BY customer'})['protectedQuery']
            assert bad['status'] == 'FAILED' and bad['error']['code'] == 'MALFORMED_QUERY', bad
            # A reader role without s3:GetObject fails the query with RESOURCE_ACCESS_DENIED.
            iam.put_role_policy(RoleName='cr-reader', PolicyName='read', PolicyDocument=READ.replace('cr-data/orders/*', 'cr-data/other/*'))
            denied = cr.start_protected_query(membershipIdentifier=membership['id'], type='SQL', sqlParameters={'queryString': QUERY})['protectedQuery']
            assert denied['status'] == 'FAILED' and denied['error']['code'] == 'RESOURCE_ACCESS_DENIED', denied
            keys = [o['Key'] for o in s3.list_objects_v2(Bucket='cr-results').get('Contents', [])]
            assert keys == [location.split('/', 3)[3]], keys
            # A participant without Clean Rooms permissions is refused before any change.
            team.control('PUT', '/_simulator/v1/iam/principals/cr-nobody/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = team.client('cleanrooms', team.control('POST', '/_simulator/v1/access', {'Principal': 'cr-nobody'})['AccessToken'])
            refused(lambda: nobody.start_protected_query(membershipIdentifier=membership['id'], type='SQL', sqlParameters={'queryString': QUERY}), 'AccessDeniedException')
            assert len(cr.list_protected_queries(membershipIdentifier=membership['id'])['protectedQueries']) == 3

            team.stop()
            team.start()
            cr, s3 = team.client('cleanrooms'), team.client('s3', config=S3)
            again = cr.get_protected_query(membershipIdentifier=membership['id'], protectedQueryIdentifier=query['id'])['protectedQuery']
            assert again['status'] == 'SUCCESS' and again['result'] == query['result'], again
            listed = cr.list_protected_queries(membershipIdentifier=membership['id'], maxResults=2)
            assert len(listed['protectedQueries']) == 2 and listed['nextToken'], listed
            rest = cr.list_protected_queries(membershipIdentifier=membership['id'], maxResults=2, nextToken=listed['nextToken'])
            assert [q['id'] for q in rest['protectedQueries']] == [query['id']] and 'nextToken' not in rest, rest

            refused(lambda: cr.delete_configured_table(configuredTableIdentifier=table['id']), 'ConflictException')
            cr.delete_configured_table_association(membershipIdentifier=membership['id'], configuredTableAssociationIdentifier=association['id'])
            cr.delete_collaboration(collaborationIdentifier=collaboration['id'])
            assert cr.get_membership(membershipIdentifier=membership['id'])['membership']['status'] == 'COLLABORATION_DELETED'
            cr.delete_membership(membershipIdentifier=membership['id'])
            cr.delete_configured_table(configuredTableIdentifier=table['id'])
            assert cr.list_memberships()['membershipSummaries'] == [] and cr.list_configured_tables()['configuredTableSummaries'] == []
        finally:
            team.stop()
    print('Clean Rooms protected query passed')


if __name__ == '__main__':
    main()
