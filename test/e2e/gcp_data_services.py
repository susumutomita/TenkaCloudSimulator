"""Firestore documents, Logging, Monitoring and Storage Transfer through the real binary.

The stock Google discovery client writes and reads each of them, before and
after a restart. No Google account or network is used.

    SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/gcp_data_services.py
"""
from datetime import datetime, timedelta, timezone
import io
import json
import tempfile
import time

import httplib2
from googleapiclient.discovery import build_from_document
from googleapiclient.discovery_cache import get_static_doc
from googleapiclient.errors import HttpError
from googleapiclient.http import MediaIoBaseUpload

from aws_catalog import BINARY, Team

METRIC = 'custom.googleapis.com/shop/orders'


def client(team, service, version, token):
    class Local(httplib2.Http):
        def request(self, uri, method='GET', body=None, headers=None, **more):
            assert uri.startswith(team.endpoint + '/'), 'the client left the simulator'
            return super().request(uri, method, body, {**(headers or {}), 'X-Simulator-Token': token}, **more)

    # The client library cannot name the root of the documents, which the REST
    # reference allows as the parent of a query.
    document = json.loads(get_static_doc(service, version).replace('/documents/[^/]+/.*$"', '/documents(/.*)?$"'))
    # The paths of Cloud Storage begin with the name of the service themselves.
    document['rootUrl'] = team.endpoint + '/_simulator/providers/gcp/' + ('' if service == 'storage' else service + '/')
    return build_from_document(document, http=Local(proxy_info=None, timeout=20))


def refused(status, reason, request):
    try:
        request.execute(num_retries=0)
    except HttpError as error:
        assert error.resp.status == status and reason in error.content.decode(), error.content
    else:
        raise AssertionError('not refused: ' + reason)


def stamp(minutes):
    return (datetime.now(timezone.utc) + timedelta(minutes=minutes)).isoformat(timespec='seconds').replace('+00:00', 'Z')


