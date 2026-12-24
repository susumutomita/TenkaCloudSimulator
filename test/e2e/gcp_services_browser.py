"""Eleven Google Cloud services in a real browser and through the official client.

Two teams are two processes with their own database, access token and Google
Cloud project. For each service one team creates a resource with
google-api-python-client (plain HTTP where the pinned client lacks the
method), uses it, is refused in every documented way without a change of the
state, and finds it in the console at 1440 px and 390 px with the keyboard
alone. A second location and the other team never see it. Everything is still
there after a restart, a job that had not ended at the stop ends after it, and
the deletion leaves no row that the other database lacks.

    CHROMIUM_EXECUTABLE=... AXE_SCRIPT=... python test/e2e/gcp_services_browser.py [service ...]

A manual run of CI starts it with service_scripts.py; a pull request does not.
Without AXE_SCRIPT it skips the accessibility rules and says so. It uses no
Google account or network, and it does not compare the pages with an
authenticated screen of the Google Cloud console.
"""
import base64
import gzip
import json
import os
from pathlib import Path
import secrets
import sqlite3
import sys
import tempfile
import time
from urllib.parse import quote, urlsplit

from googleapiclient.discovery import build_from_document
from googleapiclient.errors import HttpError
from googleapiclient.http import HttpRequest
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team
from gcp_catalog_fixtures import TokenHttp, client
from geotiff import NIR, NODATA, RED, geotiff
from reflow import assert_reflow
from scalar_reference import Reference

ROOT = '/_simulator/providers/gcp/'
PATHS = {'bigquery.v2': 'bigquery/v2/', 'compute.v1': 'compute/compute/v1/'}
REGION, ZONE = 'us-central1', 'us-central1-a'
OTHER_REGION, OTHER_ZONE = 'europe-west1', 'us-central1-b'
AXE = Path(os.environ['AXE_SCRIPT']).read_text() if os.environ.get('AXE_SCRIPT') else ''


class Identity:
    """A caller of one team that names one project."""

    def __init__(self, team, project, token):
        self.team, self.project, self.token, self.built = team, project, token, {}

    def google(self, api):
        if api == 'earthengine.v1' and api not in self.built:  # The pinned client has no document of it. The simulator serves one to the owner.
            text = Identity(self.team, self.project, self.team.token).plain('GET', 'earthengine/$discovery/rest', decode=bytes.decode).execute()
            self.built[api] = build_from_document(text, http=TokenHttp(self.team, self.token))
        elif api not in self.built:
            self.built[api] = client(self.team, {'api': api, 'endpoint': ROOT + PATHS.get(api, api.split('.')[0] + '/')}, self.token)
        self.built[api].close()  # The simulator may have closed a connection that waited for the browser.
        return self.built[api]

    def plain(self, method, path, body=None, kind='application/json', decode=json.loads):
        """A request of the same class for what the client has no method for."""
        data = body if isinstance(body, bytes) or body is None else json.dumps(body)
        return HttpRequest(TokenHttp(self.team, self.token), lambda response, content: decode(content), self.team.endpoint + ROOT + path,
                           method=method, body=data, headers={'Content-Type': kind})

    def put_object(self, bucket, name, content):
        self.plain('POST', f'upload/storage/v1/b/{bucket}/o?uploadType=media&name={quote(name, safe="")}', content, 'text/plain').execute()

    def read_object(self, bucket, name):
        return self.plain('GET', f'storage/v1/b/{bucket}/o/{quote(name, safe="")}?alt=media', decode=bytes.decode).execute()

    def make_bucket(self, bucket):
        # The local Cloud Storage refuses alt=json, which google-api-python-client adds to every request.
        self.plain('POST', 'storage/v1/b?project=' + self.project, {'name': bucket}).execute()

    def drop_bucket(self, bucket):
        for item in self.plain('GET', f'storage/v1/b/{bucket}/o').execute().get('items', []):
            self.plain('DELETE', f'storage/v1/b/{bucket}/o/{quote(item["name"], safe="")}', decode=bytes).execute()
        self.plain('DELETE', f'storage/v1/b/{bucket}', decode=bytes).execute()


def until(read, done):
    """The first answer of read that satisfies done. The APIs have no request that waits."""
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        found = read()
        if done(found):
            return found
        time.sleep(0.1)
    raise AssertionError(f'still not done: {found}')


def refused(request, status, *words):
    try:
        answer = request.execute(num_retries=0)
    except HttpError as error:
        text = error.content.decode()
        assert error.resp.status == status and all(word in text for word in words), (request.method, request.uri, status, words, error.resp.status, text)
        return
    raise AssertionError(f'{request.method} {request.uri} was accepted: {answer}')


def waits(team, table, column, name):
    """Whether the database of a stopped team has a job that did not end."""
    with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as database:
        return database.execute(f'SELECT ended FROM {table} WHERE {column}=?', [name]).fetchall() == [('',)]


def every(answer, member):
    return {item.get('name') or item.get('id'): item for item in answer.get(member, [])}


ERROR = 'main :is([class*=awsui_type-error], .gcp-storage-error)'  # An error message of a page.


class Keys:
    """A page that is used without a mouse."""

    def __init__(self, page):
        self.page = page

    def reach(self, target):
        expect(target.first).to_be_enabled(timeout=15000)
        for _ in range(120):
            if target.evaluate_all('found => found.includes(document.activeElement)'):
                return
            self.page.keyboard.press('Tab')
        raise AssertionError(f'Tab does not reach {target}')

    def press(self, name):
        self.reach(self.page.get_by_role('button', name=name, exact=True))
        self.page.keyboard.press('Enter')

    def fill(self, label, value):
        self.reach(self.page.get_by_label(label, exact=True))
        self.page.keyboard.press('Control+A')
        self.page.keyboard.type(value)

    def choose(self, label, option):
        """An entry of a list, with the arrow keys."""
        field = self.page.get_by_label(label, exact=True)
        self.reach(field)
        native = field.evaluate('field => field.matches("select")')
        entries = field.locator('option') if native else self.page.locator('[role=listbox] [role=option]')
        if not native:  # A list of the design system opens first, at the chosen entry.
            self.page.keyboard.press('Enter')
            expect(entries.first).to_be_visible()
        steps = entries.evaluate_all("""(entries, text) => {
            const at = entries.findIndex(entry => entry.text === text || !('text' in entry) && entry.innerText.includes(text));
            return at - entries.findIndex(entry => entry.selected ?? entry.ariaSelected === 'true');
        }""", option)
        for _ in range(abs(steps)):
            self.page.keyboard.press('ArrowDown' if steps > 0 else 'ArrowUp')
        if not native:
            self.page.keyboard.press('Enter')
        expect(field.locator('option:checked') if native else field).to_have_text(option)

    def sees(self, text, exact=True):
        expect(self.page.locator('main').get_by_text(text, exact=exact).first).to_be_visible(timeout=15000)

    def sees_nothing(self, text):
        """An empty list that was read. A page whose list request failed also shows one, below the error."""
        self.sees(text)
        expect(self.page.locator(ERROR)).to_have_count(0)


