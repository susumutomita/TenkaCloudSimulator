"""Read and write rows of Amazon Keyspaces with the DataStax Python driver and
the SigV4 plugin of Amazon Keyspaces against the built simulator, across a
restart, with refused identities, and until the keyspace is deleted. Run it by
hand: it needs cassandra-driver and cassandra-sigv4, which CI does not install."""
import datetime
import json
import ssl
import tempfile
import time
import urllib.request
import uuid
from decimal import Decimal

import boto3
from aws_catalog import Team
from cassandra import ConsistencyLevel, InvalidRequest, Unauthorized
from cassandra.auth import PlainTextAuthProvider
from cassandra.cluster import EXEC_PROFILE_DEFAULT, Cluster, ExecutionProfile, NoHostAvailable
from cassandra.query import BatchStatement, BatchType, SimpleStatement
from cassandra_sigv4.auth import SigV4AuthProvider

ACCOUNT = '000000000000'


def refused(kind, action, text=''):
    try:
        action()
    except kind as error:
        assert text in str(error), error
        return
    raise AssertionError('expected ' + kind.__name__)


def ports(team):
    return [p for p in team.control('GET', '/_simulator/v1/local-ports')['ports'] if p['protocol'] == 'cql']


def wait_for(check):
    for _ in range(100):
        if check():
            return
        time.sleep(0.1)
    raise AssertionError('waited 10 seconds in vain')


def connect(team, auth, **options):
    wait_for(lambda: ports(team))
    port = ports(team)[0]
    assert port['tls'] and port['address'] == '127.0.0.1', port
    authority = team.directory / 'ca.pem'
    with urllib.request.urlopen(urllib.request.Request(team.endpoint + '/_simulator/v1/local-ports/ca.pem',
                                                       headers={'X-Simulator-Token': team.token})) as response:
        authority.write_bytes(response.read())
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.load_verify_locations(authority)
    profile = ExecutionProfile(consistency_level=ConsistencyLevel.LOCAL_QUORUM, request_timeout=20)
    cluster = Cluster(['127.0.0.1'], port=port['port'], auth_provider=auth, ssl_context=context,
                      ssl_options={'server_hostname': 'localhost'}, connect_timeout=5,
                      execution_profiles={EXEC_PROFILE_DEFAULT: profile}, **options)
    return cluster, cluster.connect()


def identity(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statements})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def role_session(team):
    """The temporary credentials of a role that may use every table."""
    def operator(name):
        return boto3.client(name, endpoint_url=team.endpoint, region_name='us-east-1', aws_access_key_id='TCSIMOPERATOR', aws_secret_access_key=team.token)
    trust = {'Version': '2012-10-17', 'Statement': {'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'AWS': 'arn:aws:iam::999999999999:root'}}}
    allow = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'cassandra:Select', 'Resource': '*'}]}
    role = operator('iam').create_role(RoleName='app', AssumeRolePolicyDocument=json.dumps(trust))['Role']['Arn']
    operator('iam').put_role_policy(RoleName='app', PolicyName='read', PolicyDocument=json.dumps(allow))
    return operator('sts').assume_role(RoleArn=role, RoleSessionName='drill')['Credentials']


def signing(keys, secret=None):
    return SigV4AuthProvider(boto3.Session(aws_access_key_id=keys['AccessKeyId'], aws_secret_access_key=secret or keys['SecretAccessKey'],
                                           aws_session_token=keys['SessionToken'], region_name='us-east-1'))


