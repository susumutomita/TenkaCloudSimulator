"""Drive the Amazon DocumentDB control-plane lifecycle through the boto3 docdb client.

Run by hand (no CI step runs it): catalog_fixtures/rds.json and docdb.json are the
fixture lifecycles. This script adds two teams with separate processes,
databases and tokens, a participant whose identity policy is evaluated before
any change, a restart while a cluster is stopping, instance membership, a
delete with a final snapshot, and a check that no endpoint or port is ever
returned. It needs dist/tenkacloud-simulator and the pinned boto3.
"""
import tempfile
import time
import urllib.error
import urllib.request

from aws_catalog import Team, refused


def wait_for(read, path, want):
    expires = time.monotonic() + 30
    while True:
        value = read()
        for key in path:
            value = value[key]
        if value == want:
            return
        assert time.monotonic() < expires, (path, want, value)
        time.sleep(0.25)


def cluster_status(docdb, name, want):
    wait_for(lambda: docdb.describe_db_clusters(DBClusterIdentifier=name), ['DBClusters', 0, 'Status'], want)


def snapshot_status(docdb, name, want):
    wait_for(lambda: docdb.describe_db_cluster_snapshots(DBClusterSnapshotIdentifier=name), ['DBClusterSnapshots', 0, 'Status'], want)


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-docdb-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-docdb-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            docdb = a.client('docdb')
            created = docdb.create_db_cluster(DBClusterIdentifier='Orders', Engine='docdb', MasterUsername='orders_admin')['DBCluster']
            assert created['Status'] == 'creating' and created['DBClusterIdentifier'] == 'orders', created
            for absent in ('Endpoint', 'ReaderEndpoint', 'Port'):
                assert absent not in created, 'no endpoint or port is served: ' + absent
            for name in ('orders-1', 'orders-2'):
                docdb.create_db_instance(DBInstanceIdentifier=name, DBInstanceClass='db.r6g.large', Engine='docdb', DBClusterIdentifier='orders')
            refused('DBClusterNotFoundFault', lambda: docdb.create_db_instance(
                DBInstanceIdentifier='orphan', DBInstanceClass='db.r6g.large', Engine='docdb', DBClusterIdentifier='missing'), 404)
            refused('InvalidDBClusterStateFault', lambda: docdb.create_db_cluster_snapshot(
                DBClusterSnapshotIdentifier='too-early', DBClusterIdentifier='orders'), 400)
            # The official docdb waiter polls DescribeDBInstances.
            docdb.get_waiter('db_instance_available').wait(DBInstanceIdentifier='orders-2', WaiterConfig={'Delay': 1, 'MaxAttempts': 20})
            cluster_status(docdb, 'orders', 'available')
            members = docdb.describe_db_clusters(DBClusterIdentifier='orders')['DBClusters'][0]['DBClusterMembers']
            assert [(m['DBInstanceIdentifier'], m['IsClusterWriter']) for m in members] == [('orders-1', True), ('orders-2', False)], members

            # Team B has its own process, database and token authority.
            other = b.client('docdb')
            assert other.describe_db_clusters()['DBClusters'] == [] and other.describe_db_cluster_snapshots()['DBClusterSnapshots'] == []
            refused('DBClusterNotFoundFault', lambda: other.stop_db_cluster(DBClusterIdentifier='orders'), 404)
            foreign = urllib.request.Request(b.endpoint + '/', data=b'Action=DescribeDBClusters&Version=2014-10-31', method='POST', headers={
                'X-Simulator-Token': a.token, 'X-Simulator-Service': 'rds', 'X-Simulator-Region': 'us-east-1',
                'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8'})
            try:
                urllib.request.urlopen(foreign, timeout=5)
                raise AssertionError('a token from another team was accepted')
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code

            # A participant identity policy is evaluated before any change.
            a.control('PUT', '/_simulator/v1/iam/principals/docdb-reader/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['rds:Describe*'], 'Resource': '*'}]})
            reader = a.client('docdb', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'docdb-reader'})['AccessToken'])
            assert len(reader.describe_db_clusters()['DBClusters']) == 1
            for denied in (lambda: reader.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='denied', DBClusterIdentifier='orders'),
                           lambda: reader.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='denied', DBClusterIdentifier='missing'),
                           lambda: reader.stop_db_cluster(DBClusterIdentifier='orders'),
                           lambda: reader.delete_db_cluster(DBClusterIdentifier='orders', FinalDBSnapshotIdentifier='denied')):
                refused('AccessDenied', denied, 403)
            assert docdb.describe_db_cluster_snapshots()['DBClusterSnapshots'] == []
            # Snapshots but not tags: a tagged snapshot is refused, an untagged one is taken.
            a.control('PUT', '/_simulator/v1/iam/principals/docdb-operator/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['rds:Describe*', 'rds:CreateDBClusterSnapshot', 'rds:StopDBCluster'], 'Resource': '*'}]})
            operator = a.client('docdb', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'docdb-operator'})['AccessToken'])
            refused('AccessDenied', lambda: operator.create_db_cluster_snapshot(
                DBClusterSnapshotIdentifier='tagged', DBClusterIdentifier='orders', Tags=[{'Key': 'k', 'Value': 'v'}]), 403)
            assert docdb.describe_db_cluster_snapshots()['DBClusterSnapshots'] == []
            taken = operator.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='Before-Stop', DBClusterIdentifier='orders')['DBClusterSnapshot']
            assert taken['Status'] == 'creating' and taken['DBClusterSnapshotIdentifier'] == 'before-stop' and taken['SnapshotType'] == 'manual', taken
            assert operator.stop_db_cluster(DBClusterIdentifier='orders')['DBCluster']['Status'] == 'stopping'

            # A restart in the middle of the stop changes nothing: the clock decides.
            a.stop()
            a.start()
            docdb = a.client('docdb')
            cluster_status(docdb, 'orders', 'stopped')
            assert docdb.describe_db_instances(DBInstanceIdentifier='orders-1')['DBInstances'][0]['DBInstanceStatus'] == 'stopped'
            snapshot_status(docdb, 'before-stop', 'available')
            refused('InvalidDBClusterStateFault', lambda: docdb.modify_db_cluster(DBClusterIdentifier='orders', BackupRetentionPeriod=2), 400)
            refused('InvalidDBClusterStateFault', lambda: docdb.delete_db_instance(DBInstanceIdentifier='orders-2'), 400)
            assert docdb.start_db_cluster(DBClusterIdentifier='orders')['DBCluster']['Status'] == 'starting'
            cluster_status(docdb, 'orders', 'available')

            # Instances first; then the final snapshot is taken with the delete, or nothing is deleted.
            refused('InvalidDBClusterStateFault', lambda: docdb.delete_db_cluster(DBClusterIdentifier='orders', SkipFinalSnapshot=True), 400)
            for name in ('orders-1', 'orders-2'):
                assert docdb.delete_db_instance(DBInstanceIdentifier=name)['DBInstance']['DBInstanceStatus'] == 'deleting'
            refused('DBClusterSnapshotAlreadyExistsFault', lambda: docdb.delete_db_cluster(DBClusterIdentifier='orders', FinalDBSnapshotIdentifier='before-stop'), 400)
            assert docdb.describe_db_clusters(DBClusterIdentifier='orders')['DBClusters'][0]['Status'] == 'available'
            assert docdb.delete_db_cluster(DBClusterIdentifier='orders', FinalDBSnapshotIdentifier='orders-final')['DBCluster']['Status'] == 'deleting'
            refused('DBClusterNotFoundFault', lambda: docdb.describe_db_clusters(DBClusterIdentifier='orders'), 404)
            snapshot_status(docdb, 'orders-final', 'available')
            assert {s['DBClusterSnapshotIdentifier'] for s in docdb.describe_db_cluster_snapshots(DBClusterIdentifier='orders')['DBClusterSnapshots']} == {'before-stop', 'orders-final'}
            refused('UnknownOperationException', lambda: docdb.restore_db_cluster_from_snapshot(
                DBClusterIdentifier='restored', SnapshotIdentifier='orders-final', Engine='docdb'), 501)

            # Cleanup through the native operations.
            for name in ('before-stop', 'orders-final'):
                docdb.delete_db_cluster_snapshot(DBClusterSnapshotIdentifier=name)
            assert docdb.describe_db_cluster_snapshots()['DBClusterSnapshots'] == [] and docdb.describe_db_instances()['DBInstances'] == []
            print('Amazon DocumentDB control-plane lifecycle passed')
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


if __name__ == '__main__':
    main()