class Service:
    """The steps of one service. Each takes the identity that acts."""
    nothing = None  # The text of the page of a team without a resource.
    kept = 0  # Resources that the API cannot delete.

    def prepare(self, me): pass
    def use(self, me): pass
    def elsewhere(self, me): """A second location does not have the resource, and the same name is free there."""
    def accept(self, me): """Work that is accepted right before the stop and cannot end before it."""
    def stopped(self, me): """The proof of that, from the database of the stopped process."""
    def settled(self, me): """The end of that work after the start."""
    def select(self, keys): pass
    def open(self, keys): """The main action of the page, twice repeatable."""
    def spoil(self, me): """A change by the API that the open page does not know."""
    def fail(self, keys): """A request of the page that is refused, and a part of the message that it then shows."""
    def finish(self, me, keys): """The deletion, in the page if it has one."""


class Batch(Service):
    issue, route, permission, shown, nothing = 319, 'gcp-batch', 'batch.jobs.create', 'nightly', 'No jobs in this location.'

    def jobs(self, me): return me.google('batch.v1').projects().locations().jobs()
    def parent(self, me, where=REGION): return f'projects/{me.project}/locations/{where}'

    def create(self, me, name='nightly', script='import os\nassert os.environ["BATCH_TASK_COUNT"] == "2"\n', where=REGION, **more):
        task = {'runnables': [{'script': {'text': '#!/usr/bin/env python3\n' + script}}], 'maxRunDuration': '30s', **more}
        return self.jobs(me).create(parent=self.parent(me, where), jobId=name, body={'taskGroups': [{'taskCount': '2', 'taskSpec': task}]})

    def read(self, me, name='nightly', where=REGION): return self.jobs(me).get(name=self.parent(me, where) + '/jobs/' + name)
    def tasks(self, me, name): return self.jobs(me).taskGroups().tasks().list(parent=f'{self.parent(me)}/jobs/{name}/taskGroups/group0').execute()['tasks']

    def refusals(self, me):
        yield self.create(me, 'other', maxRunDuration='soon'), 400, 'INVALID_ARGUMENT'
        yield self.create(me, 'other', runnables=[{'container': {'imageUri': 'busybox'}}]), 400, 'container'
        yield self.create(me), 409, 'ALREADY_EXISTS'
        yield self.read(me, 'missing'), 404, 'NOT_FOUND'
        yield self.jobs(me).delete(name=self.parent(me) + '/jobs/missing'), 404, 'NOT_FOUND'

    def ended(self, me, name):
        until(self.read(me, name).execute, lambda job: job['status']['state'] == 'SUCCEEDED')
        assert [task['status']['state'] for task in self.tasks(me, name)] == ['SUCCEEDED'] * 2

    def use(self, me): self.ended(me, 'nightly')

    def elsewhere(self, me):
        refused(self.read(me, where=OTHER_REGION), 404, 'NOT_FOUND')
        assert self.state(me, OTHER_REGION) == {}
        self.create(me, where=OTHER_REGION).execute()
        assert self.read(me, where=OTHER_REGION).execute()['uid'] != self.read(me).execute()['uid']
        self.jobs(me).delete(name=self.parent(me, OTHER_REGION) + '/jobs/nightly').execute()
        until(lambda: self.state(me, OTHER_REGION), lambda state: not state)

    def accept(self, me):
        # The first attempt of the first task never ends by itself, so only the stop and the retry after it can end the job.
        self.create(me, 'survivor', 'import os, time\nwhile os.environ["BATCH_TASK_INDEX"] == os.environ["BATCH_TASK_RETRY_ATTEMPT"] == "0":\n    time.sleep(0.1)\n', maxRetryCount=1).execute()
        until(lambda: self.tasks(me, 'survivor')[0], lambda task: task['status']['state'] == 'RUNNING')

    def stopped(self, me): assert waits(me.team, 'gcp_batch_jobs', 'id', 'survivor')

    def settled(self, me):
        self.ended(me, 'survivor')
        assert any('the simulator' in event['description'] and 'stopped' in event['description'] for event in self.tasks(me, 'survivor')[0]['status']['statusEvents'])

    def state(self, me, where=REGION): return every(self.jobs(me).list(parent=self.parent(me, where)).execute(), 'jobs')

    def open(self, keys):
        keys.choose('Location', OTHER_REGION)
        keys.sees_nothing(self.nothing)
        keys.choose('Location', REGION)
        keys.press('nightly')
        keys.sees('SUCCEEDED')
        keys.sees('Exit code of the last failure')

    def fail(self, keys):
        keys.press('Create job')
        keys.fill('Job name', 'nightly')
        keys.press('Create')
        return 'already exists'

    def finish(self, me, keys):
        for name in ('nightly', 'survivor'):
            keys.press(name)
            keys.press('Delete job')
            keys.press('Confirm deletion')
            expect(keys.page.get_by_role('button', name='Create job', exact=True)).to_be_enabled(timeout=15000)
        until(lambda: self.state(me), lambda state: not state)


class Lustre(Service):
    issue, route, permission, shown, nothing = 330, 'gcp-catalog', 'lustre.instances.create', 'scratch', 'No resources'

    def instances(self, me): return me.google('lustre.v1').projects().locations().instances()
    def parent(self, me, where=ZONE): return f'projects/{me.project}/locations/{where}'
    def prepare(self, me): me.google('compute.v1').networks().insert(project=me.project, body={'name': 'lustre', 'autoCreateSubnetworks': False}).execute()

    def create(self, me, name='scratch', capacity='9000', where=ZONE):
        return self.instances(me).create(parent=self.parent(me, where), instanceId=name, body={
            'filesystem': 'testfs', 'capacityGib': capacity, 'perUnitStorageThroughput': '1000', 'network': f'projects/{me.project}/global/networks/lustre'})

    def read(self, me, name='scratch', where=ZONE): return self.instances(me).get(name=self.parent(me, where) + '/instances/' + name)

    def refusals(self, me):
        yield self.create(me, 'other', '10000'), 400, 'INVALID_ARGUMENT'
        yield self.create(me), 409, 'ALREADY_EXISTS'
        yield self.read(me, 'missing'), 404, 'NOT_FOUND'
        yield self.instances(me).delete(name=self.parent(me) + '/instances/missing'), 404, 'NOT_FOUND'
        yield me.plain('POST', f'lustre/v1/{self.parent(me)}/instances/scratch:exportData', {}), 501, 'UNIMPLEMENTED'

    def operation(self, me):
        """The operation of the create. It waits, because there is no file system."""
        found = me.google('lustre.v1').projects().locations().operations().list(name=self.parent(me)).execute()['operations']
        return next(item for item in found if item['metadata']['verb'] == 'create')

    def use(self, me):
        assert self.operation(me)['done'] is False
        self.instances(me).patch(name=self.parent(me) + '/instances/scratch', updateMask='capacityGib', body={'capacityGib': '18000'}).execute()
        assert self.read(me).execute()['capacityGib'] == '18000' and self.read(me).execute()['state'] == 'CREATING'

    def elsewhere(self, me):
        refused(self.read(me, where=OTHER_ZONE), 404, 'NOT_FOUND')
        self.create(me, where=OTHER_ZONE).execute()
        assert [self.read(me, where=zone).execute()['capacityGib'] for zone in (ZONE, OTHER_ZONE)] == ['18000', '9000']
        self.instances(me).delete(name=self.parent(me, OTHER_ZONE) + '/instances/scratch').execute()
        assert self.state(me, OTHER_ZONE) == {}

    def settled(self, me): assert self.operation(me)['done'] is False
    def state(self, me, where=ZONE): return every(self.instances(me).list(parent=self.parent(me, where)).execute(), 'instances')

    def select(self, keys):
        keys.choose('API', 'Google Cloud Managed Lustre')
        keys.choose('Resource type', 'instances')
        keys.choose('Zone', ZONE)

    def open(self, keys):
        keys.choose('Zone', OTHER_ZONE)
        keys.sees_nothing(self.nothing)
        keys.choose('Zone', ZONE)
        keys.press('scratch')
        keys.sees('"state": "CREATING"', exact=False)

    def fail(self, keys):
        for label, value in (('instanceId', 'scratch'), ('filesystem', 'testfs'), ('capacityGib', '9000'), ('perUnitStorageThroughput (optional)', '1000'), ('network', 'projects/shop-team-a/global/networks/lustre')):
            keys.fill(label, value)
        keys.press('Create')
        return 'already exists'

    def finish(self, me, keys):
        keys.press('Delete scratch')
        keys.press('Confirm delete scratch')
        keys.sees('Resource deleted.')
        ended = self.operation(me)
        assert ended['done'] is True and ended['error']['code'] == 10, ended
        me.google('compute.v1').networks().delete(project=me.project, network='lustre').execute()


