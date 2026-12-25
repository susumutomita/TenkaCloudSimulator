"""Search, trash and share synthetic Data Studio assets of the operator's file in
two teams, with a restart. Google publishes no client library or discovery
document of this API, so the requests are the documented REST requests."""
import json
from pathlib import Path
import subprocess
import tempfile
import urllib.error

from aws_catalog import BINARY, Team

BASE = '/_simulator/providers/gcp/datastudio/v1/'


def asset(name, title, owner, **more):
    return {'name': name, 'assetType': 'REPORT', 'title': title, 'owner': owner, 'creator': owner,
            'createTime': '2026-11-01T00:00:00Z', 'updateTime': '2026-11-02T00:00:00Z', **more}


FILE = {'user': 'ana@example.com', 'assets': [
    asset('sales', 'Sales by region', 'ana@example.com', description='Weekly numbers'),
    asset('budget', 'Budget', 'ben@example.com', permissions={'VIEWER': {'members': ['domain:example.com']}}),
    asset('private', 'Private plan', 'ben@example.com')]}


def send(team, method, path, body=None, status=200, token=None):
    try:
        out = team.control(method, BASE + path, body, token)
    except urllib.error.HTTPError as error:
        out = json.loads(error.read())
        assert error.code == status, (method, path, error.code, out)
        return out['error']
    assert status == 200, (method, path, out)
    return out


def names(team, query=''):
    return [a['name'] for a in send(team, 'GET', 'assets:search?assetTypes=REPORT' + query)['assets']]


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-studio-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-studio-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        path, bad = Path(a_dir, 'assets.json'), Path(a_dir, 'bad.json')
        path.write_text(json.dumps(FILE))
        bad.write_text(json.dumps({**FILE, 'user': 'ana'}))
        refused = subprocess.run([str(BINARY), '--listen', '127.0.0.1:0', '--state', str(Path(a_dir, 'refused.sqlite')),
                                  '--data-studio-assets-file', str(bad)], cwd=a_dir, capture_output=True, text=True, timeout=30)
        assert refused.returncode and 'Data Studio assets file' in refused.stderr, refused
        assert not Path(a_dir, 'refused.sqlite').exists(), 'state was opened with a bad file'
        try:
            a.start(['--data-studio-assets-file', str(path)])
            b.start()
            assert names(a) == ['budget', 'sales'] and names(a, '&title=weekly') == ['sales']
            assert send(b, 'GET', 'assets:search?assetTypes=REPORT', status=403)['status'] == 'PERMISSION_DENIED'
            assert ['gcpDataStudio' in team.control('GET', '/_simulator/v1/capabilities') for team in (a, b)] == [True, False]
            a.control('PUT', '/_simulator/v1/iam/principals/outsider/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
            outsider = a.control('POST', '/_simulator/v1/access', {'Principal': 'outsider'})['AccessToken']
            send(a, 'GET', 'assets:search?assetTypes=REPORT', status=403, token=outsider)

            send(a, 'DELETE', 'assets/budget', status=403)
            send(a, 'DELETE', 'assets/private', status=404)
            send(a, 'POST', 'assets', {'title': 'New'}, status=404)
            assert send(a, 'DELETE', 'assets/sales')['trashed'] is True
            assert names(a) == ['budget'] and names(a, '&includeTrashed=true') == ['sales']
            shared = send(a, 'POST', 'assets/sales/permissions:addMembers', {'role': 'EDITOR', 'members': ['user:cy@example.com']})
            assert shared['permissions']['EDITOR'] == {'members': ['user:cy@example.com']}, shared
            stale = shared['etag']
            send(a, 'POST', 'assets/sales/permissions:revokeAllPermissions', {'members': ['user:cy@example.com']})
            patch = {'permissions': {'permissions': {'VIEWER': {'members': ['group:all@example.com']}}, 'etag': stale}}
            assert send(a, 'PATCH', 'assets/sales/permissions', patch, status=409)['status'] == 'ABORTED'

            # A start with the same file keeps the trash state and the sharing.
            a.stop()
            a.start(['--data-studio-assets-file', str(path)])
            assert names(a, '&includeTrashed=true') == ['sales']
            assert send(a, 'GET', 'assets/sales/permissions')['permissions'] == {'OWNER': {'members': ['user:ana@example.com']}}
            send(a, 'POST', 'assets/sales:undelete')
            target = {'filter': 'name = "assets/sales"'}
            assert send(a, 'POST', 'assets:purge', target)['response']['purgeSample'] == ['assets/sales']
            assert names(a) == ['budget', 'sales']
            done = send(a, 'POST', 'assets:purge', {**target, 'force': True})
            assert done['done'] is True and done['response']['purgeCount'] == 1, done

            # The purged asset stays away, and the others need no file any more.
            for flags in (['--data-studio-assets-file', str(path)], []):
                a.stop()
                a.start(flags)
                assert names(a) == ['budget']
                send(a, 'GET', 'assets/sales/permissions', status=404)
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
    print('Data Studio search, trash, sharing, purge, restart and isolation passed.')


if __name__ == '__main__':
    main()