def rows(result):
    return [tuple(row) for row in result]


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            assert ports(team) == []
            sdk = team.client('keyspaces')
            sdk.create_keyspace(keyspaceName='shop')
            operator = PlainTextAuthProvider('operator', team.token)
            # Without protocol_version the driver starts at 5 and has to come down.
            cluster, cql = connect(team, operator)
            assert cluster.protocol_version == 4, cluster.protocol_version
            cql.execute("CREATE TABLE shop.orders (customer text, day date, id timeuuid, total decimal, tags set<text>, seen timestamp,"
                        " PRIMARY KEY ((customer), day, id)) WITH CLUSTERING ORDER BY (day DESC, id ASC) AND default_time_to_live = 86400")
            assert [c['name'] for c in sdk.get_table(keyspaceName='shop', tableName='orders')['schemaDefinition']['clusteringKeys']] == ['day', 'id']
            assert cluster.metadata.keyspaces['shop'].tables['orders'].primary_key[1].name == 'day'
            assert rows(cql.execute("SELECT status FROM system_schema_mcs.tables WHERE keyspace_name='shop' AND table_name='orders'")) == [('ACTIVE',)]

            cql.set_keyspace('shop')
            insert = cql.prepare('INSERT INTO orders (customer, day, id, total, tags, seen) VALUES (?, ?, ?, ?, ?, ?)')
            start, seen = datetime.date(2026, 1, 1), datetime.datetime(2026, 1, 2, 3, 4, 5)
            for number in range(25):
                cql.execute(insert, ('ada', start + datetime.timedelta(days=number), uuid.uuid1(), Decimal(number) / 4, {'b', 'a'}, seen))
            some = cql.prepare('SELECT day, total, tags, seen FROM orders WHERE customer = ? AND day >= ? AND day < ?')
            some.fetch_size = 3
            got = rows(cql.execute(some, ('ada', start, start + datetime.timedelta(days=8))))
            assert [row[1] for row in got] == [Decimal(n) / 4 for n in reversed(range(8))], got
            assert got[0][2] == {'a', 'b'} and got[0][3] == seen, got[0]
            first = rows(cql.execute("SELECT total FROM orders WHERE customer='ada' ORDER BY day ASC LIMIT 2"))
            assert first == [(Decimal(0),), (Decimal('0.25'),)], first
            assert rows(cql.execute("SELECT COUNT(*) FROM orders WHERE customer='ada'")) == [(25,)]
            assert 0 < rows(cql.execute("SELECT TTL(total) FROM orders LIMIT 1"))[0][0] <= 86400

            cql.execute("CREATE TABLE users (name text PRIMARY KEY, age int, big varint)")
            assert cql.execute("INSERT INTO users (name, age) VALUES ('ada', 36) IF NOT EXISTS").was_applied
            again = cql.execute("INSERT INTO users (name, age) VALUES ('ada', 1) IF NOT EXISTS").one()
            assert not again.applied and again.age == 36, again
            assert not cql.execute("UPDATE users SET age = 40 WHERE name = 'ada' IF age > 36").was_applied
            assert cql.execute("UPDATE users SET age = 37 WHERE name = 'ada' IF age = 36").was_applied
            batch = BatchStatement(BatchType.LOGGED)
            update = cql.prepare('UPDATE users SET age = ?, big = ? WHERE name = ?')
            batch.add(update, (85, -10 ** 38, 'grace'))
            batch.add('DELETE age FROM users WHERE name = %s', ('ada',))
            cql.execute(batch)
            assert sorted(rows(cql.execute('SELECT name, age, big FROM users'))) == [('ada', None, None), ('grace', 85, -10 ** 38)]
            cql.execute('CREATE TYPE place (Street text, "City" text)')
            cql.execute('CREATE TABLE homes (name text PRIMARY KEY, at frozen<place>)')
            both = cql.prepare('BEGIN BATCH UPDATE users SET age = ? WHERE name = ? IF age = ?; INSERT INTO homes (name, at) VALUES (?, {STREET: ?, "City": ?}); APPLY BATCH')
            assert not cql.execute(both, (1, 'grace', 1, 'grace', 'a', 'b')).was_applied
            assert cql.execute(both, (85, 'grace', 85, 'grace', 'a', 'b')).was_applied
            home = cql.execute('SELECT at FROM homes').one().at
            assert (home.street, home.City) == ('a', 'b'), home

            refused(InvalidRequest, lambda: cql.execute(SimpleStatement("DELETE FROM users WHERE name='ada'", consistency_level=ConsistencyLevel.ONE)), 'LOCAL_QUORUM')
            refused(InvalidRequest, lambda: cql.execute("SELECT * FROM users WHERE age = 85 ALLOW FILTERING"), 'ALLOW FILTERING')
            refused(InvalidRequest, lambda: cql.execute("UPDATE users USING TTL 60 SET age = 1 WHERE name = 'ada'"), 'Time to Live')
            refused(NoHostAvailable, lambda: connect(team, PlainTextAuthProvider('operator', team.token[:-1])))
            refused(NoHostAvailable, lambda: connect(team, PlainTextAuthProvider('TCSIMCATALOG', 'dummy-local-only')))

            # The SigV4 plugin, on version 3 as well.
            keys = role_session(team)
            for version in (3, 4):
                signed, session = connect(team, signing(keys), protocol_version=version)
                refused(Unauthorized, lambda: session.execute("DELETE FROM shop.users WHERE name='ada'"))
                assert rows(session.execute("SELECT age FROM shop.users WHERE name='grace'")) == [(85,)]
                assert session.execute("SELECT day FROM shop.orders LIMIT 1").one().day == start + datetime.timedelta(days=24)
                signed.shutdown()
            refused(NoHostAvailable, lambda: connect(team, signing(keys, 'x' * 40)))

            base = f'arn:aws:cassandra:us-east-1:{ACCOUNT}:/keyspace/'
            reader, reading = connect(team, PlainTextAuthProvider('reader', identity(team, 'reader', [
                {'Effect': 'Allow', 'Action': 'cassandra:Select', 'Resource': [base + 'system*', base + 'shop/table/users']}])))
            assert len(rows(reading.execute('SELECT * FROM shop.users'))) == 2
            refused(Unauthorized, lambda: reading.execute("DELETE FROM shop.users WHERE name='ada'"), 'cassandra:Modify')
            refused(Unauthorized, lambda: reading.execute('SELECT * FROM shop.orders'), 'cassandra:Select')
            refused(Unauthorized, lambda: reading.execute('DROP TABLE shop.users'))
            refused(NoHostAvailable, lambda: connect(team, PlainTextAuthProvider('nobody', identity(team, 'nobody', [
                {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': '*'}]))))
            reader.shutdown()
            cluster.shutdown()

            team.stop()
            team.start()
            cluster, cql = connect(team, PlainTextAuthProvider('operator', team.token))
            assert rows(cql.execute("SELECT COUNT(*) FROM shop.orders WHERE customer='ada'")) == [(25,)]
            # A table created again under the same name has no old rows.
            cql.execute('DROP TABLE shop.users')
            cql.execute('CREATE TABLE shop.users (name text PRIMARY KEY, age int)')
            assert rows(cql.execute('SELECT * FROM shop.users')) == []
            team.client('keyspaces').delete_keyspace(keyspaceName='shop')
            wait_for(lambda: not ports(team))
            refused(Exception, lambda: cql.execute('SELECT * FROM system.local', timeout=3))
            cluster.shutdown()
        finally:
            if team.process:
                team.stop()
    print('keyspaces cql: ok')


if __name__ == '__main__':
    main()
