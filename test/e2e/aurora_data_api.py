"""Drive Aurora clusters, snapshots and the RDS Data API SQL subset with boto3 across a restart."""
import json
import secrets
import tempfile
import time

from botocore.exceptions import ClientError

from aws_catalog import Team


def until(read, check, seconds=20):
    expires = time.monotonic() + seconds
    while True:
        value = read()
        if check(value):
            return value
        assert time.monotonic() < expires, value
        time.sleep(0.25)


def refused(call, code, status):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError(f'expected {code}')


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-aurora-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-aurora-b-') as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            rds, data, sm = team.client('rds'), team.client('rds-data'), team.client('secretsmanager')
            # The secret is generated per run; nothing in the repository looks like a credential.
            secret = sm.create_secret(Name='orders-db', SecretString=json.dumps({'username': 'admin', 'password': secrets.token_urlsafe(16)}))['ARN']
            cluster = rds.create_db_cluster(DBClusterIdentifier='orders', Engine='aurora-mysql', EngineVersion='8.0.mysql_aurora.3.08.0',
                                            MasterUsername='admin', DatabaseName='shop', EnableHttpEndpoint=True)['DBCluster']
            assert cluster['Status'] == 'creating' and cluster['HttpEndpointEnabled'] is True
            arn = cluster['DBClusterArn']
            rds.create_db_instance(DBInstanceIdentifier='orders-1', DBClusterIdentifier='orders', Engine='aurora-mysql', DBInstanceClass='db.r6g.large')
            rds.create_db_instance(DBInstanceIdentifier='orders-2', DBClusterIdentifier='orders', Engine='aurora-mysql', DBInstanceClass='db.r6g.large')
            described = until(lambda: rds.describe_db_clusters(DBClusterIdentifier='orders')['DBClusters'][0], lambda c: c['Status'] == 'available')
            assert [(m['DBInstanceIdentifier'], m['IsClusterWriter']) for m in described['DBClusterMembers']] == [('orders-1', True), ('orders-2', False)]
            until(lambda: rds.describe_db_instances(DBInstanceIdentifier='orders-1')['DBInstances'][0]['DBInstanceStatus'], lambda s: s == 'available')

            def sql(statement, **extra):
                return data.execute_statement(resourceArn=arn, secretArn=secret, sql=statement, **extra)

            sql('CREATE TABLE orders (id BIGINT PRIMARY KEY, item VARCHAR(20) NOT NULL, paid BOOLEAN)')
            assert sql('INSERT INTO orders VALUES (1, :item, false), (2, \'tea\', NULL)',
                       parameters=[{'name': 'item', 'value': {'stringValue': 'coffee'}}])['numberOfRecordsUpdated'] == 2
            refused(lambda: sql("INSERT INTO orders VALUES (2, 'dup', true)"), 'DatabaseErrorException', 400)
            refused(lambda: sql('SELECT * FROM orders', transactionId='none'), 'TransactionNotFoundException', 404)
            refused(lambda: sql('SELECT * FROM orders', schema='public'), 'BadRequestException', 400)
            assert sql('UPDATE orders SET paid = true WHERE id = 1')['numberOfRecordsUpdated'] == 1
            rows = sql('SELECT id, item, paid FROM orders ORDER BY paid', includeResultMetadata=True)
            # Aurora MySQL orders NULL first.
            assert [[f.get('longValue', f.get('stringValue', f.get('booleanValue', f.get('isNull')))) for f in r] for r in rows['records']] == \
                [[2, 'tea', True], [1, 'coffee', True]], rows['records']
            assert [c['typeName'] for c in rows['columnMetadata']] == ['BIGINT', 'VARCHAR', 'BOOLEAN']
            assert json.loads(sql('SELECT item FROM orders WHERE paid = true', formatRecordsAs='JSON')['formattedRecords']) == [{'item': 'coffee'}]

            snapshot = rds.create_db_cluster_snapshot(DBClusterSnapshotIdentifier='orders-before', DBClusterIdentifier='orders')['DBClusterSnapshot']
            assert snapshot['Status'] == 'creating' and snapshot['SnapshotType'] == 'manual'
            refused(lambda: rds.delete_db_cluster(DBClusterIdentifier='orders', SkipFinalSnapshot=True), 'InvalidDBClusterStateFault', 400)
            refused(lambda: rds.restore_db_cluster_from_snapshot(DBClusterIdentifier='copy', SnapshotIdentifier='orders-before', Engine='aurora-mysql'),
                    'InvalidDBClusterSnapshotStateFault', 400)
            # The other team sees nothing of this team.
            assert other.client('rds').describe_db_clusters()['DBClusters'] == []
            refused(lambda: other.client('rds-data').execute_statement(resourceArn=arn, secretArn=secret, sql='SELECT * FROM orders'),
                    'HttpEndpointNotEnabledException', 400)

            team.stop()
            team.start()
            rds, data, sm = team.client('rds'), team.client('rds-data'), team.client('secretsmanager')
            assert len(sql('SELECT * FROM orders')['records']) == 2
            until(lambda: rds.describe_db_cluster_snapshots(DBClusterIdentifier='orders')['DBClusterSnapshots'][0]['Status'], lambda s: s == 'available')

            for instance in ('orders-1', 'orders-2'):
                rds.delete_db_instance(DBInstanceIdentifier=instance, SkipFinalSnapshot=True)
            rds.delete_db_cluster(DBClusterIdentifier='orders', SkipFinalSnapshot=True)
            refused(lambda: sql('SELECT * FROM orders'), 'HttpEndpointNotEnabledException', 400)
            assert len(rds.describe_db_cluster_snapshots()['DBClusterSnapshots']) == 1
            rds.delete_db_cluster_snapshot(DBClusterSnapshotIdentifier='orders-before')
            sm.delete_secret(SecretId=secret, ForceDeleteWithoutRecovery=True)
            print('Aurora clusters, snapshots and the RDS Data API SQL subset passed across a restart.')
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()


if __name__ == '__main__':
    main()
