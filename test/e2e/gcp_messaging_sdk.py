"""Pub/Sub, Cloud Tasks and Cloud Scheduler through the official discovery
client against two real binaries.

A message is redelivered after its deadline and ends in the dead-letter topic.
A task reaches a deployed App Engine version, which fails it once and then
takes it. A job publishes a message and calls the same version. A backlog, a
snapshot and a paused queue survive a restart, another subject and another team
see nothing, and cleanup leaves nothing. The client is google-api-python-client
with its pinned static discovery documents. No Google account or network is
used.
"""
import base64
import json
import sqlite3
import tempfile
import time
import urllib.request

from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_appengine_sdk import APP, appengine, gcs, zipped
from gcp_catalog_fixtures import client

PROJECT = 'projects/tenkacloud-local'
REGION = PROJECT + '/locations/us-central1'
# Fails the first attempt of a task and all requests of a job, with what it received.
SOURCE = '''import os
def app(environ, start_response):
    retries, job = environ.get("HTTP_X_APPENGINE_TASKRETRYCOUNT"), environ.get("HTTP_X_CLOUDSCHEDULER_JOBNAME")
    start_response("500 Not yet" if retries == "0" or job else "200 OK", [("Content-Type", "text/plain")])
    return [" ".join([os.environ["GAE_SERVICE"], environ["REQUEST_METHOD"], environ["PATH_INFO"], environ["QUERY_STRING"], environ["wsgi.input"].read().decode(),
                      environ.get("HTTP_X_APPENGINE_QUEUENAME", "-"), str(job)]).encode()]
'''


def refused(call, code, status, text=''):
    try:
        call.execute(num_retries=0)
    except HttpError as error:
        body = json.loads(error.content)['error']
        assert (error.resp.status, body['status']) == (code, status) and text in body['message'], error.content
        return body
    raise AssertionError('not refused: ' + call.uri)


def do(call):
    return call.execute(num_retries=0)


def outsider(team):
    """A token of another subject of the same team, which may do everything in AWS."""
    team.control('PUT', '/_simulator/v1/iam/principals/messaging-outsider/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': 'messaging-outsider'})['AccessToken']


class Topics:
    def __init__(self, team, token=None):
        projects = client(team, {'api': 'pubsub.v1'}, token).projects()
        self.topics, self.subscriptions, self.snapshots = projects.topics(), projects.subscriptions(), projects.snapshots()

    def topic(self, name, **spec):
        return do(self.topics.create(name=f'{PROJECT}/topics/{name}', body=spec))

    def subscribe(self, name, topic, **spec):
        return do(self.subscriptions.create(name=f'{PROJECT}/subscriptions/{name}', body={'topic': f'{PROJECT}/topics/{topic}', **spec}))

    def publish(self, topic, *texts, **more):
        messages = [{'data': base64.b64encode(text.encode()).decode(), **more} for text in texts]
        return do(self.topics.publish(topic=f'{PROJECT}/topics/{topic}', body={'messages': messages}))['messageIds']

    def pull(self, name, wait=False, most=100):
        return do(self.subscriptions.pull(subscription=f'{PROJECT}/subscriptions/{name}', body={'maxMessages': most, 'returnImmediately': not wait})).get('receivedMessages', [])

    def answer(self, name, received, deadline=None):
        ids = [r['ackId'] for r in received]
        target = {'subscription': f'{PROJECT}/subscriptions/{name}'}
        if deadline is None:
            return do(self.subscriptions.acknowledge(**target, body={'ackIds': ids}))
        return do(self.subscriptions.modifyAckDeadline(**target, body={'ackIds': ids, 'ackDeadlineSeconds': deadline}))


def texts(received):
    return [base64.b64decode(r['message']['data']).decode() for r in received]


