"""Search the real local inventory through Resource Explorer with the pinned SDK, across a restart."""
import tempfile

from aws_catalog import Team, refused


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            east, west = (team.client('resource-explorer-2', region=r) for r in ('us-east-1', 'us-west-2'))
            connections = team.client('codeconnections')
            west_connections = team.client('codeconnections', region='us-west-2')
            index = east.create_index()['Arn']
            view = east.create_view(ViewName='inventory', IncludedProperties=[{'Name': 'tags'}])['View']['ViewArn']
            local = connections.create_connection(ConnectionName='east-link', ProviderType='GitHub', Tags=[{'Key': 'env', 'Value': 'prod'}])['ConnectionArn']
            remote = west_connections.create_connection(ConnectionName='west-link', ProviderType='GitHub')['ConnectionArn']

            def found(client, query, arn):
                return [r['Arn'] for r in client.search(QueryString=query, ViewArn=arn)['Resources']]

            assert found(east, 'service:codeconnections', view) == [local]
            assert found(east, 'tag:env=prod', view) == [local]
            refused('ValidationException', lambda: east.search(QueryString='east-link', ViewArn=view), 400)
            refused('UnauthorizedException', lambda: east.search(QueryString=''), 401)
            refused('ResourceNotFoundException', lambda: west.get_index(), 404)
            # An aggregator index answers for every Region that has an index.
            west_index = west.create_index()['Arn']
            west_view = west.create_view(ViewName='inventory')['View']['ViewArn']
            assert found(west, 'service:codeconnections', west_view) == [remote]
            east.update_index_type(Arn=index, Type='AGGREGATOR')
            assert sorted(found(east, 'service:codeconnections', view)) == sorted([local, remote])
            assert east.get_index()['ReplicatingFrom'] == ['us-west-2']
            east.associate_default_view(ViewArn=view)

            # Resources of native services are indexed from their own stores.
            s3 = team.client('s3')
            s3.create_bucket(Bucket='explorer-assets')
            s3.put_bucket_tagging(Bucket='explorer-assets', Tagging={'TagSet': [{'Key': 'env', 'Value': 'prod'}]})
            team.client('dynamodb', region='us-west-2').create_table(
                TableName='explorer-orders', BillingMode='PAY_PER_REQUEST',
                AttributeDefinitions=[{'AttributeName': 'pk', 'AttributeType': 'S'}],
                KeySchema=[{'AttributeName': 'pk', 'KeyType': 'HASH'}])
            team.client('sqs').create_queue(QueueName='explorer-jobs')
            team.client('iam').create_role(RoleName='explorer-role', AssumeRolePolicyDocument=(
                '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}'))
            native = {
                'arn:aws:s3:::explorer-assets': ('s3:bucket', 'us-east-1'),
                'arn:aws:dynamodb:us-west-2:000000000000:table/explorer-orders': ('dynamodb:table', 'us-west-2'),
                'arn:aws:sqs:us-east-1:000000000000:explorer-jobs': ('sqs:queue', 'us-east-1'),
                'arn:aws:iam::000000000000:role/explorer-role': ('iam:role', 'global'),
            }

            def native_found(client):
                return {r['Arn']: (r['ResourceType'], r['Region']) for r in client.search(QueryString='service:s3,dynamodb,sqs,iam')['Resources']}

            assert native_found(east) == native, native_found(east)
            assert found(east, 'tag:env=prod service:s3', view) == ['arn:aws:s3:::explorer-assets']
            # A local index sees only its Region and global resources.
            assert set(found(west, 'service:s3,dynamodb,sqs,iam', west_view)) == {
                'arn:aws:dynamodb:us-west-2:000000000000:table/explorer-orders', 'arn:aws:iam::000000000000:role/explorer-role'}
            types = set()
            pages = east.get_paginator('list_supported_resource_types').paginate()
            for page in pages:
                types.update(t['ResourceType'] for t in page['ResourceTypes'])
            assert {'s3:bucket', 'dynamodb:table', 'sqs:queue', 'iam:role', 'ec2:vpc', 'lambda:function'} <= types
            refused('UnknownOperationException', lambda: east.list_managed_views(), 501)

            team.stop()
            team.start()
            east = team.client('resource-explorer-2')
            assert east.get_default_view()['ViewArn'] == view
            assert sorted(r['Arn'] for r in east.search(QueryString='service:codeconnections')['Resources']) == sorted([local, remote])
            assert native_found(east) == native
            s3 = team.client('s3')
            s3.delete_bucket(Bucket='explorer-assets')
            team.client('dynamodb', region='us-west-2').delete_table(TableName='explorer-orders')
            team.client('sqs').delete_queue(QueueUrl=team.client('sqs').get_queue_url(QueueName='explorer-jobs')['QueueUrl'])
            team.client('iam').delete_role(RoleName='explorer-role')
            assert native_found(east) == {}
            team.client('codeconnections', region='us-west-2').delete_connection(ConnectionArn=remote)
            assert [r['Arn'] for r in east.search(QueryString='service:codeconnections')['Resources']] == [local]
            east.delete_view(ViewArn=view)
            refused('UnauthorizedException', lambda: east.search(QueryString=''), 401)
            connections = team.client('codeconnections')
            connections.delete_connection(ConnectionArn=local)
            east.delete_index(Arn=index)
            team.client('resource-explorer-2', region='us-west-2').delete_view(ViewArn=west_view)
            team.client('resource-explorer-2', region='us-west-2').delete_index(Arn=west_index)
        finally:
            team.stop()
    print('Resource Explorer search over two Regions, native S3, DynamoDB, SQS and IAM inventory, aggregator scope, default view, restart and cleanup passed.')


if __name__ == '__main__':
    main()
