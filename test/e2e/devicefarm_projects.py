"""Delete only the selected Device Farm project through the local SDK."""
import tempfile

from aws_catalog import Team


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            client = team.client('devicefarm')
            first = client.create_project(name='first')['project']['arn']
            second = client.create_project(name='second')['project']['arn']
            client.delete_project(arn=first)
            team.stop()
            team.start()
            client = team.client('devicefarm')
            remaining, = client.list_projects()['projects']
            assert remaining['arn'] == second and remaining['name'] == 'second'
            client.delete_project(arn=second)
            assert not client.list_projects()['projects']
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    main()
