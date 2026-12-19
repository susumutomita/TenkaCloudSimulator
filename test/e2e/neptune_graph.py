"""Drive Amazon Neptune Analytics against the built binary: graph lifecycle, an
openCypher write and read, a point-in-time snapshot and restore, a refused
participant, the Cloudscape panel and a restart. Run by hand; no CI step runs it.
"""
import json
import os
import re
import tempfile
import time
from urllib.parse import urlsplit

from botocore.config import Config
from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team

NO_PREFIX = Config(inject_host_prefix=False)


def wait(read, status, seconds=15):
    deadline = time.monotonic() + seconds
    while True:
        current = read()['status']
        if current == status:
            return
        assert time.monotonic() < deadline, f'still {current}, expected {status}'
        time.sleep(0.25)


def rows(sdk, graph, text, **parameters):
    args = {'graphIdentifier': graph, 'language': 'OPEN_CYPHER', 'queryString': text}
    if parameters:
        args['parameters'] = parameters
    return json.loads(sdk.execute_query(**args)['payload'].read())['results']


def refused(call, code):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return error.response
    raise AssertionError('call was not refused')


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other:
        team, peer = Team(directory), Team(other)
        team.start()
        peer.start()
        try:
            sdk = team.client('neptune-graph', config=NO_PREFIX)
            graph = sdk.create_graph(graphName='e2e-social', provisionedMemory=16, deletionProtection=False, tags={'team': 'a'})
            gid = graph['id']
            assert graph['status'] == 'CREATING' and graph['replicaCount'] == 1 and 'endpoint' not in graph
            wait(lambda: sdk.get_graph(graphIdentifier=gid), 'AVAILABLE')
            assert rows(sdk, gid, "CREATE (a:Person {name: $name})-[:KNOWS {since: 2020}]->(b:Person {name: 'Bob'})", name='Ann') == []
            assert rows(sdk, gid, 'MATCH (a)-[k:KNOWS]->(b) RETURN a.name AS a, k.since AS since, b.name AS b') == [{'a': 'Ann', 'since': 2020, 'b': 'Bob'}]
            bad = refused(lambda: rows(sdk, gid, 'MERGE (n:Person)'), 'ValidationException')
            assert bad['ResponseMetadata']['HTTPStatusCode'] == 400
            # A participant without permissions is refused before anything is read or changed.
            team.control('PUT', '/_simulator/v1/iam/principals/graph-nobody/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = team.client('neptune-graph', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'graph-nobody'})['AccessToken'], config=NO_PREFIX)
            refused(lambda: rows(nobody, gid, 'MATCH (n) DETACH DELETE n'), 'AccessDeniedException')
            refused(lambda: nobody.delete_graph(graphIdentifier=gid, skipSnapshot=True), 'AccessDeniedException')
            assert len(rows(sdk, gid, 'MATCH (n:Person) RETURN n')) == 2
            # A snapshot is point in time; a restore copies it into a new graph.
            snap = sdk.create_graph_snapshot(graphIdentifier=gid, snapshotName='e2e-snap')
            assert sdk.get_graph(graphIdentifier=gid)['status'] == 'SNAPSHOTTING'
            rows(sdk, gid, "CREATE (:Person {name: 'Late'})")
            wait(lambda: sdk.get_graph_snapshot(snapshotIdentifier=snap['id']), 'AVAILABLE')
            copy = sdk.restore_graph_from_snapshot(snapshotIdentifier=snap['id'], graphName='e2e-copy', deletionProtection=False)
            wait(lambda: sdk.get_graph(graphIdentifier=copy['id']), 'AVAILABLE')
            assert rows(sdk, copy['id'], 'MATCH (n:Person) RETURN n.name AS name ORDER BY name') == [{'name': 'Ann'}, {'name': 'Bob'}]
            sdk.stop_graph(graphIdentifier=gid)
            wait(lambda: sdk.get_graph(graphIdentifier=gid), 'STOPPED')
            # Another team's process and database see nothing.
            assert peer.client('neptune-graph', config=NO_PREFIX).list_graphs()['graphs'] == []
            with sync_playwright() as pw, pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
                outside, errors = [], []

                def guard(route):
                    parts = urlsplit(route.request.url)
                    if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(parts.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(team.endpoint + '/_simulator/console/#/catalog')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Neptune Analytics')).click()
                expect(page.get_by_text('e2e-copy', exact=True)).to_be_visible()
                expect(page.get_by_text('STOPPED', exact=True)).to_be_visible()
                page.get_by_role('row', name=re.compile('e2e-copy')).get_by_role('radio').check()
                page.get_by_label('openCypher query').fill('MATCH (n:Person) RETURN n.name AS name ORDER BY name')
                page.get_by_role('button', name='Run query', exact=True).click()
                expect(page.get_by_role('cell', name='Ann', exact=True)).to_be_visible()
                expect(page.get_by_role('cell', name='Bob', exact=True)).to_be_visible()
                assert not outside and not errors, (outside, errors)
                ctx.close()
            team.stop()
            team.start()
            sdk = team.client('neptune-graph', config=NO_PREFIX)
            assert sdk.get_graph(graphIdentifier=gid)['status'] == 'STOPPED'
            assert rows(sdk, copy['id'], 'MATCH (n:Person) RETURN count(n) AS c') == [{'c': 2}]
            assert sdk.list_tags_for_resource(resourceArn=graph['arn'])['tags'] == {'team': 'a'}
            sdk.start_graph(graphIdentifier=gid)
            wait(lambda: sdk.get_graph(graphIdentifier=gid), 'AVAILABLE')
            assert rows(sdk, gid, 'MATCH (n:Person) RETURN count(n) AS c') == [{'c': 3}]
            for g in (gid, copy['id']):
                assert sdk.delete_graph(graphIdentifier=g, skipSnapshot=True)['status'] == 'DELETING'
            sdk.delete_graph_snapshot(snapshotIdentifier=snap['id'])
            assert sdk.list_graphs()['graphs'] == [] and sdk.list_graph_snapshots()['graphSnapshots'] == []
        finally:
            for t in (team, peer):
                if t.process is not None:
                    t.stop()
    print('Neptune Analytics lifecycle, openCypher write and read, snapshot and restore, denial, console query, restart and cleanup passed.')


if __name__ == '__main__':
    main()
