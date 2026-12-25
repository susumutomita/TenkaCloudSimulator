"""Azure Web PubSub with the official clients on the built simulator.

azure-mgmt-webpubsub manages the resource and azure-messaging-webpubsubservice
calls its REST API. No WebSocket package is pinned, so a small client of this
script speaks the documented subprotocol on the simulator's own port. The script
then checks the refusals, a second team, a restart, a stop and a deletion.
"""
import base64
import json
import os
import socket
import struct

from azure.core.credentials import AzureKeyCredential
from azure.messaging.webpubsubservice import WebPubSubServiceClient
import requests

from azure_catalog_fixtures import DummyCredential, LocalToken, client as management
from azure_data import GROUP, outsider, refused, teams, transport

PROTOCOL = 'json.webpubsub.azure.v1'
OWNER = 'simulator-admin'


class Socket:
    """One WebSocket client. A refused handshake leaves its status and body."""

    def __init__(self, team, path='chat-1/client/hubs/room', protocol=PROTOCOL, token=None, headers=()):
        self.socket = socket.create_connection(('127.0.0.1', team.port), timeout=20)
        lines = [f'GET /_simulator/providers/azure-webpubsub/{path} HTTP/1.1', f'Host: 127.0.0.1:{team.port}', 'Connection: Upgrade', 'Upgrade: websocket',
                 'Sec-WebSocket-Version: 13', f'Sec-WebSocket-Key: {base64.b64encode(os.urandom(16)).decode()}', *headers]
        if protocol:
            lines.append(f'Sec-WebSocket-Protocol: {protocol}')
        if token != '':
            lines.append(f'X-Simulator-Token: {token or team.token}')
        self.socket.sendall(('\r\n'.join(lines) + '\r\n\r\n').encode())
        self.input = self.socket.makefile('rb')
        self.status = int(self.input.readline().split()[1])
        self.headers = {}
        while line := self.input.readline().strip():
            name, _, value = line.decode().partition(':')
            self.headers[name.lower()] = value.strip()
        self.body = b''
        if self.status != 101:
            self.body = self.input.read(int(self.headers.get('content-length', 0)))
            self.close()
        elif protocol:
            assert self.headers['sec-websocket-protocol'] == PROTOCOL
            hello = self.receive()
            assert (hello['type'], hello['event'], hello['userId']) == ('system', 'connected', OWNER), hello
            self.id = hello['connectionId']

    def close(self):
        self.input.close()
        self.socket.close()

    def send(self, message, op=1):
        data = message if isinstance(message, bytes) else json.dumps(message).encode()
        assert len(data) < 1 << 16
        mask = os.urandom(4)
        size = bytes([0x80 | len(data)]) if len(data) < 126 else b'\xfe' + struct.pack('>H', len(data))
        self.socket.sendall(bytes([0x80 | op]) + size + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(data)))

    def frame(self):
        """The next frame that is not a ping, which gets its pong."""
        while True:
            op, size = self.input.read(2)
            if size > 125:
                size = int.from_bytes(self.input.read(2 if size == 126 else 8), 'big')
            data = self.input.read(size)
            if op & 15 != 9:
                return op & 15, data
            self.send(data, 10)

    def receive(self):
        op, data = self.frame()
        assert op == 1, (op, data)
        return json.loads(data)

    def ask(self, number, **request):
        """Send a request with an ackId and return the answer."""
        self.send({**request, 'ackId': number})
        answer = self.receive()
        assert (answer['type'], answer['ackId']) == ('ack', number), answer
        return answer.get('error', {}).get('name') or answer['success']

    def ended(self, code):
        """Read up to the end of the connection and check its code."""
        while (frame := self.frame())[0] != 8:
            pass
        assert struct.unpack('>H', frame[1][:2])[0] == code, frame
        self.close()


def service(team, hub='room', token=None, resource='chat-1'):
    token = token or team.token
    return WebPubSubServiceClient(f'{team.endpoint}/_simulator/providers/azure-webpubsub/{resource}', hub, DummyCredential(), authentication_policy=LocalToken(team, token, set()),
                                  transport=transport(team, token), retry_total=0)


def create(team, **properties):
    return management(team, 'webpubsub').web_pub_sub.begin_create_or_update(GROUP, 'chat-1', {'location': 'eastus', 'properties': properties}).result()


