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

            team.stop()
            team.start()
            east = team.client('resource-explorer-2')
            assert east.get_default_view()['ViewArn'] == view
            assert sorted(r['Arn'] for r in east.search(QueryString='service:codeconnections')['Resources']) == sorted([local, remote])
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
    print('Resource Explorer search over two Regions, aggregator scope, default view, restart and cleanup passed.')


if __name__ == '__main__':
    main()
