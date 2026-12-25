"""Drive the cluster lifecycle of Amazon DocumentDB and Amazon Neptune Database through
the boto3 docdb and neptune clients. Both send the same RDS actions.

The service-scripts job of a manual CI run starts it. catalog_fixtures/docdb.json, rds.json and neptune.json are the
fixture lifecycles. This script adds two teams with separate processes,
databases and tokens, a participant whose identity policy is evaluated before
any change, a restart while a cluster is stopping, instance membership, a
delete with a final snapshot, and a check that a creating cluster has no
endpoint or port. It needs dist/tenkacloud-simulator and the pinned boto3.
"""
import tempfile
import time
import urllib.error
import urllib.request

from aws_catalog import Team, refused
from aws_catalog_console import expect_record
from scalar_reference import Reference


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


def cluster_status(rds, name, want):
    wait_for(lambda: rds.describe_db_clusters(DBClusterIdentifier=name), ['DBClusters', 0, 'Status'], want)


def snapshot_status(rds, name, want):
    wait_for(lambda: rds.describe_db_cluster_snapshots(DBClusterSnapshotIdentifier=name), ['DBClusterSnapshots', 0, 'Status'], want)


def lifecycle(engine):
    with tempfile.TemporaryDirectory(prefix=f'tcsim-{engine}-a-') as a_dir, tempfile.TemporaryDirectory(prefix=f'tcsim-{engine}-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            rds = a.client(engine)
            created = rds.create_db_cluster(DBClusterIdentifier='Orders', Engine=engine, MasterUsername='orders_admin')['DBCluster']
            assert created['Status'] == 'creating' and created['DBClusterIdentifier'] == 'orders', created
            for absent in ('Endpoint', 'ReaderEndpoint', 'Port'):
                assert absent not in created, 'a creating cluster has no endpoint or port: ' + absent
            for name in ('orders-1', 'orders-2'):
                rds.create_db_instance(DBInstanceIdentifier=name, DBInstanceClass='db.r6g.large', Engine=engine, DBClusterIdentifier='orders')
            refused('DBClusterNotFoundFault', lambda: rds.create_db_instance(
                DBInstanceIdentifier='orphan', DBInstanceClass='db.r6g.large', Engine=engine, DBClusterIdentifier='missing'), 404)
            refused('InvalidDBClusterStateFault', lambda: rds.create_db_cluster_snapshot(
                DBClusterSnapshotIdentifier='too-early', DBClusterIdentifier='orders'), 400)
            # The official waiter of both clients polls DescribeDBInstances.
            rds.get_waiter('db_instance_available').wait(DBInstanceIdentifier='orders-2', WaiterConfig={'Delay': 1, 'MaxAttempts': 20})
            cluster_status(rds, 'orders', 'available')
            members = rds.describe_db_clusters(DBClusterIdentifier='orders')['DBClusters'][0]['DBClusterMembers']
            assert [(m['DBInstanceIdentifier'], m['IsClusterWriter']) for m in members] == [('orders-1', True), ('orders-2', False)], members

            # The API reference and the console read the same cluster.
            with Reference(a) as reference:
                [seen] = reference.query('rds', 'DescribeDBClusters', '2014-10-31').findall('DescribeDBClustersResult/DBClusters/DBCluster')
                assert (seen.findtext('DBClusterIdentifier'), seen.findtext('Engine'), seen.findtext('Status')) == ('orders', engine, 'available'), seen
                with reference.console('Amazon Relational Database Service') as page:
                    expect_record(page, {'Identifier': 'orders', 'Status': 'available', 'Instances': 'orders-1, orders-2'})

            # Team B has its own process, database and token authority.
            other = b.client(engine)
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
            a.control('PUT', '/_simulator/v1/iam/principals/cluster-reader/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['rds:Describe*'], 'Resource': '*'}]})
            reader = a.client(engine, token=a.control('POST', '/_simulator/v1/access', {'Principal': 'cluster-reader'})['AccessToken'])
            assert len(reader.describe_db_clusters()['DBClusters']) == 1
            for denied in (lambda: reader.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='denied', DBClusterIdentifier='orders'),
                           lambda: reader.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='denied', DBClusterIdentifier='missing'),
                           lambda: reader.stop_db_cluster(DBClusterIdentifier='orders'),
                           lambda: reader.delete_db_cluster(DBClusterIdentifier='orders', FinalDBSnapshotIdentifier='denied')):
                refused('AccessDenied', denied, 403)
            assert rds.describe_db_cluster_snapshots()['DBClusterSnapshots'] == []
            # Snapshots but not tags: a tagged snapshot is refused, an untagged one is taken.
            a.control('PUT', '/_simulator/v1/iam/principals/cluster-operator/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['rds:Describe*', 'rds:CreateDBClusterSnapshot', 'rds:StopDBCluster'], 'Resource': '*'}]})
            operator = a.client(engine, token=a.control('POST', '/_simulator/v1/access', {'Principal': 'cluster-operator'})['AccessToken'])
            refused('AccessDenied', lambda: operator.create_db_cluster_snapshot(
                DBClusterSnapshotIdentifier='tagged', DBClusterIdentifier='orders', Tags=[{'Key': 'k', 'Value': 'v'}]), 403)
            assert rds.describe_db_cluster_snapshots()['DBClusterSnapshots'] == []
            taken = operator.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='Before-Stop', DBClusterIdentifier='orders')['DBClusterSnapshot']
            assert taken['Status'] == 'creating' and taken['DBClusterSnapshotIdentifier'] == 'before-stop' and taken['SnapshotType'] == 'manual', taken
            assert operator.stop_db_cluster(DBClusterIdentifier='orders')['DBCluster']['Status'] == 'stopping'

            # A restart in the middle of the stop changes nothing: the clock decides.
            a.stop()
            a.start()
            rds = a.client(engine)
            cluster_status(rds, 'orders', 'stopped')
            assert rds.describe_db_instances(DBInstanceIdentifier='orders-1')['DBInstances'][0]['DBInstanceStatus'] == 'stopped'
            snapshot_status(rds, 'before-stop', 'available')
            refused('InvalidDBClusterStateFault', lambda: rds.modify_db_cluster(DBClusterIdentifier='orders', BackupRetentionPeriod=2), 400)
            refused('InvalidDBClusterStateFault', lambda: rds.delete_db_instance(DBInstanceIdentifier='orders-2'), 400)
            assert rds.start_db_cluster(DBClusterIdentifier='orders')['DBCluster']['Status'] == 'starting'
            cluster_status(rds, 'orders', 'available')

            # Instances first; then the final snapshot is taken with the delete, or nothing is deleted.
            refused('InvalidDBClusterStateFault', lambda: rds.delete_db_cluster(DBClusterIdentifier='orders', SkipFinalSnapshot=True), 400)
            for name in ('orders-1', 'orders-2'):
                assert rds.delete_db_instance(DBInstanceIdentifier=name)['DBInstance']['DBInstanceStatus'] == 'deleting'
            refused('DBClusterSnapshotAlreadyExistsFault', lambda: rds.delete_db_cluster(DBClusterIdentifier='orders', FinalDBSnapshotIdentifier='before-stop'), 400)
            assert rds.describe_db_clusters(DBClusterIdentifier='orders')['DBClusters'][0]['Status'] == 'available'
            assert rds.delete_db_cluster(DBClusterIdentifier='orders', FinalDBSnapshotIdentifier='orders-final')['DBCluster']['Status'] == 'deleting'
            refused('DBClusterNotFoundFault', lambda: rds.describe_db_clusters(DBClusterIdentifier='orders'), 404)
            snapshot_status(rds, 'orders-final', 'available')
            assert {s['DBClusterSnapshotIdentifier'] for s in rds.describe_db_cluster_snapshots(DBClusterIdentifier='orders')['DBClusterSnapshots']} == {'before-stop', 'orders-final'}
            restore = dict(DBClusterIdentifier='restored', SnapshotIdentifier='orders-final', Engine=engine)
            if engine == 'docdb':
                assert rds.restore_db_cluster_from_snapshot(**restore)['DBCluster']['Status'] == 'creating'
                cluster_status(rds, 'restored', 'available')
                rds.delete_db_cluster(DBClusterIdentifier='restored', SkipFinalSnapshot=True)
            else:
                refused('InvalidDBClusterSnapshotStateFault', lambda: rds.restore_db_cluster_from_snapshot(**restore), 400)

            # Cleanup through the native operations.
            for name in ('before-stop', 'orders-final'):
                rds.delete_db_cluster_snapshot(DBClusterSnapshotIdentifier=name)
            assert rds.describe_db_cluster_snapshots()['DBClusterSnapshots'] == [] and rds.describe_db_instances()['DBInstances'] == []
            print(engine + ' cluster lifecycle passed')
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


def main():
    for engine in ('docdb', 'neptune'):
        lifecycle(engine)


if __name__ == '__main__':
    main()
