"""Azure Service Bus messages over the official HTTP API on the built simulator.

The official azure-servicebus client speaks AMQP only, which the simulator does
not serve, so the entities are managed with azure-mgmt-servicebus and the
messages with the documented HTTP requests. One team orders goods through a
topic; the script then checks the refusals, a restart, the isolation of a
second team and the deletion of a queue.
"""
from concurrent.futures import ThreadPoolExecutor
from email.utils import format_datetime
from datetime import datetime, timedelta, timezone
import json
import time

import requests

from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider, teams

NAMESPACE = 'shop-1'


class Bus:
    def __init__(self, team, token=None):
        self.base = f'{team.endpoint}/_simulator/providers/azure-servicebus/{NAMESPACE}'
        self.session = requests.Session()
        self.session.trust_env = False
        self.session.headers['X-Simulator-Token'] = team.token if token is None else token

    def call(self, status, method, path, **options):
        url = path if path.startswith('http') else f'{self.base}/{path}'
        response = self.session.request(method, url, timeout=70, allow_redirects=False, **options)
        assert response.status_code == status, (method, path, response.status_code, response.text)
        if status >= 400:
            assert response.text.startswith(f'<Error><Code>{status}</Code><Detail>') and response.headers['Content-Type'].startswith('application/xml'), response.text
        return response

    def send(self, entity, body, broker=None, **properties):
        headers = {'Content-Type': 'text/plain', 'BrokerProperties': json.dumps(broker or {})}
        headers |= {name: json.dumps(value) for name, value in properties.items()}
        self.call(201, 'POST', f'{entity}/messages', data=body, headers=headers)

    def lock(self, entity, timeout=0, status=201):
        return self.call(status, 'POST', f'{entity}/messages/head?timeout={timeout}')


def broker(response):
    return json.loads(response.headers['BrokerProperties'])


def entities(team):
    bus = management(team, 'servicebus')
    bus.namespaces.begin_create_or_update(GROUP, NAMESPACE, {'location': 'eastus', 'sku': {'name': 'Standard'}}).result()
    bus.queues.create_or_update(GROUP, NAMESPACE, 'invoices', {'properties': {'requiresDuplicateDetection': True, 'deadLetteringOnMessageExpiration': True}})
    bus.topics.create_or_update(GROUP, NAMESPACE, 'orders', {'properties': {}})
    for name, expression in (('europe', "region = 'eu' AND amount >= 100"), ('asia', "region IN ('jp', 'sg')")):
        bus.subscriptions.create_or_update(GROUP, NAMESPACE, 'orders', name, {'properties': {'lockDuration': 'PT5S', 'maxDeliveryCount': 2}})
        bus.rules.create_or_update(GROUP, NAMESPACE, 'orders', name, 'region', {'properties': {'sqlFilter': {'sqlExpression': expression}, 'action': {'sqlExpression': 'SET taxed = amount / 10'}}})
        bus.rules.delete(GROUP, NAMESPACE, 'orders', name, '$Default')
    return bus


def redelivery(bus, admin):
    """Two filters, one match, an expired lock, and the dead-letter queue."""
    europe, asia = 'orders/subscriptions/europe', 'orders/subscriptions/asia'
    bus.send('orders', 'order 1', {'MessageId': 'o-1', 'Label': 'new'}, region='eu', amount=250)
    bus.lock(asia, status=204)
    first = bus.lock(europe)
    assert first.content == b'order 1' and first.headers['Content-Type'] == 'text/plain'
    assert (first.headers['Region'], first.headers['Amount'], first.headers['taxed'], first.headers['RuleName']) == ('"eu"', '250', '25', '"region"')
    assert (broker(first)['MessageId'], broker(first)['Label'], broker(first)['DeliveryCount']) == ('o-1', 'new', 1)
    bus.lock(europe, status=204)
    counts = admin.subscriptions.get(GROUP, NAMESPACE, 'orders', 'europe')
    assert (counts.message_count, counts.count_details.dead_letter_message_count) == (1, 0)
    started = time.monotonic()
    second = bus.lock(europe, timeout=20)
    assert 3 < time.monotonic() - started < 10, 'the message comes back when its lock ends'
    assert broker(second)['DeliveryCount'] == 2
    bus.call(404, 'DELETE', first.headers['Location'])
    bus.call(200, 'POST', second.headers['Location'])
    bus.call(200, 'PUT', second.headers['Location'])
    bus.lock(europe, status=204)
    dead = bus.lock(europe + '/$deadletterqueue')
    assert dead.content == b'order 1' and dead.headers['DeadLetterReason'] == '"MaxDeliveryCountExceeded"'
    assert admin.subscriptions.get(GROUP, NAMESPACE, 'orders', 'europe').count_details.dead_letter_message_count == 1
    bus.call(200, 'DELETE', dead.headers['Location'])
    bus.lock(europe + '/$deadletterqueue', status=204)


