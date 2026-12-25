"""Azure Event Grid with the official clients on the built simulator.

azure-mgmt-eventgrid manages the topics, and azure-eventgrid publishes and
receives the events. A topic delivers to Queue Storage and Service Bus and
writes what it cannot deliver to Blob Storage, all of the same simulator. A
namespace topic keeps CloudEvents until they are acknowledged. The script then
checks the refusals, a restart, the isolation of a second team and a deletion.
"""
from base64 import b64decode
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
import json
import os
import time
import xml.etree.ElementTree as ET

from azure.core.credentials import AzureKeyCredential
from azure.core.messaging import CloudEvent
from azure.eventgrid import EventGridConsumerClient, EventGridEvent, EventGridPublisherClient
import requests

from azure_catalog_fixtures import DummyCredential, LocalToken, client as management
from azure_data import GROUP, outsider, refused, teams

# The client of a topic takes no transport, and a proxy must not see the token.
os.environ['NO_PROXY'] = '127.0.0.1'
ROOT = f'/subscriptions/00000000-0000-4000-8000-000000000001/resourceGroups/{GROUP}/providers'
ACCOUNT = 'tenkacloudlocal'
STORAGE = f'{ROOT}/Microsoft.Storage/storageAccounts/{ACCOUNT}'
NAMES = {'namespace_topic': 'orders'}


class Shop:
    """One team with its topic, its namespace and the services that get events."""

    def __init__(self, team, token=None):
        self.team, self.token = team, token or team.token
        self.base = team.endpoint + '/_simulator/providers/'
        self.grid = self.base + 'azure-eventgrid'
        self.session = requests.Session()
        self.session.trust_env = False
        self.session.headers['X-Simulator-Token'] = self.token

    def call(self, status, method, path, **options):
        response = self.session.request(method, self.base + path, timeout=30, **options)
        assert response.status_code == status, (method, path, response.status_code, response.text)
        return response

    def storage(self, status, method, service, path, headers=None, **options):
        return self.call(status, method, f'{service}/{ACCOUNT}/{path}', headers={'x-ms-version': '2023-11-03', **(headers or {})}, **options)

    def publish(self, *events, topic='shop', keep_key=False):
        """The client needs a key. The simulator refuses any, so the hook removes it."""
        def drop(request):
            if not keep_key:
                del request.http_request.headers['aeg-sas-key']
        with EventGridPublisherClient(f'{self.grid}/topics/{topic}/api/events', AzureKeyCredential('not-a-key')) as client:
            client.send(list(events), headers={'X-Simulator-Token': self.token}, raw_request_hook=drop)

    def pull(self, kind, **options):
        return kind(f'{self.grid}/namespaces/shop-events', DummyCredential(), authentication_policy=LocalToken(self.team, self.token, set()), retry_total=0, read_timeout=60, **options)

    def publisher(self):
        return self.pull(EventGridPublisherClient, **NAMES)

    def consumer(self):
        return self.pull(EventGridConsumerClient, subscription='desk', **NAMES)


def eventually(check, seconds=15):
    end = time.monotonic() + seconds
    while not (result := check()):
        assert time.monotonic() < end, 'the event did not arrive'
        time.sleep(0.05)
    return result


def order(number, **data):
    return EventGridEvent(id=str(number), subject=f'orders/{number}', event_type='Order.Created', data={'region': 'eu', 'total': 100, **data}, data_version='1.0', event_time=datetime(2026, 1, 1, tzinfo=timezone.utc))


def cloud(number, kind='Order.Created'):
    return CloudEvent(id=str(number), source='/shop', type=kind, subject=f'orders/{number}', data={'total': number})