def pubsub(team, other):
    api = Topics(team)
    api.topic('dead')
    api.subscribe('graves', 'dead')
    api.topic('orders', labels={'team': 'one'})
    api.subscribe('worker', 'orders', filter='attributes.kind = "order"', deadLetterPolicy={'deadLetterTopic': f'{PROJECT}/topics/dead'},
                  retryPolicy={'minimumBackoff': '0s', 'maximumBackoff': '0s'})
    api.subscribe('ordered', 'orders', enableMessageOrdering=True)
    api.publish('orders', 'ignored', attributes={'kind': 'news'})
    ids = api.publish('orders', 'poison', attributes={'kind': 'order'})

    first = api.pull('worker')
    assert texts(first) == ['poison'] and first[0]['deliveryAttempt'] == 1 and first[0]['message']['messageId'] == ids[0], first
    api.answer('worker', first, 1)  # One second is left. The next pull waits for it to pass.
    begin = time.monotonic()
    again = api.pull('worker', wait=True)
    assert texts(again) == ['poison'] and again[0]['deliveryAttempt'] == 2 and time.monotonic() - begin > 0.5, again
    api.answer('worker', first)  # The old ID has no effect on the new delivery.
    for attempt in (3, 4, 5):
        api.answer('worker', again, 0)
        again = api.pull('worker')
        assert again[0]['deliveryAttempt'] == attempt, again
    api.answer('worker', again, 0)
    assert api.pull('worker') == []
    dead = api.pull('graves')
    source = dead[0]['message']['attributes']
    assert texts(dead) == ['poison'] and source['CloudPubSubDeadLetterSourceDeliveryCount'] == '5' and source['CloudPubSubDeadLetterSourceSubscription'] == 'worker', dead
    api.answer('graves', dead)

    api.answer('ordered', api.pull('ordered'))
    api.publish('orders', 'one', 'two', orderingKey='k')
    snapshot = f'{PROJECT}/snapshots/before'
    do(api.snapshots.create(name=snapshot, body={'subscription': f'{PROJECT}/subscriptions/ordered'}))
    held = api.pull('ordered')
    assert texts(held) == ['one', 'two']
    api.answer('ordered', held[1:])
    api.answer('ordered', held[:1], 600)
    team.stop()
    team.start()
    api = Topics(team)
    assert api.pull('ordered') == [], 'a lease was lost in the restart'
    api.answer('ordered', held[:1])
    api.publish('orders', 'three', orderingKey='k')
    assert texts(api.pull('ordered')) == ['three']
    do(api.subscriptions.seek(subscription=f'{PROJECT}/subscriptions/ordered', body={'snapshot': snapshot}))
    assert texts(api.pull('ordered')) == ['one', 'two', 'three']

    refused(api.topics.create(name=f'{PROJECT}/topics/orders', body={}), 409, 'ALREADY_EXISTS')
    refused(api.topics.get(topic=f'{PROJECT}/topics/none'), 404, 'NOT_FOUND')
    refused(api.subscriptions.create(name=f'{PROJECT}/subscriptions/push', body={'topic': f'{PROJECT}/topics/orders', 'pushConfig': {'pushEndpoint': 'https://example.com/'}}),
            400, 'INVALID_ARGUMENT', 'Subscription.pushConfig.pushEndpoint')
    refused(api.topics.getIamPolicy(resource=f'{PROJECT}/topics/orders'), 501, 'UNIMPLEMENTED')
    stranger = Topics(team, outsider(team))
    for name in ('orders', 'none'):  # The refusal does not tell which topic exists.
        refused(stranger.topics.get(topic=f'{PROJECT}/topics/{name}'), 403, 'PERMISSION_DENIED', 'pubsub.topics.get')
    refused(stranger.subscriptions.pull(subscription=f'{PROJECT}/subscriptions/ordered', body={'maxMessages': 1}), 403, 'PERMISSION_DENIED')
    assert do(Topics(other).topics.list(project=PROJECT)) == {}, 'another team sees the topics'

    page = do(api.topics.list(project=PROJECT, pageSize=1))
    more = do(api.topics.list_next(api.topics.list(project=PROJECT, pageSize=1), page))
    assert [t['name'].split('/')[-1] for t in page['topics'] + more['topics']] == ['dead', 'orders'], (page, more)
    do(api.snapshots.delete(snapshot=snapshot))
    for name in ('worker', 'ordered', 'graves'):
        do(api.subscriptions.delete(subscription=f'{PROJECT}/subscriptions/{name}'))
    for name in ('orders', 'dead'):
        do(api.topics.delete(topic=f'{PROJECT}/topics/{name}'))


def until(check, seconds=30):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        found = check()
        if found:
            return found
        time.sleep(0.1)
    raise AssertionError('did not happen in time')


def gone(call):
    try:
        do(call)
    except HttpError as error:
        assert error.resp.status == 404, error.content
        return True


