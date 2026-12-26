"""Cloud Run functions through official Google clients against two real binaries.

google-cloud-storage uploads the source, google-api-python-client with its
pinned discovery document deploys it, and requests run it in the built-in
interpreter. A function survives a restart and the loss of its object. Another
identity and another team cannot call it. No Google account, network or billing.
"""
import io
import json
import tempfile
import urllib.error
import urllib.request
import zipfile

from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_appengine_sdk import gcs
from gcp_catalog_fixtures import client

PARENT = 'projects/tenkacloud-local/locations/us-central1'
SOURCE = '''import os
import functions_framework
from flask import abort, jsonify
from markupsafe import escape

@functions_framework.http
def order(request):
    if request.method != "POST":
        abort(405, "Send the order with POST.")
    items = request.get_json()["items"]
    return jsonify(total=sum(i["price"] * i["count"] for i in items), shop=os.environ["SHOP"], note=escape(request.args.get("note", "")), path=request.path), 201

@functions_framework.cloud_event
def seen(event):
    print(event["type"], event.data)
    if event.data["bucket"] != "sources":
        raise ValueError("another bucket")
'''


def zipped(**files):
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, 'w') as archive:
        for name, content in files.items():
            archive.writestr(name.replace('_', '.'), content)
    return buffer.getvalue()


def refused(request):
    try:
        request.execute(num_retries=0)
    except HttpError as error:
        reply = json.loads(error.content)['error']
        return reply['code'], reply['status'], reply['message']
    raise AssertionError('the call succeeded')


def functions(team, token=None):
    return client(team, {'api': 'cloudfunctions.v2'}, token).projects().locations().functions()


def spec(name, entry, **service):
    return {'buildConfig': {'runtime': 'python312', 'entryPoint': entry, 'source': {'storageSource': {'bucket': 'sources', 'object': name}}}, 'serviceConfig': service}


def call(team, url, body=None, token=None, **headers):
    assert url.startswith('https://'), url
    data = None if body is None else json.dumps(body).encode()
    request = urllib.request.Request(team.endpoint + '/_simulator/providers/gcp/cloudfunctions/' + url[8:], data=data,
                                     headers={'X-Simulator-Token': token or team.token, 'Content-Type': 'application/json', **headers})
    try:
        with urllib.request.urlopen(request, timeout=90) as response:
            return response.status, response.read().decode()
    except urllib.error.HTTPError as error:
        return error.code, error.read().decode()


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-gcf-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-gcf-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            capability = a.control('GET', '/_simulator/v1/capabilities')['gcpCloudFunctions']
            assert 'projects.locations.functions.create' in capability['methods'], capability
            bucket = gcs(a).create_bucket('sources')
            bucket.blob('v1.zip').upload_from_string(zipped(main_py=SOURCE, requirements_txt='functions-framework==3.*\n'), content_type='application/zip')
            bucket.blob('bad.zip').upload_from_string(zipped(main_py='import requests\n'), content_type='application/zip')

            # A source that Python cannot load is refused, and nothing is stored.
            code, status, message = refused(functions(a).create(parent=PARENT, functionId='broken', body=spec('bad.zip', 'x')))
            assert (code, status) == (400, 'INVALID_ARGUMENT') and 'ModuleNotFoundError' in message, message
            assert refused(functions(a).create(parent=PARENT, functionId='other', body=spec('v1.zip', 'order', serviceAccountEmail='x@example.com')))[0] == 400
            operation = functions(a).create(parent=PARENT, functionId='order', body=spec('v1.zip', 'order', environmentVariables={'SHOP': 'north'})).execute()
            made = operation['response']
            assert operation['done'] and made['state'] == 'ACTIVE' and made['serviceConfig']['uri'] == made['url'], operation
            assert [f['name'] for f in functions(a).list(parent=PARENT).execute()['functions']] == [made['name']]

            # Requests run the function, also after a restart and without the object.
            order = {'items': [{'price': 10, 'count': 2}, {'price': 5, 'count': 1}]}
            want = (201, {'total': 25, 'shop': 'north', 'note': '&lt;b&gt;', 'path': '/a/b'})
            code, body = call(a, made['url'] + '/a/b?note=%3Cb%3E', order)
            assert (code, json.loads(body)) == want, (code, body)
            assert call(a, made['url'])[0] == 405
            code, body = call(a, made['url'], {})
            assert code == 500 and body.startswith('KeyError'), (code, body)
            bucket.blob('v1.zip').delete()
            a.stop()
            a.start()
            code, body = call(a, made['url'] + '/a/b?note=%3Cb%3E', order)
            assert (code, json.loads(body)) == want, (code, body)

            # Other settings make another revision.
            changed = functions(a).patch(name=made['name'], updateMask='serviceConfig.environmentVariables', body={'serviceConfig': {'environmentVariables': {'SHOP': 'south'}}}).execute()
            assert changed['response']['serviceConfig']['revision'].startswith('order-00002-'), changed
            assert json.loads(call(a, made['url'], order)[1])['shop'] == 'south'

            # A function of events takes a CloudEvent.
            gcs(a).bucket('sources').blob('v2.zip').upload_from_string(zipped(main_py=SOURCE), content_type='application/zip')
            events = functions(a).create(parent=PARENT, functionId='seen', body=spec('v2.zip', 'seen')).execute()['response']
            binary = {'ce-id': '1', 'ce-type': 'google.cloud.storage.object.v1.finalized', 'ce-source': '//storage.googleapis.com/projects/_/buckets/sources', 'ce-specversion': '1.0'}
            assert call(a, events['url'], {'bucket': 'sources'}, **binary)[0] == 200
            assert call(a, events['url'], {'bucket': 'others'}, **binary) == (500, 'ValueError: another bucket\n')
            assert call(a, events['url'], {'bucket': 'sources'})[0] == 400

            # Another identity and another team.
            a.control('PUT', '/_simulator/v1/iam/principals/gcp-outsider/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
            guest = a.control('POST', '/_simulator/v1/access', {'Principal': 'gcp-outsider'})['AccessToken']
            assert refused(functions(a, guest).list(parent=PARENT))[:2] == (403, 'PERMISSION_DENIED')
            assert call(a, made['url'], order, token=guest)[0] == 403
            assert call(a, made['url'], order, token=b.token)[0] == 401
            assert call(b, made['url'], order)[0] == 404
            assert functions(b).list(parent=PARENT).execute() == {}

            # What a delete leaves.
            for name in (made['name'], events['name']):
                functions(a).delete(name=name).execute()
            a.stop()
            a.start()
            assert functions(a).list(parent=PARENT).execute() == {} and call(a, made['url'], order)[0] == 404
            print('functions: deploy, call, restart, revise, events, refusals and delete ok')
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()


if __name__ == '__main__':
    run()
