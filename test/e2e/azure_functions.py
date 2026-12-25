"""Azure Functions: function apps through azure-mgmt-web, and their two hosts over HTTP.

The built simulator runs the deployed Python code itself. Each part is called on
the real binary: the normal use, the refusals, a restart, a second team, and the
deletion of an app. The state of an app is read through the official client.
"""
from base64 import b64decode, b64encode
from contextlib import closing
from io import BytesIO
import sqlite3
import time
from xml.etree import ElementTree
from zipfile import ZipFile

import requests

from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider, refused, teams

APP = 'app-1'
HOST = '{"version": "2.0", "extensionBundle": {"id": "Microsoft.Azure.Functions.ExtensionBundle", "version": "[4.*, 5.0.0)"}}'
SITE = {'location': 'eastus', 'kind': 'functionapp,linux', 'properties': {'siteConfig': {'linuxFxVersion': 'Python|3.12', 'appSettings': [{'name': 'COLOR', 'value': 'red'}]}}}
CODE = '''
import json
import logging
import os

import azure.functions as func

from shared.words import greet

app = func.FunctionApp(http_auth_level=func.AuthLevel.ANONYMOUS)


@app.route(route="hello/{name?}", methods=["GET", "POST"])
def hello(req: func.HttpRequest, context: func.Context) -> func.HttpResponse:
    logging.info("hello %s", context.function_name)
    if req.method == "POST":
        return func.HttpResponse(json.dumps({"given": req.get_json(), "color": os.environ["COLOR"]}), status_code=201, mimetype="application/json")
    return func.HttpResponse(greet(req.route_params.get("name")))


@app.route(route="outside")
def outside(req: func.HttpRequest) -> str:
    seen = []
    for name, attempt in {
        "files": lambda: open("/etc/passwd").read(),
        "processes": lambda: __import__("subprocess").run(["id"]),
        "network": lambda: __import__("socket").create_connection(("127.0.0.1", 80), 1),
        "environment": lambda: os.environ["PATH"],
    }.items():
        try:
            attempt()
        except Exception:
            continue
        seen.append(name)
    return "nothing" if not seen else "reached " + ", ".join(seen)


@app.route()
def fails(req: func.HttpRequest) -> str:
    raise RuntimeError("on purpose")


@app.route()
def slow(req: func.HttpRequest) -> str:
    while True:
        pass
'''
BACKGROUND = '''
import logging

import azure.functions as func

app = func.FunctionApp()


@app.schedule(arg_name="timer", schedule="*/2 * * * * *")
@app.queue_output(arg_name="out", queue_name="work", connection="AzureWebJobsStorage")
def tick(timer: func.TimerRequest, out: func.Out[str]) -> None:
    logging.info("the timer fired")
    out.set("from the timer")


@app.queue_trigger(arg_name="message", queue_name="work", connection="AzureWebJobsStorage")
@app.queue_output(arg_name="$return", queue_name="done", connection="AzureWebJobsStorage")
def work(message: func.QueueMessage) -> str:
    text = message.get_body().decode()
    if text == "bad":
        raise ValueError("bad message")
    return text.upper()
'''


def package(files):
    data = BytesIO()
    with ZipFile(data, 'w') as z:
        for name, content in files.items():
            z.writestr(name, content)
    return data.getvalue()


def call(team, method, path, token=None, host=f'{APP}.azurewebsites.net', **options):
    session = requests.Session()
    session.trust_env = False
    if token != '':
        session.headers['X-Simulator-Token'] = token or team.token
    return session.request(method, f'{team.endpoint}/_simulator/providers/azure-functions/{host}/{path}', timeout=40, allow_redirects=False, **options)


def deploy(team, data, status=200, **options):
    answer = call(team, 'POST', 'api/zipdeploy', host=f'{APP}.scm.azurewebsites.net', data=data, headers={'Content-Type': 'application/zip'}, **options)
    assert answer.status_code == status, (answer.status_code, answer.text)
    return answer