def deploy(team):
    bucket = gcs(team).create_bucket('messaging-sources')
    bucket.blob('v1.zip').upload_from_string(zipped({'main.py': SOURCE}), content_type='application/zip')
    apps = appengine(team)
    do(apps.create(body={'id': APP.split('/')[1], 'locationId': 'us-central'}))
    for service in ('default', 'worker'):
        do(apps.services().versions().create(appsId=APP.split('/')[1], servicesId=service, body={'id': 'v1', 'runtime': 'python312',
           'deployment': {'zip': {'sourceUrl': 'https://storage.googleapis.com/messaging-sources/v1.zip'}}}))


def tasks_api(team, token=None):
    queues = client(team, {'api': 'cloudtasks.v2'}, token).projects().locations().queues()
    return queues, queues.tasks()


def cloud_tasks(team, other):
    queues, tasks = tasks_api(team)
    jobs = REGION + '/queues/jobs'
    queue = do(queues.create(parent=REGION, body={'name': jobs, 'retryConfig': {'minBackoff': '1s', 'maxAttempts': 3}}))
    assert queue['state'] == 'RUNNING' and queue['rateLimits'] == {'maxDispatchesPerSecond': 500, 'maxBurstSize': 100, 'maxConcurrentDispatches': 1000}, queue
    work = {'name': jobs + '/tasks/one', 'appEngineHttpRequest': {'relativeUri': '/work?n=1', 'body': base64.b64encode(b'hi').decode(), 'appEngineRouting': {'service': 'worker'}}}
    refused(tasks.create(parent=jobs, body={'task': work}), 400, 'FAILED_PRECONDITION', 'App Engine application')
    deploy(team)
    for name in ('X-AppEngine-QueueName', 'X_AppEngine_QueueName'):  # Another client cannot pass for the queue.
        public = urllib.request.Request(team.endpoint + '/_simulator/providers/gcp/appspot/tenkacloud-local.uc.r.appspot.com/', headers={'X-Simulator-Token': team.token, name: 'jobs'})
        with urllib.request.urlopen(public, timeout=30) as reply:
            assert reply.read().split()[3] == b'-', name
    made = do(tasks.create(parent=jobs, body={'task': work, 'responseView': 'FULL'}))
    assert made['appEngineHttpRequest']['body'] == 'aGk=' and made['appEngineHttpRequest']['appEngineRouting']['host'] == 'worker-dot-tenkacloud-local.uc.r.appspot.com', made
    seen = {}

    def ended():
        try:
            now = do(tasks.get(name=work['name']))
        except HttpError as error:
            assert error.resp.status == 404, error.content
            return True
        if 'responseStatus' in now.get('lastAttempt', {}):
            seen.update(now)
    until(ended)
    assert seen['responseCount'] == 1 and seen['lastAttempt']['responseStatus'] == {'code': 13, 'message': 'HTTP status code 500: worker POST /work n=1 hi jobs None'}, seen
    refused(tasks.create(parent=jobs, body={'task': work}), 409, 'ALREADY_EXISTS')

    do(queues.pause(name=jobs, body={}))
    held = do(tasks.create(parent=jobs, body={'task': {'appEngineHttpRequest': {'httpMethod': 'GET'}}}))['name']
    team.stop()
    team.start()
    queues, tasks = tasks_api(team)
    assert do(queues.get(name=jobs))['state'] == 'PAUSED' and 'dispatchCount' not in do(tasks.get(name=held))
    do(tasks.run(name=held, body={}))  # also while the queue is paused
    until(lambda: do(tasks.get(name=held)).get('responseCount') == 1)
    time.sleep(1.5)
    assert do(tasks.get(name=held))['dispatchCount'] == 1, 'a paused queue sent a retry'
    do(queues.resume(name=jobs, body={}))
    until(lambda: gone(tasks.get(name=held)))

    refused(tasks.create(parent=jobs, body={'task': {'httpRequest': {'url': 'https://example.com/'}}}), 400, 'INVALID_ARGUMENT', 'httpRequest')
    refused(queues.getIamPolicy(resource=jobs, body={}), 501, 'UNIMPLEMENTED')
    strange_queues, strange_tasks = tasks_api(team, outsider(team))
    refused(strange_queues.get(name=REGION + '/queues/none'), 403, 'PERMISSION_DENIED', 'cloudtasks.queues.get')
    refused(strange_tasks.create(parent=jobs, body={'task': work}), 403, 'PERMISSION_DENIED', 'cloudtasks.tasks.create')
    assert do(tasks_api(other)[0].list(parent=REGION)) == {}, 'another team sees the queues'
    do(queues.pause(name=jobs, body={}))
    do(tasks.create(parent=jobs, body={'task': {'appEngineHttpRequest': {}}}))
    do(queues.delete(name=jobs))


