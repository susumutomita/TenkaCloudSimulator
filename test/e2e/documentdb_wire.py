"""Read and write documents in Amazon DocumentDB clusters with PyMongo.

No CI job starts it. It needs dist/tenkacloud-simulator, the pinned boto3 and
PyMongo 4. It shows what a user does: create a cluster, connect with an access
key over TLS, keep documents over a restart, and lose access and data when the
policy or the cluster goes, and take snapshots and make new clusters from them.
"""
import tempfile
import time
import urllib.request
from pathlib import Path

import boto3
import pymongo
from botocore.exceptions import ClientError
from bson import Decimal128, Int64, ObjectId
from pymongo.errors import AutoReconnect, BulkWriteError, DuplicateKeyError, OperationFailure, ServerSelectionTimeoutError
from pymongo.monitoring import ServerHeartbeatListener

from aws_catalog import Team


def wait_for(read):
    expires = time.monotonic() + 30
    while not (value := read()):
        assert time.monotonic() < expires, 'waited too long'
        time.sleep(0.25)
    return value


class Monitor(ServerHeartbeatListener):
    """Counts how often the driver loses the connection that it never signs in."""
    lost = 0

    def started(self, event):
        pass

    succeeded = started

    def failed(self, event):
        self.lost += 1


def endpoint(rds, name):
    """The address of a cluster, once clients can connect."""
    cluster = wait_for(lambda: next((c for c in rds.describe_db_clusters(DBClusterIdentifier=name)['DBClusters'] if 'Port' in c), None))
    assert cluster['Endpoint'] == '127.0.0.1' and 'ReaderEndpoint' not in cluster, cluster
    return cluster['Port']


def refused(code, function):
    try:
        function()
    except OperationFailure as error:
        assert error.code == code, (code, error.code, error.details)
        return
    raise AssertionError(f'expected error {code}')