class Firebase(Service):
    issue, route, permission, shown, nothing = 334, 'gcp-firebase-storage', 'firebasestorage.buckets.addFirebase', 'photos', 'No bucket is linked.'

    def buckets(self, me): return me.google('firebasestorage.v1beta').projects().buckets()
    def prepare(self, me): me.make_bucket('photos')
    def create(self, me, name='photos', body=None): return self.buckets(me).addFirebase(bucket=f'projects/{me.project}/buckets/{name}', body=body or {})
    def read(self, me, name='photos'): return self.buckets(me).get(name=f'projects/{me.project}/buckets/{name}')

    def refusals(self, me):
        yield self.create(me, body={'name': 'x'}), 400, 'INVALID_ARGUMENT'
        yield self.create(me, 'missing'), 404, 'NOT_FOUND'
        yield self.buckets(me).removeFirebase(bucket=f'projects/{me.project}/buckets/missing', body={}), 404, 'NOT_FOUND'
        yield me.google('firebasestorage.v1beta').projects().getDefaultBucket(name=f'projects/{me.project}/defaultBucket'), 501, 'UNIMPLEMENTED'

    def use(self, me):
        # The API has no conflict: a second link of the same bucket keeps the first.
        held = self.state(me)
        assert self.create(me).execute() == self.read(me).execute() and self.state(me) == held
        me.put_object('photos', 'cat.txt', b'meow')
        me.make_bucket('albums')

    def state(self, me): return every(self.buckets(me).list(parent=f'projects/{me.project}').execute(), 'buckets')

    def open(self, keys):
        keys.press('Unlink photos')
        keys.press('Cancel')
        keys.press('Refresh')

    def spoil(self, me): me.drop_bucket('albums')

    def fail(self, keys):
        keys.press('Link bucket')
        return 'has no Cloud Storage bucket'

    def finish(self, me, keys):
        keys.press('Unlink photos')
        keys.press('Confirm unlink photos')
        keys.sees('Bucket photos unlinked.', exact=False)
        assert me.read_object('photos', 'cat.txt') == 'meow'
        me.drop_bucket('photos')


class Bigtable(Service):
    issue, route, permission, shown, nothing = 337, 'gcp-bigtable', 'bigtable.instances.create', 'metrics', 'No instances.'

    def instances(self, me): return me.google('bigtableadmin.v2').projects().instances()

    def create(self, me, name='metrics', nodes=1):
        return self.instances(me).create(parent='projects/' + me.project, body={'instanceId': name, 'instance': {'displayName': 'Metrics of the shop'},
                                         'clusters': {'metrics-1': {'location': f'projects/{me.project}/locations/{ZONE}', 'serveNodes': nodes}}})

    def read(self, me, name='metrics'): return self.instances(me).get(name=f'projects/{me.project}/instances/{name}')

    def row(self, me, action, table='daily', **body): return me.plain('POST', f'bigtable/v2/projects/{me.project}/instances/metrics/tables/{table}:{action}', body)

    def write(self, me, value, family='data'):
        encoded = {key: base64.b64encode(text.encode()).decode() for key, text in (('row', 'day#1'), ('column', 'sales'), ('value', value))}
        return self.row(me, 'mutateRow', rowKey=encoded['row'], mutations=[{'setCell': {
            'familyName': family, 'columnQualifier': encoded['column'], 'timestampMicros': '1000', 'value': encoded['value']}}])

    def cells(self, me):
        return [base64.b64decode(chunk['value']).decode() for part in self.row(me, 'readRows').execute() for chunk in part['chunks']]

    def refusals(self, me):
        yield self.create(me, 'other', 0), 400, 'INVALID_ARGUMENT'
        yield self.create(me), 409, 'ALREADY_EXISTS'
        yield self.read(me, 'missing'), 404, 'NOT_FOUND'
        yield self.row(me, 'readRows', 'absent'), 404, 'NOT_FOUND'
        yield self.write(me, '0', 'absent'), 404
        yield self.instances(me).delete(name=f'projects/{me.project}/instances/missing'), 404, 'NOT_FOUND'
        yield me.plain('POST', f'bigtableadmin/v2/projects/{me.project}/instances/metrics/clusters/metrics-1/backups?backupId=b', {}), 501, 'UNIMPLEMENTED'

    def use(self, me):
        self.instances(me).tables().create(parent=f'projects/{me.project}/instances/metrics', body={'tableId': 'daily', 'table': {'columnFamilies': {'data': {}}}}).execute()
        self.write(me, '41').execute()
        assert self.cells(me) == ['41']

    def state(self, me):
        found = every(self.instances(me).list(parent='projects/' + me.project).execute(), 'instances')
        if found:
            found['tables'] = self.instances(me).tables().list(parent=f'projects/{me.project}/instances/metrics').execute().get('tables', [])
            found['cells'] = self.cells(me) if found['tables'] else []
        return found

    def open(self, keys):
        keys.press('metrics')
        keys.press('daily')
        keys.sees('41')
        keys.fill('Row key prefix', 'day#')
        keys.press('Read rows')
        keys.sees('data:sales')

    def fail(self, keys):
        keys.press('Create instance')
        for label, value in (('Instance ID', 'metrics'), ('Display name', 'Metrics again'), ('Cluster ID', 'metrics-2')):
            keys.fill(label, value)
        keys.press('Create')
        return 'already exists'

    def finish(self, me, keys):
        keys.press('metrics')
        keys.press('daily')
        keys.fill('Row key', 'day#2')
        keys.fill('Column qualifier', 'sales')
        keys.fill('Value', '42')
        keys.press('Write cell')
        keys.sees('day#2')
        assert self.cells(me) == ['41', '42']
        keys.press('Back to the instance')
        keys.press('Delete instance')
        keys.press('Confirm deletion')
        keys.sees_nothing(self.nothing)