def jobs_api(team, token=None):
    return client(team, {'api': 'cloudscheduler.v1'}, token).projects().locations().jobs()


def cloud_scheduler(team, other):
    topics, jobs = Topics(team), jobs_api(team)
    topics.topic('ticks')
    topics.subscribe('ticks', 'ticks')
    tick, call = REGION + '/jobs/tick', REGION + '/jobs/call'
    yearly = {'schedule': '0 0 1 JAN *', 'timeZone': 'Asia/Tokyo'}
    made = do(jobs.create(parent=REGION, body={'name': tick, **yearly, 'pubsubTarget': {'topicName': f'{PROJECT}/topics/ticks', 'data': base64.b64encode(b'tick').decode(), 'attributes': {'k': 'v'}}}))
    assert made['state'] == 'ENABLED' and made['scheduleTime'].endswith('-12-31T15:00:00Z'), made
    do(jobs.run(name=tick, body={}))
    received = topics.pull('ticks', wait=True)
    assert texts(received) == ['tick'] and received[0]['message']['attributes'] == {'k': 'v'}, received
    topics.answer('ticks', received)
    assert until(lambda: do(jobs.get(name=tick)) if 'status' in do(jobs.get(name=tick)) else None)['scheduleTime'] == made['scheduleTime']

    do(jobs.create(parent=REGION, body={'name': call, **yearly, 'appEngineHttpTarget': {'relativeUri': '/tick', 'httpMethod': 'GET'}}))
    do(jobs.pause(name=call, body={}))
    do(jobs.run(name=call, body={}))
    status = until(lambda: do(jobs.get(name=call)).get('status'))
    assert status == {'code': 13, 'message': 'HTTP status code 500: default GET /tick   - call'}, status
    team.stop()
    team.start()
    jobs = jobs_api(team)
    assert do(jobs.get(name=call))['state'] == 'PAUSED' and do(jobs.resume(name=call, body={}))['state'] == 'ENABLED'
    changed = do(jobs.patch(name=call, updateMask='description,schedule', body={'description': 'calls', 'schedule': '0 0 1 JUL *'}))
    assert changed['description'] == 'calls' and changed['scheduleTime'].endswith('-06-30T15:00:00Z') and changed['appEngineHttpTarget']['relativeUri'] == '/tick', changed

    refused(jobs.create(parent=REGION, body={**yearly, 'httpTarget': {'uri': 'https://example.com/'}}), 400, 'INVALID_ARGUMENT', 'httpTarget')
    refused(jobs.patch(name=call, updateMask='schedule', body={'schedule': 'every 5 minutes'}), 400, 'INVALID_ARGUMENT', 'unix-cron')
    refused(jobs_api(team, outsider(team)).run(name=REGION + '/jobs/none', body={}), 403, 'PERMISSION_DENIED', 'cloudscheduler.jobs.run')
    assert do(jobs_api(other).list(parent=REGION)) == {}, 'another team sees the jobs'
    assert [j['name'] for j in do(jobs.list(parent=REGION))['jobs']] == [call, tick]
    for name in (call, tick):
        do(jobs.delete(name=name))
    topics = Topics(team)
    do(topics.subscriptions.delete(subscription=f'{PROJECT}/subscriptions/ticks'))
    do(topics.topics.delete(topic=f'{PROJECT}/topics/ticks'))


def empty(team, prefix):
    """No table of the service has a row left. The counter of message IDs stays."""
    with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as db:
        for (table,) in db.execute("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE ?", (prefix + '%',)).fetchall():
            rows = db.execute(f'SELECT count(*) FROM {table}').fetchone()[0]
            assert rows == 0 or table == 'gcp_pubsub_issued', f'{table} keeps {rows} rows'


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-messaging-a-') as a, tempfile.TemporaryDirectory(prefix='tcsim-messaging-b-') as b:
        team, other = Team(a), Team(b)
        team.start()
        try:
            other.start()
            try:
                pubsub(team, other)
                cloud_tasks(team, other)
                cloud_scheduler(team, other)
            finally:
                other.stop()
        finally:
            team.stop()
        for prefix in ('gcp_pubsub_', 'gcp_cloudtasks_', 'gcp_cloudscheduler_'):
            empty(team, prefix)
    print(json.dumps({'gcpMessaging': 'PASS', 'services': ['pubsub.v1', 'cloudtasks.v2', 'cloudscheduler.v1'], 'externalCloud': False}))


if __name__ == '__main__':
    run()