def log(team, function):
    """The log of the last run of a function."""
    root = f'api/vfs/LogFiles/Application/Functions/Function/{function}/'
    files = call(team, 'GET', root, host=f'{APP}.scm.azurewebsites.net').json()
    return call(team, 'GET', root + files[0]['name'], host=f'{APP}.scm.azurewebsites.net').text


def queue(team, name, text=None):
    """Send a message to a queue, or look at the texts in it without taking them."""
    address = f'{team.endpoint}/_simulator/providers/azure-queue/tenkacloudlocal/{name}'
    headers = {'X-Simulator-Token': team.token, 'x-ms-version': '2023-11-03'}
    with requests.Session() as session:
        session.trust_env = False
        if text is not None:
            assert session.put(address, headers=headers, timeout=10).status_code in (201, 204)
            body = f'<QueueMessage><MessageText>{b64encode(text.encode()).decode()}</MessageText></QueueMessage>'
            assert session.post(address + '/messages', data=body, headers=headers, timeout=10).status_code == 201
            return []
        found = session.get(address + '/messages?peekonly=true&numofmessages=32', headers=headers, timeout=10)
    if found.status_code == 404:
        return []
    return [b64decode(one.text).decode() for one in ElementTree.fromstring(found.content).iter('MessageText')]


def wait(condition, what, seconds=60):
    deadline = time.monotonic() + seconds
    while not condition():
        assert time.monotonic() < deadline, what
        time.sleep(0.3)


def background(team, other):
    """The simulator starts timers and queue functions by itself."""
    apps = management(team, 'web').web_apps
    deploy(team, package({'host.json': '{"version": "2.0", "extensions": {"queues": {"maxDequeueCount": 2}}}', 'function_app.py': BACKGROUND}))
    wait(lambda: 'FROM THE TIMER' in queue(team, 'done'), 'the timer and the queue function did not run')
    assert 'the timer fired' in log(team, 'tick') and "Reason='New queue message detected on 'work'.'" in log(team, 'work')
    # The timer is switched off, and a message that always fails moves away.
    apps.update_application_settings(GROUP, APP, {'properties': {'AzureWebJobs.tick.Disabled': '1'}})
    queue(team, 'work', 'bad')
    wait(lambda: queue(team, 'work-poison') == ['bad'], 'the message did not move to the poison queue')
    team.stop()
    team.start()
    apps = management(team, 'web').web_apps
    queue(team, 'work', 'after a restart')
    wait(lambda: 'AFTER A RESTART' in queue(team, 'done'), 'the queue function did not run after a restart')
    apps.stop(GROUP, APP)
    queue(team, 'work', 'stopped')
    time.sleep(3)
    assert 'STOPPED' not in queue(team, 'done') and 'stopped' in queue(team, 'work')
    apps.start(GROUP, APP)
    wait(lambda: 'STOPPED' in queue(team, 'done'), 'the queue function did not run after the start')
    assert queue(other, 'done') == [] and queue(other, 'work') == []