class CloudSQL(Service):
    issue, route, permission, shown, nothing = 341, 'gcp-cloudsql', 'cloudsql.instances.create', 'orders', 'No instances.'

    def __init__(self): self.password = secrets.token_urlsafe(16)
    def instances(self, me): return me.google('sqladmin.v1').instances()

    def create(self, me, name='orders', version='POSTGRES_15'):
        return self.instances(me).insert(project=me.project, body={'name': name, 'databaseVersion': version, 'region': REGION, 'settings': {'tier': 'db-custom-1-3840'}})

    def read(self, me, name='orders'): return self.instances(me).get(project=me.project, instance=name)

    def refusals(self, me):
        yield self.create(me, 'other', 'POSTGRES_0'), 400, 'invalid'
        yield self.create(me), 409, 'instanceAlreadyExists'
        yield self.read(me, 'missing'), 404, 'instanceDoesNotExist'
        yield self.instances(me).delete(project=me.project, instance='missing'), 404, 'instanceDoesNotExist'
        yield self.instances(me).restart(project=me.project, instance='orders'), 501

    def operations(self, me): return me.google('sqladmin.v1').operations().list(project=me.project, instance='orders').execute()['items']

    def use(self, me):
        sql = me.google('sqladmin.v1')
        sql.databases().insert(project=me.project, instance='orders', body={'name': 'shop'}).execute()
        sql.users().insert(project=me.project, instance='orders', body={'name': 'app', 'password': self.password}).execute()
        # There is no database server, so nothing may claim to have run.
        assert self.read(me).execute()['state'] == 'PENDING_CREATE'
        assert {item['status'] for item in self.operations(me)} == {'PENDING'}

    def state(self, me):
        found, sql = every(self.instances(me).list(project=me.project).execute(), 'items'), me.google('sqladmin.v1')
        if found:
            found['databases'] = sql.databases().list(project=me.project, instance='orders').execute().get('items', [])
            found['users'] = sql.users().list(project=me.project, instance='orders').execute().get('items', [])
        return found

    def open(self, keys):
        keys.press('orders')
        keys.sees('PENDING_CREATE')
        keys.sees('app')
        keys.press('Refresh')
        keys.sees('CREATE_USER')

    def fail(self, keys):
        keys.press('Create instance')
        keys.fill('Instance ID', 'orders')
        keys.press('Create')
        return 'already exists'

    def finish(self, me, keys):
        files = [path.read_bytes() for path in me.team.directory.glob('state.sqlite*')]
        assert files and not any(self.password.encode() in content for content in files), 'a password is stored'
        keys.press('orders')
        keys.press('Delete instance')
        keys.press('Confirm deletion')
        keys.sees_nothing(self.nothing)
        assert {item['status'] for item in self.operations(me)} == {'DONE'}


class MediaCDN(Service):
    issue, route, permission, shown, nothing = 360, 'gcp-media-cdn', 'networkservices.edgeCacheServices.create', 'cinema', 'No services.'

    def at(self, me, collection, rest=''): return f'networkservices/v1/projects/{me.project}/locations/global/{collection}{rest}'

    def prepare(self, me):
        me.make_bucket('films')
        me.put_object('films', 'vod/intro.txt', b'intro of the film')
        me.plain('POST', self.at(me, 'edgeCacheOrigins', '?edgeCacheOriginId=films'), {'originAddress': 'gs://films'}).execute()

    def create(self, me, name='cinema', origin='films'):
        return me.plain('POST', self.at(me, 'edgeCacheServices', '?edgeCacheServiceId=' + name), {'routing': {
            'hostRules': [{'hosts': ['media.example.com'], 'pathMatcher': 'all'}],
            'pathMatchers': [{'name': 'all', 'routeRules': [{'priority': '1', 'matchRules': [{'prefixMatch': '/'}], 'origin': origin,
                                                          'routeAction': {'cdnPolicy': {'cacheMode': 'FORCE_CACHE_ALL'}}}]}]}})

    def read(self, me, name='cinema'): return me.plain('GET', self.at(me, 'edgeCacheServices', '/' + name))

    def refusals(self, me):
        yield me.plain('POST', self.at(me, 'edgeCacheServices', '?edgeCacheServiceId=other'), {'routing': {}}), 400, 'INVALID_ARGUMENT'
        yield self.create(me, 'other', 'absent'), 404, 'edgeCacheOrigins/absent'
        yield self.create(me), 409, 'ALREADY_EXISTS'
        yield self.read(me, 'missing'), 404, 'NOT_FOUND'
        yield me.plain('DELETE', self.at(me, 'edgeCacheOrigins', '/films')), 400, 'FAILED_PRECONDITION'
        yield me.plain('GET', self.at(me, 'edgeCacheServices', '/cinema:getIamPolicy')), 501, 'UNIMPLEMENTED'

    def use(self, me):
        def send(path):
            http = TokenHttp(me.team, me.token)
            response, content = http.request(f'{me.team.endpoint}{ROOT}edgecache/cinema/media.example.com/{path}')
            return response.status, response.get('x-simulator-media-cdn-cache'), content
        assert send('vod/intro.txt') == (200, 'fetch, miss', b'intro of the film')
        assert send('vod/intro.txt') == (200, 'hit', b'intro of the film')
        assert send('vod/missing.txt')[0] == 404

    def state(self, me):
        return {name: item for collection in ('edgeCacheServices', 'edgeCacheOrigins') for name, item in every(me.plain('GET', self.at(me, collection)).execute(), collection).items()}

    def open(self, keys):
        keys.press('cinema')
        keys.fill('Path and query', '/vod/intro.txt')
        keys.press('Send')
        keys.sees('hit')

    def fail(self, keys):
        keys.fill('Origin name', 'films')
        keys.fill('Origin address', 'gs://films')
        keys.press('Create origin')
        return 'already exists'

    def finish(self, me, keys):
        for name, label in (('cinema', 'service'), ('films', 'origin')):
            keys.press(f'Delete {label} {name}')
            keys.press('Confirm deletion')
            keys.sees(f'No {label}s.')
        me.drop_bucket('films')