def documents(db):
    """What an application does with a collection."""
    people = db.people
    first = people.insert_one({'name': 'Ada', 'age': 36, 'tags': ['math', 'code'], 'at': {'city': 'London'}}).inserted_id
    assert isinstance(first, ObjectId)
    people.insert_many([{'_id': n, 'name': f'p{n}', 'age': n, 'tags': [n % 3], 'big': Int64(n), 'price': Decimal128('1.50')} for n in range(300)])
    assert people.find_one({'tags': 'code', 'at.city': 'London'}, {'name': 1, '_id': 0}) == {'name': 'Ada'}
    # 101 documents come first, and getMore brings the others.
    assert [d['_id'] for d in people.find({'_id': {'$gte': 0}}).sort('age', -1).batch_size(50)] == list(range(299, -1, -1))
    assert [d['age'] for d in people.find({'age': {'$in': [3, 5]}, 'name': {'$regex': '^P', '$options': 'i'}}, sort=[('age', 1)], skip=1, limit=1)] == [5]
    assert people.count_documents({'price': 1.5}) == 300 and people.estimated_document_count() == 301
    assert {str(tag) for tag in people.distinct('tags')} == {'0', '1', '2', 'code', 'math'}

    changed = people.update_one({'_id': 1}, {'$set': {'at.city': 'Paris'}, '$inc': {'age': 10}, '$push': {'tags': 'x'}, '$unset': {'name': ''}})
    assert (changed.matched_count, changed.modified_count) == (1, 1)
    assert people.find_one({'_id': 1}, {'price': 0}) == {'_id': 1, 'age': 11, 'tags': [1, 'x'], 'big': 1, 'at': {'city': 'Paris'}}
    assert people.update_many({'_id': {'$lt': 10}}, {'$addToSet': {'tags': 1}, '$pull': {'none': 1}}).modified_count == 7
    assert people.update_one({'_id': 'new'}, {'$setOnInsert': {'n': 1}, '$set': {'m': 2}}, upsert=True).upserted_id == 'new'
    assert people.replace_one({'_id': 'new'}, {'z': 1}).modified_count == 1 and people.find_one({'_id': 'new'}) == {'_id': 'new', 'z': 1}
    assert people.find_one_and_update({'_id': 'new'}, {'$inc': {'z': 1}}, return_document=pymongo.ReturnDocument.AFTER) == {'_id': 'new', 'z': 2}
    assert people.find_one_and_delete({'z': 2}) == {'_id': 'new', 'z': 2} and people.find_one({'_id': 'new'}) is None
    assert people.delete_many({'_id': {'$gte': 290}}).deleted_count == 10

    groups = list(people.aggregate([
        {'$match': {'_id': {'$gte': 0, '$lt': 9}}}, {'$project': {'left': {'$literal': 1}, 'tag': '$tags', 'big': 1}},
        {'$sort': {'_id': 1}}, {'$group': {'_id': '$left', 'n': {'$sum': 1}, 'total': {'$sum': '$big'}, 'mean': {'$avg': '$big'}, 'ids': {'$push': '$_id'}}}]))
    assert groups == [{'_id': 1, 'n': 9, 'total': 36, 'mean': 4.0, 'ids': list(range(9))}], groups

    # The insert goes on after a duplicate only when it is not ordered.
    assert people.create_index([('email', 1)], unique=True, sparse=True) == 'email_1'
    people.insert_one({'email': 'a@example.invalid'})
    try:
        people.insert_one({'email': 'a@example.invalid'})
        raise AssertionError('a second document with an equal key of a unique index was stored')
    except DuplicateKeyError as error:
        assert error.details['keyValue'] == {'email': 'a@example.invalid'}
    for ordered, want in ((True, 1), (False, 2)):
        try:
            db.batch.insert_many([{'_id': 1}, {'_id': 1}, {'_id': 2}], ordered=ordered)
            raise AssertionError('a duplicate _id was stored')
        except BulkWriteError as error:
            assert error.details['nInserted'] == want and error.details['writeErrors'][0]['index'] == 1, error.details
        db.batch.drop()
    assert set(people.index_information()) == {'_id_', 'email_1'}
    people.drop_index('email_1')
    assert db.list_collection_names() == ['people']

    refused(304, lambda: list(people.aggregate([{'$lookup': {}}])))
    refused(303, lambda: people.find_one({'$where': 'true'}))
    refused(59, lambda: db.command('mapReduce', 'people'))
    refused(303, lambda: people.create_index('age', expireAfterSeconds=10))


def available(rds, snapshot):
    return wait_for(lambda: next((s for s in rds.describe_db_cluster_snapshots(DBClusterSnapshotIdentifier=snapshot)['DBClusterSnapshots'] if s['Status'] == 'available'), None))


def with_instance(rds, cluster):
    rds.create_db_instance(DBInstanceIdentifier=cluster + '-1', DBInstanceClass='db.r6g.large', Engine='docdb', DBClusterIdentifier=cluster)


def snapshots(rds, denied, stranger, client):
    """New clusters from a snapshot, from its copy and from the cluster itself."""
    with client() as orders:
        orders.shop.notes.create_index('code', unique=True)
        orders.shop.notes.insert_one({'_id': 1, 'code': 'a'})
        taken = rds.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='day-1', DBClusterIdentifier='orders')['DBClusterSnapshot']
        assert (taken['Status'], taken['PercentProgress']) == ('creating', 0), taken
        orders.shop.drop_collection('notes')
    assert available(rds, 'day-1')['PercentProgress'] == 100
    restore = dict(DBClusterIdentifier='back', SnapshotIdentifier='day-1', Engine='docdb')
    copy = dict(SourceDBClusterSnapshotIdentifier='day-1', TargetDBClusterSnapshotIdentifier='day-2')
    clone = dict(DBClusterIdentifier='twin', SourceDBClusterIdentifier='orders', RestoreType='copy-on-write', UseLatestRestorableTime=True)
    for error, function, request in (
            ('AccessDenied', denied.restore_db_cluster_from_snapshot, restore),
            ('AccessDenied', denied.copy_db_cluster_snapshot, copy),
            ('AccessDenied', denied.restore_db_cluster_to_point_in_time, clone),
            ('DBClusterSnapshotNotFoundFault', stranger.restore_db_cluster_from_snapshot, restore),
            ('DBClusterNotFoundFault', stranger.restore_db_cluster_to_point_in_time, clone),
            ('InvalidParameterValue', rds.restore_db_cluster_to_point_in_time, {**clone, 'UseLatestRestorableTime': False})):
        try:
            function(**request)
            raise AssertionError(f'expected {error}')
        except ClientError as answer:
            assert answer.response['Error']['Code'] == error, answer.response
    rds.copy_db_cluster_snapshot(**copy)
    available(rds, 'day-2')
    rds.delete_db_cluster_snapshot(DBClusterSnapshotIdentifier='day-1')
    assert rds.restore_db_cluster_from_snapshot(**{**restore, 'SnapshotIdentifier': 'day-2'})['DBCluster']['Status'] == 'creating'
    rds.delete_db_cluster_snapshot(DBClusterSnapshotIdentifier='day-2')
    assert rds.restore_db_cluster_to_point_in_time(**clone)['DBCluster']['EngineVersion'] == '5.0.0'
    for cluster in ('back', 'twin'):
        with_instance(rds, cluster)


