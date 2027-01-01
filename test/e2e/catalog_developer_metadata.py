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


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            amplify(team)
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    main()