def chat(team):
    """Two clients of the subprotocol, one simple client and the server."""
    server = service(team)
    ann, ben = Socket(team), Socket(team)
    ann.send({'type': 'ping'})
    assert ann.receive() == {'type': 'pong'}
    assert ann.ask(1, type='joinGroup', group='orders') == 'Forbidden'
    server.grant_permission('joinLeaveGroup', ann.id, target_name='orders')
    server.grant_permission('sendToGroup', ann.id, target_name='orders')
    assert server.has_permission('sendToGroup', ann.id, target_name='orders') and not server.has_permission('sendToGroup', ann.id, target_name='other')
    assert ann.ask(1, type='joinGroup', group='orders') is True
    server.add_connection_to_group('orders', ben.id)
    assert ann.ask(2, type='sendToGroup', group='orders', data={'total': 3}, noEcho=True) is True
    assert ann.ask(2, type='sendToGroup', group='orders', data={'total': 3}, noEcho=True) == 'Duplicate'
    assert ben.receive() == {'type': 'message', 'from': 'group', 'group': 'orders', 'dataType': 'json', 'data': {'total': 3}, 'fromUserId': OWNER}
    assert ben.ask(1, type='event', event='paid', data=1) == 'NoEventHandler'
    assert server.group_exists('orders') and not server.group_exists('other')
    assert sorted(m.connection_id for m in server.list_connections(group='orders')) == sorted([ann.id, ben.id])

    simple = Socket(team, protocol=None)
    server.send_to_all({'hello': 'all'}, excluded=[ben.id])
    server.send_to_user(OWNER, 'text', content_type='text/plain', filter=f"connectionId eq '{ben.id}'")
    server.send_to_connection(ann.id, b'\x01\x02', content_type='application/octet-stream')
    server.send_to_group('orders', {'last': True}, filter="'orders' in groups and userId ne null")
    assert [m['data'] for m in (ann.receive(), ann.receive(), ann.receive())] == [{'hello': 'all'}, 'AQI=', {'last': True}]
    assert [(m['from'], m['dataType'], m['data']) for m in (ben.receive(), ben.receive())] == [('server', 'text', 'text'), ('group', 'json', {'last': True})]
    assert json.loads(simple.frame()[1]) == {'hello': 'all'}

    server.remove_connection_from_group('orders', ben.id)
    server.revoke_permission('sendToGroup', ann.id, target_name='orders')
    assert ann.ask(3, type='sendToGroup', group='orders', data=1) == 'Forbidden'
    server.close_connection(ann.id, reason='done')
    farewell = ann.receive()
    assert (farewell['event'], farewell['message']) == ('disconnected', 'done')
    ann.ended(1000)
    assert not server.connection_exists(ann.id) and not server.group_exists('orders') and server.user_exists(OWNER)
    ben.send({'type': 'unknown'})
    ben.ended(1008)
    server.close_all_connections()
    simple.ended(1000)
    assert not server.user_exists(OWNER)


def refusals(team):
    server = service(team)
    base = f'{team.endpoint}/_simulator/providers/azure-webpubsub/'
    send = base + 'chat-1/api/hubs/room/:send?api-version=2024-12-01'
    refused(501, server.get_client_access_token)
    refused(400, server.send_to_all, 1, filter='userId')
    refused(404, server.add_connection_to_group, 'orders', 'none')
    refused(404, service(team, resource='none').send_to_all, 1)
    # The official client signs its own token with a key. No key exists here.
    signed = WebPubSubServiceClient(base + 'chat-1', 'room', AzureKeyCredential('not-a-key-but-long-enough-for-hs256'), transport=transport(team, team.token), retry_total=0)
    refused(401, signed.send_to_all, 1)
    session = requests.Session()
    session.trust_env = False

    def post(status, token, url=send, **headers):
        response = session.post(url, json=1, headers={**({'X-Simulator-Token': token} if token else {}), **headers}, timeout=10)
        assert response.status_code == status, (response.status_code, response.text)
        return response
    assert post(401, team.token, Authorization='Bearer x').json()['code'] == 'Unauthorized'
    post(401, team.token, send + '&access_token=x')
    post(401, None)

    stranger = outsider(team)
    for resource in ('chat-1', 'none'):
        refused(403, service(team, token=stranger, resource=resource).send_to_all, 1)
        assert Socket(team, f'{resource}/client/hubs/room', token=stranger).status == 403
    for status, options in ((401, {'token': ''}), (401, {'path': 'chat-1/client/hubs/room?access_token=x'}), (401, {'headers': ['Authorization: Bearer x']}), (403, {'headers': ['Origin: http://example.com']}),
                            (400, {'protocol': 'json.reliable.webpubsub.azure.v1'}), (404, {'path': 'none/client/hubs/room'}), (501, {'path': 'chat-1/clients/mqtt/hubs/room'})):
        client = Socket(team, **options)
        assert client.status == status, (options, client.status, client.body)
    refused(501, management(team, 'webpubsub').web_pub_sub.list_keys, GROUP, 'chat-1')


def main():
    with teams() as (a, b):
        for team in (a, b):
            assert create(team).provisioning_state == 'Succeeded'
        chat(a)
        refusals(a)
        mine, theirs = Socket(a), Socket(b)
        service(a).send_to_all('a')
        service(b).send_to_all('b')
        assert (mine.receive()['data'], theirs.receive()['data']) == ('a', 'b')
        assert not service(b).connection_exists(mine.id)

        a.stop()
        a.start()
        mine.ended(1001)
        server = service(a)
        assert not server.connection_exists(mine.id)
        again = Socket(a)
        server.send_to_all('back')
        assert again.receive()['data'] == 'back'

        create(a, resourceStopped='true')
        again.ended(1001)
        refused(503, server.send_to_all, 1)
        assert Socket(a).status == 503
        create(a, networkACLs={'defaultAction': 'Deny', 'publicNetwork': {'allow': ['ClientConnection']}})
        last = Socket(a)
        refused(403, server.send_to_all, 1)
        create(a, publicNetworkAccess='Disabled')
        last.ended(1001)
        refused(403, server.send_to_all, 1)
        assert Socket(a).status == 403
        create(a)
        last = Socket(a)
        management(a, 'webpubsub').web_pub_sub.begin_delete(GROUP, 'chat-1').result()
        last.ended(1001)
        refused(404, server.send_to_all, 1)
        assert service(b).connection_exists(theirs.id)
        reference = a.control('GET', '/_simulator/docs/azure-messaging/azure-webpubsub.json')
        assert reference['paths']['/{resource}/api/hubs/{hub}/:send']['post']['operationId'] == 'SendToAll'
        assert 'azure-webpubsub' in a.control('GET', '/_simulator/v1/capabilities')['azureMessaging']['services']
    print('Web PubSub passed: groups, permissions, filters, simple clients, refusals, two teams, restart, stop, network rules, deletion')


if __name__ == '__main__':
    main()