class PrivateServiceConnect(Service):
    issue, route, permission, shown, nothing = 366, 'gcp-catalog', 'compute.serviceAttachments.create', 'published', 'No resources'

    def steps(self, me):
        """The collections in the order of creation with their bodies."""
        region = {'region': REGION}
        yield 'networks', {}, {'name': 'producer', 'autoCreateSubnetworks': False}
        yield 'networks', {}, {'name': 'consumer', 'autoCreateSubnetworks': False}
        yield 'subnetworks', region, {'name': 'app', 'network': 'global/networks/producer', 'ipCidrRange': '10.0.0.0/24'}
        yield 'subnetworks', region, {'name': 'nat', 'network': 'global/networks/producer', 'ipCidrRange': '10.9.0.0/24', 'purpose': 'PRIVATE_SERVICE_CONNECT'}
        yield 'subnetworks', region, {'name': 'client', 'network': 'global/networks/consumer', 'ipCidrRange': '10.0.0.0/24'}
        yield 'healthChecks', {}, {'name': 'http', 'type': 'HTTP', 'httpHealthCheck': {'port': 80}}
        yield 'regionBackendServices', region, {'name': 'balancer', 'loadBalancingScheme': 'INTERNAL', 'healthChecks': ['global/healthChecks/http']}
        yield 'forwardingRules', region, {'name': 'balancer', 'loadBalancingScheme': 'INTERNAL', 'backendService': f'regions/{REGION}/backendServices/balancer',
                                          'subnetwork': f'regions/{REGION}/subnetworks/app', 'IPAddress': '10.0.0.10', 'ports': ['443']}

    def collection(self, me, name): return getattr(me.google('compute.v1'), name)()

    def prepare(self, me):
        for name, scope, body in self.steps(me):
            self.collection(me, name).insert(project=me.project, **scope, body=body).execute()

    def create(self, me, name='published', subnet='nat'):
        return self.collection(me, 'serviceAttachments').insert(project=me.project, region=REGION, body={
            'name': name, 'targetService': f'regions/{REGION}/forwardingRules/balancer', 'natSubnets': [f'regions/{REGION}/subnetworks/{subnet}'], 'connectionPreference': 'ACCEPT_MANUAL'})

    def read(self, me, name='published', where=REGION): return self.collection(me, 'serviceAttachments').get(project=me.project, region=where, serviceAttachment=name)

    def refusals(self, me):
        yield self.create(me, 'other', 'app'), 400
        yield self.create(me), 409, 'ALREADY_EXISTS'
        yield self.read(me, 'missing'), 404, 'NOT_FOUND'
        yield self.collection(me, 'forwardingRules').delete(project=me.project, region=REGION, forwardingRule='balancer'), 400
        yield self.collection(me, 'serviceAttachments').getIamPolicy(project=me.project, region=REGION, resource='published'), 501, 'UNIMPLEMENTED'

    def endpoint(self, me): return self.collection(me, 'forwardingRules').get(project=me.project, region=REGION, forwardingRule='endpoint').execute()

    def use(self, me):
        self.collection(me, 'forwardingRules').insert(project=me.project, region=REGION, body={
            'name': 'endpoint', 'network': 'global/networks/consumer', 'IPAddress': '10.0.0.5', 'target': f'regions/{REGION}/serviceAttachments/published'}).execute()
        assert self.endpoint(me)['pscConnectionStatus'] == 'PENDING'
        self.collection(me, 'serviceAttachments').patch(project=me.project, region=REGION, serviceAttachment='published', body={
            'consumerAcceptLists': [{'projectIdOrNum': me.project, 'connectionLimit': 1}], 'fingerprint': self.read(me).execute()['fingerprint']}).execute()
        assert self.endpoint(me)['pscConnectionStatus'] == 'ACCEPTED'

    def elsewhere(self, me):
        refused(self.read(me, where=OTHER_REGION), 404, 'NOT_FOUND')
        assert self.state(me, OTHER_REGION) == {}

    def state(self, me, where=REGION):
        return {name + '/' + key: item for name in ('serviceAttachments', 'forwardingRules')
                for key, item in every(self.collection(me, name).list(project=me.project, region=where).execute(), 'items').items()}

    def select(self, keys):
        keys.choose('API', 'Compute Engine')
        keys.choose('Resource type', 'serviceAttachments')
        keys.choose('Region', REGION)

    def open(self, keys):
        keys.choose('Region', OTHER_REGION)
        keys.sees_nothing(self.nothing)
        keys.choose('Region', REGION)
        keys.press('published')
        keys.sees('"status": "ACCEPTED"', exact=False)

    def fail(self, keys):
        keys.choose('Resource type', 'forwardingRules')
        keys.press('Delete balancer')
        keys.press('Confirm delete balancer')
        return 'serviceAttachments/published'

    def finish(self, me, keys):
        keys.press('Delete published')
        keys.press('Confirm delete published')
        keys.sees('Resource deleted.')
        assert self.endpoint(me)['pscConnectionStatus'] == 'CLOSED'
        singular = {'networks': 'network', 'subnetworks': 'subnetwork', 'healthChecks': 'healthCheck', 'regionBackendServices': 'backendService', 'forwardingRules': 'forwardingRule'}
        for name, scope, body in [('forwardingRules', {'region': REGION}, {'name': 'endpoint'}), *reversed(list(self.steps(me)))]:
            self.collection(me, name).delete(project=me.project, **scope, **{singular[name]: body['name']}).execute()


class Profiler(Service):
    issue, route, permission, shown, nothing = 375, 'gcp-profiler', 'cloudprofiler.profiles.create', 'checkout', 'No collected profiles.'
    kept = 2

    def profiles(self, me): return me.google('cloudprofiler.v2').projects().profiles()

    def create(self, me, location=1, kind='CPU'):
        # One sample of the function main in the wire format of pprof; only location 1 exists.
        text = b''.join(bytes([0x32, len(item)]) + item for item in (b'', b'cpu', b'nanoseconds', b'main'))
        raw = bytes([0x0a, 4, 8, 1, 16, 2, 0x12, 6, 0x0a, 1, location, 0x12, 1, 7, 0x22, 6, 8, 1, 0x22, 2, 8, 1, 0x2a, 4, 8, 1, 16, 3]) + text
        return self.profiles(me).createOffline(parent='projects/' + me.project, body={
            'profileType': kind, 'deployment': {'projectId': me.project, 'target': 'checkout'}, 'profileBytes': base64.b64encode(gzip.compress(raw, mtime=0)).decode()})

    def read(self, me): return None  # The API has no method to read one profile.

    def refusals(self, me):
        yield self.create(me, location=2), 400, 'INVALID_ARGUMENT'
        yield self.create(me, kind='COFFEE'), 400, 'INVALID_ARGUMENT'
        yield self.profiles(me).patch(name=f'projects/{me.project}/profiles/missing', updateMask='labels', body={'labels': {'a': 'b'}}), 404, 'NOT_FOUND'
        offline = next(name for name, profile in self.state(me).items() if profile['deployment']['target'] == 'checkout')
        yield self.profiles(me).patch(name=offline, updateMask='labels', body={'labels': {'a': 'b'}}), 400, 'FAILED_PRECONDITION'
        yield me.plain('DELETE', 'cloudprofiler/v2/' + offline), 501, 'UNIMPLEMENTED'

    def use(self, me):
        """The online mode of an agent: a session is granted once, and its profile arrives with patch."""
        body = {'profileType': ['WALL'], 'deployment': {'projectId': me.project, 'target': 'agent'}}
        session = self.profiles(me).create(parent='projects/' + me.project, body=body).execute()
        refused(self.profiles(me).create(parent='projects/' + me.project, body=body), 409, 'RetryInfo')
        assert len(self.state(me)) == 1, 'an open session is not a profile'
        sent = json.loads(self.create(me).body)['profileBytes']
        self.profiles(me).patch(name=session['name'], body={**session, 'profileBytes': sent}).execute()
        assert self.state(me)[session['name']]['profileBytes'] == sent

    def state(self, me): return every(self.profiles(me).list(parent='projects/' + me.project).execute(), 'profiles')

    def open(self, keys):
        keys.press('Refresh profiles')
        keys.sees('checkout')
        keys.sees('agent')

    def fail(self, keys):
        # The page only reads, and the simulator refuses no list of the owner. So the browser loses its connection.
        keys.page.context.set_offline(True)
        keys.press('Refresh profiles')
        keys.sees('No profiles loaded.')
        keys.page.context.set_offline(False)
        return 'Could not load profiles'

    def finish(self, me, keys):
        """Neither the API nor the page deletes a profile; it ends after 30 days."""


