"""Local SDK metadata lifecycles with a restart before readback and cleanup.

Run alone or set SIMULATOR_BINARY to the Go/Rust comparison driver. No app
deployment, active connection, image push or external provider is needed.
"""
import tempfile

from aws_catalog import Team


def restart(team, service):
    team.stop()
    team.start()
    return team.client(service)


def amplify(team):
    client = team.client('amplify')
    app = client.create_app(name='docs', tags={'team': 'docs'})['app']
    identity = {'appId': app['appId']}
    branch = dict(identity, branchName='main')
    client.create_branch(**branch, stage='DEVELOPMENT')
    client.update_branch(**branch, description='preview')
    client.update_app(**identity, description='guide')
    client.tag_resource(resourceArn=app['appArn'], tags={'draft': 'yes'})
    client.untag_resource(resourceArn=app['appArn'], tagKeys=['draft'])

    client = restart(team, 'amplify')
    assert client.get_app(**identity)['app']['description'] == 'guide'
    assert client.get_branch(**branch)['branch']['description'] == 'preview'
    assert [item['appId'] for item in client.list_apps()['apps']] == [app['appId']]
    assert [item['branchName'] for item in client.list_branches(**identity)['branches']] == ['main']
    assert client.list_tags_for_resource(resourceArn=app['appArn'])['tags'] == {'team': 'docs'}
    client.delete_branch(**branch)
    client.delete_app(**identity)
    assert not client.list_apps()['apps']


def codeconnections(team):
    client = team.client('codeconnections')
    host = client.create_host(Name='local', ProviderType='GitHubEnterpriseServer',
                              ProviderEndpoint='https://one.example.invalid')['HostArn']
    client.update_host(HostArn=host, ProviderEndpoint='https://two.example.invalid')
    tags = [{'Key': 'team', 'Value': 'docs'}]
    arn = client.create_connection(ConnectionName='docs', HostArn=host, Tags=tags)['ConnectionArn']
    client.tag_resource(ResourceArn=arn, Tags=[{'Key': 'draft', 'Value': 'yes'}])
    client.untag_resource(ResourceArn=arn, TagKeys=['draft'])

    client = restart(team, 'codeconnections')
    assert client.get_host(HostArn=host)['ProviderEndpoint'] == 'https://two.example.invalid'
    assert [item['HostArn'] for item in client.list_hosts()['Hosts']] == [host]
    connection = client.get_connection(ConnectionArn=arn)['Connection']
    assert connection['ConnectionStatus'] == 'PENDING' and connection['HostArn'] == host
    assert [item['ConnectionArn'] for item in client.list_connections(HostArnFilter=host)['Connections']] == [arn]
    assert client.list_tags_for_resource(ResourceArn=arn)['Tags'] == tags
    client.delete_connection(ConnectionArn=arn)
    client.delete_host(HostArn=host)
    assert not client.list_connections()['Connections'] and not client.list_hosts()['Hosts']


def ecr(team):
    client = team.client('ecr')
    name = 'docs/site'
    tags = [{'Key': 'team', 'Value': 'docs'}]
    arn = client.create_repository(repositoryName=name, tags=tags)['repository']['repositoryArn']
    client.put_image_tag_mutability(repositoryName=name, imageTagMutability='IMMUTABLE')
    client.put_image_scanning_configuration(repositoryName=name, imageScanningConfiguration={'scanOnPush': True})
    client.tag_resource(resourceArn=arn, tags=[{'Key': 'draft', 'Value': 'yes'}])
    client.untag_resource(resourceArn=arn, tagKeys=['draft'])

    client = restart(team, 'ecr')
    repository, = client.describe_repositories(repositoryNames=[name])['repositories']
    assert repository['repositoryArn'] == arn and repository['imageTagMutability'] == 'IMMUTABLE'
    assert repository['imageScanningConfiguration']['scanOnPush'] is True
    assert client.list_tags_for_resource(resourceArn=arn)['tags'] == tags
    client.delete_repository(repositoryName=name)
    assert not client.describe_repositories()['repositories']


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            amplify(team)
            codeconnections(team)
            ecr(team)
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    main()
