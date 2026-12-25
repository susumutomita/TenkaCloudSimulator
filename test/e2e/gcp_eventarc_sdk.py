"""Eventarc through official Google clients against two real binaries.

google-cloud-storage changes objects, and triggers made with
google-api-python-client and its pinned discovery documents deliver the events
to a workflow and to a function. A failed event is sent again after a restart.
Another identity and another team get nothing. No Google account, network or
billing.
"""
import json
import tempfile
import time

from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_appengine_sdk import gcs
from gcp_catalog_fixtures import client
from gcp_functions_sdk import refused, zipped

PROJECT = 'projects/tenkacloud-local/locations/'
PARENT = PROJECT + 'us'
REGION = PROJECT + 'us-central1'
TYPE = 'google.cloud.storage.object.v1.'
WORKFLOW = '''
main:
  params: [event]
  steps:
    - done:
        return: ${text.split(event.type, ".")[5] + " " + event.subject + " " + event.data.size + " " + event.bucket}
'''
FUNCTION = '''import functions_framework

@functions_framework.cloud_event
def seen(event):
    if event.data["name"] == "bad.txt" and %s:
        raise ValueError(event["subject"] + " " + event["type"])
'''


def api(team, name, token=None):
    return client(team, {'api': name}, token).projects().locations()


def trigger(kind, bucket, **members):
    return {'eventFilters': [{'attribute': 'type', 'value': kind}, {'attribute': 'bucket', 'value': bucket}],
            'destination': {'workflow': REGION + '/workflows/greet'}, **members}