class Checks:
    def __init__(self, team, project, token):
        self.id, self.project = project, 'projects/' + project
        self.databases = client(team, 'firestore', 'v1', token).projects().databases()
        self.documents = self.databases.documents()
        self.database = self.project + '/databases/(default)'
        self.root = self.database + '/documents'
        self.logging = client(team, 'logging', 'v2', token)
        self.log = self.project + '/logs/shop'
        self.monitoring = client(team, 'monitoring', 'v3', token).projects()
        self.storage = client(team, 'storage', 'v1', token)
        self.transfer = client(team, 'storagetransfer', 'v1', token)

    def city(self, name, /, **fields):
        return {'update': {'name': f'{self.root}/cities/{name}', 'fields': fields}}

    def query(self, **query):
        return self.documents.runQuery(parent=self.root, body={'structuredQuery': {'from': [{'collectionId': 'cities'}], **query}})

    def large(self):
        """The names of the cities with more than a million people."""
        found = self.query(where={'fieldFilter': {'field': {'fieldPath': 'people'}, 'op': 'GREATER_THAN',
                                                  'value': {'integerValue': '1000000'}}}).execute()
        return [one['document']['name'].rsplit('/', 1)[1] for one in found if 'document' in one]

    def entries(self, text):
        found = self.logging.entries().list(body={'resourceNames': [self.project], 'orderBy': 'timestamp desc',
                                                  'filter': f'logName="{self.log}" AND {text}'}).execute()
        return [entry.get('textPayload') or entry['jsonPayload'] for entry in found.get('entries', [])]

    def series(self, **more):
        return self.monitoring.timeSeries().list(name=self.project, filter=f'metric.type = "{METRIC}"',
                                                 interval_startTime=stamp(-60), interval_endTime=stamp(1), **more)

    def point(self, value, minutes, shop='tokyo'):
        return {'metric': {'type': METRIC, 'labels': {'shop': shop}}, 'resource': {'type': 'global'},
                'points': [{'interval': {'endTime': stamp(minutes)}, 'value': value}]}

    def write_documents(self):
        refused(404, 'NOT_FOUND', self.documents.get(name=self.root + '/cities/SF'))
        self.databases.create(parent=self.project, databaseId='(default)', body={'locationId': 'nam5', 'type': 'FIRESTORE_NATIVE'}).execute()
        self.documents.commit(database=self.database, body={'writes': [
            self.city(name, people={'integerValue': str(people)}, name={'stringValue': name})
            for name, people in [('SF', 860_000), ('TOK', 9_000_000), ('BJ', 21_500_000)]]}).execute()
        made = self.documents.createDocument(parent=self.root + '/cities/SF', collectionId='landmarks', body={}).execute()
        assert self.documents.get(name=made['name']).execute() == made
        changed = self.documents.patch(name=self.root + '/cities/SF', updateMask_fieldPaths=['people', 'state'],
                                       body={'fields': {'people': {'integerValue': '870000'}, 'state': {'stringValue': 'CA'}}}).execute()
        assert set(changed['fields']) == {'people', 'state', 'name'}, changed
        assert self.large() == ['TOK', 'BJ']
        refused(400, 'requires an index', self.query(orderBy=[{'field': {'fieldPath': 'name'}}, {'field': {'fieldPath': 'people'}}]))
        total = self.documents.runAggregationQuery(parent=self.root, body={'structuredAggregationQuery': {
            'structuredQuery': {'from': [{'collectionId': 'cities'}]}, 'aggregations': [{'alias': 'n', 'count': {}}]}}).execute()
        assert total[0]['result']['aggregateFields'] == {'n': {'integerValue': '3'}}, total

        # Another writer changes what the first transaction has read.
        for other, status in [(True, 409), (False, None)]:
            begun = self.documents.beginTransaction(database=self.database, body={}).execute()['transaction']
            self.documents.get(name=self.root + '/cities/SF', transaction=begun).execute()
            if other:
                self.documents.patch(name=self.root + '/cities/SF', body={}).execute()
            commit = self.documents.commit(database=self.database, body={'transaction': begun, 'writes': [self.city('SF', people={'integerValue': '2000000'})]})
            if status:
                refused(status, 'ABORTED', commit)
            else:
                commit.execute()

    def write_entries(self):
        entries = [{'severity': severity, 'timestamp': stamp(-minutes), **payload} for minutes, severity, payload in [
            (3, 'INFO', {'textPayload': 'started'}), (2, 'ERROR', {'jsonPayload': {'order': 17, 'reason': 'no stock'}}), (1, 'CRITICAL', {'textPayload': 'stopped'})]]
        body = {'logName': self.log, 'resource': {'type': 'global'}, 'labels': {'app': 'shop'}, 'entries': entries}
        assert self.logging.entries().write(body=body).execute() == {}
        refused(400, 'logName', self.logging.entries().write(body={'entries': [{'textPayload': 'x', 'resource': {'type': 'global'}}]}))
        refused(400, 'INVALID_ARGUMENT', self.logging.entries().list(body={'resourceNames': [self.project], 'filter': 'severity >='}))

    def write_points(self):
        refused(404, 'NOT_FOUND', self.series())
        write = self.monitoring.timeSeries()
        assert write.create(name=self.project, body={'timeSeries': [self.point({'int64Value': '4'}, -20), self.point({'int64Value': '5'}, -20, 'osaka')]}).execute() == {}
        write.create(name=self.project, body={'timeSeries': [self.point({'int64Value': '10'}, -10)]}).execute()
        refused(400, 'CreateTimeSeriesSummary', write.create(name=self.project, body={'timeSeries': [self.point({'doubleValue': 1}, -5)]}))

    def objects(self, bucket):
        found = self.storage.objects().list(bucket=bucket).execute().get('items', [])
        return {one['name']: (one['size'], one['contentType'], one.get('metadata')) for one in found}

    def copy_objects(self):
        for bucket in ['transfer-source', 'transfer-sink']:
            self.storage.buckets().insert(project=self.id, body={'name': bucket}).execute()
        for name in ['logs/a', 'logs/b', 'other']:
            self.storage.objects().insert(bucket='transfer-source', body={'name': name, 'metadata': {'from': 'test'}},
                                          media_body=MediaIoBaseUpload(io.BytesIO(name.encode()), 'text/x-log')).execute()
        jobs, today = self.transfer.transferJobs(), datetime.now(timezone.utc)
        spec = {'gcsDataSource': {'bucketName': 'transfer-source'}, 'gcsDataSink': {'bucketName': 'transfer-sink', 'path': 'copy/'}, 'objectConditions': {'includePrefixes': ['logs/']}}
        refused(400, 'FAILED_PRECONDITION', jobs.create(body={'projectId': self.id, 'status': 'ENABLED', 'transferSpec': {**spec, 'gcsDataSink': {'bucketName': 'transfer-none'}}}))
        jobs.create(body={'name': 'transferJobs/daily', 'projectId': self.id, 'status': 'ENABLED', 'transferSpec': spec,
                          'schedule': {'scheduleStartDate': {'year': today.year, 'month': today.month, 'day': today.day}}}).execute()
        assert self.operations(1)[0]['metadata']['counters'] == {
            'objectsFoundFromSource': '2', 'bytesFoundFromSource': '12', 'objectsCopiedToSink': '2', 'bytesCopiedToSink': '12'}
        jobs.run(jobName='transferJobs/daily', body={'projectId': self.id}).execute()
        assert self.operations(2)[0]['metadata']['counters'] == {'objectsFromSourceSkippedBySync': '2', 'bytesFromSourceSkippedBySync': '12'}

    def operations(self, want):
        """The transfer operations, the latest first, once this many are done."""
        for _ in range(100):
            found = self.transfer.transferOperations().list(name='transferOperations', filter=json.dumps({'projectId': self.id})).execute().get('operations', [])
            if [one.get('done') for one in found] == [True] * want:
                assert all(one['metadata']['status'] == 'SUCCESS' for one in found), found
                return found
            time.sleep(0.1)
        raise AssertionError(found)

    def kept(self):
        """What is there after the writes, and after a restart."""
        assert self.large() == ['SF', 'TOK', 'BJ']
        assert self.entries('severity >= ERROR') == ['stopped', {'order': 17, 'reason': 'no stock'}]
        assert self.entries('jsonPayload.reason:"stock" AND labels.app="shop"') == [{'order': 17, 'reason': 'no stock'}]
        assert self.entries('severity = INFO') == ['started']
        assert self.logging.projects().logs().list(parent=self.project).execute()['logNames'] == [self.log]
        points = {one['metric']['labels']['shop']: [p['value']['int64Value'] for p in one['points']] for one in self.series().execute()['timeSeries']}
        assert points == {'tokyo': ['10', '4'], 'osaka': ['5']}, points
        total = self.series(aggregation_alignmentPeriod='7200s', aggregation_perSeriesAligner='ALIGN_SUM', aggregation_crossSeriesReducer='REDUCE_SUM').execute()
        assert [p['value'] for p in total['timeSeries'][0]['points']] == [{'int64Value': '19'}], total
        assert self.objects('transfer-sink') == {f'copy/logs/{name}': ('6', 'text/x-log', {'from': 'test'}) for name in 'ab'}
        assert len(self.operations(2)) == 2
        kinds = self.monitoring.metricDescriptors().list(name=self.project).execute()['metricDescriptors']
        assert [(d['type'], d['metricKind'], d['valueType']) for d in kinds] == [(METRIC, 'GAUGE', 'INT64')], kinds

    def everything(self):
        """A request of each kind, for an identity that may send none."""
        return [self.query(), self.documents.patch(name=self.root + '/cities/SF', body={}), self.documents.get(name=self.root + '/cities/none'),
                self.logging.entries().list(body={'resourceNames': [self.project]}), self.logging.entries().write(body={'logName': self.log, 'resource': {'type': 'global'}, 'entries': [{'textPayload': 'x'}]}),
                self.logging.projects().logs().delete(logName=self.log), self.series(), self.monitoring.metricDescriptors().delete(name=f'{self.project}/metricDescriptors/{METRIC}'),
                self.transfer.transferJobs().run(jobName='transferJobs/daily', body={'projectId': self.id}), self.transfer.transferJobs().list(filter=json.dumps({'projectId': self.id}))]

    def delete(self):
        self.databases.delete(name=self.database).execute()
        refused(404, 'NOT_FOUND', self.documents.get(name=self.root + '/cities/SF'))
        self.logging.projects().logs().delete(logName=self.log).execute()
        assert self.entries('severity >= DEFAULT') == []
        self.monitoring.metricDescriptors().delete(name=f'{self.project}/metricDescriptors/{METRIC}').execute()
        refused(404, 'NOT_FOUND', self.series())
        self.transfer.transferJobs().delete(jobName='transferJobs/daily', projectId=self.id).execute()
        assert self.transfer.transferJobs().list(filter=json.dumps({'projectId': self.id})).execute() == {}


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-gcp-data-') as work:
        team = Team(work)
        team.start()
        try:
            capabilities = team.control('GET', '/_simulator/v1/capabilities')
            project = capabilities['cloudStorage']['gcp']['project']
            for name in ['gcpFirestore', 'gcpLogging', 'gcpMonitoring', 'gcpStorageTransfer']:
                assert capabilities[name]['project'] == project and capabilities[name]['methods'], capabilities.get(name)
            checks = Checks(team, project, team.token)
            checks.write_documents()
            checks.write_entries()
            checks.write_points()
            checks.copy_objects()
            checks.kept()
            team.control('PUT', '/_simulator/v1/iam/principals/outsider/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
            outsider = team.control('POST', '/_simulator/v1/access', {'Principal': 'outsider'})['AccessToken']
            for request in Checks(team, project, outsider).everything():
                refused(403, 'PERMISSION_DENIED', request)
            for request in Checks(team, 'another-project', team.token).everything():
                refused(403, 'PERMISSION_DENIED', request)
            team.stop()
            team.start()
            checks = Checks(team, project, team.token)
            checks.kept()
            checks.delete()
        finally:
            if team.process:
                team.stop()
    print('Firestore documents, Logging, Monitoring and Storage Transfer passed with', BINARY.name)


if __name__ == '__main__':
    run()