def http(team, other):
    apps = management(team, 'web').web_apps
    assert call(team, 'GET', 'api/hello').status_code == 404
    made = apps.begin_create_or_update(GROUP, APP, SITE).result()
    assert (made.default_host_name, made.state, made.reserved) == (f'{APP}.azurewebsites.net', 'Running', True)
    code = {'host.json': HOST, 'function_app.py': CODE, 'shared/words.py': 'def greet(name):\n    return "Hello, %s." % (name or "you")\n'}
    deploy(team, package(code))
    assert call(team, 'GET', 'api/hello/Ada').text == 'Hello, Ada.' and call(team, 'GET', 'api/Hello').text == 'Hello, you.'
    made = call(team, 'POST', 'api/hello', json={'a': [1]})
    assert (made.status_code, made.json(), made.headers['Content-Type']) == (201, {'given': {'a': [1]}, 'color': 'red'}, 'application/json')
    assert call(team, 'GET', 'api/outside').text == 'nothing'
    assert call(team, 'DELETE', 'api/hello').status_code == 404
    failed = call(team, 'GET', 'api/fails')
    assert (failed.status_code, failed.text) == (500, '')
    text = log(team, 'fails')
    assert 'RuntimeError: on purpose' in text and f"(Failed, Id={failed.headers['X-Simulator-Invocation-Id']}" in text, text
    assert '[Information] hello hello' in log(team, 'hello')
    assert call(team, 'GET', 'api/slow').status_code == 504 and 'time limit' in log(team, 'slow')

    names = {f.name: f for f in apps.list_functions(GROUP, APP)}
    assert sorted(names) == [f'{APP}/{name}' for name in ('fails', 'hello', 'outside', 'slow')], sorted(names)
    assert names[f'{APP}/hello'].invoke_url_template == f'https://{APP}.azurewebsites.net/api/hello/{{name?}}'
    latest = call(team, 'GET', 'api/deployments/latest', host=f'{APP}.scm.azurewebsites.net').json()
    assert (latest['status'], latest['complete'], latest['active']) == (4, True, True) and apps.get_deployment(GROUP, APP, latest['id']).active

    # What cannot run here is refused, and the app keeps its code.
    closed = CODE.replace('http_auth_level=func.AuthLevel.ANONYMOUS', '')
    assert 'needs a key' in deploy(team, package({**code, 'function_app.py': closed}), 400).text
    assert 'No module named' in deploy(team, package({**code, 'function_app.py': 'import requests'}), 400).text
    assert 'host.json' in deploy(team, package({'function_app.py': CODE}), 400).text
    deploy(team, b'x' * (256 * 1024 + 1), 413)
    apps.update_application_settings(GROUP, APP, {'properties': {'COLOR': 'blue'}})
    refused(400, apps.update_application_settings, GROUP, APP, {'properties': {'AzureWebJobsStorage': 'AccountName=a;AccountKey=eA=='}})
    assert call(team, 'POST', 'api/hello', json=1).json() == {'given': 1, 'color': 'blue'}

    for token, status in ((outsider(team), 403), ('', 401), (other.token, 401)):
        assert call(team, 'GET', 'api/hello', token=token).status_code == status
        deploy(team, package(code), status, token=token)
    assert call(other, 'GET', 'api/hello').status_code == 404
    management(other, 'web').web_apps.begin_create_or_update(GROUP, APP, SITE).result()
    assert call(other, 'GET', 'api/hello').status_code == 404 and not list(management(other, 'web').web_apps.list_functions(GROUP, APP))


def main():
    with teams() as (a, b):
        http(a, b)
        a.stop()
        a.start()
        apps = management(a, 'web').web_apps
        assert call(a, 'POST', 'api/hello', json=1).json() == {'given': 1, 'color': 'blue'} and 'on purpose' in log(a, 'fails')
        apps.stop(GROUP, APP)
        assert apps.get(GROUP, APP).state == 'Stopped' and call(a, 'GET', 'api/hello').status_code == 403
        apps.start(GROUP, APP)
        assert call(a, 'GET', 'api/hello').status_code == 200
        background(a, b)
        apps = management(a, 'web').web_apps
        apps.delete(GROUP, APP)
        assert call(a, 'GET', 'api/hello').status_code == 404
        apps.begin_create_or_update(GROUP, APP, SITE).result()
        assert not list(apps.list_functions(GROUP, APP)) and not list(apps.list_deployments(GROUP, APP))
        apps.delete(GROUP, APP)
        a.stop()
        with closing(sqlite3.connect(a.database)) as state:
            for table in ('azure_function_apps', 'azure_functions', 'azure_function_runs', 'azure_function_deployments'):
                assert state.execute(f'SELECT count(*) FROM {table}').fetchone() == (0,), table
    print('Azure Functions passed: deployment, HTTP, logs, isolation, timers, queues, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