def until(read, done, seconds=40):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        value = read()
        if done(value):
            return value
        time.sleep(0.2)
    raise AssertionError(value)


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-events-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-events-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            capability = a.control('GET', '/_simulator/v1/capabilities')['gcpEventarc']
            assert 'projects.locations.triggers.create' in capability['methods'] and TYPE + 'finalized' in capability['eventTypes'], capability
            triggers = api(a, 'eventarc.v1').triggers()
            gcs(a).create_bucket('uploads')
            gcs(a).create_bucket('sources')
            gcs(b).create_bucket('uploads')
            api(a, 'workflows.v1').workflows().create(parent=REGION, workflowId='greet', body={'sourceContents': WORKFLOW}).execute()

            # What cannot deliver anything is refused.
            assert refused(triggers.create(parent=PARENT, triggerId='x', body=trigger('google.cloud.pubsub.topic.v1.messagePublished', 'uploads')))[:2] == (400, 'INVALID_ARGUMENT')
            assert 'does not exist' in refused(triggers.create(parent=PARENT, triggerId='x', body=trigger(TYPE + 'finalized', 'missing')))[2]
            assert 'is in us' in refused(triggers.create(parent=REGION, triggerId='x', body=trigger(TYPE + 'finalized', 'uploads')))[2]
            assert refused(triggers.create(parent=PARENT, triggerId='x', body=trigger(TYPE + 'finalized', 'uploads', serviceAccount='x@example.com')))[0] == 400
            assert triggers.list(parent=PARENT).execute() == {}

            # Changes of objects start the workflow, and the ones of another bucket do not.
            for name, kind in (('made', 'finalized'), ('gone', 'deleted')):
                operation = triggers.create(parent=PARENT, triggerId=name, body=trigger(TYPE + kind, 'uploads')).execute()
                assert operation['done'] and operation['response']['name'] == f'{PARENT}/triggers/{name}', operation
            executions = client(a, {'api': 'workflowexecutions.v1'}).projects().locations().workflows().executions()

            def results():
                found = executions.list(parent=REGION + '/workflows/greet', view='FULL').execute().get('executions', [])
                return sorted(json.loads(x['result']) if x['state'] == 'SUCCEEDED' else x['state'] for x in found)

            gcs(a).bucket('uploads').blob('a/b c.txt').upload_from_string('one')
            gcs(a).bucket('sources').blob('other.txt').upload_from_string('one')
            gcs(a).bucket('uploads').blob('a/b c.txt').upload_from_string('three')
            want = ['deleted objects/a/b c.txt 3 uploads', 'finalized objects/a/b c.txt 3 uploads', 'finalized objects/a/b c.txt 5 uploads']
            until(results, lambda found: found == want)

            # A function has its trigger from the Cloud Functions API.
            functions = api(a, 'cloudfunctions.v2').functions()
            for name, broken in (('v1.zip', True), ('v2.zip', False)):
                gcs(a).bucket('sources').blob(name).upload_from_string(zipped(main_py=FUNCTION % broken), content_type='application/zip')
            build = {'runtime': 'python312', 'entryPoint': 'seen', 'source': {'storageSource': {'bucket': 'sources', 'object': 'v1.zip'}}}
            made = functions.create(parent=REGION, functionId='seen', body={'buildConfig': build, 'eventTrigger': {
                'triggerRegion': 'us', 'eventType': TYPE + 'finalized', 'eventFilters': [{'attribute': 'bucket', 'value': 'uploads'}], 'retryPolicy': 'RETRY_POLICY_RETRY'}}).execute()['response']
            own = made['eventTrigger']['trigger']
            assert triggers.get(name=own).execute()['destination'] == {'cloudFunction': made['name']}
            assert refused(triggers.delete(name=own))[:2] == (400, 'FAILED_PRECONDITION')
            gcs(a).bucket('uploads').blob('bad.txt').upload_from_string('x')
            failed = until(lambda: triggers.get(name=own).execute(), lambda t: 'conditions' in t)['conditions']['delivery']
            assert failed['code'] == 'UNKNOWN' and f'ValueError: objects/bad.txt {TYPE}finalized' in failed['message'] and 'delivered again' in failed['message'], failed

            # The failed event waits over a restart and reaches the corrected function.
            a.stop()
            a.start()
            build['source']['storageSource']['object'] = 'v2.zip'
            functions = api(a, 'cloudfunctions.v2').functions()  # The old client has a connection to the stopped process.
            functions.patch(name=made['name'], updateMask='buildConfig', body={'buildConfig': build}).execute()
            assert triggers.get(name=own).execute()['conditions']['delivery'] == failed
            until(lambda: triggers.get(name=own).execute(), lambda t: 'conditions' not in t)
            gcs(a).bucket('uploads').blob('after.txt').upload_from_string('x')
            want = sorted(want + ['finalized objects/bad.txt 1 uploads', 'finalized objects/after.txt 1 uploads'])
            until(results, lambda found: found == want)

            # Another identity and another team.
            a.control('PUT', '/_simulator/v1/iam/principals/gcp-outsider/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
            guest = a.control('POST', '/_simulator/v1/access', {'Principal': 'gcp-outsider'})['AccessToken']
            assert refused(api(a, 'eventarc.v1', guest).triggers().list(parent=PARENT))[:2] == (403, 'PERMISSION_DENIED')
            try:
                api(a, 'eventarc.v1', b.token).triggers().list(parent=PARENT).execute()
                raise AssertionError('the token of another team was accepted')
            except HttpError as error:
                assert error.resp.status == 401, error
            assert api(b, 'eventarc.v1').triggers().list(parent=PARENT).execute() == {}
            gcs(b).bucket('uploads').blob('theirs.txt').upload_from_string('x')

            # Without the triggers nothing starts.
            for name in ('made', 'gone'):
                triggers.delete(name=f'{PARENT}/triggers/{name}').execute()
            functions.delete(name=made['name']).execute()
            assert triggers.list(parent=PARENT).execute() == {}
            gcs(a).bucket('uploads').blob('late.txt').upload_from_string('x')
            time.sleep(2)
            assert results() == want, results()
            print('eventarc: workflow, function, retry over a restart, refusals and delete ok')
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()


if __name__ == '__main__':
    run()
