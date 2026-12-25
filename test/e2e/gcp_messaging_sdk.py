"""Pub/Sub through the official discovery client against two real binaries.

A message is redelivered after its deadline and ends in the dead-letter topic,
an ordered backlog and a snapshot survive a restart, another subject and
another team see nothing, and cleanup leaves nothing. The client is
google-api-python-client with its pinned static discovery documents. No Google
account or network is used.
"""
import base64
import json
import sqlite3
import tempfile
import time

from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_catalog_fixtures import client

PROJECT = 'projects/tenkacloud-local'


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
            finally:
                other.stop()
        finally:
            team.stop()
        empty(team, 'gcp_pubsub_')
    print(json.dumps({'gcpMessaging': 'PASS', 'services': ['pubsub.v1'], 'externalCloud': False}))


if __name__ == '__main__':
    run()