def queue(bus):
    bus.send('invoices', 'once', {'MessageId': 'i-1'})
    bus.send('invoices', 'twice', {'MessageId': 'i-1'})
    bus.send('invoices', 'short', {'TimeToLive': 1})
    soon = datetime.now(timezone.utc) + timedelta(seconds=3)
    bus.send('invoices', 'later', {'ScheduledEnqueueTimeUtc': format_datetime(soon, usegmt=True)})
    batch = [{'Body': 'a', 'UserProperties': {'n': 1}}, {'Body': 'Yg==', 'IsBodyBase64': True}]
    bus.call(201, 'POST', 'invoices/messages', data=json.dumps(batch), headers={'Content-Type': 'application/vnd.microsoft.servicebus.json'})
    time.sleep(1.1)
    bodies = [bus.call(200, 'DELETE', 'invoices/messages/head?timeout=PT0S').content for _ in range(3)]
    assert bodies == [b'once', b'a', b'b'], bodies
    late = bus.call(200, 'DELETE', 'invoices/messages/head')  # waits for the scheduled message
    assert late.content == b'later' and datetime.now(timezone.utc) >= soon.replace(microsecond=0)
    expired = bus.call(200, 'DELETE', 'invoices/$deadletterqueue/messages/head?timeout=0')
    assert expired.content == b'short' and expired.headers['DeadLetterReason'] == '"TTLExpiredException"'
    # A receiver that waits gets the message when it is sent, and only one does.
    with ThreadPoolExecutor(4) as pool:
        waiting = [pool.submit(bus.session.delete, bus.base + '/invoices/messages/head?timeout=3', timeout=20) for _ in range(4)]
        time.sleep(0.5)
        bus.send('invoices', 'for one')
        assert sorted(w.result().status_code for w in waiting) == [200, 204, 204, 204]


def refusals(team, bus, admin):
    message = {'data': 'x', 'headers': {'Content-Type': 'text/plain'}}
    signed = {'Authorization': 'SharedAccessSignature sr=shop-1&sig=x&se=1&skn=RootManageSharedAccessKey'}
    assert 'does not verify' in bus.call(401, 'POST', 'invoices/messages', data='x', headers=signed).text
    bus.call(410, 'POST', 'missing/messages', **message)
    bus.call(501, 'GET', '$Resources/Queues')
    bus.call(400, 'POST', 'invoices/messages', data='x', headers={'Priority': 'High'})
    bus.call(403, 'POST', 'invoices/messages', data='x' * (256 << 10))
    other = Bus(team, outsider(team))
    other.call(403, 'POST', 'invoices/messages', **message)
    other.call(403, 'DELETE', 'missing/messages/head?timeout=0')
    assert requests.delete(bus.base + '/invoices/messages/head?timeout=0', timeout=10).status_code == 401
    # The setting shuts out everyone: there is no private endpoint.
    for access, status in (('Disabled', 403), ('Enabled', 204)):
        admin.namespaces.begin_create_or_update(GROUP, NAMESPACE, {'location': 'eastus', 'sku': {'name': 'Standard'}, 'properties': {'publicNetworkAccess': access}}).result()
        bus.lock('invoices', status=status)


def main():
    with teams() as (a, b):
        admin, bus = entities(a), Bus(a)
        redelivery(bus, admin)
        queue(bus)
        refusals(a, bus, admin)
        bus.send('invoices', 'kept', {'MessageId': 'kept'})
        entities(b)
        Bus(b).lock('invoices', status=204)
        a.stop()
        a.start()
        bus = Bus(a)
        bus.send('invoices', 'again', {'MessageId': 'kept'})
        kept = bus.lock('invoices')
        assert kept.content == b'kept'
        bus.lock('invoices', status=204)
        admin = management(a, 'servicebus')
        admin.queues.delete(GROUP, NAMESPACE, 'invoices')
        bus.call(410, 'DELETE', kept.headers['Location'])
        admin.queues.create_or_update(GROUP, NAMESPACE, 'invoices', {'properties': {}})
        bus.lock('invoices', status=204)
        reference = a.control('GET', '/_simulator/docs/azure-messaging/azure-servicebus.json')
        assert reference['paths']['/{namespace}/{queue}/messages/head']['post']['operationId'] == 'PeekLockMessage'
        assert 'azure-servicebus' in a.control('GET', '/_simulator/v1/capabilities')['azureMessaging']['services']
    print('Service Bus passed: rules, peek-lock, redelivery, dead-letter queue, schedule, duplicates, batch, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
