"""Azure Cosmos DB for NoSQL through the official azure-cosmos client.

Every operation of the data plane is called on the built simulator: the normal
use, the refusals, a restart, a second team, and the deletion of a container.
"""
from contextlib import closing
import signal
import sqlite3
import time
from urllib.parse import urlsplit

from azure.core import MatchConditions
from azure.core.pipeline.transport import RequestsTransport
from azure.cosmos import CosmosClient
from azure.cosmos.partition_key import NonePartitionKeyValue
import requests
from requests.adapters import HTTPAdapter

from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider, refused, teams

ACCOUNT, DATABASE = 'acct', 'shop'
FIXTURE = 'cHVibGljIGZpeHR1cmUsIG5vdCBhIGtleQ=='  # "public fixture, not a key"
ORDERS = [
    {'id': '1', 'city': 'Oslo', 'total': 50, 'lines': [{'sku': 'a', 'count': 2}, {'sku': 'b', 'count': 1}], 'note': 'テーブル😀'},
    {'id': '2', 'city': 'Rome', 'total': 25.5, 'lines': [{'sku': 'b', 'count': 4}]},
    {'id': '3', 'city': 'Oslo', 'total': 7, 'lines': []},
]


WRONG = []


class Simulator(HTTPAdapter):
    """Sends to the simulator of the team only, without the signature of the client."""

    def __init__(self, team, token, signed):
        super().__init__()
        self.team, self.token, self.signed = team, token, signed

    def send(self, request, **options):
        target = urlsplit(request.url)
        assert (target.scheme, target.netloc) == ('http', f'127.0.0.1:{self.team.port}'), 'the client left its simulator'
        assert request.headers['Authorization'].startswith('type%3Dmaster')
        # The client checks its endpoint in the background, and hides a failure there.
        if target.path.count('/_simulator/') != 1:
            WRONG.append(target.path)
        if not self.signed:
            del request.headers['Authorization']
        if self.token:
            request.headers['X-Simulator-Token'] = self.token
        return super().send(request, **options)


def connect(team, token=None, signed=False, account=ACCOUNT):
    session = requests.Session()
    session.trust_env = False
    session.adapters.clear()
    session.mount('http://', Simulator(team, team.token if token is None else token, signed))
    return CosmosClient(f'{team.endpoint}/_simulator/providers/azure-cosmos/{account}', FIXTURE,
                        transport=RequestsTransport(session=session, use_env_settings=False), retry_total=0)


def orders(team, name='orders'):
    return connect(team).get_database_client(DATABASE).get_container_client(name)


def create(team, container='orders', **more):
    """Create the account, the database and a container through Azure Resource Manager."""
    c = management(team, 'cosmosdb')
    c.database_accounts.begin_create_or_update(GROUP, ACCOUNT, {'location': 'eastus', 'kind': 'GlobalDocumentDB', 'properties': {
        'databaseAccountOfferType': 'Standard', 'locations': [{'locationName': 'eastus', 'failoverPriority': 0}]}}).result()
    c.sql_resources.begin_create_update_sql_database(GROUP, ACCOUNT, DATABASE, {'properties': {'resource': {'id': DATABASE}}}).result()
    c.sql_resources.begin_create_update_sql_container(GROUP, ACCOUNT, DATABASE, container, {'properties': {'resource': {
        'id': container, 'partitionKey': {'paths': ['/city'], 'kind': 'Hash', 'version': 2}, **more}}}).result()
    return c


def documents(team):
    client = connect(team)
    assert [d['id'] for d in client.list_databases()] == [DATABASE]
    database = client.get_database_client(DATABASE)
    assert database.read()['_colls'] == 'colls/' and [c['id'] for c in database.list_containers()] == ['orders', 'short']
    container = database.get_container_client('orders')
    assert container.read()['partitionKey']['paths'] == ['/city']
    refused(404, database.get_container_client('none').read)

    for order in ORDERS:
        created = container.create_item(order)
        assert {k: v for k, v in created.items() if not k.startswith('_')} == order and abs(created['_ts'] - time.time()) < 300
    refused(409, container.create_item, ORDERS[0])
    got = container.read_item('1', 'Oslo')
    assert got['note'] == 'テーブル😀'
    refused(404, container.read_item, '1', 'Rome')
    changed = container.replace_item('1', {**got, 'total': 51}, etag=got['_etag'], match_condition=MatchConditions.IfNotModified)
    assert changed['total'] == 51 and changed['_rid'] == got['_rid'] and changed['_etag'] != got['_etag']
    refused(412, container.replace_item, '1', got, etag=got['_etag'], match_condition=MatchConditions.IfNotModified)
    refused(412, container.delete_item, '1', 'Oslo', etag=got['_etag'], match_condition=MatchConditions.IfNotModified)
    refused(400, container.upsert_item, {'city': 'Oslo'})
    assert container.upsert_item({'id': '4', 'city': 'Oslo'})['id'] == '4' and container.upsert_item({'id': '4', 'city': 'Oslo', 'total': 1})['total'] == 1
    container.delete_item('4', 'Oslo')
    refused(404, container.delete_item, '4', 'Oslo')
    container.create_item({'id': 'none'})
    assert container.read_item('none', NonePartitionKeyValue)['id'] == 'none'
    container.delete_item('none', NonePartitionKeyValue)
    assert [len(list(page)) for page in container.read_all_items(max_item_count=2).by_page()] == [2, 1]
    container.create_item({'id': 'large', 'city': 'Oslo', 'v': 'x' * 1_900_000})
    container.delete_item('large', 'Oslo')
    refused(413, container.create_item, {'id': 'large', 'city': 'Oslo', 'v': 'x' * (2 << 20)})

    refused(501, container.patch_item, '1', 'Oslo', [{'op': 'set', 'path': '/total', 'value': 1}])
    refused(501, container.execute_item_batch, [('read', ('1',))], 'Oslo')
    refused(501, lambda: list(container.query_items_change_feed()))
    refused(501, client.create_database, 'other')
    refused(501, database.create_container, 'other', {'paths': ['/a'], 'kind': 'Hash'})
    refused(501, database.delete_container, 'orders')