def resources(team):
    grid, bus = management(team, 'eventgrid'), management(team, 'servicebus')
    bus.namespaces.begin_create_or_update(GROUP, 'shop-1', {'location': 'eastus', 'sku': {'name': 'Standard'}}).result()
    bus.queues.create_or_update(GROUP, 'shop-1', 'orders', {'properties': {}})
    grid.topics.begin_create_or_update(GROUP, 'shop', {'location': 'eastus'}).result()

    def subscribe(name, kind, properties, **more):
        body = {'properties': {'destination': {'endpointType': kind, 'properties': properties}, **more}}
        return grid.topic_event_subscriptions.begin_create_or_update(GROUP, 'shop', name, body).result()
    subscribe('large', 'StorageQueue', {'resourceId': STORAGE, 'queueName': 'large-orders'},
              filter={'subjectBeginsWith': 'orders/', 'advancedFilters': [{'operatorType': 'NumberGreaterThanOrEquals', 'key': 'data.total', 'value': 100}, {'operatorType': 'StringIn', 'key': 'data.region', 'values': ['EU']}]})
    subscribe('bus', 'ServiceBusQueue', {'resourceId': f'{ROOT}/Microsoft.ServiceBus/namespaces/shop-1/queues/orders', 'deliveryAttributeMappings': [
        {'name': 'Label', 'type': 'Dynamic', 'properties': {'sourceField': 'data.region'}}, {'name': 'shop', 'type': 'Static', 'properties': {'value': 'one', 'isSecret': False}}]},
        eventDeliverySchema='CloudEventSchemaV1_0')
    subscribe('lost', 'StorageQueue', {'resourceId': STORAGE, 'queueName': 'missing'}, retryPolicy={'maxDeliveryAttempts': 1},
              deadLetterDestination={'endpointType': 'StorageBlob', 'properties': {'resourceId': STORAGE, 'blobContainerName': 'undelivered'}})
    refused(400, subscribe, 'hook', 'WebHook', {'endpointUrl': 'https://example.com/hook'})
    grid.namespaces.begin_create_or_update(GROUP, 'shop-events', {'location': 'eastus'}).result()
    grid.namespace_topics.begin_create_or_update(GROUP, 'shop-events', 'orders', {'properties': {}}).result()
    grid.namespace_topic_event_subscriptions.begin_create_or_update(GROUP, 'shop-events', 'orders', 'desk', {'properties': {
        'deliveryConfiguration': {'deliveryMode': 'Queue', 'queue': {'maxDeliveryCount': 2}}, 'filtersConfiguration': {'includedEventTypes': ['Order.Created']}}}).result()
    return grid


def push(shop):
    """Two filters, three destinations and the dead letters."""
    shop.storage(201, 'PUT', 'azure-queue', 'large-orders')
    shop.storage(201, 'PUT', 'azure', 'undelivered?restype=container')
    shop.publish(order(1), order(2, total=99))

    def message():
        return ET.fromstring(shop.storage(200, 'GET', 'azure-queue', 'large-orders/messages?numofmessages=32').content).findall('QueueMessage')
    messages = eventually(message)
    assert len(messages) == 1
    event = json.loads(b64decode(messages[0].findtext('MessageText')))
    assert event.pop('eventTime').startswith('2026-01-01T00:00:00')
    assert event == {'id': '1', 'subject': 'orders/1', 'eventType': 'Order.Created', 'data': {'region': 'eu', 'total': 100}, 'dataVersion': '1.0', 'metadataVersion': '1',
                     'topic': f'{ROOT}/Microsoft.EventGrid/topics/shop'}, event
    totals = {}
    for _ in range(2):
        got = shop.call(200, 'DELETE', 'azure-servicebus/shop-1/orders/messages/head?timeout=10')
        totals[got.json()['id']] = got
    first = totals['1']
    assert first.json()['type'] == 'Order.Created' and first.json()['specversion'] == '1.0' and first.json()['source'].endswith('/topics/shop')
    assert (first.headers['shop'], first.headers['aeg-subscription-name'], first.headers['aeg-output-event-id'], first.headers['aeg-delivery-count']) == ('"one"', '"bus"', '"1"', '"1"')
    assert json.loads(first.headers['BrokerProperties'])['Label'] == 'eu'

    def blobs():
        names = [e.text for e in ET.fromstring(shop.storage(200, 'GET', 'azure', 'undelivered?restype=container&comp=list').content).iter('Name')]
        return names if len(names) == 2 else None
    names = eventually(blobs)
    letters = sorted((shop.storage(200, 'GET', 'azure', 'undelivered/' + name).json()[0] for name in names), key=lambda letter: letter['id'])
    assert all(name.startswith('LOST/') and name.endswith('.json') for name in names), names
    assert (letters[0]['deadLetterReason'], letters[0]['lastDeliveryOutcome'], letters[0]['deliveryAttempts'], letters[0]['subject']) == ('MaxDeliveryAttemptsExceeded', 'NotFound', 1, 'orders/1')


