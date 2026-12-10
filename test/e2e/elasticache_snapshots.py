"""Drive the Amazon ElastiCache lifecycle through boto3 against the built binary.

Run by hand (no CI step runs it): the fixture in catalog_fixtures/elasticache.json
is the CI-run lifecycle. This script adds two teams with separate processes,
databases and tokens, a restart while a snapshot is being taken, a participant
whose identity policy is evaluated before any change, a delete with a final
snapshot, and a check that no endpoint is ever returned. It needs
dist/tenkacloud-simulator and the pinned boto3.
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


def cluster_status(cache, name, want):
    wait_for(lambda: cache.describe_cache_clusters(CacheClusterId=name), ['CacheClusters', 0, 'CacheClusterStatus'], want)


def snapshot_status(cache, name, want):
    wait_for(lambda: cache.describe_snapshots(SnapshotName=name), ['Snapshots', 0, 'SnapshotStatus'], want)


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-cache-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-cache-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            cache = a.client('elasticache')
            created = cache.create_cache_cluster(CacheClusterId='orders', Engine='valkey', CacheNodeType='cache.t3.micro', NumCacheNodes=1,
                                                 SnapshotRetentionLimit=1)['CacheCluster']
            assert created['CacheClusterStatus'] == 'creating', created
            for absent in ('ConfigurationEndpoint', 'CacheNodes', 'PendingModifiedValues'):
                assert absent not in created, 'no endpoint, node or pending value is served: ' + absent
            cache.create_replication_group(ReplicationGroupId='sessions', ReplicationGroupDescription='sessions', Engine='redis')
            refused('InvalidCacheClusterState', lambda: cache.create_snapshot(CacheClusterId='orders', SnapshotName='too-early'), 400)
            # The official waiters poll DescribeCacheClusters and DescribeReplicationGroups.
            cache.get_waiter('cache_cluster_available').wait(CacheClusterId='orders', WaiterConfig={'Delay': 1, 'MaxAttempts': 20})
            cache.get_waiter('replication_group_available').wait(ReplicationGroupId='sessions', WaiterConfig={'Delay': 1, 'MaxAttempts': 20})
            assert cache.modify_cache_cluster(CacheClusterId='orders', SnapshotRetentionLimit=5)['CacheCluster']['CacheClusterStatus'] == 'modifying'
            cluster_status(cache, 'orders', 'available')

            # Team B has its own process, database and token authority.
            other = b.client('elasticache')
            assert other.describe_cache_clusters()['CacheClusters'] == [] and other.describe_snapshots()['Snapshots'] == []
            refused('CacheClusterNotFound', lambda: other.create_snapshot(CacheClusterId='orders', SnapshotName='b-copy'), 404)
            # A token of team A is not a credential of team B (the refusal is the gateway's JSON, not Query XML).
            foreign = urllib.request.Request(b.endpoint + '/', data=b'Action=DescribeSnapshots&Version=2015-02-02', method='POST', headers={
                'X-Simulator-Token': a.token, 'X-Simulator-Service': 'elasticache', 'X-Simulator-Region': 'us-east-1',
                'Content-Type': 'application/x-www-form-urlencoded; charset=utf-8'})
            try:
                urllib.request.urlopen(foreign, timeout=5)
                raise AssertionError('a token from another team was accepted')
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code

            # A participant identity policy is evaluated before any change, also for a missing source.
            a.control('PUT', '/_simulator/v1/iam/principals/cache-reader/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['elasticache:Describe*'], 'Resource': '*'}]})
            reader = a.client('elasticache', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'cache-reader'})['AccessToken'])
            assert len(reader.describe_cache_clusters()['CacheClusters']) == 1
            for denied in (lambda: reader.create_snapshot(CacheClusterId='orders', SnapshotName='denied'),
                           lambda: reader.create_snapshot(CacheClusterId='missing', SnapshotName='denied'),
                           lambda: reader.modify_cache_cluster(CacheClusterId='orders', SnapshotRetentionLimit=9),
                           lambda: reader.delete_cache_cluster(CacheClusterId='orders'),
                           lambda: reader.delete_replication_group(ReplicationGroupId='sessions', FinalSnapshotIdentifier='denied')):
                refused('AccessDenied', denied, 403)
            assert cache.describe_snapshots()['Snapshots'] == []
            # A participant who may create snapshots but not tag them is refused a tagged snapshot only.
            a.control('PUT', '/_simulator/v1/iam/principals/cache-operator/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['elasticache:Describe*', 'elasticache:CreateSnapshot'], 'Resource': '*'}]})
            operator = a.client('elasticache', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'cache-operator'})['AccessToken'])
            refused('AccessDenied', lambda: operator.create_snapshot(CacheClusterId='orders', SnapshotName='tagged', Tags=[{'Key': 'k', 'Value': 'v'}]), 403)
            assert cache.describe_snapshots()['Snapshots'] == []
            taken = operator.create_snapshot(CacheClusterId='orders', SnapshotName='before-restart')['Snapshot']
            assert taken['SnapshotStatus'] == 'creating' and taken['SnapshotRetentionLimit'] == 5 and 'NodeSnapshots' not in taken, taken

            # A restart in the middle of the snapshot changes nothing: the clock decides.
            a.stop()
            a.start()
            cache = a.client('elasticache')
            snapshot_status(cache, 'before-restart', 'available')
            cluster_status(cache, 'orders', 'available')
            assert cache.describe_snapshots(CacheClusterId='orders', SnapshotSource='user')['Snapshots'][0]['SnapshotName'] == 'before-restart'

            # The final snapshot is taken with the delete, or nothing is deleted.
            refused('SnapshotAlreadyExistsFault', lambda: cache.delete_cache_cluster(CacheClusterId='orders', FinalSnapshotIdentifier='before-restart'), 400)
            assert cache.describe_cache_clusters(CacheClusterId='orders')['CacheClusters'][0]['CacheClusterStatus'] == 'available'
            assert cache.delete_cache_cluster(CacheClusterId='orders', FinalSnapshotIdentifier='orders-final')['CacheCluster']['CacheClusterStatus'] == 'deleting'
            refused('CacheClusterNotFound', lambda: cache.describe_cache_clusters(CacheClusterId='orders'), 404)
            cache.delete_replication_group(ReplicationGroupId='sessions', FinalSnapshotIdentifier='sessions-final')
            snapshot_status(cache, 'orders-final', 'available')
            snapshot_status(cache, 'sessions-final', 'available')
            assert {s['SnapshotName'] for s in cache.describe_snapshots()['Snapshots']} == {'before-restart', 'orders-final', 'sessions-final'}
            refused('UnknownOperationException', lambda: cache.copy_snapshot(SourceSnapshotName='orders-final', TargetSnapshotName='copy'), 501)

            # Cleanup through the native operations.
            for name in ('before-restart', 'orders-final', 'sessions-final'):
                assert cache.delete_snapshot(SnapshotName=name)['Snapshot']['SnapshotStatus'] == 'deleting'
            assert cache.describe_snapshots()['Snapshots'] == [] and cache.describe_replication_groups()['ReplicationGroups'] == []
            print('Amazon ElastiCache snapshot lifecycle passed')
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


if __name__ == '__main__':
    main()