def queries(team):
    container = orders(team)

    def ask(query, **options):
        options = options or {'enable_cross_partition_query': True}
        return list(container.query_items(query, **options))

    assert ask('SELECT VALUE c.id FROM c WHERE c.total > @least', parameters=[{'name': '@least', 'value': 10}], enable_cross_partition_query=True) == ['1', '2']
    assert ask('SELECT VALUE c.id FROM c', partition_key='Oslo') == ['1', '3']
    assert ask('SELECT c.id, l.sku FROM c JOIN l IN c.lines WHERE l.count > 1') == [{'id': '1', 'sku': 'a'}, {'id': '2', 'sku': 'b'}]
    assert ask('SELECT VALUE c.id FROM c ORDER BY c.total DESC') == ['1', '2', '3']
    assert ask('SELECT c.city, COUNT(1) AS n, SUM(c.total) AS total FROM c GROUP BY c.city') == [{'city': 'Oslo', 'n': 2, 'total': 58}, {'city': 'Rome', 'n': 1, 'total': 25.5}]
    assert ask('SELECT VALUE SUM(l.count) FROM c JOIN l IN c.lines') == [7]
    assert ask('SELECT DISTINCT VALUE c.city FROM c') == ['Oslo', 'Rome']
    assert ask('SELECT VALUE c.id FROM c WHERE EXISTS(SELECT VALUE l FROM l IN c.lines WHERE l.sku LIKE "b%") AND c.note != "x"') == ['1']
    assert ask('SELECT TOP 1 * FROM c')[0]['note'] == 'テーブル😀'

    pages = container.query_items('SELECT VALUE c.id FROM c', partition_key='Oslo', max_item_count=1).by_page()
    assert list(next(pages)) == ['1']
    rest = container.query_items('SELECT VALUE c.id FROM c', partition_key='Oslo', max_item_count=1).by_page(pages.continuation_token)
    assert [list(page) for page in rest] == [['3']]
    for wrong in ('SELECT * FROM', 'SELECT VALUE FOO(1)', 'SELECT VALUE x.id FROM c', 'SELECT VALUE c.order FROM c'):
        refused(400, ask, wrong)


def main():
    with teams() as (a, b):
        create(a)
        create(a, 'short', defaultTtl=2)
        documents(a)
        queries(a)

        short = orders(a, 'short')
        short.create_item({'id': 'soon', 'city': 'Oslo'})
        short.create_item({'id': 'never', 'city': 'Oslo', 'ttl': -1})
        time.sleep(3.1)
        assert [d['id'] for d in short.read_all_items()] == ['never']

        for token, status in ((outsider(a), 403), ('', 401), (b.token, 401)):
            refused(status, connect, a, token)
        refused(401, connect, a, signed=True)
        refused(404, connect, a, account='none')
        create(b)
        assert not list(orders(b).read_all_items()), 'a team sees the documents of another team'

        process, a.process = a.process, None
        process.send_signal(signal.SIGTERM)
        _, log = process.communicate(timeout=10)
        assert process.returncode == 0 and b'Oslo' not in log
        a.start()
        assert orders(a).read_item('1', 'Oslo')['total'] == 51
        queries_after = list(orders(a).query_items('SELECT VALUE COUNT(1) FROM c', enable_cross_partition_query=True))
        assert queries_after == [3], queries_after

        cosmosdb = management(a, 'cosmosdb')
        cosmosdb.sql_resources.begin_delete_sql_container(GROUP, ACCOUNT, DATABASE, 'orders').result()
        refused(404, orders(a).read_item, '1', 'Oslo')
        create(a)
        assert not list(orders(a).read_all_items())
        orders(a).create_item(ORDERS[0])
        cosmosdb.database_accounts.begin_delete(GROUP, ACCOUNT).result()
        refused(404, connect, a)
        a.stop()
        with closing(sqlite3.connect(a.database)) as state:
            assert state.execute('SELECT count(*) FROM azure_cosmos_documents').fetchone() == (0,)
    assert not WRONG, WRONG
    print('Cosmos DB passed: documents, entity tags, lifetimes, queries, pages, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