class BigQuery(Service):
    issue, route, permission, shown, nothing = 389, 'gcp-bigquery', 'bigquery.datasets.create', 'visits', 'No datasets.'

    def create(self, me, name='shop', location='US'):
        return me.google('bigquery.v2').datasets().insert(projectId=me.project, body={'datasetReference': {'datasetId': name}, 'location': location})

    def read(self, me, name='shop'): return me.google('bigquery.v2').datasets().get(projectId=me.project, datasetId=name)
    def query(self, me, text): return me.google('bigquery.v2').jobs().query(projectId=me.project, body={'query': text, 'useLegacySql': False})

    def refusals(self, me):
        yield self.create(me, 'bad-name'), 400, 'invalid'
        yield self.create(me), 409, 'duplicate'
        yield self.read(me, 'missing'), 404, 'notFound'
        yield self.query(me, 'SELECT * FROM shop.missing'), 404, 'notFound'
        yield self.query(me, 'DROP TABLE shop.visits'), 400, 'invalidQuery'
        yield self.query(me, 'SELECT * FROM `another-project.shop.visits`'), 403, 'accessDenied'

    def use(self, me):
        api = me.google('bigquery.v2')
        api.tables().insert(projectId=me.project, datasetId='shop', body={'tableReference': {'tableId': 'visits'}, 'schema': {
            'fields': [{'name': 'city', 'type': 'STRING'}, {'name': 'visitors', 'type': 'INTEGER'}]}}).execute()
        rows = [{'json': {'city': city, 'visitors': count}} for city, count in (('Tokyo', 3), ('Osaka', 5), ('Tokyo', 4))]
        answer = api.tabledata().insertAll(projectId=me.project, datasetId='shop', tableId='visits', body={'rows': rows}).execute()
        assert 'insertErrors' not in answer, answer
        reply = self.query(me, 'SELECT city, SUM(visitors) AS total FROM shop.visits GROUP BY city ORDER BY total DESC').execute()
        assert [[cell['v'] for cell in row['f']] for row in reply['rows']] == [['Tokyo', '7'], ['Osaka', '5']], reply
        again = api.jobs().getQueryResults(projectId=me.project, jobId=reply['jobReference']['jobId'], location=reply['jobReference'].get('location')).execute()
        assert again['rows'] == reply['rows']

    def state(self, me):
        api, found = me.google('bigquery.v2'), {}
        for item in api.datasets().list(projectId=me.project).execute().get('datasets', []):
            name = item['datasetReference']['datasetId']
            found[name] = item
            for table in api.tables().list(projectId=me.project, datasetId=name).execute().get('tables', []):
                key = table['tableReference']['tableId']
                found[name + '.' + key] = table, api.tabledata().list(projectId=me.project, datasetId=name, tableId=key).execute()['rows']
        return found

    def open(self, keys):
        keys.press('Query visits')
        keys.press('Run')
        keys.sees('Osaka')
        keys.press('visits')
        keys.sees('Field name')

    def fail(self, keys):
        keys.fill('GoogleSQL query', 'DROP TABLE shop.visits')
        keys.press('Run')
        return 'cannot begin with'

    def finish(self, me, keys):
        # The page only reads; the API deletes. A finished job stays in the history, as in BigQuery.
        refused(me.google('bigquery.v2').datasets().delete(projectId=me.project, datasetId='shop'), 400, 'resourceInUse')
        me.plain('DELETE', f'bigquery/v2/projects/{me.project}/datasets/shop?deleteContents=true', decode=bytes).execute()
        keys.press('Refresh')
        keys.sees_nothing(self.nothing)


class Dataflow(Service):
    issue, route, permission, shown, nothing = 395, 'gcp-dataflow', 'dataflow.jobs.create', 'count-words', 'No jobs in this location.'
    kept = 3

    def jobs(self, me): return me.google('dataflow.v1b3').projects().locations().jobs()

    def prepare(self, me):
        me.make_bucket('texts')
        me.put_object('texts', 'in/a.txt', b'the cat and the dog\n\nthe end\n')
        for part in range(16):  # The most that a job reads.
            me.put_object('texts', f'long/{part}.txt', b'a ' * (1 << 19))

    def create(self, me, name='count-words', output='counts', template='latest/Word_Count', where=REGION, texts='in'):
        return me.google('dataflow.v1b3').projects().locations().templates().launch(
            projectId=me.project, location=where, gcsPath='gs://dataflow-templates/' + template,
            body={'jobName': name, 'parameters': {'inputFile': f'gs://texts/{texts}/*.txt', 'output': 'gs://texts/' + output}})

    def read(self, me): return None  # A job has a generated ID, so no name is common to two teams.
    def named(self, me, name): return next((job for job in self.state(me).values() if job['name'] == name), None)

    def refusals(self, me):
        yield self.create(me, 'Not A Name'), 400, 'INVALID_ARGUMENT'
        yield self.create(me, 'other', template='latest/PubSub_to_BigQuery'), 400
        yield self.jobs(me).get(projectId=me.project, location=REGION, jobId='missing'), 404, 'NOT_FOUND'
        yield self.jobs(me).update(projectId=me.project, location=REGION, jobId=self.named(me, 'count-words')['id'],
                                   body={'requestedState': 'JOB_STATE_CANCELLED'}), 400, 'FAILED_PRECONDITION'
        yield self.jobs(me).create(projectId=me.project, location=REGION, body={'name': 'other'}), 501, 'UNIMPLEMENTED'

    def ended(self, me, name, output):
        until(lambda: self.named(me, name), lambda job: job['currentState'] == 'JOB_STATE_DONE')
        assert me.read_object('texts', output + '-00000-of-00001').splitlines() == ['and: 1', 'cat: 1', 'dog: 1', 'end: 1', 'the: 3']

    def use(self, me): self.ended(me, 'count-words', 'counts')

    def elsewhere(self, me):
        assert self.state(me, OTHER_REGION) == {}
        self.create(me, 'far-words', 'far', where=OTHER_REGION).execute()
        found, = self.state(me, OTHER_REGION)
        refused(self.jobs(me).get(projectId=me.project, location=REGION, jobId=found), 404, 'NOT_FOUND')

    def accept(self, me):
        # One job runs at a time, the oldest first. The survivor waits behind long jobs of the other location.
        for number in range(4):
            self.create(me, f'long-{number}', 'long', where=OTHER_REGION, texts='long').execute()
        self.create(me, 'survivor', 'later').execute()
        held = self.state(me)
        refused(self.create(me, 'survivor', 'later'), 409, 'ALREADY_EXISTS')
        assert self.state(me) == held, 'a conflict changed the state'

    def stopped(self, me): assert waits(me.team, 'gcp_dataflow_jobs', 'name', 'survivor')

    def settled(self, me):
        self.ended(me, 'survivor', 'later')
        assert {job['currentState'] for job in self.state(me, OTHER_REGION).values()} == {'JOB_STATE_DONE'}

    def state(self, me, where=REGION): return {job['id']: job for job in self.jobs(me).list(projectId=me.project, location=where).execute().get('jobs', [])}

    def open(self, keys):
        keys.choose('Regional endpoint', OTHER_REGION)
        keys.sees('far-words')
        expect(keys.page.get_by_text('count-words', exact=True)).to_have_count(0)
        keys.choose('Regional endpoint', REGION)
        keys.press('count-words')
        keys.sees('DONE')
        keys.sees('emptyLines', exact=False)

    def fail(self, keys):
        keys.press('Create job from template')
        keys.fill('Job name', 'without-input')
        keys.fill('Input files in Cloud Storage', 'texts')
        keys.press('Run job')
        return 'inputFile'

    def finish(self, me, keys):
        keys.press('Create job from template')
        keys.fill('Job name', 'from-the-page')
        keys.fill('Input files in Cloud Storage', 'gs://texts/in/*.txt')
        keys.fill('Output prefix in Cloud Storage', 'gs://texts/page')
        keys.press('Run job')
        keys.sees('Job messages')
        self.ended(me, 'from-the-page', 'page')
        keys.press('Refresh')
        keys.sees('DONE')
        me.drop_bucket('texts')