def pull(shop):
    with shop.publisher() as publisher, shop.consumer() as consumer:
        publisher.send([cloud(1), cloud(2, 'Order.Closed'), cloud(3)])
        first = consumer.receive(max_events=10, max_wait_time=10)
        assert [(d.event.id, d.event.data, d.broker_properties.delivery_count) for d in first] == [('1', {'total': 1}, 1), ('3', {'total': 3}, 1)]
        tokens = [d.broker_properties.lock_token for d in first]
        done = consumer.acknowledge(lock_tokens=[tokens[0], 'unknown'])
        assert done.succeeded_lock_tokens == [tokens[0]] and done.failed_lock_tokens[0].lock_token == 'unknown'
        assert consumer.renew_locks(lock_tokens=[tokens[1]]).succeeded_lock_tokens == [tokens[1]]
        assert consumer.release(lock_tokens=[tokens[1]]).succeeded_lock_tokens == [tokens[1]]
        again = consumer.receive(max_wait_time=10)[0]
        assert (again.event.id, again.broker_properties.delivery_count) == ('3', 2) and again.broker_properties.lock_token != tokens[1]
        assert consumer.reject(lock_tokens=[again.broker_properties.lock_token]).failed_lock_tokens == []
        # A receiver that waits gets the event when it is published.
        with ThreadPoolExecutor(1) as pool:
            waiting = pool.submit(consumer.receive, max_wait_time=20)
            time.sleep(0.5)
            started = time.monotonic()
            publisher.send(cloud(4))
            assert waiting.result()[0].event.id == '4' and time.monotonic() - started < 5


def refusals(shop):
    team = shop.team
    cloud_json = {'specversion': '1.0', 'id': '1', 'source': '/shop', 'type': 'Order.Created'}
    refused(401, shop.publish, order(1), keep_key=True)
    refused(400, shop.publish, cloud(1))
    deep = json.dumps({**cloud_json, 'data': 0}).replace('0}', '[' * 9000 + ']' * 9000 + '}')
    assert 'levels' in shop.call(400, 'POST', 'azure-eventgrid/namespaces/shop-events/topics/orders:publish?api-version=2024-06-01', data=deep, headers={'Content-Type': 'application/cloudevents+json'}).text
    path = 'azure-eventgrid/topics/shop/api/events?api-version=2018-01-01'
    assert shop.call(401, 'POST', path, json=[], headers={'Authorization': 'Bearer x'}).json()['error']['code'] == 'Unauthorized'
    shop.call(404, 'POST', path.replace('shop', 'none'), json=[])
    assert shop.call(413, 'POST', path, data='x' * (1 << 20 | 1)).json()['error']['code'] == 'PayloadTooLarge'
    other = Shop(team, outsider(team))
    for topic in ('shop', 'none'):
        refused(403, other.publish, order(1), topic=topic)
    refused(403, other.consumer().receive, max_wait_time=10)
    assert requests.post(shop.base + path, json=[], timeout=10).status_code == 401
    # Network settings that leave no local caller shut out the owner as well.
    grid = management(team, 'eventgrid')
    for closed in ({'publicNetworkAccess': 'Disabled'}, {'inboundIpRules': [{'ipMask': '198.51.100.0/24', 'action': 'Allow'}]}, None):
        body = {'location': 'eastus', 'properties': closed or {}}
        grid.topics.begin_create_or_update(GROUP, 'shop', body).result()
        grid.namespaces.begin_create_or_update(GROUP, 'shop-events', body).result()
        if closed:
            refused(403, shop.publish, order(1))
            refused(403, shop.consumer().receive, max_wait_time=10)
    refused(400, shop.publish, cloud(1))  # the topic is open again and looks at the event


def main():
    with teams() as (a, b):
        grid, shop = resources(a), Shop(a)
        resources(b)
        # The receiver of the other team waits longer than an ordinary response
        # may take, and gets none of the events below.
        pool = ThreadPoolExecutor(1)
        other = pool.submit(Shop(b).consumer().receive, max_wait_time=40)
        push(shop)
        pull(shop)
        refusals(shop)
        shop.publisher().send(cloud(5))
        a.stop()
        a.start()
        shop, grid = Shop(a), management(a, 'eventgrid')
        assert shop.consumer().receive(max_wait_time=10)[0].event.id == '5'
        shop.publisher().send(cloud(6))
        grid.namespaces.begin_delete(GROUP, 'shop-events').result()
        refused(404, shop.consumer().receive, max_wait_time=10)
        resources(a)
        assert shop.consumer().receive(max_wait_time=10) == []
        reference = a.control('GET', '/_simulator/docs/azure-messaging/azure-eventgrid.json')
        assert reference['paths']['/topics/{topicName}/api/events']['post']['operationId'] == 'PublishEventGridEvents'
        assert other.result() == []
        assert 'azure-eventgrid' in a.control('GET', '/_simulator/v1/capabilities')['azureMessaging']['services']
    print('Event Grid passed: filters, Queue Storage, Service Bus, dead letters, pull delivery, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