def restored(client):
    with client('back') as back, client('twin') as twin:
        assert back.shop.people.count_documents({}) == twin.shop.people.count_documents({}) == 292
        assert list(back.shop.notes.find()) == [{'_id': 1, 'code': 'a'}] and twin.shop.list_collection_names() == ['people']
        try:
            back.shop.notes.insert_one({'code': 'a'})
            raise AssertionError('a restored unique index accepted a duplicate')
        except DuplicateKeyError:
            pass
        assert back.shop.people.delete_many({}).deleted_count == 292 and twin.shop.people.count_documents({}) == 292


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-documentdb-') as directory:
        team = Team(directory)
        team.start()
        try:
            rds = team.client('docdb')
            for name, version in (('orders', '5.0.0'), ('latest', '8.0.2')):
                rds.create_db_cluster(DBClusterIdentifier=name, Engine='docdb', EngineVersion=version, MasterUsername='unused')
                rds.create_db_instance(DBInstanceIdentifier=name + '-1', DBInstanceClass='db.r6g.large', Engine='docdb', DBClusterIdentifier=name)
            ca = str(Path(directory) / 'ca.pem')

            def client(name='orders', user='TCSIMOPERATOR', password=None, **options):
                with urllib.request.urlopen(urllib.request.Request(
                        team.endpoint + '/_simulator/v1/local-ports/ca.pem', headers={'X-Simulator-Token': team.token}), timeout=5) as answer:
                    Path(ca).write_bytes(answer.read())
                options = {'directConnection': True, 'retryWrites': False, 'serverSelectionTimeoutMS': 5000, **options}
                return pymongo.MongoClient('127.0.0.1', endpoint(rds, name), username=user, password=password or team.token, tls=True, tlsCAFile=ca, **options)

            port = endpoint(rds, 'orders')
            [instance] = rds.describe_db_instances(DBInstanceIdentifier='orders-1')['DBInstances']
            assert instance['Endpoint'] == {'Address': '127.0.0.1', 'Port': port}, instance

            # Both forms of a connection and both releases.
            with client() as direct:
                documents(direct.shop)
            with client(retryWrites=True) as retrying:
                refused(301, lambda: retrying.shop.people.insert_one({}))
            with client('latest', directConnection=False, replicaSet='rs0', retryWrites=True, authMechanism='SCRAM-SHA-256') as replica:
                documents(replica.shop)
                assert replica.server_info()['version'] == '8.0.2'
                with replica.start_session() as session:
                    session.start_transaction()
                    refused(303, lambda: replica.shop.people.insert_one({}, session=session))

            with client(authMechanism='SCRAM-SHA-1') as older:
                refused(301, lambda: older.shop.people.find_one())
            for user, password in (('TCSIMOPERATOR', 'wrong'), ('TCSIMNOBODY', 'wrong')):
                with client(user=user, password=password) as wrong:
                    refused(18, lambda: wrong.shop.people.find_one())
            with pymongo.MongoClient('127.0.0.1', endpoint(rds, 'orders'), tls=True, tlsCAFile=ca, directConnection=True) as nobody:
                refused(13, lambda: nobody.shop.people.find_one())

            # A role that may only describe the cluster cannot connect to it.
            operator = dict(endpoint_url=team.endpoint, region_name='us-east-1', aws_access_key_id='TCSIMOPERATOR', aws_secret_access_key=team.token)
            iam = boto3.client('iam', **operator)
            trust = '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::999999999999:root"},"Action":"sts:AssumeRole"}]}'
            role = iam.create_role(RoleName='app', AssumeRolePolicyDocument=trust)['Role']['Arn']

            def allow(action):
                iam.put_role_policy(RoleName='app', PolicyName='app', PolicyDocument=f'{{"Version":"2012-10-17","Statement":[{{"Effect":"Allow","Action":"{action}","Resource":"*"}}]}}')

            allow('rds:Describe*')
            key = boto3.client('sts', **operator).assume_role(RoleArn=role, RoleSessionName='app')['Credentials']
            with client(user=key['AccessKeyId'], password=key['SecretAccessKey']) as app:
                refused(13, lambda: app.shop.people.find_one())
                allow('rds:ModifyDBCluster')
                assert app.shop.people.count_documents({}) == 292
                # The next command after a change of the policy is refused.
                allow('rds:Describe*')
                refused(13, lambda: app.shop.people.find_one())

            team.control('PUT', '/_simulator/v1/iam/principals/reader/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['rds:Describe*'], 'Resource': '*'}]})
            denied = team.client('docdb', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken'])
            with tempfile.TemporaryDirectory(prefix='tcsim-documentdb-other-') as elsewhere:
                other = Team(elsewhere)
                other.start()
                try:
                    snapshots(rds, denied, other.client('docdb'), client)
                finally:
                    other.stop()

            team.stop()
            team.start()
            rds = team.client('docdb')
            monitor = Monitor()
            with client(event_listeners=[monitor]) as again:
                assert again.shop.people.count_documents({}) == 292
                time.sleep(25)  # the monitor asks every 10 seconds
                assert monitor.lost == 0, 'the server closed the connection of the monitor'
                assert again.shop.people.find_one({'_id': 2}, {'age': 1}) == {'_id': 2, 'age': 2}
                rds.stop_db_cluster(DBClusterIdentifier='orders')
                wait_for(lambda: 'Port' not in rds.describe_db_clusters(DBClusterIdentifier='orders')['DBClusters'][0])
                try:
                    again.shop.people.find_one()
                    raise AssertionError('a stopped cluster answered')
                except (AutoReconnect, OperationFailure, ServerSelectionTimeoutError):
                    pass
            rds.start_db_cluster(DBClusterIdentifier='orders')
            with client() as started:
                assert started.shop.people.count_documents({}) == 292
                rds.delete_db_instance(DBInstanceIdentifier='orders-1')
                rds.delete_db_cluster(DBClusterIdentifier='orders', SkipFinalSnapshot=True)
                try:
                    started.shop.people.find_one()
                    raise AssertionError('a deleted cluster answered')
                except (AutoReconnect, OperationFailure, ServerSelectionTimeoutError):
                    pass
            restored(client)
            # A new cluster of the same name has none of the old documents.
            rds.create_db_cluster(DBClusterIdentifier='orders', Engine='docdb', EngineVersion='5.0.0', MasterUsername='unused')
            rds.create_db_instance(DBInstanceIdentifier='orders-1', DBInstanceClass='db.r6g.large', Engine='docdb', DBClusterIdentifier='orders')
            with client() as fresh:
                assert fresh.list_database_names() == []
        finally:
            if team.process:
                team.stop()
    print('DocumentDB clients: documents, indexes, sign-in, IAM, restart, stop, deletion, snapshots and restores checked with PyMongo ' + pymongo.version)


if __name__ == '__main__':
    main()
