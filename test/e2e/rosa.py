"""Drive two local simulators with the official OCM client built from test/sdk/rosa.

    python3 test/e2e/rosa.py --client /path/to/rosa-test
"""
import argparse
from contextlib import ExitStack
import json
from pathlib import Path
import re
import subprocess
import tempfile
import urllib.error

from aws_catalog import Team

FLAGS = ('--rosa-owner', 'learner')
PATH = '/_simulator/providers/rosa/api/clusters_mgmt/v1/clusters'


def sdk(binary, team, principal='learner'):
    token = team.control('POST', '/_simulator/v1/access', {'Principal': principal})['AccessToken']

    def call(action, status=200, **args):
        request = dict(Port=team.port, Token=token, Action=action, Page=1, Size=100, Region='us-east-1')
        request.update(args)
        response = subprocess.run([binary], input=json.dumps(request), stdout=subprocess.PIPE,
                                  text=True, timeout=12, check=True, env={})
        result = json.loads(response.stdout)
        if action in ('cancel', 'expire'):
            assert result == {'cancelled': 'context canceled' if action == 'cancel' else 'context deadline exceeded'}
            return
        assert result['status'] == status and ('error' in result) == (status >= 400), (action, result)
        if status >= 400:
            return
        if status == 204:
            assert 'body' not in result
            return
        if action == 'list':
            assert result['page'] == request['Page'] and result['size'] == len(result['items']) <= request['Size']
            return result
        cluster = result['body']
        assert re.fullmatch('[0-9a-f]{32}', cluster['id']) and cluster['href'].endswith('/clusters/' + cluster['id'])
        assert cluster['product'] == 'rosa' and cluster['created'] > 0
        assert cluster['account'] == '000000000000' and cluster['role'] == 'arn:aws:iam::000000000000:role/demo-installer'
        assert cluster['state'] == cluster['status'] == 'pending' and cluster['description'] and not cluster['runtime']
        return cluster

    return call


def exercise(binary, first, second):
    owner, other, denied = sdk(binary, first), sdk(binary, second), sdk(binary, first, 'reader')
    # Cancellation and an expired deadline before dispatch must not store anything.
    owner('cancel', Name='demo')
    owner('expire', Name='demo')
    owner('add', 204, Name='demo', Preview=True)
    assert owner('list')['total'] == 0

    demo = owner('add', 201, Name='demo')
    assert (demo['name'], demo['region'], demo['multi'], demo['compute']) == ('demo', 'us-east-1', False, 2)
    identifier = demo['id']
    owner('add', 409, Name='demo')
    owner('add', 400, Name='west', MultiAZ=True, Compute=4)
    owner('scale', 400, ID=identifier, Compute=1)
    owner('hibernate', 501, ID=identifier)
    denied('list', 403)
    denied('get', 403, ID=identifier)
    denied('delete', 403, ID=identifier)
    assert owner('get', ID=identifier) == demo

    west = owner('add', 201, Name='west', Region='us-west-2', MultiAZ=True)
    assert (west['name'], west['region'], west['multi'], west['compute']) == ('west', 'us-west-2', True, 3)
    pages = [owner('list', Size=1, Page=n) for n in (1, 2, 3)]
    assert [page['total'] for page in pages] == [2, 2, 2] and pages[2]['items'] == []
    assert sorted(pages[0]['items'] + pages[1]['items'], key=lambda row: row['name']) == [demo, west]
    owner('delete', 204, ID=west['id'])
    owner('get', 404, ID=west['id'])
    scaled = owner('scale', ID=identifier, Compute=5)
    assert scaled == {**demo, 'compute': 5}
    owner('delete', 204, ID=identifier, Preview=True)
    assert owner('get', ID=identifier) == scaled

    assert other('list')['total'] == 0
    other('get', 404, ID=identifier)
    peer = other('add', 201, Name='demo', Compute=4)
    assert peer['id'] != identifier and peer['compute'] == 4
    owner('get', 404, ID=peer['id'])
    try:
        first.control('GET', PATH, token=second.token)
    except urllib.error.HTTPError as error:
        with error:
            assert error.code == 401
    else:
        raise AssertionError("A different team's token was accepted")

    first.stop()
    first.start(FLAGS)
    restored = sdk(binary, first)
    assert restored('get', ID=identifier) == scaled
    restored('delete', 204, ID=identifier)
    restored('get', 404, ID=identifier)
    assert other('get', ID=peer['id']) == peer
    other('delete', 204, ID=peer['id'])
    for client in (restored, other):
        result = client('list')
        assert result['total'] == 0 and result['items'] == []


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--client', type=Path, required=True)
    binary = parser.parse_args().client.resolve(strict=True)
    with ExitStack() as stack:
        def start():
            team = Team(stack.enter_context(tempfile.TemporaryDirectory(prefix='tcsim-rosa-')))
            stack.callback(lambda: team.stop() if team.process else None)
            team.start(FLAGS)
            return team

        first, second = start(), start()
        assert first.database != second.database and first.token != second.token and first.process.pid != second.process.pid
        exercise(binary, first, second)
    print('ROSA configuration via OCM SDK, two teams, restart and cleanup passed')


if __name__ == '__main__':
    main()
