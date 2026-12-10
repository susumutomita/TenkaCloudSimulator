"""Drive Amazon Keyspaces keyspaces, table schemas, user-defined types and tags
with boto3 against the built simulator, across a restart and with restricted
identities. The simulator has no CQL endpoint; no row is read or written."""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

ACCOUNT = '000000000000'


def refused(code, action, status=400):
    try:
        action()
    except ClientError as error:
        got = error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode']
        assert got == (code, status), got
        return
    raise AssertionError('expected ' + code)


def identity(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statements})
    return team.client('keyspaces', team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken'])


def main():
    base = f'arn:aws:cassandra:us-east-1:{ACCOUNT}:/keyspace/'
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('keyspaces')
            keyspace = sdk.create_keyspace(keyspaceName='library', tags=[{'key': 'team', 'value': 'a'}])['resourceArn']
            assert keyspace == base + 'library/'
            assert sdk.create_type(keyspaceName='library', typeName='Genre', fieldDefinitions=[{'name': 'code', 'type': 'text'}])['typeName'] == 'genre'
            sdk.create_type(keyspaceName='library', typeName='book', fieldDefinitions=[
                {'name': 'title', 'type': 'text'}, {'name': 'genre', 'type': 'frozen<genre>'}])
            refused('ValidationException', lambda: sdk.create_type(keyspaceName='library', typeName='shelf', fieldDefinitions=[
                {'name': 'room', 'type': 'frozen<room>'}]))
            table = sdk.create_table(keyspaceName='library', tableName='authors', schemaDefinition={
                'allColumns': [{'name': 'author_name', 'type': 'text'}, {'name': 'awards', 'type': 'list<frozen<book>>'}],
                'partitionKeys': [{'name': 'author_name'}]})['resourceArn']
            assert table == base + 'library/table/authors'
            sdk.update_table(keyspaceName='library', tableName='authors', addColumns=[{'name': 'favourite', 'type': 'frozen<genre>'}])
            sdk.update_table(keyspaceName='library', tableName='authors', pointInTimeRecovery={'status': 'ENABLED'})
            refused('ValidationException', lambda: sdk.update_table(keyspaceName='library', tableName='authors',
                ttl={'status': 'ENABLED'}, defaultTimeToLive=60))
            refused('ConflictException', lambda: sdk.delete_type(keyspaceName='library', typeName='genre'))
            sdk.tag_resource(resourceArn=table, tags=[{'key': 'stage', 'value': 'dev'}, {'key': 'owner', 'value': 'me'}])
            sdk.untag_resource(resourceArn=table, tags=[{'key': 'owner', 'value': 'me'}])

            def check(client):
                got = client.get_table(keyspaceName='library', tableName='authors')
                assert [c['name'] for c in got['schemaDefinition']['allColumns']] == ['author_name', 'awards', 'favourite']
                assert got['status'] == 'ACTIVE' and got['pointInTimeRecovery']['status'] == 'ENABLED'
                genre = client.get_type(keyspaceName='library', typeName='genre')
                assert genre['directReferringTables'] == ['authors'] and genre['directParentTypes'] == ['book'], genre
                assert client.get_type(keyspaceName='library', typeName='book')['directReferringTables'] == ['authors']
                assert client.list_types(keyspaceName='library')['types'] == ['genre', 'book']
                assert client.list_tags_for_resource(resourceArn=table)['tags'] == [{'key': 'stage', 'value': 'dev'}]
                assert [k['keyspaceName'] for k in client.list_keyspaces()['keyspaces']] == ['library']
                pages = client.get_paginator('list_tables').paginate(keyspaceName='library', PaginationConfig={'PageSize': 1})
                assert [t['tableName'] for page in pages for t in page['tables']] == ['authors']

            check(sdk)
            team.stop()
            team.start()
            sdk = team.client('keyspaces')
            check(sdk)

            # Another Region of the same team holds nothing.
            assert team.client('keyspaces', region='ap-northeast-1').list_keyspaces()['keyspaces'] == []

            # A reader needs Select on the system keyspace as well as on the table.
            reader = identity(team, 'keyspaces-reader', [{'Effect': 'Allow', 'Action': 'cassandra:Select',
                'Resource': [table, f'arn:aws:cassandra:us-east-1:{ACCOUNT}:/keyspace/system*']}])
            check_reader = reader.get_table(keyspaceName='library', tableName='authors')
            assert check_reader['tableName'] == 'authors'
            assert reader.get_type(keyspaceName='library', typeName='genre')['typeName'] == 'genre'
            refused('AccessDeniedException', lambda: reader.update_table(keyspaceName='library', tableName='authors', defaultTimeToLive=5))
            refused('AccessDeniedException', lambda: reader.untag_resource(resourceArn=table, tags=[{'key': 'stage', 'value': 'dev'}]))
            refused('AccessDeniedException', lambda: reader.delete_type(keyspaceName='library', typeName='book'))
            table_only = identity(team, 'keyspaces-table-only', [{'Effect': 'Allow', 'Action': 'cassandra:Select', 'Resource': table}])
            refused('AccessDeniedException', lambda: table_only.get_table(keyspaceName='library', tableName='authors'))
            refused('AccessDeniedException', lambda: table_only.list_keyspaces())
            # A writer on the keyspace manages its types; an explicit deny wins.
            writer = identity(team, 'keyspaces-writer', [
                {'Effect': 'Allow', 'Action': ['cassandra:Create', 'cassandra:Drop', 'cassandra:Alter', 'cassandra:TagResource'], 'Resource': [keyspace, table]},
                {'Effect': 'Deny', 'Action': 'cassandra:Drop', 'Resource': table}])
            writer.create_type(keyspaceName='library', typeName='spare', fieldDefinitions=[{'name': 'n', 'type': 'int'}])
            writer.delete_type(keyspaceName='library', typeName='spare')
            writer.tag_resource(resourceArn=table, tags=[{'key': 'reviewed', 'value': 'yes'}])
            refused('AccessDeniedException', lambda: writer.delete_table(keyspaceName='library', tableName='authors'))
            refused('AccessDeniedException', lambda: writer.untag_resource(resourceArn=table, tags=[{'key': 'reviewed', 'value': 'yes'}]))
            check_tags = sdk.list_tags_for_resource(resourceArn=table)['tags']
            assert check_tags == [{'key': 'reviewed', 'value': 'yes'}, {'key': 'stage', 'value': 'dev'}], check_tags

            for name, call in {'restore_table': lambda: sdk.restore_table(sourceKeyspaceName='library', sourceTableName='authors',
                                   targetKeyspaceName='library', targetTableName='copy'),
                               'update_keyspace': lambda: sdk.update_keyspace(keyspaceName='library', replicationSpecification={
                                   'replicationStrategy': 'MULTI_REGION', 'regionList': ['us-east-1', 'us-west-2']})}.items():
                refused('UnknownOperationException', call, 501)

            sdk.delete_table(keyspaceName='library', tableName='authors')
            sdk.delete_type(keyspaceName='library', typeName='book')
            sdk.delete_type(keyspaceName='library', typeName='genre')
            sdk.delete_keyspace(keyspaceName='library')
            assert sdk.list_keyspaces()['keyspaces'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('Keyspaces schema, user-defined types, tags, restart, Region isolation, restricted identities and cleanup passed. No CQL statement was run: the simulator has no CQL endpoint.')


if __name__ == '__main__':
    main()