class EarthEngine(Service):
    issue, route, permission, shown, nothing = 398, 'gcp-earth-engine', 'earthengine.imports.create', 'field', 'This folder has no assets.'

    def api(self, me): return me.google('earthengine.v1').projects()
    def name(self, me, path=''): return f'projects/{me.project}/assets/{path}'

    def prepare(self, me):
        me.make_bucket('scenes')
        me.put_object('scenes', 'field.tif', geotiff())
        me.put_object('scenes', 'notes.tif', b'not an image')

    def create(self, me, path='field', source='field.tif'):
        return self.api(me).image().import_(project='projects/' + me.project, body={'imageManifest': {
            'name': self.name(me, path), 'tilesets': [{'id': 't', 'sources': [{'uris': ['gs://scenes/' + source]}]}],
            'bands': [{'id': band, 'tilesetId': 't', 'tilesetBandIndex': index} for index, band in enumerate(('NIR', 'RED'))]}})

    def read(self, me, path='field'): return self.api(me).assets().get(name=self.name(me, path))

    def compute(self, me, function, **arguments):
        call = lambda name, **given: {'functionInvocationValue': {'functionName': name, 'arguments': given}}  # noqa: E731
        image = call('Image.load', id={'constantValue': self.name(me, 'field')})
        return self.api(me).value().compute(project='projects/' + me.project, body={'expression': {'result': 'r', 'values': {'r': call(
            'Image.reduceRegion', image=call(function, input=image, **{key: {'constantValue': value} for key, value in arguments.items()}), reducer=call('Reducer.mean'))}}})

    def operations(self, me): return self.api(me).operations().list(name='projects/' + me.project).execute()['operations']

    def refusals(self, me):
        held = self.operations(me)
        yield self.create(me, 'not a name'), 400, 'INVALID_ARGUMENT'
        yield self.create(me), 409, 'ALREADY_EXISTS'
        yield self.create(me, 'missing/field'), 404, 'NOT_FOUND'
        yield self.read(me, 'missing'), 404, 'NOT_FOUND'
        yield self.api(me).assets().delete(name=self.name(me, 'missing')), 404, 'NOT_FOUND'
        yield self.api(me).assets().delete(name=self.name(me, 'farm')), 400, 'FAILED_PRECONDITION'
        yield self.compute(me, 'Image.focal_mean'), 501, 'Image.focal_mean'
        yield me.plain('POST', f'earthengine/v1/projects/{me.project}/image:export', {}), 501, 'UNIMPLEMENTED'
        assert self.operations(me) == held, 'a refused import left an operation'

    def use(self, me):
        self.api(me).assets().create(parent='projects/' + me.project, assetId='farm', body={'type': 'FOLDER'}).execute()
        self.create(me, 'farm/plot').execute()
        # A file that cannot be read makes the operation fail, and no asset is stored.
        held, failed = self.state(me), self.create(me, 'farm/broken', 'notes.tif').execute()
        assert failed['metadata']['state'] == 'FAILED' and 'notes.tif' in failed['error']['message'], failed
        assert self.state(me) == held
        assert [item['metadata']['state'] for item in self.operations(me)] == ['FAILED', 'SUCCEEDED', 'SUCCEEDED']
        assert self.operations(me)[0] == failed
        index = [(nir - red) / (nir + red) for nir, red in zip(NIR, RED) if nir != NODATA]
        assert abs(held['mean'] - sum(index) / len(index)) < 1e-6, held['mean']

    def state(self, me):
        found = {}
        for item in self.api(me).assets().listAssets(parent=self.name(me)).execute()['assets']:
            found[item['name']] = self.api(me).assets().get(name=item['name']).execute()
            if item['type'] == 'FOLDER':
                found.update(every(self.api(me).assets().listAssets(parent=item['name']).execute(), 'assets'))
        if self.name(me, 'field') in found:
            found['mean'] = self.compute(me, 'Image.normalizedDifference', bandNames=['NIR', 'RED']).execute()['result']['nd']
        return found

    def open(self, keys):
        keys.press('field')
        keys.sees('EPSG:32654')
        keys.choose('Band', 'RED')
        keys.press('Read band')
        keys.sees(str(sum(RED)))
        keys.press('Compute normalized difference')
        keys.sees('(NIR − RED) / (NIR + RED)')

    def load(self, keys, name, source):
        for label, value in (('Name', name), ('GeoTIFF object in Cloud Storage', 'gs://scenes/' + source), ('Band names (optional)', 'NIR, RED')):
            keys.fill(label, value)
        keys.press('Import image')

    def fail(self, keys):
        keys.press('Import image')
        self.load(keys, 'broken', 'notes.tif')
        keys.sees('cannot read gs://scenes/notes.tif', exact=False)
        self.load(keys, 'field', 'field.tif')
        return 'already exists'

    def finish(self, me, keys):
        keys.press('farm')
        keys.press('Import image')
        self.load(keys, 'from-the-page', 'field.tif')
        keys.sees('EPSG:32654')
        made, model = (self.read(me, path).execute() for path in ('farm/from-the-page', 'field'))
        assert made['bands'] == model['bands']
        image = 'Delete image', 'Confirm deletion'
        for name in (*image, 'plot', *image, 'Delete folder', 'Confirm deletion', 'field', *image):
            keys.press(name)
        keys.sees_nothing(self.nothing)
        me.drop_bucket('scenes')


SERVICES = {kind.__name__.lower(): kind for kind in (Batch, Lustre, Firebase, Bigtable, CloudSQL, MediaCDN, PrivateServiceConnect, Profiler, BigQuery, Dataflow, EarthEngine)}
# What a deletion keeps by design: finished operations, jobs and profiles.
RECORDS = ('_operations', 'gcp_bigquery_jobs', 'gcp_dataflow_jobs', 'gcp_profiler_profiles')


def pages(reference, team, outside, errors):
    """New pages of one signed-in browser that can reach only their own team.

    A request of a page goes on only while the script waits for the page. So a
    step waits for the answer in the page before it asks the API for the result.
    """
    def local_only(route):
        target = urlsplit(route.request.url)
        if target.scheme in ('http', 'https') and target.netloc != urlsplit(team.endpoint).netloc:
            outside.append(target.netloc)
            return route.abort()
        return route.continue_()

    reference.context.route('**/*', local_only)

    def visit(service, width):
        page = reference.context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.set_viewport_size({'width': width, 'height': 960})
        page.goto(f'{team.endpoint}/_simulator/console/#/{service.route}')
        expect(page.get_by_text(team.flags[1], exact=True).first).to_be_visible(timeout=15000)
        service.select(Keys(page))
        return page
    return visit


def fits(page):
    assert_reflow(page)
    if AXE:
        page.evaluate(AXE)
        found = page.evaluate("async () => (await axe.run(document, {runOnly: {type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']}})).violations")
        assert not found, [(item['id'], [node['target'] for node in item['nodes']][:3]) for item in found]


def counts(team):
    with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as database:
        names = [name for name, in database.execute("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'gcp%'")]
        return {name: database.execute(f'SELECT COUNT(*) FROM "{name}"').fetchone()[0] for name in names}


def main(selected):
    services = [SERVICES[name]() for name in selected or SERVICES]
    with tempfile.TemporaryDirectory(prefix='tcsim-gcp-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-gcp-b-') as b_dir, sync_playwright() as playwright:
        a, b, outside, errors = Team(a_dir), Team(b_dir), [], []
        for team, project, number in ((a, 'shop-team-a', '111111111111'), (b, 'shop-team-b', '222222222222')):
            team.flags = ['--gcp-project', project, '--gcp-project-number', number]
            team.start([*team.flags, '--enable-firebase-storage'])
        try:
            a.control('PUT', '/_simulator/v1/iam/principals/outsider/policy', {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
            token = a.control('POST', '/_simulator/v1/access', {'Principal': 'outsider'})['AccessToken']
            assert len({a.token, b.token, token}) == 3
            owner, outsider = Identity(a, 'shop-team-a', a.token), Identity(a, 'shop-team-a', token)
            peer, stranger = Identity(b, 'shop-team-b', b.token), Identity(b, 'shop-team-a', b.token)
            before, found = {}, []

            def api(service):
                # Nothing exists yet, and the refusal does not tell.
                refused(service.create(outsider), 403, service.permission)
                if request := service.read(outsider):
                    refused(request, 403)
                service.prepare(owner)
                empty = service.state(owner)
                refused(service.create(outsider), 403, service.permission)
                assert service.state(owner) == empty, 'a refused request changed the state'
                service.create(owner).execute(num_retries=0)
                created = service.state(owner)
                assert len(created) > len(empty)
                service.use(owner)  # It waits for the end of the work, so the state no longer changes by itself.
                before[service] = service.state(owner)
                for request, *expected in service.refusals(owner):
                    refused(request, *expected)
                    assert service.state(owner) == before[service], (request.uri, 'a refused request changed the state')
                service.elsewhere(owner)
                assert service.state(owner) == before[service], 'a second location changed the state of the first'
                assert service.state(peer) == {}, 'the other team sees the resource'
                if request := service.read(peer):
                    refused(request, 404)
                refused(service.create(stranger), 403, service.permission)
                assert service.state(peer) == {}

            def console(service, mine, other):
                for width in (1440, 390):
                    page = mine(service, width)
                    expect(page.locator('main').get_by_text(service.shown, exact=True).first).to_be_visible(timeout=15000)
                    fits(page)
                    service.open(Keys(page))
                    fits(page)
                    page.close()
                    page = other(service, width)
                    Keys(page).sees_nothing(service.nothing)
                    assert page.get_by_text(service.shown, exact=True).count() == 0, 'the page of the other team shows the resource'
                    fits(page)
                    page.close()
                page = mine(service, 390)
                expect(page.locator('main').get_by_text(service.shown, exact=True).first).to_be_visible(timeout=15000)
                service.spoil(owner)
                held = service.state(owner)
                if message := service.fail(Keys(page)):
                    Keys(page).sees(message, exact=False)
                    expect(page.locator(ERROR)).not_to_have_count(0)
                    fits(page)
                    assert service.state(owner) == held, 'a refused request of the page changed the state'
                page.close()

            def restarted(service, mine):
                service.settled(owner)
                now = service.state(owner)
                assert {name: now.get(name) for name in before[service]} == before[service], 'a restart changed the state'
                page = mine(service, 390)
                service.finish(owner, Keys(page))
                fits(page)
                page.close()
                left = service.state(owner)
                assert len(left) == service.kept, left
                assert service.state(peer) == {}

            def each(step, *arguments):
                """Collects the failures of all services, so that one does not hide another."""
                for service in list(services):
                    try:
                        step(service, *arguments)
                    except Exception as failure:  # noqa: BLE001 - reported below, never swallowed
                        found.append(f'{type(service).__name__} {step.__name__}: {type(failure).__name__}: {str(failure)[:2400]}')
                        services.remove(service)

            each(api)
            with Reference(a, playwright) as first, Reference(b, playwright) as second:
                each(console, pages(first, a, outside, errors), pages(second, b, outside, errors))
            for service in services:
                service.accept(owner)
            for team in (a, b):
                team.stop()
            for service in services:
                service.stopped(owner)
            for team in (a, b):
                team.start(team.flags)
            with Reference(a, playwright) as first:
                each(restarted, pages(first, a, outside, errors))
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
        mine, theirs = counts(a), counts(b)
        rest = {name: (count, theirs.get(name, 0)) for name, count in mine.items() if count != theirs.get(name, 0)}
        assert not found, '\n'.join(found)
        assert not outside and not errors, (outside, errors)
        unexpected = {name: count for name, count in rest.items() if not name.endswith(RECORDS)}
        assert not unexpected, ('rows left after the deletion', unexpected)
    print('Google Cloud services passed in two teams:', ', '.join(f'#{service.issue} {type(service).__name__}' for service in services),
          '| accessibility rules', 'checked' if AXE else 'SKIPPED: AXE_SCRIPT is not set', '| kept records:', rest)


if __name__ == '__main__':
    main(sys.argv[1:])
